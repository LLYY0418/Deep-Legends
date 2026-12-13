package main

import (
	"context"
	"encoding/json"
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

const r328FioraRunesReforgedFixture = `[
	{
		"id": 8000,
		"key": "Precision",
		"name": "精密",
		"icon": "perk-images/Styles/7201_Precision.png",
		"slots": [
			{"runes": [{"id": 8010, "name": "征服者", "shortDesc": "叠层", "icon": "perk-images/Styles/Precision/Conqueror/Conqueror.png"}]},
			{"runes": [{"id": 9111, "name": "凯旋", "shortDesc": "回血", "icon": "perk-images/Styles/Precision/Triumph.png"}]},
			{"runes": [{"id": 9104, "name": "传说：欢欣", "shortDesc": "攻速", "icon": "perk-images/Styles/Precision/LegendAlacrity/LegendAlacrity.png"}]},
			{"runes": [{"id": 8299, "name": "坚毅不倒", "shortDesc": "残血增伤", "icon": "perk-images/Styles/Sorcery/LastStand/LastStand.png"}]}
		]
	},
	{
		"id": 8400,
		"key": "Resolve",
		"name": "坚决",
		"icon": "perk-images/Styles/7204_Resolve.png",
		"slots": [
			{"runes": [{"id": 8437, "name": "不灭之握", "shortDesc": "基石", "icon": "perk-images/Styles/Resolve/GraspOfTheUndying/GraspOfTheUndying.png"}]},
			{"runes": [{"id": 8446, "name": "爆破", "shortDesc": "拆塔", "icon": "perk-images/Styles/Resolve/Demolish/Demolish.png"}]},
			{"runes": [{"id": 8473, "name": "骸骨镀层", "shortDesc": "减伤", "icon": "perk-images/Styles/Resolve/BonePlating/BonePlating.png"}]},
			{"runes": [{"id": 8451, "name": "过度生长", "shortDesc": "生命", "icon": "perk-images/Styles/Resolve/Overgrowth/Overgrowth.png"}]}
		]
	}
]`

const r328FioraOPGGStructuredFixture = `{
	"data": {
		"summary": {
			"id": 114,
			"average_stats": {"play": 1800, "win_rate": 0.518, "pick_rate": 0.068, "ban_rate": 0.055, "tier": 2},
			"positions": [
				{"name": "TOP", "stats": {"play": 1800, "win_rate": 0.518, "pick_rate": 0.068, "ban_rate": 0.055, "role_rate": 1.0, "tier": 2}}
			]
		},
		"summoner_spells": [{"ids": [4, 12], "play": 1400, "win": 730, "pick_rate": 0.78}],
		"skill_masteries": [{"ids": ["Q", "E", "W"], "play": 1500, "win": 790, "builds": [{"order": ["Q", "W", "E", "Q", "Q", "R"], "play": 1500, "win": 790, "pick_rate": 0.82}]}],
		"starter_items": [{"ids": [1055, 2003], "play": 1300, "win": 680, "pick_rate": 0.72}],
		"boots": [{"ids": [3047], "play": 1100, "win": 575, "pick_rate": 0.61}],
		"core_items": [
			{"ids": [3074, 3078, 6333], "play": 900, "win": 495, "pick_rate": 0.50},
			{"ids": [3074, 3078, 3181], "play": 320, "win": 170, "pick_rate": 0.18}
		],
		"counters": [
			{"champion_id": 122, "play": 300, "win": 126},
			{"champion_id": 86, "play": 260, "win": 118},
			{"champion_id": 24, "play": 420, "win": 245},
			{"champion_id": 92, "play": 310, "win": 178}
		],
		"rune_pages": [
			{
				"id": 1,
				"primary_page_id": 8000,
				"secondary_page_id": 8400,
				"play": 1200,
				"win": 635,
				"pick_rate": 0.67,
				"builds": [{
					"primary_page_id": 8000,
					"primary_rune_ids": [8010, 9111, 9104, 8299],
					"secondary_page_id": 8400,
					"secondary_rune_ids": [8446, 8473],
					"stat_mod_ids": [5005, 5008, 5011]
				}]
			}
		]
	},
	"meta": {"version": "16.24"}
}`

func r328TestApp(t *testing.T, transport http.RoundTripper) *app {
	t.Helper()
	riot := specialistTestProvider(transport)
	provider := riot.champions
	provider.cache = newChampionDataCache(nil)
	provider.patch = "16.24.1"
	provider.championIDs["fiora"] = 114
	provider.championKeys["fiora"] = "Fiora"
	provider.championMeta[114] = championMetadata{ID: 114, Key: "Fiora", Slug: "fiora", NameZH: "菲奥娜"}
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
	provider.static["item/3074.png"] = championAssetDescription{Name: "贪欲九头蛇"}
	provider.static["item/3078.png"] = championAssetDescription{Name: "三相之力"}
	provider.static["item/6333.png"] = championAssetDescription{Name: "死亡之舞"}
	provider.static["item/3181.png"] = championAssetDescription{Name: "破舰者"}
	provider.static["item/3047.png"] = championAssetDescription{Name: "铁板靴"}
	provider.static["item/1055.png"] = championAssetDescription{Name: "多兰之刃"}
	provider.static["item/2003.png"] = championAssetDescription{Name: "生命药水"}
	provider.static["item/3026.png"] = championAssetDescription{Name: "守护天使"}
	provider.static["item/3156.png"] = championAssetDescription{Name: "玛莫提乌斯之噬"}
	provider.static["item/3161.png"] = championAssetDescription{Name: "朔极之矛"}
	provider.static["spell/4.png"] = championAssetDescription{Name: "闪现"}
	provider.static["spell/12.png"] = championAssetDescription{Name: "传送"}
	provider.static["spell/14.png"] = championAssetDescription{Name: "引燃"}
	return &app{champions: provider, riot: riot}
}

func r328SleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// AC1 + AC2：按真机诊断 L1833-2115（ch=114 剑姬, PRACTICETOOL, raw_position="other"）时间线注入上游延迟，
// 使用生产默认 1.6s 软超时预算实测：
// - /versions 已过期（>4h）走 SWR 0ms 返回并后台刷新（上游 2.7s 延迟不阻塞首屏）
// - QQ101 单分路 top 180ms 到达立即放行主推荐与绝活哥（不等 OP.GG mid 链路）
// - OP.GG 114/TOP 长尾延迟（3.0s，超过 1.6s 软超时）先用 QQ101 87ms 结果在 <=2s 内出首屏
// - supplement=1 跳过 warmRecommendationAssets（不再触发 ddragon 10s 超时）并在 OP.GG 到达后完整升级收敛。
func TestR328T41DiagnosticTimelineFirstScreenUnder2sAndSupplementConverges(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-test")
	epoch := time.Unix(1_800_000_000, 0)
	var clockShift atomic.Int64
	nowFn := func() time.Time { return epoch.Add(time.Duration(clockShift.Load())) }

	var versionsCalls, midCalls, topDetailCalls, abilityCalls atomic.Int64
	var swrVersion atomic.Value
	swrVersion.Store("16.24")
	var versionsDelay atomic.Int64
	versionsDelay.Store(0)

	abilityBlock := make(chan struct{})
	var closeAbilityOnce sync.Once
	defer closeAbilityOnce.Do(func() { close(abilityBlock) })

	qqSingleLane := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
	qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"6333_1_28.5_56.2#3156_2_19.1_55.0","fifth_details":"3026_1_24.3_59.1","sixth_details":"3161_1_22.0_60.4"}`)
	qqSpells := qq101FieldFixture(t, "18029", `{"data_details":"12_4_76.5_52.1#14_4_18.2_50.4"}`)
	qqRunes := qq101FieldFixture(t, "18119", `{"rune_top_details":"1_8000_8010_9111_9104_8299_8400_8446_8473_5005_5008_5011_65.2_52.4"}`)
	leaderboard := specialistLeaderboardBody(championTopPlayer{Name: "FioraOneTrick", Tagline: "KR1", Tier: "CHALLENGER", Games: "210"})

	app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		switch {
		case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
			versionsCalls.Add(1)
			if err := r328SleepCtx(req.Context(), time.Duration(versionsDelay.Load())); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, `{"data":["`+swrVersion.Load().(string)+`"]}`)
		case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/MID":
			midCalls.Add(1)
			if err := r328SleepCtx(req.Context(), 600*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
		case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
			topDetailCalls.Add(1)
			// 复现 OP.GG 主详情长尾卡顿（超过生产 1.6s 软超时），并在后台继续跑完供 supplement=1 合入。
			if err := r328SleepCtx(req.Context(), 2300*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
		case req.URL.Host == qq101Host && path == qq101VersionPath:
			if err := r328SleepCtx(req.Context(), 90*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_newlane":
			if err := r328SleepCtx(req.Context(), 90*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, string(qqSingleLane))
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_build":
			if err := r328SleepCtx(req.Context(), 87*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, string(qqBuild))
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_skill":
			if err := r328SleepCtx(req.Context(), 87*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, string(qqSpells))
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_runeinfo":
			if err := r328SleepCtx(req.Context(), 87*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, string(qqRunes))
		case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
			return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
		case req.URL.Host == dataDragonHost && strings.Contains(path, "/champion/Fiora.json"):
			abilityCalls.Add(1)
			// 复现诊断里 ddragon 技能详情 10s 卡死。
			select {
			case <-abilityBlock:
				return specialistTestResponse(req, http.StatusGatewayTimeout, `{}`)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		case strings.Contains(path, "/build/"):
			// 复现诊断 L1996：OP.GG RSC 返回 0 条深度，走 QQ101 兜底。
			if err := r328SleepCtx(req.Context(), 40*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, `1:["$","div",null,{"children":"no depth rows"}]`)
		case strings.Contains(path, "/leaderboards/"):
			if err := r328SleepCtx(req.Context(), 120*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, leaderboard)
		case strings.Contains(path, "/accounts/by-riot-id/"):
			if err := r328SleepCtx(req.Context(), 120*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, `{"puuid":"fiora-puuid"}`)
		case strings.HasSuffix(path, "/ids"):
			if err := r328SleepCtx(req.Context(), 80*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, `["KR_1141"]`)
		case strings.HasPrefix(path, "/lol/match/v5/matches/"):
			if err := r328SleepCtx(req.Context(), 80*time.Millisecond); err != nil {
				return nil, err
			}
			body := specialistMatchBodyAtPosition("KR_1141", "fiora-puuid", 114, "complete", "TOP", true, false)
			return specialistTestResponse(req, http.StatusOK, body)
		default:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
	}))
	app.champions.nowFunc = nowFn
	app.champions.cache.now = nowFn

	// 1. 预热 /versions（模拟 30 分钟或 4.5 小时前已预热过，现已超过 4h TTL 但仍在 72h SWR 窗口内）。
	if v, err := app.champions.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"]); err != nil || v != "16.24" {
		t.Fatalf("warmup version=%q err=%v", v, err)
	}
	clockShift.Add(int64(opggVersionCacheTTL + 5*time.Minute))
	swrVersion.Store("16.25")
	versionsDelay.Store(int64(2700 * time.Millisecond))

	// 2. 并发启动主推荐和绝活哥（复现诊断 0ms 主推荐 + 19ms 绝活哥）。
	type specRes struct {
		code    int
		body    []byte
		elapsed time.Duration
	}
	specCh := make(chan specRes, 1)
	go func() {
		time.Sleep(19 * time.Millisecond)
		st := time.Now()
		rec := httptest.NewRecorder()
		app.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?championId=114&position=other&progressive=1&resolvePosition=1&tier=emerald_plus&gameMode=PRACTICETOOL", nil))
		specCh <- specRes{code: rec.Code, body: rec.Body.Bytes(), elapsed: time.Since(st)}
	}()

	started := time.Now()
	firstRec := httptest.NewRecorder()
	app.handleGameplayRecommendations(firstRec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=other&queueId=3140&gameMode=PRACTICETOOL&mapId=11&tier=emerald_plus", nil))
	firstElapsed := time.Since(started)
	if firstRec.Code != http.StatusOK {
		t.Fatalf("first screen status=%d body=%s", firstRec.Code, firstRec.Body.String())
	}
	if firstElapsed > 2*time.Second {
		t.Fatalf("AC1 violated: first screen elapsed=%v > 2s", firstElapsed)
	}
	var first gameplayRecommendationsResponse
	if err := json.Unmarshal(firstRec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first.Position != "top" || !first.Recommendations.DetailsPending {
		t.Fatalf("unexpected first screen position/pending: pos=%q pending=%v", first.Position, first.Recommendations.DetailsPending)
	}
	if len(first.Recommendations.Runes.OPGG) == 0 || first.Recommendations.Runes.OPGG[0].PrimaryStyleID != 8000 {
		t.Fatalf("expected QQ101 verifiable runes on soft-timeout first screen: %+v", first.Recommendations.Runes)
	}
	if len(first.Recommendations.Build.SpellOptions) == 0 || len(first.Recommendations.Build.FourthOptions) == 0 {
		t.Fatalf("expected QQ101 spells and item depths on first screen: %+v", first.Recommendations.Build)
	}

	// 绝活哥也应因 QQ101 单分路 180ms 放行，不被 /versions(2.7s) + MID(0.6s) 拖慢。
	spec := <-specCh
	if spec.code != http.StatusOK || spec.elapsed > 2*time.Second {
		t.Fatalf("specialist runes blocked by OP.GG mid/versions: status=%d elapsed=%v body=%s", spec.code, spec.elapsed, string(spec.body))
	}

	// 等首屏 warmRecommendationAssets 异步启动记账稳定，然后记录 abilityCalls 基线。
	time.Sleep(30 * time.Millisecond)
	abilityBeforeSupplement := abilityCalls.Load()

	// 3. 发起 supplement=1：等待后台 OP.GG 114/TOP 返回并平滑升级，且不得再触发 warmRecommendationAssets。
	suppRec := httptest.NewRecorder()
	app.handleGameplayRecommendations(suppRec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=3140&gameMode=PRACTICETOOL&mapId=11&tier=emerald_plus&supplement=1", nil))
	if suppRec.Code != http.StatusOK {
		t.Fatalf("supplement status=%d body=%s", suppRec.Code, suppRec.Body.String())
	}
	var supp gameplayRecommendationsResponse
	if err := json.Unmarshal(suppRec.Body.Bytes(), &supp); err != nil {
		t.Fatal(err)
	}
	if supp.Recommendations.DetailsPending {
		t.Fatalf("expected detailsPending=false after OP.GG detail settled")
	}
	if len(supp.Recommendations.Build.CoreOptions) != 2 || len(supp.Recommendations.Build.SkillPriority) != 3 {
		t.Fatalf("OP.GG core items/skills not upgraded after supplement: %+v", supp.Recommendations.Build)
	}
	if len(supp.Recommendations.Hero.WeakAgainst) != 2 || len(supp.Recommendations.Hero.StrongAgainst) != 2 {
		t.Fatalf("OP.GG JSON counters missing after supplement: %+v", supp.Recommendations.Hero)
	}
	time.Sleep(30 * time.Millisecond)
	if abilityCalls.Load() != abilityBeforeSupplement {
		t.Fatalf("supplement=1 unexpectedly triggered warmRecommendationAssets: ability calls %d -> %d", abilityBeforeSupplement, abilityCalls.Load())
	}
	if topDetailCalls.Load() != 1 {
		t.Fatalf("background OP.GG detail should be reused without duplicate fetch, calls=%d", topDetailCalls.Load())
	}

	// 4. 验证后台 SWR 刷新最终将 /versions 更新到新版本 16.25。
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		v, _ := app.champions.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if v == "16.25" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if v, err := app.champions.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"]); err != nil || v != "16.25" {
		t.Fatalf("SWR background refresh did not update /versions to 16.25: got %q err=%v calls=%d", v, err, versionsCalls.Load())
	}
	t.Logf("timeline verified: first_screen=%v specialist_first=%v midCalls=%d topCalls=%d", firstElapsed, spec.elapsed, midCalls.Load(), topDetailCalls.Load())
}

// 验证 /versions 长 TTL（4h）、内存 SWR、磁盘冷重启 SWR、刷新失败保留旧缓存，以及冷启动对局路径不阻塞首屏。
func TestR328T41VersionsSWRAndColdStartNonBlocking(t *testing.T) {
	t.Run("长TTL与内存SWR单飞后台刷新及失败保旧", func(t *testing.T) {
		epoch := time.Unix(1_800_000_000, 0)
		var clockShift atomic.Int64
		nowFn := func() time.Time { return epoch.Add(time.Duration(clockShift.Load())) }

		var calls atomic.Int64
		var failUpstream atomic.Bool
		var curVer atomic.Value
		curVer.Store("16.24")
		refreshGate := make(chan struct{})
		var gateActive atomic.Bool

		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.nowFunc = nowFn
		provider.cache.now = nowFn
		provider.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			if gateActive.Load() {
				select {
				case <-refreshGate:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			if failUpstream.Load() {
				return specialistTestResponse(req, http.StatusServiceUnavailable, `{}`)
			}
			return specialistTestResponse(req, http.StatusOK, `{"data":["`+curVer.Load().(string)+`"]}`)
		})}

		// 首次拉取 16.24。
		v, err := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if err != nil || v != "16.24" || calls.Load() != 1 {
			t.Fatalf("initial version=%q err=%v calls=%d", v, err, calls.Load())
		}

		// 3h50m（未超过 4h 长 TTL）：直接命中内存新鲜缓存，不发任何上游请求。
		clockShift.Add(int64(opggVersionCacheTTL - 10*time.Minute))
		v, err = provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if err != nil || v != "16.24" || calls.Load() != 1 {
			t.Fatalf("within 4h TTL should stay fresh: v=%q err=%v calls=%d", v, err, calls.Load())
		}

		// 越过 4h TTL：5 路并发读取立即返回旧值 16.24（<100ms），且后台单飞只发 1 次刷新请求。
		clockShift.Add(int64(20 * time.Minute))
		curVer.Store("16.25")
		gateActive.Store(true)
		started := time.Now()
		var wg sync.WaitGroup
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, gotErr := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
				if gotErr != nil || got != "16.24" {
					t.Errorf("SWR immediate return = %q err=%v, want 16.24", got, gotErr)
				}
			}()
		}
		wg.Wait()
		if time.Since(started) > 150*time.Millisecond {
			t.Fatalf("SWR blocked callers: elapsed=%v", time.Since(started))
		}
		time.Sleep(30 * time.Millisecond)
		if calls.Load() != 2 {
			t.Fatalf("SWR background refresh not singleflight: calls=%d, want 2", calls.Load())
		}

		// 放行后台刷新，验证更新为 16.25。
		close(refreshGate)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			got, _ := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
			if got == "16.25" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if got, err := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"]); err != nil || got != "16.25" {
			t.Fatalf("post-SWR version=%q err=%v", got, err)
		}

		// 再次过期但后台刷新返回 503：旧版本 16.25 仍保持可用，不写负缓存。
		clockShift.Add(int64(opggVersionCacheTTL + time.Minute))
		gateActive.Store(false)
		failUpstream.Store(true)
		got, err := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if err != nil || got != "16.25" {
			t.Fatalf("SWR during upstream failure lost stale version: got=%q err=%v", got, err)
		}
		time.Sleep(40 * time.Millisecond)
		// 上游恢复后下一次可正常刷新到 16.26。
		failUpstream.Store(false)
		curVer.Store("16.26")
		got, err = provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if err != nil || got != "16.25" {
			t.Fatalf("expected stale version before recovery completes: got=%q err=%v", got, err)
		}
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			v2, _ := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
			if v2 == "16.26" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if got, err := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"]); err != nil || got != "16.26" {
			t.Fatalf("failed SWR poisoned cache: got=%q err=%v", got, err)
		}
	})

	t.Run("磁盘缓存冷重启SWR秒返并后台刷新", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, championDataCacheDirectory), 0o700); err != nil {
			t.Fatal(err)
		}
		store := trackTestStore(t, &localStore{root: root})
		epoch := time.Unix(1_800_000_000, 0)
		var clockShift atomic.Int64
		nowFn := func() time.Time { return epoch.Add(time.Duration(clockShift.Load())) }

		first := newChampionProvider()
		first.cache = newChampionDataCache(store)
		first.nowFunc = nowFn
		first.cache.now = nowFn
		first.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
		})}
		if v, err := first.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"]); err != nil || v != "16.24" {
			t.Fatalf("seed disk version=%q err=%v", v, err)
		}
		r274Flush(t, first.cache)

		// 模拟 6 小时后重启应用（内存为空，仅磁盘有已过期但在 72h SWR 窗口内的 /versions）。
		clockShift.Add(int64(6 * time.Hour))
		release := make(chan struct{})
		second := newChampionProvider()
		second.cache = newChampionDataCache(store)
		second.nowFunc = nowFn
		second.cache.now = nowFn
		second.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			select {
			case <-release:
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.25"]}`)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		})}
		started := time.Now()
		v, err := second.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if err != nil || v != "16.24" || time.Since(started) > 150*time.Millisecond {
			t.Fatalf("disk SWR failed or blocked: v=%q err=%v elapsed=%v", v, err, time.Since(started))
		}
		close(release)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			got, _ := second.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
			if got == "16.25" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if got, err := second.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"]); err != nil || got != "16.25" {
			t.Fatalf("disk SWR did not refresh to 16.25: got=%q err=%v", got, err)
		}
	})

	t.Run("彻底冷启动对局路径/versions软超时降级且后台继续缓存", func(t *testing.T) {
		release := make(chan struct{})
		var calls atomic.Int64
		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.patch = "16.24.1"
		provider.opggVersionColdWait = 60 * time.Millisecond
		provider.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			select {
			case <-release:
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		})}
		liveCtx := context.WithValue(context.Background(), liveRecommendationLoadKey{}, true)
		spec, _, query, err := opggDetailRequest("ranked", 114, "top", "emerald_plus")
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		resolvedQ, dataVer, err := provider.applyOPGGRequestVersion(liveCtx, spec, query)
		if err != nil || time.Since(started) > 250*time.Millisecond {
			t.Fatalf("cold-start /versions blocked live path: ver=%q err=%v elapsed=%v", dataVer, err, time.Since(started))
		}
		if dataVer != "fallback-16.24.1" || resolvedQ.Get("version") != "" {
			t.Fatalf("unexpected cold-start fallback: ver=%q query=%v", dataVer, resolvedQ)
		}
		// 后台不取消，释放后自动填充缓存供后续 0ms 复用。
		close(release)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if knownVer, ok := provider.cachedOPGGVersionWithKnown("ranked"); ok && knownVer == "16.24" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if knownVer, ok := provider.cachedOPGGVersionWithKnown("ranked"); !ok || knownVer != "16.24" || calls.Load() != 1 {
			t.Fatalf("cold-start background /versions did not populate cache: ver=%q ok=%v calls=%d", knownVer, ok, calls.Load())
		}
	})
}

// 验证 QQ101 单分路先到直接放行不等 OP.GG mid；多分路在 OP.GG 慢/失败时也可软超时回退 QQ101。
func TestR328T41QQ101SingleLaneFastPathSkipsMidWait(t *testing.T) {
	t.Run("QQ101单分路180ms先到立即放行不等OPGG_MID", func(t *testing.T) {
		midBlock := make(chan struct{})
		defer close(midBlock)
		qqSingle := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.Host == qq101Host && req.URL.Path == qq101VersionPath:
				return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
			case req.URL.Host == qq101Host && req.URL.Path == qq101RiftPath+"_newlane":
				if err := r328SleepCtx(req.Context(), 50*time.Millisecond); err != nil {
					return nil, err
				}
				return specialistTestResponse(req, http.StatusOK, string(qqSingle))
			case req.URL.Host == opggChampionHost:
				select {
				case <-midBlock:
					return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		})}
		started := time.Now()
		positions, err := provider.loadRecommendationPositions(context.Background(), 114, "", "emerald_plus", nil)
		elapsed := time.Since(started)
		if err != nil || elapsed > 400*time.Millisecond {
			t.Fatalf("single-lane QQ101 waited for blocked OP.GG mid: elapsed=%v err=%v", elapsed, err)
		}
		if len(positions) != 1 || positions[0].Position != "top" {
			t.Fatalf("unexpected positions: %+v", positions)
		}
	})

	t.Run("QQ101多分路遇到OPGG_MID卡顿时软超时回退", func(t *testing.T) {
		midBlock := make(chan struct{})
		defer close(midBlock)
		qqDual := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：4.2_52.0_2.1_T2_6_86#MID：0.7_49.5_0.4_T4_25_14"}`)
		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.livePositionSoftWait = 80 * time.Millisecond
		provider.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.Host == qq101Host && req.URL.Path == qq101VersionPath:
				return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
			case req.URL.Host == qq101Host && req.URL.Path == qq101RiftPath+"_newlane":
				return specialistTestResponse(req, http.StatusOK, string(qqDual))
			case req.URL.Host == opggChampionHost:
				select {
				case <-midBlock:
					return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		})}
		started := time.Now()
		positions, err := provider.loadRecommendationPositions(context.Background(), 114, "", "emerald_plus", nil)
		elapsed := time.Since(started)
		if err != nil || elapsed > 400*time.Millisecond {
			t.Fatalf("dual-lane QQ101 did not fallback on slow OP.GG mid: elapsed=%v err=%v", elapsed, err)
		}
		resolved, _, resErr := resolveGameplayRecommendationPosition("", positions)
		if resErr != nil || resolved != "top" {
			t.Fatalf("resolved=%q err=%v positions=%+v", resolved, resErr, positions)
		}
	})
}

// AC3：验证主详情软超时回退（两轮 supplement 接住长尾 + stale OP.GG 优先兜底）以及
// 后台详情失败绝不长时间负缓存（15s 窗内 supplement 收敛不重发；普通请求立即可恢复；>15s supplement 自动恢复）。
func TestR328T41DetailSoftTimeoutFallbackAndNoLongNegativeCache(t *testing.T) {
	t.Run("长尾OPGG跨两轮supplement不重发且最终升级收敛", func(t *testing.T) {
		detailRelease := make(chan struct{})
		var releaseOnce sync.Once
		releaseDetail := func() { releaseOnce.Do(func() { close(detailRelease) }) }
		defer releaseDetail()

		var detailCalls atomic.Int64
		qqSingle := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
		qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"6333_1_28.5_56.2","fifth_details":"3026_1_24.3_59.1","sixth_details":"3161_1_22.0_60.4"}`)
		qqSpells := qq101FieldFixture(t, "18029", `{"data_details":"12_4_76.5_52.1"}`)
		qqRunes := qq101FieldFixture(t, "18119", `{"rune_top_details":"1_8000_8010_9111_9104_8299_8400_8446_8473_5005_5008_5011_65.2_52.4"}`)

		app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
				detailCalls.Add(1)
				select {
				case <-detailRelease:
					return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case req.URL.Host == qq101Host && path == qq101VersionPath:
				return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_newlane":
				return specialistTestResponse(req, http.StatusOK, string(qqSingle))
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_build":
				return specialistTestResponse(req, http.StatusOK, string(qqBuild))
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_skill":
				return specialistTestResponse(req, http.StatusOK, string(qqSpells))
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_runeinfo":
				return specialistTestResponse(req, http.StatusOK, string(qqRunes))
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
			case strings.Contains(path, "/build/"):
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		app.champions.liveDetailSoftWait = 90 * time.Millisecond
		app.champions.liveSupplementWait = 70 * time.Millisecond

		// 1. 首屏触发软超时，立返 QQ101 首屏 + DetailsPending=true。
		rec1 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if rec1.Code != http.StatusOK {
			t.Fatalf("first status=%d body=%s", rec1.Code, rec1.Body.String())
		}
		var first gameplayRecommendationsResponse
		if err := json.Unmarshal(rec1.Body.Bytes(), &first); err != nil {
			t.Fatal(err)
		}
		if !first.Recommendations.DetailsPending || len(first.Recommendations.Build.FourthOptions) == 0 {
			t.Fatalf("first fallback unexpected: %+v", first.Recommendations)
		}

		// 2. 第 1 轮 supplement=1 时 OP.GG 仍在途 -> 等完预算仍返 DetailsPending=true，且不重发 OP.GG 请求。
		rec2 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
		var round1 gameplayRecommendationsResponse
		if err := json.Unmarshal(rec2.Body.Bytes(), &round1); err != nil {
			t.Fatal(err)
		}
		if !round1.Recommendations.DetailsPending || detailCalls.Load() != 1 {
			t.Fatalf("round1 supplement should stay pending without duplicate OP.GG call: pending=%v calls=%d", round1.Recommendations.DetailsPending, detailCalls.Load())
		}

		// 3. 释放 OP.GG 长尾，第 2 轮 supplement=1 立刻升级为完整 OP.GG 并收敛。
		releaseDetail()
		rec3 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec3, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
		var round2 gameplayRecommendationsResponse
		if err := json.Unmarshal(rec3.Body.Bytes(), &round2); err != nil {
			t.Fatal(err)
		}
		if round2.Recommendations.DetailsPending || len(round2.Recommendations.Build.CoreOptions) != 2 || detailCalls.Load() != 1 {
			t.Fatalf("round2 supplement did not upgrade cleanly: pending=%v core=%d calls=%d", round2.Recommendations.DetailsPending, len(round2.Recommendations.Build.CoreOptions), detailCalls.Load())
		}
	})

	t.Run("后台详情失败不长时间负缓存_普通请求即时恢复且supplement到期恢复", func(t *testing.T) {
		runCase := func(t *testing.T, recoverViaSupplement bool) {
			t.Helper()
			epoch := time.Unix(1_800_000_000, 0)
			var clockShift atomic.Int64
			nowFn := func() time.Time { return epoch.Add(time.Duration(clockShift.Load())) }

			detailRelease := make(chan struct{})
			var releaseOnce sync.Once
			releaseDetail := func() { releaseOnce.Do(func() { close(detailRelease) }) }
			defer releaseDetail()

			var failOPGG atomic.Bool
			failOPGG.Store(true)
			var detailCalls atomic.Int64
			qqSingle := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
			qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"6333_1_28.5_56.2","fifth_details":"3026_1_24.3_59.1"}`)
			qqSpells := qq101FieldFixture(t, "18029", `{"data_details":"12_4_76.5_52.1"}`)

			app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				path := req.URL.Path
				switch {
				case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
					return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
				case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
					detailCalls.Add(1)
					if failOPGG.Load() {
						select {
						case <-detailRelease:
							return specialistTestResponse(req, http.StatusBadGateway, `{}`)
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
					return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
				case req.URL.Host == qq101Host && path == qq101VersionPath:
					return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
				case req.URL.Host == qq101Host && path == qq101RiftPath+"_newlane":
					return specialistTestResponse(req, http.StatusOK, string(qqSingle))
				case req.URL.Host == qq101Host && path == qq101RiftPath+"_build":
					return specialistTestResponse(req, http.StatusOK, string(qqBuild))
				case req.URL.Host == qq101Host && path == qq101RiftPath+"_skill":
					return specialistTestResponse(req, http.StatusOK, string(qqSpells))
				case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
					return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
				case strings.Contains(path, "/build/"):
					return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
				default:
					return specialistTestResponse(req, http.StatusNotFound, `{}`)
				}
			}))
			app.champions.nowFunc = nowFn
			app.champions.cache.now = nowFn
			app.champions.liveDetailSoftWait = 80 * time.Millisecond

			// 1. 首屏软超时回退 QQ101，后台 OP.GG 详情失败。
			rec1 := httptest.NewRecorder()
			app.handleGameplayRecommendations(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
			if rec1.Code != http.StatusOK {
				t.Fatalf("first status=%d", rec1.Code)
			}
			releaseDetail()

			// 2. 第 1 轮 supplement=1 收敛为 DetailsPending=false。
			rec2 := httptest.NewRecorder()
			app.handleGameplayRecommendations(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
			var settled gameplayRecommendationsResponse
			if err := json.Unmarshal(rec2.Body.Bytes(), &settled); err != nil {
				t.Fatal(err)
			}
			if settled.Recommendations.DetailsPending {
				t.Fatalf("expected settled DetailsPending=false after background detail failure")
			}

			// 3. 上游恢复：15s 收敛窗内 supplement 不重发；普通请求立刻恢复；>15s supplement 自动恢复。
			failOPGG.Store(false)
			if recoverViaSupplement {
				before := detailCalls.Load()
				recInWin := httptest.NewRecorder()
				app.handleGameplayRecommendations(recInWin, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
				if detailCalls.Load() != before {
					t.Fatalf("in-window supplement re-fired failed OP.GG detail: %d -> %d", before, detailCalls.Load())
				}
				clockShift.Add(int64(liveEnrichmentFailTTL + time.Second))
			}

			recoverURL := "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11"
			if recoverViaSupplement {
				recoverURL += "&supplement=1"
			}
			rec3 := httptest.NewRecorder()
			app.handleGameplayRecommendations(rec3, httptest.NewRequest(http.MethodGet, recoverURL, nil))
			if rec3.Code != http.StatusOK {
				t.Fatalf("recover status=%d body=%s", rec3.Code, rec3.Body.String())
			}
			var recovered gameplayRecommendationsResponse
			if err := json.Unmarshal(rec3.Body.Bytes(), &recovered); err != nil {
				t.Fatal(err)
			}
			if len(recovered.Recommendations.Build.CoreOptions) != 2 || len(recovered.Recommendations.Runes.OPGG) != 1 || detailCalls.Load() < 2 {
				t.Fatalf("OP.GG detail failed to recover (negative cache leak): core=%d runes=%d calls=%d",
					len(recovered.Recommendations.Build.CoreOptions), len(recovered.Recommendations.Runes.OPGG), detailCalls.Load())
			}
		}
		t.Run("普通请求窗口内立即恢复", func(t *testing.T) { runCase(t, false) })
		t.Run("supplement窗口到期自动恢复", func(t *testing.T) { runCase(t, true) })
	})

	t.Run("存在已过期OPGG详情缓存时软超时优先回退旧OPGG并在后台刷新", func(t *testing.T) {
		epoch := time.Unix(1_800_000_000, 0)
		var clockShift atomic.Int64
		nowFn := func() time.Time { return epoch.Add(time.Duration(clockShift.Load())) }

		slowRefresh := make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(slowRefresh) })
		var blockSecond atomic.Bool

		app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
				if blockSecond.Load() {
					select {
					case <-slowRefresh:
						return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
			case strings.Contains(path, "/build/"):
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		app.champions.nowFunc = nowFn
		app.champions.cache.now = nowFn
		app.champions.liveDetailSoftWait = 80 * time.Millisecond

		// 首次写入 OP.GG 详情缓存（6h TTL, 24h staleFor）。
		recSeed := httptest.NewRecorder()
		app.handleGameplayRecommendations(recSeed, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if recSeed.Code != http.StatusOK {
			t.Fatalf("seed status=%d", recSeed.Code)
		}

		// 推进 7h（超过 6h 详情 TTL 与 5m enrichment TTL，仍在 24h stale 窗口内），上游卡顿触发软超时。
		clockShift.Add(int64(7 * time.Hour))
		blockSecond.Store(true)
		recStale := httptest.NewRecorder()
		app.handleGameplayRecommendations(recStale, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if recStale.Code != http.StatusOK {
			t.Fatalf("stale fallback status=%d body=%s", recStale.Code, recStale.Body.String())
		}
		var staleResp gameplayRecommendationsResponse
		if err := json.Unmarshal(recStale.Body.Bytes(), &staleResp); err != nil {
			t.Fatal(err)
		}
		if !staleResp.Recommendations.DetailsPending || len(staleResp.Recommendations.Build.CoreOptions) != 2 || len(staleResp.Recommendations.Runes.OPGG) != 1 {
			t.Fatalf("expected stale OP.GG fallback with full core/runes and pending=true: %+v", staleResp.Recommendations)
		}
		releaseOnce.Do(func() { close(slowRefresh) })
		recSettled := httptest.NewRecorder()
		app.handleGameplayRecommendations(recSettled, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
		var settledResp gameplayRecommendationsResponse
		if err := json.Unmarshal(recSettled.Body.Bytes(), &settledResp); err != nil {
			t.Fatal(err)
		}
		if settledResp.Recommendations.DetailsPending {
			t.Fatalf("expected settled after stale OP.GG background refresh completed")
		}
	})

	t.Run("QQ101符文格式不可解析时仍可用出装技能出首屏并由OPGG补齐", func(t *testing.T) {
		detailRelease := make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(detailRelease) })

		qqSingle := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
		qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"6333_1_28.5_56.2","fifth_details":"3026_1_24.3_59.1"}`)
		qqSpells := qq101FieldFixture(t, "18029", `{"data_details":"12_4_76.5_52.1"}`)
		// 模拟上游 18119 返回无法通过 Data Dragon 完整槽位核验的残缺记录：不得编造符文，也不得阻塞首屏。
		qqBadRunes := qq101FieldFixture(t, "18119", `{"rune_details":"1_8010_incomplete_format"}`)

		app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
				select {
				case <-detailRelease:
					return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			case req.URL.Host == qq101Host && path == qq101VersionPath:
				return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_newlane":
				return specialistTestResponse(req, http.StatusOK, string(qqSingle))
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_build":
				return specialistTestResponse(req, http.StatusOK, string(qqBuild))
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_skill":
				return specialistTestResponse(req, http.StatusOK, string(qqSpells))
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_runeinfo":
				return specialistTestResponse(req, http.StatusOK, string(qqBadRunes))
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
			case strings.Contains(path, "/build/"):
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		app.champions.liveDetailSoftWait = 80 * time.Millisecond

		rec1 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if rec1.Code != http.StatusOK {
			t.Fatalf("fallback without runes status=%d body=%s", rec1.Code, rec1.Body.String())
		}
		var first gameplayRecommendationsResponse
		if err := json.Unmarshal(rec1.Body.Bytes(), &first); err != nil {
			t.Fatal(err)
		}
		if !first.Recommendations.DetailsPending || len(first.Recommendations.Runes.OPGG) != 0 ||
			len(first.Recommendations.Build.SpellOptions) == 0 || len(first.Recommendations.Build.FourthOptions) == 0 {
			t.Fatalf("unexpected degraded QQ101 first screen: %+v", first.Recommendations)
		}

		releaseOnce.Do(func() { close(detailRelease) })
		rec2 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
		var upgraded gameplayRecommendationsResponse
		if err := json.Unmarshal(rec2.Body.Bytes(), &upgraded); err != nil {
			t.Fatal(err)
		}
		if upgraded.Recommendations.DetailsPending || len(upgraded.Recommendations.Runes.OPGG) != 1 || len(upgraded.Recommendations.Build.CoreOptions) != 2 {
			t.Fatalf("OP.GG runes/core did not upgrade via supplement: %+v", upgraded.Recommendations)
		}
	})
}

// 要求 4 + AC3（D5）：supplement=1 在峡谷与 ARAM 均跳过 warmRecommendationAssets，避免再触发 ddragon 10s 超时；
// 英雄详情页（!isLive）不走软超时回退且保持 HTML 克制页抓取与排序口径不变。
func TestR328T41SupplementSkipsWarmupAndDetailPageUnchangedD5(t *testing.T) {
	t.Run("supplement=1跳过峡谷与ARAM预热不触发ddragon请求", func(t *testing.T) {
		var abilityCalls atomic.Int64
		aramPayload := strings.Replace(r328FioraOPGGStructuredFixture, `"id": 114,`, `"id": 145,`, 1)
		app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
				return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/aram/145/none":
				return specialistTestResponse(req, http.StatusOK, aramPayload)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
			case req.URL.Host == dataDragonHost && (strings.Contains(path, "/champion/Fiora.json") || strings.Contains(path, "/champion/Kaisa.json")):
				abilityCalls.Add(1)
				return specialistTestResponse(req, http.StatusGatewayTimeout, `{}`)
			case strings.Contains(path, "/build/"):
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))

		recRanked := httptest.NewRecorder()
		app.handleGameplayRecommendations(recRanked, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
		recARAM := httptest.NewRecorder()
		app.handleGameplayRecommendations(recARAM, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=145&position=other&queueId=450&gameMode=ARAM&mapId=12&supplement=1", nil))
		time.Sleep(40 * time.Millisecond)
		if recRanked.Code != http.StatusOK || recARAM.Code != http.StatusOK {
			t.Fatalf("supplement statuses: ranked=%d aram=%d", recRanked.Code, recARAM.Code)
		}
		if abilityCalls.Load() != 0 {
			t.Fatalf("supplement=1 must skip warmRecommendationAssets, got ability calls=%d", abilityCalls.Load())
		}
	})

	t.Run("英雄详情页不走软超时且保留HTML克制口径D5", func(t *testing.T) {
		var countersHTMLCalls atomic.Int64
		// 故意把 JSON counters 的排序做成与 HTML 相反，验证 !isLive 仍按 HTML 覆盖，且慢于软超时也完整等待 OP.GG。
		reversedCountersJSON := strings.Replace(r328FioraOPGGStructuredFixture,
			`{"champion_id": 122, "play": 300, "win": 126},`,
			`{"champion_id": 86, "play": 20, "win": 4},`, 1)
		reversedCountersJSON = strings.Replace(reversedCountersJSON,
			`{"champion_id": 86, "play": 260, "win": 118},`,
			`{"champion_id": 122, "play": 300, "win": 126},`, 1)
		reversedCountersJSON = strings.Replace(reversedCountersJSON,
			`{"champion_id": 24, "play": 420, "win": 245},`,
			`{"champion_id": 92, "play": 20, "win": 18},`, 1)
		reversedCountersJSON = strings.Replace(reversedCountersJSON,
			`{"champion_id": 92, "play": 310, "win": 178}`,
			`{"champion_id": 24, "play": 420, "win": 245}`, 1)

		app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
				// 刻意慢于 liveDetailSoftWait（50ms），证明非对局详情页不会走软超时 QQ101 回退。
				if err := r328SleepCtx(req.Context(), 120*time.Millisecond); err != nil {
					return nil, err
				}
				return specialistTestResponse(req, http.StatusOK, reversedCountersJSON)
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
			case strings.Contains(path, "/counters/"):
				countersHTMLCalls.Add(1)
				return specialistTestResponse(req, http.StatusOK, r327CountersHTMLFixture)
			case strings.Contains(path, "/build/"):
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			case strings.Contains(path, "/leaderboards/"):
				return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(championTopPlayer{Name: "DetailFiora", Tagline: "KR1", Tier: "MASTER", Games: "150"}))
			case req.URL.Host == qq101Host && path == qq101VersionPath:
				return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_newlane":
				return specialistTestResponse(req, http.StatusOK, string(qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)))
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_build":
				return specialistTestResponse(req, http.StatusOK, string(qq101FieldFixture(t, "18087", `{"forth_details":"6333_1_28.5_56.2"}`)))
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		app.champions.liveDetailSoftWait = 50 * time.Millisecond

		detail, err := app.champions.loadDetail(context.Background(), "ranked", "fiora", "top", "emerald_plus")
		if err != nil {
			t.Fatalf("non-live loadDetail err=%v", err)
		}
		if detail.DetailsPending || !strings.HasPrefix(detail.Source, "OP.GG JSON") {
			t.Fatalf("non-live detail unexpectedly used live fallback: source=%q pending=%v", detail.Source, detail.DetailsPending)
		}
		if countersHTMLCalls.Load() != 1 {
			t.Fatalf("D5 violated: non-live detail skipped HTML counters, calls=%d", countersHTMLCalls.Load())
		}
		if len(detail.Counters.WeakAgainst) != 2 || detail.Counters.WeakAgainst[0].ChampionID != 122 ||
			len(detail.Counters.StrongAgainst) != 2 || detail.Counters.StrongAgainst[0].ChampionID != 24 {
			t.Fatalf("D5 violated: non-live HTML counters ordering changed: %+v", detail.Counters)
		}
		if len(detail.TopPlayers) != 1 || detail.TopPlayers[0].Name != "DetailFiora" {
			t.Fatalf("non-live detail missing top players: %+v", detail.TopPlayers)
		}
	})
}

// 并发混合压力测试：在 -race 下验证 /versions SWR、单分路快通、软超时回退与 supplement 并行安全无竞争。
func TestR328T41ConcurrentRaceSafety(t *testing.T) {
	epoch := time.Unix(1_800_000_000, 0)
	var clockShift atomic.Int64
	nowFn := func() time.Time { return epoch.Add(time.Duration(clockShift.Load())) }

	qqSingle := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
	qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"6333_1_28.5_56.2","fifth_details":"3026_1_24.3_59.1"}`)
	qqSpells := qq101FieldFixture(t, "18029", `{"data_details":"12_4_76.5_52.1"}`)
	qqRunes := qq101FieldFixture(t, "18119", `{"rune_top_details":"1_8000_8010_9111_9104_8299_8400_8446_8473_5005_5008_5011_65.2_52.4"}`)

	app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		switch {
		case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
			if err := r328SleepCtx(req.Context(), 30*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
		case req.URL.Host == opggChampionHost && strings.Contains(path, "/114/"):
			if err := r328SleepCtx(req.Context(), 110*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
		case req.URL.Host == qq101Host && path == qq101VersionPath:
			return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_newlane":
			return specialistTestResponse(req, http.StatusOK, string(qqSingle))
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_build":
			return specialistTestResponse(req, http.StatusOK, string(qqBuild))
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_skill":
			return specialistTestResponse(req, http.StatusOK, string(qqSpells))
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_runeinfo":
			return specialistTestResponse(req, http.StatusOK, string(qqRunes))
		case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
			return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
		case strings.Contains(path, "/build/"):
			return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
		case strings.Contains(path, "/counters/"):
			return specialistTestResponse(req, http.StatusOK, r327CountersHTMLFixture)
		default:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
	}))
	app.champions.nowFunc = nowFn
	app.champions.cache.now = nowFn
	app.champions.liveDetailSoftWait = 60 * time.Millisecond
	app.champions.liveSupplementWait = 200 * time.Millisecond

	if _, err := app.champions.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"]); err != nil {
		t.Fatal(err)
	}
	clockShift.Add(int64(opggVersionCacheTTL + time.Minute))

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch idx % 3 {
			case 0:
				rec := httptest.NewRecorder()
				app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=other&queueId=3140&gameMode=PRACTICETOOL&mapId=11", nil))
				if rec.Code != http.StatusOK {
					t.Errorf("worker %d first status=%d", idx, rec.Code)
				}
			case 1:
				time.Sleep(25 * time.Millisecond)
				rec := httptest.NewRecorder()
				app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=3140&gameMode=PRACTICETOOL&mapId=11&supplement=1", nil))
				if rec.Code != http.StatusOK {
					t.Errorf("worker %d supplement status=%d", idx, rec.Code)
				}
			case 2:
				if _, err := app.champions.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"]); err != nil {
					t.Errorf("worker %d version err=%v", idx, err)
				}
			}
		}()
	}
	wg.Wait()
}
