package main

import (
	"context"
	"errors"
	"image"
	"net/http"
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
		waitSpellTimerCondition(t, 3*time.Second, "equipment overlays visible", func() bool {
			if h.overlayCount() < 3 {
				return false
			}
			v1, _, _, _, _, _, _ := h.overlayAt(1).State()
			v2, _, _, _, _, _, _ := h.overlayAt(2).State()
			return v1 && v2
		})

		// 递增代次并隐藏装备浮层后，传入 expectGen=0 的迟到渲染绝不能绕过代次检查复活窗口。
		s.mu.Lock()
		seq := s.tabSeq
		s.equip.gen++
		s.mu.Unlock()
		s.hideEquipmentOverlays()

		s.renderAndShowEquipmentOverlays(seq, 0)
		v1, _, _, _, _, _, _ := h.overlayAt(1).State()
		v2, _, _, _, _, _, _ := h.overlayAt(2).State()
		if v1 || v2 {
			t.Fatalf("gen=0 bypassed stale generation guard and revived overlays: left=%v right=%v", v1, v2)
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
		revived := s.equip.left.visible || s.equip.right.visible || s.equip.left.overlay != nil || s.equip.right.overlay != nil || s.equip.hasSnapshot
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
	waitSpellTimerCondition(t, 3*time.Second, "equipment overlays visible", func() bool {
		if h.overlayCount() < 3 {
			return false
		}
		v1, _, _, _, _, _, _ := h.overlayAt(1).State()
		v2, _, _, _, _, _, _ := h.overlayAt(2).State()
		return v1 && v2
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
	v1, _, _, _, _, _, _ := h.overlayAt(1).State()
	v2, _, _, _, _, _, _ := h.overlayAt(2).State()
	if v1 || v2 {
		unblockFetch()
		close(verifyRelease)
		t.Fatalf("focus loss must hide equipment overlays immediately: left=%v right=%v", v1, v2)
	}

	// 放行阻塞的 I/O 和行校验返回：绝不得复活浮层。
	unblockFetch()
	close(verifyRelease)
	waitSpellTimerCondition(t, 2*time.Second, "in-flight workers settled", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.equip.fetchInFlight && !s.equip.rowVerifyInFlight
	})

	v1, _, _, _, _, _, _ = h.overlayAt(1).State()
	v2, _, _, _, _, _, _ = h.overlayAt(2).State()
	if v1 || v2 {
		t.Fatalf("stale blocked I/O or row verify revived overlays after focus loss: left=%v right=%v", v1, v2)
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
	v1, _, _, _, _, _, _ = h.overlayAt(1).State()
	v2, _, _, _, _, _, _ = h.overlayAt(2).State()
	if v1 || v2 {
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
	v1, _, _, _, _, _, _ = h.overlayAt(1).State()
	v2, _, _, _, _, _, _ = h.overlayAt(2).State()
	if v1 || v2 {
		t.Fatalf("returning to foreground without fresh Tab press must not revive overlays: left=%v right=%v", v1, v2)
	}

	// 用户重新按下 Tab：应立即恢复显示并允许后续刷新。
	focusLostFlag.Store(false)
	h.clk.Advance(1500 * time.Millisecond)
	h.inp.Send(spellInputEvent{Kind: "tab", Down: true})
	waitSpellTimerCondition(t, 3*time.Second, "fresh Tab press restores equipment overlays", func() bool {
		lv, _, _, _, _, _, _ := h.overlayAt(1).State()
		rv, _, _, _, _, _, _ := h.overlayAt(2).State()
		return lv && rv && h.live.PlayerCalls() > callsAtLoss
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
