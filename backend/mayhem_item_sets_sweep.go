package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// 海斗商店方案的「仅海斗写入 / 同局不重复 / 每局结束删除」统一入口。
//
// 推荐文件格式没有队列字段，普通大乱斗同样是 map 12，所以「只在海斗出现」只能靠：
//  1. 手动写入前由后端确认当前对局就是海斗（与自动路径同一判定 isConfirmedMayhemAutoMatch）；
//  2. 每局结束（任意非活跃阶段）与应用启动/连接就绪时，按归属清单清扫本应用写入的全部海斗方案。
// 归属判定沿用 UID 正则 + 归属清单 SHA-256 + 删前 SameFile/SHA 复核：用户自建或手改的文件一律保留。

const (
	mayhemSweepReasonGameEnd   = "game_end"
	mayhemSweepReasonStartup   = "startup"
	mayhemSweepReasonActive    = "startup_active"
	mayhemSweepReasonNonMayhem = "non_mayhem"

	// mayhemSweepTimeout 单次清扫（含定位安装目录）的总超时。
	mayhemSweepTimeout = 10 * time.Second
)

// errMayhemNotMayhem 表示当前不在海克斯大乱斗对局内（含非活跃阶段、非海斗队列与经典版海斗）。
var errMayhemNotMayhem = errors.New("当前不是海克斯大乱斗对局")

// mayhemSweepResult 是一次清扫的统计结果。
type mayhemSweepResult struct {
	candidates int // 清扫前归属清单中位于当前推荐目录的条目数
	removed    int // 本次实际从磁盘与清单移除的条目数
	kept       int // 清扫后仍保留的条目数（用户手改、删除失败或被中止）
	failed     int // 失败条目数
}

// recordWrittenTitleLocked 登记本局已写入的方案标题，调用方须持有对应 state.mu。
func (r *mayhemAutoGameRecord) recordWrittenTitleLocked(championID int, kind, title, patch string) {
	if r.writtenTitles == nil {
		r.writtenTitles = map[int]map[string]string{}
	}
	if r.writtenTitles[championID] == nil {
		r.writtenTitles[championID] = map[string]string{}
	}
	r.writtenTitles[championID][kind] = title
	if patch != "" {
		r.writtenPatch = patch
	}
}

// ---------------------------------------------------------------------------
// 手动写入：模式校验与同局去重
// ---------------------------------------------------------------------------

// confirmMayhemManualGame 读取 gameflow 会话并确认当前处于活跃阶段的海斗对局，返回账号键、本局键与当前活跃阶段。
// 判定口径与自动写入完全一致（isConfirmedMayhemAutoMatch：KIWI / ARAM_MAYHEM、map 12、海斗队列、排除经典版）；
// 非活跃阶段也拒绝，否则写入后没有后续的局末事件来清理。
// 会话不存在（404）或不满足条件返回 errMayhemNotMayhem；读取失败返回 *mayhemClientUnavailableError。
func (a *app) confirmMayhemManualGame(ctx context.Context, client *LCUClient) (string, string, string, error) {
	var flow lcuGameflowSession
	if err := client.RequestJSON(ctx, http.MethodGet, "/lol-gameflow/v1/session", nil, &flow); err != nil {
		var httpErr *LCUHTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			return "", "", "", errMayhemNotMayhem
		}
		return "", "", "", &mayhemClientUnavailableError{err: err}
	}
	phase := strings.TrimSpace(flow.Phase)
	if !isMayhemAutoActivePhase(phase) {
		return "", "", "", errMayhemNotMayhem
	}

	// 选人阶段补读选人会话：用其 gameId 与站位生成与自动路径一致的本局键；读取失败时仅凭 gameflow 判定。
	var cs lcuChampSelectSession
	hasCS := false
	if phase == "ChampSelect" {
		if err := client.RequestJSON(ctx, http.MethodGet, "/lol-champ-select/v1/session", nil, &cs); err == nil {
			hasCS = true
		}
	}
	var csQueueID, csGameID int64
	var cell *int64
	if hasCS {
		if !mayhemChampSelectMatchesFlow(cs, flow) {
			return "", "", "", errMayhemNotMayhem
		}
		csQueueID, csGameID, cell = cs.QueueID, cs.GameID, cs.LocalPlayerCellID
	}
	queueID := flow.GameData.Queue.ID
	if queueID == 0 {
		queueID = csQueueID
	}
	if !isMayhemItemSetQueue(queueID) || !isConfirmedMayhemAutoMatch(flow, csQueueID) {
		return "", "", "", errMayhemNotMayhem
	}
	_, accountKey := a.currentMayhemAccountKey()
	return accountKey, mayhemAutoGameKey(csGameID, flow.GameData.GameID, queueID, cell), phase, nil
}

func mayhemManualGateReason(err error) string {
	if errors.Is(err, errMayhemNotMayhem) {
		return "notMayhem"
	}
	return "clientUnavailable"
}

// lookupMayhemWritten 返回本局已写入的方案及尚未写入的 kind。
func (a *app) lookupMayhemWritten(accountKey, gameKey string, championID int, kinds []string) ([]mayhemItemSetWritten, string, []string) {
	state := a.existingMayhemAutoState()
	if gameKey == "" || state == nil {
		return nil, "", kinds
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	rec, _ := state.lookupGameRecordLocked(accountKey, gameKey)
	if rec == nil {
		return nil, "", kinds
	}
	var written []mayhemItemSetWritten
	var pending []string
	for _, kind := range kinds {
		if title, ok := rec.writtenTitles[championID][kind]; ok {
			written = append(written, mayhemItemSetWritten{Kind: kind, Title: title})
			continue
		}
		pending = append(pending, kind)
	}
	return written, rec.writtenPatch, pending
}

type mayhemItemSetGame struct {
	account    string
	key        string
	phase      string
	state      *mayhemAutoItemSetState
	client     *LCUClient
	generation uint64
}

func (game mayhemItemSetGame) currentLocked() bool {
	return game.state.client == game.client && game.state.generation == game.generation
}

func (game mayhemItemSetGame) digest() string {
	if !strings.HasPrefix(game.key, "game:") || game.account == "" || game.account == "anonymous" {
		return ""
	}
	return mayhemSHA256Hex([]byte(mayhemAutoCompositeKey(game.account, game.key)))
}

// recordMayhemWritten 在推荐目录写锁内更新本局去重记录，并同步活跃阶段与对局键。
func (a *app) recordMayhemWritten(game mayhemItemSetGame, championID int, location settingsLocation, resp mayhemItemSetsApplyResponse) {
	if game.state == nil || game.key == "" || len(resp.Written) == 0 {
		return
	}
	state := game.state
	state.mu.Lock()
	defer state.mu.Unlock()
	rec, composite := state.lookupGameRecordLocked(game.account, game.key)
	if game.currentLocked() {
		// 登记成功时同步活跃阶段与对局键；仅当本次是旧 session 键且活跃局已升级为稳定 game 键时不回退活跃键。
		rec, _ = state.syncConfirmedGameLocked(game.account, game.key, game.phase)
	} else if rec == nil || composite != mayhemAutoCompositeKey(state.activeAccountKey, state.activeGameKey) {
		return
	}
	if rec == nil {
		return
	}
	if rec.appliedKinds[championID] == nil {
		rec.appliedKinds[championID] = map[string]bool{}
	}
	for _, w := range resp.Written {
		rec.appliedKinds[championID][w.Kind] = true
		rec.writtenChamps[championID] = true
		rec.recordWrittenTitleLocked(championID, w.Kind, w.Title, resp.Patch)
	}
	if rec.appliedKinds[championID][mayhemItemSetKindTopWinRate] && rec.appliedKinds[championID][mayhemItemSetKindTopGames] {
		rec.appliedChamps[championID] = true
	}
	rec.updatedAt = time.Now()
	state.activeSeq++
	state.lastNonMayhemSweepKey = ""
	if location.allowedRoot != "" {
		state.lastAutoLocation = &location
	}
}

// ---------------------------------------------------------------------------
// 清扫：按归属清单删除本应用写入的全部海斗方案
// ---------------------------------------------------------------------------

// hasMayhemManagedEntries 轻量判断归属清单是否为空；为空时清扫零 LCU、零目录 IO。
func (a *app) hasMayhemManagedEntries() bool {
	a.itemSetMu.Lock()
	defer a.itemSetMu.Unlock()
	manifest := a.loadMayhemManifestLocked()
	return len(manifest.Entries) > 0
}

// resolveMayhemSweepLocation 解析待清扫的游戏安装位置，不依赖内存位置也能工作：
// 局末优先复用最近一次写入记下的位置（省一次 LCU 请求），没有时从 LCU 安装目录重新解析；
// 启动补偿时内存位置可能已过期，优先向 LCU 重新解析，取不到再退回内存位置。
func (a *app) resolveMayhemSweepLocation(ctx context.Context, client *LCUClient, preferLCU bool) (settingsLocation, error) {
	cached := func() (settingsLocation, bool) {
		state := a.existingMayhemAutoState()
		if state == nil {
			return settingsLocation{}, false
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.lastAutoLocation == nil {
			return settingsLocation{}, false
		}
		return *state.lastAutoLocation, true
	}
	if !preferLCU {
		if location, ok := cached(); ok {
			return location, nil
		}
	}
	var locateErr error
	if client != nil {
		location, err := locateMayhemGameSettingsReadOnly(ctx, client)
		if err == nil {
			return location, nil
		}
		locateErr = err
	}
	if preferLCU {
		if location, ok := cached(); ok {
			return location, nil
		}
	}
	if locateErr == nil {
		locateErr = &mayhemClientUnavailableError{err: errors.New("未连接英雄联盟客户端")}
	}
	return settingsLocation{}, locateErr
}

// countMayhemManifestEntriesInDir 统计归属清单中位于指定推荐目录的条目数。
func countMayhemManifestEntriesInDir(manifest *mayhemItemSetManifest, dir string) int {
	count := 0
	for _, entry := range manifest.Entries {
		if sameResolvedPath(entry.Dir, dir) {
			count++
		}
	}
	return count
}

// sweepMayhemManagedItemSets 删除归属清单内、且文件 SHA-256 仍与清单一致的全部海斗方案文件。
// - 不依赖自动写入开关：这些文件都由用户点击或主动开启自动写入而产生，局末必须清掉；
// - 用户自建文件、被手改的文件、符号链接、R298 推荐文件一律保留；
// - 幂等：清单为空时零 LCU、零目录 IO；可被多个阶段事件重复调用；
// - 新一局已在进行（观察到活跃阶段）或客户端连接已变化时中止，绝不误删新一局刚写入的方案。
func (a *app) sweepMayhemManagedItemSets(ctx context.Context, client *LCUClient, reason string, writtenBefore time.Time) mayhemSweepResult {
	var res mayhemSweepResult
	if a == nil || ctx.Err() != nil || !a.hasMayhemManagedEntries() {
		return res
	}
	started := time.Now()
	logSweep := func(result string) {
		a.recordDiagnostic(map[string]any{
			"event": "mayhem_item_sets_sweep", "reason": reason, "result": result,
			"candidates": res.candidates, "removed": res.removed, "kept": res.kept, "failed": res.failed,
			"duration_ms": time.Since(started).Milliseconds(),
		})
	}

	location, err := a.resolveMayhemSweepLocation(ctx, client, reason != mayhemSweepReasonGameEnd)
	if err != nil {
		if ctx.Err() == nil {
			res.failed = 1
			logSweep("location_unavailable")
		}
		return res
	}

	inspectActive := reason == mayhemSweepReasonNonMayhem || reason == mayhemSweepReasonActive
	beforeWrite := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var accountKey string
		if client != nil {
			currClient, currSummoner, err := a.gameplayClient()
			if err != nil || currClient != client {
				return errors.New("客户端连接已变化")
			}
			accountKey = mayhemAutoAccountKey(currSummoner)
		} else {
			_, accountKey = a.currentMayhemAccountKey()
		}
		if !inspectActive {
			if state := a.existingMayhemAutoState(); state != nil {
				state.mu.Lock()
				active := state.hasActiveGameForSweepLocked(accountKey, writtenBefore)
				state.mu.Unlock()
				if active {
					return errors.New("新一局已开始")
				}
			}
		}
		return nil
	}

	a.itemSetMu.Lock()
	defer a.itemSetMu.Unlock()
	if err := beforeWrite(); err != nil {
		return res
	}
	cleanup := mayhemCleanupOptions{cleanupCrossChampions: true, writtenBefore: writtenBefore}
	if inspectActive {
		if client == nil {
			return res
		}
		var flow lcuGameflowSession
		if err := client.RequestJSON(ctx, http.MethodGet, "/lol-gameflow/v1/session", nil, &flow); err != nil {
			return res
		}
		if !isMayhemSweepNonMayhemFlow(flow) {
			if reason != mayhemSweepReasonActive || !isMayhemAutoActivePhase(strings.TrimSpace(flow.Phase)) ||
				flow.GameData.GameID <= 0 || !isConfirmedMayhemAutoMatch(flow, 0) {
				return res
			}
			key := mayhemAutoGameKey(0, flow.GameData.GameID, flow.GameData.Queue.ID, nil)
			_, account := a.currentMayhemAccountKey()
			cleanup.keepGameDigest = (mayhemItemSetGame{account: account, key: key}).digest()
			if cleanup.keepGameDigest == "" {
				return res
			}
			cleanup.keepUnknownGame = true
		}
	}
	handle, err := openVerifiedMayhemDir(location, false)
	if err != nil {
		res.failed = 1
		a.recordDiagnostic(map[string]any{"event": "mayhem_item_sets_cleanup_failed", "stage": "sweep_open", "reason": safeDiagnosticReason(err)})
		logSweep("open_failed")
		return res
	}
	if handle == nil {
		return res
	}
	defer handle.Close()

	manifest := a.loadMayhemManifestLocked()
	// 先剔除磁盘上已不存在的清单条目（用户自行删过文件），避免清单永久非空而每次都重复定位与扫描。
	pruned := false
	for _, entry := range manifest.Entries {
		if !sameResolvedPath(entry.Dir, handle.dir) {
			continue
		}
		if _, statErr := handle.root.Lstat(entry.Name); errors.Is(statErr, os.ErrNotExist) && manifest.remove(entry.Dir, entry.Name) {
			pruned = true
		}
	}
	if pruned {
		if err := a.saveMayhemManifestLocked(manifest); err != nil {
			a.recordDiagnostic(map[string]any{"event": "mayhem_item_sets_manifest_save_failed", "stage": "sweep_prune", "reason": safeDiagnosticReason(err)})
		}
	}

	res.candidates = countMayhemManifestEntriesInDir(manifest, handle.dir)
	if res.candidates == 0 {
		return res
	}
	removed, failedItems := a.cleanupStaleMayhemItemSetsLocked(handle, manifest, cleanup, beforeWrite)
	res.removed = removed
	res.kept = res.candidates - removed
	if res.kept < 0 {
		res.kept = 0
	}
	res.failed = len(failedItems)

	// 只在有实际动作、有失败或启动补偿时写日志，避免每个非活跃阶段事件都刷一条「全部保留」。
	if res.removed > 0 || res.failed > 0 || reason == mayhemSweepReasonStartup {
		logSweep("done")
	}
	return res
}

// scheduleMayhemManagedSweep 异步执行一次局末清扫；新触发会取消仍在进行的上一次（清扫幂等，由最新一次收尾）。
func (a *app) scheduleMayhemManagedSweep(client *LCUClient, reason string) {
	if a == nil {
		return
	}
	writtenBefore := time.Now()
	state := a.mayhemAutoState()
	state.mu.Lock()
	if state.cleanupCancel != nil {
		state.cleanupCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), mayhemSweepTimeout)
	state.cleanupGen++
	gen := state.cleanupGen
	state.cleanupCancel = cancel
	state.cleanupWG.Add(1)
	state.mu.Unlock()

	a.goSafe("mayhem-item-sets-sweep", func() {
		defer state.cleanupWG.Done()
		defer func() {
			state.mu.Lock()
			if state.cleanupGen == gen && state.cleanupCancel != nil {
				state.cleanupCancel()
				state.cleanupCancel = nil
			}
			state.mu.Unlock()
		}()
		a.sweepMayhemManagedItemSets(ctx, client, reason, writtenBefore)
	})
}

// isMayhemSweepNonMayhemFlow 要求活跃对局的队列、地图与模式均已确认。
func isMayhemSweepNonMayhemFlow(flow lcuGameflowSession) bool {
	queue := flow.GameData.Queue
	mode := firstNonEmpty(queue.GameMode, flow.Map.GameMode)
	return isMayhemAutoActivePhase(strings.TrimSpace(flow.Phase)) &&
		queue.ID > 0 && (queue.MapID > 0 || flow.Map.ID > 0) && strings.TrimSpace(mode) != "" &&
		!isConfirmedMayhemAutoMatch(flow, 0)
}

// mayhemNonMayhemSweepKey 生成非海斗对局去重键，避免同一普通对局内重复 session 事件反复触发清扫。
func mayhemNonMayhemSweepKey(flow lcuGameflowSession) string {
	queue := flow.GameData.Queue
	if flow.GameData.GameID > 0 {
		return fmt.Sprintf("game:%d:%d", queue.ID, flow.GameData.GameID)
	}
	mode := strings.ToUpper(strings.TrimSpace(firstNonEmpty(queue.GameMode, flow.Map.GameMode)))
	mapID := queue.MapID
	if mapID == 0 {
		mapID = flow.Map.ID
	}
	return fmt.Sprintf("queue:%d:%s:%d", queue.ID, mode, mapID)
}

// scheduleMayhemNonMayhemSweep 在非海斗对局事件中按「同一连接 + 同一对局」去重后触发清扫。
func (a *app) scheduleMayhemNonMayhemSweep(client *LCUClient, flow lcuGameflowSession) {
	if a == nil || client == nil || !a.hasMayhemManagedEntries() {
		return
	}
	sweepKey := mayhemNonMayhemSweepKey(flow)
	state := a.mayhemAutoState()
	state.mu.Lock()
	state.bindClientLocked(client)
	if state.lastNonMayhemSweepKey == sweepKey {
		state.mu.Unlock()
		return
	}
	state.lastNonMayhemSweepKey = sweepKey
	state.mu.Unlock()
	a.scheduleMayhemManagedSweep(client, mayhemSweepReasonNonMayhem)
}

// runMayhemStartupSweep 在事件流就绪时补偿清理，活跃海斗局只清理明确属于其他局的方案。
func (a *app) runMayhemStartupSweep(ctx context.Context, client *LCUClient) mayhemSweepResult {
	if a == nil || client == nil || ctx.Err() != nil || !a.hasMayhemManagedEntries() {
		return mayhemSweepResult{}
	}
	writtenBefore := time.Now()
	var prevActiveSeq uint64
	if state := a.existingMayhemAutoState(); state != nil {
		state.mu.Lock()
		prevActiveSeq = state.activeSeq
		state.mu.Unlock()
	}
	var phase string
	if err := client.RequestJSON(ctx, http.MethodGet, "/lol-gameflow/v1/gameflow-phase", nil, &phase); err != nil {
		return mayhemSweepResult{}
	}
	phase = strings.TrimSpace(phase)
	if phase == "" {
		return mayhemSweepResult{}
	}
	reason := mayhemSweepReasonStartup
	if isMayhemAutoActivePhase(phase) {
		reason = mayhemSweepReasonActive
	} else if state := a.existingMayhemAutoState(); state != nil {
		// LCU 实时确认处于非活跃阶段：仅当查询期间未发生新局活跃/写入变更时清理旧局活跃态，
		// 既放行断连重连期间已结束对局的补偿清扫，又绝不误清并发开启的新局保护。
		_, accountKey := a.currentMayhemAccountKey()
		state.mu.Lock()
		if state.activeSeq == prevActiveSeq && !state.hasInFlightLocked() && (state.client == nil || state.client == client) {
			state.clearInactiveAccountGamesLocked(accountKey)
		}
		state.mu.Unlock()
	}
	return a.sweepMayhemManagedItemSets(ctx, client, reason, writtenBefore)
}

// triggerMayhemStartupSweep 异步触发启动补偿清理，供连接管理在事件流就绪时调用。
func (a *app) triggerMayhemStartupSweep(parent context.Context, client *LCUClient) {
	if a == nil || client == nil || parent.Err() != nil {
		return
	}
	a.goSafe("mayhem-item-sets-startup-sweep", func() {
		ctx, cancel := context.WithTimeout(parent, mayhemSweepTimeout)
		defer cancel()
		a.runMayhemStartupSweep(ctx, client)
	})
}
