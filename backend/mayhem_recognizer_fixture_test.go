package main

import (
	"encoding/json"
	"image"
	_ "image/jpeg"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"
)

// R325 W3 T10：基于 backend/testdata/r325-recognizer 脱敏离线夹具的准确率、R1 状态机时序与性能基准测试。
// 严守 AGENTS.md：绝不读取 docs/，仅读取 backend/testdata/r325-recognizer/。

type r325FixtureManifest struct {
	Version     int               `json:"version"`
	Description string            `json:"description"`
	Coverage    map[string]any    `json:"coverage"`
	Gaps        []string          `json:"gaps"`
	Frames      []r325FixtureItem `json:"frames"`
}

type r325FixtureItem struct {
	File        string               `json:"file"`
	Sequence    string               `json:"sequence"`
	TimestampMs int64                `json:"timestampMs"`
	Phase       string               `json:"phase"`
	GameRect    MayhemRecognizerRect `json:"gameRect"`
	CropOrigin  struct {
		X int `json:"x"`
		Y int `json:"y"`
	} `json:"cropOrigin"`
	ExpectedPresent     bool              `json:"expectedPresent"`
	ExpectedCardCount   int               `json:"expectedCardCount"`
	ExpectedRarity      string            `json:"expectedRarity"`
	ExpectedAugmentIDs  []int64           `json:"expectedAugmentIds"`
	StableEval          bool              `json:"stableEval"`
	TooltipBlockedSlots []int             `json:"tooltipBlockedSlots"`
	MockOCRTitles       map[string]string `json:"mockOcrTitles"`
	Note                string            `json:"note"`
}

type loadedR325Fixture struct {
	item r325FixtureItem
	view MayhemPixelView
}

var (
	cachedR325FixturesOnce sync.Once
	cachedR325Manifest     r325FixtureManifest
	cachedR325Fixtures     []loadedR325Fixture
	cachedR325FixtureErr   error
)

// initR325RecognizerFixturesOnce 由 sync.Once 单次调用，加载离线脱敏夹具并写入缓存。
func initR325RecognizerFixturesOnce() {
	baseDir := filepath.Join("testdata", "r325-recognizer")
	raw, err := os.ReadFile(filepath.Join(baseDir, "manifest.json"))
	if err != nil {
		cachedR325FixtureErr = err
		return
	}
	var manifest r325FixtureManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		cachedR325FixtureErr = err
		return
	}
	loaded := make([]loadedR325Fixture, 0, len(manifest.Frames))
	for _, item := range manifest.Frames {
		p := filepath.Join(baseDir, filepath.FromSlash(item.File))
		f, err := os.Open(p)
		if err != nil {
			cachedR325FixtureErr = err
			return
		}
		img, _, err := image.Decode(f)
		_ = f.Close()
		if err != nil {
			cachedR325FixtureErr = err
			return
		}
		view := NewMayhemPixelViewFromImage(img, image.Pt(item.CropOrigin.X, item.CropOrigin.Y))
		loaded = append(loaded, loadedR325Fixture{item: item, view: view})
	}
	cachedR325Manifest = manifest
	cachedR325Fixtures = loaded
}

func loadR325RecognizerFixtures(t testing.TB) (r325FixtureManifest, []loadedR325Fixture) {
	t.Helper()
	cachedR325FixturesOnce.Do(initR325RecognizerFixturesOnce)
	if cachedR325FixtureErr != nil {
		t.Fatalf("load fixture set: %v", cachedR325FixtureErr)
	}
	if len(cachedR325Fixtures) == 0 {
		t.Fatal("fixture manifest contains no frames")
	}
	return cachedR325Manifest, cachedR325Fixtures
}

// fixtureSlotOCR 为离线测试提供假 OCR 实现：仅当识别器对某个槽位请求 OCR 时，按槽位坐标返回该帧标注文本。
type fixtureSlotOCR struct {
	available bool
	layout    MayhemPanelLayout
	titles    map[string]string
	calls     int
	perSlot   [4]int
}

func (o *fixtureSlotOCR) Available() bool { return o.available }

func (o *fixtureSlotOCR) RecognizeTitle(_ MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error) {
	o.calls++
	centerX := (rect.Min.X + rect.Max.X) / 2
	for i, s := range o.layout.Slots {
		if centerX >= s.CardRect.Min.X && centerX <= s.CardRect.Max.X {
			o.perSlot[i]++
			if txt, ok := o.titles[strconv.Itoa(i)]; ok {
				return MayhemOCRResult{Text: txt, Confidence: 0.94}, nil
			}
		}
	}
	return MayhemOCRResult{}, nil
}

func TestR325RecognizerFixtureIntegrityAndSizeLimit(t *testing.T) {
	baseDir := filepath.Join("testdata", "r325-recognizer")
	var totalBytes int64
	var fileCount int
	err := filepath.WalkDir(baseDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		totalBytes += fi.Size()
		fileCount++
		return nil
	})
	if err != nil {
		t.Fatalf("walk fixture dir: %v", err)
	}
	const maxFixtureBytes = 3 * 1024 * 1024
	if totalBytes > maxFixtureBytes {
		t.Fatalf("fixture total size %d bytes exceeds 3MB limit (%d)", totalBytes, maxFixtureBytes)
	}
	manifest, loaded := loadR325RecognizerFixtures(t)
	if len(loaded) != 28 {
		t.Fatalf("expected 28 cropped real frames, got %d", len(loaded))
	}
	if len(manifest.Gaps) == 0 {
		t.Fatal("manifest must document remaining calibration gaps for T15")
	}
	t.Logf("fixture dir files=%d total=%.2f MB (limit 3.00 MB)", fileCount, float64(totalBytes)/(1024*1024))
}

func TestMayhemRecognizerFixturesAccuracy(t *testing.T) {
	_, fixtures := loadR325RecognizerFixtures(t)
	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	cache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	ocr := &fixtureSlotOCR{available: true}

	gateCorrect := 0
	rarityCorrect := 0
	rarityTotal := 0
	stableSlotCorrect := 0
	stableSlotTotal := 0
	methodCounts := map[string]int{}

	for _, fx := range fixtures {
		it := fx.item
		gate := EvaluateMayhemGate(fx.view, it.GameRect, 1.0, nil, nil)
		if gate.Present == it.ExpectedPresent && gate.CardCount == it.ExpectedCardCount {
			gateCorrect++
		} else {
			t.Errorf("frame %s (%s): gate got present=%v cards=%d (hits=%d gaps=%d), want present=%v cards=%d",
				it.File, it.Phase, gate.Present, gate.CardCount, gate.SlotHits, gate.GapDarkHits, it.ExpectedPresent, it.ExpectedCardCount)
		}

		if it.ExpectedPresent && gate.Present {
			rarityTotal++
			if gate.Rarity == it.ExpectedRarity {
				rarityCorrect++
			} else {
				t.Errorf("frame %s: rarity got %q want %q (HSV=%.1f/%.2f/%.2f)",
					it.File, gate.Rarity, it.ExpectedRarity, gate.BorderMedH, gate.BorderMedS, gate.BorderMedV)
			}
		}

		// 验证中央 Tooltip 遮挡帧（v1-008.0s-appear-2）的抗遮挡能力：
		// 门禁保持 true，且唯一图标槽 0 (1116 闪现向前) 仍可直接由图标锁定，同时碰撞槽标记 tooltipBlocked 不调 OCR。
		if it.Phase == "appear_tooltip" && gate.Present {
			ocrBefore := ocr.calls
			ocr.layout = gate.Layout
			ocr.titles = it.MockOCRTitles
			r0 := matcher.RecognizeSlot(fx.view, gate.Layout.Slots[0], gate.Rarity, gate.TooltipBlocked[0], cache, ocr)
			if r0.Status != MayhemSlotStatusReady || r0.AugmentID != 1116 || r0.Method != MayhemMethodIcon {
				t.Errorf("appear_tooltip slot 0 should still lock 1116 via icon, got %+v", r0)
			}
			r1 := matcher.RecognizeSlot(fx.view, gate.Layout.Slots[1], gate.Rarity, gate.TooltipBlocked[1], cache, ocr)
			if !gate.TooltipBlocked[1] || r1.Status != MayhemSlotStatusUnknown || ocr.calls != ocrBefore {
				t.Errorf("appear_tooltip colliding slot 1 should defer OCR when blocked: blocked=%v res=%+v ocrDelta=%d",
					gate.TooltipBlocked[1], r1, ocr.calls-ocrBefore)
			}
		}

		// 对全部稳定清晰帧执行三层融合识别并统计准确率与层级命中分布。
		if it.StableEval && gate.Present {
			ocr.layout = gate.Layout
			ocr.titles = it.MockOCRTitles
			for slotIdx := 0; slotIdx < gate.CardCount; slotIdx++ {
				wantID := it.ExpectedAugmentIDs[slotIdx]
				if wantID <= 0 {
					continue
				}
				stableSlotTotal++
				blk := slotIdx < len(gate.TooltipBlocked) && gate.TooltipBlocked[slotIdx]
				res := matcher.RecognizeSlot(fx.view, gate.Layout.Slots[slotIdx], gate.Rarity, blk, cache, ocr)
				methodCounts[res.Method]++
				if res.Status == MayhemSlotStatusReady && res.AugmentID == wantID {
					stableSlotCorrect++
				} else {
					t.Errorf("frame %s slot %d: got id=%d status=%s method=%s conf=%.2f blk=%v, want id=%d",
						it.File, slotIdx, res.AugmentID, res.Status, res.Method, res.Confidence, blk, wantID)
				}
			}
		}
	}

	// 验证三层漏斗均实际生效：唯一图标走 icon、碰撞首见走 ocr、后续同标题命中 cache 零额外 OCR。
	if methodCounts[MayhemMethodIcon] == 0 || methodCounts[MayhemMethodOCR] == 0 || methodCounts[MayhemMethodCache] == 0 {
		t.Fatalf("expected all 3 tiers (icon/ocr/cache) to hit across fixture sequence, got %v", methodCounts)
	}
	if ocr.calls > 4 {
		t.Fatalf("expected title fingerprint cache to keep total OCR calls <= 4 across %d stable slot evaluations, got %d",
			stableSlotTotal, ocr.calls)
	}

	// 验证 OCR 不可用时的安全降级：3 个唯一图标卡 (1116, 1401, 2043) 依然 100% 锁定，3 个碰撞卡 (1038, 2091, 1353) 降级 unknown 绝不乱猜。
	noOCRCache := NewMayhemTitleCache(16)
	noOCR := &fixtureSlotOCR{available: false}
	for _, fx := range fixtures {
		if fx.item.File != "frames/v1-009.5s-panel-stable.jpg" && fx.item.File != "frames/v1-019.0s-end.jpg" {
			continue
		}
		gate := EvaluateMayhemGate(fx.view, fx.item.GameRect, 1.0, nil, nil)
		for slotIdx, wantID := range fx.item.ExpectedAugmentIDs {
			res := matcher.RecognizeSlot(fx.view, gate.Layout.Slots[slotIdx], gate.Rarity, false, noOCRCache, noOCR)
			uniqueExpected := wantID == 1116 || wantID == 1401 || wantID == 2043
			if uniqueExpected {
				if res.Status != MayhemSlotStatusReady || res.AugmentID != wantID || res.Method != MayhemMethodIcon {
					t.Errorf("no-OCR unique card %d on %s failed: %+v", wantID, fx.item.File, res)
				}
			} else {
				if res.Status != MayhemSlotStatusUnknown || res.AugmentID != 0 {
					t.Errorf("no-OCR colliding card %d on %s must degrade to unknown, got %+v", wantID, fx.item.File, res)
				}
			}
		}
	}

	t.Logf("fixture accuracy: gate=%d/%d (%.1f%%), rarity=%d/%d (%.1f%%), stable_slots=%d/%d (%.1f%%), methods=%v, total_ocr_calls=%d",
		gateCorrect, len(fixtures), 100*float64(gateCorrect)/float64(len(fixtures)),
		rarityCorrect, rarityTotal, 100*float64(rarityCorrect)/float64(mayhemMaxInt(1, rarityTotal)),
		stableSlotCorrect, stableSlotTotal, 100*float64(stableSlotCorrect)/float64(mayhemMaxInt(1, stableSlotTotal)),
		methodCounts, ocr.calls)
}

func TestMayhemRecognizerFixtureStateMachineTimelineR1(t *testing.T) {
	_, fixtures := loadR325RecognizerFixtures(t)
	byName := make(map[string]loadedR325Fixture, len(fixtures))
	for _, fx := range fixtures {
		byName[filepath.Base(fx.item.File)] = fx
	}

	baseTime := time.Date(2026, 12, 9, 19, 42, 1, 0, time.UTC)

	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	cache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	ocr := &fixtureSlotOCR{available: true}
	// 注入确定性单调时钟（每次查询步进 1ms）：保留帧处理耗时累加语义，消除并发与 -race 下宿主机墙钟抖动。
	engCfg := DefaultMayhemEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(baseTime, time.Millisecond)
	eng := NewMayhemRecognizerEngine(matcher, cache, ocr, nil, nil, &engCfg)

	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:        MayhemCmdStart,
		Seq:        1,
		GameIDHash: "f0e1d2c3b4a59687",
		ChampionID: 150, // 纳尔
		Patch:      "16.23",
		Settings:   &MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
	})
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 9.0, Level: 3, GameMode: "KIWI"})

	type simStep struct {
		file string
		atMs int64
	}
	// 用真实关键帧按实际时间轴 + 80ms 采样节拍构造完整状态机回放序列（出现 -> 稳态 -> 右/左/中三次独立刷新 -> 选中关闭 -> 第 2 轮出现）。
	timeline := []simStep{
		// 开局非选卡
		{"v1-007.5s-pre-panel.jpg", 7500},
		{"v1-007.67s-appear-0.jpg", 7667},
		{"v1-007.7s-appear-1.jpg", 7700},
		{"v1-007.83s-appear-mid.jpg", 7800},
		// 面板出现（首帧带中央 Tooltip，随后 Tooltip 移开并稳定）
		{"v1-008.0s-appear-2.jpg", 8000},
		{"v1-008.20s-tooltip-off.jpg", 8200},
		{"v1-009.5s-panel-stable.jpg", 8280},
		{"v1-009.5s-panel-stable.jpg", 8360},
		// 右卡刷新（槽 2）：10500 稳态 -> 10580 刷新爆发（≤80ms 内清旧）-> 动画停稳连 2 帧（≤160ms 出新）
		{"v1-010.5s-reroll-r-start.jpg", 10500},
		{"v1-010.7s-reroll-r-mid.jpg", 10580},
		{"v1-010.90s-reroll-r-clear.jpg", 10900},
		{"v1-011.2s-reroll-r-done.jpg", 10980},
		{"v1-011.2s-reroll-r-done.jpg", 11060},
		{"v1-011.2s-reroll-r-done.jpg", 11140},
		// 左卡刷新（槽 0）：12320 采样稳态 -> 12400 刷新爆发（80ms 采样节拍内清旧）-> 停稳连 2 帧出新
		{"v1-011.2s-reroll-r-done.jpg", 12320},
		{"v1-012.4s-reroll-l-start.jpg", 12400},
		{"v1-012.6s-reroll-l-mid.jpg", 12600},
		{"v1-013.2s-reroll-l-done.jpg", 13000},
		{"v1-013.2s-reroll-l-done.jpg", 13080},
		{"v1-013.2s-reroll-l-done.jpg", 13160},
		// 中卡刷新（槽 1）：14587 采样稳态 -> 14667 刷新爆发（80ms 采样节拍内清旧）-> 停稳连 2 帧出新
		{"v1-013.2s-reroll-l-done.jpg", 14587},
		{"v1-014.7s-reroll-m-start.jpg", 14667},
		{"v1-014.9s-reroll-m-mid.jpg", 14900},
		{"v1-015.5s-reroll-m-done.jpg", 15270},
		{"v1-015.5s-reroll-m-done.jpg", 15350},
		{"v1-019.0s-end.jpg", 15430},
		// 选中关闭（v2）：0ms 空框首帧 + 80ms 淡出确认 -> 消失
		{"v2-001.6s-pre-pick.jpg", 16000},
		{"v2-001.77s-pick-start.jpg", 16080},
		{"v2-002.00s-pick-fade.jpg", 16160},
		{"v2-003.0s-closed.jpg", 16400},
		// 第 2 轮出现（复用已缓存碰撞卡指纹，验证零新增 OCR 且 round=2）
		{"v1-009.5s-panel-stable.jpg", 25000},
		{"v1-009.5s-panel-stable.jpg", 25080},
	}

	var allStates []MayhemRecognizerStateEvent
	var allDiags []MayhemRecognizerDiagEvent
	var allTitleCacheEvents []MayhemRecognizerTitleCacheEvent
	var r1ClearChecks, r1ReadyChecks int
	var ocrCallsAfterRound1 int

	for _, st := range timeline {
		fx, ok := byName[st.file]
		if !ok {
			t.Fatalf("missing fixture %s", st.file)
		}
		lay, _ := ComputeMayhemLayout(fx.item.GameRect, 3, 1.0, nil)
		ocr.layout = lay
		ocr.titles = fx.item.MockOCRTitles

		ts := baseTime.Add(time.Duration(st.atMs) * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{
			View:      fx.view,
			GameRect:  fx.item.GameRect,
			DPIScale:  1.0,
			Timestamp: ts,
			CaptureMs: 1.1,
		})
		for _, ev := range out.StateEvents {
			// 验证每条输出事件均能无损编码为 ≤256 KiB JSONL 并正确回读。
			raw, err := EncodeMayhemRecognizerLine(ev)
			if err != nil {
				t.Fatalf("EncodeMayhemRecognizerLine(state) failed: %v", err)
			}
			if _, err := DecodeMayhemRecognizerMessage(raw); err != nil {
				t.Fatalf("DecodeMayhemRecognizerMessage(state) failed: %v", err)
			}
			allStates = append(allStates, ev)

			// 校验 R1 刷新清旧（≤100ms）与停稳出新（≤250ms）硬指标。
			if ev.Trigger == MayhemTriggerReroll {
				hasLoading := false
				for _, s := range ev.Slots {
					if s.Status == MayhemSlotStatusLoading {
						hasLoading = true
					}
				}
				if hasLoading {
					if ev.ClearMs <= 0 || ev.ClearMs > 100 {
						t.Errorf("R1 violation: reroll clearMs=%d must be in (0,100] at %dms", ev.ClearMs, st.atMs)
					}
					r1ClearChecks++
				} else {
					if ev.ReadyMs > 250 {
						t.Errorf("R1 violation: reroll readyMs=%d > 250ms at %dms", ev.ReadyMs, st.atMs)
					}
					r1ReadyChecks++
				}
			}
		}
		for _, dg := range out.DiagEvents {
			raw, err := EncodeMayhemRecognizerLine(dg)
			if err != nil {
				t.Fatalf("EncodeMayhemRecognizerLine(diag) failed: %v", err)
			}
			if _, err := DecodeMayhemRecognizerMessage(raw); err != nil {
				t.Fatalf("DecodeMayhemRecognizerMessage(diag) failed: %v", err)
			}
			allDiags = append(allDiags, dg)
		}
		for _, tcEv := range out.TitleCacheEvents {
			raw, err := EncodeMayhemRecognizerLine(tcEv)
			if err != nil {
				t.Fatalf("EncodeMayhemRecognizerLine(title_cache) failed: %v", err)
			}
			decoded, err := DecodeMayhemRecognizerMessage(raw)
			if err != nil || decoded.TitleCache == nil {
				t.Fatalf("DecodeMayhemRecognizerMessage(title_cache) failed: %v", err)
			}
			allTitleCacheEvents = append(allTitleCacheEvents, *decoded.TitleCache)
		}
		if st.atMs == 16400 {
			ocrCallsAfterRound1 = ocr.calls
		}
	}

	if r1ClearChecks < 3 || r1ReadyChecks < 3 {
		t.Fatalf("expected >= 3 reroll clear & ready cycles (R/L/M), got clear=%d ready=%d (states=%+v)",
			r1ClearChecks, r1ReadyChecks, allStates)
	}
	if len(allDiags) == 0 {
		t.Fatal("expected mayhem_augment_round_observed diag events")
	}

	// 验证最终轮次演进与核心节点快照。
	foundInitial := false
	foundAfterR := false
	foundAfterRL := false
	foundFinal := false
	foundDisappear := false
	foundRound2Cached := false

	for _, ev := range allStates {
		if ev.Visible && ev.Round == 1 && len(ev.Slots) == 3 {
			ids := [3]int64{ev.Slots[0].AugmentID, ev.Slots[1].AugmentID, ev.Slots[2].AugmentID}
			switch ids {
			case [3]int64{1116, 1038, 2091}:
				foundInitial = true
			case [3]int64{1116, 1038, 2043}:
				foundAfterR = true
			case [3]int64{1353, 1038, 2043}:
				foundAfterRL = true
			case [3]int64{1353, 1401, 2043}:
				foundFinal = true
			}
		}
		if !ev.Visible && ev.Trigger == MayhemTriggerDisappear && ev.Round == 1 {
			foundDisappear = true
		}
		if ev.Visible && ev.Round == 2 && len(ev.Slots) == 3 &&
			ev.Slots[0].AugmentID == 1116 && ev.Slots[1].AugmentID == 1038 && ev.Slots[2].AugmentID == 2091 &&
			ev.Slots[1].Method == MayhemMethodCache && ev.Slots[2].Method == MayhemMethodCache {
			foundRound2Cached = true
		}
	}

	if !foundInitial || !foundAfterR || !foundAfterRL || !foundFinal || !foundDisappear || !foundRound2Cached {
		t.Fatalf("timeline milestones missing: init=%v afterR=%v afterRL=%v final=%v disappear=%v round2Cached=%v",
			foundInitial, foundAfterR, foundAfterRL, foundFinal, foundDisappear, foundRound2Cached)
	}
	if ocr.calls != ocrCallsAfterRound1 {
		t.Fatalf("round 2 should reuse title cache with zero new OCR calls, got before=%d after=%d",
			ocrCallsAfterRound1, ocr.calls)
	}

	metrics := eng.FlushMetrics(60000, 0.18, 21.0)
	if metrics.Hits.Icon == 0 || metrics.Hits.OCR == 0 || metrics.Hits.Cache == 0 {
		t.Fatalf("expected metrics hits across icon/ocr/cache, got %+v", metrics.Hits)
	}

	// 验证 T10-1 端到端闭环：子进程通过 stdout title_cache 回传新学到的 3 张碰撞卡指纹 -> 主后端持久化 JSON -> 重启经 stdin init_catalog 下发给全新引擎，零 OCR 命中缓存。
	hostStoreCache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	learnedIDs := map[int64]bool{}
	for _, ev := range allTitleCacheEvents {
		hostStoreCache.ImportEntries(ev.Entries, ev.Replace)
		for _, entry := range ev.Entries {
			learnedIDs[entry.AugmentID] = true
		}
	}
	for _, wantID := range []int64{1038, 2091, 1353} {
		if !learnedIDs[wantID] {
			t.Fatalf("expected learned title_cache stdout event for augment %d, got %v", wantID, learnedIDs)
		}
	}
	persistedJSON, err := hostStoreCache.MarshalJSON()
	if err != nil {
		t.Fatalf("host title cache MarshalJSON failed: %v", err)
	}
	reloadedHostCache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	if err := reloadedHostCache.UnmarshalJSON(persistedJSON); err != nil {
		t.Fatalf("host title cache UnmarshalJSON failed: %v", err)
	}
	initLines, err := EncodeMayhemInitCatalogCommands(catalog, reloadedHostCache.ExportEntries())
	if err != nil || len(initLines) == 0 {
		t.Fatalf("EncodeMayhemInitCatalogCommands with titleCache failed: err=%v lines=%d", err, len(initLines))
	}
	freshOCR := &fixtureSlotOCR{available: true}
	freshCfg := DefaultMayhemEngineConfig()
	freshCfg.Now = newDeterministicRecognizerClock(baseTime, time.Millisecond)
	freshEng := NewMayhemRecognizerEngine(nil, nil, freshOCR, nil, nil, &freshCfg)
	for _, ln := range initLines {
		cmd, err := DecodeMayhemRecognizerCommand(ln)
		if err != nil {
			t.Fatalf("DecodeMayhemRecognizerCommand failed: %v", err)
		}
		freshEng.HandleCommand(cmd)
	}
	freshEng.HandleCommand(MayhemRecognizerCommand{
		Cmd:      MayhemCmdStart,
		Seq:      1,
		Settings: &MayhemRecognizerSettings{AugmentCards: true},
	})
	stableFx := byName["v1-009.5s-panel-stable.jpg"]
	stableLay, _ := ComputeMayhemLayout(stableFx.item.GameRect, 3, 1.0, nil)
	freshOCR.layout = stableLay
	freshOCR.titles = stableFx.item.MockOCRTitles
	freshEng.ProcessFrame(MayhemFrameInput{View: stableFx.view, GameRect: stableFx.item.GameRect, DPIScale: 1.0, Timestamp: baseTime})
	freshOut := freshEng.ProcessFrame(MayhemFrameInput{View: stableFx.view, GameRect: stableFx.item.GameRect, DPIScale: 1.0, Timestamp: baseTime.Add(80 * time.Millisecond)})
	if freshOCR.calls != 0 || len(freshOut.StateEvents) != 1 {
		t.Fatalf("fresh engine bootstrapped via init_catalog titleCache should hit cache with 0 OCR calls, got ocrCalls=%d states=%+v", freshOCR.calls, freshOut.StateEvents)
	}
	gotSlots := freshOut.StateEvents[0].Slots
	if gotSlots[0].AugmentID != 1116 || gotSlots[1].AugmentID != 1038 || gotSlots[2].AugmentID != 2091 ||
		gotSlots[1].Method != MayhemMethodCache || gotSlots[2].Method != MayhemMethodCache {
		t.Fatalf("unexpected fresh engine slots after titleCache restore: %+v", gotSlots)
	}

	t.Logf("timeline passed: states=%d diags=%d titleCacheEvents=%d clearChecks=%d readyChecks=%d round1OCR=%d round2OCRDelta=0 metrics=%+v",
		len(allStates), len(allDiags), len(allTitleCacheEvents), r1ClearChecks, r1ReadyChecks, ocrCallsAfterRound1, metrics.Hits)
}

func TestR325RecognizerTooltipOcclusionDeferredDiagAndImmediateRecovery(t *testing.T) {
	_, fixtures := loadR325RecognizerFixtures(t)
	byName := make(map[string]loadedR325Fixture, len(fixtures))
	for _, fx := range fixtures {
		byName[filepath.Base(fx.item.File)] = fx
	}
	appearTT := byName["v1-008.0s-appear-2.jpg"]
	ttOff := byName["v1-008.20s-tooltip-off.jpg"]
	pickStart := byName["v2-001.77s-pick-start.jpg"]
	pickAnim := byName["v2-001.8s-pick-anim.jpg"]

	catalog := BuildBundledMayhemCatalog()
	baseTime := time.Date(2026, 12, 9, 19, 45, 0, 0, time.UTC)

	// 子用例 A：首帧进入 Active 时中央 Tooltip 遮挡碰撞槽 1/2 -> 不提前发含 unknown 的 diag；
	// 下一帧 Tooltip 移开当帧立即补识（零额外 80ms 延迟），补发 trigger="update" 的真实诊断日志与 title_cache。
	t.Run("defer-diag-until-tooltip-clears-and-recover-immediately", func(t *testing.T) {
		matcher := NewMayhemCatalogMatcher(catalog, nil)
		cache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
		lay, _ := ComputeMayhemLayout(appearTT.item.GameRect, 3, 1.0, nil)
		ocr := &fixtureSlotOCR{available: true, layout: lay, titles: appearTT.item.MockOCRTitles}
		eng := NewMayhemRecognizerEngine(matcher, cache, ocr, nil, nil, nil)
		eng.HandleCommand(MayhemRecognizerCommand{
			Cmd:        MayhemCmdStart,
			Seq:        1,
			GameIDHash: "tooltipcase00001",
			ChampionID: 150,
			Settings:   &MayhemRecognizerSettings{AugmentCards: true},
		})

		// 连续 2 帧带中央 Tooltip 进入 Active
		eng.ProcessFrame(MayhemFrameInput{View: appearTT.view, GameRect: appearTT.item.GameRect, DPIScale: 1.0, Timestamp: baseTime})
		enterOut := eng.ProcessFrame(MayhemFrameInput{View: appearTT.view, GameRect: appearTT.item.GameRect, DPIScale: 1.0, Timestamp: baseTime.Add(80 * time.Millisecond)})
		if eng.Phase() != MayhemPhaseActive || len(enterOut.StateEvents) != 1 {
			t.Fatalf("expected active enter state under tooltip, phase=%v states=%+v", eng.Phase(), enterOut.StateEvents)
		}
		slots := enterOut.StateEvents[0].Slots
		if slots[0].AugmentID != 1116 || slots[1].Status != MayhemSlotStatusUnknown || !slots[1].TooltipBlocked || slots[2].Status != MayhemSlotStatusUnknown || !slots[2].TooltipBlocked {
			t.Fatalf("unexpected enter slots under tooltip: %+v", slots)
		}
		if len(enterOut.DiagEvents) != 0 {
			t.Fatalf("must not emit premature round diag while slots are unknown+tooltipBlocked, got %+v", enterOut.DiagEvents)
		}
		if ocr.calls != 0 {
			t.Fatalf("must not invoke OCR while central tooltip blocks title, got %d calls", ocr.calls)
		}

		// Tooltip 移开当帧：立即补识，无需额外等待下一帧！
		ocr.titles = ttOff.item.MockOCRTitles
		recoverOut := eng.ProcessFrame(MayhemFrameInput{View: ttOff.view, GameRect: ttOff.item.GameRect, DPIScale: 1.0, Timestamp: baseTime.Add(160 * time.Millisecond)})
		if len(recoverOut.StateEvents) != 1 || recoverOut.StateEvents[0].Trigger != MayhemTriggerUpdate {
			t.Fatalf("expected immediate update state on tooltip clear frame, got %+v", recoverOut.StateEvents)
		}
		recSlots := recoverOut.StateEvents[0].Slots
		if recSlots[0].AugmentID != 1116 || recSlots[1].AugmentID != 1038 || recSlots[2].AugmentID != 2091 ||
			recSlots[1].Status != MayhemSlotStatusReady || recSlots[2].Status != MayhemSlotStatusReady {
			t.Fatalf("expected immediate full slot recovery on tooltip clear frame, got %+v", recSlots)
		}
		if len(recoverOut.DiagEvents) != 1 {
			t.Fatalf("expected mayhem_augment_round_observed diag on tooltip recovery frame, got %+v", recoverOut.DiagEvents)
		}
		dg := recoverOut.DiagEvents[0]
		if dg.Payload["trigger"] != MayhemTriggerUpdate {
			t.Fatalf("expected diag trigger=%q, got %v", MayhemTriggerUpdate, dg.Payload["trigger"])
		}
		diagSlots, ok := dg.Payload["slots"].([]MayhemRecognizerDiagSlot)
		if !ok || len(diagSlots) != 3 || diagSlots[1].AugmentID != 1038 || diagSlots[2].AugmentID != 2091 {
			t.Fatalf("diag slots missing recovered augment IDs: %+v", dg.Payload["slots"])
		}
		if len(recoverOut.TitleCacheEvents) != 1 || len(recoverOut.TitleCacheEvents[0].Entries) != 2 {
			t.Fatalf("expected 2 learned title_cache entries on tooltip recovery, got %+v", recoverOut.TitleCacheEvents)
		}
	})

	// 子用例 B：Tooltip 全程未移开直至面板消失 -> 消失确认时由兜底路径补发 trigger="disappear" 的 diag，不丢本轮日志。
	t.Run("fallback-diag-on-disappear-if-tooltip-never-clears", func(t *testing.T) {
		matcher := NewMayhemCatalogMatcher(catalog, nil)
		eng := NewMayhemRecognizerEngine(matcher, nil, &fixtureSlotOCR{available: true}, nil, nil, nil)
		eng.HandleCommand(MayhemRecognizerCommand{
			Cmd:      MayhemCmdStart,
			Seq:      1,
			Settings: &MayhemRecognizerSettings{AugmentCards: true},
		})
		eng.ProcessFrame(MayhemFrameInput{View: appearTT.view, GameRect: appearTT.item.GameRect, DPIScale: 1.0, Timestamp: baseTime})
		enterOut := eng.ProcessFrame(MayhemFrameInput{View: appearTT.view, GameRect: appearTT.item.GameRect, DPIScale: 1.0, Timestamp: baseTime.Add(80 * time.Millisecond)})
		if len(enterOut.DiagEvents) != 0 {
			t.Fatalf("expected deferred diag under tooltip, got %+v", enterOut.DiagEvents)
		}
		eng.ProcessFrame(MayhemFrameInput{View: pickStart.view, GameRect: pickStart.item.GameRect, DPIScale: 1.0, Timestamp: baseTime.Add(160 * time.Millisecond)})
		disOut := eng.ProcessFrame(MayhemFrameInput{View: pickAnim.view, GameRect: pickAnim.item.GameRect, DPIScale: 1.0, Timestamp: baseTime.Add(240 * time.Millisecond)})
		if len(disOut.DiagEvents) != 1 || disOut.DiagEvents[0].Payload["trigger"] != MayhemTriggerDisappear {
			t.Fatalf("expected fallback disappear diag when panel closed before tooltip cleared, got %+v", disOut.DiagEvents)
		}
	})

	// 子用例 C：本轮此前已发过 diag（roundObserved=true）后，仍有 Tooltip 遮挡槽移开并补识成 ready -> 仍须补发 trigger="update" diag。
	t.Run("emit-update-diag-even-if-round-already-observed", func(t *testing.T) {
		matcher := NewMayhemCatalogMatcher(catalog, nil)
		cache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
		lay, _ := ComputeMayhemLayout(appearTT.item.GameRect, 3, 1.0, nil)
		ocr := &fixtureSlotOCR{available: true, layout: lay, titles: appearTT.item.MockOCRTitles}
		eng := NewMayhemRecognizerEngine(matcher, cache, ocr, nil, nil, nil)
		eng.HandleCommand(MayhemRecognizerCommand{
			Cmd:      MayhemCmdStart,
			Seq:      1,
			Settings: &MayhemRecognizerSettings{AugmentCards: true},
		})
		eng.ProcessFrame(MayhemFrameInput{View: appearTT.view, GameRect: appearTT.item.GameRect, DPIScale: 1.0, Timestamp: baseTime})
		eng.ProcessFrame(MayhemFrameInput{View: appearTT.view, GameRect: appearTT.item.GameRect, DPIScale: 1.0, Timestamp: baseTime.Add(80 * time.Millisecond)})
		// 模拟此前已通过其他路径置位 roundObserved（例如同轮先完成了其它槽刷新）。
		eng.mu.Lock()
		eng.roundObserved = true
		eng.mu.Unlock()

		ocr.titles = ttOff.item.MockOCRTitles
		recoverOut := eng.ProcessFrame(MayhemFrameInput{View: ttOff.view, GameRect: ttOff.item.GameRect, DPIScale: 1.0, Timestamp: baseTime.Add(160 * time.Millisecond)})
		if len(recoverOut.DiagEvents) != 1 || recoverOut.DiagEvents[0].Payload["trigger"] != MayhemTriggerUpdate {
			t.Fatalf("expected supplemental update diag when tooltip slot transitions unknown->ready, got %+v", recoverOut.DiagEvents)
		}
	})
}

func TestMayhemRecognizerLatencyP95AndNoMemoryGrowth(t *testing.T) {
	_, fixtures := loadR325RecognizerFixtures(t)
	catalog := BuildBundledMayhemCatalog()
	matcher := NewMayhemCatalogMatcher(catalog, nil)
	cache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	ocr := &fixtureSlotOCR{available: true}
	eng := NewMayhemRecognizerEngine(matcher, cache, ocr, nil, nil, nil)

	// 挑选典型稳态帧与刷新帧循环 300 帧测量单帧耗时 P95（目标 ≤25ms）与内存无累积。
	var sampleFrames []loadedR325Fixture
	for _, fx := range fixtures {
		base := filepath.Base(fx.item.File)
		if base == "v1-009.5s-panel-stable.jpg" || base == "v1-010.7s-reroll-r-mid.jpg" || base == "v1-011.2s-reroll-r-done.jpg" || base == "v1-007.5s-pre-panel.jpg" {
			sampleFrames = append(sampleFrames, fx)
		}
	}
	if len(sampleFrames) < 4 {
		t.Fatalf("missing sample frames, got %d", len(sampleFrames))
	}
	lay, _ := ComputeMayhemLayout(sampleFrames[0].item.GameRect, 3, 1.0, nil)
	ocr.layout = lay

	const warmup = 40
	const runs = 300
	latenciesMs := make([]float64, 0, runs)
	ts := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	for i := 0; i < warmup; i++ {
		fx := sampleFrames[i%len(sampleFrames)]
		ocr.titles = fx.item.MockOCRTitles
		ts = ts.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: fx.view, GameRect: fx.item.GameRect, DPIScale: 1.0, Timestamp: ts})
	}
	runtime.GC()
	var mBefore runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	for i := 0; i < runs; i++ {
		fx := sampleFrames[i%len(sampleFrames)]
		ocr.titles = fx.item.MockOCRTitles
		ts = ts.Add(80 * time.Millisecond)
		out := eng.ProcessFrame(MayhemFrameInput{View: fx.view, GameRect: fx.item.GameRect, DPIScale: 1.0, Timestamp: ts})
		latenciesMs = append(latenciesMs, out.RecognizeMs)
	}
	runtime.GC()
	var mAfter runtime.MemStats
	runtime.ReadMemStats(&mAfter)

	sort.Float64s(latenciesMs)
	p50 := latenciesMs[len(latenciesMs)/2]
	p95 := latenciesMs[int(float64(len(latenciesMs))*0.95)]
	if p95 > 25.0 {
		t.Fatalf("single-frame recognize p95=%.3fms exceeds 25ms target", p95)
	}
	// 堆驻留增长应极小（< 2 MiB），无大缓冲泄漏。
	var heapGrowth int64
	if mAfter.HeapAlloc > mBefore.HeapAlloc {
		heapGrowth = int64(mAfter.HeapAlloc - mBefore.HeapAlloc)
	}
	if heapGrowth > 2*1024*1024 {
		t.Fatalf("heap grew by %d bytes over %d frames (possible leak)", heapGrowth, runs)
	}
	t.Logf("latency over %d frames: p50=%.3fms p95=%.3fms (budget <=25ms), heapDelta=%d B", runs, p50, p95, heapGrowth)
}

func BenchmarkMayhemRecognizerProcessFrameIdle(b *testing.B) {
	_, fixtures := loadR325RecognizerFixtures(b)
	var idleFx loadedR325Fixture
	for _, fx := range fixtures {
		if filepath.Base(fx.item.File) == "v1-007.5s-pre-panel.jpg" {
			idleFx = fx
			break
		}
	}
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(BuildBundledMayhemCatalog(), nil), nil, nil, nil, nil, nil)
	ts := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ts = ts.Add(300 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: idleFx.view, GameRect: idleFx.item.GameRect, DPIScale: 1.0, Timestamp: ts})
	}
}

func BenchmarkMayhemRecognizerProcessFrameActiveSteady(b *testing.B) {
	_, fixtures := loadR325RecognizerFixtures(b)
	var stableFx loadedR325Fixture
	for _, fx := range fixtures {
		if filepath.Base(fx.item.File) == "v1-009.5s-panel-stable.jpg" {
			stableFx = fx
			break
		}
	}
	matcher := NewMayhemCatalogMatcher(BuildBundledMayhemCatalog(), nil)
	cache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	lay, _ := ComputeMayhemLayout(stableFx.item.GameRect, 3, 1.0, nil)
	ocr := &fixtureSlotOCR{available: true, layout: lay, titles: stableFx.item.MockOCRTitles}
	eng := NewMayhemRecognizerEngine(matcher, cache, ocr, nil, nil, nil)
	ts := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	// 先热身进入 Active 稳态
	for i := 0; i < 3; i++ {
		ts = ts.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: stableFx.view, GameRect: stableFx.item.GameRect, DPIScale: 1.0, Timestamp: ts})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ts = ts.Add(80 * time.Millisecond)
		eng.ProcessFrame(MayhemFrameInput{View: stableFx.view, GameRect: stableFx.item.GameRect, DPIScale: 1.0, Timestamp: ts})
	}
}

func BenchmarkMayhemRecognizerRecognize3SlotsFull(b *testing.B) {
	_, fixtures := loadR325RecognizerFixtures(b)
	var stableFx loadedR325Fixture
	for _, fx := range fixtures {
		if filepath.Base(fx.item.File) == "v1-009.5s-panel-stable.jpg" {
			stableFx = fx
			break
		}
	}
	matcher := NewMayhemCatalogMatcher(BuildBundledMayhemCatalog(), nil)
	cache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	gate := EvaluateMayhemGate(stableFx.view, stableFx.item.GameRect, 1.0, nil, nil)
	ocr := &fixtureSlotOCR{available: true, layout: gate.Layout, titles: stableFx.item.MockOCRTitles}
	// 预热缓存，模拟常态（图标 + 标题指纹缓存命中）
	for i := 0; i < 3; i++ {
		matcher.RecognizeSlot(stableFx.view, gate.Layout.Slots[i], gate.Rarity, false, cache, ocr)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		g := EvaluateMayhemGate(stableFx.view, stableFx.item.GameRect, 1.0, nil, nil)
		for s := 0; s < g.CardCount; s++ {
			matcher.RecognizeSlot(stableFx.view, g.Layout.Slots[s], g.Rarity, g.TooltipBlocked[s], cache, ocr)
		}
	}
}
