package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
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

	// 4. 大体积响应即使含全局 i18n 噪声（"数据不足" / "not enough data"），只要出现非空构筑主体正向锚点（如含实际 ID 的 core_items），
	// 就不得误判为空页，必须识别为结构漂移并计入熔断。
	buildBodyWithI18nNoise := []byte(`1:["$","main",null,{"i18n":{"empty":"not enough data / 数据不足"},"core_items":[{"ids":[3074,3078]}],"pad":"` + strings.Repeat("B", 55<<10) + `"}]`)
	if isOPGGItemDepthEmptySamplePage(buildBodyWithI18nNoise, string(buildBodyWithI18nNoise)) {
		t.Fatal("page with build-body anchor must not be classified as empty-sample page")
	}
	if !isOPGGItemDepthStructuralDrift(buildBodyWithI18nNoise, string(buildBodyWithI18nNoise), nil) {
		t.Fatal("large page with build-body anchor but no depth_ must be classified as structural drift")
	}

	// 5. 冷门空页含空数组（"core_items":[] 等）或无实际 ID 的占位结构时，不得误判为构筑主体锚点，仍识别为空样本页。
	for _, sample := range []struct {
		name string
		body string
	}{
		{"空数组props", `1:["$","main",null,{"notice":"数据不足","core_items":[],"starter_items":[],"item_builds":[],"rune_pages":[],"skill_masteries":[],"pad":"` + strings.Repeat("C", 55<<10) + `"}]`},
		{"空对象无ID", `1:["$","main",null,{"notice":"not enough data","core_items":[{"ids":[]}],"rune_pages":[{}],"metaType":"item","pad":"` + strings.Repeat("D", 55<<10) + `"}]`},
		{"metaId为零", `1:["$","main",null,{"notice":"暂无数据","node":{"metaType":"item","metaId":0},"pad":"` + strings.Repeat("E", 55<<10) + `"}]`},
	} {
		raw := []byte(sample.body)
		if hasOPGGBuildBodyAnchor(raw, sample.body) {
			t.Fatalf("%s must not match build-body anchor", sample.name)
		}
		if !isOPGGItemDepthEmptySamplePage(raw, sample.body) {
			t.Fatalf("%s must remain empty-sample page", sample.name)
		}
		if isOPGGItemDepthStructuralDrift(raw, sample.body, nil) {
			t.Fatalf("%s must not be classified as structural drift", sample.name)
		}
	}
	for _, sample := range []struct {
		name string
		body string
	}{
		{"RSC装备metaId", `1:["$","tr","core_items_0",{"metaType":"item","metaId":3157}]`},
		{"RSC倒序符文metaId", `1:["$","tr","rune_0",{"metaId":8010,"metaType":"rune"}]`},
		{"非空rune_pages", `{"rune_pages":[{"builds":[{"primary_page_id":8000,"primary_rune_ids":[8010]}]}]}`},
		{"非空skill_masteries", `{"skill_masteries":[{"ids":["Q","W","E"]}]}`},
	} {
		if !hasOPGGBuildBodyAnchor([]byte(sample.body), sample.body) {
			t.Fatalf("%s must match build-body anchor", sample.name)
		}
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
		var versions aramkitVersions
		r307Fixture(t, "versions", &versions)
		v, _ := selectARAMKitVersion(versions)
		aramkitFiles := map[string][]byte{"/data/versions.json": r307Fixture(t, "versions", nil)}
		for _, item := range []struct{ remote, fixture string }{
			{"champions", "champion-identities"},
			{"augments", "augment-resources"},
			{"items", "item-resources"},
			{"summoner-spells", "spell-resources"},
			{"archetypes", "archetypes"},
		} {
			aramkitFiles["/"+v.ResourcePath+"/zh-CN/resources/"+item.remote+".json"] = r307Fixture(t, item.fixture, nil)
		}
		for _, item := range []struct{ remote, fixture string }{
			{"champion-rankings", "champion-rankings"},
			{"augment-rankings", "augment-rankings"},
			{"augment-rarity", "augment-rarity"},
			{"champion-details/157", "champion-157"},
		} {
			aramkitFiles["/"+v.DataPath+"/stats/all/"+item.remote+".json"] = r307Fixture(t, item.fixture, nil)
		}

		app := r328TestApp(t, gameplayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case req.URL.Host == aramkitDataCN:
				if body, ok := aramkitFiles[path]; ok {
					return specialistTestResponse(req, http.StatusOK, string(body))
				}
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			case req.URL.Host == dataDragonHost && strings.Contains(path, "/champion/"):
				abilityCalls.Add(1)
				return specialistTestResponse(req, http.StatusGatewayTimeout, `{}`)
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		}))
		r := r307Resources(t)
		app.champions.championMeta = r.Metadata
		app.champions.championIDs["yasuo"] = 157
		app.champions.championKeys["yasuo"] = "Yasuo"
		app.champions.aramkitClient().dir = t.TempDir()

		rec := httptest.NewRecorder()
		app.handleGameplayRecommendations(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/recommendations?championId=157&position=other&queueId=2400&gameMode=KIWI&mapId=12", nil))
		// 给任何意外后台 goroutine 极短调度机会
		time.Sleep(30 * time.Millisecond)
		if abilityCalls.Load() != 0 {
			t.Fatalf("hextech-aram must skip warmRecommendationAssets, got ability calls=%d", abilityCalls.Load())
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200 for hextech-aram with ARAMKit mock, got %d body=%s", rec.Code, rec.Body.String())
		}
		var resp gameplayRecommendationsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Recommendations.Source != "hextech-aram" || len(resp.Recommendations.Augments) == 0 || len(resp.Recommendations.Build.CoreOptions) == 0 || len(resp.Recommendations.ItemRanking) == 0 {
			t.Fatalf("incomplete ARAMKit recommendations: source=%q augments=%d core=%d items=%d", resp.Recommendations.Source, len(resp.Recommendations.Augments), len(resp.Recommendations.Build.CoreOptions), len(resp.Recommendations.ItemRanking))
		}
		if len(resp.Recommendations.Augments[0].Assets) == 0 || resp.Recommendations.Augments[0].Assets[0].Path == "" || len(resp.Recommendations.ItemRanking[0].Assets) == 0 || resp.Recommendations.ItemRanking[0].Assets[0].Path == "" {
			t.Fatalf("expected non-empty augment and item icon paths: augment=%+v item=%+v", resp.Recommendations.Augments[0].Assets, resp.Recommendations.ItemRanking[0].Assets)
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

// TestR328T46DDragonWarmupTimeoutDoesNotLockForegroundAndPartialStaticNotPinned 验证：
// 1. 无本地缓存冷启动时，后台预热超时绝不把全局或技能资源打入冷却表，随后前台首次请求照常拉取成功；
// 2. 即使资源已进入冷却表且无本地缓存，前台必需请求仍照常发起并清冷却，而 supplement=1 仍快速短路；
// 3. loadStaticDescriptions 任一静态表（item/summoner/runesReforged）缺失时不固化 p.static，下次可补齐。
func TestR328T46DDragonWarmupTimeoutDoesNotLockForegroundAndPartialStaticNotPinned(t *testing.T) {
	t.Run("无缓存预热超时后前台首次请求仍能拿到数据", func(t *testing.T) {
		epoch := time.Unix(1_800_000_000, 0)
		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.cache.now = func() time.Time { return epoch }
		provider.nowFunc = func() time.Time { return epoch }
		provider.ddragonWarmBudget = 35 * time.Millisecond
		provider.patch = "16.24.1"
		provider.championKeys["fiora"] = "Fiora"

		// 生成 >= 100 英雄的最小目录 fixture 满足 loadCatalog 校验
		var champEntries []string
		for i := 1; i <= 105; i++ {
			id := "Champ" + strconv.Itoa(i)
			if i == 1 {
				id = "Fiora"
			}
			champEntries = append(champEntries, `"`+id+`":{"id":"`+id+`","key":"`+strconv.Itoa(i)+`","name":"英雄`+strconv.Itoa(i)+`","title":"称号","image":{"full":"`+id+`.png"}}`)
		}
		champCatalogJSON := `{"data":{` + strings.Join(champEntries, ",") + `}}`
		itemJSON := `{"data":{"3074":{"name":"贪欲九头蛇","image":{"full":"3074.png"},"gold":{"total":3300,"purchasable":true}}}}`
		spellJSON := `{"data":{"SummonerFlash":{"key":"4","name":"闪现","image":{"full":"SummonerFlash.png"}}}}`
		abilityJSON := `{"data":{"Fiora":{"partype":"法力","spells":[
			{"id":"FioraQ","name":"破空斩","description":"突刺","image":{"full":"FioraQ.png"}},
			{"id":"FioraW","name":"劳伦特心眼刀","description":"格挡","image":{"full":"FioraW.png"}},
			{"id":"FioraE","name":"夺命连刺","description":"连击","image":{"full":"FioraE.png"}},
			{"id":"FioraR","name":"无双挑战","description":"破绽","image":{"full":"FioraR.png"}}
		]}}}`

		provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if err := r328SleepCtx(req.Context(), 80*time.Millisecond); err != nil {
				return nil, err
			}
			path := req.URL.Path
			switch {
			case path == "/api/versions.json":
				return specialistTestResponse(req, http.StatusOK, `["16.24.1"]`)
			case strings.HasSuffix(path, "/champion.json"):
				return specialistTestResponse(req, http.StatusOK, champCatalogJSON)
			case strings.HasSuffix(path, "/item.json"):
				return specialistTestResponse(req, http.StatusOK, itemJSON)
			case strings.HasSuffix(path, "/summoner.json"):
				return specialistTestResponse(req, http.StatusOK, spellJSON)
			case strings.HasSuffix(path, "/runesReforged.json"):
				return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
			case strings.HasSuffix(path, "/champion/Fiora.json"):
				return specialistTestResponse(req, http.StatusOK, abilityJSON)
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		})}

		// 1. 触发 35ms 后台预热，80ms 上游会导致预热全部超时。
		provider.warmRecommendationAssets(t.Context(), "fiora")
		time.Sleep(100 * time.Millisecond)

		provider.mu.Lock()
		cooldownLen := len(provider.ddragonFailCooldown)
		provider.mu.Unlock()
		if cooldownLen != 0 {
			t.Fatalf("background warmup timeout must not populate ddragonFailCooldown, got %d entries", cooldownLen)
		}

		// 2. 前台首次请求（正常超时 2s）必须全部成功拿到数据，不会被 2-3 分钟冷却锁死。
		fgCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		catalog, err := provider.loadCatalog(fgCtx)
		if err != nil || len(catalog.Champions) < 100 {
			t.Fatalf("foreground loadCatalog failed after warmup timeout: len=%d err=%v", len(catalog.Champions), err)
		}
		var detail championDetailResponse
		detail.Build.CoreItems = []championMetricRow{{Assets: []championAsset{{ID: 3074, Kind: "item", Name: "3074", Source: "ddragon", Path: "/cdn/16.24.1/img/item/3074.png"}}}}
		detail.Build.Skills = []championMetricRow{{SkillPriority: []string{"Q"}, Assets: []championAsset{{Kind: "skill", Name: "Q"}}}}
		provider.decorateDetailAssets(fgCtx, "fiora", &detail)
		if detail.Build.CoreItems[0].Assets[0].Name != "贪欲九头蛇" {
			t.Fatalf("foreground decorateDetailAssets failed after warmup timeout: got %+v", detail.Build.CoreItems[0].Assets[0])
		}
		if detail.Build.Skills[0].Assets[0].Name != "破空斩" {
			t.Fatalf("foreground ability decoration failed after warmup timeout: got %+v", detail.Build.Skills[0].Assets[0])
		}

		// 3. 即使手动让 runesReforged.json 处于冷却且无本地缓存，前台 structuredRunes 仍照常拉取不空白；
		// 而 supplement=1 补拉无缓存时依然快速短路。
		provider.cache = newChampionDataCache(nil)
		provider.mu.Lock()
		provider.static = map[string]championAssetDescription{}
		provider.mu.Unlock()
		runeKey := championCacheKey(dataDragonHost, "/cdn/16.24.1/data/zh_CN/runesReforged.json", "", "application/json")
		itemKey := championCacheKey(dataDragonHost, "/cdn/16.24.1/data/zh_CN/item.json", "", "application/json")
		provider.recordDDragonResourceCooldown(runeKey, 2*time.Minute)
		provider.recordDDragonResourceCooldown(itemKey, 2*time.Minute)

		runes := provider.structuredRunes(fgCtx, []opggRunePage{{Builds: []opggRuneBuild{{PrimaryPageID: 8000, SecondaryPageID: 8400, PrimaryRuneIDs: []int{8010, 9111, 9104, 8014}, SecondaryRuneIDs: []int{8444, 8451}}}}})
		if len(runes) == 0 {
			t.Fatal("foreground structuredRunes must not be blocked by empty-cache cooldown")
		}
		if provider.ddragonResourceInCooldown(runeKey) {
			t.Fatal("successful foreground fetch must clear cooldown")
		}
		suppCtx := context.WithValue(fgCtx, liveRecommendationSupplementKey{}, true)
		started := time.Now()
		_, suppErr := provider.fetch(suppCtx, dataDragonHost, "/cdn/16.24.1/data/zh_CN/item.json", nil, championJSONMax, "application/json")
		if !errors.Is(suppErr, errDDragonResourceCooldown) || time.Since(started) >= 50*time.Millisecond {
			t.Fatalf("supplement without cache should stay short-circuited during cooldown: err=%v elapsed=%v", suppErr, time.Since(started))
		}
	})

	t.Run("残缺静态数据不固化到p.static下次可补齐", func(t *testing.T) {
		epoch := time.Unix(1_800_000_000, 0)
		var itemHealthy atomic.Bool
		var itemCalls, spellCalls, runeCalls atomic.Int64

		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.cache.now = func() time.Time { return epoch }
		provider.nowFunc = func() time.Time { return epoch }
		provider.patch = "16.24.1"
		provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case strings.HasSuffix(path, "/item.json"):
				itemCalls.Add(1)
				if !itemHealthy.Load() {
					return specialistTestResponse(req, http.StatusServiceUnavailable, `{}`)
				}
				return specialistTestResponse(req, http.StatusOK, `{"data":{"3074":{"name":"贪欲九头蛇","image":{"full":"3074.png"},"gold":{"total":3300,"purchasable":true}}}}`)
			case strings.HasSuffix(path, "/summoner.json"):
				spellCalls.Add(1)
				return specialistTestResponse(req, http.StatusOK, `{"data":{"SummonerFlash":{"key":"4","name":"闪现","image":{"full":"SummonerFlash.png"}}}}`)
			case strings.HasSuffix(path, "/runesReforged.json"):
				runeCalls.Add(1)
				return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		})}

		// 第 1 次：item.json 失败，summoner 与 runesReforged 成功 -> 返回已有部分，但绝不固化 p.static。
		first, err := provider.loadStaticDescriptions(t.Context())
		if err != nil {
			t.Fatalf("partial loadStaticDescriptions unexpected err=%v", err)
		}
		if _, hasItem := first["item/3074.png"]; hasItem {
			t.Fatal("failed item.json should not produce item entry")
		}
		if _, hasSpell := first["spell-id/4"]; !hasSpell {
			t.Fatal("expected spell entry in partial response")
		}
		if _, pinned := provider.lookupCachedStaticDescriptions(); pinned {
			t.Fatal("incomplete static descriptions must not be pinned to p.static")
		}

		// 第 2 次：item.json 恢复 -> 补齐装备并固化 p.static，且已缓存的 summoner/runesReforged 不重发网络请求。
		itemHealthy.Store(true)
		second, err := provider.loadStaticDescriptions(t.Context())
		if err != nil {
			t.Fatalf("second loadStaticDescriptions err=%v", err)
		}
		if second["item/3074.png"].Name != "贪欲九头蛇" || second["spell-id/4"].Name != "闪现" || second["perk/8010"].Name == "" {
			t.Fatalf("expected complete static descriptions after recovery: item=%+v spell=%+v perk=%+v", second["item/3074.png"], second["spell-id/4"], second["perk/8010"])
		}
		if spellCalls.Load() != 1 || runeCalls.Load() != 1 || itemCalls.Load() != 2 {
			t.Fatalf("expected cached spell/rune reuse and single item retry, got item=%d spell=%d rune=%d", itemCalls.Load(), spellCalls.Load(), runeCalls.Load())
		}
		if cached, pinned := provider.lookupCachedStaticDescriptions(); !pinned || cached["item/3074.png"].Name != "贪欲九头蛇" {
			t.Fatalf("complete static descriptions should be pinned to p.static: pinned=%v", pinned)
		}
	})

	t.Run("单一静态表长期故障无缓存时前台必需请求短退避12秒且不锁死2分钟", func(t *testing.T) {
		epoch := time.Unix(1_800_000_000, 0)
		var timeShift atomic.Int64
		nowFn := func() time.Time { return epoch.Add(time.Duration(timeShift.Load())) }
		var itemHealthy atomic.Bool
		var itemCalls, spellCalls, runeCalls atomic.Int64

		provider := newChampionProvider()
		provider.cache = newChampionDataCache(nil)
		provider.cache.now = nowFn
		provider.nowFunc = nowFn
		provider.patch = "16.24.1"
		provider.ddragonCooldownTTL = 2 * time.Minute
		provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			switch {
			case strings.HasSuffix(path, "/item.json"):
				itemCalls.Add(1)
				if !itemHealthy.Load() {
					return specialistTestResponse(req, http.StatusServiceUnavailable, `{}`)
				}
				return specialistTestResponse(req, http.StatusOK, `{"data":{"3074":{"name":"贪欲九头蛇","image":{"full":"3074.png"},"gold":{"total":3300,"purchasable":true}}}}`)
			case strings.HasSuffix(path, "/summoner.json"):
				spellCalls.Add(1)
				return specialistTestResponse(req, http.StatusOK, `{"data":{"SummonerFlash":{"key":"4","name":"闪现","image":{"full":"SummonerFlash.png"}}}}`)
			case strings.HasSuffix(path, "/runesReforged.json"):
				runeCalls.Add(1)
				return specialistTestResponse(req, http.StatusOK, r328FioraRunesReforgedFixture)
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		})}

		fgCtx := withDDragonForegroundRequired(t.Context())
		// 第 1 次前台必需请求：item.json 503 失败 -> 写入 12 秒前台短退避。
		first, err := provider.loadStaticDescriptions(fgCtx)
		if err != nil || first["spell-id/4"].Name != "闪现" {
			t.Fatalf("first foreground loadStaticDescriptions unexpected: err=%v spell=%+v", err, first["spell-id/4"])
		}
		if itemCalls.Load() != 1 {
			t.Fatalf("expected 1 item attempt, got %d", itemCalls.Load())
		}

		// 3 秒后第 2 次前台必需请求：在 12 秒短退避内，0 次新增 item.json 网络请求，防止请求风暴。
		timeShift.Add(int64(3 * time.Second))
		second, err := provider.loadStaticDescriptions(fgCtx)
		if err != nil || second["spell-id/4"].Name != "闪现" {
			t.Fatalf("second foreground loadStaticDescriptions unexpected: err=%v", err)
		}
		if itemCalls.Load() != 1 {
			t.Fatalf("foreground short backoff must suppress repeated item.json requests within 12s, got calls=%d", itemCalls.Load())
		}

		// 推进至 13 秒（短退避到期，但仍远小于 2 分钟主冷却）：item.json 恢复后立即可拉通并固化 p.static。
		timeShift.Add(int64(10 * time.Second))
		itemHealthy.Store(true)
		third, err := provider.loadStaticDescriptions(fgCtx)
		if err != nil || third["item/3074.png"].Name != "贪欲九头蛇" {
			t.Fatalf("foreground request must recover after 12s short backoff (not locked for 2m): err=%v item=%+v", err, third["item/3074.png"])
		}
		if itemCalls.Load() != 2 || spellCalls.Load() != 1 || runeCalls.Load() != 1 {
			t.Fatalf("unexpected upstream call counts after recovery: item=%d spell=%d rune=%d", itemCalls.Load(), spellCalls.Load(), runeCalls.Load())
		}
		if _, pinned := provider.lookupCachedStaticDescriptions(); !pinned {
			t.Fatal("complete static descriptions should be pinned after foreground recovery")
		}
	})
}

// TestR328T46PublicizeMatchReferencesUpdatesRevision 验证后端在 publicizeMatchReferencesWithProIndex
// 写入 TagsAvailable/Keyword、ProPlayer、IsCurrent 后推进 match.Revision，避免同 revision 漏更新。
func TestR328T46PublicizeMatchReferencesUpdatesRevision(t *testing.T) {
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	a := &app{storage: store}
	fakerPUUID := "11111111-2222-3333-4444-555555555555"
	baseMatch := func(tagBlocked bool) gameplayMatch {
		m := gameplayMatch{
			GameID:  99001,
			QueueID: 420,
			Participants: []gameplayParticipant{{
				ParticipantID: 1,
				GameName:      "Faker",
				TagLine:       "KR1",
				reference:     gameplayReference{PlayerRef: fakerPUUID, GameName: "Faker", TagLine: "KR1", Region: "kr", TagBlocked: tagBlocked, TagVisibilityKnown: true},
			}},
		}
		applyMatchScores(&m)
		return m
	}

	m1 := baseMatch(true)
	a.publicizeMatchReferencesWithProIndex(&m1, proIdentityIndex{})
	if m1.Revision == "" {
		t.Fatal("expected non-empty revision after publicizeMatchReferencesWithProIndex")
	}

	// 1. 写入 stored match tags（TagsAvailable + Keyword）-> Revision 必须变化。
	tagPayload, _ := json.Marshal(matchTagDisk{Version: matchTagModelVersion(), Participants: []participantMatchTags{{ParticipantID: 1, Keyword: "carry"}}})
	if err := writeLocalStoreFile(store, matchTagsFile(dataSourceRiot, "kr", 99001), tagPayload); err != nil {
		t.Fatal(err)
	}
	m2 := baseMatch(true)
	a.publicizeMatchReferencesWithProIndex(&m2, proIdentityIndex{})
	if !m2.TagsAvailable || m2.Participants[0].Keyword != "carry" {
		t.Fatalf("expected stored tags attached: tagsAvailable=%v keyword=%q", m2.TagsAvailable, m2.Participants[0].Keyword)
	}
	if m2.Revision == m1.Revision {
		t.Fatalf("TagsAvailable/Keyword update must advance Revision: both=%q", m2.Revision)
	}

	// 2. 写入 ProPlayer -> Revision 必须变化。
	proIndex := proIdentityIndex{
		byKey: map[string]*proIdentityBadge{"name:faker#kr1": {PlayerName: "Faker", TeamCode: "T1", TeamName: "T1"}},
	}
	m3 := baseMatch(true)
	a.publicizeMatchReferencesWithProIndex(&m3, proIndex)
	if m3.Participants[0].ProPlayer == nil || m3.Participants[0].ProPlayer.PlayerName != "Faker" {
		t.Fatalf("expected ProPlayer attached: %+v", m3.Participants[0].ProPlayer)
	}
	if m3.Revision == m2.Revision {
		t.Fatalf("ProPlayer update must advance Revision: both=%q", m3.Revision)
	}

	// 3. Taggable 变化 -> Revision 必须变化。
	m4 := baseMatch(false)
	a.publicizeMatchReferencesWithProIndex(&m4, proIndex)
	if !m4.Participants[0].Taggable {
		t.Fatal("expected Taggable=true when TagBlocked is false")
	}
	if m4.Revision == m3.Revision {
		t.Fatalf("Taggable update must advance Revision: both=%q", m4.Revision)
	}

	// 4. IsCurrent 变化 -> Revision 必须变化。
	a.summoner.PUUID = fakerPUUID
	m5 := baseMatch(false)
	a.publicizeMatchReferencesWithProIndex(&m5, proIndex)
	if !m5.Participants[0].IsCurrent {
		t.Fatal("expected IsCurrent=true when summoner PUUID matches")
	}
	if m5.Revision == m4.Revision {
		t.Fatalf("IsCurrent update must advance Revision: both=%q", m5.Revision)
	}
}

// TestR328T46CooldownEvictionAndReadOnlyCircuitLookup 验证：
// 1. recordDDragonResourceCooldown 满容更新已有键时不误删其他未过期键；
// 2. lookupCachedOPGGDepthRows 仅同步查只读缓存，不触发网络请求。
func TestR328T46CooldownEvictionAndReadOnlyCircuitLookup(t *testing.T) {
	epoch := time.Unix(1_800_000_000, 0)
	provider := newChampionProvider()
	provider.cache = newChampionDataCache(nil)
	provider.cache.now = func() time.Time { return epoch }
	provider.nowFunc = func() time.Time { return epoch }

	for i := 0; i < ddragonCooldownMaxEntries; i++ {
		provider.recordDDragonResourceCooldown("k-"+strconv.Itoa(i), 2*time.Minute)
	}
	// 更新已有键 k-0 时，表容量仍是 256 且所有既有键仍保留。
	provider.recordDDragonResourceCooldown("k-0", 3*time.Minute)
	provider.mu.Lock()
	gotLen := len(provider.ddragonFailCooldown)
	provider.mu.Unlock()
	if gotLen != ddragonCooldownMaxEntries {
		t.Fatalf("updating existing key at max capacity changed len to %d, want %d", gotLen, ddragonCooldownMaxEntries)
	}
	for i := 0; i < ddragonCooldownMaxEntries; i++ {
		if !provider.ddragonResourceInCooldown("k-" + strconv.Itoa(i)) {
			t.Fatalf("existing unexpired key k-%d was evicted when updating k-0", i)
		}
	}

	var netCalls atomic.Int64
	provider.client = &http.Client{Transport: championRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		netCalls.Add(1)
		return specialistTestResponse(req, http.StatusOK, string(opggItemDepthFixture()))
	})}
	if _, _, err := provider.lookupCachedOPGGDepthRows("fiora", "top", "emerald_plus", "16.24", epoch); !errors.Is(err, errOPGGItemDepthCircuitOpen) {
		t.Fatalf("expected errOPGGItemDepthCircuitOpen on cache miss, got %v", err)
	}
	if netCalls.Load() != 0 {
		t.Fatalf("lookupCachedOPGGDepthRows must never hit network, calls=%d", netCalls.Load())
	}

	// 缓存命中路径：同样 0 网络请求，且必须补齐 4/5/6 件套装备图标路径，确保下游中文名装饰与散件过滤全部生效。
	provider.patch = "16.24.1"
	cachedDepthBody := []byte(strings.Join([]string{
		`1:["$","tr",null,{"children":["depth_4_item_0",{"metaType":"item","metaId":3070},{"children":["51.00","%"]},{"children":"120 场"}]}]`,
		`2:["$","tr",null,{"children":["depth_4_item_1",{"metaType":"item","metaId":3157},{"children":["61.19","%"]},{"children":"572 场"}]}]`,
		`3:["$","tr",null,{"children":["depth_5_item_0",{"metaType":"item","metaId":3089},{"children":["63.35","%"]},{"children":"211 场"}]}]`,
		`4:["$","tr",null,{"children":["depth_6_item_0",{"metaType":"item","metaId":3135},{"children":["66.67","%"]},{"children":"42 场"}]}]`,
	}, "\n"))
	cacheKey := opggDepthCacheKey("fiora", "top", "emerald_plus", "16.24", epoch)
	if _, err := provider.cache.load(t.Context(), cacheKey, 6*time.Hour, 24*time.Hour, true, func(context.Context) ([]byte, error) {
		return cachedDepthBody, nil
	}); err != nil {
		t.Fatalf("seed opgg depth cache failed: %v", err)
	}

	rows, fetchedAt, err := provider.lookupCachedOPGGDepthRows("fiora", "top", "emerald_plus", "16.24", epoch)
	if err != nil {
		t.Fatalf("lookupCachedOPGGDepthRows cache hit err=%v", err)
	}
	if fetchedAt.IsZero() || netCalls.Load() != 0 {
		t.Fatalf("cache hit must return fetchedAt without hitting network: fetchedAt=%v calls=%d", fetchedAt, netCalls.Load())
	}
	wantPaths := map[int][]string{
		4: {"/cdn/16.24.1/img/item/3070.png", "/cdn/16.24.1/img/item/3157.png"},
		5: {"/cdn/16.24.1/img/item/3089.png"},
		6: {"/cdn/16.24.1/img/item/3135.png"},
	}
	for depth, expected := range wantPaths {
		if len(rows[depth]) != len(expected) {
			t.Fatalf("depth %d rows len=%d, want %d", depth, len(rows[depth]), len(expected))
		}
		for i, wantPath := range expected {
			if got := rows[depth][i].Assets[0].Path; got != wantPath {
				t.Fatalf("depth %d row %d Asset.Path=%q, want %q", depth, i, got, wantPath)
			}
		}
	}

	// 验证经 applyChampionItemDepths + decorateDetailAssets 后中文名与图标路径均正确，且散件过滤生效。
	descriptions := map[string]championAssetDescription{
		"item/3070.png": {Name: "女神之泪", Description: "散件", Source: "ddragon", Path: "/cdn/16.24.1/img/item/3070.png", BuildsInto: true},
		"item/3157.png": {Name: "中娅沙漏", Description: "凝滞", Source: "ddragon", Path: "/cdn/16.24.1/img/item/3157.png", BuildsInto: false},
		"item/3089.png": {Name: "灭世者的死亡之帽", Description: "法强", Source: "ddragon", Path: "/cdn/16.24.1/img/item/3089.png", BuildsInto: false},
		"item/3135.png": {Name: "虚空之杖", Description: "法穿", Source: "ddragon", Path: "/cdn/16.24.1/img/item/3135.png", BuildsInto: false},
	}
	provider.mu.Lock()
	provider.static = descriptions
	provider.mu.Unlock()
	var detail championDetailResponse
	applyChampionItemDepths(&detail.Build, rows)
	provider.decorateDetailAssets(t.Context(), "fiora", &detail)
	if detail.Build.FourthItems[1].Assets[0].Name != "中娅沙漏" || detail.Build.FourthItems[1].Assets[0].Path != "/cdn/16.24.1/img/item/3157.png" {
		t.Fatalf("4th item decoration failed on cached circuit hit: %+v", detail.Build.FourthItems[1].Assets[0])
	}
	if detail.Build.FifthItems[0].Assets[0].Name != "灭世者的死亡之帽" || detail.Build.SixthItems[0].Assets[0].Name != "虚空之杖" {
		t.Fatalf("5th/6th item decoration failed on cached circuit hit: fifth=%+v sixth=%+v", detail.Build.FifthItems[0].Assets[0], detail.Build.SixthItems[0].Assets[0])
	}
	filteredFourth := filterChampionItemComponents(rows[4], descriptions)
	if len(filteredFourth) != 1 || filteredFourth[0].Assets[0].ID != 3157 {
		t.Fatalf("component item 3070 must be filtered when Asset.Path is populated, got %+v", filteredFourth)
	}
}
