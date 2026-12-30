package main

import (
	"context"
	"image"
	"math"
	"strings"
	"time"
)

const (
	// spellTimerEquipRefreshInterval 控制装备价值本机 playerlist 节流、缓存复用与长按刷新间隔（目标每秒最多一次）。
	spellTimerEquipRefreshInterval = 1 * time.Second
)

var spellTimerEquipUnknownRows = [5]int{-1, -1, -1, -1, -1}

// spellTimerEquipmentSideOverlayState 保存单侧（物理左或右）独立原生穿透窗的运行时状态。
type spellTimerEquipmentSideOverlayState struct {
	overlay    spellTimerOverlay
	visible    bool
	lastFrame  *spellTimerOverlayFrame
	lastOrigin image.Point
	lastPanel  spellTimerPanel
	lastPos    image.Point
}

// spellTimerEquipmentRuntime 隔离会话内 Tab 装备价值子系统的全部运行时状态。
// 锁顺序规范：涉及原生穿透窗时严格遵守 overlayMu -> mu，绝不在持锁时等待网络或执行图像运算。
type spellTimerEquipmentRuntime struct {
	enabled               bool
	closed                bool   // 会话 cleanup 单向关停位：置位后禁止设置重启、旧校验回写与窗口复活
	focusLostHold         bool   // 失焦失效本次按住（含丢 Tab-up）：回前台需新按 Tab 才恢复
	gen                   uint64 // 关闭、换局、失焦、切源或重校准时递增，丢弃一切迟到异步结果（从 1 起步）
	fetchInFlight         bool
	fetchToken            uint64
	fetchCancel           context.CancelFunc
	lastFetchAt           time.Time
	hasSnapshot           bool
	snapshot              spellTimerEquipmentSnapshot
	allies                []spellTimerLivePlayer
	allyTemplates         []spellTimerEnemy
	allyAssetsLoaded      bool
	allyRows              [5]int
	allyRowsValid         bool
	allyRowsNeedVerify    bool // 己方侧需要补验行绑定
	enemyRowsNeedVerify   bool // 敌方侧需要补验行绑定
	enemyRowsTrusted      bool // 敌方行绑定对装备展示是否可信（失败仅隐藏装备敌方行，不破坏计时卡绑定）
	rowVerifyInFlight     bool
	rowVerifyToken        uint64
	lastTimerWidthU       float64
	hasRenderedTimerWidth bool
	renderer              *spellTimerEquipmentRenderer
	left                  spellTimerEquipmentSideOverlayState
	right                 spellTimerEquipmentSideOverlayState

	// 运行统计（用于回归测试与性能基准核验）
	fetchCount       int
	renderCount      int
	showCount        int
	moveCount        int
	staticReuseCount int
	stripCaptures    int
}

func newSpellTimerEquipmentRuntime(enabled bool) spellTimerEquipmentRuntime {
	return spellTimerEquipmentRuntime{
		enabled:          enabled,
		gen:              1,
		allyRows:         spellTimerEquipUnknownRows,
		enemyRowsTrusted: true,
	}
}

// IsEquipmentEnabled 返回当前 Tab 装备价值开关状态。
func (m *spellTimerManager) IsEquipmentEnabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.equipmentEnabled
}

// SetEquipmentFlag 更新管理器内的装备价值开关状态，并同步通知活动会话（不在 manager.mu 内调用会话方法）。
func (m *spellTimerManager) SetEquipmentFlag(enabled bool) {
	m.mu.Lock()
	m.equipmentEnabled = enabled
	active := m.active
	m.mu.Unlock()
	if active != nil {
		active.setEquipmentEnabled(enabled)
	}
}

// selectSpellTimerAllies 按实际阵营（ORDER/CHAOS）筛选己方成员，绝不依赖接口数组顺序。
func selectSpellTimerAllies(players []spellTimerLivePlayer, selfTeam string) []spellTimerLivePlayer {
	wantTeam := normalizeSpellTimerEquipmentTeam(selfTeam)
	if wantTeam == "" {
		return nil
	}
	var allies []spellTimerLivePlayer
	for _, p := range players {
		if normalizeSpellTimerEquipmentTeam(p.Team) == wantTeam {
			allies = append(allies, p)
		}
	}
	return allies
}

func spellTimerOppositeTeam(team string) string {
	switch normalizeSpellTimerEquipmentTeam(team) {
	case "ORDER":
		return "CHAOS"
	case "CHAOS":
		return "ORDER"
	default:
		return ""
	}
}

func spellTimerEquipTeamColor(team string) spellTimerEquipmentTeam {
	switch normalizeSpellTimerEquipmentTeam(team) {
	case "ORDER":
		return spellTimerEquipmentTeamBlue
	case "CHAOS":
		return spellTimerEquipmentTeamRed
	default:
		return spellTimerEquipmentTeamUnknown
	}
}

func (s *spellTimerSession) isEquipmentEnabled() bool {
	s.mu.Lock()
	enabled := s.equip.enabled
	s.mu.Unlock()
	return enabled
}

func (s *spellTimerSession) hasEquipmentOverlayVisibleLocked() bool {
	return s.equip.left.visible || s.equip.right.visible
}

func (s *spellTimerSession) cancelEquipFetchLocked() {
	if s.equip.fetchCancel != nil {
		s.equip.fetchCancel()
		s.equip.fetchCancel = nil
	}
	s.equip.fetchInFlight = false
	s.equip.fetchToken++
}

func (s *spellTimerSession) invalidateEquipmentBindingsLocked(clearAllyRows bool) {
	if clearAllyRows {
		s.equip.allyRows = spellTimerEquipUnknownRows
		s.equip.allyRowsValid = false
	}
	s.equip.allyRowsNeedVerify = true
	s.equip.enemyRowsNeedVerify = true
}

// setEquipmentEnabled 动态响应设置页装备价值开关变化：
// 关闭时立刻取消在途请求、隐藏并释放独立穿透窗与缓存；开启且当前按住 Tab 时按需触发刷新。
// 会话进入 cleanup 关停态（equip.closed）后严禁重新启动。
func (s *spellTimerSession) setEquipmentEnabled(enabled bool) {
	s.mu.Lock()
	if s.equip.closed || s.equip.enabled == enabled {
		s.mu.Unlock()
		return
	}
	s.equip.enabled = enabled
	s.equip.gen++
	if !enabled {
		s.cancelEquipFetchLocked()
		s.equip.rowVerifyInFlight = false
		s.equip.rowVerifyToken++
		s.equip.hasSnapshot = false
		s.equip.snapshot = spellTimerEquipmentSnapshot{}
		s.equip.allyRows = spellTimerEquipUnknownRows
		s.equip.allyRowsValid = false
		s.equip.allyRowsNeedVerify = false
		s.equip.enemyRowsNeedVerify = false
		s.equip.enemyRowsTrusted = true
		s.equip.lastTimerWidthU = 0
		s.equip.hasRenderedTimerWidth = false
		s.mu.Unlock()
		s.releaseEquipmentResources()
		return
	}
	shouldStart := s.tabDown && !s.equip.focusLostHold && s.calibrated && s.ctx.Err() == nil && !s.equip.closed
	seq := s.tabSeq
	s.mu.Unlock()

	if shouldStart {
		s.onEquipmentTabDown(seq)
	}
}

// hideEquipmentOverlays 仅隐藏左右装备价值穿透窗并取消在途装备请求，不影响计时卡窗口。
// 严格遵守 overlayMu -> mu 锁顺序。
func (s *spellTimerSession) hideEquipmentOverlays() {
	s.overlayMu.Lock()
	s.mu.Lock()
	s.cancelEquipFetchLocked()
	var leftOv, rightOv spellTimerOverlay
	if s.equip.left.visible {
		s.equip.left.visible = false
		leftOv = s.equip.left.overlay
	}
	if s.equip.right.visible {
		s.equip.right.visible = false
		rightOv = s.equip.right.overlay
	}
	if !s.overlayVisible {
		s.stopPanelTrackingLocked()
	}
	s.mu.Unlock()

	if leftOv != nil {
		leftOv.Hide()
	}
	if rightOv != nil {
		rightOv.Hide()
	}
	s.overlayMu.Unlock()
}

// releaseEquipmentResources 关闭装备价值或会话退出时彻底释放原生窗口、渲染器、位图与模板引用。
// 严格遵守 overlayMu -> mu 锁顺序。
func (s *spellTimerSession) releaseEquipmentResources() {
	s.overlayMu.Lock()
	s.mu.Lock()
	s.cancelEquipFetchLocked()
	leftOv := s.equip.left.overlay
	rightOv := s.equip.right.overlay
	rend := s.equip.renderer
	s.equip.left = spellTimerEquipmentSideOverlayState{}
	s.equip.right = spellTimerEquipmentSideOverlayState{}
	s.equip.renderer = nil
	s.equip.hasSnapshot = false
	s.equip.snapshot = spellTimerEquipmentSnapshot{}
	s.equip.allyTemplates = nil
	s.equip.allyAssetsLoaded = false
	s.equip.allyRows = spellTimerEquipUnknownRows
	s.equip.allyRowsValid = false
	s.equip.allyRowsNeedVerify = false
	s.equip.enemyRowsNeedVerify = false
	s.equip.enemyRowsTrusted = true
	s.equip.rowVerifyInFlight = false
	s.equip.rowVerifyToken++
	s.equip.lastTimerWidthU = 0
	s.equip.hasRenderedTimerWidth = false
	if !s.overlayVisible {
		s.stopPanelTrackingLocked()
	}
	s.mu.Unlock()

	if leftOv != nil {
		leftOv.Hide()
		leftOv.Close()
	}
	if rightOv != nil {
		rightOv.Hide()
		rightOv.Close()
	}
	if rend != nil {
		rend.Reset()
	}
	s.overlayMu.Unlock()
}

// ensureAllyTemplatesLoaded 仅在装备价值开启时按需从本机加载己方头像与技能模板；未开启或已关停绝不加载。
func (s *spellTimerSession) ensureAllyTemplatesLoaded() ([]spellTimerEnemy, int) {
	s.mu.Lock()
	if s.equip.closed || !s.equip.enabled || s.ctx.Err() != nil {
		s.mu.Unlock()
		return nil, 0
	}
	if s.equip.allyAssetsLoaded {
		out := append([]spellTimerEnemy(nil), s.equip.allyTemplates...)
		n := len(s.equip.allies)
		s.mu.Unlock()
		return out, n
	}
	allies := append([]spellTimerLivePlayer(nil), s.equip.allies...)
	cachedIcons := make(map[string]*MayhemPixelView, len(s.spellIcons))
	for k, v := range s.spellIcons {
		cachedIcons[k] = v
	}
	s.mu.Unlock()

	if len(allies) == 0 {
		return nil, 0
	}

	templates := make([]spellTimerEnemy, len(allies))
	newIcons := make(map[string]*MayhemPixelView)
	getSpellIcon := func(rawSpell string) *MayhemPixelView {
		assetKey := extractSpellTimerSpellAssetKey(rawSpell)
		if assetKey == "" {
			return nil
		}
		if v, ok := cachedIcons[assetKey]; ok {
			return v
		}
		if v, ok := newIcons[assetKey]; ok {
			return v
		}
		if s.deps.LoadSpellIcon != nil {
			if v, ok := s.deps.LoadSpellIcon(assetKey); ok && v != nil {
				newIcons[assetKey] = v
				return v
			}
		}
		return nil
	}

	for i, p := range allies {
		var champID int64
		if s.deps.LookupChampionID != nil && strings.TrimSpace(p.ChampionKey) != "" {
			champID = s.deps.LookupChampionID(p.ChampionKey)
		}
		if champID <= 0 && strings.TrimSpace(p.ChampionName) != "" {
			if s.deps.LookupChampionIDByName != nil {
				champID = s.deps.LookupChampionIDByName(p.ChampionName)
			}
			if champID <= 0 {
				champID = lookupBundledChampionIDByName(p.ChampionName)
			}
		}
		if s.deps.LoadChampionFace != nil {
			if face, ok := s.deps.LoadChampionFace(p.ChampionKey, champID); ok && len(face) > 0 {
				templates[i].face = face
			}
		}
		templates[i].icons[0] = getSpellIcon(p.RawSpells[0])
		templates[i].icons[1] = getSpellIcon(p.RawSpells[1])
	}

	s.mu.Lock()
	if s.equip.closed || !s.equip.enabled || s.ctx.Err() != nil {
		s.mu.Unlock()
		return nil, 0
	}
	if !s.equip.allyAssetsLoaded {
		s.equip.allyTemplates = templates
		s.equip.allyAssetsLoaded = true
	} else {
		templates = append([]spellTimerEnemy(nil), s.equip.allyTemplates...)
	}
	if len(newIcons) > 0 {
		if s.spellIcons == nil {
			s.spellIcons = make(map[string]*MayhemPixelView, len(newIcons))
		}
		for k, v := range newIcons {
			if _, exists := s.spellIcons[k]; !exists {
				s.spellIcons[k] = v
			}
		}
	}
	n := len(s.equip.allies)
	s.mu.Unlock()
	return templates, n
}

// matchAllyRowsFromView 直接复用已有定位截图（0 额外截图）匹配己方 5 行；图像引用用完即弃。
func (s *spellTimerSession) matchAllyRowsFromView(view MayhemPixelView, layout spellTimerLayout) {
	if view.Empty() || !s.isEquipmentEnabled() {
		return
	}
	s.mu.Lock()
	if s.equip.closed || !s.equip.enabled || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	expectGen := s.equip.gen
	s.mu.Unlock()

	templates, allyCount := s.ensureAllyTemplatesLoaded()
	if len(templates) == 0 || allyCount == 0 {
		return
	}
	allyLeft := !layout.left
	scores := scoreSpellTimerRows(view, layout.panel, allyLeft, templates)
	rows, _ := assignSpellTimerRowsJoint(scores, allyCount)

	s.mu.Lock()
	if !s.equip.closed && s.ctx.Err() == nil && s.equip.enabled && s.equip.gen == expectGen &&
		s.calibrated && s.layout.panel == layout.panel && s.layout.left == layout.left {
		s.equip.allyRows = rows
		s.equip.allyRowsValid = true
		s.equip.allyRowsNeedVerify = false
		s.equip.enemyRowsNeedVerify = false
		s.equip.enemyRowsTrusted = true
	}
	s.mu.Unlock()
}

// verifyEquipmentRowsIfNeeded 仅在某侧缺少有效行或需要换位核查时，按分侧状态截取对应小条核验行绑定。
// 单侧失败只隐藏不可信侧装备个人行并在已有低频 tick 补检，绝不破坏计时卡绑定，不重复抓已成功一侧。
// 所有异步回写均按代次、会话、布局有效性检查。
func (s *spellTimerSession) verifyEquipmentRowsIfNeeded(seq, gen uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || s.equip.closed || !s.equip.enabled || !s.tabDown ||
		s.tabSeq != seq || s.equip.gen != gen || s.equip.focusLostHold ||
		!s.calibrated || s.panelDragging {
		s.mu.Unlock()
		return
	}
	needAlly := s.equip.allyRowsNeedVerify || !s.equip.allyRowsValid
	needEnemy := s.equip.enemyRowsNeedVerify && len(s.enemies) > 0 && len(s.enemyTemplates) > 0
	if !needAlly && !needEnemy {
		s.mu.Unlock()
		return
	}
	panel := s.layout.panel
	enemyLeft := s.layout.left
	lastRC := s.lastClientRect
	capr := s.capturer
	enemyTemplates := append([]spellTimerEnemy(nil), s.enemyTemplates...)
	enemyCount := len(s.enemies)
	s.mu.Unlock()

	if capr == nil || lastRC.W <= 0 || lastRC.H <= 0 {
		return
	}

	var (
		allyUpdated  bool
		newAllyRows  = spellTimerEquipUnknownRows
		enemyUpdated bool
		newEnemyRows = spellTimerEquipUnknownRows
	)

	if needAlly {
		allyTemplates, allyCount := s.ensureAllyTemplatesLoaded()
		if len(allyTemplates) > 0 && allyCount > 0 {
			rect := spellTimerEnemyStripCaptureRect(panel, !enemyLeft, lastRC.W, lastRC.H)
			if !rect.Empty() {
				view, clientRC, ok, _ := s.captureClientRect(capr, rect)
				s.mu.Lock()
				s.equip.stripCaptures++
				s.mu.Unlock()
				if ok && !view.Empty() && clientRC.W == lastRC.W && clientRC.H == lastRC.H {
					scores := scoreSpellTimerRows(view, panel, !enemyLeft, allyTemplates)
					newAllyRows, _ = assignSpellTimerRowsJoint(scores, allyCount)
					allyUpdated = true
				}
			}
		}
	}

	if needEnemy {
		rect := spellTimerEnemyStripCaptureRect(panel, enemyLeft, lastRC.W, lastRC.H)
		if !rect.Empty() {
			view, clientRC, ok, _ := s.captureClientRect(capr, rect)
			s.mu.Lock()
			s.equip.stripCaptures++
			s.mu.Unlock()
			if ok && !view.Empty() && clientRC.W == lastRC.W && clientRC.H == lastRC.H {
				scores := scoreSpellTimerRows(view, panel, enemyLeft, enemyTemplates)
				newEnemyRows, _ = assignSpellTimerRowsJoint(scores, enemyCount)
				enemyUpdated = true
			}
		}
	}

	s.mu.Lock()
	if s.ctx.Err() != nil || s.equip.closed || !s.equip.enabled || !s.tabDown ||
		s.tabSeq != seq || s.equip.gen != gen || s.equip.focusLostHold ||
		!s.calibrated || s.layout.panel != panel || s.layout.left != enemyLeft {
		s.mu.Unlock()
		return
	}
	if needAlly {
		if allyUpdated {
			s.equip.allyRows = newAllyRows
			s.equip.allyRowsValid = true
			s.equip.allyRowsNeedVerify = false
		} else {
			// 己方侧抓屏/核查失败：只隐藏不可信的己方侧个人行，保留己方补验标记待下次低频 tick 补检。
			s.equip.allyRowsValid = false
			s.equip.allyRowsNeedVerify = true
		}
	}
	if needEnemy {
		if enemyUpdated {
			if newEnemyRows != s.layout.rows {
				s.layout.rows = newEnemyRows
			}
			s.equip.enemyRowsTrusted = true
			s.equip.enemyRowsNeedVerify = false
		} else {
			// 敌方侧抓屏/核查失败：仅隐藏装备敌方个人行，绝不破坏 s.layout.rows 计时卡绑定，保留敌方补验标记。
			s.equip.enemyRowsTrusted = false
			s.equip.enemyRowsNeedVerify = true
		}
	}
	s.mu.Unlock()
}

// onEquipmentTabDown 在开启装备价值且已校准按住 Tab 时调用：
// 优先复用近期缓存立即显示，再按节流与单飞规则异步刷新本机 playerlist。
func (s *spellTimerSession) onEquipmentTabDown(seq uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || s.equip.closed || !s.equip.enabled || !s.tabDown ||
		s.tabSeq != seq || s.equip.focusLostHold || !s.calibrated {
		s.mu.Unlock()
		return
	}
	hasSnap := s.equip.hasSnapshot
	gen := s.equip.gen
	needRowWork := s.equip.allyRowsNeedVerify || !s.equip.allyRowsValid ||
		(s.equip.enemyRowsNeedVerify && len(s.enemies) > 0 && len(s.enemyTemplates) > 0)
	s.mu.Unlock()

	if hasSnap {
		s.renderAndShowEquipmentOverlays(seq, gen)
	}
	if needRowWork {
		s.startEquipmentRowVerify(seq, gen)
	}
	s.triggerEquipmentFetch(seq)
}

// onEquipmentMaintenanceTick 复用现有 1s 维护 tick：长按 Tab 期间按每秒最多一次刷新装备价值，并按需分侧补检行绑定。
func (s *spellTimerSession) onEquipmentMaintenanceTick(seq uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || s.equip.closed || !s.equip.enabled || !s.tabDown ||
		s.tabSeq != seq || s.equip.focusLostHold || !s.calibrated || s.panelDragging {
		s.mu.Unlock()
		return
	}
	gen := s.equip.gen
	needRowWork := s.equip.allyRowsNeedVerify || !s.equip.allyRowsValid ||
		(s.equip.enemyRowsNeedVerify && len(s.enemies) > 0 && len(s.enemyTemplates) > 0)
	s.mu.Unlock()

	if needRowWork {
		s.startEquipmentRowVerify(seq, gen)
	}
	s.triggerEquipmentFetch(seq)
}

// startEquipmentRowVerify 单飞启动按需小条行校验：equipWG.Add 置于 s.mu 锁内配合 equip.closed 防止 cleanup 并发竞态。
func (s *spellTimerSession) startEquipmentRowVerify(seq, gen uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || s.equip.closed || !s.equip.enabled || !s.tabDown ||
		s.tabSeq != seq || s.equip.gen != gen || s.equip.focusLostHold ||
		!s.calibrated || s.panelDragging || s.equip.rowVerifyInFlight {
		s.mu.Unlock()
		return
	}
	s.equip.rowVerifyInFlight = true
	s.equip.rowVerifyToken++
	verifyToken := s.equip.rowVerifyToken
	s.equipWG.Add(1)
	s.mu.Unlock()

	go func(expectSeq, expectGen, token uint64) {
		defer s.equipWG.Done()
		defer func() {
			s.mu.Lock()
			// 仅当仍是本代 token 时才清除在途标记，防止旧 worker 退出误清后续新代 rowVerifyInFlight。
			if s.equip.rowVerifyToken == token {
				s.equip.rowVerifyInFlight = false
			}
			s.mu.Unlock()
		}()
		defer recoverPanic("spell_timer.equip_row_verify")
		s.deps.RunLowPriority(func() {
			s.verifyEquipmentRowsIfNeeded(expectSeq, expectGen)
			s.renderAndShowEquipmentOverlays(expectSeq, expectGen)
		})
	}(seq, gen, verifyToken)
}

func (s *spellTimerSession) equipRefreshInterval() time.Duration {
	if s.deps.EquipRefreshInterval > 0 {
		return s.deps.EquipRefreshInterval
	}
	return spellTimerEquipRefreshInterval
}

// triggerEquipmentFetch 单飞、限速、可取消地异步拉取本机 playerlist 并更新装备快照。
// equipWG.Add 置于 s.mu 锁内配合 equip.closed 防止 cleanup 竞态；迟到或跨代次结果一律丢弃。
func (s *spellTimerSession) triggerEquipmentFetch(seq uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || s.equip.closed || !s.equip.enabled || !s.tabDown ||
		s.tabSeq != seq || s.equip.focusLostHold || !s.calibrated || s.deps.LiveClient == nil {
		s.mu.Unlock()
		return
	}
	if s.equip.fetchInFlight {
		s.mu.Unlock()
		return
	}
	now := s.now()
	if !s.equip.lastFetchAt.IsZero() && now.Sub(s.equip.lastFetchAt) < s.equipRefreshInterval() {
		s.mu.Unlock()
		return
	}

	reqCtx, cancel := context.WithTimeout(s.ctx, s.deps.ClickAPITimeout)
	s.equip.fetchInFlight = true
	s.equip.fetchToken++
	myFetchToken := s.equip.fetchToken
	s.equip.fetchCancel = cancel
	s.equip.lastFetchAt = now
	s.equip.fetchCount++
	reqGen := s.equip.gen
	catalog := s.hasteCatalog
	s.equipWG.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.equipWG.Done()
		defer cancel()
		defer recoverPanic("spell_timer.equip_fetch")

		players, _, err := s.safeFetchPlayerList(reqCtx)
		var snap spellTimerEquipmentSnapshot
		okData := err == nil && len(players) > 0 && reqCtx.Err() == nil && s.ctx.Err() == nil
		if okData {
			snap = buildSpellTimerEquipmentSnapshot(players, catalog)
		}

		s.mu.Lock()
		// 仅清除当前这次在途标记（按唯一 token 匹配，防止旧 worker 误清后续新代 fetchInFlight）。
		if s.equip.fetchToken == myFetchToken {
			s.equip.fetchInFlight = false
			s.equip.fetchCancel = nil
		}
		valid := okData &&
			s.ctx.Err() == nil &&
			!s.equip.closed &&
			!s.equip.focusLostHold &&
			s.equip.enabled &&
			s.equip.gen == reqGen &&
			s.tabDown &&
			s.tabSeq == seq &&
			s.calibrated
		if !valid {
			s.mu.Unlock()
			return
		}
		s.equip.snapshot = snap
		s.equip.hasSnapshot = true
		if len(s.equip.allies) == 0 && s.selfTeam != "" {
			s.equip.allies = selectSpellTimerAllies(players, s.selfTeam)
		}
		s.mu.Unlock()

		s.renderAndShowEquipmentOverlays(seq, reqGen)
	}()
}

// buildEquipmentRenderInputLocked 按实际布局左右、ORDER/CHAOS 阵营与已验证行绑定生成双侧渲染输入。
// 未知行（-1）或查不到唯一有效值的成员一律置 Valid=false 隐藏，绝不按接口数组顺序贴行。
func (s *spellTimerSession) buildEquipmentRenderInputLocked() (spellTimerEquipmentInput, bool) {
	if s.equip.closed || s.equip.focusLostHold || !s.equip.enabled || !s.equip.hasSnapshot || !s.calibrated {
		return spellTimerEquipmentInput{}, false
	}
	selfTeam := normalizeSpellTimerEquipmentTeam(s.selfTeam)
	enemyTeam := spellTimerOppositeTeam(selfTeam)
	if selfTeam == "" || enemyTeam == "" {
		return spellTimerEquipmentInput{}, false
	}

	buildCol := func(team string, members []spellTimerLivePlayer, rows [5]int) spellTimerEquipmentColumn {
		col := spellTimerEquipmentColumn{
			Team: spellTimerEquipTeamColor(team),
		}
		if total, ok := s.equip.snapshot.TeamTotal(team); ok {
			col.Total = spellTimerEquipmentValue{Gold: total, Valid: true}
		}
		for r := 0; r < 5; r++ {
			idx := rows[r]
			if idx < 0 || idx >= len(members) {
				continue
			}
			m := members[idx]
			if val, ok := s.equip.snapshot.LookupPlayer(team, m.ChampionKey, spellTimerPlayerIdentityKeys(m)...); ok {
				col.Rows[r] = spellTimerEquipmentValue{Gold: val, Valid: true}
			}
		}
		return col
	}

	enemyRows := spellTimerEquipUnknownRows
	if s.equip.enemyRowsTrusted {
		enemyRows = s.layout.rows
	}
	enemyCol := buildCol(enemyTeam, s.enemies, enemyRows)
	allyRows := spellTimerEquipUnknownRows
	if s.equip.allyRowsValid {
		allyRows = s.equip.allyRows
	}
	allyCol := buildCol(selfTeam, s.equip.allies, allyRows)

	var in spellTimerEquipmentInput
	if s.layout.left {
		in.Left = enemyCol
		in.Right = allyCol
	} else {
		in.Left = allyCol
		in.Right = enemyCol
	}
	return in, true
}

// computeSpellTimerActiveMaxCardWidthU 计算当前所有活跃计时卡所需的最大宽度（单位 u）。
// 无活跃计时卡返回 0（双侧紧贴记分板）；仅单列卡返回 220u；含任意双列卡返回 314u。
func computeSpellTimerActiveMaxCardWidthU(cards []spellTimerRowCard) float64 {
	cards = filterSpellTimerActiveCards(cards)
	maxW := 0.0
	for _, c := range cards {
		if len(c.Spells) == 0 || c.Row < 0 || c.Row > 4 {
			continue
		}
		wU, _, _ := spellTimerCardDimensionsU(c.Spells)
		if wU > maxW {
			maxW = wU
		}
	}
	return maxW
}

// activeTimerCardWidthULocked 按当前会话已绑定行与活跃计时记录计算实际最大计时卡宽度（需持 s.mu）。
func (s *spellTimerSession) activeTimerCardWidthULocked() float64 {
	if s.tracker == nil || !s.calibrated {
		return 0
	}
	now := s.currentGameTimeLocked()
	nowMono := s.currentMonoSecLocked()
	views := s.tracker.SnapshotAt(now, nowMono)
	if len(views) == 0 {
		return 0
	}
	viewByEnemy := make(map[int]spellTimerEnemyView, len(views))
	for _, v := range views {
		viewByEnemy[v.EnemyID] = v
	}
	cards := make([]spellTimerRowCard, 0, len(views))
	for row, enemyID := range s.layout.rows {
		if enemyID < 0 {
			continue
		}
		if v, ok := viewByEnemy[enemyID]; ok && len(v.Spells) > 0 {
			cards = append(cards, spellTimerRowCard{Row: row, Spells: v.Spells})
		}
	}
	return computeSpellTimerActiveMaxCardWidthU(cards)
}

// syncEquipmentAfterTimerChange 在计时卡增删、到期或列数切换后，仅当最大计时卡宽度发生变化时重算双侧装备价值边界。
// 同一布局下计时数字变化或非最宽行结束不会触发重绘，避免横跳。
func (s *spellTimerSession) syncEquipmentAfterTimerChange() {
	s.mu.Lock()
	if (s.ctx != nil && s.ctx.Err() != nil) || s.equip.closed || s.equip.focusLostHold || !s.tabDown || !s.calibrated || !s.equip.enabled || !s.equip.hasSnapshot || s.panelDragging {
		s.mu.Unlock()
		return
	}
	curWidthU := s.activeTimerCardWidthULocked()
	changed := !s.equip.hasRenderedTimerWidth || curWidthU != s.equip.lastTimerWidthU
	seq := s.tabSeq
	gen := s.equip.gen
	s.mu.Unlock()
	if changed {
		s.renderAndShowEquipmentOverlays(seq, gen)
	}
}

// renderAndShowCurrentEquipmentOverlays 供同步路径按当前有效 (tabSeq, equip.gen) 快照渲染并更新双侧装备浮层。
func (s *spellTimerSession) renderAndShowCurrentEquipmentOverlays() {
	s.mu.Lock()
	if (s.ctx != nil && s.ctx.Err() != nil) || s.equip.closed || s.equip.focusLostHold || !s.tabDown || !s.calibrated || !s.equip.enabled {
		s.mu.Unlock()
		return
	}
	seq := s.tabSeq
	gen := s.equip.gen
	s.mu.Unlock()
	s.renderAndShowEquipmentOverlays(seq, gen)
}

// renderAndShowEquipmentOverlays 渲染并更新左右两翼独立穿透窗。
// 静态命中跳过 Show/Move 且零位图上传；仅平移优先调用 Move；原生窗延迟至首次可显示才创建。
// 严格校验 expectSeq 与 expectGen（gen=0 亦视为过期，绝不绕过过期判断）。
func (s *spellTimerSession) renderAndShowEquipmentOverlays(expectSeq, expectGen uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || s.equip.closed || s.equip.focusLostHold || !s.tabDown || !s.calibrated || !s.equip.enabled {
		s.mu.Unlock()
		return
	}
	if expectSeq == 0 || s.tabSeq != expectSeq {
		s.mu.Unlock()
		return
	}
	if expectGen == 0 || s.equip.gen != expectGen {
		s.mu.Unlock()
		return
	}
	input, ok := s.buildEquipmentRenderInputLocked()
	if !ok {
		s.mu.Unlock()
		return
	}
	panel := s.layout.panel
	clientRC := s.lastClientRect
	rasterizer := s.rasterizer
	timerWidthU := s.activeTimerCardWidthULocked()
	s.equip.lastTimerWidthU = timerWidthU
	s.equip.hasRenderedTimerWidth = true
	if s.equip.renderer == nil {
		s.equip.renderer = newSpellTimerEquipmentRenderer()
	}
	renderer := s.equip.renderer
	s.equip.renderCount++
	s.mu.Unlock()

	if clientRC.W <= 0 || clientRC.H <= 0 {
		return
	}

	res := renderer.RenderWithTimerWidth(panel, clientRC.W, clientRC.H, input, timerWidthU, rasterizer)
	s.applyEquipmentSideRender(true, res.Left, panel, expectSeq, expectGen)
	s.applyEquipmentSideRender(false, res.Right, panel, expectSeq, expectGen)
}

func (s *spellTimerSession) applyEquipmentSideRender(
	isLeft bool,
	sideRes spellTimerEquipmentSideRender,
	panel spellTimerPanel,
	expectSeq, expectGen uint64,
) {
	// 若本侧首次需要显示且尚未创建原生穿透窗，则在锁外延迟创建。
	var createdOv spellTimerOverlay
	if sideRes.Frame != nil {
		s.mu.Lock()
		side := &s.equip.right
		if isLeft {
			side = &s.equip.left
		}
		needCreate := s.ctx.Err() == nil &&
			!s.equip.closed && !s.equip.focusLostHold &&
			s.tabDown && s.calibrated && s.equip.enabled &&
			expectSeq != 0 && s.tabSeq == expectSeq &&
			expectGen != 0 && s.equip.gen == expectGen &&
			s.layout.panel == panel &&
			side.overlay == nil
		s.mu.Unlock()
		if needCreate {
			createdOv = s.deps.NewOverlay()
		}
	}

	s.overlayMu.Lock()
	s.mu.Lock()
	side := &s.equip.right
	if isLeft {
		side = &s.equip.left
	}
	stillValid := s.ctx.Err() == nil &&
		!s.equip.closed && !s.equip.focusLostHold &&
		s.tabDown && s.calibrated && s.equip.enabled &&
		expectSeq != 0 && s.tabSeq == expectSeq &&
		expectGen != 0 && s.equip.gen == expectGen &&
		s.layout.panel == panel
	if !stillValid {
		s.mu.Unlock()
		s.overlayMu.Unlock()
		if createdOv != nil {
			createdOv.Close()
		}
		return
	}

	var discardOv spellTimerOverlay
	if createdOv != nil {
		if side.overlay == nil {
			side.overlay = createdOv
		} else {
			discardOv = createdOv
		}
	}

	if sideRes.Frame == nil {
		var hideOv spellTimerOverlay
		if side.visible {
			side.visible = false
			hideOv = side.overlay
		}
		s.mu.Unlock()
		if hideOv != nil {
			hideOv.Hide()
		}
		s.overlayMu.Unlock()
		if discardOv != nil {
			discardOv.Close()
		}
		return
	}

	ov := side.overlay
	if ov == nil {
		s.mu.Unlock()
		s.overlayMu.Unlock()
		if discardOv != nil {
			discardOv.Close()
		}
		return
	}

	clientRC := s.lastClientRect
	origin := image.Pt(clientRC.X, clientRC.Y)
	wantPos := origin.Add(sideRes.Frame.Rect.Min)

	// 1. 静态内容且窗口位置与原点完全一致：零上传、零 Show、零 Move。
	if side.visible && sideRes.Reused && !sideRes.Moved &&
		side.lastFrame == sideRes.Frame &&
		side.lastOrigin == origin &&
		side.lastPos == wantPos {
		s.equip.staticReuseCount++
		s.mu.Unlock()
		s.overlayMu.Unlock()
		if discardOv != nil {
			discardOv.Close()
		}
		return
	}

	// 2. 位图未变仅位置平移且浮层支持 Move：优先仅移动窗口，绝不重新上传位图。
	if mover, canMove := ov.(spellTimerMovableOverlay); canMove &&
		side.visible && sideRes.Reused && sideRes.Moved &&
		side.lastFrame != nil &&
		side.lastFrame.Width == sideRes.Frame.Width &&
		side.lastFrame.Height == sideRes.Frame.Height {
		side.lastFrame = sideRes.Frame
		side.lastOrigin = origin
		side.lastPanel = panel
		side.lastPos = wantPos
		s.equip.moveCount++
		s.mu.Unlock()
		mover.Move(wantPos)
		s.overlayMu.Unlock()
		if discardOv != nil {
			discardOv.Close()
		}
		return
	}

	// 3. 首次展示或内容/尺寸变化：执行 Show 上传局部位图。
	side.visible = true
	side.lastFrame = sideRes.Frame
	side.lastOrigin = origin
	side.lastPanel = panel
	side.lastPos = wantPos
	s.equip.showCount++
	s.mu.Unlock()

	showOK := true
	if ovRes, ok := ov.(spellTimerOverlayWithResult); ok {
		showOK = ovRes.ShowWithResult(origin, sideRes.Frame)
	} else {
		ov.Show(origin, sideRes.Frame)
	}
	if !showOK {
		s.mu.Lock()
		if side.overlay == ov {
			side.visible = false
			side.lastFrame = nil
		}
		s.mu.Unlock()
	}
	s.overlayMu.Unlock()
	if discardOv != nil {
		discardOv.Close()
	}
}

// moveEquipmentOverlaysToPanel 拖动面板期间仅平移已可见的左右装备穿透窗，不重画不上传。
// 严格遵守 overlayMu -> mu 锁顺序。
func (s *spellTimerSession) moveEquipmentOverlaysToPanel(panel spellTimerPanel) bool {
	type moveOp struct {
		mover spellTimerMovableOverlay
		pos   image.Point
	}
	var ops []moveOp
	needRerender := false

	s.overlayMu.Lock()
	s.mu.Lock()
	if s.equip.closed || s.equip.focusLostHold || !s.tabDown || !s.calibrated || !s.equip.enabled {
		s.mu.Unlock()
		s.overlayMu.Unlock()
		return false
	}
	clientRC := s.lastClientRect
	edgeMargin := int(math.Round(spellTimerEquipEdgeMarginU * panel.s))
	if edgeMargin < 4 {
		edgeMargin = 4
	}
	sides := []*spellTimerEquipmentSideOverlayState{&s.equip.left, &s.equip.right}
	for _, side := range sides {
		if !side.visible || side.overlay == nil || side.lastFrame == nil {
			// 若已有装备快照但某侧当前因贴边隐藏，拖动移回安全区时需重算以恢复显示。
			if s.equip.hasSnapshot {
				needRerender = true
			}
			continue
		}
		mover, canMove := side.overlay.(spellTimerMovableOverlay)
		if !canMove {
			needRerender = true
			continue
		}
		frame := side.lastFrame
		dx := int(math.Round(panel.cx - side.lastPanel.cx))
		dy := int(math.Round(panel.line - side.lastPanel.line))
		pos := image.Pt(clientRC.X+frame.Rect.Min.X+dx, clientRC.Y+frame.Rect.Min.Y+dy)
		// 拖动触及窗口安全边距时禁止向内挤压覆盖计时卡，交由重算路径隐藏或安全避让。
		if pos.X < clientRC.X+edgeMargin || pos.X+frame.Width > clientRC.X+clientRC.W-edgeMargin ||
			pos.Y < clientRC.Y+edgeMargin || pos.Y+frame.Height > clientRC.Y+clientRC.H-edgeMargin {
			needRerender = true
			continue
		}
		if pos == side.lastPos {
			continue
		}
		side.lastPos = pos
		s.equip.moveCount++
		ops = append(ops, moveOp{mover: mover, pos: pos})
	}
	s.mu.Unlock()

	for _, op := range ops {
		op.mover.Move(op.pos)
	}
	s.overlayMu.Unlock()

	if needRerender {
		s.renderAndShowCurrentEquipmentOverlays()
		return true
	}
	return len(ops) > 0
}
