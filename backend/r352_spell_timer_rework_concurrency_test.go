package main

import (
	"context"
	"errors"
	"image"
	"image/color"
	"math"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// r352HookedCapturer 在 r352DualSideCapturer 基础上增加按区域钩子，用于模拟阻塞行校验与单侧抓屏失败。
type r352HookedCapturer struct {
	*r352DualSideCapturer
	onCapture func(rect image.Rectangle) (override bool, view MayhemPixelView, rc MayhemWindowRect, ok bool)
}

func (c *r352HookedCapturer) CaptureClientRect(rect image.Rectangle) (MayhemPixelView, MayhemWindowRect, bool) {
	if c.onCapture != nil {
		if override, v, rc, ok := c.onCapture(rect); override {
			c.mu.Lock()
			c.rects = append(c.rects, rect)
			c.mu.Unlock()
			return v, rc, ok
		}
	}
	return c.r352DualSideCapturer.CaptureClientRect(rect)
}

// TestR352EquipmentCleanupClosedAndStaleGenGuard 验证问题 1：
// 1) gen=0 不能绕过过期判断复活已隐藏/换代的装备浮层；
// 2) 旧代行校验 worker 退出不得误清当前新代的 rowVerifyInFlight；
// 3) cleanup 关停期间禁止设置重启、旧校验回写和窗口复活，且无 WaitGroup 竞态。
func TestR352EquipmentCleanupClosedAndStaleGenGuard(t *testing.T) {
	t.Run("gen_zero_cannot_bypass_stale_guard", func(t *testing.T) {
		h := newR352SessionHarness(t, true, false)
		defer h.mgr.Stop("test-done")

		s := h.session()
		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
		waitSpellTimerCondition(t, 3*time.Second, "all 4 equipment overlays visible", func() bool {
			return h.allEquipOverlaysVisible()
		})

		// 递增代次并隐藏装备浮层后，传入 expectGen=0 的迟到渲染绝不能绕过代次检查复活窗口。
		s.mu.Lock()
		seq := s.tabSeq
		s.equip.gen++
		s.mu.Unlock()
		s.hideEquipmentOverlays()

		s.renderAndShowEquipmentOverlays(seq, 0)
		if h.anyEquipOverlayVisible() {
			t.Fatalf("gen=0 bypassed stale generation guard and revived overlays")
		}
	})

	t.Run("stale_row_verify_worker_does_not_clear_new_gen_inflight", func(t *testing.T) {
		h := newR352SessionHarness(t, true, false)
		defer h.mgr.Stop("test-done")

		s := h.session()
		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
		waitSpellTimerCondition(t, 3*time.Second, "initial calibrated and visible", func() bool {
			if h.overlayCount() < 3 {
				return false
			}
			v1, _, _, _, _, _, _ := h.overlayAt(1).State()
			return v1
		})

		// 安装带阻塞钩子的 capturer：第 1 次小条抓屏（旧代）和第 2 次小条抓屏（新代）分别阻塞在独立通道。
		oldEntered := make(chan struct{})
		oldRelease := make(chan struct{})
		newEntered := make(chan struct{})
		newRelease := make(chan struct{})
		var stripSeq atomic.Int32

		hooked := &r352HookedCapturer{
			r352DualSideCapturer: h.capr,
			onCapture: func(rect image.Rectangle) (bool, MayhemPixelView, MayhemWindowRect, bool) {
				if rect.Dx() >= h.clientW/2 {
					return false, MayhemPixelView{}, MayhemWindowRect{}, false
				}
				n := stripSeq.Add(1)
				if n == 1 {
					close(oldEntered)
					<-oldRelease
					return true, MayhemPixelView{}, h.capr.winInfo.ClientRect, false
				}
				if n == 2 {
					close(newEntered)
					<-newRelease
					return true, MayhemPixelView{}, h.capr.winInfo.ClientRect, false
				}
				return false, MayhemPixelView{}, MayhemWindowRect{}, false
			},
		}
		// 等待初始行校验完成后再安装阻塞钩子，避免与首开 Tab 的在途行校验撞车。
		waitSpellTimerCondition(t, 2*time.Second, "initial row verify settled", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.equip.rowVerifyInFlight && s.calibrated
		})

		s.mu.Lock()
		s.capturer = hooked
		s.invalidateEquipmentBindingsLocked(false)
		seq := s.tabSeq
		gen1 := s.equip.gen
		s.mu.Unlock()

		// 启动旧代行校验并等待其进入阻塞抓屏。
		s.startEquipmentRowVerify(seq, gen1)
		select {
		case <-oldEntered:
		case <-time.After(2 * time.Second):
			s.mu.Lock()
			t.Fatalf("old row verify worker did not enter capture (tabDown=%v calibrated=%v dragging=%v inFlight=%v seq=%d/%d gen=%d/%d)",
				s.tabDown, s.calibrated, s.panelDragging, s.equip.rowVerifyInFlight, seq, s.tabSeq, gen1, s.equip.gen)
		}

		// 关闭再开启装备开关触发换代，新代启动新的行校验并进入阻塞。
		s.setEquipmentEnabled(false)
		s.setEquipmentEnabled(true)
		s.mu.Lock()
		s.invalidateEquipmentBindingsLocked(false)
		gen2 := s.equip.gen
		s.mu.Unlock()
		s.startEquipmentRowVerify(seq, gen2)
		select {
		case <-newEntered:
		case <-time.After(2 * time.Second):
			close(oldRelease)
			t.Fatalf("new row verify worker did not start after generation switch")
		}

		// 释放旧代 worker 退出，新代仍在执行中：rowVerifyInFlight 必须保持 true。
		close(oldRelease)
		time.Sleep(50 * time.Millisecond)

		s.mu.Lock()
		inFlight := s.equip.rowVerifyInFlight
		s.mu.Unlock()
		close(newRelease)

		if !inFlight {
			t.Fatalf("stale row verify worker cleared new generation rowVerifyInFlight")
		}
	})

	t.Run("cleanup_blocks_reopen_and_concurrent_add", func(t *testing.T) {
		h := newR352SessionHarness(t, true, false)
		s := h.session()

		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
		waitSpellTimerCondition(t, 3*time.Second, "initial visible before cleanup", func() bool {
			if h.overlayCount() < 3 {
				return false
			}
			v1, _, _, _, _, _, _ := h.overlayAt(1).State()
			return v1
		})

		// 启动一个阻塞的行校验 worker，使 cleanup 停留在 equipWG.Wait 窗口期。
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		hooked := &r352HookedCapturer{
			r352DualSideCapturer: h.capr,
			onCapture: func(rect image.Rectangle) (bool, MayhemPixelView, MayhemWindowRect, bool) {
				if rect.Dx() < h.clientW/2 {
					once.Do(func() { close(entered) })
					<-release
					return true, MayhemPixelView{}, h.capr.winInfo.ClientRect, false
				}
				return false, MayhemPixelView{}, MayhemWindowRect{}, false
			},
		}
		waitSpellTimerCondition(t, 2*time.Second, "initial row verify settled before cleanup test", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.equip.rowVerifyInFlight && s.calibrated
		})

		s.mu.Lock()
		s.capturer = hooked
		s.invalidateEquipmentBindingsLocked(false)
		seq := s.tabSeq
		gen := s.equip.gen
		s.mu.Unlock()

		s.startEquipmentRowVerify(seq, gen)
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			s.mu.Lock()
			t.Fatalf("row verify worker did not block (tabDown=%v calibrated=%v dragging=%v inFlight=%v seq=%d/%d gen=%d/%d)",
				s.tabDown, s.calibrated, s.panelDragging, s.equip.rowVerifyInFlight, seq, s.tabSeq, gen, s.equip.gen)
		}

		// 异步停止会话触发 cleanup，在其等待 equipWG 期间并发尝试重开装备开关和重新触发任务。
		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			h.mgr.Stop("test-cleanup")
		}()

		waitSpellTimerCondition(t, 2*time.Second, "session ctx cancelled in cleanup", func() bool {
			return s.ctx.Err() != nil
		})

		// 并发反复切换开关并尝试触发刷新，验证无 WaitGroup 竞态且无法复活。
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				s.setEquipmentEnabled(false)
				s.setEquipmentEnabled(true)
				s.onEquipmentTabDown(seq)
				s.startEquipmentRowVerify(seq, gen)
				s.triggerEquipmentFetch(seq)
			}
		}()

		time.Sleep(30 * time.Millisecond)
		close(release)
		wg.Wait()

		select {
		case <-stopDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("cleanup did not finish")
		}

		s.mu.Lock()
		revived := s.equip.hasSnapshot
		for i := range s.equip.blocks {
			if s.equip.blocks[i].visible || s.equip.blocks[i].overlay != nil {
				revived = true
			}
		}
		s.mu.Unlock()
		if revived {
			t.Fatalf("equipment state/overlays revived during cleanup")
		}
	})
}

// TestR352EquipmentFocusLossCancelsAndInvalidatesHold 验证问题 2：
// 维护先查前台再刷新；确认失焦取消并递增代次、失效本次按住（含丢 Tab-up），
// 阻塞 I/O 与行校验返回不得复活，连续失焦 tick 与切回前台未新按 Tab 均禁止抓屏/请求/显示，新按 Tab 才恢复。
func TestR352EquipmentFocusLossCancelsAndInvalidatesHold(t *testing.T) {
	h := newR352SessionHarness(t, true, false)
	defer h.mgr.Stop("test-done")

	s := h.session()
	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 3*time.Second, "all 4 equipment overlays visible", func() bool {
		return h.allEquipOverlaysVisible()
	})

	// 准备阻塞的 playerlist 请求和阻塞的行校验小条抓屏。
	verifyEntered := make(chan struct{})
	verifyRelease := make(chan struct{})
	var verifyOnce sync.Once
	var stripCapturesAfterFocusLoss atomic.Int32
	var focusLostFlag atomic.Bool

	hooked := &r352HookedCapturer{
		r352DualSideCapturer: h.capr,
		onCapture: func(rect image.Rectangle) (bool, MayhemPixelView, MayhemWindowRect, bool) {
			if rect.Dx() < h.clientW/2 {
				if focusLostFlag.Load() {
					stripCapturesAfterFocusLoss.Add(1)
				}
				blocked := false
				verifyOnce.Do(func() {
					blocked = true
					close(verifyEntered)
				})
				if blocked {
					<-verifyRelease
				}
			}
			return false, MayhemPixelView{}, MayhemWindowRect{}, false
		},
	}

	waitSpellTimerCondition(t, 2*time.Second, "initial row verify settled before focus loss test", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.equip.rowVerifyInFlight && !s.equip.fetchInFlight && s.calibrated
	})

	s.mu.Lock()
	s.capturer = hooked
	s.invalidateEquipmentBindingsLocked(false)
	seq := s.tabSeq
	genBefore := s.equip.gen
	s.mu.Unlock()

	// 推进时钟使下一次 fetch 可发出，并用钩子阻塞该 fetch（模拟阻塞 I/O 稍后返回）。
	fetchEntered := make(chan struct{})
	fetchRelease := make(chan struct{})
	var fetchOnce sync.Once
	h.live.mu.Lock()
	h.live.onPlayerListCall = func(ctx context.Context, callIdx int) ([]spellTimerLivePlayer, error, bool) {
		blocked := false
		fetchOnce.Do(func() {
			blocked = true
			close(fetchEntered)
		})
		if blocked {
			<-fetchRelease
			h.live.mu.Lock()
			players := append([]spellTimerLivePlayer(nil), h.live.players...)
			h.live.mu.Unlock()
			return players, nil, true
		}
		return nil, nil, false
	}
	h.live.mu.Unlock()
	unblockFetch := func() {
		select {
		case <-fetchRelease:
		default:
			close(fetchRelease)
		}
	}

	h.clk.Advance(1500 * time.Millisecond)
	s.onEquipmentMaintenanceTick(seq)

	select {
	case <-fetchEntered:
	case <-time.After(2 * time.Second):
		unblockFetch()
		close(verifyRelease)
		t.Fatalf("expected fetch to enter blocking I/O")
	}

	select {
	case <-verifyEntered:
	case <-time.After(2 * time.Second):
		unblockFetch()
		t.Fatalf("expected row verify to enter capture")
	}
	waitSpellTimerCondition(t, 2*time.Second, "fetch in flight", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.equip.fetchInFlight
	})

	// 模拟窗口失焦且丢失 Tab-up（不发 tab up 事件）。
	h.capr.SetForeground(false)
	focusLostFlag.Store(true)

	// 执行前台核对：应立即取消请求、递增代次、失效本次按住并隐藏装备浮层。
	s.onMaintenanceForegroundCheck()

	s.mu.Lock()
	genAfter := s.equip.gen
	s.mu.Unlock()
	if genAfter <= genBefore {
		unblockFetch()
		close(verifyRelease)
		t.Fatalf("focus loss must increment equipment generation: before=%d after=%d", genBefore, genAfter)
	}
	if h.anyEquipOverlayVisible() {
		unblockFetch()
		close(verifyRelease)
		t.Fatalf("focus loss must hide all 4 equipment overlays immediately")
	}

	// 放行阻塞的 I/O 和行校验返回：绝不得复活浮层。
	unblockFetch()
	close(verifyRelease)
	waitSpellTimerCondition(t, 2*time.Second, "in-flight workers settled", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.equip.fetchInFlight && !s.equip.rowVerifyInFlight
	})

	if h.anyEquipOverlayVisible() {
		t.Fatalf("stale blocked I/O or row verify revived overlays after focus loss")
	}

	// 记录当前统计，连续多拍失焦维护 tick（模拟 runPeriodicMaintenance 逻辑）绝不得抓屏、请求或显示。
	callsAtLoss := h.live.PlayerCalls()
	stripsAtLoss := stripCapturesAfterFocusLoss.Load()
	for i := 0; i < 3; i++ {
		h.clk.Advance(1500 * time.Millisecond)
		s.onMaintenanceForegroundCheck()
		s.mu.Lock()
		curSeq := s.tabSeq
		s.mu.Unlock()
		s.onEquipmentMaintenanceTick(curSeq)
	}
	if h.live.PlayerCalls() != callsAtLoss {
		t.Fatalf("focus-lost maintenance ticks must not issue playerlist fetches: before=%d after=%d", callsAtLoss, h.live.PlayerCalls())
	}
	if stripCapturesAfterFocusLoss.Load() != stripsAtLoss {
		t.Fatalf("focus-lost maintenance ticks must not capture strips: before=%d after=%d", stripsAtLoss, stripCapturesAfterFocusLoss.Load())
	}
	if h.anyEquipOverlayVisible() {
		t.Fatalf("overlays must stay hidden across consecutive focus-lost ticks")
	}

	// 切回前台但未新按 Tab（丢了 Tab-up）：本次按住已失效，维护 tick 仍禁止抓屏/请求/显示。
	h.capr.SetForeground(true)
	h.clk.Advance(1500 * time.Millisecond)
	s.onMaintenanceForegroundCheck()
	s.mu.Lock()
	curSeq := s.tabSeq
	s.mu.Unlock()
	s.onEquipmentMaintenanceTick(curSeq)
	if h.live.PlayerCalls() != callsAtLoss {
		t.Fatalf("returning to foreground without fresh Tab press must not fetch: before=%d after=%d", callsAtLoss, h.live.PlayerCalls())
	}
	if h.anyEquipOverlayVisible() {
		t.Fatalf("returning to foreground without fresh Tab press must not revive overlays")
	}

	// 用户重新按下 Tab：应立即恢复显示并允许后续刷新。
	focusLostFlag.Store(false)
	h.clk.Advance(1500 * time.Millisecond)
	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 3*time.Second, "fresh Tab press restores all 4 equipment overlays", func() bool {
		return h.allEquipOverlaysVisible() && h.live.PlayerCalls() > callsAtLoss
	})
}

// TestR352SettingsInterleavedPersistAndFailureStatus 验证问题 3：
// 1) SetEnabled(false) 持久化失败时返回完整 Status（保留 Equipment、Busy 等字段）；
// 2) SetEnabled 与 SetEquipment 并发交错持久化时通过独立串行锁保持检查/保存/应用一致，绝不出现 enabled=false 且 equipment=true 的撕裂。
func TestR352SettingsInterleavedPersistAndFailureStatus(t *testing.T) {
	newMgr := func() *spellTimerManager {
		return newSpellTimerManager(spellTimerRuntimeDeps{
			Supported:      func() bool { return true },
			QueryTaskState: func() spellInputTaskState { return spellInputTaskReady },
		})
	}

	t.Run("disable_persist_failure_preserves_full_status", func(t *testing.T) {
		mgr := newMgr()
		mgr.SetEnabledFlag(true)
		mgr.SetEquipmentFlag(true)
		mgr.mu.Lock()
		mgr.installBusy = true
		mgr.mu.Unlock()

		resp, code := mgr.SetEnabled(context.Background(), false, func(bool) error {
			return errors.New("disk full")
		})
		if code != http.StatusInternalServerError {
			t.Fatalf("expected 500 on persist failure, got %d", code)
		}
		if !resp.Enabled || !resp.Equipment || !resp.Busy || resp.Error == "" {
			t.Fatalf("failure response lost full status fields: %+v", resp)
		}
	})

	t.Run("interleaved_disable_and_enable_equipment_serialized", func(t *testing.T) {
		mgr := newMgr()
		mgr.SetEnabledFlag(true)
		mgr.SetEquipmentFlag(false)

		disableEntered := make(chan struct{})
		disableRelease := make(chan struct{})
		var diskMu sync.Mutex
		diskEnabled := true
		diskEquip := false
		var equipPersistCalled atomic.Bool

		var wg sync.WaitGroup
		var disableCode, equipCode int
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, disableCode = mgr.SetEnabled(context.Background(), false, func(v bool) error {
				close(disableEntered)
				<-disableRelease
				diskMu.Lock()
				diskEnabled = v
				diskMu.Unlock()
				return nil
			})
		}()

		<-disableEntered
		go func() {
			defer wg.Done()
			_, equipCode = mgr.SetEquipment(true, func(v bool) error {
				equipPersistCalled.Store(true)
				diskMu.Lock()
				diskEquip = v
				diskMu.Unlock()
				return nil
			})
		}()

		// 留出时间窗口：若无独立串行锁，SetEquipment 会抢先看到 IsEnabled()==true 并写入 diskEquip=true。
		time.Sleep(40 * time.Millisecond)
		close(disableRelease)
		wg.Wait()

		if disableCode != http.StatusOK {
			t.Fatalf("expected SetEnabled(false) 200, got %d", disableCode)
		}
		if equipCode != http.StatusConflict {
			t.Fatalf("expected SetEquipment(true) 409 after serialized disable, got %d", equipCode)
		}
		if equipPersistCalled.Load() {
			t.Fatalf("SetEquipment(true) should not persist after serialized disable")
		}
		diskMu.Lock()
		gotDiskEnabled, gotDiskEquip := diskEnabled, diskEquip
		diskMu.Unlock()
		if gotDiskEnabled || gotDiskEquip || mgr.IsEnabled() || mgr.IsEquipmentEnabled() {
			t.Fatalf("torn settings state: disk=(%v,%v) mem=(%v,%v)",
				gotDiskEnabled, gotDiskEquip, mgr.IsEnabled(), mgr.IsEquipmentEnabled())
		}
	})
}

// TestR352EquipmentSideSplitVerifyOnPartialFailure 验证问题 4：
// 换位核查分侧记录补验状态：单侧失败只隐藏不可信侧个人行且不破坏计时卡绑定，
// 下次低频 tick 只补检失败一侧，不重复抓已成功一侧，全部成功后不再无条件重试。
func TestR352EquipmentSideSplitVerifyOnPartialFailure(t *testing.T) {
	h := newR352SessionHarness(t, true, false)
	defer h.mgr.Stop("test-done")

	s := h.session()
	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 3*time.Second, "initial overlays visible", func() bool {
		if h.overlayCount() < 3 {
			return false
		}
		v1, _, _, _, _, _, _ := h.overlayAt(1).State()
		v2, _, _, _, _, _, _ := h.overlayAt(2).State()
		return v1 && v2
	})

	s.mu.Lock()
	origEnemyRows := s.layout.rows
	enemyLeft := s.layout.left
	panel := s.layout.panel
	s.mu.Unlock()

	// 准备换位后的完整记分板：互换敌方行 0/1 与己方行 0/1。
	swappedView := buildR352SyntheticBoardView(
		h.clientW, h.clientH, panel, enemyLeft,
		[]int{3, 1, 2, 4, 0},
		[]int{3, 1, 0, 4, 2},
		h.enemyFaceViews, h.allyFaceViews,
		h.enemyIconViews, h.allyIconViews,
	)
	h.capr.SetFullView(swappedView)

	var failEnemyStrip atomic.Bool
	failEnemyStrip.Store(true)
	var enemyStripCount atomic.Int32
	var allyStripCount atomic.Int32

	hooked := &r352HookedCapturer{
		r352DualSideCapturer: h.capr,
		onCapture: func(rect image.Rectangle) (bool, MayhemPixelView, MayhemWindowRect, bool) {
			if rect.Dx() >= h.clientW/2 {
				return false, MayhemPixelView{}, MayhemWindowRect{}, false
			}
			// 判断抓取的是左半边还是右半边小条（enemyLeft==true 时左侧为敌方，右侧为己方）。
			isLeftStrip := (rect.Min.X+rect.Max.X)/2 < int(panel.cx)
			isEnemyStrip := isLeftStrip == enemyLeft
			if isEnemyStrip {
				enemyStripCount.Add(1)
				if failEnemyStrip.Load() {
					return true, MayhemPixelView{}, h.capr.winInfo.ClientRect, false
				}
			} else {
				allyStripCount.Add(1)
			}
			return false, MayhemPixelView{}, MayhemWindowRect{}, false
		},
	}

	waitSpellTimerCondition(t, 2*time.Second, "initial row verify settled before partial failure test", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.equip.rowVerifyInFlight && s.calibrated
	})

	s.mu.Lock()
	s.capturer = hooked
	s.invalidateEquipmentBindingsLocked(false)
	seq := s.tabSeq
	s.mu.Unlock()

	// 第 1 次核查（走单飞路径）：己方成功、敌方失败。
	s.onEquipmentMaintenanceTick(seq)
	waitSpellTimerCondition(t, 2*time.Second, "initial partial verify completed", func() bool {
		return allyStripCount.Load() >= 1 && enemyStripCount.Load() >= 1 && func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.equip.rowVerifyInFlight && !s.equip.allyRowsNeedVerify
		}()
	})

	s.mu.Lock()
	rowsAfterPartial := s.layout.rows
	inPartial, okPartial := s.buildEquipmentRenderInputLocked()
	s.mu.Unlock()
	if !okPartial {
		t.Fatalf("buildEquipmentRenderInputLocked failed after partial verify")
	}
	// 1. 计时卡敌方行绑定绝不能被破坏。
	if rowsAfterPartial != origEnemyRows {
		t.Fatalf("failed enemy verify must not corrupt timer card binding: got %v want %v", rowsAfterPartial, origEnemyRows)
	}
	// 2. 敌方侧个人行必须全部隐藏；己方侧已成功，行 0 应更新为 Vi(1100)。
	enemyColPartial, allyColPartial := inPartial.Right, inPartial.Left
	if enemyLeft {
		enemyColPartial, allyColPartial = inPartial.Left, inPartial.Right
	}
	for r, rv := range enemyColPartial.Rows {
		if rv.Valid {
			t.Fatalf("untrusted enemy side row %d must be hidden on verify failure, got %+v", r, rv)
		}
	}
	if !allyColPartial.Rows[0].Valid || allyColPartial.Rows[0].Gold != 1100 {
		t.Fatalf("succeeded ally side row 0 expected Vi 1100, got %+v", allyColPartial.Rows[0])
	}
	if allyStripCount.Load() != 1 {
		t.Fatalf("expected exactly 1 capture on succeeded ally side, got ally=%d", allyStripCount.Load())
	}
	enemyStripsBeforeRecovery := enemyStripCount.Load()

	// 恢复敌方抓屏正常，触发低频维护 tick：只补检敌方，绝不重复抓已成功的己方！
	failEnemyStrip.Store(false)
	s.onEquipmentMaintenanceTick(seq)
	waitSpellTimerCondition(t, 2*time.Second, "enemy side retry completed", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.equip.enemyRowsNeedVerify && !s.equip.rowVerifyInFlight
	})

	if allyStripCount.Load() != 1 {
		t.Fatalf("retry must not recapture already-succeeded ally side: allyStrips=%d", allyStripCount.Load())
	}
	if enemyStripCount.Load() < enemyStripsBeforeRecovery+1 {
		t.Fatalf("expected retry capture on failed enemy side, before=%d after=%d",
			enemyStripsBeforeRecovery, enemyStripCount.Load())
	}

	s.mu.Lock()
	inRecovered, okRecovered := s.buildEquipmentRenderInputLocked()
	s.mu.Unlock()
	enemyColRecovered := inRecovered.Right
	if enemyLeft {
		enemyColRecovered = inRecovered.Left
	}
	if !okRecovered || !enemyColRecovered.Rows[0].Valid || enemyColRecovered.Rows[0].Gold != 1100 {
		t.Fatalf("enemy row 0 expected LeeSin 1100 after retry, got %+v (ok=%v)", enemyColRecovered.Rows[0], okRecovered)
	}

	// 全部核验成功后，再次触发低频维护 tick，绝不得无条件重试抓屏。
	enemyStripsAfterRecovery := enemyStripCount.Load()
	h.clk.Advance(1500 * time.Millisecond)
	s.onEquipmentMaintenanceTick(seq)
	time.Sleep(50 * time.Millisecond)
	if allyStripCount.Load() != 1 || enemyStripCount.Load() != enemyStripsAfterRecovery {
		t.Fatalf("must not unconditionally recapture after both sides verified: ally=%d enemy=%d (want 1/%d)",
			allyStripCount.Load(), enemyStripCount.Load(), enemyStripsAfterRecovery)
	}
}

// makeR352BlackView 生成指定尺寸的非空全黑 BGRA 视图，用于模拟抓屏返回 ok=true 但画面被遮挡/全黑的场景。
func makeR352BlackView(rect image.Rectangle) MayhemPixelView {
	w, h := rect.Dx(), rect.Dy()
	buf := make([]byte, w*h*4)
	for i := 3; i < len(buf); i += 4 {
		buf[i] = 255
	}
	return MayhemPixelView{Pix: buf, Stride: w * 4, Format: MayhemPixelBGRA, Bounds: rect}
}

// TestR352EquipmentOcclusionRecoveryAndSwapLateResult 覆盖问题 1 全部回归路径：
// 1) 非空全黑/遮挡截图绝不能被标记成功或用全 -1 覆盖计时卡绑定，隐藏不可信个人行并保留总额，恢复后可重验成功且不重抓已成功一侧；
// 2) 敌方换位但变化行头像被遮挡（低于 spellTimerAssignRowMin）时，拒绝覆盖计时卡绑定并隐藏不可信金额，清除遮挡后恢复；
// 3) 首次复用图像（matchAllyRowsFromView）识别不完整时绝不无条件将敌方判为可信；
// 4) invalidateEquipmentBindingsLocked(false) 换位后重验完成前不得用旧行绘制新金额，且换位途中迟到的旧异步校验结果被严格丢弃；
// 5) 永久缺模板时绝不在维护 tick 中无限忙抓小条。
func TestR352EquipmentOcclusionRecoveryAndSwapLateResult(t *testing.T) {
	t.Run("black_occluded_capture_hides_and_recovers", func(t *testing.T) {
		h := newR352SessionHarness(t, true, true)
		defer h.mgr.Stop("test-done")

		s := h.session()
		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
		waitSpellTimerCondition(t, 3*time.Second, "initial 4 overlays visible", func() bool {
			return h.allEquipOverlaysVisible()
		})
		waitSpellTimerCondition(t, 2*time.Second, "initial verify settled", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.equip.rowVerifyInFlight
		})

		s.mu.Lock()
		origEnemyRows := s.layout.rows
		panel := s.layout.panel
		enemyLeft := s.layout.left
		s.mu.Unlock()

		// 准备换位后的真实板图（恢复后使用）。
		swappedView := buildR352SyntheticBoardView(
			h.clientW, h.clientH, panel, enemyLeft,
			[]int{3, 1, 2, 4, 0},
			[]int{3, 1, 0, 4, 2},
			h.enemyFaceViews, h.allyFaceViews,
			h.enemyIconViews, h.allyIconViews,
		)
		h.capr.SetFullView(swappedView)

		var blackEnemy atomic.Bool
		var blackAlly atomic.Bool
		blackEnemy.Store(true)
		blackAlly.Store(true)
		var enemyCaptures, allyCaptures atomic.Int32

		hooked := &r352HookedCapturer{
			r352DualSideCapturer: h.capr,
			onCapture: func(rect image.Rectangle) (bool, MayhemPixelView, MayhemWindowRect, bool) {
				if rect.Dx() >= h.clientW/2 {
					return false, MayhemPixelView{}, MayhemWindowRect{}, false
				}
				isLeft := (rect.Min.X+rect.Max.X)/2 < int(panel.cx)
				isEnemy := isLeft == enemyLeft
				if isEnemy {
					enemyCaptures.Add(1)
					if blackEnemy.Load() {
						return true, makeR352BlackView(rect), h.capr.winInfo.ClientRect, true
					}
				} else {
					allyCaptures.Add(1)
					if blackAlly.Load() {
						return true, makeR352BlackView(rect), h.capr.winInfo.ClientRect, true
					}
				}
				return false, MayhemPixelView{}, MayhemWindowRect{}, false
			},
		}

		s.mu.Lock()
		s.capturer = hooked
		s.invalidateEquipmentBindingsLocked(false)
		seq := s.tabSeq
		s.mu.Unlock()

		// 第 1 拍：双侧均返回 ok=true 的非空全黑截图。
		s.onEquipmentMaintenanceTick(seq)
		waitSpellTimerCondition(t, 2*time.Second, "black capture verify finished", func() bool {
			return enemyCaptures.Load() >= 1 && allyCaptures.Load() >= 1 && func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return !s.equip.rowVerifyInFlight
			}()
		})

		s.mu.Lock()
		rowsAfterBlack := s.layout.rows
		needAllyAfterBlack := s.equip.allyRowsNeedVerify
		needEnemyAfterBlack := s.equip.enemyRowsNeedVerify
		inBlack, okBlack := s.buildEquipmentRenderInputLocked()
		s.mu.Unlock()

		if rowsAfterBlack != origEnemyRows {
			t.Fatalf("non-empty black capture corrupted timer card rows: got %v want %v", rowsAfterBlack, origEnemyRows)
		}
		if !needAllyAfterBlack || !needEnemyAfterBlack {
			t.Fatalf("black capture must keep NeedVerify=true for both sides: ally=%v enemy=%v", needAllyAfterBlack, needEnemyAfterBlack)
		}
		if !okBlack || !inBlack.Left.Total.Valid || !inBlack.Right.Total.Valid {
			t.Fatalf("team totals must remain visible during occlusion: ok=%v leftTotal=%+v rightTotal=%+v", okBlack, inBlack.Left.Total, inBlack.Right.Total)
		}
		for r := 0; r < 5; r++ {
			if inBlack.Left.Rows[r].Valid || inBlack.Right.Rows[r].Valid {
				t.Fatalf("black capture must hide untrusted personal row %d: left=%+v right=%+v", r, inBlack.Left.Rows[r], inBlack.Right.Rows[r])
			}
		}

		// 第 2 拍：先恢复己方画面，敌方仍全黑 -> 己方恢复，敌方继续隐藏且不破坏计时绑定。
		blackAlly.Store(false)
		s.onEquipmentMaintenanceTick(seq)
		waitSpellTimerCondition(t, 2*time.Second, "ally recovered while enemy still black", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.equip.rowVerifyInFlight && !s.equip.allyRowsNeedVerify && s.equip.allyRowsValid
		})
		allyCapAfterRecover := allyCaptures.Load()

		// 第 3 拍：恢复敌方画面 -> 只补抓敌方（不重抓已成功的己方），敌方换位生效。
		blackEnemy.Store(false)
		s.onEquipmentMaintenanceTick(seq)
		waitSpellTimerCondition(t, 2*time.Second, "enemy recovered after occlusion", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.equip.rowVerifyInFlight && !s.equip.enemyRowsNeedVerify && s.equip.enemyRowsTrusted
		})
		if allyCaptures.Load() != allyCapAfterRecover {
			t.Fatalf("recovered ally side must not be recaptured: before=%d after=%d", allyCapAfterRecover, allyCaptures.Load())
		}
		s.mu.Lock()
		inRec, okRec := s.buildEquipmentRenderInputLocked()
		s.mu.Unlock()
		if !okRec || !inRec.Left.Rows[0].Valid || inRec.Left.Rows[0].Gold != 1100 || !inRec.Right.Rows[0].Valid || inRec.Right.Rows[0].Gold != 1100 {
			t.Fatalf("expected swapped LeeSin/Vi (1100) after occlusion recovery, got left0=%+v right0=%+v", inRec.Left.Rows[0], inRec.Right.Rows[0])
		}
	})

	t.Run("enemy_swap_occluded_changed_face_preserves_timer_binding", func(t *testing.T) {
		h := newR352SessionHarness(t, true, true)
		defer h.mgr.Stop("test-done")

		s := h.session()
		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
		waitSpellTimerCondition(t, 3*time.Second, "initial overlays visible", func() bool {
			return h.allEquipOverlaysVisible()
		})
		waitSpellTimerCondition(t, 2*time.Second, "initial verify settled", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.equip.rowVerifyInFlight
		})

		s.mu.Lock()
		origEnemyRows := s.layout.rows
		panel := s.layout.panel
		enemyLeft := s.layout.left
		s.mu.Unlock()

		// 构造敌方行 0/1 互换图，并将变化行 0 的头像区域涂黑（技能图标保留，模拟提示框遮挡头像导致 face < 0.60）。
		occludedSwap := buildR352SyntheticBoardView(
			h.clientW, h.clientH, panel, enemyLeft,
			[]int{3, 1, 2, 4, 0},
			[]int{1, 3, 0, 4, 2},
			h.enemyFaceViews, h.allyFaceViews,
			h.enemyIconViews, h.allyIconViews,
		)
		faceHalf := spellTimerFaceSize * panel.s / 2
		fx := panel.cx + spellTimerFaceLeftX*panel.s
		fy := panel.line + spellTimerFaceY*panel.s
		fRect := image.Rect(
			int(math.Floor(fx-faceHalf))-2,
			int(math.Floor(fy-faceHalf))-2,
			int(math.Ceil(fx+faceHalf))+2,
			int(math.Ceil(fy+faceHalf))+2,
		).Intersect(occludedSwap.Bounds)
		for y := fRect.Min.Y; y < fRect.Max.Y; y++ {
			for x := fRect.Min.X; x < fRect.Max.X; x++ {
				off := y*occludedSwap.Stride + x*4
				occludedSwap.Pix[off+0] = 0
				occludedSwap.Pix[off+1] = 0
				occludedSwap.Pix[off+2] = 0
			}
		}
		h.capr.SetFullView(occludedSwap)

		s.mu.Lock()
		s.invalidateEquipmentBindingsLocked(false)
		seq := s.tabSeq
		gen := s.equip.gen
		s.mu.Unlock()

		s.verifyEquipmentRowsIfNeeded(seq, gen)

		s.mu.Lock()
		rowsAfterOccluded := s.layout.rows
		trusted := s.equip.enemyRowsTrusted
		needEnemy := s.equip.enemyRowsNeedVerify
		s.mu.Unlock()
		if rowsAfterOccluded != origEnemyRows {
			t.Fatalf("occluded changed enemy face must not overwrite timer binding: got %v want %v", rowsAfterOccluded, origEnemyRows)
		}
		if trusted || !needEnemy {
			t.Fatalf("occluded changed enemy face must hide enemy gold and keep retry: trusted=%v needEnemy=%v", trusted, needEnemy)
		}

		// 清除头像遮挡后重验，应按新行序更新并恢复可信。
		cleanSwap := buildR352SyntheticBoardView(
			h.clientW, h.clientH, panel, enemyLeft,
			[]int{3, 1, 2, 4, 0},
			[]int{1, 3, 0, 4, 2},
			h.enemyFaceViews, h.allyFaceViews,
			h.enemyIconViews, h.allyIconViews,
		)
		h.capr.SetFullView(cleanSwap)
		s.verifyEquipmentRowsIfNeeded(seq, gen)
		s.mu.Lock()
		trustedAfter := s.equip.enemyRowsTrusted
		needAfter := s.equip.enemyRowsNeedVerify
		newRow0 := s.layout.rows[0]
		s.mu.Unlock()
		if !trustedAfter || needAfter || newRow0 != 3 {
			t.Fatalf("expected clean enemy swap to succeed: trusted=%v need=%v row0=%d", trustedAfter, needAfter, newRow0)
		}
	})

	t.Run("initial_reused_view_does_not_unconditionally_trust_enemy", func(t *testing.T) {
		h := newR352SessionHarness(t, true, true)
		defer h.mgr.Stop("test-done")

		s := h.session()
		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
		waitSpellTimerCondition(t, 3*time.Second, "calibrated", func() bool {
			return h.allEquipOverlaysVisible()
		})

		s.mu.Lock()
		layout := s.layout
		// 模拟首次定位视图仅认出部分敌方行（存在未知行 -1）。
		layout.rows[2] = -1
		s.layout.rows = layout.rows
		s.equip.enemyRowsTrusted = false
		s.equip.enemyRowsNeedVerify = false
		s.mu.Unlock()

		s.matchAllyRowsFromView(h.capr.fullView, layout)

		s.mu.Lock()
		trusted := s.equip.enemyRowsTrusted
		needEnemy := s.equip.enemyRowsNeedVerify
		s.mu.Unlock()
		if trusted || !needEnemy {
			t.Fatalf("incomplete enemy rows in reused view must not be unconditionally trusted: trusted=%v needEnemy=%v", trusted, needEnemy)
		}
	})

	t.Run("swap_invalidation_blocks_old_rows_and_late_verify", func(t *testing.T) {
		// 手动触发下一次维护，避免周期校验在检查旧结果前恢复新绑定。
		h := newR352SessionHarnessWithRedraw(t, true, true, 1920, 1080, time.Hour)
		defer h.mgr.Stop("test-done")

		s := h.session()
		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
		waitSpellTimerCondition(t, 3*time.Second, "initial overlays visible", func() bool {
			return h.allEquipOverlaysVisible()
		})
		waitSpellTimerCondition(t, 2*time.Second, "initial verify settled", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.equip.rowVerifyInFlight
		})

		s.mu.Lock()
		panel := s.layout.panel
		enemyLeft := s.layout.left
		preSwapView := h.capr.fullView
		s.mu.Unlock()

		// 启动一个在换位前发起的行校验，让它拿到换位前旧图后阻塞，等待换位后再迟到返回。
		oldVerifyEntered := make(chan struct{})
		oldVerifyRelease := make(chan struct{})
		var oldCapturedOnce sync.Once
		hooked := &r352HookedCapturer{
			r352DualSideCapturer: h.capr,
			onCapture: func(rect image.Rectangle) (bool, MayhemPixelView, MayhemWindowRect, bool) {
				if rect.Dx() >= h.clientW/2 {
					return false, MayhemPixelView{}, MayhemWindowRect{}, false
				}
				blocked := false
				oldCapturedOnce.Do(func() {
					blocked = true
					close(oldVerifyEntered)
				})
				if blocked {
					<-oldVerifyRelease
					// 返回换位前的旧视图（模拟旧请求迟到）。
					sub := rect.Intersect(preSwapView.Bounds)
					w, hh := sub.Dx(), sub.Dy()
					buf := make([]byte, w*hh*4)
					for y := 0; y < hh; y++ {
						srcOff := (sub.Min.Y+y)*preSwapView.Stride + sub.Min.X*4
						copy(buf[y*w*4:(y+1)*w*4], preSwapView.Pix[srcOff:srcOff+w*4])
					}
					return true, MayhemPixelView{Pix: buf, Stride: w * 4, Format: preSwapView.Format, Bounds: sub}, h.capr.winInfo.ClientRect, true
				}
				return false, MayhemPixelView{}, MayhemWindowRect{}, false
			},
		}

		s.mu.Lock()
		s.capturer = hooked
		s.equip.allyRowsNeedVerify = true
		seq := s.tabSeq
		gen := s.equip.gen
		s.mu.Unlock()

		s.startEquipmentRowVerify(seq, gen)
		select {
		case <-oldVerifyEntered:
		case <-time.After(2 * time.Second):
			t.Fatalf("pre-swap row verify did not enter capture")
		}

		// 换位发生：调用 invalidateEquipmentBindingsLocked(false)，同时更新金币与换位后板图。
		swappedView := buildR352SyntheticBoardView(
			h.clientW, h.clientH, panel, enemyLeft,
			[]int{3, 1, 2, 4, 0},
			[]int{3, 1, 0, 4, 2},
			h.enemyFaceViews, h.allyFaceViews,
			h.enemyIconViews, h.allyIconViews,
		)
		h.capr.SetFullView(swappedView)

		updatedPlayers := append([]spellTimerLivePlayer(nil), h.defaultPlayers...)
		for i := range updatedPlayers {
			if updatedPlayers[i].ChampionKey == "Darius" {
				updatedPlayers[i].ItemSlots = makeR352LiveItems(3078, 3089) // 6933
			}
		}
		h.live.SetPlayers(updatedPlayers)

		s.mu.Lock()
		s.invalidateEquipmentBindingsLocked(false)
		s.equip.snapshot = buildSpellTimerEquipmentSnapshot(updatedPlayers, s.hasteCatalog)
		s.equip.hasSnapshot = true
		// 1. 重验完成前，绝不能用旧行绘制新金额，但总额保持显示。
		inPending, okPending := s.buildEquipmentRenderInputLocked()
		s.mu.Unlock()
		if !okPending || !inPending.Left.Total.Valid || !inPending.Right.Total.Valid {
			close(oldVerifyRelease)
			t.Fatalf("totals must stay valid while row re-verify is pending")
		}
		for r := 0; r < 5; r++ {
			if inPending.Left.Rows[r].Valid || inPending.Right.Rows[r].Valid {
				close(oldVerifyRelease)
				t.Fatalf("before re-verify completes, row %d must be hidden instead of drawing new gold on old rows: left=%+v right=%+v",
					r, inPending.Left.Rows[r], inPending.Right.Rows[r])
			}
		}

		// 2. 放行换位前发起的迟到校验：其旧结果必须因 bindingGen 失效而被丢弃，不得恢复旧绑定。
		close(oldVerifyRelease)
		s.equipWG.Wait()

		s.mu.Lock()
		stillUntrusted := !s.equip.allyRowsValid && !s.equip.enemyRowsTrusted && s.equip.allyRowsNeedVerify && s.equip.enemyRowsNeedVerify
		s.mu.Unlock()
		if !stillUntrusted {
			t.Fatalf("late pre-swap verify must not overwrite post-invalidation state")
		}

		// 3. 新一轮重验完成后，按换位后的真实行序展示新金额（敌方行 1 为 Darius 6933，行 0 为 LeeSin 1100）。
		s.onEquipmentMaintenanceTick(seq)
		waitSpellTimerCondition(t, 2*time.Second, "post-swap verify completed", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.equip.rowVerifyInFlight && s.equip.allyRowsValid && s.equip.enemyRowsTrusted
		})
		s.mu.Lock()
		inFinal, okFinal := s.buildEquipmentRenderInputLocked()
		s.mu.Unlock()
		if !okFinal || !inFinal.Left.Rows[0].Valid || inFinal.Left.Rows[0].Gold != 1100 || !inFinal.Left.Rows[1].Valid || inFinal.Left.Rows[1].Gold != 6933 {
			t.Fatalf("unexpected post-swap enemy gold: row0=%+v row1=%+v", inFinal.Left.Rows[0], inFinal.Left.Rows[1])
		}
	})

	t.Run("permanently_missing_templates_no_busy_capture", func(t *testing.T) {
		h := newR352SessionHarness(t, true, true)
		defer h.mgr.Stop("test-done")

		s := h.session()
		h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
		waitSpellTimerCondition(t, 3*time.Second, "calibrated", func() bool {
			return h.allEquipOverlaysVisible()
		})
		waitSpellTimerCondition(t, 2*time.Second, "initial verify settled", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.equip.rowVerifyInFlight
		})

		// 模拟双侧永久无可用模板（头像与技能图标均缺失）。
		s.mu.Lock()
		s.equip.allyTemplates = make([]spellTimerEnemy, len(s.equip.allies))
		s.equip.allyAssetsLoaded = true
		s.enemyTemplates = make([]spellTimerEnemy, len(s.enemies))
		s.invalidateEquipmentBindingsLocked(true)
		stripsBefore := s.equip.stripCaptures
		seq := s.tabSeq
		s.mu.Unlock()

		for i := 0; i < 4; i++ {
			s.onEquipmentMaintenanceTick(seq)
			waitSpellTimerCondition(t, 2*time.Second, "tick settled", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return !s.equip.rowVerifyInFlight
			})
		}

		s.mu.Lock()
		stripsAfter := s.equip.stripCaptures
		needAlly := s.equip.allyRowsNeedVerify
		needEnemy := s.equip.enemyRowsNeedVerify
		s.mu.Unlock()
		if stripsAfter != stripsBefore {
			t.Fatalf("permanently missing templates must not busy-capture strips: before=%d after=%d", stripsBefore, stripsAfter)
		}
		if needAlly || needEnemy {
			t.Fatalf("permanently missing templates should stop retrying: needAlly=%v needEnemy=%v", needAlly, needEnemy)
		}
	})
}

// TestR352EquipmentGenBumpResetsRowVerifyOnRebindNoSignalAndHelperDisconnect 验证问题 2：
// 窗口重绑（2165）、无信号重启（2224）、助手断开（2299）递增 equip.gen 时同步清 rowVerifyInFlight 并递增 rowVerifyToken；
// 旧捕获阻塞时新代可立即重验，且旧 worker 退出绝不会误清或覆盖新 worker 的锁。
func TestR352EquipmentGenBumpResetsRowVerifyOnRebindNoSignalAndHelperDisconnect(t *testing.T) {
	paths := []struct {
		name    string
		trigger func(t *testing.T, h *r352SessionHarness, s *spellTimerSession)
	}{
		{
			name: "window_rebind",
			trigger: func(t *testing.T, h *r352SessionHarness, s *spellTimerSession) {
				// 同步更新 capturer 的前台窗口句柄，并通过主事件循环 inputActionCh 走真实重绑路径。
				h.capr.mu.Lock()
				h.capr.winInfo.HWND = 0x3002
				h.capr.winInfo.PID = 9002
				targetRC := h.capr.winInfo.ClientRect
				h.capr.mu.Unlock()
				s.mu.Lock()
				s.lastWindowRebindAt = time.Time{}
				s.restartingInput = true
				s.mu.Unlock()
				s.inputActionCh <- spellTimerInputAction{
					kind: "rebind",
					target: spellTimerWindowInfo{
						Found:      true,
						HWND:       0x3002,
						PID:        9002,
						Foreground: true,
						ClientRect: targetRC,
					},
				}
				waitSpellTimerCondition(t, 2*time.Second, "window rebind completed", func() bool {
					s.mu.Lock()
					defer s.mu.Unlock()
					return s.windowRebinds >= 1 && !s.restartingInput
				})
			},
		},
		{
			name: "no_signal_restart",
			trigger: func(t *testing.T, h *r352SessionHarness, s *spellTimerSession) {
				s.mu.Lock()
				s.tabCount = 0
				s.noSignalRestarts = 0
				s.restartingInput = true
				s.mu.Unlock()
				s.inputActionCh <- spellTimerInputAction{kind: "no-signal"}
				waitSpellTimerCondition(t, 2*time.Second, "no-signal restart completed", func() bool {
					s.mu.Lock()
					defer s.mu.Unlock()
					return s.noSignalRestarts >= 1 && !s.restartingInput
				})
			},
		},
		{
			name: "helper_disconnected",
			trigger: func(t *testing.T, h *r352SessionHarness, s *spellTimerSession) {
				s.mu.Lock()
				s.deps.HelperRestartBackoffs = []time.Duration{time.Millisecond}
				s.mu.Unlock()
				// 关闭当前输入源触发主事件循环的真实助手断开重连路径。
				_ = h.inp.Close()
				waitSpellTimerCondition(t, 2*time.Second, "helper disconnect recovery completed", func() bool {
					s.mu.Lock()
					defer s.mu.Unlock()
					return s.helperRestarts >= 1 && s.input != nil
				})
			},
		},
	}

	for _, tc := range paths {
		t.Run(tc.name, func(t *testing.T) {
			h := newR352SessionHarness(t, true, false)
			defer h.mgr.Stop("test-done")

			s := h.session()
			h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
			waitSpellTimerCondition(t, 3*time.Second, "initial overlays visible", func() bool {
				return h.allEquipOverlaysVisible()
			})
			waitSpellTimerCondition(t, 2*time.Second, "initial verify settled", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return !s.equip.rowVerifyInFlight
			})

			oldEntered := make(chan struct{})
			oldRelease := make(chan struct{})
			newEntered := make(chan struct{})
			newRelease := make(chan struct{})
			var oldOnce, newOnce sync.Once
			var oldGenVal, newGenVal atomic.Uint64

			hooked := &r352HookedCapturer{
				r352DualSideCapturer: h.capr,
				onCapture: func(rect image.Rectangle) (bool, MayhemPixelView, MayhemWindowRect, bool) {
					// 仅拦截 5 行纵条截图（排除全屏图与极矮的缺口确认小图）。
					if rect.Dx() >= h.clientW/2 || rect.Dy() < h.clientH/4 {
						return false, MayhemPixelView{}, MayhemWindowRect{}, false
					}
					s.mu.Lock()
					curGen := s.equip.gen
					s.mu.Unlock()
					if curGen == oldGenVal.Load() {
						blocked := false
						oldOnce.Do(func() {
							blocked = true
							close(oldEntered)
						})
						if blocked {
							<-oldRelease
						}
						return true, MayhemPixelView{}, h.capr.winInfo.ClientRect, false
					}
					if ng := newGenVal.Load(); ng != 0 && curGen == ng {
						blocked := false
						newOnce.Do(func() {
							blocked = true
							close(newEntered)
						})
						if blocked {
							<-newRelease
						}
						return true, MayhemPixelView{}, h.capr.winInfo.ClientRect, false
					}
					return false, MayhemPixelView{}, MayhemWindowRect{}, false
				},
			}

			s.mu.Lock()
			// 重绑/重启/助手重连会关闭旧输入源，为新输入源提供全新未关闭实例，避免主循环因旧 channel 已关而反复触发重连。
			s.deps.StartInput = func(ctx context.Context, o spellInputOptions) (spellInputSource, error) {
				return newFakeSpellInputSource(), nil
			}
			s.capturer = hooked
			s.invalidateEquipmentBindingsLocked(false)
			seq1 := s.tabSeq
			gen1 := s.equip.gen
			token1 := s.equip.rowVerifyToken
			s.mu.Unlock()
			oldGenVal.Store(gen1)

			s.startEquipmentRowVerify(seq1, gen1)
			select {
			case <-oldEntered:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: old row verify worker did not enter capture", tc.name)
			}

			// 触发递增 gen 路径（旧捕获仍在阻塞中）。
			tc.trigger(t, h, s)

			s.mu.Lock()
			gen2 := s.equip.gen
			token2 := s.equip.rowVerifyToken
			inFlightAfterReset := s.equip.rowVerifyInFlight
			// 恢复 Tab 按住与校准态，使新代可以立即发起新一轮行校验。
			s.tabDown = true
			s.calibrated = true
			s.lastClientRect = h.capr.winInfo.ClientRect
			s.equip.allyRowsNeedVerify = true
			seq2 := s.tabSeq
			s.mu.Unlock()
			newGenVal.Store(gen2)

			if gen2 <= gen1 || token2 <= token1 || inFlightAfterReset {
				close(oldRelease)
				close(newRelease)
				t.Fatalf("%s: gen bump must reset rowVerifyInFlight and advance token: gen %d->%d token %d->%d inFlight=%v",
					tc.name, gen1, gen2, token1, token2, inFlightAfterReset)
			}

			// 在旧捕获仍阻塞期间启动新代行校验，必须能立即进入捕获。
			s.startEquipmentRowVerify(seq2, gen2)
			select {
			case <-newEntered:
			case <-time.After(2 * time.Second):
				close(oldRelease)
				close(newRelease)
				t.Fatalf("%s: new generation row verify was blocked by stale worker", tc.name)
			}

			// 放行旧 worker 退出：绝不能清除新 worker 的 rowVerifyInFlight。
			close(oldRelease)
			time.Sleep(50 * time.Millisecond)

			s.mu.Lock()
			stillInFlight := s.equip.rowVerifyInFlight
			s.mu.Unlock()
			close(newRelease)

			if !stillInFlight {
				t.Fatalf("%s: stale worker cleared new generation rowVerifyInFlight", tc.name)
			}
			waitSpellTimerCondition(t, 2*time.Second, "new worker exited cleanly", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return !s.equip.rowVerifyInFlight
			})
		})
	}
}

// TestR352SpellIconsCopyOnWriteConcurrentRace 验证问题 3：
// 1) s.spellIcons 写时复制并在锁内发布，旧快照保留不变；
// 2) 读路径（renderAndShowOverlay / 持有旧快照读取）与并发加载大招/己方新图标无 -race 竞态且保留全部并发加载结果；
// 3) 重复写入已有键不触发重复分配；
// 4) 旧代 ensureAllyTemplatesLoaded 迟到返回时绝不回灌模板或图标缓存。
func TestR352SpellIconsCopyOnWriteConcurrentRace(t *testing.T) {
	h := newR352SessionHarness(t, true, false)
	defer h.mgr.Stop("test-done")

	s := h.session()
	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 3*time.Second, "calibrated and visible", func() bool {
		return h.allEquipOverlaysVisible()
	})

	// 准备新图标：一个大招图标（ensureUltimateSpecLoaded）与两个仅己方携带的新召唤师技能图标（ensureAllyTemplatesLoaded）。
	ultIcon := makeSolidSpellIcon(color.RGBA{R: 210, G: 80, B: 220, A: 255}, 24)
	allyNewIcon1 := makeSolidSpellIcon(color.RGBA{R: 80, G: 210, B: 180, A: 255}, 24)
	allyNewIcon2 := makeSolidSpellIcon(color.RGBA{R: 240, G: 190, B: 70, A: 255}, 24)

	s.mu.Lock()
	// 预先记录旧快照引用及初始键集。
	oldSnap := s.spellIcons
	oldSnapLen := len(oldSnap)
	oldSnapPtr := reflect.ValueOf(oldSnap).Pointer()
	// 为大招与己方新图标配置并发加载器。
	origLoadSpellIcon := s.deps.LoadSpellIcon
	s.deps.LoadSpellIcon = func(key string) (*MayhemPixelView, bool) {
		switch key {
		case "SummonerBarrier":
			return allyNewIcon1, true
		case "SummonerBoost":
			return allyNewIcon2, true
		default:
			if origLoadSpellIcon != nil {
				return origLoadSpellIcon(key)
			}
			return nil, false
		}
	}
	s.deps.LoadUltimateSpec = func(ctx context.Context, champID int64) (spellTimerUltimateSpec, bool) {
		return spellTimerUltimateSpec{
			ChampionID: champID,
			Cooldowns:  [3]float64{100, 80, 60},
			IconPath:   "/fake/ult.png",
		}, true
	}
	s.deps.LoadUltimateIcon = func(ctx context.Context, spec spellTimerUltimateSpec) (*MayhemPixelView, bool) {
		return ultIcon, true
	}
	// 让己方前两位携带尚未缓存的新技能图标，并重置 allyAssetsLoaded 以触发重新加载。
	if len(s.equip.allies) >= 2 {
		s.equip.allies[0].RawSpells[1] = "SummonerBarrier"
		s.equip.allies[1].RawSpells[1] = "SummonerBoost"
	}
	s.equip.allyAssetsLoaded = false
	// 加一张敌方计时卡以便 renderAndShowOverlay 真实读取 s.spellIcons 渲染。
	qpc, _ := h.clk.QPC()
	s.applyGameTimeCalibrationLocked(600, qpc)
	s.tracker.Record(s.layout.rows[0], "SummonerFlash", 600, 600, qpc)
	s.mu.Unlock()

	// 并发：读旧快照 + 持续渲染 + 加载大招图标 + 加载己方新图标。
	var wg sync.WaitGroup
	stopReaders := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopReaders:
				return
			default:
				// 模拟渲染路径在锁外遍历/读取旧快照（若原地写 oldSnap，-race 或 runtime fatal 会立刻暴露）。
				for k, v := range oldSnap {
					_ = k
					_ = v
				}
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopReaders:
				return
			default:
				s.renderAndShowOverlay()
			}
		}
	}()

	var writersWG sync.WaitGroup
	writersWG.Add(2)
	go func() {
		defer writersWG.Done()
		s.ensureEnemyUltimateSpec(0, 99901)
	}()
	go func() {
		defer writersWG.Done()
		s.ensureAllyTemplatesLoaded()
	}()
	writersWG.Wait()
	close(stopReaders)
	wg.Wait()

	// 1. 旧快照必须完全未被原地修改。
	ultKey := spellTimerUltimateIconKey(99901)
	if len(oldSnap) != oldSnapLen {
		t.Fatalf("old spellIcons snapshot was mutated in place: len %d -> %d", oldSnapLen, len(oldSnap))
	}
	if _, leaked := oldSnap[ultKey]; leaked {
		t.Fatalf("old snapshot unexpectedly contains newly loaded ult icon %s", ultKey)
	}
	if _, leaked := oldSnap["SummonerBarrier"]; leaked {
		t.Fatalf("old snapshot unexpectedly contains newly loaded ally icon SummonerBarrier")
	}

	// 2. 新发布的 s.spellIcons 必须保留所有原键及两个并发写入的新图标，且指向新 map。
	s.mu.Lock()
	curSnap := s.spellIcons
	curSnapPtr := reflect.ValueOf(curSnap).Pointer()
	// 3. 重复写入已存在的键/值必须零分配（map 指针保持不变）。
	s.setSpellIconLocked(ultKey, ultIcon)
	s.mergeSpellIconsIfAbsentLocked(map[string]*MayhemPixelView{
		"SummonerBarrier": allyNewIcon1,
		"SummonerBoost":   allyNewIcon2,
	})
	afterNoopPtr := reflect.ValueOf(s.spellIcons).Pointer()
	s.mu.Unlock()

	if curSnapPtr == oldSnapPtr {
		t.Fatalf("expected copy-on-write to publish a new map instance")
	}
	if curSnap[ultKey] != ultIcon || curSnap["SummonerBarrier"] != allyNewIcon1 || curSnap["SummonerBoost"] != allyNewIcon2 {
		t.Fatalf("concurrently loaded icons lost in published map: ult=%v barrier=%v boost=%v",
			curSnap[ultKey] == ultIcon, curSnap["SummonerBarrier"] == allyNewIcon1, curSnap["SummonerBoost"] == allyNewIcon2)
	}
	if afterNoopPtr != curSnapPtr {
		t.Fatalf("no-op icon updates must not reallocate spellIcons map")
	}

	// 4. 旧代 ensureAllyTemplatesLoaded 在代次递增后迟到返回，绝不能回灌模板或新图标。
	staleIcon := makeSolidSpellIcon(color.RGBA{R: 120, G: 120, B: 250, A: 255}, 24)
	staleEntered := make(chan struct{})
	staleRelease := make(chan struct{})
	var staleOnce sync.Once

	s.mu.Lock()
	s.equip.allyAssetsLoaded = false
	s.equip.allyTemplates = nil
	if len(s.equip.allies) >= 1 {
		s.equip.allies[0].RawSpells[1] = "SummonerExhaust"
	}
	s.deps.LoadSpellIcon = func(key string) (*MayhemPixelView, bool) {
		if key == "SummonerExhaust" {
			staleOnce.Do(func() { close(staleEntered) })
			<-staleRelease
			return staleIcon, true
		}
		if origLoadSpellIcon != nil {
			return origLoadSpellIcon(key)
		}
		return nil, false
	}
	s.mu.Unlock()

	staleDone := make(chan struct{})
	go func() {
		defer close(staleDone)
		s.ensureAllyTemplatesLoaded()
	}()
	select {
	case <-staleEntered:
	case <-time.After(2 * time.Second):
		t.Fatalf("stale ally template loader did not start")
	}

	// 递增代次使该次加载过期。
	s.mu.Lock()
	s.equip.gen++
	s.mu.Unlock()
	close(staleRelease)
	<-staleDone

	s.mu.Lock()
	loadedAfterStale := s.equip.allyAssetsLoaded
	_, hasStaleIcon := s.spellIcons["SummonerExhaust"]
	s.mu.Unlock()
	if loadedAfterStale || hasStaleIcon {
		t.Fatalf("stale-generation ensureAllyTemplatesLoaded wrote back state: allyAssetsLoaded=%v hasStaleIcon=%v",
			loadedAfterStale, hasStaleIcon)
	}
}
