package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR328T46OPGGRSCLargePayloadParseZeroTripsCircuitAndSkipsSoftWait 验证：
// 1. OP.GG RSC 返回 HTTP 200 大响应体（>50 KiB）却解析出 fields==0 && rows==0 时，计入 recordOPGGItemDepthParseZero；
// 2. 连续 3 次后熔断，后续峡谷对局推荐直接跳过 200ms 软等（不发 RSC 请求、不报 opgg_item_depths_deferred）并立即消费 QQ101 深度；
// 3. TTL 到期后熔断自动恢复。
func TestR328T46OPGGRSCLargePayloadParseZeroTripsCircuitAndSkipsSoftWait(t *testing.T) {
	epoch := time.Unix(1_800_000_000, 0)
	var timeShift atomic.Int64
	nowFn := func() time.Time { return epoch.Add(time.Duration(timeShift.Load())) }

	var rscCalls atomic.Int64
	var rscValid atomic.Bool
	// 模拟 OP.GG 改版移除 "depth_" 字段后的大体积 HTTP 200 RSC 响应（>50 KiB，fields=0, rows=0）。
	largeNoDepthRSC := `1:["$","main",null,{"build":"` + strings.Repeat("A", (60<<10)) + `"}]`
	qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"6333_1_28.5_56.2","fifth_details":"3026_1_24.3_59.1","sixth_details":"3156_1_19.2_58.0"}`)

	app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		switch {
		case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
			return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
		case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
			return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
		case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
			return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
		case req.URL.Host == qq101Host && path == qq101VersionPath:
			return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_build":
			return specialistTestResponse(req, http.StatusOK, string(qqBuild))
		case req.URL.Host == opggPageHost && strings.Contains(path, "/build/"):
			rscCalls.Add(1)
			if rscValid.Load() {
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			}
			return specialistTestResponse(req, http.StatusOK, largeNoDepthRSC)
		default:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
	}))
	provider := app.champions
	provider.nowFunc = nowFn
	provider.cache.now = nowFn
	provider.liveSoftWait = 400 * time.Millisecond

	var diagMu sync.Mutex
	var events []map[string]any
	provider.diag = func(event map[string]any) {
		diagMu.Lock()
		events = append(events, event)
		diagMu.Unlock()
	}

	// 前 2 次大响应体 fields=0 && rows=0 计入窗口但未熔断；第 3 次触发熔断。
	for idx, champ := range []string{"fiora", "jax", "garen"} {
		_, _, err := provider.loadOPGGDepthRows(t.Context(), champ, "top", "emerald_plus", "16.24", epoch)
		if !isOPGGDepthParseError(err) {
			t.Fatalf("call %d (%s) expected parse error, got %v", idx+1, champ, err)
		}
		wantOpen := idx+1 >= opggItemDepthBreakerMinConsec
		if got := provider.opggItemDepthCircuitOpen("emerald_plus", "16.24"); got != wantOpen {
			t.Fatalf("call %d circuitOpen=%v, want %v", idx+1, got, wantOpen)
		}
	}

	diagMu.Lock()
	var parsedZeroEvents []map[string]any
	for _, ev := range events {
		if ev["event"] == "opgg_item_depths_parsed_zero" {
			parsedZeroEvents = append(parsedZeroEvents, ev)
		}
	}
	events = nil
	diagMu.Unlock()
	if len(parsedZeroEvents) != 3 {
		t.Fatalf("expected 3 opgg_item_depths_parsed_zero events, got %d", len(parsedZeroEvents))
	}
	if parsedZeroEvents[2]["fields"] != 0 || parsedZeroEvents[2]["rows"] != 0 || parsedZeroEvents[2]["circuit_open"] != true {
		t.Fatalf("3rd parsed_zero event mismatch: %#v", parsedZeroEvents[2])
	}

	// 熔断打开后进入对局推荐：0 次 RSC 网络请求、直接跳过 400ms 软等、立即消费 QQ101 深度。
	beforeCalls := rscCalls.Load()
	liveCtx := context.WithValue(t.Context(), liveRecommendationLoadKey{}, true)
	started := time.Now()
	detail, err := provider.loadDetail(liveCtx, "ranked", "fiora", "top", "emerald_plus")
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("live loadDetail under open circuit err=%v", err)
	}
	if rscCalls.Load() != beforeCalls {
		t.Fatalf("open circuit must not fetch OP.GG RSC: calls %d -> %d", beforeCalls, rscCalls.Load())
	}
	if elapsed >= 250*time.Millisecond {
		t.Fatalf("open circuit must skip soft-wait budget (400ms), actual elapsed=%v", elapsed)
	}
	if detail.Build.ItemSource != "QQ101" || len(detail.Build.FourthItems) == 0 || detail.DetailsPending {
		t.Fatalf("expected immediate QQ101 item depths without pending: source=%q fourth=%d pending=%v", detail.Build.ItemSource, len(detail.Build.FourthItems), detail.DetailsPending)
	}

	diagMu.Lock()
	sawSkipped, sawDeferred := false, false
	for _, ev := range events {
		if ev["event"] == "opgg_item_depths_skipped" && ev["circuit_open"] == true {
			sawSkipped = true
		}
		if ev["event"] == "opgg_item_depths_deferred" {
			sawDeferred = true
		}
	}
	diagMu.Unlock()
	if !sawSkipped || sawDeferred {
		t.Fatalf("expected skipped=true deferred=false under open circuit, got skipped=%v deferred=%v", sawSkipped, sawDeferred)
	}

	// TTL 到期后熔断关闭，恢复正常解析。
	timeShift.Add(int64(opggItemDepthBreakerTTL + time.Second))
	rscValid.Store(true)
	rows, _, err := provider.loadOPGGDepthRows(t.Context(), "riven", "top", "emerald_plus", "16.24", epoch)
	if err != nil || len(rows[4]) == 0 {
		t.Fatalf("expected recovery after TTL, rows=%#v err=%v", rows, err)
	}
}

// TestR328T46OPGGRSCColdChampionEmptyPageDoesNotTripCircuit 验证冷门英雄真实空页（小体积或带无样本标记）不会误熔断。
func TestR328T46OPGGRSCColdChampionEmptyPageDoesNotTripCircuit(t *testing.T) {
	epoch := time.Unix(1_800_000_000, 0)
	var bodyMode atomic.Int32
	const (
		coldSmall = 0
		coldLarge = 1
		validPage = 2
	)
	smallEmpty := `1:["$","div",null,{"children":"empty"}]`
	largeEmptySample := `1:["$","section",null,{"notice":"数据不足，暂无该位置样本","shell":"` + strings.Repeat("S", 60<<10) + `"}]`

	provider := newChampionProvider()
	provider.cache = newChampionDataCache(nil)
	provider.cache.now = func() time.Time { return epoch }
	provider.nowFunc = func() time.Time { return epoch }
	provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch bodyMode.Load() {
		case coldLarge:
			return specialistTestResponse(req, http.StatusOK, largeEmptySample)
		case validPage:
			return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
		default:
			return specialistTestResponse(req, http.StatusOK, smallEmpty)
		}
	})}

	// 1. 连续 5 次小体积冷门空页不触发熔断。
	bodyMode.Store(coldSmall)
	for _, champ := range []string{"ryze", "ahri", "lux", "yasuo", "zed"} {
		if _, _, err := provider.loadOPGGDepthRows(t.Context(), champ, "support", "emerald_plus", "16.24", epoch); !isOPGGDepthParseError(err) {
			t.Fatalf("small cold empty %s err=%v", champ, err)
		}
	}
	if provider.opggItemDepthCircuitOpen("emerald_plus", "16.24") {
		t.Fatal("small cold champion empty pages must not trip circuit")
	}

	// 2. 连续 5 次带“数据不足”标记的大外壳冷门空页同样不触发熔断。
	bodyMode.Store(coldLarge)
	for _, champ := range []string{"garen", "fiora", "jax", "riven", "darius"} {
		if _, _, err := provider.loadOPGGDepthRows(t.Context(), champ, "adc", "emerald_plus", "16.24", epoch); !isOPGGDepthParseError(err) {
			t.Fatalf("large empty-sample %s err=%v", champ, err)
		}
	}
	if provider.opggItemDepthCircuitOpen("emerald_plus", "16.24") {
		t.Fatal("large empty-sample cold pages must not trip circuit")
	}

	// 3. 随后热门英雄照常请求并成功返回深度。
	bodyMode.Store(validPage)
	rows, _, err := provider.loadOPGGDepthRows(t.Context(), "fiora", "top", "emerald_plus", "16.24", epoch)
	if err != nil || len(rows[4]) == 0 {
		t.Fatalf("popular champion blocked after cold empty pages: rows=%#v err=%v", rows, err)
	}
}

// TestR328T46DDragonTimeoutCooldownSkipsSupplementTenSecondWait 验证：
// 同一 Data Dragon 资源超时后进入短冷却（负缓存），短时间内的 supplement 补拉 0ms 短路不重等 10s；
// 冷却过期后自动恢复。
func TestR328T46DDragonTimeoutCooldownSkipsSupplementTenSecondWait(t *testing.T) {
	epoch := time.Unix(1_800_000_000, 0)
	var timeShift atomic.Int64
	nowFn := func() time.Time { return epoch.Add(time.Duration(timeShift.Load())) }

	var itemCalls atomic.Int64
	var itemHealthy atomic.Bool

	provider := newChampionProvider()
	provider.cache = newChampionDataCache(nil)
	provider.cache.now = nowFn
	provider.nowFunc = nowFn
	provider.ddragonCooldownTTL = 2 * time.Minute
	provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == dataDragonHost && strings.HasSuffix(req.URL.Path, "/item.json") {
			itemCalls.Add(1)
			if !itemHealthy.Load() {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return specialistTestResponse(req, http.StatusOK, `{"data":{"3074":{"name":"贪欲九头蛇","image":{"full":"3074.png"}}}}`)
		}
		return specialistTestResponse(req, http.StatusNotFound, `{}`)
	})}

	// 1. 首次拉取超时（50ms）触发短冷却。
	firstCtx, firstCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer firstCancel()
	_, err := provider.fetch(firstCtx, dataDragonHost, "/cdn/16.24.1/data/zh_CN/item.json", nil, championJSONMax, "application/json")
	if err == nil {
		t.Fatal("expected timeout error on initial ddragon fetch")
	}
	if itemCalls.Load() != 1 {
		t.Fatalf("expected 1 upstream attempt, got %d", itemCalls.Load())
	}

	// 2. 2 秒后的 supplement 补拉即便有 10 秒上下文超时预算，也必须 0 次网络请求立即短路返回。
	timeShift.Add(int64(2 * time.Second))
	suppCtx, suppCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer suppCancel()
	started := time.Now()
	_, err = provider.fetch(suppCtx, dataDragonHost, "/cdn/16.24.1/data/zh_CN/item.json", nil, championJSONMax, "application/json")
	elapsed := time.Since(started)
	if !errors.Is(err, errDDragonResourceCooldown) {
		t.Fatalf("expected errDDragonResourceCooldown, got %v", err)
	}
	if itemCalls.Load() != 1 {
		t.Fatalf("cooldown must suppress repeated ddragon request: calls=%d", itemCalls.Load())
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("supplement during cooldown waited too long: %v", elapsed)
	}

	// 3. 冷却窗口到期后自动恢复，网络正常即可拉取成功。
	timeShift.Add(int64(2*time.Minute + time.Second))
	itemHealthy.Store(true)
	data, err := provider.fetch(t.Context(), dataDragonHost, "/cdn/16.24.1/data/zh_CN/item.json", nil, championJSONMax, "application/json")
	if err != nil || !strings.Contains(string(data), "贪欲九头蛇") || itemCalls.Load() != 2 {
		t.Fatalf("expected recovery after cooldown: err=%v calls=%d data=%s", err, itemCalls.Load(), string(data))
	}
}

// TestR328T46DDragonTimeoutFallsBackToLocalCacheImmediately 验证：
// 当本地磁盘/缓存存在旧副本（stale）时，ddragon 超时后首次与冷却期内的后续请求均立即走本地缓存兜底。
func TestR328T46DDragonTimeoutFallsBackToLocalCacheImmediately(t *testing.T) {
	epoch := time.Unix(1_800_000_000, 0)
	var timeShift atomic.Int64
	nowFn := func() time.Time { return epoch.Add(time.Duration(timeShift.Load())) }

	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, championDataCacheDirectory), 0o700); err != nil {
		t.Fatal(err)
	}
	store := trackTestStore(t, &localStore{root: root})
	cache := newChampionDataCache(store)
	cache.now = nowFn

	const itemPath = "/cdn/16.24.1/data/zh_CN/item.json"
	const cachedBody = `{"data":{"6333":{"name":"死亡之舞","image":{"full":"6333.png"}}}}`
	key := championCacheKey(dataDragonHost, itemPath, "", "application/json")
	if _, err := cache.load(t.Context(), key, 24*time.Hour, 7*24*time.Hour, true, func(context.Context) ([]byte, error) {
		return []byte(cachedBody), nil
	}); err != nil {
		t.Fatalf("seed disk cache failed: %v", err)
	}
	r274Flush(t, cache)

	// 模拟重启（新建 cache 仅剩磁盘副本）且推进 25 小时（已过 24h TTL，仍在 7d StaleUntil 内）。
	timeShift.Add(int64(25 * time.Hour))
	restartedCache := newChampionDataCache(store)
	restartedCache.now = nowFn

	var upstreamCalls atomic.Int64
	provider := newChampionProvider()
	provider.cache = restartedCache
	provider.nowFunc = nowFn
	provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}

	// 1. 首次刷新超时 -> 立即走磁盘 stale 缓存兜底返回，且写入短冷却。
	firstCtx, firstCancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer firstCancel()
	data, err := provider.fetch(firstCtx, dataDragonHost, itemPath, nil, championJSONMax, "application/json")
	if err != nil || !strings.Contains(string(data), "死亡之舞") {
		t.Fatalf("expected immediate stale fallback on timeout: err=%v data=%s", err, string(data))
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected 1 upstream attempt, got %d", upstreamCalls.Load())
	}

	// 2. 冷却期内 2 秒后 supplement 再次请求 -> 0 次网络请求，立即走本地缓存兜底。
	timeShift.Add(int64(2 * time.Second))
	suppCtx, suppCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer suppCancel()
	started := time.Now()
	data2, err := provider.fetch(suppCtx, dataDragonHost, itemPath, nil, championJSONMax, "application/json")
	if err != nil || !strings.Contains(string(data2), "死亡之舞") {
		t.Fatalf("expected immediate cached fallback during cooldown: err=%v data=%s", err, string(data2))
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("cooldown fallback must not trigger upstream request: calls=%d", upstreamCalls.Load())
	}
	if time.Since(started) >= 200*time.Millisecond {
		t.Fatalf("cooldown local fallback took too long: %v", time.Since(started))
	}
}

// TestR328T46DDragonWarmupBudgetAbilityCooldownAndHextechSkip 验证：
// 1. warmRecommendationAssets 预热默认超时从 10s 降至 4s；
// 2. 单英雄技能描述失败后进入 3 分钟负缓存冷却，冷却内不重复请求，到期后恢复；
// 3. 海斗模式（hextech-aram / KIWI）跳过 warmRecommendationAssets；
// 4. 并发访问冷却表与 RSC 熔断器满足 -race 安全。
func TestR328T46DDragonWarmupBudgetAbilityCooldownAndHextechSkip(t *testing.T) {
	if ddragonDefaultWarmTimeout != 4*time.Second {
		t.Fatalf("ddragonDefaultWarmTimeout=%v, want 4s", ddragonDefaultWarmTimeout)
	}

	t.Run("单英雄技能描述失败冷却窗口与恢复", func(t *testing.T) {
		epoch := time.Unix(1_800_000_000, 0)
		var timeShift atomic.Int64
		nowFn := func() time.Time { return epoch.Add(time.Duration(timeShift.Load())) }
		var abilityCalls atomic.Int64
		var healthy atomic.Bool

		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.cache.now = nowFn
		provider.nowFunc = nowFn
		provider.patch = "16.24.1"
		provider.championKeys["fiora"] = "Fiora"
		provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == dataDragonHost && strings.Contains(req.URL.Path, "/champion/Fiora.json") {
				abilityCalls.Add(1)
				if !healthy.Load() {
					return specialistTestResponse(req, http.StatusGatewayTimeout, `{}`)
				}
				return specialistTestResponse(req, http.StatusOK, `{"data":{"Fiora":{"partype":"法力","spells":[
					{"id":"FioraQ","name":"破空斩","description":"突刺","image":{"full":"FioraQ.png"}},
					{"id":"FioraW","name":"劳伦特心眼刀","description":"格挡","image":{"full":"FioraW.png"}},
					{"id":"FioraE","name":"夺命连刺","description":"连击","image":{"full":"FioraE.png"}},
					{"id":"FioraR","name":"无双挑战","description":"破绽","image":{"full":"FioraR.png"}}
				]}}}`)
			}
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		})}

		if _, err := provider.loadChampionAbilityDescriptions(t.Context(), "fiora"); err == nil {
			t.Fatal("expected initial ability fetch error")
		}
		if abilityCalls.Load() != 1 {
			t.Fatalf("expected 1 ability attempt, got %d", abilityCalls.Load())
		}
		// 冷却内重查：0 次新增请求。
		timeShift.Add(int64(30 * time.Second))
		if _, err := provider.loadChampionAbilityDescriptions(t.Context(), "fiora"); !errors.Is(err, errDDragonResourceCooldown) {
			t.Fatalf("expected cooldown error, got %v", err)
		}
		if abilityCalls.Load() != 1 {
			t.Fatalf("ability cooldown must prevent repeated fetches: calls=%d", abilityCalls.Load())
		}
		// 冷却过期后自动恢复。
		timeShift.Add(int64(ddragonAbilityCooldown + time.Second))
		healthy.Store(true)
		abilities, err := provider.loadChampionAbilityDescriptions(t.Context(), "fiora")
		if err != nil || abilities["Q"].Name != "破空斩" || abilityCalls.Load() != 2 {
			t.Fatalf("expected ability recovery: err=%v q=%+v calls=%d", err, abilities["Q"], abilityCalls.Load())
		}
	})

	t.Run("海斗模式跳过warmRecommendationAssets不触发ddragon预热", func(t *testing.T) {
		var abilityCalls atomic.Int64
		hexPayload := strings.Replace(r328FioraOPGGStructuredFixture, `"id": 114,`, `"id": 145,`, 1)
		app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
			case req.URL.Host == opggChampionHost && strings.Contains(path, "/champions/"):
				return specialistTestResponse(req, http.StatusOK, hexPayload)
			case req.URL.Host == dataDragonHost && strings.Contains(path, "/champion/"):
				abilityCalls.Add(1)
				return specialistTestResponse(req, http.StatusGatewayTimeout, `{}`)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))

		rec := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=145&position=other&queueId=2400&gameMode=KIWI&mapId=12", nil))
		// 给任何意外后台 goroutine 极短调度机会
		time.Sleep(30 * time.Millisecond)
		if abilityCalls.Load() != 0 {
			t.Fatalf("hextech-aram must skip warmRecommendationAssets, got ability calls=%d", abilityCalls.Load())
		}
		if rec.Code == http.StatusOK {
			var resp gameplayRecommendationsResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("并发冷却表读写与RSC熔断竞态安全", func(t *testing.T) {
		epoch := time.Unix(1_800_000_000, 0)
		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.cache.now = func() time.Time { return epoch }
		provider.nowFunc = func() time.Time { return epoch }
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 30; i++ {
					key := "v1|ddragon|/cdn/16.24.1/data/zh_CN/item.json||application/json"
					if (id+i)%3 == 0 {
						provider.recordDDragonResourceCooldown(key, time.Minute)
					} else if (id+i)%3 == 1 {
						_ = provider.ddragonResourceInCooldown(key)
					} else {
						provider.clearDDragonResourceCooldown(key)
					}
					_ = isOPGGItemDepthStructuralDrift([]byte(strings.Repeat("x", 52<<10)), "", nil)
				}
			}(g)
		}
		wg.Wait()
	})
}
