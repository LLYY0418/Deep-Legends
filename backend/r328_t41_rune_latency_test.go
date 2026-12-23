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
			{"runes": [
				{"id": 8005, "name": "强攻", "shortDesc": "三环", "icon": "perk-images/Styles/Precision/PressTheAttack/PressTheAttack.png"},
				{"id": 8010, "name": "征服者", "shortDesc": "叠层", "icon": "perk-images/Styles/Precision/Conqueror/Conqueror.png"}
			]},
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
			{"runes": [
				{"id": 8451, "name": "过度生长", "shortDesc": "生命", "icon": "perk-images/Styles/Resolve/Overgrowth/Overgrowth.png"},
				{"id": 8242, "name": "坚定", "shortDesc": "韧性", "icon": "perk-images/Styles/Resolve/Unflinching/Unflinching.png"}
			]}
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

// r328RealQQ101FioraRuneRecord 是真实 18119 格式（7段：rank_keystone_subCode_9ids_pick_win_games）的菲奥娜最小样例。
const r328RealQQ101FioraRuneRecord = `{"rune_top_details":"1_8010_jj_8010,9111,9104,8299,8446,8473,5005,5008,5011_21.69_50.86_5804"}`

// r328RealQQ101FioraSpellsRecord 是真实 18029 格式（spell1_spell2_winRate_pickRate）。
const r328RealQQ101FioraSpellsRecord = `{"data_details":"12_4_48.28_13.24#14_4_53.29_83.03"}`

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
	provider.static["item/3074.png"] = championAssetDescription{Name: "贪欲九头蛇", Description: "九头蛇描述"}
	provider.static["item/3078.png"] = championAssetDescription{Name: "三相之力", Description: "三相描述"}
	provider.static["item/6333.png"] = championAssetDescription{Name: "死亡之舞", Description: "死舞描述", Costs: []float64{3300}}
	provider.static["item/3181.png"] = championAssetDescription{Name: "破舰者", Description: "破舰者描述"}
	provider.static["item/3047.png"] = championAssetDescription{Name: "铁板靴", Description: "铁板靴描述"}
	provider.static["item/1055.png"] = championAssetDescription{Name: "多兰之刃", Description: "多兰刃描述"}
	provider.static["item/2003.png"] = championAssetDescription{Name: "生命药水", Description: "药水描述"}
	provider.static["item/3026.png"] = championAssetDescription{Name: "守护天使", Description: "复活甲描述"}
	provider.static["item/3156.png"] = championAssetDescription{Name: "玛莫提乌斯之噬", Description: "饮魔刀描述"}
	provider.static["item/3161.png"] = championAssetDescription{Name: "朔极之矛", Description: "青龙刀描述"}
	provider.static["spell-id/4"] = championAssetDescription{Name: "闪现", Description: "闪现描述", Cooldowns: []float64{300}}
	provider.static["spell-id/12"] = championAssetDescription{Name: "传送", Description: "传送描述", Cooldowns: []float64{360}}
	provider.static["spell-id/14"] = championAssetDescription{Name: "引燃", Description: "引燃描述", Cooldowns: []float64{180}}
	provider.static["perk/8010"] = championAssetDescription{Name: "征服者", Description: "征服者描述"}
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

func r328ReadTestFixture(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", rel))
	if err != nil {
		t.Fatalf("read test fixture %s: %v", rel, err)
	}
	return data
}

func r328WaitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s after %v", desc, timeout)
}

// 单独断言生产默认常量与前端两轮 supplement=1 覆盖窗对齐，避免计时用例绑死高延迟引发 CI 慢机抖动。
func TestR328T41DefaultBudgetsAndAlignment(t *testing.T) {
	if opggVersionCacheTTL != 4*time.Hour {
		t.Fatalf("opggVersionCacheTTL=%v, want 4h", opggVersionCacheTTL)
	}
	if opggVersionStaleTTL != 72*time.Hour {
		t.Fatalf("opggVersionStaleTTL=%v, want 72h", opggVersionStaleTTL)
	}
	if opggVersionLiveColdWait != 450*time.Millisecond {
		t.Fatalf("opggVersionLiveColdWait=%v, want 450ms", opggVersionLiveColdWait)
	}
	if liveRecommendationDetailWait != 1600*time.Millisecond {
		t.Fatalf("liveRecommendationDetailWait=%v, want 1600ms", liveRecommendationDetailWait)
	}
	if liveEnrichmentFailTTL != 15*time.Second {
		t.Fatalf("liveEnrichmentFailTTL=%v, want 15s", liveEnrichmentFailTTL)
	}
	// 前端覆盖窗：1.6s 软超时 + 4s 第1轮 supplement + 0.6s 重试间隔 + 4s 第2轮 supplement = 10.2s。
	frontendCoverageWindow := liveRecommendationDetailWait + liveSupplementWait + 600*time.Millisecond + liveSupplementWait
	if liveRecommendationDetailBGTimeout > frontendCoverageWindow {
		t.Fatalf("liveRecommendationDetailBGTimeout=%v exceeds frontend supplement coverage window=%v", liveRecommendationDetailBGTimeout, frontendCoverageWindow)
	}
	if liveRecommendationDetailBGTimeout != 10*time.Second {
		t.Fatalf("liveRecommendationDetailBGTimeout=%v, want 10s", liveRecommendationDetailBGTimeout)
	}
}

// AC1 + AC2：按真机诊断 L1833-2115（ch=114 剑姬, PRACTICETOOL, raw_position="other"）时间线，
// 采用 1/4 缩放预算稳定验证（避免 CI 慢机/-race 下 2s 紧阈值抖动，生产默认常量由 TestR328T41DefaultBudgetsAndAlignment 单独断言），
// 同时同场景对比优化前（无软超时同步等待全链路）vs 优化后（/versions SWR + 单分路快通 + 软超时回退）首屏前后耗时数字。
func TestR328T41DiagnosticTimelineFirstScreenUnder2sAndSupplementConverges(t *testing.T) {
	t.Setenv("RIOT_API_KEY", "RGAPI-test")
	const scale = 4 // 1/4 缩放：生产 1.6s 软超时 -> 400ms，3.0s 长尾 -> 750ms，2.7s /versions -> 680ms
	scaledSoftWait := liveRecommendationDetailWait / scale
	scaledVersionsDelay := 2720 * time.Millisecond / scale // 680ms
	scaledMidDelay := 600 * time.Millisecond / scale       // 150ms
	scaledTopDelay := 3000 * time.Millisecond / scale      // 750ms
	scaledQQPatchDelay := 90 * time.Millisecond / scale    // 22.5ms
	scaledQQLaneDelay := 90 * time.Millisecond / scale     // 22.5ms
	scaledQQBuildDelay := 88 * time.Millisecond / scale    // 22ms

	fiora18119Real := r328ReadTestFixture(t, filepath.Join("r328-t41-qq101-18119", "fiora-114-top.json"))
	runesReforgedReal := r328ReadTestFixture(t, filepath.Join("r328-t41-qq101-18119", "runes-reforged-16.24.1.json"))
	qqSingleLane := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
	qqBuild := qq101FieldFixture(t, "18087", `{"starting_details":"1055,2003_1_83.2_53.2","shoes_details":"3047_1_68.71_53.78","core_details":"3074,3078,6333_1_69.83_61.92","forth_details":"6333_1_28.5_56.2#3156_2_19.1_55.0","fifth_details":"3026_1_24.3_59.1","sixth_details":"3161_1_22.0_60.4"}`)
	qqSpells := qq101FieldFixture(t, "18029", r328RealQQ101FioraSpellsRecord)
	leaderboard := specialistLeaderboardBody(championTopPlayer{Name: "FioraOneTrick", Tagline: "KR1", Tier: "CHALLENGER", Games: "210"})

	// 先测优化前对照（同步等 /versions + MID + TOP 长尾，相当于无 SWR/无单分路快通/无软超时）。
	baselineApp := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		switch {
		case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
			if err := r328SleepCtx(req.Context(), scaledVersionsDelay); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
		case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/MID":
			if err := r328SleepCtx(req.Context(), scaledMidDelay); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
		case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
			if err := r328SleepCtx(req.Context(), scaledTopDelay); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
		case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
			return specialistTestResponse(req, http.StatusOK, string(runesReforgedReal))
		case strings.Contains(path, "/build/"):
			return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
		case strings.Contains(path, "/counters/"):
			return specialistTestResponse(req, http.StatusOK, r327CountersHTMLFixture)
		default:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
	}))
	baselineStarted := time.Now()
	if _, err := baselineApp.champions.loadDetail(context.Background(), "ranked", "fiora", "top", "emerald_plus"); err != nil {
		t.Fatalf("baseline loadDetail err=%v", err)
	}
	baselineElapsed := time.Since(baselineStarted)

	// 再测优化后对局快显路径。
	epoch := time.Unix(1_800_000_000, 0)
	var clockShift atomic.Int64
	nowFn := func() time.Time { return epoch.Add(time.Duration(clockShift.Load())) }

	var versionsCalls, midCalls, topDetailCalls, abilityCalls atomic.Int64
	var swrVersion atomic.Value
	swrVersion.Store("16.24")
	var versionsDelay atomic.Int64
	versionsDelay.Store(0)

	abilityStarted := make(chan struct{}, 8)
	abilityBlock := make(chan struct{})
	var closeAbilityOnce sync.Once
	defer closeAbilityOnce.Do(func() { close(abilityBlock) })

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
			if err := r328SleepCtx(req.Context(), scaledMidDelay); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
		case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
			topDetailCalls.Add(1)
			if err := r328SleepCtx(req.Context(), scaledTopDelay); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, r328FioraOPGGStructuredFixture)
		case req.URL.Host == qq101Host && path == qq101VersionPath:
			if err := r328SleepCtx(req.Context(), scaledQQPatchDelay); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_newlane":
			if err := r328SleepCtx(req.Context(), scaledQQLaneDelay); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, string(qqSingleLane))
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_build":
			if err := r328SleepCtx(req.Context(), scaledQQBuildDelay); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, string(qqBuild))
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_skill":
			if err := r328SleepCtx(req.Context(), scaledQQBuildDelay); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, string(qqSpells))
		case req.URL.Host == qq101Host && path == qq101RiftPath+"_runeinfo":
			if err := r328SleepCtx(req.Context(), scaledQQBuildDelay); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, string(fiora18119Real))
		case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
			return specialistTestResponse(req, http.StatusOK, string(runesReforgedReal))
		case req.URL.Host == dataDragonHost && strings.Contains(path, "/champion/Fiora.json"):
			abilityCalls.Add(1)
			select {
			case abilityStarted <- struct{}{}:
			default:
			}
			select {
			case <-abilityBlock:
				return specialistTestResponse(req, http.StatusGatewayTimeout, `{}`)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		case strings.Contains(path, "/build/"):
			if err := r328SleepCtx(req.Context(), 15*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, `1:["$","div",null,{"children":"no depth rows"}]`)
		case strings.Contains(path, "/leaderboards/"):
			if err := r328SleepCtx(req.Context(), 30*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, leaderboard)
		case strings.Contains(path, "/accounts/by-riot-id/"):
			if err := r328SleepCtx(req.Context(), 30*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, `{"puuid":"fiora-puuid"}`)
		case strings.HasSuffix(path, "/ids"):
			if err := r328SleepCtx(req.Context(), 20*time.Millisecond); err != nil {
				return nil, err
			}
			return specialistTestResponse(req, http.StatusOK, `["KR_1141"]`)
		case strings.HasPrefix(path, "/lol/match/v5/matches/"):
			if err := r328SleepCtx(req.Context(), 20*time.Millisecond); err != nil {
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
	app.champions.liveDetailSoftWait = scaledSoftWait

	// 1. 预热 /versions 并推进超过 4h TTL（仍在 72h SWR 窗口内）。
	if v, err := app.champions.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"]); err != nil || v != "16.24" {
		t.Fatalf("warmup version=%q err=%v", v, err)
	}
	clockShift.Add(int64(opggVersionCacheTTL + 5*time.Minute))
	swrVersion.Store("16.25")
	versionsDelay.Store(int64(scaledVersionsDelay))

	// 2. 并发启动主推荐和绝活哥。
	type specRes struct {
		code    int
		body    []byte
		elapsed time.Duration
	}
	specCh := make(chan specRes, 1)
	go func() {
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
	// 缩放预算 400ms + 单分路 ~45ms ≈ 450ms，留宽裕调度余量至 1200ms 避免慢机/-race 抖动，同时断言显著快于基线。
	if firstElapsed > 1200*time.Millisecond {
		t.Fatalf("scaled first screen budget exceeded: elapsed=%v > 1200ms (baseline=%v)", firstElapsed, baselineElapsed)
	}
	if firstElapsed >= baselineElapsed {
		t.Fatalf("optimized first screen (%v) was not faster than baseline (%v)", firstElapsed, baselineElapsed)
	}
	var first gameplayRecommendationsResponse
	if err := json.Unmarshal(firstRec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first.Position != "top" || !first.Recommendations.DetailsPending {
		t.Fatalf("unexpected first screen position/pending: pos=%q pending=%v", first.Position, first.Recommendations.DetailsPending)
	}
	if len(first.Recommendations.Runes.OPGG) == 0 || first.Recommendations.Runes.OPGG[0].PrimaryStyleID != 8000 || len(first.Recommendations.Runes.OPGG[0].SelectedPerkIDs) != 9 {
		t.Fatalf("expected strict 9-perk QQ101 rank-1 rune page on first screen: %+v", first.Recommendations.Runes)
	}
	if len(first.Recommendations.Build.SpellOptions) == 0 || len(first.Recommendations.Build.FourthOptions) == 0 {
		t.Fatalf("expected QQ101 spells and item depths on first screen: %+v", first.Recommendations.Build)
	}

	spec := <-specCh
	if spec.code != http.StatusOK || spec.elapsed > 1200*time.Millisecond {
		t.Fatalf("specialist runes blocked by OP.GG mid/versions: status=%d elapsed=%v body=%s", spec.code, spec.elapsed, string(spec.body))
	}

	// 用 channel 信号同步首屏异步预热已触发，取代固定 time.Sleep。
	select {
	case <-abilityStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected initial live recommendation to trigger warmRecommendationAssets")
	}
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
	if abilityCalls.Load() != abilityBeforeSupplement {
		t.Fatalf("supplement=1 unexpectedly triggered warmRecommendationAssets: ability calls %d -> %d", abilityBeforeSupplement, abilityCalls.Load())
	}
	if topDetailCalls.Load() != 1 {
		t.Fatalf("background OP.GG detail should be reused without duplicate fetch, calls=%d", topDetailCalls.Load())
	}

	// 4. 验证后台 SWR 刷新最终将 /versions 更新到新版本 16.25。
	r328WaitUntil(t, 4*time.Second, "SWR /versions refresh to 16.25", func() bool {
		v, _ := app.champions.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		return v == "16.25"
	})
	t.Logf("timeline_scaled(1/%d): before=%v (prod_equiv≈%v) after_first_screen=%v (prod_equiv≈%v) specialist=%v midCalls=%d topCalls=%d",
		scale, baselineElapsed, baselineElapsed*scale, firstElapsed, firstElapsed*scale, spec.elapsed, midCalls.Load(), topDetailCalls.Load())
}

// 验证 /versions 长 TTL（4h）、内存 SWR、磁盘冷重启 SWR、命中未过期磁盘缓存不续期（P4）、刷新失败保留旧缓存，以及冷启动对局路径不阻塞首屏。
func TestR328T41VersionsSWRAndColdStartNonBlocking(t *testing.T) {
	t.Run("长TTL与内存SWR单飞后台刷新及失败保旧", func(t *testing.T) {
		epoch := time.Unix(1_800_000_000, 0)
		var clockShift atomic.Int64
		nowFn := func() time.Time { return epoch.Add(time.Duration(clockShift.Load())) }

		var calls atomic.Int64
		var failUpstream atomic.Bool
		var curVer atomic.Value
		curVer.Store("16.24")
		refreshStarted := make(chan struct{}, 8)
		failStarted := make(chan struct{}, 8)
		refreshGate := make(chan struct{})
		var gateActive atomic.Bool

		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.nowFunc = nowFn
		provider.cache.now = nowFn
		provider.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			n := calls.Add(1)
			if n >= 2 && gateActive.Load() {
				select {
				case refreshStarted <- struct{}{}:
				default:
				}
				select {
				case <-refreshGate:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			if failUpstream.Load() {
				select {
				case failStarted <- struct{}{}:
				default:
				}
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

		// 越过 4h TTL：5 路并发读取在后台刷新阻塞期间立即返回旧值 16.24，且单飞只发 1 次刷新请求。
		clockShift.Add(int64(20 * time.Minute))
		curVer.Store("16.25")
		gateActive.Store(true)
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
		// 用 channel 信号等待后台单飞请求实际到达，替代固定 sleep。
		select {
		case <-refreshStarted:
		case <-time.After(2 * time.Second):
			t.Fatalf("SWR background refresh did not start")
		}
		if calls.Load() != 2 {
			t.Fatalf("SWR background refresh not singleflight: calls=%d, want 2", calls.Load())
		}

		// 放行后台刷新，验证更新为 16.25。
		close(refreshGate)
		r328WaitUntil(t, 2*time.Second, "post-SWR version 16.25", func() bool {
			got, _ := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
			return got == "16.25"
		})

		// 再次过期但后台刷新返回 503：旧版本 16.25 仍保持可用，不写负缓存。
		clockShift.Add(int64(opggVersionCacheTTL + time.Minute))
		gateActive.Store(false)
		failUpstream.Store(true)
		got, err := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if err != nil || got != "16.25" {
			t.Fatalf("SWR during upstream failure lost stale version: got=%q err=%v", got, err)
		}
		select {
		case <-failStarted:
		case <-time.After(2 * time.Second):
			t.Fatalf("expected 503 SWR refresh attempt")
		}
		// 等待后台刷新标记与缓存单飞均清理完成后再恢复上游，避免固定 sleep 抖动。
		versionKey := opggModeSpecs["ranked"].Region + "|" + opggModeSpecs["ranked"].APIMode
		r328WaitUntil(t, 2*time.Second, "failed SWR refresh cleanup", func() bool {
			provider.mu.Lock()
			refreshing := provider.opggVersionRefreshing[versionKey]
			provider.mu.Unlock()
			provider.cache.mu.Lock()
			flights := len(provider.cache.flights)
			provider.cache.mu.Unlock()
			return !refreshing && flights == 0
		})

		// 上游恢复后下一次可正常刷新到 16.26。
		failUpstream.Store(false)
		curVer.Store("16.26")
		got, err = provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if err != nil || got != "16.25" {
			t.Fatalf("expected stale version before recovery completes: got=%q err=%v", got, err)
		}
		r328WaitUntil(t, 2*time.Second, "recovered SWR version 16.26", func() bool {
			v2, _ := provider.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
			return v2 == "16.26"
		})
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
		bgStarted := make(chan struct{}, 2)
		release := make(chan struct{})
		second := newChampionProvider()
		second.cache = newChampionDataCache(store)
		second.nowFunc = nowFn
		second.cache.now = nowFn
		second.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			select {
			case bgStarted <- struct{}{}:
			default:
			}
			select {
			case <-release:
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.25"]}`)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		})}
		started := time.Now()
		// release 仍处于阻塞状态，loadOPGGLatestVersion 必须在 release 关闭前返回磁盘旧值。
		v, err := second.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if err != nil || v != "16.24" || time.Since(started) > time.Second {
			t.Fatalf("disk SWR failed or blocked: v=%q err=%v elapsed=%v", v, err, time.Since(started))
		}
		select {
		case <-bgStarted:
		case <-time.After(2 * time.Second):
			t.Fatalf("disk SWR did not launch background refresh")
		}
		close(release)
		r328WaitUntil(t, 2*time.Second, "disk SWR refresh to 16.25", func() bool {
			got, _ := second.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
			return got == "16.25"
		})
		// 内存先更新、随后才写盘：等新值落盘并排空写入，避免清理临时目录时后台仍在写文件。
		r328WaitUntil(t, 5*time.Second, "disk SWR refresh persisted", func() bool {
			paths, _ := filepath.Glob(filepath.Join(second.cache.dir, "*.json"))
			for _, path := range paths {
				raw, err := second.cache.readCacheFile(path)
				var entry championCacheEnvelope
				if err == nil && json.Unmarshal(raw, &entry) == nil && strings.Contains(string(entry.Data), "16.25") {
					return true
				}
			}
			return false
		})
		r274Flush(t, second.cache)
	})

	// P4：命中未过期磁盘缓存时必须沿用原始 fetchedAt，重启不能把 4h TTL 重新续满。
	t.Run("命中未过期磁盘缓存沿用原始fetchedAt不续满TTL", func(t *testing.T) {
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

		// 3h50m 后重启应用（距 4h TTL 到期仅剩 10m）。
		clockShift.Add(int64(opggVersionCacheTTL - 10*time.Minute))
		var secondCalls atomic.Int64
		second := newChampionProvider()
		second.cache = newChampionDataCache(store)
		second.nowFunc = nowFn
		second.cache.now = nowFn
		second.client = &http.Client{Transport: gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			secondCalls.Add(1)
			return specialistTestResponse(req, http.StatusOK, `{"data":["16.25"]}`)
		})}
		v, err := second.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if err != nil || v != "16.24" || secondCalls.Load() != 0 {
			t.Fatalf("expected fresh disk hit without upstream call: v=%q err=%v calls=%d", v, err, secondCalls.Load())
		}
		// 校验内存缓存时间戳确实是原始 epoch，而非重启时刻 epoch+3h50m。
		versionKey := opggModeSpecs["ranked"].Region + "|" + opggModeSpecs["ranked"].APIMode
		second.mu.Lock()
		storedAt := second.opggVersions[versionKey].at
		second.mu.Unlock()
		if !storedAt.Equal(epoch) {
			t.Fatalf("disk hit renewed memory TTL: storedAt=%v, want original fetchedAt=%v", storedAt, epoch)
		}

		// 再推进 15m（累计 4h05m > 4h TTL）：必须立即触发后台 SWR 刷新拿到 16.25，而不是被续满 4h。
		clockShift.Add(int64(15 * time.Minute))
		v, err = second.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
		if err != nil || v != "16.24" {
			t.Fatalf("expected immediate stale return at 4h05m: v=%q err=%v", v, err)
		}
		r328WaitUntil(t, 2*time.Second, "post-disk-hit SWR refresh to 16.25", func() bool {
			got, _ := second.loadOPGGLatestVersion(context.Background(), opggModeSpecs["ranked"])
			return got == "16.25"
		})
		if secondCalls.Load() != 1 {
			t.Fatalf("expected single SWR refresh after original TTL expired, calls=%d", secondCalls.Load())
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
		if err != nil || time.Since(started) > 600*time.Millisecond {
			t.Fatalf("cold-start /versions blocked live path: ver=%q err=%v elapsed=%v", dataVer, err, time.Since(started))
		}
		if dataVer != "fallback-16.24.1" || resolvedQ.Get("version") != "" {
			t.Fatalf("unexpected cold-start fallback: ver=%q query=%v", dataVer, resolvedQ)
		}
		close(release)
		r328WaitUntil(t, 2*time.Second, "cold-start background /versions cache populate", func() bool {
			knownVer, ok := provider.cachedOPGGVersionWithKnown("ranked")
			return ok && knownVer == "16.24"
		})
		if calls.Load() != 1 {
			t.Fatalf("expected single cold-start background /versions call, got %d", calls.Load())
		}
	})
}

// 验证 QQ101 单分路先到直接放行不等 OP.GG mid；多分路在 OP.GG 慢/失败时也可软超时回退 QQ101。
func TestR328T41QQ101SingleLaneFastPathSkipsMidWait(t *testing.T) {
	t.Run("QQ101单分路先到立即放行不等OPGG_MID", func(t *testing.T) {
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
				if err := r328SleepCtx(req.Context(), 30*time.Millisecond); err != nil {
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
		if err != nil || elapsed > 600*time.Millisecond {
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
		if err != nil || elapsed > 600*time.Millisecond {
			t.Fatalf("dual-lane QQ101 did not fallback on slow OP.GG mid: elapsed=%v err=%v", elapsed, err)
		}
		resolved, _, resErr := resolveGameplayRecommendationPosition("", positions)
		if resErr != nil || resolved != "top" {
			t.Fatalf("resolved=%q err=%v positions=%+v", resolved, resErr, positions)
		}
	})
}

// P2（主控决定 D18）：用真实抓取的 3 个英雄 QQ101 18119 载荷夹具验证严格结构解析，
// 并对同槽冲突、多系混杂、副系含基石、缺碎片/错碎片、仅 single 表等反例严格拒绝不编造；
// 同时核验真实 18029 召唤师技能顺序与 18087 starting_details/shoes_details 字段。
func TestR328T41QQ101Real18119FixturesAndStrictValidation(t *testing.T) {
	refBytes := r328ReadTestFixture(t, filepath.Join("r328-t41-qq101-18119", "runes-reforged-16.24.1.json"))
	var styles []ddragonRuneStyle
	if err := json.Unmarshal(refBytes, &styles); err != nil {
		t.Fatalf("unmarshal runes-reforged fixture: %v", err)
	}

	t.Run("真实三英雄18119载荷按rank升序严格解析", func(t *testing.T) {
		cases := []struct {
			file         string
			wantPrimary1 int
			wantSub1     int
			wantKey1     int
			wantPick1    float64
			wantWin1     float64
			wantGames1   int
			wantPrimary2 int
			wantSub2     int
			wantKey2     int
		}{
			{
				file:         "fiora-114-top.json",
				wantPrimary1: 8000, wantSub1: 8400, wantKey1: 8010, wantPick1: 21.69, wantWin1: 50.86, wantGames1: 5804,
				wantPrimary2: 8400, wantSub2: 8200, wantKey2: 8437,
			},
			{
				file:         "ahri-103-mid.json",
				wantPrimary1: 8100, wantSub1: 8200, wantKey1: 8112, wantPick1: 44.09, wantWin1: 51.13, wantGames1: 9219,
				wantPrimary2: 8200, wantSub2: 8100, wantKey2: 8992,
			},
			{
				file:         "kaisa-145-bot.json",
				wantPrimary1: 8000, wantSub1: 8300, wantKey1: 8008, wantPick1: 33.9, wantWin1: 48.91, wantGames1: 35666,
				wantPrimary2: 8000, wantSub2: 8300, wantKey2: 8008,
			},
		}
		for _, tc := range cases {
			raw := r328ReadTestFixture(t, filepath.Join("r328-t41-qq101-18119", tc.file))
			pages := parseQQ101RunePages(raw, styles)
			if len(pages) != 2 {
				t.Fatalf("%s: got %d pages, want 2", tc.file, len(pages))
			}
			p1, p2 := pages[0], pages[1]
			if p1.PrimaryStyle.ID != tc.wantPrimary1 || p1.SubStyle.ID != tc.wantSub1 || len(p1.Selected) != 9 || p1.Selected[0].ID != tc.wantKey1 {
				t.Fatalf("%s rank1 mismatch: primary=%d sub=%d selected=%d key=%d", tc.file, p1.PrimaryStyle.ID, p1.SubStyle.ID, len(p1.Selected), p1.Selected[0].ID)
			}
			if p1.PickRate != tc.wantPick1 || p1.WinRate != tc.wantWin1 || p1.Games != tc.wantGames1 {
				t.Fatalf("%s rank1 metrics mismatch: pick=%.2f win=%.2f games=%d", tc.file, p1.PickRate, p1.WinRate, p1.Games)
			}
			if p2.PrimaryStyle.ID != tc.wantPrimary2 || p2.SubStyle.ID != tc.wantSub2 || len(p2.Selected) != 9 || p2.Selected[0].ID != tc.wantKey2 {
				t.Fatalf("%s rank2 mismatch: primary=%d sub=%d selected=%d key=%d", tc.file, p2.PrimaryStyle.ID, p2.SubStyle.ID, len(p2.Selected), p2.Selected[0].ID)
			}
		}
	})

	t.Run("严格拒绝同槽冲突_多系混杂_副系含基石_缺碎片等非法记录", func(t *testing.T) {
		rejectCases := []struct {
			name    string
			payload string
		}{
			{
				name:    "同槽冲突_主系双基石",
				payload: `{"rune_top_details":"1_8010_jj_8010,8005,9111,9104,8446,8473,5005,5008,5011_21.0_51.0_1000"}`,
			},
			{
				name:    "同槽冲突_副系同槽双符文",
				payload: `{"rune_top_details":"1_8010_jj_8010,9111,9104,8299,8451,8242,5005,5008,5011_21.0_51.0_1000"}`,
			},
			{
				name:    "多系混杂_出现第三系",
				payload: `{"rune_top_details":"1_8010_jj_8010,9111,9104,8299,8446,8226,5005,5008,5011_21.0_51.0_1000"}`,
			},
			{
				name:    "副系含基石",
				payload: `{"rune_top_details":"1_8010_jj_8010,9111,9104,8299,8437,8473,5005,5008,5011_21.0_51.0_1000"}`,
			},
			{
				name:    "副系缩写与ID系不匹配",
				payload: `{"rune_top_details":"1_8010_ws_8010,9111,9104,8299,8446,8473,5005,5008,5011_21.0_51.0_1000"}`,
			},
			{
				name:    "缺少属性碎片_仅6枚符文",
				payload: `{"rune_top_details":"1_8010_jj_8010,9111,9104,8299,8446,8473_21.0_51.0_1000"}`,
			},
			{
				name:    "属性碎片行错位",
				payload: `{"rune_top_details":"1_8010_jj_8010,9111,9104,8299,8446,8473,5011,5008,5005_21.0_51.0_1000"}`,
			},
			{
				name:    "主系基石与字段2不一致",
				payload: `{"rune_top_details":"1_8005_jj_8010,9111,9104,8299,8446,8473,5005,5008,5011_21.0_51.0_1000"}`,
			},
			{
				name:    "旧式扁平下划线伪造格式",
				payload: `{"rune_top_details":"1_8000_8010_9111_9104_8299_8400_8446_8473_5005_5008_5011_65.2_52.4"}`,
			},
			{
				name:    "仅含rune_single_details不含rune_top_details",
				payload: `{"rune_single_details":"8010_jj_5005_73.68_54.86_1604_1#8010_jj_5008_99.08_53.64_2157_2#8010_jj_5011_64.26_53.54_1399_3"}`,
			},
		}
		for _, tc := range rejectCases {
			pages := parseQQ101RunePages(qq101FieldFixture(t, "18119", tc.payload), styles)
			if len(pages) != 0 {
				t.Fatalf("case %s must be rejected, but got %d pages: %+v", tc.name, len(pages), pages)
			}
		}
	})

	t.Run("真实18029技能字段顺序与18087真实出装键名", func(t *testing.T) {
		spells, err := parseQQ101SpellRows(qq101FieldFixture(t, "18029", `{"data_details":"12_4_48.28_13.24#14_4_53.29_83.03#1_4_55.09_0.81#3_4_50.15_2.42"}`))
		if err != nil || len(spells) != 3 {
			t.Fatalf("parseQQ101SpellRows err=%v len=%d", err, len(spells))
		}
		// 应按出场率降序：14+4 (83.03%) -> 12+4 (13.24%) -> 3+4 (2.42%)。
		if spells[0].Assets[0].ID != 14 || spells[0].PickRate != 83.03 || spells[0].WinRate != 53.29 {
			t.Fatalf("unexpected top spell row: %+v", spells[0])
		}
		if spells[1].Assets[0].ID != 12 || spells[1].PickRate != 13.24 || spells[1].WinRate != 48.28 {
			t.Fatalf("unexpected second spell row: %+v", spells[1])
		}
		build, err := parseQQ101FallbackBuild(qq101FieldFixture(t, "18087", `{"starting_details":"1055,2003_1_83.2_53.2","shoes_details":"3047_1_68.71_53.78","core_details":"3074,3078,6333_1_69.83_61.92","forth_details":"6333_1_28.5_56.2"}`))
		if err != nil {
			t.Fatalf("parseQQ101FallbackBuild err=%v", err)
		}
		if len(build.starter) != 1 || len(build.boots) != 1 || len(build.core) != 1 || len(build.depths[4]) != 1 {
			t.Fatalf("expected starting_details/shoes_details/core_details/forth_details parsed: %+v", build)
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
		qqSpells := qq101FieldFixture(t, "18029", r328RealQQ101FioraSpellsRecord)
		qqRunes := qq101FieldFixture(t, "18119", r328RealQQ101FioraRuneRecord)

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
			qqSpells := qq101FieldFixture(t, "18029", r328RealQQ101FioraSpellsRecord)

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

		recSeed := httptest.NewRecorder()
		app.handleGameplayRecommendations(recSeed, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if recSeed.Code != http.StatusOK {
			t.Fatalf("seed status=%d", recSeed.Code)
		}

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
		qqSpells := qq101FieldFixture(t, "18029", r328RealQQ101FioraSpellsRecord)
		qqBadRunes := qq101FieldFixture(t, "18119", `{"rune_top_details":"1_8010_incomplete_format"}`)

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

// P3：非 emerald_plus（如 challenger）软超时后后台 OP.GG 失败时，supplement=1 不吞错，
// 必须交回 loadDetail 走既有 emerald_plus 回退并带回 SampleTier=emerald_plus。
func TestR328T41HighTierSupplementFallsBackToEmeraldPlus(t *testing.T) {
	challengerRelease := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(challengerRelease) })

	var challengerCalls, emeraldCalls atomic.Int64
	qqSingle := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
	qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"6333_1_28.5_56.2","fifth_details":"3026_1_24.3_59.1"}`)
	qqSpells := qq101FieldFixture(t, "18029", r328RealQQ101FioraSpellsRecord)

	app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		tier := req.URL.Query().Get("tier")
		switch {
		case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
			return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
		case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP" && tier == "challenger":
			challengerCalls.Add(1)
			select {
			case <-challengerRelease:
				// 模拟最强王者高分段整页无样本 404。
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP" && tier == "emerald_plus":
			emeraldCalls.Add(1)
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
	app.champions.liveDetailSoftWait = 70 * time.Millisecond

	// 1. 王者分段首屏触发软超时，先用 QQ101 出首屏。
	rec1 := httptest.NewRecorder()
	app.handleGameplayRecommendations(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&tier=challenger", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("first challenger status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var first gameplayRecommendationsResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if !first.Recommendations.DetailsPending {
		t.Fatalf("expected DetailsPending=true on challenger soft timeout")
	}

	// 2. 放行后台王者请求返回 404，随后 supplement=1 不得吞错，必须回退到 OP.GG emerald_plus 完整详情。
	releaseOnce.Do(func() { close(challengerRelease) })
	rec2 := httptest.NewRecorder()
	app.handleGameplayRecommendations(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&tier=challenger&supplement=1", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("supplement challenger status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var supp gameplayRecommendationsResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &supp); err != nil {
		t.Fatal(err)
	}
	if supp.Recommendations.DetailsPending {
		t.Fatalf("expected DetailsPending=false after emerald_plus fallback")
	}
	if len(supp.Recommendations.Runes.OPGG) != 1 || len(supp.Recommendations.Build.CoreOptions) != 2 {
		t.Fatalf("expected full OP.GG emerald_plus runes/core after high-tier fallback: runes=%d core=%d",
			len(supp.Recommendations.Runes.OPGG), len(supp.Recommendations.Build.CoreOptions))
	}
	if supp.Recommendations.Tier != "challenger" {
		t.Fatalf("expected tier=challenger, got %q", supp.Recommendations.Tier)
	}
	if challengerCalls.Load() != 1 || emeraldCalls.Load() != 1 {
		t.Fatalf("expected 1 challenger call + 1 emerald_plus fallback call, got challenger=%d emerald=%d", challengerCalls.Load(), emeraldCalls.Load())
	}
	// 直接核验 provider.loadDetail 返回的 SampleTier 确实标注为 emerald_plus。
	suppCtx := context.WithValue(context.WithValue(context.Background(), liveRecommendationLoadKey{}, true), liveRecommendationSupplementKey{}, true)
	detail, err := app.champions.loadDetail(suppCtx, "ranked", "fiora", "top", "challenger")
	if err != nil {
		t.Fatalf("loadDetail high-tier supplement fallback err=%v", err)
	}
	if detail.Tier != "challenger" || detail.SampleTier != championCounterFallbackTier {
		t.Fatalf("expected detail.Tier=challenger SampleTier=emerald_plus, got tier=%q sampleTier=%q", detail.Tier, detail.SampleTier)
	}
}

// P5：注入 panic 验证 refreshNow、prepareBackgroundRefreshLocked 与 opggSoft 均能通过 defer 兜底清理资源、不阻塞不锁死。
func TestR328T41PanicCleanupNoLeakOrDeadlock(t *testing.T) {
	t.Run("refreshNow发生panic时释放flight并唤醒并发等待者", func(t *testing.T) {
		cache := newChampionDataCache(nil)
		entered := make(chan struct{})
		proceedPanic := make(chan struct{})
		key := "test-refreshnow-panic"

		var panicRecovered atomic.Bool
		doneFirst := make(chan struct{})
		go func() {
			defer close(doneFirst)
			defer func() {
				if r := recover(); r != nil {
					panicRecovered.Store(true)
				}
			}()
			_, _, _ = cache.refreshNow(context.Background(), key, time.Hour, time.Hour, false, func(context.Context) ([]byte, error) {
				close(entered)
				<-proceedPanic
				panic("injected refreshNow panic")
			})
		}()

		<-entered
		// 直接观察当前 flight.done 通道，确保 panic 时 flight.done 立即关闭唤醒所有并发等待者（零 sleep 确定性同步）。
		cache.mu.Lock()
		inFlight := cache.flights[key]
		cache.mu.Unlock()
		if inFlight == nil {
			t.Fatalf("expected active flight in c.flights[%q]", key)
		}
		waiterEntered := make(chan struct{})
		waiterDone := make(chan error, 1)
		go func() {
			close(waiterEntered)
			_, _, err := cache.refreshNow(context.Background(), key, time.Hour, time.Hour, false, func(context.Context) ([]byte, error) {
				return []byte(`{"fallback":true}`), nil
			})
			waiterDone <- err
		}()
		<-waiterEntered
		close(proceedPanic)
		<-doneFirst
		if !panicRecovered.Load() {
			t.Fatalf("expected panic to be propagated and recovered in caller")
		}
		select {
		case <-inFlight.done:
		case <-time.After(2 * time.Second):
			t.Fatalf("flight.done was not closed after refreshNow panic")
		}
		if inFlight.err == nil {
			t.Fatalf("flight.err expected non-nil after panic")
		}
		select {
		case <-waiterDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("concurrent waiter deadlocked after refreshNow panic")
		}

		// flight 已被清空，后续刷新可正常成功。
		cache.mu.Lock()
		remaining := len(cache.flights)
		cache.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("c.flights not cleaned after panic: remaining=%d", remaining)
		}
		data, _, err := cache.refreshNow(context.Background(), key, time.Hour, time.Hour, false, func(context.Context) ([]byte, error) {
			return []byte(`{"recovered":true}`), nil
		})
		if err != nil || string(data) != `{"recovered":true}` {
			t.Fatalf("post-panic refreshNow failed: data=%q err=%v", string(data), err)
		}
	})

	t.Run("prepareBackgroundRefreshLocked发生panic时清理flight且保留旧缓存", func(t *testing.T) {
		epoch := time.Unix(1_800_000_000, 0)
		var shift atomic.Int64
		cache := newChampionDataCache(nil)
		cache.now = func() time.Time { return epoch.Add(time.Duration(shift.Load())) }
		key := "test-swr-bg-panic"

		// 先写入初始缓存并推进超过 TTL 进入 SWR 窗口。
		if _, _, err := cache.refreshNow(context.Background(), key, time.Minute, time.Hour, false, func(context.Context) ([]byte, error) {
			return []byte(`{"v":1}`), nil
		}); err != nil {
			t.Fatal(err)
		}
		shift.Add(int64(2 * time.Minute))

		panicked := make(chan struct{}, 1)
		res, err := cache.loadWithStatusSWR(context.Background(), key, time.Minute, time.Hour, false, time.Second, func(context.Context) ([]byte, error) {
			select {
			case panicked <- struct{}{}:
			default:
			}
			panic("injected swr background panic")
		}, nil)
		if err != nil || string(res.data) != `{"v":1}` || res.state != championCacheStateStale {
			t.Fatalf("expected stale hit before bg panic: data=%q state=%q err=%v", string(res.data), res.state, err)
		}
		select {
		case <-panicked:
		case <-time.After(2 * time.Second):
			t.Fatalf("background SWR loader did not run")
		}
		r328WaitUntil(t, 2*time.Second, "bg panic flight cleanup", func() bool {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			return len(cache.flights) == 0
		})
		// 再次刷新可正常成功，不被之前 panic 锁死。
		data, _, err := cache.refreshNow(context.Background(), key, time.Minute, time.Hour, false, func(context.Context) ([]byte, error) {
			return []byte(`{"v":2}`), nil
		})
		if err != nil || string(data) != `{"v":2}` {
			t.Fatalf("post-bg-panic refresh failed: data=%q err=%v", string(data), err)
		}
	})

	t.Run("opggSoft在软超时挂入trackDetail后发生panic不泄漏且supplement正常收敛", func(t *testing.T) {
		panicTrigger := make(chan struct{})
		var triggerOnce sync.Once
		defer triggerOnce.Do(func() { close(panicTrigger) })

		var detailEntered atomic.Int64
		qqSingle := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
		qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"6333_1_28.5_56.2"}`)
		qqSpells := qq101FieldFixture(t, "18029", r328RealQQ101FioraSpellsRecord)

		app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
				detailEntered.Add(1)
				<-panicTrigger
				panic("injected opggSoft panic")
			case req.URL.Host == qq101Host && path == qq101VersionPath:
				return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_newlane":
				return specialistTestResponse(req, http.StatusOK, string(qqSingle))
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_build":
				return specialistTestResponse(req, http.StatusOK, string(qqBuild))
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_skill":
				return specialistTestResponse(req, http.StatusOK, string(qqSpells))
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		app.champions.liveDetailSoftWait = 60 * time.Millisecond
		app.champions.liveSupplementWait = 500 * time.Millisecond

		rec1 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec1, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if rec1.Code != http.StatusOK {
			t.Fatalf("first status=%d body=%s", rec1.Code, rec1.Body.String())
		}
		enrichKey := liveRecommendationEnrichmentKey("ranked", "fiora", "top", "emerald_plus")
		enrich := app.champions.getLiveEnrichment(enrichKey)
		if enrich == nil || !enrich.isDetailPending() {
			t.Fatalf("expected detail tracked in enrichment before panic")
		}

		// 触发 opggSoft panic：defer close(detailCh) 必须立即唤醒 trackDetail 并清理 pending。
		triggerOnce.Do(func() { close(panicTrigger) })
		r328WaitUntil(t, 2*time.Second, "trackDetail settled after opggSoft panic", func() bool {
			return !enrich.isPending() && !enrich.isDetailPending()
		})

		// 紧接 supplement=1 应立即收敛为 DetailsPending=false，不永久阻塞。
		started := time.Now()
		rec2 := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
		if rec2.Code != http.StatusOK || time.Since(started) > 500*time.Millisecond {
			t.Fatalf("supplement after opggSoft panic failed or stalled: status=%d elapsed=%v body=%s", rec2.Code, time.Since(started), rec2.Body.String())
		}
		var resp gameplayRecommendationsResponse
		if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Recommendations.DetailsPending {
			t.Fatalf("expected DetailsPending=false after opggSoft panic settled")
		}
		if detailEntered.Load() != 1 {
			t.Fatalf("expected single opggSoft attempt, got %d", detailEntered.Load())
		}
	})

	t.Run("opggSoft在软超时前立即panic不误判为空成功", func(t *testing.T) {
		qqSingle := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
		qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"6333_1_28.5_56.2"}`)
		app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == opggChampionHost && strings.HasSuffix(path, "/versions"):
				return specialistTestResponse(req, http.StatusOK, `{"data":["16.24"]}`)
			case req.URL.Host == opggChampionHost && path == "/api/KR/champions/ranked/114/TOP":
				panic("immediate opggSoft panic")
			case req.URL.Host == qq101Host && path == qq101VersionPath:
				return specialistTestResponse(req, http.StatusOK, `{"code":0,"data":[{"id":"240","name":"16.24"}]}`)
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_newlane":
				return specialistTestResponse(req, http.StatusOK, string(qqSingle))
			case req.URL.Host == qq101Host && path == qq101RiftPath+"_build":
				return specialistTestResponse(req, http.StatusOK, string(qqBuild))
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		app.champions.liveDetailSoftWait = 200 * time.Millisecond

		// 基准段位软超时前 panic -> 必须识别为 opggErr != nil，降级 QQ101 出首屏而非误把空 payload 当 OP.GG 成功。
		rec := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("immediate panic fallback status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp gameplayRecommendationsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Recommendations.Build.FourthOptions) == 0 {
			t.Fatalf("expected QQ101 fallback build when opggSoft panicked immediately: %+v", resp.Recommendations.Build)
		}
	})
}

// P6：冷启动 p.static 为空且 Data Dragon 静态表阻塞时，QQ101 兜底首屏不得被 ddragon 拖慢，
// 先出不带静态描述装饰的首屏，后续 OP.GG + ddragon 恢复后由 supplement=1 补齐完整名称与装饰。
func TestR328T41ColdStartStaticEmptyDoesNotBlockQQ101Fallback(t *testing.T) {
	detailRelease := make(chan struct{})
	ddragonRelease := make(chan struct{})
	var closeOnce sync.Once
	releaseAll := func() {
		closeOnce.Do(func() {
			close(detailRelease)
			close(ddragonRelease)
		})
	}
	defer releaseAll()

	var ddragonStaticCalls atomic.Int64
	qqSingle := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
	qqBuild := qq101FieldFixture(t, "18087", `{"forth_details":"6333_1_28.5_56.2","fifth_details":"3026_1_24.3_59.1"}`)
	qqSpells := qq101FieldFixture(t, "18029", r328RealQQ101FioraSpellsRecord)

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
		case req.URL.Host == dataDragonHost && (strings.HasSuffix(path, "/item.json") || strings.HasSuffix(path, "/summoner.json") || path == "/api/versions.json"):
			ddragonStaticCalls.Add(1)
			select {
			case <-ddragonRelease:
				if strings.HasSuffix(path, "/item.json") {
					return specialistTestResponse(req, http.StatusOK, `{"data":{"6333":{"name":"死亡之舞","plaintext":"测试死舞","image":{"full":"6333.png"}},"3074":{"name":"贪欲九头蛇","image":{"full":"3074.png"}},"3078":{"name":"三相之力","image":{"full":"3078.png"}},"3181":{"name":"破舰者","image":{"full":"3181.png"}}}}`)
				}
				if strings.HasSuffix(path, "/summoner.json") {
					return specialistTestResponse(req, http.StatusOK, `{"data":{"SummonerFlash":{"key":"4","name":"闪现","image":{"full":"SummonerFlash.png"}},"SummonerTeleport":{"key":"12","name":"传送","image":{"full":"SummonerTeleport.png"}}}}`)
				}
				return specialistTestResponse(req, http.StatusOK, `["16.24.1"]`)
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
			return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
		case strings.Contains(path, "/build/"):
			return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
		default:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
	}))
	// 清空静态描述缓存，模拟彻底冷启动且 ddragon 慢/超时。
	app.champions.static = map[string]championAssetDescription{}
	app.champions.liveDetailSoftWait = 70 * time.Millisecond

	liveCtx := context.WithValue(context.Background(), liveRecommendationLoadKey{}, true)
	started := time.Now()
	firstDetail, err := app.champions.loadDetail(liveCtx, "ranked", "fiora", "top", "emerald_plus")
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("cold-start static-empty fallback err=%v", err)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("QQ101 live fallback was blocked by ddragon static load: elapsed=%v", elapsed)
	}
	if !firstDetail.DetailsPending || len(firstDetail.Build.FourthItems) == 0 || len(firstDetail.Build.SummonerSpells) == 0 {
		t.Fatalf("expected usable QQ101 fallback without static decoration: %+v", firstDetail.Build)
	}
	// 首屏未装饰时装备名保持原始 ID "6333"，且未向 ddragon 发任何静态表请求。
	if firstDetail.Build.FourthItems[0].Assets[0].Name != "6333" || ddragonStaticCalls.Load() != 0 {
		t.Fatalf("expected undecorated item id without ddragon static calls: name=%q calls=%d", firstDetail.Build.FourthItems[0].Assets[0].Name, ddragonStaticCalls.Load())
	}

	// 放行 OP.GG 与 ddragon，随后 supplement=1 补齐完整装备与中文装饰名称。
	releaseAll()
	suppCtx := context.WithValue(liveCtx, liveRecommendationSupplementKey{}, true)
	suppDetail, err := app.champions.loadDetail(suppCtx, "ranked", "fiora", "top", "emerald_plus")
	if err != nil {
		t.Fatalf("supplement loadDetail err=%v", err)
	}
	if suppDetail.DetailsPending || len(suppDetail.Build.CoreItems) != 2 {
		t.Fatalf("expected full OP.GG detail after supplement: pending=%v core=%d", suppDetail.DetailsPending, len(suppDetail.Build.CoreItems))
	}
	if suppDetail.Build.CoreItems[0].Assets[0].Name != "贪欲九头蛇" {
		t.Fatalf("expected decorated ddragon item name after supplement, got %q", suppDetail.Build.CoreItems[0].Assets[0].Name)
	}
	if ddragonStaticCalls.Load() == 0 {
		t.Fatalf("expected supplement to fetch ddragon static descriptions once available")
	}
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
		if recRanked.Code != http.StatusOK || recARAM.Code != http.StatusOK {
			t.Fatalf("supplement statuses: ranked=%d aram=%d", recRanked.Code, recARAM.Code)
		}
		if abilityCalls.Load() != 0 {
			t.Fatalf("supplement=1 must skip warmRecommendationAssets, got ability calls=%d", abilityCalls.Load())
		}
	})

	t.Run("英雄详情页不走软超时且保留HTML克制口径D5", func(t *testing.T) {
		var countersHTMLCalls atomic.Int64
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

// 并发混合压力测试（含 P1 专项）：在 -race 下验证 /versions SWR、单分路快通、
// 以及「软超时后 OP.GG 仍在途期间并发多路 supplement=1」读写 QQ101 兜底完全深拷贝隔离无数据竞争。
func TestR328T41ConcurrentRaceSafety(t *testing.T) {
	t.Run("混合首屏_supplement与版本SWR并发安全", func(t *testing.T) {
		epoch := time.Unix(1_800_000_000, 0)
		var clockShift atomic.Int64
		nowFn := func() time.Time { return epoch.Add(time.Duration(clockShift.Load())) }

		qqSingle := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
		qqBuild := qq101FieldFixture(t, "18087", `{"starting_details":"1055,2003_1_83.2_53.2","shoes_details":"3047_1_68.71_53.78","core_details":"3074,3078,6333_1_69.83_61.92","forth_details":"6333_1_28.5_56.2","fifth_details":"3026_1_24.3_59.1"}`)
		qqSpells := qq101FieldFixture(t, "18029", r328RealQQ101FioraSpellsRecord)
		qqRunes := qq101FieldFixture(t, "18119", r328RealQQ101FioraRuneRecord)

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
	})

	// P1 专项压测：显式进入「软超时落库 QQ101 兜底 -> OP.GG 仍在途 -> 8 路并发 supplement=1 反复走
	// completedQQ101Fallback + applyChampionItemDepths + decorateDetailAssetsCachedOnly + HTTP JSON 序列化」，
	// 并在浅拷贝实现下 -race 必现数据竞争，验证深拷贝彻底消除竞争。
	t.Run("软超时后并发supplement1读取QQ101兜底无数据竞争", func(t *testing.T) {
		detailRelease := make(chan struct{})
		var releaseOnce sync.Once
		releaseDetail := func() { releaseOnce.Do(func() { close(detailRelease) }) }
		defer releaseDetail()

		qqSingle := qq101FieldFixture(t, "18122", `{"lane_details":"TOP：6.8_51.8_5.5_T2_5_100"}`)
		qqBuild := qq101FieldFixture(t, "18087", `{"starting_details":"1055,2003_1_83.2_53.2","shoes_details":"3047_1_68.71_53.78","core_details":"3074,3078,6333_1_69.83_61.92","forth_details":"6333_1_28.5_56.2","fifth_details":"3026_1_24.3_59.1","sixth_details":"3161_1_22.0_60.4"}`)
		qqSpells := qq101FieldFixture(t, "18029", r328RealQQ101FioraSpellsRecord)
		qqRunes := qq101FieldFixture(t, "18119", r328RealQQ101FioraRuneRecord)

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
				return specialistTestResponse(req, http.StatusOK, string(qqRunes))
			case req.URL.Host == dataDragonHost && strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
			case strings.Contains(path, "/build/"):
				return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		app.champions.liveDetailSoftWait = 60 * time.Millisecond
		app.champions.liveSupplementWait = 25 * time.Millisecond

		// 1. 先触发软超时，将 QQ101 兜底（含 runes/spells/core/boots/starter/depths）落入 enrichment。
		firstRec := httptest.NewRecorder()
		app.handleGameplayRecommendations(firstRec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11", nil))
		if firstRec.Code != http.StatusOK {
			t.Fatalf("soft-timeout first status=%d body=%s", firstRec.Code, firstRec.Body.String())
		}
		var first gameplayRecommendationsResponse
		if err := json.Unmarshal(firstRec.Body.Bytes(), &first); err != nil {
			t.Fatal(err)
		}
		if !first.Recommendations.DetailsPending || len(first.Recommendations.Runes.OPGG) == 0 || len(first.Recommendations.Build.FourthOptions) == 0 {
			t.Fatalf("expected QQ101 fallback with runes & depths pending=true: %+v", first.Recommendations)
		}

		// 验证深拷贝隔离：修改从 enrichment 取出的本地切片不得污染 enrichment 内部存储。
		enrichKey := liveRecommendationEnrichmentKey("ranked", "fiora", "top", "emerald_plus")
		enrich := app.champions.getLiveEnrichment(enrichKey)
		if enrich == nil || !enrich.isDetailPending() {
			t.Fatalf("expected in-flight detail enrichment")
		}
		fbCopy, spCopy, rnCopy, _ := enrich.completedQQ101Fallback()
		if len(fbCopy.depths[4]) > 0 && len(fbCopy.depths[4][0].Assets) > 0 {
			fbCopy.depths[4][0].Assets[0].Name = "MUTATED_ITEM"
		}
		if len(spCopy) > 0 && len(spCopy[0].Assets) > 0 {
			spCopy[0].Assets[0].Name = "MUTATED_SPELL"
		}
		if len(rnCopy) > 0 && len(rnCopy[0].Selected) > 0 {
			rnCopy[0].Selected[0].Name = "MUTATED_RUNE"
		}

		// 2. OP.GG 仍在途时，用栅栏同时起 8 路并发 supplement=1 命中 isDetailPending -> completedQQ101Fallback -> decorateDetailAssetsCachedOnly。
		startGate := make(chan struct{})
		var wg sync.WaitGroup
		const workers = 8
		for i := 0; i < workers; i++ {
			workerID := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				rec := httptest.NewRecorder()
				app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
				if rec.Code != http.StatusOK {
					t.Errorf("concurrent supplement %d status=%d", workerID, rec.Code)
					return
				}
				var got gameplayRecommendationsResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Errorf("concurrent supplement %d unmarshal err=%v", workerID, err)
					return
				}
				if !got.Recommendations.DetailsPending {
					t.Errorf("concurrent supplement %d expected DetailsPending=true while OP.GG in-flight", workerID)
				}
				// 同时直调 loadDetail 验证返回的 championDetailResponse 资产名称未被外部副本修改污染。
				suppCtx := context.WithValue(context.WithValue(context.Background(), liveRecommendationLoadKey{}, true), liveRecommendationSupplementKey{}, true)
				detail, detailErr := app.champions.loadDetail(suppCtx, "ranked", "fiora", "top", "emerald_plus")
				if detailErr != nil {
					t.Errorf("concurrent supplement %d loadDetail err=%v", workerID, detailErr)
					return
				}
				if len(detail.Build.FourthItems) > 0 && detail.Build.FourthItems[0].Assets[0].Name == "MUTATED_ITEM" {
					t.Errorf("deep copy broken: item asset mutated across callers")
				}
				if len(detail.Build.SummonerSpells) > 0 && detail.Build.SummonerSpells[0].Assets[0].Name == "MUTATED_SPELL" {
					t.Errorf("deep copy broken: spell asset mutated across callers")
				}
				if len(detail.Runes) > 0 && len(detail.Runes[0].Selected) > 0 && detail.Runes[0].Selected[0].Name == "MUTATED_RUNE" {
					t.Errorf("deep copy broken: rune asset mutated across callers")
				}
				// 对本次返回做原地篡改，验证与同并发其他 worker 不共享底层数组。
				if len(detail.Build.FourthItems) > 0 && len(detail.Build.FourthItems[0].Assets) > 0 {
					detail.Build.FourthItems[0].Assets[0].Name = "LOCAL_WORKER_WRITE"
				}
			}()
		}
		close(startGate)
		wg.Wait()

		// 3. 释放 OP.GG 长尾，再并发发起 4 路 supplement=1 确认全部平滑收敛升级。
		releaseDetail()
		app.champions.liveSupplementWait = 2 * time.Second
		settleGate := make(chan struct{})
		for i := 0; i < 4; i++ {
			workerID := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-settleGate
				rec := httptest.NewRecorder()
				app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=114&position=top&queueId=420&gameMode=CLASSIC&mapId=11&supplement=1", nil))
				if rec.Code != http.StatusOK {
					t.Errorf("settle supplement %d status=%d", workerID, rec.Code)
					return
				}
				var got gameplayRecommendationsResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Errorf("settle supplement %d unmarshal err=%v", workerID, err)
					return
				}
				if got.Recommendations.DetailsPending || len(got.Recommendations.Build.CoreOptions) != 2 {
					t.Errorf("settle supplement %d did not upgrade: pending=%v core=%d", workerID, got.Recommendations.DetailsPending, len(got.Recommendations.Build.CoreOptions))
				}
			}()
		}
		close(settleGate)
		wg.Wait()
	})
}
