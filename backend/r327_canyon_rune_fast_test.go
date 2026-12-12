package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const r327RunesReforgedFixture = `[
	{
		"id": 8200,
		"key": "Sorcery",
		"name": "巫术",
		"icon": "perk-images/Styles/7202_Sorcery.png",
		"slots": [
			{"runes": [{"id": 8230, "name": "相位猛冲", "shortDesc": "加速", "icon": "perk-images/Styles/Sorcery/PhaseRush/PhaseRush.png"}]},
			{"runes": [{"id": 8226, "name": "法力流系带", "shortDesc": "法力", "icon": "perk-images/Styles/Sorcery/ManaflowBand/ManaflowBand.png"}]},
			{"runes": [{"id": 8210, "name": "超然", "shortDesc": "急速", "icon": "perk-images/Styles/Sorcery/Transcendence/Transcendence.png"}]},
			{"runes": [{"id": 8237, "name": "焦灼", "shortDesc": "灼烧", "icon": "perk-images/Styles/Sorcery/Scorch/Scorch.png"}]}
		]
	},
	{
		"id": 8400,
		"key": "Resolve",
		"name": "坚决",
		"icon": "perk-images/Styles/7204_Resolve.png",
		"slots": [
			{"runes": [{"id": 8437, "name": "不灭之握", "shortDesc": "基石", "icon": "perk-images/Styles/Resolve/GraspOfTheUndying/GraspOfTheUndying.png"}]},
			{"runes": [{"id": 8473, "name": "骸骨镀层", "shortDesc": "减伤", "icon": "perk-images/Styles/Resolve/BonePlating/BonePlating.png"}]},
			{"runes": [{"id": 8451, "name": "过度生长", "shortDesc": "生命", "icon": "perk-images/Styles/Resolve/Overgrowth/Overgrowth.png"}]}
		]
	}
]`

const r327OPGGStructuredWithRunesNoCounters = `{
	"data": {
		"summary": {
			"id": 13,
			"average_stats": {"play": 1200, "win_rate": 0.525, "pick_rate": 0.062, "ban_rate": 0.031},
			"positions": [
				{"name": "TOP", "stats": {"play": 900, "win_rate": 0.53, "role_rate": 0.75}},
				{"name": "MIDDLE", "stats": {"play": 300, "win_rate": 0.51, "role_rate": 0.25}}
			]
		},
		"summoner_spells": [{"ids": [4, 12], "play": 900, "win": 480, "pick_rate": 0.75}],
		"skill_masteries": [{"ids": ["Q", "E", "W"], "play": 850, "win": 455, "builds": [{"order": ["Q", "W", "E", "Q", "Q", "R"], "play": 850, "win": 455, "pick_rate": 0.71}]}],
		"starter_items": [{"ids": [1056, 2003], "play": 800, "win": 420, "pick_rate": 0.68}],
		"boots": [{"ids": [3020], "play": 700, "win": 370, "pick_rate": 0.62}],
		"core_items": [
			{"ids": [3040, 3157, 3089], "play": 600, "win": 330, "pick_rate": 0.52},
			{"ids": [3040, 3116, 3089], "play": 200, "win": 108, "pick_rate": 0.18}
		],
		"rune_pages": [
			{
				"id": 1,
				"primary_page_id": 8200,
				"secondary_page_id": 8400,
				"play": 820,
				"win": 440,
				"pick_rate": 0.68,
				"builds": [{
					"primary_page_id": 8200,
					"primary_rune_ids": [8230, 8226, 8210, 8237],
					"secondary_page_id": 8400,
					"secondary_rune_ids": [8473, 8451],
					"stat_mod_ids": [5008, 5008, 5001]
				}]
			}
		]
	},
	"meta": {"version": "16.17"}
}`

const r327CountersHTMLFixture = `<!doctype html><main><section>
<h3>劣势对抗</h3><div><ul>
<li><a href="/counters?target_champion=darius"><img alt="德莱厄斯" src="https://opgg-static.akamaized.net/meta/images/lol/16.17.1/champion/Darius.png"><strong>43.20%</strong><span>320 场</span></a></li>
<li><a href="/counters?target_champion=garen"><img alt="盖伦" src="https://opgg-static.akamaized.net/meta/images/lol/16.17.1/champion/Garen.png"><strong>45.10%</strong><span>210 场</span></a></li>
</ul></div>
<span>优势对抗</span><div><ul>
<li><a href="/counters?target_champion=jax"><img alt="贾克斯" src="https://opgg-static.akamaized.net/meta/images/lol/16.17.1/champion/Jax.png"><strong>56.40%</strong><span>410 场</span></a></li>
<li><a href="/counters?target_champion=riven"><img alt="锐雯" src="https://opgg-static.akamaized.net/meta/images/lol/16.17.1/champion/Riven.png"><strong>54.80%</strong><span>280 场</span></a></li>
</ul></div>
</section></main>`

func r327TestApp(t *testing.T, transport http.RoundTripper) *app {
	t.Helper()
	provider := newChampionProvider()
	provider.cache = newChampionDataCache(nil)
	provider.patch = "16.17.1"
	provider.liveSoftWait = 60 * time.Millisecond
	provider.championIDs["ryze"] = 13
	provider.championKeys["ryze"] = "Ryze"
	provider.championMeta[13] = championMetadata{ID: 13, Key: "Ryze", Slug: "ryze", NameZH: "瑞兹"}
	provider.championIDs["kaisa"] = 145
	provider.championKeys["kaisa"] = "Kaisa"
	provider.championMeta[145] = championMetadata{ID: 145, Key: "Kaisa", Slug: "kaisa", NameZH: "卡莎"}
	provider.championMeta[24] = championMetadata{ID: 24, Key: "Jax", Slug: "jax", NameZH: "贾克斯"}
	provider.championMeta[86] = championMetadata{ID: 86, Key: "Garen", Slug: "garen", NameZH: "盖伦"}
	provider.championMeta[92] = championMetadata{ID: 92, Key: "Riven", Slug: "riven", NameZH: "锐雯"}
	provider.championMeta[122] = championMetadata{ID: 122, Key: "Darius", Slug: "darius", NameZH: "德莱厄斯"}
	provider.championIDs["jax"] = 24
	provider.championIDs["garen"] = 86
	provider.championIDs["riven"] = 92
	provider.championIDs["darius"] = 122
	provider.static["item/3040.png"] = championAssetDescription{Name: "炽天使之拥"}
	provider.static["item/3157.png"] = championAssetDescription{Name: "中娅沙漏"}
	provider.static["item/3089.png"] = championAssetDescription{Name: "灭世者的死亡之帽"}
	provider.static["item/3116.png"] = championAssetDescription{Name: "瑞莱的冰晶节杖"}
	provider.client = &http.Client{Transport: transport}
	return &app{champions: provider}
}

// AC1 + AC3：慢依赖（top_players/counters/item_depths/qq101/abilities）阻塞时，
// 峡谷符文推荐立即可用；慢依赖返回后通过增量请求补齐，且与缓存命中同帧一致。
func TestR327CanyonRunesReturnBeforeSlowDependenciesAndEnrichIncrementally(t *testing.T) {
	slowRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseSlow := func() { releaseOnce.Do(func() { close(slowRelease) }) }
	defer releaseSlow()

	var countersStarted, depthsStarted atomic.Bool
	var topPlayersCalls, countersCalls, depthsCalls, abilityCalls atomic.Int64
	qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"3157_1_25.89_61.58","fifth_details":"3089_1_26.7_65.45","sixth_details":"3135_1_31.43_63.64"}`)
	depthPayload := string(opggItemDepthFixture())

	app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		switch {
		case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
			return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
		case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/13/TOP":
			return specialistTestResponse(req, http.StatusOK, r327OPGGStructuredWithRunesNoCounters)
		case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
			return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
		case req.URL.Host == dataDragonHost && strings.Contains(path, "/champion/Ryze.json"):
			abilityCalls.Add(1)
			select {
			case <-slowRelease:
				return specialistTestResponse(req, http.StatusOK, `{"data":{"Ryze":{"partype":"法力","spells":[{"id":"Q","name":"超负荷"},{"id":"W","name":"符文禁锢"},{"id":"E","name":"法术涌动"},{"id":"R","name":"曲境折跃"}]}}}`)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		case strings.Contains(path, "/leaderboards/"):
			topPlayersCalls.Add(1)
			select {
			case <-slowRelease:
				return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(championTopPlayer{Name: "SlowTop", Tagline: "KR1", Tier: "MASTER", Games: "100"}))
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		case strings.Contains(path, "/counters/"):
			countersCalls.Add(1)
			countersStarted.Store(true)
			select {
			case <-slowRelease:
				return specialistTestResponse(req, http.StatusOK, r327CountersHTMLFixture)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		case strings.Contains(path, "/build/"):
			depthsCalls.Add(1)
			depthsStarted.Store(true)
			select {
			case <-slowRelease:
				return specialistTestResponse(req, http.StatusOK, depthPayload)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		case req.URL.Host == qq101Host:
			select {
			case <-slowRelease:
				if path == qq101VersionPath {
					return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"226","name":"16.17"}]}`)
				}
				return specialistTestResponse(req, http.StatusOK, string(qqBuild))
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		default:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
	}))

	// 1. 慢依赖全部阻塞时发起主推荐请求：必须在短预算内立即返回可用符文与核心装。
	started := time.Now()
	rec := httptest.NewRecorder()
	app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
	elapsed := time.Since(started)
	if rec.Code != http.StatusOK {
		t.Fatalf("first recommendation status=%d body=%s", rec.Code, rec.Body.String())
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("runes recommendation blocked on slow dependencies: elapsed=%v", elapsed)
	}
	var first gameplayRecommendationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if len(first.Recommendations.Runes.OPGG) != 1 || first.Recommendations.Runes.OPGG[0].PrimaryStyleID != 8200 || len(first.Recommendations.Runes.OPGG[0].SelectedPerkIDs) < 6 {
		t.Fatalf("runes not ready on fast first response: %+v", first.Recommendations.Runes)
	}
	if len(first.Recommendations.Build.CoreOptions) != 2 || first.Recommendations.Build.CoreOptions[0].IDs[0] != 3040 {
		t.Fatalf("core build missing on first response: %+v", first.Recommendations.Build)
	}
	if !first.Recommendations.DetailsPending {
		t.Fatalf("expected detailsPending=true while slow dependencies are in flight")
	}
	if first.Recommendations.Build.ItemChainStatus != "pending" {
		t.Fatalf("itemChainStatus=%q, want pending", first.Recommendations.Build.ItemChainStatus)
	}
	if topPlayersCalls.Load() != 0 {
		t.Fatalf("live recommendation must skip unpositioned top_players HTML, calls=%d", topPlayersCalls.Load())
	}

	// 2. 释放慢依赖 gate，发起增量补齐请求：counters 与 item_depths 增量补齐，符文与核心装保持一致。
	releaseSlow()
	suppRec := httptest.NewRecorder()
	app.handleGameplayRecommendations(suppRec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
	if suppRec.Code != http.StatusOK {
		t.Fatalf("supplement recommendation status=%d body=%s", suppRec.Code, suppRec.Body.String())
	}
	var supplemented gameplayRecommendationsResponse
	if err := json.Unmarshal(suppRec.Body.Bytes(), &supplemented); err != nil {
		t.Fatal(err)
	}
	if supplemented.Recommendations.DetailsPending {
		t.Fatalf("expected detailsPending=false after slow dependencies settled")
	}
	if len(supplemented.Recommendations.Hero.WeakAgainst) != 2 || len(supplemented.Recommendations.Hero.StrongAgainst) != 2 {
		t.Fatalf("counters not enriched: %+v", supplemented.Recommendations.Hero)
	}
	if len(supplemented.Recommendations.Build.FourthOptions) == 0 || len(supplemented.Recommendations.Build.FifthOptions) == 0 || supplemented.Recommendations.Build.ItemChainStatus != "ready" || supplemented.Recommendations.Build.ItemSource != "OP.GG" {
		t.Fatalf("item depths not enriched from OP.GG: %+v", supplemented.Recommendations.Build)
	}
	if !reflect.DeepEqual(first.Recommendations.Runes.OPGG, supplemented.Recommendations.Runes.OPGG) {
		t.Fatalf("runes changed across incremental supplement:\nfirst=%+v\nsecond=%+v", first.Recommendations.Runes.OPGG, supplemented.Recommendations.Runes.OPGG)
	}
	if !reflect.DeepEqual(first.Recommendations.Build.CoreOptions, supplemented.Recommendations.Build.CoreOptions) {
		t.Fatalf("core options order changed across supplement")
	}
	if !countersStarted.Load() || !depthsStarted.Load() {
		t.Fatalf("expected background counters/depths fetches: counters=%v depths=%v", countersStarted.Load(), depthsStarted.Load())
	}

	// 3. 缓存命中时单次普通请求即同帧带齐全部数据，不重复发起 counters/depths 网络请求。
	beforeCounters, beforeDepths := countersCalls.Load(), depthsCalls.Load()
	cachedRec := httptest.NewRecorder()
	app.handleGameplayRecommendations(cachedRec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
	if cachedRec.Code != http.StatusOK {
		t.Fatalf("cached recommendation status=%d", cachedRec.Code)
	}
	var cached gameplayRecommendationsResponse
	if err := json.Unmarshal(cachedRec.Body.Bytes(), &cached); err != nil {
		t.Fatal(err)
	}
	if cached.Recommendations.DetailsPending || len(cached.Recommendations.Hero.WeakAgainst) != 2 || len(cached.Recommendations.Build.FourthOptions) == 0 {
		t.Fatalf("cached recommendation did not return full snapshot in same frame: %+v", cached.Recommendations)
	}
	if countersCalls.Load() != beforeCounters || depthsCalls.Load() != beforeDepths {
		t.Fatalf("cached recommendation repeated upstream fetches: counters %d->%d depths %d->%d", beforeCounters, countersCalls.Load(), beforeDepths, depthsCalls.Load())
	}
	_ = abilityCalls.Load()
}

// 要求 2：OP.GG 结构化 JSON counters 充足时，直接跳过 HTML 克制页抓取，不产生 1500ms 等待。
func TestR327SufficientJSONCountersSkipHTMLFetch(t *testing.T) {
	var countersHTMLCalls atomic.Int64
	payloadWithCounters := strings.Replace(
		r327OPGGStructuredWithRunesNoCounters,
		`"rune_pages": [`,
		`"counters": [
			{"champion_id": 122, "play": 300, "win": 120},
			{"champion_id": 86, "play": 260, "win": 115},
			{"champion_id": 24, "play": 400, "win": 230},
			{"champion_id": 92, "play": 310, "win": 175}
		], "rune_pages": [`,
		1,
	)
	app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		switch {
		case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
			return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
		case req.URL.Host == opggChampionHost:
			return specialistTestResponse(req, http.StatusOK, payloadWithCounters)
		case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
			return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
		case strings.Contains(path, "/counters/"):
			countersHTMLCalls.Add(1)
			return specialistTestResponse(req, http.StatusBadGateway, `{}`)
		case strings.Contains(path, "/build/"):
			return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
		case req.URL.Host == qq101Host:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		default:
			return specialistTestResponse(req, http.StatusOK, `{}`)
		}
	}))

	rec := httptest.NewRecorder()
	app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp gameplayRecommendationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if countersHTMLCalls.Load() != 0 {
		t.Fatalf("sufficient JSON counters still fetched HTML counters page: calls=%d", countersHTMLCalls.Load())
	}
	if resp.Recommendations.DetailsPending {
		t.Fatalf("expected detailsPending=false when JSON counters and fast item depths are ready")
	}
	if len(resp.Recommendations.Hero.WeakAgainst) != 2 || len(resp.Recommendations.Hero.StrongAgainst) != 2 {
		t.Fatalf("JSON counters missing: %+v", resp.Recommendations.Hero)
	}
	if resp.Recommendations.Hero.WeakAgainst[0].ChampionID != 122 || resp.Recommendations.Hero.StrongAgainst[0].ChampionID != 24 {
		t.Fatalf("JSON counters ordering changed: %+v", resp.Recommendations.Hero)
	}
}

// 要求 3：QQ101 80ms 就绪而 OP.GG item_depths 慢时，对局推荐不白等 1400ms，先用 QQ101 返回，
// 后台 OP.GG 完成后再通过增量升级为 OP.GG（或 OP.GG 失败时保持 QQ101）。
func TestR327FastQQ101ReturnsWithoutWaitingFullOPGGItemDepths(t *testing.T) {
	opggDepthRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(opggDepthRelease) }) }
	defer release()

	qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"3157_1_25.89_61.58","fifth_details":"3089_1_26.7_65.45","sixth_details":"3135_1_31.43_63.64"}`)
	payloadWithCounters := strings.Replace(
		r327OPGGStructuredWithRunesNoCounters,
		`"rune_pages": [`,
		`"counters": [{"champion_id":122,"play":100,"win":40},{"champion_id":86,"play":100,"win":44},{"champion_id":24,"play":100,"win":60},{"champion_id":92,"play":100,"win":55}], "rune_pages": [`,
		1,
	)

	app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		switch {
		case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
			return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
		case req.URL.Host == opggChampionHost:
			return specialistTestResponse(req, http.StatusOK, payloadWithCounters)
		case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
			return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
		case req.URL.Host == qq101Host && path == qq101VersionPath:
			return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"226","name":"16.17"}]}`)
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_build":
			return specialistTestResponse(req, http.StatusOK, string(qqBuild))
		case strings.Contains(path, "/build/"):
			select {
			case <-opggDepthRelease:
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		default:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
	}))

	started := time.Now()
	rec := httptest.NewRecorder()
	app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
	if rec.Code != http.StatusOK || time.Since(started) > 500*time.Millisecond {
		t.Fatalf("status=%d elapsed=%v", rec.Code, time.Since(started))
	}
	var first gameplayRecommendationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first.Recommendations.Build.ItemSource != "QQ101" || len(first.Recommendations.Build.FourthOptions) != 1 || !first.Recommendations.DetailsPending {
		t.Fatalf("expected immediate QQ101 fallback with pending OP.GG upgrade: %+v", first.Recommendations.Build)
	}

	release()
	suppRec := httptest.NewRecorder()
	app.handleGameplayRecommendations(suppRec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
	var upgraded gameplayRecommendationsResponse
	if err := json.Unmarshal(suppRec.Body.Bytes(), &upgraded); err != nil {
		t.Fatal(err)
	}
	if upgraded.Recommendations.DetailsPending || upgraded.Recommendations.Build.ItemSource != "OP.GG" || len(upgraded.Recommendations.Build.FourthOptions) == 0 {
		t.Fatalf("expected OP.GG depth upgrade after background completion: %+v", upgraded.Recommendations.Build)
	}
}

// AC2：top_players 同英雄同版本内存缓存命中不重复下载、并发去重、TTL 过期刷新、版本切换隔离、失败不锁死缓存。
func TestR327TopPlayersMemoryCacheTTLAndVersionIsolation(t *testing.T) {
	epoch := time.Unix(1_800_000_000, 0)
	var timeShift atomic.Int64
	var calls atomic.Int64
	var failMode atomic.Bool
	leaderboardGate := make(chan struct{})
	var gateOpen atomic.Bool

	provider := newChampionProvider()
	provider.cache = nil // 即使没有底层磁盘/HTTP缓存，解析结果内存缓存依然独立生效。
	provider.nowFunc = func() time.Time { return epoch.Add(time.Duration(timeShift.Load())) }
	provider.mu.Lock()
	provider.opggVersions = map[string]opggVersionCacheEntry{
		"KR|ranked": {version: "16.17", at: epoch},
	}
	provider.mu.Unlock()
	provider.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if !gateOpen.Load() {
			<-leaderboardGate
		}
		if failMode.Load() {
			return specialistTestResponse(req, http.StatusBadGateway, `{}`)
		}
		body := specialistLeaderboardBody(championTopPlayer{
			Name: fmt.Sprintf("TopPlayer%d", n), Tagline: "KR1", Tier: "MASTER", Games: "120",
		})
		return specialistTestResponse(req, http.StatusOK, body)
	})}

	// 1. 并发 4 次同英雄同分路同版本请求，singleflight 合并为 1 次 HTTP 下载。
	var wg sync.WaitGroup
	var resultsMu sync.Mutex
	results := make([][]championTopPlayer, 4)
	for i := 0; i < 4; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows := provider.loadTopPlayersForPosition(context.Background(), "viktor", "mid")
			resultsMu.Lock()
			results[i] = rows
			resultsMu.Unlock()
		}()
	}
	time.Sleep(25 * time.Millisecond)
	gateOpen.Store(true)
	close(leaderboardGate)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("concurrent top_players calls = %d, want 1", calls.Load())
	}
	for i, rows := range results {
		if len(rows) != 1 || rows[0].Name != "TopPlayer1" {
			t.Fatalf("worker %d rows=%+v", i, rows)
		}
	}
	// 修改返回切片不能污染缓存。
	results[0][0].Name = "Mutated"

	// 2. TTL 内再次读取直接命中内存缓存，不发 HTTP 请求。
	timeShift.Add(int64(topPlayersCacheTTL - time.Minute))
	cached := provider.loadTopPlayersForPosition(context.Background(), "viktor", "mid")
	if calls.Load() != 1 || len(cached) != 1 || cached[0].Name != "TopPlayer1" {
		t.Fatalf("cache hit mismatch: calls=%d rows=%+v", calls.Load(), cached)
	}

	// 3. 超过 TTL 后自动刷新。
	timeShift.Add(int64(2 * time.Minute))
	refreshed := provider.loadTopPlayersForPosition(context.Background(), "viktor", "mid")
	if calls.Load() != 2 || len(refreshed) != 1 || refreshed[0].Name != "TopPlayer2" {
		t.Fatalf("post-TTL refresh mismatch: calls=%d rows=%+v", calls.Load(), refreshed)
	}

	// 4. 版本更新后（16.17 -> 16.18）按同版本键隔离，触发新版本拉取。
	provider.mu.Lock()
	provider.opggVersions["KR|ranked"] = opggVersionCacheEntry{version: "16.18", at: provider.now()}
	provider.mu.Unlock()
	nextPatch := provider.loadTopPlayersForPosition(context.Background(), "viktor", "mid")
	if calls.Load() != 3 || len(nextPatch) != 1 || nextPatch[0].Name != "TopPlayer3" {
		t.Fatalf("version change should bust top_players cache: calls=%d rows=%+v", calls.Load(), nextPatch)
	}

	// 5. 网络失败不写长期缓存，恢复后可立即拉取成功。
	failMode.Store(true)
	if failed := provider.loadTopPlayersForPosition(context.Background(), "ahri", "mid"); len(failed) != 0 {
		t.Fatalf("expected nil on upstream 502, got=%+v", failed)
	}
	failMode.Store(false)
	recovered := provider.loadTopPlayersForPosition(context.Background(), "ahri", "mid")
	if len(recovered) != 1 || calls.Load() != 5 {
		t.Fatalf("failed top_players must not poison cache: calls=%d rows=%+v", calls.Load(), recovered)
	}
}

// AC2 + 要求 4：预热 /versions 与 ddragon 必要数据成功可复用、预热失败不影响后续推荐；
// ARAM 并行拉取 ddragon 且不被技能详情阻塞。
func TestR327StartupWarmupAndARAMParallelDDragon(t *testing.T) {
	t.Run("预热成功被后续峡谷与ARAM复用", func(t *testing.T) {
		var mu sync.Mutex
		counts := map[string]int{}
		catalogBody := r327MinimalCatalogJSON()
		app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			key := req.URL.Host + req.URL.Path
			mu.Lock()
			counts[key]++
			mu.Unlock()
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(req.URL.Path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
			case req.URL.Host == dataDragonHost && req.URL.Path == "/api/versions.json":
				return specialistTestResponse(req, http.StatusOK, `["16.17.1"]`)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(req.URL.Path, "/champion.json"):
				return specialistTestResponse(req, http.StatusOK, catalogBody)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(req.URL.Path, "/item.json"):
				return specialistTestResponse(req, http.StatusOK, `{"data":{"3040":{"name":"炽天使之拥","gold":{"total":2900,"purchasable":true},"image":{"full":"3040.png"}}}}`)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(req.URL.Path, "/summoner.json"):
				return specialistTestResponse(req, http.StatusOK, `{"data":{"SummonerFlash":{"key":"4","name":"闪现","image":{"full":"SummonerFlash.png"}}}}`)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(req.URL.Path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		// 模拟冷启动状态：清空 patch 和 static。
		app.champions.mu.Lock()
		app.champions.patch = ""
		app.champions.static = make(map[string]championAssetDescription)
		app.champions.mu.Unlock()

		app.champions.warmRecommendationStartupData(context.Background())

		mu.Lock()
		rankedVerBefore := counts[opggChampionHost+"/api/KR/champions/ranked/versions"]
		aramVerBefore := counts[opggChampionHost+"/api/KR/champions/aram/versions"]
		ddItemBefore := counts[dataDragonHost+"/cdn/16.17.1/data/zh_CN/item.json"]
		mu.Unlock()
		if rankedVerBefore != 1 || aramVerBefore != 1 || ddItemBefore != 1 {
			t.Fatalf("startup warmup missing targets: rankedVer=%d aramVer=%d ddItem=%d", rankedVerBefore, aramVerBefore, ddItemBefore)
		}

		// 再次读取版本和静态描述应直接命中内存缓存，不重复请求网络。
		vRanked, err := app.champions.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if err != nil || vRanked != "16.17" {
			t.Fatalf("ranked version=%q err=%v", vRanked, err)
		}
		vARAM, err := app.champions.loadOPGGLatestVersion(context.Background(), opggModeSpecs["aram"])
		if err != nil || vARAM != "16.17" {
			t.Fatalf("aram version=%q err=%v", vARAM, err)
		}
		if _, err := app.champions.loadStaticDescriptions(context.Background()); err != nil {
			t.Fatalf("static descriptions err=%v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if counts[opggChampionHost+"/api/KR/champions/ranked/versions"] != 1 ||
			counts[opggChampionHost+"/api/KR/champions/aram/versions"] != 1 ||
			counts[dataDragonHost+"/cdn/16.17.1/data/zh_CN/item.json"] != 1 {
			t.Fatalf("warmed entries were re-fetched: %v", counts)
		}
	})

	t.Run("预热全部失败不影响后续推荐正常加载", func(t *testing.T) {
		var failWarmup atomic.Bool
		failWarmup.Store(true)
		payloadWithCounters := strings.Replace(
			r327OPGGStructuredWithRunesNoCounters,
			`"rune_pages": [`,
			`"counters": [{"champion_id":122,"play":100,"win":40},{"champion_id":86,"play":100,"win":44},{"champion_id":24,"play":100,"win":60},{"champion_id":92,"play":100,"win":55}], "rune_pages": [`,
			1,
		)
		app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if failWarmup.Load() {
				return specialistTestResponse(req, http.StatusServiceUnavailable, `{}`)
			}
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(req.URL.Path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
			case req.URL.Host == opggChampionHost:
				return specialistTestResponse(req, http.StatusOK, payloadWithCounters)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(req.URL.Path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
			case strings.Contains(req.URL.Path, "/build/"):
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))

		// 预热失败不能 panic，也不能阻止后续恢复。
		app.champions.warmRecommendationStartupData(context.Background())

		failWarmup.Store(false)
		rec := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("post-failed-warmup recommendation status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp gameplayRecommendationsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Recommendations.Runes.OPGG) != 1 || len(resp.Recommendations.Build.CoreOptions) != 2 {
			t.Fatalf("post-failed-warmup recommendation incomplete: %+v", resp.Recommendations)
		}
	})

	t.Run("ARAM并行拉取ddragon静态资源且不被技能描述慢请求阻塞", func(t *testing.T) {
		abilityRelease := make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(abilityRelease) })

		var ddInFlight, ddMaxInFlight atomic.Int64
		aramPayload := strings.Replace(r327OPGGStructuredWithRunesNoCounters, `"id": 13,`, `"id": 145,`, 1)
		app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/aram/145/none":
				return specialistTestResponse(req, http.StatusOK, aramPayload)
			case req.URL.Host == dataDragonHost && strings.Contains(path, "/champion/Kaisa.json"):
				select {
				case <-abilityRelease:
					return specialistTestResponse(req, http.StatusOK, `{"data":{"Kaisa":{"partype":"法力","spells":[{"id":"Q","name":"艾卡西亚暴雨"},{"id":"W","name":"虚空索敌"},{"id":"E","name":"极限超载"},{"id":"R","name":"猎手本能"}]}}}`)
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case req.URL.Host == dataDragonHost:
				cur := ddInFlight.Add(1)
				for {
					peak := ddMaxInFlight.Load()
					if cur <= peak || ddMaxInFlight.CompareAndSwap(peak, cur) {
						break
					}
				}
				defer ddInFlight.Add(-1)
				time.Sleep(40 * time.Millisecond)
				if strings.HasSuffix(path, "/runesReforged.json") {
					return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
				}
				if strings.HasSuffix(path, "/item.json") {
					return specialistTestResponse(req, http.StatusOK, `{"data":{"3040":{"name":"炽天使之拥","gold":{"total":2900,"purchasable":true},"image":{"full":"3040.png"}}}}`)
				}
				if strings.HasSuffix(path, "/summoner.json") {
					return specialistTestResponse(req, http.StatusOK, `{"data":{"SummonerFlash":{"key":"4","name":"闪现","image":{"full":"SummonerFlash.png"}}}}`)
				}
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		// 清空 static 以验证冷启动并行加载 item/summoner/runesReforged。
		app.champions.mu.Lock()
		app.champions.static = make(map[string]championAssetDescription)
		app.champions.mu.Unlock()

		started := time.Now()
		rec := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=145&position=other&queueId=450&gameMode=ARAM&mapId=12", nil))
		elapsed := time.Since(started)
		if rec.Code != http.StatusOK {
			t.Fatalf("aram recommendation status=%d body=%s", rec.Code, rec.Body.String())
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("ARAM recommendation blocked on slow ddragon ability description: elapsed=%v", elapsed)
		}
		var resp gameplayRecommendationsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Recommendations.Runes.OPGG) != 1 || len(resp.Recommendations.Build.CoreOptions) != 2 {
			t.Fatalf("ARAM recommendation incomplete: %+v", resp.Recommendations)
		}
		if ddMaxInFlight.Load() < 2 {
			t.Fatalf("expected parallel ddragon fetches in ARAM cold start, maxInFlight=%d", ddMaxInFlight.Load())
		}
	})
}

// 要求 5：慢依赖全部网络失败时，降级行为与改动前一致（保留符文与核心装，itemChainStatus 收敛为 unavailable）。
func TestR327SlowDependenciesAllFailDegradesGracefully(t *testing.T) {
	slowRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(slowRelease) }) }
	defer release()

	app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		switch {
		case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
			return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
		case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/13/TOP":
			return specialistTestResponse(req, http.StatusOK, r327OPGGStructuredWithRunesNoCounters)
		case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
			return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
		case strings.Contains(path, "/counters/"), strings.Contains(path, "/build/"), req.URL.Host == qq101Host:
			select {
			case <-slowRelease:
				return specialistTestResponse(req, http.StatusBadGateway, `{}`)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		default:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
	}))

	rec := httptest.NewRecorder()
	app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("first status=%d", rec.Code)
	}
	var first gameplayRecommendationsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if len(first.Recommendations.Runes.OPGG) != 1 || !first.Recommendations.DetailsPending {
		t.Fatalf("first response unexpected: %+v", first.Recommendations)
	}

	release()
	suppRec := httptest.NewRecorder()
	app.handleGameplayRecommendations(suppRec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
	if suppRec.Code != http.StatusOK {
		t.Fatalf("supplement status=%d", suppRec.Code)
	}
	var final gameplayRecommendationsResponse
	if err := json.Unmarshal(suppRec.Body.Bytes(), &final); err != nil {
		t.Fatal(err)
	}
	if final.Recommendations.DetailsPending {
		t.Fatalf("expected detailsPending=false once failed background tasks settle")
	}
	if final.Recommendations.Build.ItemChainStatus != "unavailable" {
		t.Fatalf("itemChainStatus=%q, want unavailable", final.Recommendations.Build.ItemChainStatus)
	}
	if len(final.Recommendations.Runes.OPGG) != 1 || len(final.Recommendations.Build.CoreOptions) != 2 {
		t.Fatalf("degraded response lost core runes/build: %+v", final.Recommendations)
	}
}

func r327MinimalCatalogJSON() string {
	var entries []string
	for i := 1; i <= 110; i++ {
		name := fmt.Sprintf("Champ%d", i)
		entries = append(entries, fmt.Sprintf(`%q:{"id":%q,"key":"%d","name":"英雄%d","title":"称号%d","image":{"full":"%s.png"}}`, name, name, i, i, i, name))
	}
	return `{"version":"16.17.1","data":{` + strings.Join(entries, ",") + `}}`
}
