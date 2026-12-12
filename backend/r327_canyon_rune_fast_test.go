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
		var order []string
		catalogBody := r327MinimalCatalogJSON()
		app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			key := req.URL.Host + req.URL.Path
			mu.Lock()
			counts[key]++
			order = append(order, key)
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
		orderCopy := append([]string(nil), order...)
		mu.Unlock()
		if rankedVerBefore != 1 || aramVerBefore != 1 || ddItemBefore != 1 {
			t.Fatalf("startup warmup missing targets: rankedVer=%d aramVer=%d ddItem=%d", rankedVerBefore, aramVerBefore, ddItemBefore)
		}
		// 返工 2（建议 3）：aram/versions 必须排在峡谷 ranked/versions、catalog 与 static 之后。
		idxOf := func(target string) int {
			for i, item := range orderCopy {
				if item == target {
					return i
				}
			}
			return -1
		}
		rankedIdx := idxOf(opggChampionHost + "/api/KR/champions/ranked/versions")
		catalogIdx := idxOf(dataDragonHost + "/cdn/16.17.1/data/zh_CN/champion.json")
		itemIdx := idxOf(dataDragonHost + "/cdn/16.17.1/data/zh_CN/item.json")
		aramIdx := idxOf(opggChampionHost + "/api/KR/champions/aram/versions")
		if rankedIdx < 0 || catalogIdx < 0 || itemIdx < 0 || aramIdx < 0 ||
			!(rankedIdx < catalogIdx && catalogIdx < aramIdx && itemIdx < aramIdx) {
			t.Fatalf("expected aram/versions last after ranked/catalog/static, order=%v", orderCopy)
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

// 返工 1/2（问题 1 + 问题 4）：慢依赖失败在 15s 只读收敛窗口内，所有 supplement 读取同一收敛结果；
// 普通请求可随时重试恢复，supplement 在 15s 窗口到期后清除失败态并重试恢复。
func TestR327SlowDependenciesFailThenRecoverOnNextRequestAndSupplement(t *testing.T) {
	runCase := func(t *testing.T, recoverWithSupplement bool) {
		t.Helper()
		slowRelease := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(slowRelease) }) }
		defer release()

		epoch := time.Unix(1_800_000_000, 0)
		var clockShift atomic.Int64
		var failSlow atomic.Bool
		failSlow.Store(true)
		var countersCalls, depthsCalls atomic.Int64
		app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/13/TOP":
				return specialistTestResponse(req, http.StatusOK, r327OPGGStructuredWithRunesNoCounters)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
			case strings.Contains(path, "/counters/"):
				countersCalls.Add(1)
				if failSlow.Load() {
					select {
					case <-slowRelease:
						return specialistTestResponse(req, http.StatusBadGateway, `{}`)
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				return specialistTestResponse(req, http.StatusOK, r327CountersHTMLFixture)
			case strings.Contains(path, "/build/"):
				depthsCalls.Add(1)
				if failSlow.Load() {
					select {
					case <-slowRelease:
						return specialistTestResponse(req, http.StatusBadGateway, `{}`)
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			case req.URL.Host == qq101Host:
				if failSlow.Load() {
					select {
					case <-slowRelease:
						return specialistTestResponse(req, http.StatusBadGateway, `{}`)
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		app.champions.nowFunc = func() time.Time { return epoch.Add(time.Duration(clockShift.Load())) }

		// 1. 首次推荐：慢依赖超时挂后台，符文立即可用。
		rec1 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if rec1.Code != http.StatusOK {
			t.Fatalf("first status=%d", rec1.Code)
		}
		var first gameplayRecommendationsResponse
		if err := json.Unmarshal(rec1.Body.Bytes(), &first); err != nil {
			t.Fatal(err)
		}
		if !first.Recommendations.DetailsPending {
			t.Fatalf("expected detailsPending=true on first response")
		}

		// 2. 慢依赖全部失败，第 1 次 supplement=1 立即收敛。
		release()
		rec2 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
		if rec2.Code != http.StatusOK {
			t.Fatalf("first supplement status=%d", rec2.Code)
		}
		var settled gameplayRecommendationsResponse
		if err := json.Unmarshal(rec2.Body.Bytes(), &settled); err != nil {
			t.Fatal(err)
		}
		if settled.Recommendations.DetailsPending || settled.Recommendations.Build.ItemChainStatus != "unavailable" {
			t.Fatalf("expected settled degraded response, got pending=%v status=%q", settled.Recommendations.DetailsPending, settled.Recommendations.Build.ItemChainStatus)
		}

		// 3. 上游恢复正常：
		// - 若是 supplement：窗口内必须读到同一收敛态不重发，窗口到期（>15s）后清除并重试恢复；
		// - 若是普通请求：窗口内即可立即重试恢复，不被负缓存锁死。
		failSlow.Store(false)
		if recoverWithSupplement {
			countersBefore := countersCalls.Load()
			depthsBefore := depthsCalls.Load()
			recWindow := httptest.NewRecorder()
			app.handleGameplayRecommendations(recWindow, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
			var inWindow gameplayRecommendationsResponse
			if err := json.Unmarshal(recWindow.Body.Bytes(), &inWindow); err != nil {
				t.Fatal(err)
			}
			if inWindow.Recommendations.DetailsPending || inWindow.Recommendations.Build.ItemChainStatus != "unavailable" {
				t.Fatalf("in-window supplement should read settled failure without pending, got pending=%v status=%q", inWindow.Recommendations.DetailsPending, inWindow.Recommendations.Build.ItemChainStatus)
			}
			if countersCalls.Load() != countersBefore || depthsCalls.Load() != depthsBefore {
				t.Fatalf("in-window supplement re-fired failed upstream calls: counters %d->%d depths %d->%d", countersBefore, countersCalls.Load(), depthsBefore, depthsCalls.Load())
			}
			// 推进时钟越过 15s 失败收敛窗口，验证窗口到期后清除并重试恢复。
			clockShift.Add(int64(liveEnrichmentFailTTL + time.Second))
		}

		recoverURL := "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11"
		if recoverWithSupplement {
			recoverURL += "&supplement=1"
		}
		rec3 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec3, httptest.NewRequest(http.MethodGet, recoverURL, nil))
		if rec3.Code != http.StatusOK {
			t.Fatalf("recover status=%d", rec3.Code)
		}
		var recovered gameplayRecommendationsResponse
		if err := json.Unmarshal(rec3.Body.Bytes(), &recovered); err != nil {
			t.Fatal(err)
		}
		// 若 counters 在后台刚拉完，补一次 supplement 读取最终合入结果。
		if recovered.Recommendations.DetailsPending {
			rec4 := httptest.NewRecorder()
			app.handleGameplayRecommendations(rec4, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
			if rec4.Code != http.StatusOK {
				t.Fatalf("post-recover supplement status=%d", rec4.Code)
			}
			var finalRecovered gameplayRecommendationsResponse
			if err := json.Unmarshal(rec4.Body.Bytes(), &finalRecovered); err != nil {
				t.Fatal(err)
			}
			recovered = finalRecovered
		}
		if recovered.Recommendations.DetailsPending {
			t.Fatalf("recovered response still pending: build=%+v hero=%+v countersCalls=%d depthsCalls=%d", recovered.Recommendations.Build, recovered.Recommendations.Hero, countersCalls.Load(), depthsCalls.Load())
		}
		if recovered.Recommendations.Build.ItemChainStatus != "ready" || len(recovered.Recommendations.Build.FourthOptions) == 0 {
			t.Fatalf("item depths did not recover after upstream recovery: %+v", recovered.Recommendations.Build)
		}
		if len(recovered.Recommendations.Hero.WeakAgainst) != 2 || len(recovered.Recommendations.Hero.StrongAgainst) != 2 {
			t.Fatalf("counters did not recover after upstream recovery: %+v", recovered.Recommendations.Hero)
		}
		if countersCalls.Load() < 2 || depthsCalls.Load() < 2 {
			t.Fatalf("expected retry fetches after failure: counters=%d depths=%d", countersCalls.Load(), depthsCalls.Load())
		}
	}

	t.Run("普通请求窗口内立即重试恢复", func(t *testing.T) { runCase(t, false) })
	t.Run("supplement窗口内收敛且到期后清除重试恢复", func(t *testing.T) { runCase(t, true) })

	t.Run("仅返回StrongAgainst的对位回退不被丢弃", func(t *testing.T) {
		// 高分段 challenger HTML 失败后回退到 emerald_plus 结构化 JSON，若仅返回 StrongAgainst（无 WeakAgainst）不得被丢弃。
		emeraldStrongOnlyJSON := strings.Replace(
			r327OPGGStructuredWithRunesNoCounters,
			`"rune_pages": [`,
			`"counters": [
				{"champion_id": 24, "play": 400, "win": 240},
				{"champion_id": 92, "play": 310, "win": 180}
			], "rune_pages": [`,
			1,
		)
		app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
			case req.URL.Host == opggChampionHost && req.URL.Query().Get("tier") == "emerald_plus":
				return specialistTestResponse(req, http.StatusOK, emeraldStrongOnlyJSON)
			case req.URL.Host == opggChampionHost:
				return specialistTestResponse(req, http.StatusOK, r327OPGGStructuredWithRunesNoCounters)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
			case strings.Contains(path, "/counters/"):
				return specialistTestResponse(req, http.StatusBadGateway, `{}`)
			case strings.Contains(path, "/build/"):
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		rec1 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&tier=challenger", nil))
		rec2 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&tier=challenger&supplement=1", nil))
		var resp gameplayRecommendationsResponse
		if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Recommendations.Hero.StrongAgainst) != 2 || resp.Recommendations.Hero.StrongAgainst[0].ChampionID != 24 {
			t.Fatalf("strong-only counters were dropped: %+v", resp.Recommendations.Hero)
		}
	})
}

// 返工 1（问题 4）：JSON counters 跳过 HTML 只作用于对局快显路径（isLive），
// 英雄详情页（!isLive）保持原有抓取并按 HTML 克制页口径覆盖的行为不变。
func TestR327NonLiveChampionDetailKeepsHTMLCountersEvenWhenJSONSufficient(t *testing.T) {
	var countersHTMLCalls atomic.Int64
	// JSON 中的对位排序与 HTML 故意不同，验证 !isLive 仍按 HTML 覆盖，而 isLive 跳过 HTML。
	payloadWithCounters := strings.Replace(
		r327OPGGStructuredWithRunesNoCounters,
		`"rune_pages": [`,
		`"counters": [
			{"champion_id": 86, "play": 20, "win": 4},
			{"champion_id": 122, "play": 300, "win": 120},
			{"champion_id": 92, "play": 20, "win": 18},
			{"champion_id": 24, "play": 400, "win": 230}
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
			return specialistTestResponse(req, http.StatusOK, r327CountersHTMLFixture)
		case strings.Contains(path, "/build/"):
			return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
		case strings.Contains(path, "/leaderboards/"):
			return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(championTopPlayer{Name: "DetailTop", Tagline: "KR1", Tier: "MASTER", Games: "100"}))
		default:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
	}))

	// 1. isLive（对局推荐）：JSON 充足，跳过 HTML。
	liveRec := httptest.NewRecorder()
	app.handleGameplayRecommendations(liveRec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
	if liveRec.Code != http.StatusOK {
		t.Fatalf("live status=%d", liveRec.Code)
	}
	if countersHTMLCalls.Load() != 0 {
		t.Fatalf("isLive should skip HTML counters when JSON is sufficient, got calls=%d", countersHTMLCalls.Load())
	}

	// 2. !isLive（英雄详情页）：仍抓取 HTML 并以 HTML 排序口径（Darius 122 劣势第一、Jax 24 优势第一）覆盖。
	detail, err := app.champions.loadDetail(context.Background(), "ranked", "ryze", "top", "emerald_plus")
	if err != nil {
		t.Fatalf("non-live loadDetail err=%v", err)
	}
	if countersHTMLCalls.Load() != 1 {
		t.Fatalf("!isLive must keep HTML counters fetch, got calls=%d", countersHTMLCalls.Load())
	}
	if len(detail.Counters.WeakAgainst) != 2 || detail.Counters.WeakAgainst[0].ChampionID != 122 ||
		len(detail.Counters.StrongAgainst) != 2 || detail.Counters.StrongAgainst[0].ChampionID != 24 {
		t.Fatalf("!isLive counters did not preserve HTML ordering: %+v", detail.Counters)
	}
}

// 返工 1/2（问题 5 + 建议 5）：OP.GG 深度已成功时不因慢 QQ101 误设 DetailsPending；
// 拆独立子 context 后无用的 qq101Build 及时取消，而超过 200ms 到达的 qq101Positions 独立保活不丢弃；
// trackDepths 重入立即调用 cancel。
func TestR327OPGGDepthReadyNoPendingForSlowQQ101AndLatePositionsRetained(t *testing.T) {
	qqRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseQQ := func() { releaseOnce.Do(func() { close(qqRelease) }) }
	defer releaseQQ()
	qqBuildCanceled := make(chan struct{}, 1)

	qqPositionsBody := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：2.1_54.0_0.31_T1_2_87#SUPPORT：0.5_49.5_0.1_T5_30_13"}`)
	qqBuildBody := qq101FieldFixture(t, "18087", `{"forth_details":"3157_1_25.89_61.58","fifth_details":"3089_1_26.7_65.45"}`)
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
		case strings.Contains(path, "/build/"):
			return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
		case req.URL.Host == qq101Host:
			if path == qq101VersionPath {
				return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"226","name":"16.17"}]}`)
			}
			select {
			case <-qqRelease:
				if strings.HasSuffix(path, "_build") {
					return specialistTestResponse(req, http.StatusOK, string(qqBuildBody))
				}
				return specialistTestResponse(req, http.StatusOK, string(qqPositionsBody))
			case <-req.Context().Done():
				if strings.HasSuffix(path, "_build") {
					select {
					case qqBuildCanceled <- struct{}{}:
					default:
					}
				}
				return nil, req.Context().Err()
			}
		default:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
	}))

	// 1. OP.GG 深度和 JSON counters 均快速成功，仅 QQ101 阻塞 -> DetailsPending 必须为 false！
	rec1 := httptest.NewRecorder()
	app.handleGameplayRecommendations(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("first status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var first gameplayRecommendationsResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first.Recommendations.DetailsPending {
		t.Fatalf("OP.GG depth already ready, must not set detailsPending=true for slow QQ101")
	}
	if first.Recommendations.Build.ItemSource != "OP.GG" || first.Recommendations.Build.ItemChainStatus != "ready" {
		t.Fatalf("unexpected build: %+v", first.Recommendations.Build)
	}

	// 1.5 返工 2（建议 5）：OP.GG 已就绪时，无用的 qq101Build 必须在释放 qqRelease 前及时取消，不占满 8s。
	select {
	case <-qqBuildCanceled:
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("expected unused qq101Build context to cancel promptly once OP.GG depth is ready")
	}

	// 2. 释放慢 QQ101：独立的 qq101Positions 子 context 保持存活并后台落库，后续请求可合并出偏门分路 support。
	releaseQQ()
	enrichKey := liveRecommendationEnrichmentKey("ranked", "ryze", "top", "emerald_plus")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if entry := app.champions.getLiveEnrichment(enrichKey); entry != nil {
			if pos, _, ok := entry.completedQQ101Positions(); ok && len(pos) > 0 {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	rec2 := httptest.NewRecorder()
	app.handleGameplayRecommendations(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
	var second gameplayRecommendationsResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	hasSupport := false
	for _, p := range second.Recommendations.Positions {
		if p.Position == "support" {
			hasSupport = true
			break
		}
	}
	if !hasSupport {
		t.Fatalf("late qq101Positions result was dropped, positions=%+v", second.Recommendations.Positions)
	}

	// 3. 验证 trackDepths 重入时立即调用 cancel，避免 8s 上下文泄漏。
	entry := &liveRecommendationEnrichment{done: make(chan struct{}), expiresAt: time.Now().Add(time.Minute)}
	ch1 := make(chan opggItemDepthResult, 1)
	ch2 := make(chan opggItemDepthResult, 1)
	var cancel1Called, cancel2Called atomic.Bool
	entry.trackDepths(ch1, func() { cancel1Called.Store(true) }, time.Now)
	entry.trackDepths(ch2, func() { cancel2Called.Store(true) }, time.Now)
	if !cancel2Called.Load() {
		t.Fatalf("re-entrant trackDepths did not invoke cancel immediately")
	}
	ch1 <- opggItemDepthResult{err: nil}
	close(ch1)
	entry.waitDone(context.Background(), time.Second)
	if !cancel1Called.Load() {
		t.Fatalf("first trackDepths cancel was not invoked on completion")
	}
}

// 返工 1（问题 6）：topPlayers singleflight 只用 slug|pos 去重，冷启动版本漂移不击穿；写缓存时再绑定最新版本号。
func TestR327TopPlayersSingleflightKeyIgnoresColdVersionDrift(t *testing.T) {
	epoch := time.Unix(1_800_000_000, 0)
	var calls atomic.Int64
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	provider := newChampionProvider()
	provider.cache = nil
	provider.nowFunc = func() time.Time { return epoch }
	provider.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(championTopPlayer{
			Name: "ColdShared", Tagline: "KR1", Tier: "MASTER", Games: "150",
		}))
	})}

	var wg sync.WaitGroup
	var rowsMu sync.Mutex
	var rows1, rows2 []championTopPlayer
	wg.Add(1)
	go func() {
		defer wg.Done()
		loaded := provider.loadTopPlayersForPosition(context.Background(), "viktor", "mid")
		rowsMu.Lock()
		rows1 = loaded
		rowsMu.Unlock()
	}()
	<-started

	// 在途期间 OP.GG /versions 返回并写入 16.17，随后第二个请求进来。
	provider.mu.Lock()
	provider.opggVersions = map[string]opggVersionCacheEntry{
		"KR|ranked": {version: "16.17", at: epoch},
	}
	provider.mu.Unlock()

	wg.Add(1)
	go func() {
		defer wg.Done()
		loaded := provider.loadTopPlayersForPosition(context.Background(), "viktor", "mid")
		rowsMu.Lock()
		rows2 = loaded
		rowsMu.Unlock()
	}()
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("version drift broke singleflight dedup: calls=%d, want 1", calls.Load())
	}
	if len(rows1) != 1 || len(rows2) != 1 || rows1[0].Name != "ColdShared" || rows2[0].Name != "ColdShared" {
		t.Fatalf("unexpected shared rows: rows1=%+v rows2=%+v", rows1, rows2)
	}
	// 写缓存时应已绑定到最新版本号 16.17，下次直接命中缓存。
	cached := provider.loadTopPlayersForPosition(context.Background(), "viktor", "mid")
	if calls.Load() != 1 || len(cached) != 1 || cached[0].Name != "ColdShared" {
		t.Fatalf("finished write did not bind latest version 16.17: calls=%d rows=%+v", calls.Load(), cached)
	}
}

// 返工 1（问题 7）：连接后的推荐预热放进 maybeStartupPrefetch 空闲窗口，全部失败后冷却到期允许重试。
func TestR327IdleStartupPrefetchWarmupAndRetryAfterFailure(t *testing.T) {
	epoch := time.Unix(1_800_000_000, 0)
	var timeShift atomic.Int64
	var failAll atomic.Bool
	failAll.Store(true)
	var versionCalls atomic.Int64

	provider := newChampionProvider()
	provider.cache = newChampionDataCache(nil)
	provider.nowFunc = func() time.Time { return epoch.Add(time.Duration(timeShift.Load())) }
	provider.startupWarmCooldown = 30 * time.Second
	catalogBody := r327MinimalCatalogJSON()
	provider.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodHead {
			return specialistTestResponse(req, http.StatusOK, "")
		}
		if req.URL.Host == opggChampionHost && strings.HasSuffix(req.URL.Path, "/versions") {
			versionCalls.Add(1)
		}
		if failAll.Load() {
			return specialistTestResponse(req, http.StatusServiceUnavailable, `{}`)
		}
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
	})}

	client := &LCUClient{}
	a := &app{
		lcu:             client,
		connected:       true,
		identityReady:   true,
		champions:       provider,
		refreshRequests: make(chan struct{}, 2),
	}
	a.gameplayFlow.client, a.gameplayFlow.phase = client, "Lobby"

	// 1. 空闲未满 10s 不触发推荐预热。
	a.maybeStartupPrefetch(client, epoch)
	a.maybeStartupPrefetch(client, epoch.Add(9*time.Second))
	time.Sleep(25 * time.Millisecond)
	if versionCalls.Load() != 0 {
		t.Fatalf("warmup triggered before 10s idle window: calls=%d", versionCalls.Load())
	}

	// 2. 空闲满 10s 触发预热（全部失败），不应永久耗尽。
	a.maybeStartupPrefetch(client, epoch.Add(10*time.Second))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		provider.startupWarmMu.Lock()
		failed := !provider.startupWarmInFlight && !provider.startupWarmFailedAt.IsZero()
		provider.startupWarmMu.Unlock()
		if failed {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if provider.recommendationStartupWarmed() {
		t.Fatalf("failed warmup must not mark startupWarmDone=true")
	}

	// 3. 冷却期内不重复触发；网络恢复并越过冷却期后可重试成功。
	failAll.Store(false)
	beforeRetry := versionCalls.Load()
	a.maybeStartupPrefetch(client, epoch.Add(20*time.Second))
	time.Sleep(25 * time.Millisecond)
	if versionCalls.Load() != beforeRetry {
		t.Fatalf("warmup retried before cooldown elapsed")
	}

	timeShift.Add(int64(45 * time.Second))
	a.maybeStartupPrefetch(client, epoch.Add(45*time.Second))
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !provider.recommendationStartupWarmed() {
		time.Sleep(15 * time.Millisecond)
	}
	if !provider.recommendationStartupWarmed() {
		t.Fatalf("warmup did not recover on retry after cooldown")
	}
	if v, err := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"]); err != nil || v != "16.17" {
		t.Fatalf("retried warmup did not populate version cache: v=%q err=%v", v, err)
	}
}

// 返工 2（问题 1）：15s 只读失败收敛窗口在并发 supplement 与两轮 supplement（快失败 + 超 4s 慢失败）下
// 保持收敛一致，不重发失败请求、不误返回 pending；部分成功+部分失败时窗口到期清除失败项并恢复。
func TestR327FailedEnrichmentReadOnlyWindowConcurrentAndTwoRoundSupplement(t *testing.T) {
	t.Run("并发supplement共享收敛态不重发失败请求", func(t *testing.T) {
		slowRelease := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(slowRelease) }) }
		defer release()

		var countersCalls, depthsCalls, qqBuildCalls atomic.Int64
		app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/13/TOP":
				return specialistTestResponse(req, http.StatusOK, r327OPGGStructuredWithRunesNoCounters)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
			case strings.Contains(path, "/counters/"):
				countersCalls.Add(1)
				select {
				case <-slowRelease:
					return specialistTestResponse(req, http.StatusBadGateway, `{}`)
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case strings.Contains(path, "/build/"):
				depthsCalls.Add(1)
				select {
				case <-slowRelease:
					return specialistTestResponse(req, http.StatusBadGateway, `{}`)
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case req.URL.Host == qq101Host:
				if path == qq101VersionPath {
					return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"226","name":"16.17"}]}`)
				}
				if strings.HasSuffix(path, "_build") {
					qqBuildCalls.Add(1)
				}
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

		// 首次请求挂起三个慢依赖。
		rec1 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if rec1.Code != http.StatusOK {
			t.Fatalf("first status=%d", rec1.Code)
		}

		// 同时发起 4 路并发 supplement=1，在途期间放行失败，所有并发请求必须读取同一收敛态且不重发上游。
		const workers = 4
		var wg sync.WaitGroup
		results := make([]gameplayRecommendationsResponse, workers)
		codes := make([]int, workers)
		var resMu sync.Mutex
		started := make(chan struct{}, workers)
		for i := 0; i < workers; i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				started <- struct{}{}
				rec := httptest.NewRecorder()
				app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
				var parsed gameplayRecommendationsResponse
				_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
				resMu.Lock()
				codes[idx] = rec.Code
				results[idx] = parsed
				resMu.Unlock()
			}()
		}
		for i := 0; i < workers; i++ {
			<-started
		}
		time.Sleep(25 * time.Millisecond)
		release()
		wg.Wait()

		for i := 0; i < workers; i++ {
			if codes[i] != http.StatusOK {
				t.Fatalf("worker %d status=%d", i, codes[i])
			}
			if results[i].Recommendations.DetailsPending || results[i].Recommendations.Build.ItemChainStatus != "unavailable" {
				t.Fatalf("worker %d did not converge cleanly: pending=%v status=%q", i, results[i].Recommendations.DetailsPending, results[i].Recommendations.Build.ItemChainStatus)
			}
		}
		if countersCalls.Load() != 1 || depthsCalls.Load() != 1 || qqBuildCalls.Load() > 2 {
			t.Fatalf("concurrent supplements re-fired failed upstreams: counters=%d depths=%d qqBuild=%d", countersCalls.Load(), depthsCalls.Load(), qqBuildCalls.Load())
		}
	})

	t.Run("两轮supplement快失败加慢失败不丢收敛态且不误返pending", func(t *testing.T) {
		countersRelease := make(chan struct{})
		depthsRelease := make(chan struct{})
		var countersOnce, depthsOnce sync.Once
		releaseCounters := func() { countersOnce.Do(func() { close(countersRelease) }) }
		releaseDepths := func() { depthsOnce.Do(func() { close(depthsRelease) }) }
		defer releaseCounters()
		defer releaseDepths()

		var countersCalls, depthsCalls atomic.Int64
		app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/13/TOP":
				return specialistTestResponse(req, http.StatusOK, r327OPGGStructuredWithRunesNoCounters)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
			case strings.Contains(path, "/counters/"):
				countersCalls.Add(1)
				select {
				case <-countersRelease:
					return specialistTestResponse(req, http.StatusBadGateway, `{}`)
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case strings.Contains(path, "/build/"):
				depthsCalls.Add(1)
				select {
				case <-depthsRelease:
					return specialistTestResponse(req, http.StatusBadGateway, `{}`)
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case req.URL.Host == qq101Host:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		// 缩短 supplement 等待预算以复现「counters 很快失败，item_depths 超过 4s 才失败」的两轮补齐。
		app.champions.liveSupplementWait = 70 * time.Millisecond

		rec1 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if rec1.Code != http.StatusOK {
			t.Fatalf("first status=%d", rec1.Code)
		}

		// counters 很快失败，item_depths 仍在途 -> 第 1 轮 supplement=1 超时返回 DetailsPending=true，不得清零 counters 失败标记。
		releaseCounters()
		time.Sleep(25 * time.Millisecond)
		recRound1 := httptest.NewRecorder()
		app.handleGameplayRecommendations(recRound1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
		var round1 gameplayRecommendationsResponse
		if err := json.Unmarshal(recRound1.Body.Bytes(), &round1); err != nil {
			t.Fatal(err)
		}
		if !round1.Recommendations.DetailsPending {
			t.Fatalf("round 1 supplement expected DetailsPending=true while depths still in flight")
		}
		if countersCalls.Load() != 1 {
			t.Fatalf("round 1 supplement should not re-fire failed counters: calls=%d", countersCalls.Load())
		}

		// item_depths 超过首轮等待后最终失败 -> 第 2 轮 supplement=1 必须读到 counters 与 depths 双收敛，不得重发 counters 或误返 pending。
		releaseDepths()
		recRound2 := httptest.NewRecorder()
		app.handleGameplayRecommendations(recRound2, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
		var round2 gameplayRecommendationsResponse
		if err := json.Unmarshal(recRound2.Body.Bytes(), &round2); err != nil {
			t.Fatal(err)
		}
		if round2.Recommendations.DetailsPending || round2.Recommendations.Build.ItemChainStatus != "unavailable" {
			t.Fatalf("round 2 supplement should settle without pending: pending=%v status=%q", round2.Recommendations.DetailsPending, round2.Recommendations.Build.ItemChainStatus)
		}
		if countersCalls.Load() != 1 || depthsCalls.Load() != 1 {
			t.Fatalf("two-round supplement re-fired failed upstreams: counters=%d depths=%d", countersCalls.Load(), depthsCalls.Load())
		}
	})

	t.Run("部分成功部分失败窗口到期后仅清除失败项并重试恢复", func(t *testing.T) {
		slowRelease := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(slowRelease) }) }
		defer release()

		epoch := time.Unix(1_800_000_000, 0)
		var clockShift atomic.Int64
		var failDepths atomic.Bool
		failDepths.Store(true)
		var countersCalls, depthsCalls atomic.Int64
		app := r327TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.17"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/13/TOP":
				return specialistTestResponse(req, http.StatusOK, r327OPGGStructuredWithRunesNoCounters)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r327RunesReforgedFixture)
			case strings.Contains(path, "/counters/"):
				countersCalls.Add(1)
				select {
				case <-slowRelease:
					return specialistTestResponse(req, http.StatusOK, r327CountersHTMLFixture)
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case strings.Contains(path, "/build/"):
				depthsCalls.Add(1)
				if failDepths.Load() {
					select {
					case <-slowRelease:
						return specialistTestResponse(req, http.StatusBadGateway, `{}`)
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			case req.URL.Host == qq101Host:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		app.champions.nowFunc = func() time.Time { return epoch.Add(time.Duration(clockShift.Load())) }

		rec1 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		release()

		// counters 成功、depths 失败 -> entry 保持 5 分钟成功缓存，depthsFailed 保持 15s 只读窗口。
		rec2 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
		var settled gameplayRecommendationsResponse
		if err := json.Unmarshal(rec2.Body.Bytes(), &settled); err != nil {
			t.Fatal(err)
		}
		if settled.Recommendations.DetailsPending || len(settled.Recommendations.Hero.WeakAgainst) != 2 || settled.Recommendations.Build.ItemChainStatus != "unavailable" {
			t.Fatalf("unexpected partial settle: pending=%v weak=%d status=%q", settled.Recommendations.DetailsPending, len(settled.Recommendations.Hero.WeakAgainst), settled.Recommendations.Build.ItemChainStatus)
		}

		// 窗口到期后，仅 depthsFailed 被清除并重试恢复，成功的 counters 继续复用不重发。
		failDepths.Store(false)
		clockShift.Add(int64(liveEnrichmentFailTTL + time.Second))
		rec3 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec3, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=13&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
		var recovered gameplayRecommendationsResponse
		if err := json.Unmarshal(rec3.Body.Bytes(), &recovered); err != nil {
			t.Fatal(err)
		}
		if recovered.Recommendations.Build.ItemChainStatus != "ready" || len(recovered.Recommendations.Hero.WeakAgainst) != 2 {
			t.Fatalf("partial recovery failed: status=%q weak=%d", recovered.Recommendations.Build.ItemChainStatus, len(recovered.Recommendations.Hero.WeakAgainst))
		}
		if countersCalls.Load() != 1 || depthsCalls.Load() != 2 {
			t.Fatalf("expected counters reused once and depths retried once: counters=%d depths=%d", countersCalls.Load(), depthsCalls.Load())
		}
	})
}

// 返工 2（问题 2）：客户端停在大厅无任何 phaseChanges 时，空闲预热异步失败后必须通过回调唤醒
// syncPhaseTimers 重排冷却定时器，冷却到期后自动重试并预热成功。
func TestR327ConnectedSessionIdleWarmupFailureReschedulesRetryInLobby(t *testing.T) {
	t.Run("大厅静止异步失败后自动重排定时器并重试成功", func(t *testing.T) {
		var failAll atomic.Bool
		failAll.Store(true)
		var rankedCalls atomic.Int64
		firstAttemptFailed := make(chan struct{}, 1)

		lcuServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"summonerId":1}`))
		}))
		defer lcuServer.Close()

		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.startupWarmCooldown = 80 * time.Millisecond
		catalogBody := r327MinimalCatalogJSON()
		provider.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodHead {
				return specialistTestResponse(req, http.StatusOK, "")
			}
			if req.URL.Host == opggChampionHost && strings.HasSuffix(req.URL.Path, "/ranked/versions") {
				rankedCalls.Add(1)
			}
			if failAll.Load() {
				if req.URL.Host == opggChampionHost && strings.HasSuffix(req.URL.Path, "/aram/versions") {
					select {
					case firstAttemptFailed <- struct{}{}:
					default:
					}
				}
				return specialistTestResponse(req, http.StatusServiceUnavailable, `{}`)
			}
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
		})}

		a := r175App(t)
		a.champions = provider
		client := &LCUClient{baseURL: lcuServer.URL, token: "fixture", http: lcuServer.Client(), region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
		a.lcu = client
		a.connected = true
		a.identityReady = true
		a.startupPrefetchDone = true
		a.startupConnectionsWarmed = true
		// 距满 10s 空闲仅剩 25ms，让首个 startupIdleTick 迅速触发。
		a.startupIdleAt = time.Now().Add(-10*time.Second + 25*time.Millisecond)
		a.gameplayFlow.client, a.gameplayFlow.phase = client, "Lobby"

		ctx, cancel := context.WithCancel(t.Context())
		sessionDone := make(chan struct{})
		go func() {
			defer close(sessionDone)
			_ = a.runConnectedSession(ctx, client)
		}()
		defer func() {
			cancel()
			select {
			case <-sessionDone:
			case <-time.After(2 * time.Second):
			}
		}()

		// 1. 等待首次异步预热失败落盘。
		select {
		case <-firstAttemptFailed:
		case <-time.After(2 * time.Second):
			t.Fatalf("first idle warmup never ran")
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			provider.startupWarmMu.Lock()
			settledFail := !provider.startupWarmInFlight && !provider.startupWarmFailedAt.IsZero()
			provider.startupWarmMu.Unlock()
			if settledFail {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if provider.recommendationStartupWarmed() {
			t.Fatalf("failed warmup must not mark warmed")
		}

		// 2. 模拟网络恢复，且期间不触发任何 phaseChanges；等待失败回调重排的定时器自动触发重试。
		failAll.Store(false)
		retryDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(retryDeadline) && !provider.recommendationStartupWarmed() {
			time.Sleep(15 * time.Millisecond)
		}
		if !provider.recommendationStartupWarmed() {
			t.Fatalf("lobby idle warmup did not automatically retry after failure without phaseChanges, rankedCalls=%d", rankedCalls.Load())
		}
		if rankedCalls.Load() < 2 {
			t.Fatalf("expected at least 2 ranked version warmup attempts, got %d", rankedCalls.Load())
		}
		if v, err := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"]); err != nil || v != "16.17" {
			t.Fatalf("auto-retried warmup did not populate cache: v=%q err=%v", v, err)
		}
	})

	t.Run("异步预热panic时仍复位在途标记并触发失败回调", func(t *testing.T) {
		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			panic("simulated warmup transport panic")
		})}
		failedCalled := make(chan struct{}, 1)
		if !provider.warmRecommendationStartupAsync(time.Now(), func() {
			select {
			case failedCalled <- struct{}{}:
			default:
			}
		}) {
			t.Fatalf("expected warmRecommendationStartupAsync to start")
		}
		select {
		case <-failedCalled:
		case <-time.After(2 * time.Second):
			t.Fatalf("onFailed callback not invoked after panic")
		}
		provider.startupWarmMu.Lock()
		inFlight := provider.startupWarmInFlight
		failedAt := provider.startupWarmFailedAt
		provider.startupWarmMu.Unlock()
		if inFlight || failedAt.IsZero() {
			t.Fatalf("panic left startupWarm state wedged: inFlight=%v failedAt=%v", inFlight, failedAt)
		}
	})
}

func r327MinimalCatalogJSON() string {
	var entries []string
	for i := 1; i <= 110; i++ {
		name := fmt.Sprintf("Champ%d", i)
		entries = append(entries, fmt.Sprintf(`%q:{"id":%q,"key":"%d","name":"英雄%d","title":"称号%d","image":{"full":"%s.png"}}`, name, name, i, i, i, name))
	}
	return `{"version":"16.17.1","data":{` + strings.Join(entries, ",") + `}}`
}
