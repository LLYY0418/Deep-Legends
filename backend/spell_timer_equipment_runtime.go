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
	enabled          bool
	gen              uint64 // 关闭、换局、切源或重校准时递增，丢弃一切迟到异步结果
	fetchInFlight    bool
	fetchCancel      context.CancelFunc
	lastFetchAt      time.Time
	hasSnapshot      bool
	snapshot         spellTimerEquipmentSnapshot
	allies           []spellTimerLivePlayer
	allyTemplates    []spellTimerEnemy
	allyAssetsLoaded bool
	allyRows         [5]int
	allyRowsValid    bool
	rowsNeedVerify        bool
	rowVerifyInFlight     bool
	lastTimerWidthU       float64
	hasRenderedTimerWidth bool
	renderer              *spellTimerEquipmentRenderer
	left             spellTimerEquipmentSideOverlayState
	right            spellTimerEquipmentSideOverlayState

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
		enabled:  enabled,
		allyRows: spellTimerEquipUnknownRows,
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
}

func (s *spellTimerSession) invalidateEquipmentBindingsLocked(clearAllyRows bool) {
	if clearAllyRows {
		s.equip.allyRows = spellTimerEquipUnknownRows
		s.equip.allyRowsValid = false
	}
	s.equip.rowsNeedVerify = true
}

// setEquipmentEnabled 动态响应设置页装备价值开关变化：
// 关闭时立刻取消在途请求、隐藏并释放独立穿透窗与缓存；开启且当前按住 Tab 时按需触发刷新。
func (s *spellTimerSession) setEquipmentEnabled(enabled bool) {
	s.mu.Lock()
	if s.equip.enabled == enabled {
		s.mu.Unlock()
		return
	}
	s.equip.enabled = enabled
	s.equip.gen++
	if !enabled {
		s.cancelEquipFetchLocked()
		s.equip.hasSnapshot = false
		s.equip.snapshot = spellTimerEquipmentSnapshot{}
		s.equip.allyRows = spellTimerEquipUnknownRows
		s.equip.allyRowsValid = false
		s.equip.rowsNeedVerify = false
		s.equip.lastTimerWidthU = 0
		s.equip.hasRenderedTimerWidth = false
		s.mu.Unlock()
		s.releaseEquipmentResources()
		return
	}
	shouldStart := s.tabDown && s.calibrated && s.ctx.Err() == nil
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
	s.equip.rowsNeedVerify = false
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

// ensureAllyTemplatesLoaded 仅在装备价值开启时按需从本机加载己方头像与技能模板；未开启绝不加载。
func (s *spellTimerSession) ensureAllyTemplatesLoaded() ([]spellTimerEnemy, int) {
	s.mu.Lock()
	if !s.equip.enabled || s.ctx.Err() != nil {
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
	if !s.equip.enabled || s.ctx.Err() != nil {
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
	templates, allyCount := s.ensureAllyTemplatesLoaded()
	if len(templates) == 0 || allyCount == 0 {
		return
	}
	allyLeft := !layout.left
	scores := scoreSpellTimerRows(view, layout.panel, allyLeft, templates)
	rows, _ := assignSpellTimerRowsJoint(scores, allyCount)

	s.mu.Lock()
	if s.equip.enabled && s.calibrated && s.layout.panel == layout.panel && s.layout.left == layout.left {
		s.equip.allyRows = rows
		s.equip.allyRowsValid = true
		s.equip.rowsNeedVerify = false
	}
	s.mu.Unlock()
}

// verifyEquipmentRowsIfNeeded 仅在缺少有效己方行或检测到面板内拖动/换位可能时，按需截取小条核验双侧行绑定。
// 绝不截全屏，绝不跨刷新保留截图引用；识别不稳的行置为 -1 隐藏。
func (s *spellTimerSession) verifyEquipmentRowsIfNeeded(seq uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || !s.equip.enabled || !s.tabDown || s.tabSeq != seq || !s.calibrated || s.panelDragging {
		s.mu.Unlock()
		return
	}
	needVerify := s.equip.rowsNeedVerify
	needAlly := needVerify || !s.equip.allyRowsValid || (len(s.equip.allies) > 0 && countSpellTimerKnownRows(s.equip.allyRows) < len(s.equip.allies))
	needEnemy := needVerify && len(s.enemies) > 0 && len(s.enemyTemplates) > 0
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
	if s.ctx.Err() != nil || !s.equip.enabled || !s.tabDown || s.tabSeq != seq || !s.calibrated || s.layout.panel != panel || s.layout.left != enemyLeft {
		s.mu.Unlock()
		return
	}
	if allyUpdated {
		if needVerify || !s.equip.allyRowsValid {
			// 换位校验或首次补认：直接采纳新联合结果，不确定行置 -1 隐藏，废弃旧绑定。
			s.equip.allyRows = newAllyRows
			s.equip.allyRowsValid = true
		} else if filled, changed := fillSpellTimerUnknownRows(s.equip.allyRows, newAllyRows); changed {
			s.equip.allyRows = filled
		} else if newAllyRows != s.equip.allyRows {
			// 与旧绑定冲突说明已换位，废弃旧绑定改为新结果。
			s.equip.allyRows = newAllyRows
		}
	}
	if enemyUpdated {
		if newEnemyRows != s.layout.rows {
			s.layout.rows = newEnemyRows
		}
	}
	if needVerify && (allyUpdated || enemyUpdated) {
		s.equip.rowsNeedVerify = false
	}
	s.mu.Unlock()
}

// onEquipmentTabDown 在开启装备价值且已校准按住 Tab 时调用：
// 优先复用近期缓存立即显示，再按节流与单飞规则异步刷新本机 playerlist。
func (s *spellTimerSession) onEquipmentTabDown(seq uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || !s.equip.enabled || !s.tabDown || s.tabSeq != seq || !s.calibrated {
		s.mu.Unlock()
		return
	}
	hasSnap := s.equip.hasSnapshot
	gen := s.equip.gen
	needRowWork := s.equip.rowsNeedVerify || !s.equip.allyRowsValid || (len(s.equip.allies) > 0 && countSpellTimerKnownRows(s.equip.allyRows) < len(s.equip.allies))
	s.mu.Unlock()

	if hasSnap {
		s.renderAndShowEquipmentOverlays(seq, gen)
	}
	if needRowWork {
		s.startEquipmentRowVerify(seq, gen)
	}
	s.triggerEquipmentFetch(seq)
}

// onEquipmentMaintenanceTick 复用现有 1s 维护 tick：长按 Tab 期间按每秒最多一次刷新装备价值，并按需校验行绑定。
func (s *spellTimerSession) onEquipmentMaintenanceTick(seq uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || !s.equip.enabled || !s.tabDown || s.tabSeq != seq || !s.calibrated || s.panelDragging {
		s.mu.Unlock()
		return
	}
	gen := s.equip.gen
	needRowWork := s.equip.rowsNeedVerify || !s.equip.allyRowsValid
	s.mu.Unlock()

	if needRowWork {
		s.startEquipmentRowVerify(seq, gen)
	}
	s.triggerEquipmentFetch(seq)
}

// startEquipmentRowVerify 单飞启动按需小条行校验，避免长按维护 tick 与首开 Tab 并发重复截小条。
func (s *spellTimerSession) startEquipmentRowVerify(seq, gen uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || !s.equip.enabled || !s.tabDown || s.tabSeq != seq || s.equip.gen != gen || !s.calibrated || s.panelDragging || s.equip.rowVerifyInFlight {
		s.mu.Unlock()
		return
	}
	s.equip.rowVerifyInFlight = true
	s.mu.Unlock()

	s.equipWG.Add(1)
	go func(expectSeq, expectGen uint64) {
		defer s.equipWG.Done()
		defer func() {
			s.mu.Lock()
			s.equip.rowVerifyInFlight = false
			s.mu.Unlock()
		}()
		defer recoverPanic("spell_timer.equip_row_verify")
		s.deps.RunLowPriority(func() {
			s.verifyEquipmentRowsIfNeeded(expectSeq)
			s.renderAndShowEquipmentOverlays(expectSeq, expectGen)
		})
	}(seq, gen)
}

func (s *spellTimerSession) equipRefreshInterval() time.Duration {
	if s.deps.EquipRefreshInterval > 0 {
		return s.deps.EquipRefreshInterval
	}
	return spellTimerEquipRefreshInterval
}

// triggerEquipmentFetch 单飞、限速、可取消地异步拉取本机 playerlist 并更新装备快照。
// 绝不阻塞点击链路，迟到或跨代次结果一律丢弃。
func (s *spellTimerSession) triggerEquipmentFetch(seq uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || !s.equip.enabled || !s.tabDown || s.tabSeq != seq || !s.calibrated || s.deps.LiveClient == nil {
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
	s.equip.fetchCancel = cancel
	s.equip.lastFetchAt = now
	s.equip.fetchCount++
	reqGen := s.equip.gen
	catalog := s.hasteCatalog
	s.mu.Unlock()

	s.equipWG.Add(1)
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
		// 仅清除当前这次在途标记（若期间已被取消并换代，不误清后续新请求状态）。
		if s.equip.gen == reqGen && s.tabSeq == seq {
			s.equip.fetchInFlight = false
			s.equip.fetchCancel = nil
		}
		valid := okData &&
			s.ctx.Err() == nil &&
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
	if !s.equip.enabled || !s.equip.hasSnapshot || !s.calibrated {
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

	enemyCol := buildCol(enemyTeam, s.enemies, s.layout.rows)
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
	if s.ctx.Err() != nil || !s.tabDown || !s.calibrated || !s.equip.enabled || !s.equip.hasSnapshot || s.panelDragging {
		s.mu.Unlock()
		return
	}
	curWidthU := s.activeTimerCardWidthULocked()
	changed := !s.equip.hasRenderedTimerWidth || curWidthU != s.equip.lastTimerWidthU
	s.mu.Unlock()
	if changed {
		s.renderAndShowEquipmentOverlays(0, 0)
	}
}

// renderAndShowEquipmentOverlays 渲染并更新左右两翼独立穿透窗。
// 静态命中跳过 Show/Move 且零位图上传；仅平移优先调用 Move；原生窗延迟至首次可显示才创建。
func (s *spellTimerSession) renderAndShowEquipmentOverlays(expectSeq, expectGen uint64) {
	s.mu.Lock()
	if s.ctx.Err() != nil || !s.tabDown || !s.calibrated || !s.equip.enabled {
		s.mu.Unlock()
		return
	}
	if expectSeq > 0 && s.tabSeq != expectSeq {
		s.mu.Unlock()
		return
	}
	if expectGen > 0 && s.equip.gen != expectGen {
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
			s.tabDown && s.calibrated && s.equip.enabled &&
			(expectSeq == 0 || s.tabSeq == expectSeq) &&
			(expectGen == 0 || s.equip.gen == expectGen) &&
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
		s.tabDown && s.calibrated && s.equip.enabled &&
		(expectSeq == 0 || s.tabSeq == expectSeq) &&
		(expectGen == 0 || s.equip.gen == expectGen)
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
	if !s.tabDown || !s.calibrated || !s.equip.enabled {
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
		s.renderAndShowEquipmentOverlays(0, 0)
		return true
	}
	return len(ops) > 0
}
