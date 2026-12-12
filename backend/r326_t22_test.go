package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// R326 T22：海斗选人叠加窗装备图标、仅候选洞察、窗口跟随与骨架首帧的后端测试。
// 夹具全部来自 backend/testdata，不读取 docs/。

func r326LoadItemResources(t *testing.T) map[string]aramkitResource {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "r307", "item-resources.json"))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]aramkitResource
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func r326LoadLCUItemPaths(t *testing.T) map[int]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "r326", "lcu-items-sample.json"))
	if err != nil {
		t.Fatal(err)
	}
	paths := parseMayhemLCUItemIconPaths(raw)
	if len(paths) == 0 {
		t.Fatal("LCU 装备目录夹具解析为空")
	}
	return paths
}

func TestR326T22LCUItemCatalogParseSkipsInvalidRows(t *testing.T) {
	paths := r326LoadLCUItemPaths(t)
	if got := paths[126697]; got != "/lol-game-data/assets/ASSETS/Items/Icons2D/6697_Hubris.png" {
		t.Fatalf("126697 应解析到目录里的真实路径 6697_Hubris.png, got %q", got)
	}
	if _, ok := paths[2003]; ok {
		t.Fatal("iconPath 为空的条目不应进入表")
	}
	if _, ok := paths[0]; ok {
		t.Fatal("非法 ID 不应进入表")
	}
	if parseMayhemLCUItemIconPaths([]byte("not json")) != nil {
		t.Fatal("非法 JSON 必须返回 nil")
	}
}

func TestR326T22ItemIconsResolveExactPathsAndFallbacks(t *testing.T) {
	aramkit := r326LoadItemResources(t)
	lcu := r326LoadLCUItemPaths(t)
	ddragon := map[int]string{3031: "/cdn/16.23.1/img/item/3031.png"}
	ids := []int{126697, 6676, 3031}

	t.Run("LCU 目录路径优先_其后同版 ARAMKit 与完整版本 Data Dragon", func(t *testing.T) {
		icons := resolveMayhemItemIcons(ids, mayhemItemIconSources{lcu: lcu, aramkit: aramkit, ddragon: ddragon})
		if len(icons) != 3 {
			t.Fatalf("want 3 icons, got %d", len(icons))
		}
		hubris := icons[0]
		if hubris.ID != 126697 || hubris.Name != "狂妄" {
			t.Fatalf("unexpected hubris entry: %+v", hubris)
		}
		wantLCU := "/api/image?path=%2Flol-game-data%2Fassets%2FASSETS%2FItems%2FIcons2D%2F6697_Hubris.png"
		if len(hubris.Sources) != 2 || hubris.Sources[0] != wantLCU {
			t.Fatalf("hubris sources want LCU real path first, got %v", hubris.Sources)
		}
		if !strings.HasPrefix(hubris.Sources[1], "/api/champion-asset?source=aramkit&path=%2Fassets%2Fitem%2F126697-") {
			t.Fatalf("hubris second source should be same-version ARAMKit exact id asset, got %q", hubris.Sources[1])
		}
		for _, src := range hubris.Sources {
			if strings.Contains(src, "v1%2Fitems%2F126697.png") {
				t.Fatalf("六位模式专用 ID 不得使用默认拼法: %q", src)
			}
		}
		edge := icons[2]
		if len(edge.Sources) != 3 || edge.Sources[2] != "/api/champion-asset?source=ddragon&path=%2Fcdn%2F16.23.1%2Fimg%2Fitem%2F3031.png" {
			t.Fatalf("3031 应带完整版本号的 Data Dragon 候选, got %v", edge.Sources)
		}
	})

	t.Run("LCU 目录缺失_ARAMKit 精确 ID 仍可解析", func(t *testing.T) {
		icons := resolveMayhemItemIcons(ids, mayhemItemIconSources{aramkit: aramkit})
		for _, icon := range icons {
			if len(icon.Sources) != 1 || !strings.Contains(icon.Sources[0], "source=aramkit") {
				t.Fatalf("id=%d 应只剩 ARAMKit 候选, got %v", icon.ID, icon.Sources)
			}
		}
	})

	t.Run("ARAMKit 资源加载失败_LCU 与 Data Dragon 继续兜底", func(t *testing.T) {
		icons := resolveMayhemItemIcons([]int{3031}, mayhemItemIconSources{lcu: lcu, ddragon: ddragon})
		if len(icons[0].Sources) != 2 || !strings.Contains(icons[0].Sources[0], "3031_Marksman_T3_InfinityEdge.png") || !strings.Contains(icons[0].Sources[1], "source=ddragon") {
			t.Fatalf("unexpected fallback chain: %v", icons[0].Sources)
		}
	})

	t.Run("全部来源失败时所有装备直接占位", func(t *testing.T) {
		icons := resolveMayhemItemIcons([]int{126697, 3031}, mayhemItemIconSources{})
		for _, icon := range icons {
			if icon.Sources == nil || len(icon.Sources) != 0 {
				t.Fatalf("id=%d 无目录记录时必须给空候选，实际为 %#v", icon.ID, icon.Sources)
			}
			raw, _ := json.Marshal(icon)
			if !strings.Contains(string(raw), `"sources":[]`) {
				t.Fatalf("空候选必须序列化为 []: %s", raw)
			}
		}
	})

	t.Run("不安全的 LCU iconPath 被丢弃", func(t *testing.T) {
		bad := map[int]string{3031: "http://evil.example/3031.png", 6676: "ddragon:/cdn/x.png", 126697: "/etc/passwd"}
		icons := resolveMayhemItemIcons([]int{3031, 6676, 126697}, mayhemItemIconSources{lcu: bad})
		for _, icon := range icons {
			for _, src := range icon.Sources {
				if strings.Contains(src, "evil") || strings.Contains(src, "passwd") || strings.Contains(src, "ddragon") {
					t.Fatalf("id=%d 出现不安全候选 %q", icon.ID, src)
				}
			}
		}
	})
}

func TestR326T22StyleItemIconsCoverCoreStarterBootsWithoutMutatingInput(t *testing.T) {
	aramkit := r326LoadItemResources(t)
	style := MayhemStyle{
		Kind:         "topWinRate",
		Name:         "测试流派",
		CoreItems:    []int{126697, 6676, 3031},
		StarterItems: []int{1055},
		Boots:        []int{3006, 0},
	}
	out := attachMayhemItemIcons([]MayhemStyle{style}, mayhemItemIconSources{aramkit: aramkit})
	if style.ItemIcons != nil {
		t.Fatal("入参不得被修改")
	}
	if len(out) != 1 || len(out[0].ItemIcons) != 5 {
		t.Fatalf("核心 3 + 出门 1 + 鞋子 1 应得到 5 个图标条目, got %+v", out)
	}
	raw, err := json.Marshal(out[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"itemIcons":[`) || !strings.Contains(string(raw), `"starterItems":[1055]`) || !strings.Contains(string(raw), `"boots":[3006,0]`) {
		t.Fatalf("流派 JSON 缺少装备图标或出门装/鞋子字段: %s", raw)
	}
	cloned := cloneMayhemStyle(out[0], "topGames")
	cloned.ItemIcons[0].Sources[0] = "mutated"
	if out[0].ItemIcons[0].Sources[0] == "mutated" {
		t.Fatal("cloneMayhemStyle 必须深拷贝装备图标候选")
	}
}

func TestR326T22EnrichStylesWithLCUIconsPrependsAndDedupes(t *testing.T) {
	aramkit := r326LoadItemResources(t)
	lcu := r326LoadLCUItemPaths(t)
	base := attachMayhemItemIcons([]MayhemStyle{{Kind: "topWinRate", CoreItems: []int{126697, 3031}}}, mayhemItemIconSources{aramkit: aramkit})
	enriched := enrichMayhemStylesWithLCUIcons(base, lcu)
	hubris := enriched[0].ItemIcons[0]
	if len(hubris.Sources) != 2 || !strings.Contains(hubris.Sources[0], "6697_Hubris.png") || !strings.Contains(hubris.Sources[1], "source=aramkit") {
		t.Fatalf("LCU 目录路径应插到最前且保留 ARAMKit 候选, got %v", hubris.Sources)
	}
	if len(base[0].ItemIcons[0].Sources) != 1 {
		t.Fatal("enrich 不得修改入参")
	}
	same := enrichMayhemStylesWithLCUIcons(enriched, lcu)
	if len(same[0].ItemIcons[0].Sources) != 2 {
		t.Fatalf("重复 enrich 不得产生重复候选, got %v", same[0].ItemIcons[0].Sources)
	}
	if got := enrichMayhemStylesWithLCUIcons(base, nil); len(got) != 1 || len(got[0].ItemIcons[0].Sources) != 1 {
		t.Fatal("LCU 目录为空时原样返回")
	}
}

func TestR326T22LoadMayhemStylesAttachesExactItemIcons(t *testing.T) {
	p, _, _ := newR325ARAMKitProvider(t, nil)
	result, err := p.loadMayhemStyles(context.Background(), 145)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Styles) == 0 {
		t.Fatal("夹具应产出至少一个流派")
	}
	resources := r326LoadItemResources(t)
	for _, st := range result.Styles {
		ids := mayhemStyleItemIDs(st)
		if len(ids) == 0 || len(st.ItemIcons) != len(ids) {
			t.Fatalf("style %s 每个装备都应有图标条目: ids=%v icons=%d", st.Kind, ids, len(st.ItemIcons))
		}
		for _, icon := range st.ItemIcons {
			if _, known := resources[itoa326(icon.ID)]; !known {
				continue
			}
			if len(icon.Sources) == 0 || !strings.Contains(icon.Sources[0], "source=aramkit") {
				t.Fatalf("id=%d 在 ARAMKit 目录内，首选候选应为同版 ARAMKit 资源, got %v", icon.ID, icon.Sources)
			}
		}
	}
}

func itoa326(v int) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestR326T22InsightAllowsCandidateOnlyRequests(t *testing.T) {
	p := newR325ChampSelectInsightProvider(t, nil)
	application := &app{champions: p}
	do := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		application.handleMayhemChampSelectInsight(rec, httptest.NewRequest(http.MethodGet, "/api/mayhem/champ-select-insight"+query, nil))
		return rec
	}

	for _, query := range []string{"?bench=157,4", "?team=&self=0&bench=157,4", "?self=0&bench=157"} {
		rec := do(query)
		if rec.Code != http.StatusOK {
			t.Fatalf("query=%q 仅候选请求应返回 200, got %d body=%s", query, rec.Code, rec.Body.String())
		}
		var body struct {
			Champions map[string]MayhemChampSelectChampion `json:"champions"`
			Team      *MayhemTeamStrength                  `json:"team"`
			Swaps     []MayhemChampSelectSwap              `json:"swaps"`
			RankTotal int                                  `json:"rankTotal"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rec.Body.String(), `"team":null`) || body.Team != nil || len(body.Swaps) != 0 {
			t.Fatalf("仅候选请求 team 必须为 null、swaps 为空: %s", rec.Body.String())
		}
		first := body.Champions["157"]
		if first.Tier == "" || first.WinRate <= 0 || first.Rank <= 0 {
			t.Fatalf("候选英雄 157 应带层级/胜率/排名: %+v", first)
		}
		if body.RankTotal < first.Rank {
			t.Fatalf("排名分母 %d 不应小于名次 %d", body.RankTotal, first.Rank)
		}
	}

	for _, query := range []string{"", "?team=", "?self=145", "?team=&self=145", "?team=&self=145&bench=157", "?team=&bench=0", "?team=&bench=157,,4", "?team=x&bench=157"} {
		if rec := do(query); rec.Code != http.StatusBadRequest {
			t.Fatalf("query=%q 应返回 400, got %d", query, rec.Code)
		}
	}
}

func TestR326T22OverlayMessageCandidateDeltaRankTotalAndLoading(t *testing.T) {
	c3 := int64(3)
	lite := champSelectLite{
		LocalPlayerCellID: &c3,
		BenchEnabled:      true,
		Cells:             []champSelectLiteCell{{CellID: 3, Team: 100}},
		BenchChampionIDs:  []int64{103, 45},
	}
	insight := MayhemChampSelectInsight{
		Patch:     "16.23",
		RankTotal: 58,
		Champions: map[string]MayhemChampSelectChampion{
			"103": {Tier: "A", WinRate: 0.516, Games: 21000, Rank: 3},
			"45":  {Tier: "OP", WinRate: 0.554, Games: 28000, Rank: 1},
		},
	}
	win := MayhemClientWindow{Found: true, Visible: true, Foreground: true, ClientRect: MayhemWindowRect{X: 0, Y: 0, W: 1600, H: 900}}
	settings := MayhemOverlayChampSelectSettings{Roster: true, Panel: true}

	msg := buildMayhemOverlayChampSelectMessage(lite, win, settings, insight, true, nil, false, false)
	if msg.SelfChampionID != 0 || len(msg.Bench) != 2 {
		t.Fatalf("未选人时仍应输出候选英雄: %+v", msg)
	}
	for _, entry := range msg.Bench {
		if entry.WinRate == nil || entry.Tier == "" {
			t.Fatalf("未选人时候选英雄应显示自身层级/胜率: %+v", entry)
		}
		if entry.DeltaWinRate != nil || entry.BetterThanSelf {
			t.Fatalf("未选人时不应输出相对当前英雄的胜率差: %+v", entry)
		}
	}
	if msg.Insight == nil || msg.Insight.RankTotal != 58 || msg.Insight.Team != nil {
		t.Fatalf("洞察应带排名分母且未满五人团队强度保持 null: %+v", msg.Insight)
	}

	// 选定当前英雄后：候选带胜率差，且当前英雄自己不带差值。
	lite.Cells = []champSelectLiteCell{{CellID: 3, Team: 100, ChampionID: 103}}
	insight.Champions["103"] = MayhemChampSelectChampion{Tier: "A", WinRate: 0.500, Games: 21000, Rank: 3}
	msg = buildMayhemOverlayChampSelectMessage(lite, win, settings, insight, true, nil, false, false)
	for _, entry := range msg.Bench {
		switch entry.ChampionID {
		case 45:
			if entry.DeltaWinRate == nil || *entry.DeltaWinRate < 0.0539 || *entry.DeltaWinRate > 0.0541 || !entry.BetterThanSelf {
				t.Fatalf("45 相对当前英雄应 +5.4%%: %+v", entry)
			}
		case 103:
			if entry.DeltaWinRate != nil {
				t.Fatalf("当前英雄自身不输出差值: %+v", entry)
			}
		}
	}

	msg.Loading = true
	raw, _ := json.Marshal(msg)
	if !strings.Contains(string(raw), `"loading":true`) {
		t.Fatalf("loading 帧必须带 loading 标记: %s", raw)
	}
	msg.Loading = false
	raw, _ = json.Marshal(msg)
	if strings.Contains(string(raw), `"loading"`) {
		t.Fatalf("非 loading 帧不应出现 loading 字段: %s", raw)
	}
}

func r326NewReadyHub(t *testing.T) (*mayhemOverlayHub, *mayhemOverlaySubscriber) {
	t.Helper()
	a := r175App(t)
	hub := a.mayhemOverlayHub()
	sub := newMayhemOverlaySubscriber()
	lite := champSelectLiteFromSession(newR325T13SampleChampSession(9701))
	hub.mu.Lock()
	hub.subscribers[sub] = struct{}{}
	hub.inChampSelect = true
	hub.evalSeq = 1
	hub.cache = mayhemOverlayChampCache{
		hasLite:       true,
		lite:          lite,
		flowChecked:   true,
		flowConfirmed: true,
		hasInsight:    true,
		insight:       newR325T13SampleInsight(),
		stylesChampID: 145,
		hasStyles:     true,
		styles:        newR325T13SampleStyles(145).Styles,
	}
	hub.mu.Unlock()
	return hub, sub
}

func r326VisibleWindow(x int) MayhemClientWindow {
	return MayhemClientWindow{
		Found: true, Visible: true, Foreground: true,
		ClientRect: MayhemWindowRect{X: x, Y: 90, W: 1600, H: 900},
	}
}

// 等待订阅者队列里出现满足条件的帧，返回命中帧；超时返回 nil。
func r326WaitFrame(sub *mayhemOverlaySubscriber, timeout time.Duration, pred func(string) bool) []byte {
	deadline := time.After(timeout)
	for {
		for _, frame := range sub.drain() {
			if pred(string(frame)) {
				return frame
			}
		}
		select {
		case <-sub.notify:
		case <-deadline:
			return nil
		}
	}
}

func TestR326T22StaleWindowProbeFrameIsDiscarded(t *testing.T) {
	hub, sub := r326NewReadyHub(t)

	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	hub.mu.Lock()
	hub.probeClientWindow = func() (MayhemClientWindow, bool) {
		switch calls.Add(1) {
		case 1: // 先发布一帧可见基线
			return r326VisibleWindow(160), true
		case 2: // 慢探测：拿到的是旧的「可见」状态，返回前窗口已经被最小化
			close(entered)
			<-release
			return r326VisibleWindow(999), true
		default: // 最新探测：窗口已最小化
			return MayhemClientWindow{Found: true, Visible: true, Minimized: true}, true
		}
	}
	hub.mu.Unlock()

	hub.publishChampSelectWithWindowProbe(1)
	if frames := sub.drain(); len(frames) != 1 || !strings.Contains(string(frames[0]), `"type":"champ-select"`) {
		t.Fatalf("基线应推送 1 个可见帧, got %d", len(frames))
	}

	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		hub.publishChampSelectWithWindowProbe(1)
	}()
	<-entered

	hub.publishChampSelectWithWindowProbe(1) // 最新探测：最小化 → hide
	frames := sub.drain()
	if len(frames) != 1 || !strings.Contains(string(frames[0]), `"type":"hide"`) {
		t.Fatalf("最小化后应推送 hide, got %d frames", len(frames))
	}

	close(release)
	<-slowDone
	if extra := sub.drain(); len(extra) != 0 {
		t.Fatalf("过期探测的可见帧必须被丢弃，实际又推送了 %d 帧: %s", len(extra), extra[0])
	}
	hub.mu.Lock()
	visible := hub.cache.activeVisible
	hub.mu.Unlock()
	if visible {
		t.Fatal("过期可见帧不得把状态改回可见")
	}
}

func TestR326T22WindowFollowLatencyIsBoundedByPollInterval(t *testing.T) {
	if mayhemOverlayDefaultPollInterval > 150*time.Millisecond {
		t.Fatalf("选人叠加窗口复核间隔必须 ≤150ms, got %s", mayhemOverlayDefaultPollInterval)
	}
	hub, sub := r326NewReadyHub(t)
	t.Cleanup(func() { hub.hideAndStopChampSelect(true, false) })

	var minimized atomic.Bool
	hub.mu.Lock()
	hub.probeClientWindow = func() (MayhemClientWindow, bool) {
		if minimized.Load() {
			return MayhemClientWindow{Found: true, Visible: true, Minimized: true}, true
		}
		return r326VisibleWindow(160), true
	}
	hub.mu.Unlock()

	hub.ensureWindowPoller()
	if frame := r326WaitFrame(sub, 2*time.Second, func(s string) bool { return strings.Contains(s, `"type":"champ-select"`) }); frame == nil {
		t.Fatal("轮询启动后应很快推送可见帧")
	}

	bound := 6*mayhemOverlayDefaultPollInterval + 300*time.Millisecond // 留足 CI 抖动余量
	started := time.Now()
	minimized.Store(true)
	if frame := r326WaitFrame(sub, bound, func(s string) bool { return strings.Contains(s, `"type":"hide"`) }); frame == nil {
		t.Fatalf("最小化后 %s 内应推送 hide", bound)
	}
	t.Logf("最小化 → hide 延迟 %s（间隔 %s）", time.Since(started), mayhemOverlayDefaultPollInterval)

	started = time.Now()
	minimized.Store(false)
	if frame := r326WaitFrame(sub, bound, func(s string) bool { return strings.Contains(s, `"type":"champ-select"`) }); frame == nil {
		t.Fatalf("还原后 %s 内应重新推送可见帧", bound)
	}
	t.Logf("还原 → 可见帧延迟 %s", time.Since(started))
}

func TestR326T22FirstFrameDoesNotWaitForInsightAndStyles(t *testing.T) {
	a := r175App(t)
	a.token = "r326-t22-first-frame"
	a.summoner = Summoner{PUUID: "test-puuid-r326"}
	flow := newR325T13MayhemFlow(9702)
	session := newR325T13SampleChampSession(9702)
	client := newR325T13MockLCU(t, "ChampSelect", flow, session)
	a.lcu = client
	a.connected = true
	a.gameplayFlow.client = client
	a.gameplayFlow.phase = "ChampSelect"

	releaseData := make(chan struct{})
	var insightCalls, styleCalls atomic.Int32
	hub := a.mayhemOverlayHub()
	sub := newMayhemOverlaySubscriber()
	hub.mu.Lock()
	hub.subscribers[sub] = struct{}{}
	hub.evalSeq = 1
	hub.pollInterval = time.Hour // 本用例只关心首帧，关闭轮询干扰
	hub.probeClientWindow = func() (MayhemClientWindow, bool) { return r326VisibleWindow(160), true }
	hub.loadInsightFn = func(ctx context.Context, team []int, self int, bench []int) (MayhemChampSelectInsight, error) {
		insightCalls.Add(1)
		select {
		case <-releaseData:
		case <-ctx.Done():
			return MayhemChampSelectInsight{}, ctx.Err()
		}
		return newR325T13SampleInsight(), nil
	}
	hub.loadStylesFn = func(ctx context.Context, championID int) (MayhemStylesResult, error) {
		styleCalls.Add(1)
		select {
		case <-releaseData:
		case <-ctx.Done():
			return MayhemStylesResult{}, ctx.Err()
		}
		return newR325T13SampleStyles(championID), nil
	}
	hub.mu.Unlock()
	t.Cleanup(func() { hub.hideAndStopChampSelect(true, false) })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		hub.evaluateChampSelect(ctx, 1, true)
	}()

	// 数据加载仍被阻塞时，首帧几何必须已经推出，且带骨架标记、不含洞察与流派。
	first := r326WaitFrame(sub, 3*time.Second, func(s string) bool { return strings.Contains(s, `"type":"champ-select"`) })
	if first == nil {
		t.Fatal("洞察与流派未返回前就应推送首帧")
	}
	var skeleton MayhemOverlayChampSelectMessage
	if err := json.Unmarshal(first, &skeleton); err != nil {
		t.Fatal(err)
	}
	if !skeleton.Loading || skeleton.ClientRect == nil || skeleton.Insight != nil || len(skeleton.Styles) != 0 {
		t.Fatalf("首帧应是带 loading 的骨架（有几何、无洞察与流派）: %s", first)
	}
	close(releaseData)
	<-done
	if insightCalls.Load() != 1 || styleCalls.Load() != 1 {
		t.Fatalf("洞察和流派各加载一次: insight=%d styles=%d", insightCalls.Load(), styleCalls.Load())
	}
	final := r326WaitFrame(sub, 3*time.Second, func(s string) bool { return strings.Contains(s, `"insight"`) && strings.Contains(s, `"styles":[{`) })
	if final == nil {
		t.Fatal("数据到位后应推送补全帧")
	}
	var filled MayhemOverlayChampSelectMessage
	if err := json.Unmarshal(final, &filled); err != nil {
		t.Fatal(err)
	}
	if filled.Loading {
		t.Fatalf("补全帧不得再带 loading: %s", final)
	}
}

func TestR326T22CandidateOnlyOverlayRequestsInsightWithEmptyTeam(t *testing.T) {
	a := r175App(t)
	a.token = "r326-t22-candidate-only"
	a.summoner = Summoner{PUUID: "test-puuid-r326b"}
	flow := newR325T13MayhemFlow(9703)
	session := newR325T13SampleChampSession(9703)
	// 全队尚未选人：仅保留备选席候选。
	for i := range session.MyTeam {
		session.MyTeam[i].ChampionID = 0
	}
	client := newR325T13MockLCU(t, "ChampSelect", flow, session)
	a.lcu = client
	a.connected = true
	a.gameplayFlow.client = client
	a.gameplayFlow.phase = "ChampSelect"

	var receivedMu sync.Mutex
	var gotTeam, gotBench []int
	var gotSelf, calls int
	hub := a.mayhemOverlayHub()
	sub := newMayhemOverlaySubscriber()
	hub.mu.Lock()
	hub.subscribers[sub] = struct{}{}
	hub.evalSeq = 1
	hub.pollInterval = time.Hour
	hub.probeClientWindow = func() (MayhemClientWindow, bool) { return r326VisibleWindow(160), true }
	hub.loadInsightFn = func(_ context.Context, team []int, self int, bench []int) (MayhemChampSelectInsight, error) {
		receivedMu.Lock()
		gotTeam, gotSelf, gotBench = append([]int(nil), team...), self, append([]int(nil), bench...)
		calls++
		receivedMu.Unlock()
		return MayhemChampSelectInsight{Patch: "16.23", RankTotal: 58, Champions: map[string]MayhemChampSelectChampion{
			"103": {Tier: "A", WinRate: 0.516, Games: 21000, Rank: 3},
			"45":  {Tier: "OP", WinRate: 0.554, Games: 28000, Rank: 1},
		}}, nil
	}
	hub.mu.Unlock()
	t.Cleanup(func() { hub.hideAndStopChampSelect(true, false) })

	hub.evaluateChampSelect(context.Background(), 1, true)
	receivedMu.Lock()
	if calls != 1 || len(gotTeam) != 0 || gotSelf != 0 || len(gotBench) != 2 {
		t.Errorf("全队未选人时应发起仅候选洞察请求: calls=%d team=%v self=%d bench=%v", calls, gotTeam, gotSelf, gotBench)
	}
	receivedMu.Unlock()
	frame := r326WaitFrame(sub, 3*time.Second, func(s string) bool { return strings.Contains(s, `"rankTotal":58`) })
	if frame == nil {
		t.Fatal("候选胜率与排名分母应进入叠加帧")
	}
	var msg MayhemOverlayChampSelectMessage
	if err := json.Unmarshal(frame, &msg); err != nil {
		t.Fatal(err)
	}
	if len(msg.Bench) != 2 || msg.Bench[0].WinRate == nil || msg.Bench[1].Tier == "" {
		t.Fatalf("候选卡应显示自身层级/胜率: %+v", msg.Bench)
	}
}

func TestR326T22PublishDropsInsightAndStylesFromAnotherLineup(t *testing.T) {
	hub, sub := r326NewReadyHub(t)
	hub.mu.Lock()
	hub.cache.insightKey = "1,2,3|999|7" // 与当前阵容不一致的旧缓存键
	hub.cache.stylesChampID = 999        // 旧英雄的流派
	hub.probeClientWindow = func() (MayhemClientWindow, bool) { return r326VisibleWindow(160), true }
	hub.mu.Unlock()

	hub.publishChampSelectWithWindowProbe(1)
	frames := sub.drain()
	if len(frames) != 1 {
		t.Fatalf("want 1 frame, got %d", len(frames))
	}
	var msg MayhemOverlayChampSelectMessage
	if err := json.Unmarshal(frames[0], &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Insight != nil || len(msg.Styles) != 0 {
		t.Fatalf("旧阵容/旧英雄的缓存不得下发: %s", frames[0])
	}
}

func TestR326T22MayhemChampSelectClientDiagnosticWhitelist(t *testing.T) {
	a := r175App(t)
	post := func(body string) int {
		rec := httptest.NewRecorder()
		a.handleClientDiagnostic(rec, httptest.NewRequest(http.MethodPost, "/api/diagnostics/client", strings.NewReader(body)))
		return rec.Code
	}
	// 已知但未登记给该事件的字段（如 shellNode）会被接受并丢弃，不得落入日志。
	if code := post(`{"event":"mayhem_champ_select_client","reason":"failed","httpStatus":502,"errorKind":"http","durationMs":321,"itemCount":0,"shellNode":"PRIVATE-PATH"}`); code != http.StatusNoContent {
		t.Fatalf("洞察失败埋点应被白名单接受, got %d", code)
	}
	if code := post(`{"event":"mayhem_champ_select_client","reason":"complete","httpStatus":200,"errorKind":"none","durationMs":88,"itemCount":2}`); code != http.StatusNoContent {
		t.Fatalf("洞察成功埋点应被白名单接受, got %d", code)
	}
	if code := post(`{"event":"mayhem_champ_select_client","reason":"unknown-reason"}`); code != http.StatusBadRequest {
		t.Fatalf("未登记 reason 必须拒绝, got %d", code)
	}
	rows := r175Events(t, a, "mayhem_champ_select_client")
	if len(rows) != 2 {
		t.Fatalf("want 2 diagnostic rows, got %v", rows)
	}
	failed := rows[0]
	if failed["http_status"] != float64(502) || failed["error_kind"] != "http" || failed["duration_ms"] != float64(321) || failed["item_count"] != float64(0) {
		t.Fatalf("failed row mismatch: %v", failed)
	}
	raw, err := a.storage.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "PRIVATE-") {
		t.Fatal("诊断不得落入未登记字段")
	}
}

func TestR326T22MayhemWindowClientHWNDCacheRules(t *testing.T) {
	t.Run("平台无关纯函数准确区分可缓存主窗与需失效窗口", func(t *testing.T) {
		cases := []struct {
			name      string
			state     mayhemClientWindowCacheState
			cacheable bool
		}{
			{
				name:      "可见非空 RCLIENT 主窗允许缓存",
				state:     mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: true, Minimized: false, HasClientArea: true},
				cacheable: true,
			},
			{
				name:      "小写类名 rclient 的可见非空主窗允许缓存",
				state:     mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "rclient", Visible: true, Minimized: false, HasClientArea: true},
				cacheable: true,
			},
			{
				name:      "IsIconic 最小化主窗即使客户区为 0 也允许缓存",
				state:     mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: true, Minimized: true, HasClientArea: false},
				cacheable: true,
			},
			{
				name:      "IsIconic 且不可见的主窗仍属于最小化主窗允许缓存",
				state:     mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: false, Minimized: true, HasClientArea: false},
				cacheable: true,
			},
			{
				name:      "0x0 隐藏 RCLIENT 辅助窗禁止缓存",
				state:     mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: false, Minimized: false, HasClientArea: false},
				cacheable: false,
			},
			{
				name:      "不可见且未最小化即使客户区非空也禁止缓存并触发失效",
				state:     mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: false, Minimized: false, HasClientArea: true},
				cacheable: false,
			},
			{
				name:      "可见未最小化但客户区为 0 禁止缓存并触发失效",
				state:     mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: true, Minimized: false, HasClientArea: false},
				cacheable: false,
			},
			{
				name:      "IsWindow 为假已销毁窗口必须失效",
				state:     mayhemClientWindowCacheState{Alive: false, PIDMatch: true, ClassName: "RCLIENT", Visible: true, Minimized: false, HasClientArea: true},
				cacheable: false,
			},
			{
				name:      "PID 不匹配必须失效",
				state:     mayhemClientWindowCacheState{Alive: true, PIDMatch: false, ClassName: "RCLIENT", Visible: true, Minimized: false, HasClientArea: true},
				cacheable: false,
			},
			{
				name:      "类名不是 RCLIENT 必须失效",
				state:     mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "Chrome_WidgetWin_1", Visible: true, Minimized: false, HasClientArea: true},
				cacheable: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := isMayhemClientWindowCacheable(tc.state); got != tc.cacheable {
					t.Fatalf("isMayhemClientWindowCacheable(%+v) = %v, want %v", tc.state, got, tc.cacheable)
				}
				if got := shouldInvalidateMayhemClientHWNDCache(tc.state); got != !tc.cacheable {
					t.Fatalf("shouldInvalidateMayhemClientHWNDCache(%+v) = %v, want %v", tc.state, got, !tc.cacheable)
				}
			})
		}
	})

	t.Run("命中隐藏 0x0 窗不写缓存_还原与各类失效均能重新查找主窗", func(t *testing.T) {
		var cache mayhemClientWindowCache
		visibleMain := mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: true, HasClientArea: true}
		minimizedMain := mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: true, Minimized: true, HasClientArea: false}
		hiddenZero := mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: false, Minimized: false, HasClientArea: false}

		// 1. 首次定位命中 0x0 隐藏窗口：绝不写入缓存。
		var locateCalls atomic.Int32
		hwnd, _, fromCache, ok := cache.resolve(
			func(uintptr, uint32) (mayhemClientWindowCacheState, bool) {
				t.Fatal("缓存为空时不应调用 inspectCached")
				return mayhemClientWindowCacheState{}, false
			},
			func() (uintptr, uint32, mayhemClientWindowCacheState, bool) {
				locateCalls.Add(1)
				return 0x1001, 4200, hiddenZero, true
			},
		)
		if !ok || fromCache || hwnd != 0x1001 || locateCalls.Load() != 1 {
			t.Fatalf("隐藏窗定位结果异常: hwnd=%#x fromCache=%v ok=%v locateCalls=%d", hwnd, fromCache, ok, locateCalls.Load())
		}
		if gotHWND, gotPID := cache.load(); gotHWND != 0 || gotPID != 0 {
			t.Fatalf("0x0 隐藏窗口绝不得进入缓存: hwnd=%#x pid=%d", gotHWND, gotPID)
		}

		// 2. 客户端还原后再次探测：重新定位到可见主窗并写入缓存。
		hwnd, _, fromCache, ok = cache.resolve(
			func(uintptr, uint32) (mayhemClientWindowCacheState, bool) {
				t.Fatal("隐藏窗未入缓存，不应走缓存分支")
				return mayhemClientWindowCacheState{}, false
			},
			func() (uintptr, uint32, mayhemClientWindowCacheState, bool) {
				locateCalls.Add(1)
				return 0x2002, 4200, visibleMain, true
			},
		)
		if !ok || fromCache || hwnd != 0x2002 || locateCalls.Load() != 2 {
			t.Fatalf("还原后应定位到新主窗: hwnd=%#x fromCache=%v ok=%v locateCalls=%d", hwnd, fromCache, ok, locateCalls.Load())
		}
		if gotHWND, gotPID := cache.load(); gotHWND != 0x2002 || gotPID != 4200 {
			t.Fatalf("可见非空主窗应写入缓存: hwnd=%#x pid=%d", gotHWND, gotPID)
		}

		// 3. 最小化到任务栏（IsIconic=true，客户区为 0）：命中缓存且不重查。
		hwnd, _, fromCache, ok = cache.resolve(
			func(h uintptr, p uint32) (mayhemClientWindowCacheState, bool) {
				if h != 0x2002 || p != 4200 {
					t.Fatalf("unexpected cached pair: %#x %d", h, p)
				}
				return minimizedMain, true
			},
			func() (uintptr, uint32, mayhemClientWindowCacheState, bool) {
				t.Fatal("IsIconic 主窗命中缓存时不应重查")
				return 0, 0, mayhemClientWindowCacheState{}, false
			},
		)
		if !ok || !fromCache || hwnd != 0x2002 {
			t.Fatalf("IsIconic 最小化主窗应保留缓存: hwnd=%#x fromCache=%v ok=%v", hwnd, fromCache, ok)
		}

		// 4. 依次模拟三种失效场景：不可见未最小化、非最小化客户区为 0、IsWindow 为假 -> 全部立即失效并重新定位新主窗。
		invalidateCases := []struct {
			name     string
			badState mayhemClientWindowCacheState
			nextHWND uintptr
		}{
			{
				name:     "不可见且未最小化",
				badState: mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: false, Minimized: false, HasClientArea: true},
				nextHWND: 0x3003,
			},
			{
				name:     "非最小化但客户区为 0",
				badState: mayhemClientWindowCacheState{Alive: true, PIDMatch: true, ClassName: "RCLIENT", Visible: true, Minimized: false, HasClientArea: false},
				nextHWND: 0x4004,
			},
			{
				name:     "窗口已销毁 IsWindow=false",
				badState: mayhemClientWindowCacheState{Alive: false, PIDMatch: true, ClassName: "RCLIENT", Visible: true, Minimized: false, HasClientArea: true},
				nextHWND: 0x5005,
			},
		}
		for _, ic := range invalidateCases {
			var relocated atomic.Bool
			hwnd, _, fromCache, ok = cache.resolve(
				func(uintptr, uint32) (mayhemClientWindowCacheState, bool) {
					return ic.badState, true
				},
				func() (uintptr, uint32, mayhemClientWindowCacheState, bool) {
					relocated.Store(true)
					return ic.nextHWND, 4200, visibleMain, true
				},
			)
			if !ok || fromCache || !relocated.Load() || hwnd != ic.nextHWND {
				t.Fatalf("%s 应使缓存失效并重新定位: hwnd=%#x fromCache=%v relocated=%v ok=%v", ic.name, hwnd, fromCache, relocated.Load(), ok)
			}
			if gotHWND, _ := cache.load(); gotHWND != ic.nextHWND {
				t.Fatalf("%s 重查后的新主窗应更新进缓存, got %#x want %#x", ic.name, gotHWND, ic.nextHWND)
			}
		}
	})
}

func TestR326T22DataLoadingSeqNoStaleOnPreemptAndReset(t *testing.T) {
	t.Run("被新一轮抢占且新一轮在提前返回点退出时_骨架 loading 必须复位不滞留", func(t *testing.T) {
		scenarios := []struct {
			name       string
			failTarget string // phase | session | flow
		}{
			{name: "phase 为空提前返回", failTarget: "phase"},
			{name: "hasLite 为假提前返回", failTarget: "session"},
			{name: "confirmMayhemMatch 瞬时失败提前返回", failTarget: "flow"},
		}

		for _, sc := range scenarios {
			t.Run(sc.name, func(t *testing.T) {
				a := r175App(t)
				a.token = "r326-t22-loading-" + sc.failTarget
				a.summoner = Summoner{PUUID: "test-puuid-r326-seq"}
				flow := newR325T13MayhemFlow(9710)
				session := newR325T13SampleChampSession(9710)

				var failPhase, failSession, failFlow atomic.Bool
				client := &LCUClient{
					baseURL: "https://127.0.0.1:29998",
					token:   "r326-t22-lcu-token",
					http: &http.Client{
						Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
							switch {
							case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
								if failPhase.Load() {
									return r325JSONResp(http.StatusInternalServerError, `{}`), nil
								}
								return r325JSONResp(http.StatusOK, `"ChampSelect"`), nil
							case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/session":
								if failFlow.Load() {
									return r325JSONResp(http.StatusInternalServerError, `{}`), nil
								}
								raw, _ := json.Marshal(flow)
								return r325JSONResp(http.StatusOK, string(raw)), nil
							case r.Method == http.MethodGet && r.URL.Path == champSelectAPI+"/session":
								if failSession.Load() {
									return r325JSONResp(http.StatusInternalServerError, `{}`), nil
								}
								raw, _ := json.Marshal(session)
								return r325JSONResp(http.StatusOK, string(raw)), nil
							default:
								return r325JSONResp(http.StatusNotFound, `{}`), nil
							}
						}),
					},
				}
				a.lcu = client
				a.connected = true
				a.gameplayFlow.client = client
				a.gameplayFlow.phase = "ChampSelect"

				enteredInsight := make(chan struct{})
				hub := a.mayhemOverlayHub()
				sub := newMayhemOverlaySubscriber()
				hub.mu.Lock()
				hub.subscribers[sub] = struct{}{}
				hub.pollInterval = time.Hour // 关闭定时轮询，直接验证提前返回自身就能解除骨架滞留
				hub.probeClientWindow = func() (MayhemClientWindow, bool) { return r326VisibleWindow(160), true }
				hub.loadInsightFn = func(ctx context.Context, _ []int, _ int, _ []int) (MayhemChampSelectInsight, error) {
					select {
					case <-enteredInsight:
					default:
						close(enteredInsight)
					}
					<-ctx.Done()
					return MayhemChampSelectInsight{}, ctx.Err()
				}
				hub.mu.Unlock()
				t.Cleanup(func() { hub.hideAndStopChampSelect(true, false) })

				// 第 1 轮评估启动，推送带 loading:true 的骨架首帧并阻塞在 loadInsightFn。
				hub.triggerSync(true)
				select {
				case <-enteredInsight:
				case <-time.After(3 * time.Second):
					t.Fatal("第 1 轮应进入 loadInsightFn")
				}
				skeletonFrame := r326WaitFrame(sub, 3*time.Second, func(s string) bool { return strings.Contains(s, `"loading":true`) })
				if skeletonFrame == nil {
					t.Fatal("第 1 轮应先推送 loading=true 骨架帧")
				}

				// 注入对应端点的瞬时错误，发起第 2 轮抢占第 1 轮，让第 2 轮在目标提前返回点退出。
				switch sc.failTarget {
				case "phase":
					failPhase.Store(true)
				case "session":
					failSession.Store(true)
				case "flow":
					failFlow.Store(true)
				}
				hub.triggerSync(true)
				hub.mu.Lock()
				eval2Done := hub.evalDone
				hub.mu.Unlock()
				if eval2Done != nil {
					select {
					case <-eval2Done:
					case <-time.After(3 * time.Second):
						t.Fatal("第 2 轮提前返回超时")
					}
				}

				// 验证：dataLoadingSeq 必须清零，且订阅者立刻收到解除骨架的 loading=false 帧。
				clearedFrame := r326WaitFrame(sub, 2*time.Second, func(s string) bool {
					return strings.Contains(s, `"type":"champ-select"`) && !strings.Contains(s, `"loading":true`)
				})
				if clearedFrame == nil {
					t.Fatalf("第 2 轮在 %s 提前返回后必须立刻解除骨架帧", sc.failTarget)
				}
				hub.mu.Lock()
				seqVal := hub.cache.dataLoadingSeq
				lastLoading := hub.cache.lastChampLoading
				hub.mu.Unlock()
				if seqVal != 0 || lastLoading {
					t.Fatalf("提前返回后 dataLoadingSeq 与 lastChampLoading 必须清零: seq=%d lastLoading=%v", seqVal, lastLoading)
				}
				// 后续窗口轮询也不得再恢复 loading=true。
				if !hub.pollWindowTick() {
					t.Fatal("选人态下 pollWindowTick 应保持活跃")
				}
				for _, frame := range sub.drain() {
					if strings.Contains(string(frame), `"loading":true`) {
						t.Fatalf("后续轮询不得再输出 loading=true: %s", frame)
					}
				}
			})
		}
	})

	t.Run("resetChampDataCacheLocked 清缓存时同步复位 dataLoadingSeq", func(t *testing.T) {
		hub, sub := r326NewReadyHub(t)
		hub.mu.Lock()
		hub.evalSeq = 7
		hub.cache.dataLoadingSeq = 7
		hub.cache.lastChampLoading = true
		hub.resetChampDataCacheLocked()
		gotSeq := hub.cache.dataLoadingSeq
		gotLoading := hub.cache.lastChampLoading
		hub.mu.Unlock()
		if gotSeq != 0 || gotLoading {
			t.Fatalf("resetChampDataCacheLocked 必须清零 dataLoadingSeq 与 lastChampLoading: seq=%d loading=%v", gotSeq, gotLoading)
		}
		hub.mu.Lock()
		hub.cache.flowConfirmed = true
		hub.probeClientWindow = func() (MayhemClientWindow, bool) { return r326VisibleWindow(160), true }
		hub.mu.Unlock()
		hub.publishChampSelectWithWindowProbe(7)
		frames := sub.drain()
		if len(frames) != 1 || strings.Contains(string(frames[0]), `"loading":true`) {
			t.Fatalf("清缓存后发布的帧不得带 loading: %v", frames)
		}
	})
}

func TestR326T22MayhemItemIconPathValidation(t *testing.T) {
	validCases := []struct {
		in   string
		want string
	}{
		{
			in:   "/lol-game-data/assets/ASSETS/Items/Icons2D/6697_Hubris.png",
			want: "/lol-game-data/assets/ASSETS/Items/Icons2D/6697_Hubris.png",
		},
		{
			in:   "  /LOL-Game-Data/assets/v1/items/3031.png  ",
			want: "/LOL-Game-Data/assets/v1/items/3031.png",
		},
	}
	for _, tc := range validCases {
		got := mayhemLCUItemIconPath(tc.in)
		if got != tc.want {
			t.Fatalf("mayhemLCUItemIconPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
		// 放行的路径必须满足 handleImage 的全部校验前提。
		if path.Clean(got) != got || sanitizeClientImagePath(got) == "" {
			t.Fatalf("放行路径 %q 与 handleImage 校验不一致", got)
		}
		if mayhemLCUItemIconURL(tc.in) == "" {
			t.Fatalf("合法路径 %q 应生成代理 URL", tc.in)
		}
	}

	invalidCases := []struct {
		name string
		in   string
	}{
		{name: "包含父目录遍历 .. 逃逸前缀", in: "/lol-game-data/assets/../../etc/passwd"},
		{name: "包含内部 .. 段落", in: "/lol-game-data/assets/ASSETS/Items/../Icons2D/6697_Hubris.png"},
		{name: "文件名含双点 ..", in: "/lol-game-data/assets/6697..png"},
		{name: "Unix 绝对路径", in: "/etc/passwd"},
		{name: "Windows 盘符反斜杠绝对路径", in: `C:\lol-game-data\assets\6697_Hubris.png`},
		{name: "Windows 盘符正斜杠绝对路径", in: "C:/lol-game-data/assets/6697_Hubris.png"},
		{name: "绝对 HTTP URL 夹带合法后缀", in: "https://evil.example/lol-game-data/assets/6697_Hubris.png"},
		{name: "协议相对绝对 URL", in: "//evil.example/lol-game-data/assets/6697_Hubris.png"},
		{name: "冗余双斜杠未 Clean", in: "/lol-game-data/assets//ASSETS/Items/Icons2D/6697_Hubris.png"},
		{name: "末尾斜杠目录路径", in: "/lol-game-data/assets/"},
		{name: "含当前目录点段落", in: "/lol-game-data/assets/./6697.png"},
		{name: "非装备资源前缀", in: "/fe/lol-loot/assets/loot_item_icons/6697.png"},
		{name: "含查询字符串", in: "/lol-game-data/assets/6697.png?raw=1"},
		{name: "ddragon 前缀", in: "ddragon:/cdn/16.23.1/img/item/3031.png"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mayhemLCUItemIconPath(tc.in); got != "" {
				t.Fatalf("mayhemLCUItemIconPath(%q) = %q, want empty", tc.in, got)
			}
			if gotURL := mayhemLCUItemIconURL(tc.in); gotURL != "" {
				t.Fatalf("mayhemLCUItemIconURL(%q) = %q, want empty", tc.in, gotURL)
			}
		})
	}
}
