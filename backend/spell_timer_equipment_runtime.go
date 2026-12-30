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

// spellTimerEquipmentBlock 标识记分板内嵌四块独立装备价值浮层的槽位索引。
type spellTimerEquipmentBlock int

const (
	spellTimerEquipBlockLeft spellTimerEquipmentBlock = iota
	spellTimerEquipBlockRight
	spellTimerEquipBlockLeftTotal
	spellTimerEquipBlockRightTotal
	spellTimerEquipBlockCount
)

// spellTimerEquipmentBlockState 保存单块独立原生穿透窗的运行时状态。
type spellTimerEquipmentBlockState struct {
	overlay        spellTimerOverlay
	visible        bool
	clipped        bool // true 表示本块应有内容但被整块隐藏或部分行被边缘裁剪，拖动时需重算以恢复
	lastFrame      *spellTimerOverlayFrame
	lastOrigin     image.Point
	lastPanel      spellTimerPanel
	lastPos        image.Point
	lastClientSize image.Point
}

// spellTimerEquipmentRuntime 隔离会话内 Tab 装备价值子系统的全部运行时状态。
// 锁顺序规范：涉及原生穿透窗时严格遵守 overlayMu -> mu，绝不在持锁时等待网络或执行图像运算。
type spellTimerEquipmentRuntime struct {
	enabled             bool
	closed              bool   // 会话 cleanup 单向关停位：置位后禁止设置重启、旧校验回写与窗口复活
	focusLostHold       bool   // 失焦失效本次按住（含丢 Tab-up）：回前台需新按 Tab 才恢复
	gen                 uint64 // 关闭、换局、失焦、切源或重校准时递增，丢弃一切迟到异步结果（从 1 起步）
	drawSeq             uint64 // 同一 Tab 内的单调绘制序号：拖动、隐藏、换代或新帧发起时递增，严格拒绝乱序旧帧
	fetchInFlight       bool
	fetchToken          uint64
	fetchCancel         context.CancelFunc
	lastFetchAt         time.Time
	hasSnapshot         bool
	hasRendered         bool
	snapshot            spellTimerEquipmentSnapshot
	allies              []spellTimerLivePlayer
	allyTemplates       []spellTimerEnemy
	allyAssetsLoaded    bool
	allyRows            [5]int
	allyRowsValid       bool
	allyRowsNeedVerify  bool // 己方侧需要补验行绑定
	enemyRowsNeedVerify bool // 敌方侧需要补验行绑定
	enemyRowsTrusted    bool // 敌方行绑定对装备展示是否可信（失败仅隐藏装备敌方行，不破坏计时卡绑定）
	rowVerifyInFlight   bool
	rowVerifyToken      uint64
	renderer            *spellTimerEquipmentRenderer
	blocks              [spellTimerEquipBlockCount]spellTimerEquipmentBlockState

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
	for i := range s.equip.blocks {
		if s.equip.blocks[i].visible {
			return true
		}
	}
	return false
}

// collectEquipmentHideOverlaysLocked 在持 s.mu 时使在途旧帧失效并收集所有当前可见的装备穿透窗（零堆分配）。
func (s *spellTimerSession) collectEquipmentHideOverlaysLocked() ([spellTimerEquipBlockCount]spellTimerOverlay, int) {
	s.equip.drawSeq++
	var out [spellTimerEquipBlockCount]spellTimerOverlay
	n := 0
	for i := range s.equip.blocks {
		if s.equip.blocks[i].visible {
			s.equip.blocks[i].visible = false
			if s.equip.blocks[i].overlay != nil {
				out[n] = s.equip.blocks[i].overlay
				n++
			}
		}
	}
	return out, n
}

// collectAndResetEquipmentOverlaysLocked 在持 s.mu 时使在途旧帧失效、取出四块全部原生穿透窗并清空块状态（零堆分配）。
func (s *spellTimerSession) collectAndResetEquipmentOverlaysLocked() ([spellTimerEquipBlockCount]spellTimerOverlay, int) {
	s.equip.drawSeq++
	var out [spellTimerEquipBlockCount]spellTimerOverlay
	n := 0
	for i := range s.equip.blocks {
		if s.equip.blocks[i].overlay != nil {
			out[n] = s.equip.blocks[i].overlay
			n++
		}
		s.equip.blocks[i] = spellTimerEquipmentBlockState{}
	}
	return out, n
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
		s.equip.hasRendered = false
		s.equip.drawSeq++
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

// hideEquipmentOverlays 仅隐藏四块装备价值穿透窗并取消在途装备请求，不影响计时卡窗口。
// 严格遵守 overlayMu -> mu 锁顺序。
func (s *spellTimerSession) hideEquipmentOverlays() {
	s.overlayMu.Lock()
	s.mu.Lock()
	s.cancelEquipFetchLocked()
	hideOvs, hideCount := s.collectEquipmentHideOverlaysLocked()
	if !s.overlayVisible {
		s.stopPanelTrackingLocked()
	}
	s.mu.Unlock()

	for i := 0; i < hideCount; i++ {
		hideOvs[i].Hide()
	}
	s.overlayMu.Unlock()
}

// releaseEquipmentResources 关闭装备价值或会话退出时彻底释放四块原生窗口、渲染器、位图与模板引用。
// 严格遵守 overlayMu -> mu 锁顺序。
func (s *spellTimerSession) releaseEquipmentResources() {
	s.overlayMu.Lock()
	s.mu.Lock()
	s.cancelEquipFetchLocked()
	closeOvs, closeCount := s.collectAndResetEquipmentOverlaysLocked()
	rend := s.equip.renderer
	s.equip.renderer = nil
	s.equip.hasSnapshot = false
	s.equip.hasRendered = false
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
	if !s.overlayVisible {
		s.stopPanelTrackingLocked()
	}
	s.mu.Unlock()

	for i := 0; i < closeCount; i++ {
		closeOvs[i].Hide()
		closeOvs[i].Close()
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

// sameSpellTimerFramePixels 校验两帧是否指向完全一致的底层预乘 BGRA 像素缓冲（零分配 O(1)）。
// 仅当宽高与底层切片首地址及长度均一致时，窗口内实际已上传的像素才与复用帧一致，允许直接 Move。
func sameSpellTimerFramePixels(a, b *spellTimerOverlayFrame) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Width != b.Width || a.Height != b.Height || len(a.BGRA) == 0 || len(a.BGRA) != len(b.BGRA) {
		return false
	}
	return &a.BGRA[0] == &b.BGRA[0]
}

// countEquipmentValidRows 统计一侧个人列中有效装备价值行数。
func countEquipmentValidRows(rows [5]spellTimerEquipmentValue) int {
	n := 0
	for i := range rows {
		if rows[i].Valid && rows[i].Gold >= 0 {
			n++
		}
	}
	return n
}

// isEquipmentDrawCurrentLocked 校验单调绘制序号、Tab 序号、代次、面板与客户区是否仍与当前会话一致（需持 s.mu）。
func (s *spellTimerSession) isEquipmentDrawCurrentLocked(
	expectSeq, expectGen, drawSeq uint64,
	panel spellTimerPanel,
	clientRC MayhemWindowRect,
) bool {
	return (s.ctx == nil || s.ctx.Err() == nil) &&
		!s.equip.closed && !s.equip.focusLostHold &&
		s.tabDown && s.calibrated && s.equip.enabled &&
		expectSeq != 0 && s.tabSeq == expectSeq &&
		expectGen != 0 && s.equip.gen == expectGen &&
		drawSeq != 0 && s.equip.drawSeq == drawSeq &&
		s.layout.panel == panel &&
		s.lastClientRect == clientRC
}

// renderAndShowCurrentEquipmentOverlays 供同步路径按当前有效 (tabSeq, equip.gen) 快照渲染并更新四块内嵌装备浮层。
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

// renderAndShowEquipmentOverlays 渲染并更新记分板内嵌四块独立穿透窗（左右个人窄列 + 左右顶部总额）。
// 同一 Tab 内通过单调 drawSeq 严格拒绝乱序旧帧并释放未用窗口；静态命中零上传；纯平移校验像素身份后仅 Move。
// 绝不在持 s.mu 时等待渲染或创建原生窗口；锁序严格遵守 overlayMu -> mu。
func (s *spellTimerSession) renderAndShowEquipmentOverlays(expectSeq, expectGen uint64) {
	s.mu.Lock()
	if (s.ctx != nil && s.ctx.Err() != nil) || s.equip.closed || s.equip.focusLostHold || !s.tabDown || !s.calibrated || !s.equip.enabled {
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
	if clientRC.W <= 0 || clientRC.H <= 0 {
		s.mu.Unlock()
		return
	}
	rasterizer := s.rasterizer
	if s.equip.renderer == nil {
		s.equip.renderer = newSpellTimerEquipmentRenderer()
	}
	renderer := s.equip.renderer
	s.equip.drawSeq++
	drawSeq := s.equip.drawSeq
	s.equip.renderCount++
	s.mu.Unlock()

	// 锁外执行四块渲染，使用本次捕获的不可变输入、面板与客户区尺寸。
	res := renderer.Render(panel, clientRC.W, clientRC.H, input, rasterizer)
	blockResults := [spellTimerEquipBlockCount]spellTimerEquipmentSideRender{
		spellTimerEquipBlockLeft:       res.Left,
		spellTimerEquipBlockRight:      res.Right,
		spellTimerEquipBlockLeftTotal:  res.LeftTotal,
		spellTimerEquipBlockRightTotal: res.RightTotal,
	}
	expectedCounts := [spellTimerEquipBlockCount]int{
		spellTimerEquipBlockLeft:  countEquipmentValidRows(input.Left.Rows),
		spellTimerEquipBlockRight: countEquipmentValidRows(input.Right.Rows),
	}
	if input.Left.Total.Valid && input.Left.Total.Gold >= 0 {
		expectedCounts[spellTimerEquipBlockLeftTotal] = 1
	}
	if input.Right.Total.Valid && input.Right.Total.Gold >= 0 {
		expectedCounts[spellTimerEquipBlockRightTotal] = 1
	}

	// 按需惰性创建缺失的原生穿透窗（锁外创建；每块创建前均校验 drawSeq 等有效性，过期立即中止并释放已建窗口）。
	var created [spellTimerEquipBlockCount]spellTimerOverlay
	aborted := false
	for i := 0; i < int(spellTimerEquipBlockCount); i++ {
		if blockResults[i].Frame == nil {
			continue
		}
		s.mu.Lock()
		valid := s.isEquipmentDrawCurrentLocked(expectSeq, expectGen, drawSeq, panel, clientRC)
		needCreate := valid && s.equip.blocks[i].overlay == nil
		s.mu.Unlock()
		if !valid {
			aborted = true
			break
		}
		if needCreate {
			created[i] = s.deps.NewOverlay()
		}
	}
	if aborted {
		for i := range created {
			if created[i] != nil {
				created[i].Close()
			}
		}
		return
	}

	type applyKind uint8
	const (
		applyNone applyKind = iota
		applyHide
		applyMove
		applyShow
	)
	type blockApplyOp struct {
		kind  applyKind
		ov    spellTimerOverlay
		mover spellTimerMovableOverlay
		pos   image.Point
		frame *spellTimerOverlayFrame
	}
	var ops [spellTimerEquipBlockCount]blockApplyOp
	var discard [spellTimerEquipBlockCount]spellTimerOverlay
	discardCount := 0
	origin := image.Pt(clientRC.X, clientRC.Y)
	clientSize := image.Pt(clientRC.W, clientRC.H)

	s.overlayMu.Lock()
	s.mu.Lock()
	if !s.isEquipmentDrawCurrentLocked(expectSeq, expectGen, drawSeq, panel, clientRC) {
		s.mu.Unlock()
		s.overlayMu.Unlock()
		for i := range created {
			if created[i] != nil {
				created[i].Close()
			}
		}
		return
	}

	for i := 0; i < int(spellTimerEquipBlockCount); i++ {
		block := &s.equip.blocks[i]
		if created[i] != nil {
			if block.overlay == nil {
				block.overlay = created[i]
			} else {
				discard[discardCount] = created[i]
				discardCount++
			}
		}

		sideRes := blockResults[i]
		wantCount := expectedCounts[i]
		if sideRes.Frame == nil {
			block.clipped = wantCount > 0
			if block.visible {
				block.visible = false
				if block.overlay != nil {
					ops[i] = blockApplyOp{kind: applyHide, ov: block.overlay}
				}
			}
			continue
		}

		ov := block.overlay
		if ov == nil {
			block.clipped = wantCount > 0
			continue
		}

		clipped := wantCount > 0 && len(sideRes.Frame.Cards) < wantCount
		wantPos := origin.Add(sideRes.Frame.Rect.Min)

		// 1. 静态内容且窗口实际像素身份、原点与屏幕坐标完全一致：零上传、零 Show、零 Move。
		if block.visible && sideRes.Reused && !sideRes.Moved &&
			block.lastFrame == sideRes.Frame &&
			sameSpellTimerFramePixels(block.lastFrame, sideRes.Frame) &&
			block.lastOrigin == origin &&
			block.lastPos == wantPos &&
			block.lastClientSize == clientSize {
			block.clipped = clipped
			s.equip.staticReuseCount++
			continue
		}

		// 2. 纯平移：必须校验窗口实际已上传帧的像素身份（不能只比宽高），防止缓存污染时误走 Move。
		if mover, canMove := ov.(spellTimerMovableOverlay); canMove &&
			block.visible && sideRes.Reused && sideRes.Moved &&
			sameSpellTimerFramePixels(block.lastFrame, sideRes.Frame) {
			block.lastFrame = sideRes.Frame
			block.lastOrigin = origin
			block.lastPanel = panel
			block.lastPos = wantPos
			block.lastClientSize = clientSize
			block.clipped = clipped
			s.equip.moveCount++
			ops[i] = blockApplyOp{kind: applyMove, ov: ov, mover: mover, pos: wantPos}
			continue
		}

		// 3. 首次展示、之前隐藏或像素内容/尺寸变化：执行 Show 上传局部位图。
		block.visible = true
		block.lastFrame = sideRes.Frame
		block.lastOrigin = origin
		block.lastPanel = panel
		block.lastPos = wantPos
		block.lastClientSize = clientSize
		block.clipped = clipped
		s.equip.showCount++
		ops[i] = blockApplyOp{kind: applyShow, ov: ov, frame: sideRes.Frame}
	}
	s.equip.hasRendered = true
	s.mu.Unlock()

	var failedShow [spellTimerEquipBlockCount]bool
	hasFailedShow := false
	for i := 0; i < int(spellTimerEquipBlockCount); i++ {
		op := ops[i]
		switch op.kind {
		case applyHide:
			op.ov.Hide()
		case applyMove:
			op.mover.Move(op.pos)
		case applyShow:
			showOK := true
			if ovRes, ok := op.ov.(spellTimerOverlayWithResult); ok {
				showOK = ovRes.ShowWithResult(origin, op.frame)
			} else {
				op.ov.Show(origin, op.frame)
			}
			if !showOK {
				failedShow[i] = true
				hasFailedShow = true
			}
		}
	}
	if hasFailedShow {
		s.mu.Lock()
		for i := 0; i < int(spellTimerEquipBlockCount); i++ {
			if failedShow[i] && s.equip.blocks[i].overlay == ops[i].ov {
				s.equip.blocks[i].visible = false
				s.equip.blocks[i].lastFrame = nil
				s.equip.blocks[i].clipped = expectedCounts[i] > 0
			}
		}
		s.mu.Unlock()
	}
	s.overlayMu.Unlock()

	for i := 0; i < discardCount; i++ {
		discard[i].Close()
	}
}

// moveEquipmentOverlaysToPanel 拖动面板期间使用固定数组预判四块装备窗操作并一次提交：
//   - 进入拖动即递增 drawSeq 使在途旧帧失效；
//   - 任意块存在缩放/尺寸变化、此前被裁剪/隐藏需尝试恢复、或新位置触及安全边距时，绝不先移动部分窗口，直接整体转入重排；
//   - 纯平移且全部在安全区内时，零分配零重栅格仅对位置变化的块各执行一次 Move。
// 严格遵守 overlayMu -> mu 锁顺序。
func (s *spellTimerSession) moveEquipmentOverlaysToPanel(panel spellTimerPanel) bool {
	type moveOp struct {
		idx   int
		mover spellTimerMovableOverlay
		pos   image.Point
	}
	var ops [spellTimerEquipBlockCount]moveOp
	opCount := 0
	needRerender := false

	s.overlayMu.Lock()
	s.mu.Lock()
	if (s.ctx != nil && s.ctx.Err() != nil) || s.equip.closed || s.equip.focusLostHold || !s.tabDown || !s.calibrated || !s.equip.enabled {
		s.mu.Unlock()
		s.overlayMu.Unlock()
		return false
	}
	// 拖动使在途旧帧立即失效，防止旧坐标帧迟到回写覆盖拖动后位置。
	s.equip.drawSeq++

	clientRC := s.lastClientRect
	clientSize := image.Pt(clientRC.W, clientRC.H)
	edgeMargin := spellTimerEquipEdgeMarginPx(panel.s)
	panelScaleBits := math.Float64bits(panel.s)

	if s.equip.hasSnapshot && !s.equip.hasRendered {
		needRerender = true
	}

	if !needRerender {
		for i := 0; i < int(spellTimerEquipBlockCount); i++ {
			block := &s.equip.blocks[i]
			if block.clipped {
				// 此前存在整块隐藏（如单侧总额/个人列）或部分行被边缘裁剪，拖动移回时必须重排以恢复。
				needRerender = true
				break
			}
			if !block.visible || block.overlay == nil || block.lastFrame == nil {
				continue
			}
			if math.Float64bits(block.lastPanel.s) != panelScaleBits || block.lastClientSize != clientSize {
				// 缩放或客户区尺寸变化必须重排，不可沿用旧尺寸位图平移。
				needRerender = true
				break
			}
			mover, canMove := block.overlay.(spellTimerMovableOverlay)
			if !canMove {
				needRerender = true
				break
			}
			frame := block.lastFrame
			dx := int(math.Round(panel.cx - block.lastPanel.cx))
			dy := int(math.Round(panel.line - block.lastPanel.line))
			pos := image.Pt(clientRC.X+frame.Rect.Min.X+dx, clientRC.Y+frame.Rect.Min.Y+dy)
			if pos.X < clientRC.X+edgeMargin || pos.X+frame.Width > clientRC.X+clientRC.W-edgeMargin ||
				pos.Y < clientRC.Y+edgeMargin || pos.Y+frame.Height > clientRC.Y+clientRC.H-edgeMargin {
				needRerender = true
				break
			}
			if pos == block.lastPos {
				continue
			}
			ops[opCount] = moveOp{idx: i, mover: mover, pos: pos}
			opCount++
		}
	}

	if needRerender {
		s.mu.Unlock()
		s.overlayMu.Unlock()
		s.renderAndShowCurrentEquipmentOverlays()
		return true
	}

	for i := 0; i < opCount; i++ {
		s.equip.blocks[ops[i].idx].lastPos = ops[i].pos
		s.equip.moveCount++
	}
	s.mu.Unlock()

	for i := 0; i < opCount; i++ {
		ops[i].mover.Move(ops[i].pos)
	}
	s.overlayMu.Unlock()
	return opCount > 0
}
