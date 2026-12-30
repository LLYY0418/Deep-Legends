package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type r350_worker_check_req struct {
	Id            int               `json:"id"`
	Scenario      string            `json:"scenario,omitempty"`
	Platform      string            `json:"platform,omitempty"`
	Endpoint      string            `json:"endpoint,omitempty"`
	Url           string            `json:"url"`
	Headers       map[string]string `json:"headers"`
	Category      string            `json:"category"`
	Match_id      string            `json:"match_id"`
	Expected_host string            `json:"-"`
	Expected_path string            `json:"-"`
}

type r350_worker_check_resp struct {
	Id            int    `json:"id"`
	Status        int    `json:"status"`
	Body          string `json:"body"`
	Upstream_url  string `json:"upstream_url"`
	Fetch_count   int    `json:"fetch_count"`
	Cache_hit     bool   `json:"cache_hit"`
	Cache_control string `json:"cache_control"`
	Cooldown_hdr  string `json:"cooldown_hdr"`
}

type r350_independent_platform_spec struct {
	account_host  string
	platform_host string
	match_host    string
	is_sea_region bool
}

// r350_independent_platform_specs 为独立于生产映射表的 15 大区权威预期路由表；
// 其中 SEA 四大区（oc1/sg2/tw2/vn2）的 Account-V1 必须分流至 asia.api.riotgames.com，对局仍走 sea.api.riotgames.com。
var r350_independent_platform_specs = map[string]r350_independent_platform_spec{
	"br1":  {account_host: "americas.api.riotgames.com", platform_host: "br1.api.riotgames.com", match_host: "americas.api.riotgames.com"},
	"eun1": {account_host: "europe.api.riotgames.com", platform_host: "eun1.api.riotgames.com", match_host: "europe.api.riotgames.com"},
	"euw1": {account_host: "europe.api.riotgames.com", platform_host: "euw1.api.riotgames.com", match_host: "europe.api.riotgames.com"},
	"jp1":  {account_host: "asia.api.riotgames.com", platform_host: "jp1.api.riotgames.com", match_host: "asia.api.riotgames.com"},
	"kr":   {account_host: "asia.api.riotgames.com", platform_host: "kr.api.riotgames.com", match_host: "asia.api.riotgames.com"},
	"la1":  {account_host: "americas.api.riotgames.com", platform_host: "la1.api.riotgames.com", match_host: "americas.api.riotgames.com"},
	"la2":  {account_host: "americas.api.riotgames.com", platform_host: "la2.api.riotgames.com", match_host: "americas.api.riotgames.com"},
	"me1":  {account_host: "europe.api.riotgames.com", platform_host: "me1.api.riotgames.com", match_host: "europe.api.riotgames.com"},
	"na1":  {account_host: "americas.api.riotgames.com", platform_host: "na1.api.riotgames.com", match_host: "americas.api.riotgames.com"},
	"oc1":  {account_host: "asia.api.riotgames.com", platform_host: "oc1.api.riotgames.com", match_host: "sea.api.riotgames.com", is_sea_region: true},
	"ru":   {account_host: "europe.api.riotgames.com", platform_host: "ru.api.riotgames.com", match_host: "europe.api.riotgames.com"},
	"sg2":  {account_host: "asia.api.riotgames.com", platform_host: "sg2.api.riotgames.com", match_host: "sea.api.riotgames.com", is_sea_region: true},
	"tr1":  {account_host: "europe.api.riotgames.com", platform_host: "tr1.api.riotgames.com", match_host: "europe.api.riotgames.com"},
	"tw2":  {account_host: "asia.api.riotgames.com", platform_host: "tw2.api.riotgames.com", match_host: "sea.api.riotgames.com", is_sea_region: true},
	"vn2":  {account_host: "asia.api.riotgames.com", platform_host: "vn2.api.riotgames.com", match_host: "sea.api.riotgames.com", is_sea_region: true},
}

// r350_independent_expected_route 根据独立路由表返回指定大区、接口与模式对应的预期上游主机及路径。
func r350_independent_expected_route(t *testing.T, plat, endpoint, mode string) (string, string) {
	t.Helper()
	spec, ok := r350_independent_platform_specs[plat]
	if !ok {
		t.Fatalf("missing independent route spec for platform %q", plat)
	}
	upper_plat := strings.ToUpper(plat)
	switch endpoint {
	case "account":
		return spec.account_host, "/riot/account/v1/accounts/by-riot-id/Player/" + upper_plat
	case "league":
		return spec.platform_host, "/lol/league/v4/entries/by-puuid/puuid-" + plat + "-" + mode
	case "match":
		return spec.match_host, "/lol/match/v5/matches/" + upper_plat + "_1001"
	default:
		t.Fatalf("unknown endpoint %q for platform %q", endpoint, plat)
		return "", ""
	}
}

// run_real_riot_worker_batch 调用原版 relay/riot-worker/worker.mjs，默认按冷场景隔离缓存校验中转路由与实际 fetch 目标。
func run_real_riot_worker_batch(t *testing.T, batch []r350_worker_check_req) map[int]r350_worker_check_resp {
	t.Helper()
	return run_real_riot_worker_batch_with_cache_mode(t, batch, false)
}

// run_real_riot_worker_batch_with_cache_mode 调用原版 relay/riot-worker/worker.mjs；
// share_cache=false 时按每个冷场景独立建缓存避免串扰，share_cache=true 时共享内存缓存用于专门验证缓存命中与大区隔离。
func run_real_riot_worker_batch_with_cache_mode(t *testing.T, batch []r350_worker_check_req, share_cache bool) map[int]r350_worker_check_resp {
	t.Helper()
	worker_abs, err := filepath.Abs(filepath.Join("..", "relay", "riot-worker", "worker.mjs"))
	if err != nil {
		t.Fatalf("resolve worker.mjs path: %v", err)
	}
	payload, err := json.Marshal(batch)
	if err != nil {
		t.Fatalf("marshal worker batch: %v", err)
	}

	js_driver := `
import fs from "node:fs";
import { pathToFileURL } from "node:url";
const worker_mod = await import(pathToFileURL(process.argv[2]).href);
const batch = JSON.parse(fs.readFileSync(process.argv[3], "utf8"));
const share_cache = process.argv[4] === "shared";
const shared_cache_map = new Map();
const scenario_cache_maps = new Map();
const make_fake_cache = (backing_map) => ({
  async match(req) { const r = backing_map.get(req.url); return r ? r.clone() : undefined; },
  async put(req, res) { backing_map.set(req.url, res.clone()); },
});
const env = { RIOT_API_KEY: "worker-test-secret", IP_LIMITER: { limit: async () => ({ success: true }) } };
const out = [];
for (const item of batch) {
  // 冷场景模式下按 scenario 隔离缓存，确保直连刚失败/直连已停用/仅中转互不复用缓存。
  let backing_map = shared_cache_map;
  if (!share_cache) {
    const scope_key = item.scenario ? String(item.scenario) : ("item-" + String(item.id));
    if (!scenario_cache_maps.has(scope_key)) {
      scenario_cache_maps.set(scope_key, new Map());
    }
    backing_map = scenario_cache_maps.get(scope_key);
  }
  const fake_cache = make_fake_cache(backing_map);
  let last_upstream = "";
  let fetch_count = 0;
  let last_log = null;
  const w_inst = worker_mod.createRiotWorker({
    cache: fake_cache,
    log: (entry) => { last_log = entry; },
    fetch: async (upstream_url) => {
      fetch_count += 1;
      last_upstream = String(upstream_url);
      let body = "{}";
      if (last_upstream.includes("/riot/account/v1/")) body = JSON.stringify({ puuid: "puuid-worker-ok", gameName: "Player", tagLine: "TAG" });
      else if (last_upstream.endsWith("/ids")) body = JSON.stringify([item.match_id || "KR_1001"]);
      else if (last_upstream.includes("/lol/match/v5/matches/")) {
        body = JSON.stringify({
          metadata: { matchId: item.match_id || "KR_1001" },
          info: {
            gameId: 1001,
            gameDuration: 1800,
            gameMode: "CLASSIC",
            gameType: "MATCHED_GAME",
            mapId: 11,
            queueId: 420,
            participants: [{ participantId: 1, puuid: "puuid-worker-ok", teamId: 100, championId: 81, individualPosition: "BOTTOM", win: true }],
          },
        });
      } else if (last_upstream.includes("/lol/summoner/v4/")) body = JSON.stringify({ puuid: "puuid-worker-ok", profileIconId: 1, summonerLevel: 100 });
      else if (last_upstream.includes("/lol/league/v4/")) body = JSON.stringify([{ queueType: "RANKED_SOLO_5x5", tier: "MASTER", rank: "I", leaguePoints: 300, wins: 20, losses: 10 }]);
      return new Response(body, {
        status: 200,
        headers: { "Content-Type": "application/json", "X-App-Rate-Limit": "100:120,20:1", "X-App-Rate-Limit-Count": "1:120,1:1" },
      });
    },
  });
  const req = new Request(item.url, { method: "GET", headers: item.headers });
  const res = await w_inst.fetch(req, env);
  const txt = await res.text();
  out.push({
    id: item.id,
    status: res.status,
    body: txt,
    upstream_url: last_upstream,
    fetch_count,
    cache_hit: Boolean(last_log && last_log.cache_hit),
    cache_control: res.headers.get("Cache-Control") || "",
    cooldown_hdr: res.headers.get("X-Relay-Cooldown") || "",
  });
}
process.stdout.write(JSON.stringify(out));
`
	// 将驱动脚本与批量请求 JSON 写入临时文件传短路径，避免 Windows CreateProcessW 32KB 命令行长度限制。
	tmp_dir := t.TempDir()
	driver_path := filepath.Join(tmp_dir, "worker_driver.mjs")
	batch_path := filepath.Join(tmp_dir, "worker_batch.json")
	if err := os.WriteFile(driver_path, []byte(js_driver), 0o600); err != nil {
		t.Fatalf("write worker_driver.mjs: %v", err)
	}
	if err := os.WriteFile(batch_path, payload, 0o600); err != nil {
		t.Fatalf("write worker_batch.json: %v", err)
	}
	cache_mode := "isolated"
	if share_cache {
		cache_mode = "shared"
	}
	cmd := exec.Command("node", driver_path, worker_abs, batch_path, cache_mode)
	raw_out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node worker.mjs check failed: %v\nout=%s", err, string(raw_out))
	}
	var parsed []r350_worker_check_resp
	if err := json.Unmarshal(raw_out, &parsed); err != nil {
		t.Fatalf("unmarshal worker check output: %v\nraw=%s", err, string(raw_out))
	}
	res_map := make(map[int]r350_worker_check_resp, len(parsed))
	for _, r := range parsed {
		res_map[r.Id] = r
	}
	return res_map
}

func sorted_all_15_platforms() []string {
	keys := make([]string, 0, len(riotPlatforms))
	for k := range riotPlatforms {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Test_r350_p1_all_15_platforms_relay_headers_worker_and_isolation 验证全部 15 个大区在
// 「直连刚失败」「直连已停用」「只有中转」三种情况下走中转时的 X-Riot-Platform、目标主机、身份缓存 key、
// 限流冷却隔离、对局编号识别与真实 worker.mjs 路由校验（0 个 400）。
func Test_r350_p1_all_15_platforms_relay_headers_worker_and_isolation(t *testing.T) {
	platforms := sorted_all_15_platforms()
	if len(platforms) != 15 {
		t.Fatalf("expected 15 platforms, got %d: %v", len(platforms), platforms)
	}
	modes := []string{"direct_just_failed", "direct_disabled", "relay_only"}

	var captured_mu sync.Mutex
	var captured_reqs []r350_worker_check_req
	next_id := 0

	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			key_store, root_prov, _ := r266Embedded(t)
			var diag_mu sync.Mutex
			root_prov.champions.diag = func(map[string]any) {
				diag_mu.Lock()
				diag_mu.Unlock()
			}
			t.Cleanup(root_prov.closeSpecialistState)
			root_prov.identityDisk = newChampionDataCache(nil)
			root_prov.shared_relay_key_mode = riot_shared_key_same
			cur_now := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
			now_fn := func() time.Time { return cur_now }
			key_store.now = now_fn
			root_prov.limitNow = now_fn
			riotRelays.now = now_fn

			switch mode {
			case "direct_disabled":
				key_store.mu.Lock()
				key_store.networkFailures = 3
				key_store.network_disable_count = 1
				setEmbeddedRouteCooldownLocked(key_store, cur_now.Add(30*time.Second), riotRouteReasonNetwork)
				key_store.mu.Unlock()
			case "relay_only":
				key_store.mu.Lock()
				key_store.key = ""
				key_store.mu.Unlock()
				prev_cipher, prev_plain := riotAPIKeyCipher, riotAPIKey
				riotAPIKeyCipher, riotAPIKey = "", ""
				riotEmbeddedKey = sync.OnceValue(func() string { return "" })
				t.Cleanup(func() {
					riotAPIKeyCipher, riotAPIKey = prev_cipher, prev_plain
					riotEmbeddedKey = sync.OnceValue(func() string {
						if riotAPIKeyCipher != "" {
							if plain, err := decryptRiotKeyCipher(riotAPIKeyCipher); err == nil {
								return strings.TrimSpace(plain)
							}
						}
						return strings.TrimSpace(riotAPIKey)
					})
				})
			}

			for _, plat := range platforms {
				if mode == "direct_just_failed" {
					// 重置直连为健康，确保每个大区都是「当前请求直连刚发生网络失败后当场改走中转」
					key_store.mu.Lock()
					key_store.networkFailures = 0
					key_store.network_disable_count = 0
					key_store.last_network_failure_at = time.Time{}
					setEmbeddedRouteCooldownLocked(key_store, time.Time{}, "")
					key_store.mu.Unlock()
				}

				match_id := riotMatchID(plat, 1001)
				puuid_val := "puuid-" + plat + "-" + mode
				expected_cluster := riotPlatforms[plat].Cluster
				expected_acc_cluster := expected_cluster
				if expected_acc_cluster == "sea" {
					expected_acc_cluster = "asia"
				}

				var plat_relay_headers []string
				var plat_relay_routes []string

				root_prov.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/health" {
						return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
					}
					is_relay := req.URL.Host == "relay.example"
					if !is_relay {
						if mode == "direct_just_failed" {
							return nil, errors.New("dial tcp: i/o timeout")
						}
						if strings.Contains(req.URL.Path, "/lol/status/v4/platform-data") {
							return nil, errors.New("dial tcp: direct still down")
						}
						t.Fatalf("mode=%s platform=%s unexpected direct request to %s%s", mode, plat, req.URL.Host, req.URL.Path)
					}

					hdr_plat := req.Header.Get("X-Riot-Platform")
					segs := strings.Split(req.URL.Path, "/")
					route_seg := ""
					if len(segs) >= 3 && segs[1] == "r" {
						route_seg = segs[2]
					}
					endpoint := ""
					switch {
					case strings.Contains(req.URL.Path, "/riot/account/v1/accounts/by-riot-id/"):
						endpoint = "account"
					case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"):
						endpoint = "league"
					case strings.Contains(req.URL.Path, "/lol/match/v5/matches/"+match_id):
						endpoint = "match"
					}
					expected_host, expected_path := r350_independent_expected_route(t, plat, endpoint, mode)
					captured_mu.Lock()
					plat_relay_headers = append(plat_relay_headers, hdr_plat)
					plat_relay_routes = append(plat_relay_routes, route_seg)
					next_id++
					hdr_copy := map[string]string{
						"X-Riot-Platform": hdr_plat,
						"Accept":          req.Header.Get("Accept"),
						"User-Agent":      req.Header.Get("User-Agent"),
					}
					captured_reqs = append(captured_reqs, r350_worker_check_req{
						Id:            next_id,
						Scenario:      mode,
						Platform:      plat,
						Endpoint:      endpoint,
						Url:           req.URL.String(),
						Headers:       hdr_copy,
						Match_id:      match_id,
						Expected_host: expected_host,
						Expected_path: expected_path,
					})
					captured_mu.Unlock()

					var body string
					switch {
					case strings.Contains(req.URL.Path, "/riot/account/v1/accounts/by-riot-id/"):
						body = fmt.Sprintf(`{"puuid":%q,"gameName":"Player","tagLine":%q}`, puuid_val, strings.ToUpper(plat))
					case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"):
						body = `[{"queueType":"RANKED_SOLO_5x5","tier":"CHALLENGER","rank":"I","leaguePoints":888,"wins":50,"losses":20}]`
					case strings.Contains(req.URL.Path, "/lol/match/v5/matches/"+match_id):
						body = fmt.Sprintf(`{"metadata":{"matchId":%q},"info":{"gameId":1001,"gameDuration":1800,"gameMode":"CLASSIC","gameType":"MATCHED_GAME","mapId":11,"queueId":420,"participants":[{"participantId":1,"puuid":%q,"teamId":100,"championId":81,"individualPosition":"BOTTOM","win":true}]}}`, match_id, puuid_val)
					default:
						return r206RelayResponse(http.StatusNotFound, []byte(`{}`)), nil
					}
					resp := r206RelayResponse(http.StatusOK, []byte(body))
					resp.Header.Set("X-App-Rate-Limit", "100:120,20:1")
					resp.Header.Set("X-App-Rate-Limit-Count", "2:120,1:1")
					return resp, nil
				})}

				scoped := root_prov.forPlatform(plat)
				// 1. Account-V1 查询（验证 accountHost 与身份磁盘缓存大区隔离）
				acc, err := scoped.accountByRiotID(context.Background(), "Player", strings.ToUpper(plat))
				if err != nil || acc.PUUID != puuid_val {
					t.Fatalf("mode=%s plat=%s accountByRiotID err=%v acc=%+v", mode, plat, err, acc)
				}
				// 2. Platform 主机段位查询（验证 platformHost 与 X-Riot-Platform）
				entries, err := scoped.leagueEntries(context.Background(), puuid_val)
				if err != nil || len(entries) != 1 {
					t.Fatalf("mode=%s plat=%s leagueEntries err=%v entries=%+v", mode, plat, err, entries)
				}
				// 3. Cluster 主机对局详情查询（验证 clusterHost 与对局编号 <PLAT>_1001 tracker 识别）
				tracker := &riotOverviewCostTracker{}
				track_ctx := context.WithValue(context.Background(), riotOverviewCostTrackerKey{}, tracker)
				match, err := scoped.matchByID(track_ctx, match_id)
				if err != nil || match == nil || match.Metadata.MatchID != match_id {
					t.Fatalf("mode=%s plat=%s matchByID(%s) err=%v", mode, plat, match_id, err)
				}
				tracker.mu.Lock()
				peak_detail := tracker.peakInFlight
				tracker.mu.Unlock()
				if peak_detail < 1 {
					t.Fatalf("mode=%s plat=%s match detail %s was not recognized under region prefix (peakInFlight=%d)", mode, plat, match_id, peak_detail)
				}

				// 断言三次中转请求头全部是当前大区 plat，且目标路由分别是 accountCluster / plat / cluster
				want_headers := []string{plat, plat, plat}
				want_routes := []string{expected_acc_cluster, plat, expected_cluster}
				captured_mu.Lock()
				got_headers := append([]string(nil), plat_relay_headers...)
				got_routes := append([]string(nil), plat_relay_routes...)
				captured_mu.Unlock()
				if strings.Join(got_headers, ",") != strings.Join(want_headers, ",") {
					t.Fatalf("mode=%s plat=%s X-Riot-Platform mismatch: got=%v want=%v", mode, plat, got_headers, want_headers)
				}
				if strings.Join(got_routes, ",") != strings.Join(want_routes, ",") {
					t.Fatalf("mode=%s plat=%s relay host route mismatch: got=%v want=%v", mode, plat, got_routes, want_routes)
				}

				// 断言身份磁盘缓存严格写入当前大区 plat 的 key，而非 kr
				relay_ctx := context.WithValue(context.Background(), riotRouteKey{}, "relay")
				want_id_key := scoped.identityContextKey(relay_ctx, "account:player#"+strings.ToLower(plat))
				root_prov.identityDisk.mu.Lock()
				_, has_plat_key := root_prov.identityDisk.entries[want_id_key]
				root_prov.identityDisk.mu.Unlock()
				if !has_plat_key {
					t.Fatalf("mode=%s plat=%s expected identity disk key for platform %s to be populated", mode, plat, plat)
				}

				// 断言中转 429 observeCooldown / requestErrorFor 按发起大区隔离（不影响其他同集群大区）
				other_plat := "kr"
				if plat == "kr" {
					other_plat = "jp1"
				}
				riotRelays.observeCooldown(scoped.clusterHost(), "/lol/match/v5/matches/"+match_id, "application", 15, scoped.ensure_relay_provider().region())
				if riotRelays.requestErrorFor(scoped.clusterHost(), "/lol/match/v5/matches/"+match_id, plat) == nil {
					t.Fatalf("mode=%s plat=%s expected cooldown to apply to %s", mode, plat, plat)
				}
				if riotRelays.requestErrorFor(scoped.clusterHost(), "/lol/match/v5/matches/"+match_id, other_plat) != nil {
					t.Fatalf("mode=%s plat=%s cooldown leaked to %s", mode, plat, other_plat)
				}
				// 清理该测试冷却以便后续轮次继续发请求
				riotRelays.mu.Lock()
				riotRelays.paths = nil
				riotRelays.applications = nil
				riotRelays.mu.Unlock()
			}
		})
	}

	// 将捕获到的全部 15 × 3 × 3 = 135 条真实中转请求按冷场景隔离缓存交给原版 relay/riot-worker/worker.mjs，
	// 逐条断言必须真实触发上游 fetch（0 缓存命中），且目标主机、路径与独立预期路由表完全一致（含 SEA 账号分流 asia）。
	if len(captured_reqs) != 15*3*3 {
		t.Fatalf("expected 135 captured relay requests, got %d", len(captured_reqs))
	}
	if len(r350_independent_platform_specs) != 15 {
		t.Fatalf("independent platform spec count=%d, want 15", len(r350_independent_platform_specs))
	}
	worker_results := run_real_riot_worker_batch(t, captured_reqs)
	cold_fetch_count := 0
	sea_account_asia_count := 0
	for _, item := range captured_reqs {
		res, ok := worker_results[item.Id]
		if !ok || res.Status != http.StatusOK {
			t.Fatalf("worker.mjs rejected request id=%d scenario=%s plat=%s endpoint=%s url=%s X-Riot-Platform=%q: status=%d body=%s",
				item.Id, item.Scenario, item.Platform, item.Endpoint, item.Url, item.Headers["X-Riot-Platform"], res.Status, res.Body)
		}
		if res.Cache_hit || res.Fetch_count != 1 || res.Upstream_url == "" {
			t.Fatalf("cold scenario id=%d scenario=%s plat=%s endpoint=%s expected real upstream fetch (no cache hit), got cache_hit=%v fetch_count=%d upstream_url=%q",
				item.Id, item.Scenario, item.Platform, item.Endpoint, res.Cache_hit, res.Fetch_count, res.Upstream_url)
		}
		if item.Headers["X-Riot-Platform"] != item.Platform {
			t.Fatalf("id=%d scenario=%s plat=%s header X-Riot-Platform=%q mismatch", item.Id, item.Scenario, item.Platform, item.Headers["X-Riot-Platform"])
		}
		parsed_upstream, err := url.Parse(res.Upstream_url)
		if err != nil {
			t.Fatalf("id=%d parse upstream_url=%q failed: %v", item.Id, res.Upstream_url, err)
		}
		if parsed_upstream.Scheme != "https" || parsed_upstream.Host != item.Expected_host || parsed_upstream.EscapedPath() != item.Expected_path || parsed_upstream.RawQuery != "" {
			t.Fatalf("id=%d scenario=%s plat=%s endpoint=%s upstream mismatch: got=%s (host=%q path=%q query=%q), want https://%s%s",
				item.Id, item.Scenario, item.Platform, item.Endpoint, res.Upstream_url,
				parsed_upstream.Host, parsed_upstream.EscapedPath(), parsed_upstream.RawQuery,
				item.Expected_host, item.Expected_path)
		}
		cold_fetch_count++
		if spec := r350_independent_platform_specs[item.Platform]; spec.is_sea_region && item.Endpoint == "account" {
			if parsed_upstream.Host != "asia.api.riotgames.com" {
				t.Fatalf("SEA platform %s account must route to asia.api.riotgames.com, got %q", item.Platform, parsed_upstream.Host)
			}
			sea_account_asia_count++
		}
	}
	if cold_fetch_count != 135 || sea_account_asia_count != 12 {
		t.Fatalf("unexpected verified counts: cold_fetch_count=%d (want 135), sea_account_asia_count=%d (want 12)", cold_fetch_count, sea_account_asia_count)
	}
	t.Logf("R351_WORKER_COLD_VERIFY local_worker=true mock_upstream=true total=135 cold_fetches=%d cache_hits=0 sea_account_to_asia=%d/12",
		cold_fetch_count, sea_account_asia_count)
}

// Test_r350_p1_worker_cache_hit_and_platform_isolation 单独验证原版 relay/riot-worker/worker.mjs 的缓存命中、
// 同集群跨大区缓存隔离（如 tw2 与 sg2 共访 asia 账号）以及非法大区路由拦截（0 次上游 fetch，仅本地 Worker + 模拟上游）。
func Test_r350_p1_worker_cache_hit_and_platform_isolation(t *testing.T) {
	batch := []r350_worker_check_req{
		{
			Id:       1,
			Url:      "https://relay.example/r/asia/riot/account/v1/accounts/by-riot-id/Player/TW2",
			Headers:  map[string]string{"X-Riot-Platform": "tw2", "Accept": "application/json"},
			Match_id: "TW2_1001",
		},
		{
			Id:       2,
			Url:      "https://relay.example/r/asia/riot/account/v1/accounts/by-riot-id/Player/TW2",
			Headers:  map[string]string{"X-Riot-Platform": "tw2", "Accept": "application/json"},
			Match_id: "TW2_1001",
		},
		{
			Id:       3,
			Url:      "https://relay.example/r/asia/riot/account/v1/accounts/by-riot-id/Player/TW2",
			Headers:  map[string]string{"X-Riot-Platform": "sg2", "Accept": "application/json"},
			Match_id: "SG2_1001",
		},
		{
			Id:       4,
			Url:      "https://relay.example/r/asia/riot/account/v1/accounts/by-riot-id/Player/TW2",
			Headers:  map[string]string{"X-Riot-Platform": "sg2", "Accept": "application/json"},
			Match_id: "SG2_1001",
		},
		{
			Id:       5,
			Url:      "https://relay.example/r/sea/lol/match/v5/matches/TW2_1001",
			Headers:  map[string]string{"X-Riot-Platform": "tw2", "Accept": "application/json"},
			Match_id: "TW2_1001",
		},
		{
			Id:       6,
			Url:      "https://relay.example/r/sea/lol/match/v5/matches/TW2_1001",
			Headers:  map[string]string{"X-Riot-Platform": "tw2", "Accept": "application/json"},
			Match_id: "TW2_1001",
		},
		{
			// SEA 账号禁止走 /r/sea/riot/account/...（必须分流 asia），原版 worker.mjs 应直接 404 且不触发上游 fetch。
			Id:       7,
			Url:      "https://relay.example/r/sea/riot/account/v1/accounts/by-riot-id/Player/TW2",
			Headers:  map[string]string{"X-Riot-Platform": "tw2", "Accept": "application/json"},
			Match_id: "TW2_1001",
		},
		{
			// jp1 跨区请求 europe 集群应被原版 worker.mjs 返回 400 Invalid platform route 且 0 次上游 fetch。
			Id:       8,
			Url:      "https://relay.example/r/europe/lol/match/v5/matches/JP1_1001",
			Headers:  map[string]string{"X-Riot-Platform": "jp1", "Accept": "application/json"},
			Match_id: "JP1_1001",
		},
	}

	results := run_real_riot_worker_batch_with_cache_mode(t, batch, true)

	// 1) tw2 首次冷查询：真实 fetch asia.api.riotgames.com 且写入可缓存头。
	r1 := results[1]
	if r1.Status != http.StatusOK || r1.Cache_hit || r1.Fetch_count != 1 || r1.Upstream_url != "https://asia.api.riotgames.com/riot/account/v1/accounts/by-riot-id/Player/TW2" {
		t.Fatalf("req1 cold tw2 account mismatch: %+v", r1)
	}
	if !strings.Contains(r1.Cache_control, "max-age=3600") {
		t.Fatalf("req1 expected account Cache-Control max-age=3600, got %q", r1.Cache_control)
	}

	// 2) tw2 同请求再次访问：命中 Worker 缓存，不发上游 fetch，响应体一致。
	r2 := results[2]
	if r2.Status != http.StatusOK || !r2.Cache_hit || r2.Fetch_count != 0 || r2.Upstream_url != "" || r2.Body != r1.Body {
		t.Fatalf("req2 warm tw2 account cache hit mismatch: %+v", r2)
	}

	// 3) sg2 访问相同 URL：因 X-Riot-Platform 不同，Worker 缓存键按大区隔离，必须冷穿透再查一次上游；第 4 条才命中 sg2 缓存。
	r3 := results[3]
	if r3.Status != http.StatusOK || r3.Cache_hit || r3.Fetch_count != 1 || r3.Upstream_url != "https://asia.api.riotgames.com/riot/account/v1/accounts/by-riot-id/Player/TW2" {
		t.Fatalf("req3 sg2 platform-isolated cold miss mismatch: %+v", r3)
	}
	r4 := results[4]
	if r4.Status != http.StatusOK || !r4.Cache_hit || r4.Fetch_count != 0 || r4.Upstream_url != "" || r4.Body != r3.Body {
		t.Fatalf("req4 warm sg2 account cache hit mismatch: %+v", r4)
	}

	// 4) tw2 对局详情冷查询走 sea.api.riotgames.com，第二次命中缓存。
	r5 := results[5]
	if r5.Status != http.StatusOK || r5.Cache_hit || r5.Fetch_count != 1 || r5.Upstream_url != "https://sea.api.riotgames.com/lol/match/v5/matches/TW2_1001" {
		t.Fatalf("req5 cold tw2 match mismatch: %+v", r5)
	}
	r6 := results[6]
	if r6.Status != http.StatusOK || !r6.Cache_hit || r6.Fetch_count != 0 || r6.Upstream_url != "" || r6.Body != r5.Body {
		t.Fatalf("req6 warm tw2 match cache hit mismatch: %+v", r6)
	}

	// 5) 非法路由均在转发前拦截（0 次上游 fetch）。
	r7 := results[7]
	if r7.Status != http.StatusNotFound || r7.Fetch_count != 0 || r7.Upstream_url != "" {
		t.Fatalf("req7 sea account route must be 404 with 0 upstream fetch, got %+v", r7)
	}
	r8 := results[8]
	if r8.Status != http.StatusBadRequest || r8.Fetch_count != 0 || r8.Upstream_url != "" {
		t.Fatalf("req8 mismatched platform route must be 400 with 0 upstream fetch, got %+v", r8)
	}
	t.Logf("R351_WORKER_CACHE_VERIFY local_worker=true mock_upstream=true cold_misses=3 cache_hits=3 rejected=2")
}

// Test_r350_p1_shared_quota_merges_by_host_across_platforms_and_isolates_other_hosts 验证：
// 直连与中转共用额度时，按「主机」共用同一份账本，不同大区访问同一主机（如 kr 直连与 jp1 中转及 tw2 账号同访 asia）
// 账本自动合并，而不同主机（如 sea、americas、kr、jp1）互不影响。
func Test_r350_p1_shared_quota_merges_by_host_across_platforms_and_isolates_other_hosts(t *testing.T) {
	key_store, root_prov, _ := r266Embedded(t)
	t.Cleanup(root_prov.closeSpecialistState)
	root_prov.shared_relay_key_mode = riot_shared_key_same
	cur_now := time.Date(2026, 12, 30, 3, 10, 0, 0, time.UTC)
	now_fn := func() time.Time { return cur_now }
	key_store.now = now_fn
	root_prov.limitNow = now_fn
	riotRelays.now = now_fn

	var asia_used atomic.Int64
	root_prov.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/health" {
			return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		is_asia := req.URL.Host == "asia.api.riotgames.com" || strings.HasPrefix(req.URL.Path, "/r/asia/")
		resp := r206RelayResponse(http.StatusOK, []byte(`{"puuid":"p-shared","gameName":"Shared","tagLine":"TAG"}`))
		if strings.Contains(req.URL.Path, "/lol/league/v4/") {
			resp.Body = io.NopCloser(bytes.NewReader([]byte(`[]`)))
		}
		resp.Header.Set("X-App-Rate-Limit", "100:120,20:1")
		if is_asia {
			cur_used := asia_used.Add(32)
			resp.Header.Set("X-App-Rate-Limit-Count", fmt.Sprintf("%d:120,1:1", cur_used))
		} else {
			resp.Header.Set("X-App-Rate-Limit-Count", "7:120,1:1")
		}
		return resp, nil
	})}

	// 1) kr 直连访问 asia.api.riotgames.com（计数 32/100）与 kr.api.riotgames.com（计数 7/100）
	if _, err := root_prov.forPlatform("kr").accountByRiotID(context.Background(), "SharedKR", "KR1"); err != nil {
		t.Fatalf("kr direct account err: %v", err)
	}
	if _, err := root_prov.forPlatform("kr").leagueEntries(context.Background(), "p-kr"); err != nil {
		t.Fatalf("kr direct league err: %v", err)
	}

	// 2) 直连网络停用，改走中转；jp1 中转访问 asia.api.riotgames.com（计数升至 64/100）
	key_store.mu.Lock()
	key_store.networkFailures = 3
	key_store.network_disable_count = 1
	setEmbeddedRouteCooldownLocked(key_store, cur_now.Add(30*time.Second), riotRouteReasonNetwork)
	key_store.mu.Unlock()

	jp_prov := root_prov.forPlatform("jp1")
	if _, err := jp_prov.accountByRiotID(context.Background(), "SharedJP", "JP1"); err != nil {
		t.Fatalf("jp1 relay account err: %v", err)
	}

	// 3) 新创建 tw2（账号走 asia，对局走 sea）与 na1（走 americas）：
	//    所有实例在 asia.api.riotgames.com 上都应看到合并后的剩余额度 36（100-64），
	//    而 kr.api.riotgames.com 剩余 93，sea / americas / jp1 主机完全不受 asia 影响（剩余 100）。
	now := cur_now
	tw_prov := root_prov.forPlatform("tw2")
	na_prov := root_prov.forPlatform("na1")

	for name, prov := range map[string]*riotProvider{
		"kr_direct":  root_prov,
		"kr_relay":   root_prov.ensure_relay_provider(),
		"jp1_direct": jp_prov,
		"jp1_relay":  jp_prov.ensure_relay_provider(),
		"tw2_direct": tw_prov,
		"tw2_relay":  tw_prov.ensure_relay_provider(),
	} {
		snap_asia := prov.riotAppQuotaSnapshot("asia.api.riotgames.com", now)
		if snap_asia.remaining != 36 {
			t.Fatalf("%s asia snapshot not merged across platforms/routes: got remaining=%d used=%d, want remaining=36", name, snap_asia.remaining, snap_asia.used)
		}
	}

	if snap_kr := root_prov.riotAppQuotaSnapshot("kr.api.riotgames.com", now); snap_kr.remaining != 93 {
		t.Fatalf("kr.api.riotgames.com should remain independent at 93, got %+v", snap_kr)
	}
	if snap_sea := tw_prov.riotAppQuotaSnapshot("sea.api.riotgames.com", now); snap_sea.used != 0 || snap_sea.remaining != snap_sea.limit {
		t.Fatalf("sea.api.riotgames.com should be unaffected (used=0, full limit), got %+v", snap_sea)
	}
	if snap_amer := na_prov.riotAppQuotaSnapshot("americas.api.riotgames.com", now); snap_amer.used != 0 || snap_amer.remaining != snap_amer.limit {
		t.Fatalf("americas.api.riotgames.com should be unaffected (used=0, full limit), got %+v", snap_amer)
	}
}

// Test_r350_p1_direct_fallback_from_relay_preserves_origin_platform 验证中转满额切回直连时保留原发起大区（如 euw1），不退回 kr 根实例。
func Test_r350_p1_direct_fallback_from_relay_preserves_origin_platform(t *testing.T) {
	_, root_prov, _ := r266Embedded(t)
	t.Cleanup(root_prov.closeSpecialistState)
	root_prov.identityDisk = newChampionDataCache(nil)
	root_prov.shared_relay_key_mode = riot_shared_key_different

	var direct_hosts []string
	var mu sync.Mutex
	root_prov.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/health" {
			return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		if req.URL.Host == "relay.example" {
			// 第一次预热把 euw1 中转的 europe 桶打满 100/100
			resp := r206RelayResponse(http.StatusOK, []byte(`[]`))
			resp.Header.Set("X-App-Rate-Limit", "100:120,20:1")
			resp.Header.Set("X-App-Rate-Limit-Count", "100:120,1:1")
			return resp, nil
		}
		mu.Lock()
		direct_hosts = append(direct_hosts, req.URL.Host)
		host_cnt := len(direct_hosts)
		mu.Unlock()
		var body string
		if strings.Contains(req.URL.Path, "/accounts/by-riot-id/") {
			body = `{"puuid":"euw1-direct-puuid","gameName":"Caps","tagLine":"EUW"}`
		} else {
			body = `["EUW1_9001"]`
		}
		resp := r206RelayResponse(http.StatusOK, []byte(body))
		resp.Header.Set("X-App-Rate-Limit", "100:120,20:1")
		resp.Header.Set("X-App-Rate-Limit-Count", strconv.Itoa(host_cnt)+":120,1:1")
		return resp, nil
	})}

	euw := root_prov.forPlatform("euw1")
	relay_ctx := context.WithValue(context.Background(), riotRouteKey{}, "relay")
	var warm []string
	if err := euw.get(relay_ctx, euw.clusterHost(), "/lol/match/v5/matches/by-puuid/warm/ids", nil, &warm); err != nil {
		t.Fatalf("warm euw1 relay failed: %v", err)
	}

	// 再次在 euw1 携带 relay 路由并发起需跨作用域重解 Riot ID 的 by-puuid 请求：
	// 中转已满 100/100，应单次溢出切回 euw1 直连（europe.api.riotgames.com），且身份落盘在 platform:euw1 而非 platform:kr！
	lookup_ctx := context.WithValue(relay_ctx, riotLookupIdentityKey{}, riotLookupIdentity{
		name:  "Caps",
		tag:   "EUW",
		puuid: "relay-old-puuid",
		scope: "relay",
	})
	var ids []string
	if err := euw.get(lookup_ctx, euw.clusterHost(), "/lol/match/v5/matches/by-puuid/relay-old-puuid/ids", nil, &ids); err != nil {
		t.Fatalf("euw1 relay->direct overflow failed: %v", err)
	}
	if len(ids) != 1 || ids[0] != "EUW1_9001" {
		t.Fatalf("unexpected match ids: %v", ids)
	}
	direct_ctx := riotPinnedIdentityContext(context.Background())
	euw_disk_key := euw.identityContextKey(direct_ctx, "account:caps#euw")
	kr_disk_key := root_prov.identityContextKey(direct_ctx, "account:caps#euw")
	root_prov.identityDisk.mu.Lock()
	_, has_euw := root_prov.identityDisk.entries[euw_disk_key]
	_, has_kr := root_prov.identityDisk.entries[kr_disk_key]
	root_prov.identityDisk.mu.Unlock()
	if !has_euw || has_kr {
		t.Fatalf("direct_fallback_from_relay lost euw1 platform scope: has_euw=%v has_kr=%v", has_euw, has_kr)
	}
}
