package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// mayhemItemSetUIDPrefix 海斗流派装备方案的唯一标识与文件名前缀。
	// 与 R298/R71 使用的 deep-legends-v2-recommended 以及旧版 deep-legends-v1-* 完全隔离，互不覆盖。
	mayhemItemSetUIDPrefix = "deep-legends-mayhem-"

	mayhemItemSetKindTopWinRate = "topWinRate"
	mayhemItemSetKindTopGames   = "topGames"

	// mayhemItemSetMaxTitleRunes 海斗装备方案标题最大字符数。
	// 依据：与现有装备方案校验（backend/gameplay.go validateGameplayItemSetRequest 中块标题上限 64 rune）保持一致，
	// 可完整容纳常规 2-3 个中文海克斯组合名加 1 位小数胜率（如「小蜜蜂+牙仙子+回归基本功 58.8%」约 19 rune）；
	// 超出时由 mayhemItemSetTitle 按「先去胜率、再仅截短最后一个海克斯名」规则裁剪。
	mayhemItemSetMaxTitleRunes = 64

	// mayhemItemSetMaxBytes 单个推荐方案文件读写上限，沿用 item_set_recommended.go 的 64 KiB 上限。
	mayhemItemSetMaxBytes = 64 << 10

	// mayhemItemSetMapID 海克斯大乱斗对应嚎哭深渊地图编号（Map 12）。
	mayhemItemSetMapID int64 = 12
)

// managedMayhemItemSetPattern 精确约束助手自建海斗装备方案的 UID 形状，
// 任何不符合该形状的方案文件都不视作本助手所有，绝不覆盖或删除。
var managedMayhemItemSetPattern = regexp.MustCompile(`^deep-legends-mayhem-([1-9][0-9]*)-(topWinRate|topGames)$`)

// mayhemAutoWriteDebounce 海斗选人切换英雄后的自动写入防抖时长，沿用 R298 在 ARAM/海斗模式下的 1500ms 策略。
// 设为包级变量便于单元测试将其调整为 0 以加速验证。
var mayhemAutoWriteDebounce = 1500 * time.Millisecond

// mayhemItemSetsApplyRequest 对应 POST /api/mayhem/item-sets/apply 的请求结构（C1）。
type mayhemItemSetsApplyRequest struct {
	ChampionID int      `json:"championId"`
	Kinds      []string `json:"kinds,omitempty"`
}

// mayhemItemSetWritten 表示已成功写入的一套海斗流派装备方案。
type mayhemItemSetWritten struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`
}

// mayhemItemSetSkipped 表示因无合格流派而跳过的 kind。
type mayhemItemSetSkipped struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// mayhemItemSetsApplyResponse 对应 POST /api/mayhem/item-sets/apply 的 200 响应结构（C1）。
type mayhemItemSetsApplyResponse struct {
	ChampionID int                    `json:"championId"`
	Patch      string                 `json:"patch"`
	Written    []mayhemItemSetWritten `json:"written"`
	Skipped    []mayhemItemSetSkipped `json:"skipped"`
}

type mayhemClientUnavailableError struct {
	err error
}

func (e *mayhemClientUnavailableError) Error() string { return e.err.Error() }
func (e *mayhemClientUnavailableError) Unwrap() error { return e.err }

func defaultMayhemItemSetKinds() []string {
	return []string{mayhemItemSetKindTopWinRate, mayhemItemSetKindTopGames}
}

// parseMayhemItemSetKinds 校验并规范化请求中的 kinds：省略时默认两套都写，未知 kind 返回错误。
func parseMayhemItemSetKinds(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return defaultMayhemItemSetKinds(), nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, kind := range raw {
		switch kind {
		case mayhemItemSetKindTopWinRate, mayhemItemSetKindTopGames:
			if !seen[kind] {
				seen[kind] = true
				out = append(out, kind)
			}
		default:
			return nil, fmt.Errorf("unknown kind: %q", kind)
		}
	}
	return out, nil
}

func mayhemItemSetUID(championID int, kind string) string {
	return fmt.Sprintf("%s%d-%s", mayhemItemSetUIDPrefix, championID, kind)
}

func parseManagedMayhemItemSetUID(uid string) (int, string, bool) {
	matches := managedMayhemItemSetPattern.FindStringSubmatch(uid)
	if len(matches) != 3 {
		return 0, "", false
	}
	championID, err := strconv.Atoi(matches[1])
	if err != nil || championID <= 0 {
		return 0, "", false
	}
	return championID, matches[2], true
}

func normalizeMayhemItemID(id int) int64 {
	if id <= 0 {
		return 0
	}
	itemID := int64(id)
	if replacement, ok := gameplayItemSetPurchasableReplacements[itemID]; ok {
		return replacement
	}
	return itemID
}

// buildMayhemItemSetBlocks 将流派的出门装、鞋子、核心装组装为游戏推荐文件块。
// 出门装保留同 ID 重复项计数（如两本增幅典籍）；鞋子与核心装按原序去重。
func buildMayhemItemSetBlocks(st MayhemStyle) []recommendedItemSetBlock {
	blocks := make([]recommendedItemSetBlock, 0, 3)

	if len(st.StarterItems) > 0 {
		items := make([]lcuItemSetItem, 0, len(st.StarterItems))
		indexByID := make(map[int64]int, len(st.StarterItems))
		for _, rawID := range st.StarterItems {
			itemID := normalizeMayhemItemID(rawID)
			if itemID <= 0 {
				continue
			}
			if idx, exists := indexByID[itemID]; exists {
				if items[idx].Count < 6 {
					items[idx].Count++
				}
				continue
			}
			indexByID[itemID] = len(items)
			items = append(items, lcuItemSetItem{ID: strconv.FormatInt(itemID, 10), Count: 1})
		}
		if len(items) > 0 {
			blocks = append(blocks, recommendedItemSetBlock{Type: "出门装", Items: items})
		}
	}

	appendUniqueBlock := func(blockType string, rawIDs []int) {
		if len(rawIDs) == 0 {
			return
		}
		items := make([]lcuItemSetItem, 0, len(rawIDs))
		seen := make(map[int64]bool, len(rawIDs))
		for _, rawID := range rawIDs {
			itemID := normalizeMayhemItemID(rawID)
			if itemID <= 0 || seen[itemID] {
				continue
			}
			seen[itemID] = true
			items = append(items, lcuItemSetItem{ID: strconv.FormatInt(itemID, 10), Count: 1})
		}
		if len(items) > 0 {
			blocks = append(blocks, recommendedItemSetBlock{Type: blockType, Items: items})
		}
	}

	appendUniqueBlock("鞋子", st.Boots)
	appendUniqueBlock("核心出装", st.CoreItems)
	return blocks
}

// buildMayhemRecommendedItemSet 构造单个海斗流派的推荐装备方案对象。
func buildMayhemRecommendedItemSet(championID int, st MayhemStyle) (recommendedItemSet, bool) {
	if championID <= 0 {
		return recommendedItemSet{}, false
	}
	if st.Kind != mayhemItemSetKindTopWinRate && st.Kind != mayhemItemSetKindTopGames {
		return recommendedItemSet{}, false
	}
	title := mayhemItemSetTitle(st, mayhemItemSetMaxTitleRunes)
	if title == "" {
		return recommendedItemSet{}, false
	}
	blocks := buildMayhemItemSetBlocks(st)
	if len(blocks) == 0 {
		return recommendedItemSet{}, false
	}
	sortRank := 0
	if st.Kind == mayhemItemSetKindTopGames {
		sortRank = 1
	}
	return recommendedItemSet{
		UID:                 mayhemItemSetUID(championID, st.Kind),
		Title:               title,
		SortRank:            sortRank,
		Type:                "global",
		Map:                 "any",
		Mode:                "any",
		Blocks:              blocks,
		AssociatedChampions: []int64{int64(championID)},
		AssociatedMaps:      []int64{mayhemItemSetMapID},
		PreferredItemSlots:  []lcuPreferredItemSlot{},
	}, true
}

// locateMayhemRecommendedDir 定位并校验客户端的 Config/Global/Recommended 目录。
// 复用 locateGameSettings 与 recommendedDirectory，并将“找不到安装目录/游戏程序”归类为客户端不可用（409）。
func locateMayhemRecommendedDir(ctx context.Context, client *LCUClient) (string, error) {
	if client == nil {
		return "", &mayhemClientUnavailableError{err: errors.New("未连接英雄联盟客户端")}
	}
	location, err := locateGameSettings(ctx, client)
	if err != nil {
		return "", &mayhemClientUnavailableError{err: err}
	}
	dir, err := recommendedDirectory(location)
	if err != nil {
		switch err.Error() {
		case "游戏安装路径无效", "游戏安装目录不可用", "游戏目录超出客户端安装范围", "未找到游戏程序，已停止写入推荐方案":
			return "", &mayhemClientUnavailableError{err: err}
		default:
			return "", err
		}
	}
	return dir, nil
}

// readOwnedMayhemItemSetFile 校验文件是否为常规本地文件且其 JSON 内的 UID 严格等于 expectedUID。
// 防范符号链接跳转、超大文件与 TOCTOU 替换。
func readOwnedMayhemItemSetFile(file string, expectedUID string) ([]byte, os.FileInfo, error) {
	stat, err := os.Lstat(file)
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil || !stat.Mode().IsRegular() || stat.Mode()&os.ModeSymlink != 0 || stat.Size() > mayhemItemSetMaxBytes {
		return nil, nil, errors.New("海斗推荐文件不可安全替换")
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, nil, errors.New("海斗推荐文件不可读取")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(stat, opened) {
		return nil, nil, errors.New("海斗推荐文件已变化")
	}
	data, err := io.ReadAll(io.LimitReader(f, mayhemItemSetMaxBytes+1))
	if err != nil || len(data) > mayhemItemSetMaxBytes {
		return nil, nil, errors.New("海斗推荐文件不可读取或过大")
	}
	var previous recommendedItemSet
	if json.Unmarshal(data, &previous) != nil || previous.UID != expectedUID {
		return nil, nil, errors.New("同名推荐文件不属于 Deep Legends 海斗方案，已保留原文件")
	}
	if _, _, ok := parseManagedMayhemItemSetUID(previous.UID); !ok {
		return nil, nil, errors.New("推荐文件标识不符合海斗方案格式，已保留原文件")
	}
	return data, stat, nil
}

// writeMayhemItemSets 原子写入本次各流派方案并做写后回读校验，成功后清理助手遗留的旧海斗方案。
func writeMayhemItemSets(dir string, championID int, requestedKinds []string, sets []recommendedItemSet, beforeWrite func() error) error {
	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return err
		}
	}

	writtenUIDs := make(map[string]bool, len(sets))
	for _, set := range sets {
		parsedChamp, _, ok := parseManagedMayhemItemSetUID(set.UID)
		if !ok || parsedChamp != championID {
			return errors.New("海斗推荐方案标识无效")
		}
		file := filepath.Join(dir, set.UID+".json")
		if _, _, err := readOwnedMayhemItemSetFile(file, set.UID); err != nil {
			return err
		}
		data, err := json.Marshal(set)
		if err != nil || len(data) > mayhemItemSetMaxBytes {
			return errors.New("海斗推荐方案数据无效")
		}
		if beforeWrite != nil {
			if err := beforeWrite(); err != nil {
				return err
			}
		}
		if err := atomicWriteFile(file, data, 0644); err != nil {
			return errors.New("海斗推荐文件写入失败，请检查目录权限")
		}
		verifiedData, _, err := readOwnedMayhemItemSetFile(file, set.UID)
		if err != nil {
			return errors.New("海斗推荐文件写后校验失败")
		}
		var verified recommendedItemSet
		if err := json.Unmarshal(verifiedData, &verified); err != nil || !reflect.DeepEqual(set, verified) {
			return errors.New("海斗推荐文件写后回读不一致")
		}
		writtenUIDs[set.UID] = true
	}

	cleanupStaleMayhemItemSets(dir, championID, requestedKinds, writtenUIDs, beforeWrite)
	return nil
}

// cleanupStaleMayhemItemSets 只清理已通过文件名与内部 UID 双向归属校验的旧海斗方案：
// 1. 其他英雄遗留的 deep-legends-mayhem-<other>-<kind>.json；
// 2. 当前英雄本次请求过但无合格流派（skipped）的对应 kind 旧文件。
// 绝不触碰用户自有方案、伪造文件名但 UID 不匹配的方案、R298 的 deep-legends-v2-recommended.json 及符号链接。
func cleanupStaleMayhemItemSets(dir string, championID int, requestedKinds []string, writtenUIDs map[string]bool, beforeWrite func() error) {
	entries, err := boundedRecommendationEntries(dir, 256)
	if err != nil {
		return
	}
	requestedSet := make(map[string]bool, len(requestedKinds))
	for _, kind := range requestedKinds {
		requestedSet[kind] = true
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, mayhemItemSetUIDPrefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		uid := strings.TrimSuffix(name, ".json")
		fileChampID, fileKind, ok := parseManagedMayhemItemSetUID(uid)
		if !ok || writtenUIDs[uid] {
			continue
		}
		// 同英雄未在本次请求的 kind 保留不动，避免分次写入不同流派时互相清除。
		if fileChampID == championID && !requestedSet[fileKind] {
			continue
		}
		file := filepath.Join(dir, name)
		_, originalStat, err := readOwnedMayhemItemSetFile(file, uid)
		if err != nil || originalStat == nil {
			continue
		}
		if beforeWrite != nil {
			if beforeWrite() != nil {
				return
			}
		}
		latestStat, err := os.Lstat(file)
		if err != nil || !latestStat.Mode().IsRegular() || latestStat.Mode()&os.ModeSymlink != 0 || !os.SameFile(originalStat, latestStat) {
			continue
		}
		_ = os.Remove(file)
	}
}

func writeMayhemJSONError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

// applyMayhemItemSets 执行完整的海斗流派装备方案拉取与落盘流程，供手动 HTTP 接口与自动写入复用。
func (a *app) applyMayhemItemSets(ctx context.Context, client *LCUClient, championID int, kinds []string, source string, beforeWrite func() error) (mayhemItemSetsApplyResponse, int, error) {
	dir, err := locateMayhemRecommendedDir(ctx, client)
	if err != nil {
		var unavailable *mayhemClientUnavailableError
		if errors.As(err, &unavailable) {
			return mayhemItemSetsApplyResponse{}, http.StatusConflict, err
		}
		return mayhemItemSetsApplyResponse{}, http.StatusInternalServerError, err
	}

	stylesResult, err := a.championDataProvider().loadMayhemStyles(ctx, championID)
	if err != nil {
		return mayhemItemSetsApplyResponse{}, http.StatusBadGateway, err
	}

	styleByKind := make(map[string]MayhemStyle, len(stylesResult.Styles))
	for _, st := range stylesResult.Styles {
		if st.Kind != "" {
			styleByKind[st.Kind] = st
		}
	}

	resp := mayhemItemSetsApplyResponse{
		ChampionID: championID,
		Patch:      stylesResult.Patch,
		Written:    []mayhemItemSetWritten{},
		Skipped:    []mayhemItemSetSkipped{},
	}
	setsToWrite := make([]recommendedItemSet, 0, len(kinds))
	for _, kind := range kinds {
		st, found := styleByKind[kind]
		if !found {
			resp.Skipped = append(resp.Skipped, mayhemItemSetSkipped{Kind: kind, Reason: "noStyle"})
			continue
		}
		set, ok := buildMayhemRecommendedItemSet(championID, st)
		if !ok {
			resp.Skipped = append(resp.Skipped, mayhemItemSetSkipped{Kind: kind, Reason: "noStyle"})
			continue
		}
		setsToWrite = append(setsToWrite, set)
		resp.Written = append(resp.Written, mayhemItemSetWritten{Kind: kind, Title: set.Title})
	}

	a.itemSetMu.Lock()
	writeErr := writeMayhemItemSets(dir, championID, kinds, setsToWrite, beforeWrite)
	a.itemSetMu.Unlock()
	if writeErr != nil {
		return mayhemItemSetsApplyResponse{}, http.StatusInternalServerError, writeErr
	}

	a.recordDiagnostic(map[string]any{
		"event":         "mayhem_item_sets_apply",
		"source":        source,
		"champion_id":   championID,
		"written_count": len(resp.Written),
		"skipped_count": len(resp.Skipped),
	})
	return resp, http.StatusOK, nil
}

// handleMayhemItemSetsApply 处理 POST /api/mayhem/item-sets/apply（接口约定 C1）。
func (a *app) handleMayhemItemSetsApply(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	defer r.Body.Close()

	var req mayhemItemSetsApplyRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeMayhemJSONError(w, http.StatusBadRequest, "invalidRequest")
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		writeMayhemJSONError(w, http.StatusBadRequest, "invalidRequest")
		return
	}
	if req.ChampionID <= 0 || req.ChampionID > 100000 {
		writeMayhemJSONError(w, http.StatusBadRequest, "invalidRequest")
		return
	}
	kinds, err := parseMayhemItemSetKinds(req.Kinds)
	if err != nil {
		writeMayhemJSONError(w, http.StatusBadRequest, "invalidRequest")
		return
	}

	client, _, err := a.gameplayClient()
	if err != nil {
		writeMayhemJSONError(w, http.StatusConflict, "clientUnavailable")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 18*time.Second)
	defer cancel()

	beforeWrite := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		latestClient, _, latestErr := a.gameplayClient()
		if latestErr != nil || latestClient != client {
			return &mayhemClientUnavailableError{err: errors.New("客户端连接已变化")}
		}
		return nil
	}

	resp, status, err := a.applyMayhemItemSets(ctx, client, req.ChampionID, kinds, "manual", beforeWrite)
	if err != nil {
		var unavailable *mayhemClientUnavailableError
		if status == http.StatusConflict || errors.As(err, &unavailable) {
			writeMayhemJSONError(w, http.StatusConflict, "clientUnavailable")
			return
		}
		if status == http.StatusBadGateway {
			writeMayhemJSONError(w, http.StatusBadGateway, "upstreamUnavailable")
			return
		}
		writeMayhemJSONError(w, http.StatusInternalServerError, "writeFailed")
		return
	}
	respondJSON(w, resp)
}

// ---------------------------------------------------------------------------
// 自动写入：海斗对局本人英雄确定后自动写入，每局每英雄最多写一次。
// 状态按 *app 独立维护在本文件内，避免修改 main.go 的 app 结构体定义。
// ---------------------------------------------------------------------------

type mayhemAutoItemSetState struct {
	mu           sync.Mutex
	client       *LCUClient
	gameKey      string
	applied      map[int]bool
	inFlight     map[int]bool
	pendingChamp int
	changedAt    time.Time
	cancel       context.CancelFunc
	generation   uint64
	processing   bool
	queued       bool
}

var (
	mayhemAutoStatesMu sync.Mutex
	mayhemAutoStates   = map[*app]*mayhemAutoItemSetState{}
)

func (a *app) mayhemAutoState() *mayhemAutoItemSetState {
	mayhemAutoStatesMu.Lock()
	defer mayhemAutoStatesMu.Unlock()
	state := mayhemAutoStates[a]
	if state == nil {
		state = &mayhemAutoItemSetState{
			applied:  map[int]bool{},
			inFlight: map[int]bool{},
		}
		mayhemAutoStates[a] = state
	}
	return state
}

// isMayhemAutoMatch 复用后端现有的海斗模式判定（resolveGameplayRecommendationMode），
// 与前端 gameplay.js:6642 口径一致：queue 2300/2400/3270 或 KIWI/ARAM_MAYHEM + map 12，排除经典版 ARAM_MAYHEM_CLASSIC。
func isMayhemAutoMatch(queueID int64, gameMode string, mapID int64) bool {
	return resolveGameplayRecommendationMode(queueID, gameMode, mapID).InternalMode == "hextech-aram"
}

func isMayhemAutoActivePhase(phase string) bool {
	switch phase {
	case "ChampSelect", "GameStart", "InProgress", "Reconnect":
		return true
	default:
		return false
	}
}

func mayhemAutoGameKey(csGameID, flowGameID, queueID int64, cellID *int64) string {
	gameID := csGameID
	if gameID <= 0 {
		gameID = flowGameID
	}
	if gameID > 0 {
		return fmt.Sprintf("game:%d", gameID)
	}
	cell := int64(-1)
	if cellID != nil {
		cell = *cellID
	}
	return fmt.Sprintf("session:%d:%d", queueID, cell)
}

func mayhemGameflowSelfChampion(flow lcuGameflowSession, current Summoner) int64 {
	for _, team := range [][]lcuLivePlayer{flow.GameData.TeamOne, flow.GameData.TeamTwo} {
		for _, p := range team {
			if p.ChampionID <= 0 {
				continue
			}
			if current.PUUID != "" && (strings.EqualFold(p.PUUID, current.PUUID) || strings.EqualFold(p.ObfuscatedPUUID, current.PUUID)) {
				return p.ChampionID
			}
			if current.SummonerID > 0 && (p.SummonerID == current.SummonerID || p.ObfuscatedSummonerID == current.SummonerID) {
				return p.ChampionID
			}
		}
	}
	return 0
}

// resetMayhemAutoItemSets 取消未完成的自动写入并清空本局去重记录（在客户端断开或对局结束时调用）。
func (a *app) resetMayhemAutoItemSets() {
	if a == nil {
		return
	}
	mayhemAutoStatesMu.Lock()
	state := mayhemAutoStates[a]
	mayhemAutoStatesMu.Unlock()
	if state == nil {
		return
	}
	state.mu.Lock()
	if state.cancel != nil {
		state.cancel()
		state.cancel = nil
	}
	state.client = nil
	state.gameKey = ""
	state.applied = map[int]bool{}
	state.inFlight = map[int]bool{}
	state.pendingChamp = 0
	state.changedAt = time.Time{}
	state.generation++
	state.mu.Unlock()
}

// observeMayhemAutoItemSetEvent 在 LCU 事件流中感知阶段与选人变化，并按需触发自动写入。
func (a *app) observeMayhemAutoItemSetEvent(ctx context.Context, client *LCUClient, event LCUEvent) {
	if a == nil || client == nil {
		return
	}
	uri := strings.ToLower(event.URI)
	switch uri {
	case "/lol-gameflow/v1/gameflow-phase":
		var phase string
		if json.Unmarshal(event.Data, &phase) != nil || phase == "" {
			return
		}
		if !isMayhemAutoActivePhase(phase) {
			a.resetMayhemAutoItemSets()
			return
		}
		if !a.mayhemAssistEnabled("autoWriteItemSets") {
			return
		}
		a.triggerMayhemAutoItemSet(ctx, client)
	case "/lol-champ-select/v1/session":
		if !a.mayhemAssistEnabled("autoWriteItemSets") {
			return
		}
		if event.EventType == "Delete" || strings.TrimSpace(string(event.Data)) == "null" {
			return
		}
		var session lcuChampSelectSession
		if json.Unmarshal(event.Data, &session) == nil {
			champID := int(champSelectCurrentChampion(session))
			state := a.mayhemAutoState()
			state.mu.Lock()
			if state.client == client && champID != state.pendingChamp {
				state.pendingChamp = champID
				state.changedAt = time.Now()
				if state.cancel != nil {
					state.cancel()
					state.cancel = nil
				}
			}
			state.mu.Unlock()
		}
		a.triggerMayhemAutoItemSet(ctx, client)
	}
}

// triggerMayhemAutoItemSet 异步单飞触发一次海斗自动写入检查；开关关闭时不产生任何 LCU/网络/磁盘开销。
func (a *app) triggerMayhemAutoItemSet(parent context.Context, client *LCUClient) {
	if a == nil || client == nil || !a.mayhemAssistEnabled("autoWriteItemSets") {
		return
	}
	state := a.mayhemAutoState()
	state.mu.Lock()
	if state.processing {
		state.queued = true
		state.mu.Unlock()
		return
	}
	state.processing = true
	state.mu.Unlock()

	a.goSafe("mayhem-auto-item-sets", func() {
		defer func() {
			state.mu.Lock()
			state.processing = false
			queued := state.queued
			state.queued = false
			state.mu.Unlock()
			if queued && parent.Err() == nil && a.mayhemAssistEnabled("autoWriteItemSets") {
				a.triggerMayhemAutoItemSet(parent, client)
			}
		}()
		a.runMayhemAutoItemSetPass(parent, client)
	})
}

// runMayhemAutoItemSetPass 执行一轮海斗自动写入判定与落盘；满足开关开启、海斗对局、本人英雄确定且本局未写过时最多写一次。
func (a *app) runMayhemAutoItemSetPass(parent context.Context, client *LCUClient) {
	if a == nil || client == nil || parent.Err() != nil || !a.mayhemAssistEnabled("autoWriteItemSets") {
		return
	}
	probeCtx, probeCancel := context.WithTimeout(parent, 12*time.Second)
	defer probeCancel()

	var phase string
	if err := client.RequestJSON(probeCtx, http.MethodGet, "/lol-gameflow/v1/gameflow-phase", nil, &phase); err != nil {
		return
	}
	phase = strings.TrimSpace(phase)
	if !isMayhemAutoActivePhase(phase) {
		a.resetMayhemAutoItemSets()
		return
	}

	var flow lcuGameflowSession
	_ = client.RequestJSON(probeCtx, http.MethodGet, "/lol-gameflow/v1/session", nil, &flow)

	var championID int
	var gameKey string
	var queueID int64
	var gameMode string
	var mapID int64

	if phase == "ChampSelect" {
		var cs lcuChampSelectSession
		if err := client.RequestJSON(probeCtx, http.MethodGet, "/lol-champ-select/v1/session", nil, &cs); err != nil {
			return
		}
		queueID = cs.QueueID
		if queueID == 0 {
			queueID = flow.GameData.Queue.ID
		}
		gameMode = firstNonEmpty(flow.GameData.Queue.GameMode, flow.Map.GameMode)
		mapID = flow.GameData.Queue.MapID
		if mapID == 0 {
			mapID = flow.Map.ID
		}
		if !isMayhemAutoMatch(queueID, gameMode, mapID) {
			return
		}
		championID = int(champSelectCurrentChampion(cs))
		if championID <= 0 {
			return
		}
		gameKey = mayhemAutoGameKey(cs.GameID, flow.GameData.GameID, queueID, cs.LocalPlayerCellID)
	} else {
		queueID = flow.GameData.Queue.ID
		gameMode = firstNonEmpty(flow.GameData.Queue.GameMode, flow.Map.GameMode)
		mapID = flow.GameData.Queue.MapID
		if mapID == 0 {
			mapID = flow.Map.ID
		}
		if !isMayhemAutoMatch(queueID, gameMode, mapID) {
			return
		}
		_, current, err := a.gameplayClient()
		if err != nil {
			return
		}
		championID = int(mayhemGameflowSelfChampion(flow, current))
		if championID <= 0 {
			return
		}
		gameKey = mayhemAutoGameKey(0, flow.GameData.GameID, queueID, nil)
	}

	state := a.mayhemAutoState()
	state.mu.Lock()
	if state.client != client {
		if state.cancel != nil {
			state.cancel()
		}
		state.client = client
		state.gameKey = gameKey
		state.applied = map[int]bool{}
		state.inFlight = map[int]bool{}
		state.pendingChamp = championID
		state.changedAt = time.Now()
		state.generation++
	} else if state.gameKey != gameKey {
		// 选人初期 gameId 可能暂为 0（使用 session:... 键），进入对局获得真实 gameId 后平滑升级而不重置已写记录。
		if strings.HasPrefix(state.gameKey, "session:") && strings.HasPrefix(gameKey, "game:") {
			state.gameKey = gameKey
		} else {
			if state.cancel != nil {
				state.cancel()
			}
			state.gameKey = gameKey
			state.applied = map[int]bool{}
			state.inFlight = map[int]bool{}
			state.pendingChamp = championID
			state.changedAt = time.Now()
			state.generation++
		}
	}
	if state.applied[championID] || state.inFlight[championID] {
		state.mu.Unlock()
		return
	}
	if state.pendingChamp != championID || state.changedAt.IsZero() {
		state.pendingChamp = championID
		state.changedAt = time.Now()
	}
	delay := time.Duration(0)
	if phase == "ChampSelect" && mayhemAutoWriteDebounce > 0 {
		delay = mayhemAutoWriteDebounce - time.Since(state.changedAt)
	}
	generation := state.generation
	writeCtx, writeCancel := context.WithTimeout(parent, 18*time.Second)
	state.cancel = writeCancel
	state.mu.Unlock()
	defer writeCancel()

	if delay > 0 {
		if !waitWatchDelay(writeCtx, delay) {
			return
		}
	}

	// 防抖结束后二次校验开关、连接、阶段与本人英雄，避免换人或关开关后误写。
	if writeCtx.Err() != nil || !a.mayhemAssistEnabled("autoWriteItemSets") {
		return
	}
	latestClient, _, err := a.gameplayClient()
	if err != nil || latestClient != client {
		return
	}
	if phase == "ChampSelect" && delay > 0 {
		var latestCS lcuChampSelectSession
		if err := client.RequestJSON(writeCtx, http.MethodGet, "/lol-champ-select/v1/session", nil, &latestCS); err != nil {
			return
		}
		if int(champSelectCurrentChampion(latestCS)) != championID {
			return
		}
	}

	state.mu.Lock()
	if state.generation != generation || state.client != client || state.applied[championID] || state.inFlight[championID] {
		state.mu.Unlock()
		return
	}
	state.inFlight[championID] = true
	state.mu.Unlock()

	defer func() {
		state.mu.Lock()
		delete(state.inFlight, championID)
		if state.generation == generation {
			state.cancel = nil
		}
		state.mu.Unlock()
	}()

	beforeWrite := func() error {
		if err := writeCtx.Err(); err != nil {
			return err
		}
		if !a.mayhemAssistEnabled("autoWriteItemSets") {
			return errors.New("海斗自动写入已关闭")
		}
		currClient, _, currErr := a.gameplayClient()
		if currErr != nil || currClient != client {
			return &mayhemClientUnavailableError{err: errors.New("客户端连接已变化")}
		}
		state.mu.Lock()
		valid := state.generation == generation && state.client == client
		state.mu.Unlock()
		if !valid {
			return errors.New("海斗自动写入会话已变化")
		}
		return nil
	}

	_, status, err := a.applyMayhemItemSets(writeCtx, client, championID, defaultMayhemItemSetKinds(), "auto", beforeWrite)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		a.recordDiagnostic(map[string]any{
			"event":       "mayhem_auto_item_sets_failed",
			"champion_id": championID,
			"status":      status,
		})
		// 本局该英雄已尝试写入，标记避免高频 LCU 事件反复触发上游请求风暴；用户仍可手动点击按钮重试。
		state.mu.Lock()
		if state.generation == generation && state.client == client {
			state.applied[championID] = true
		}
		state.mu.Unlock()
		return
	}

	state.mu.Lock()
	if state.generation == generation && state.client == client {
		state.applied[championID] = true
	}
	state.mu.Unlock()
}
