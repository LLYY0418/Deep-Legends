package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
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

	// mayhemItemSetManifestFile 助手自建海斗方案归属清单文件名（存放于应用数据根目录，与 ui-preferences.json 同目录）。
	mayhemItemSetManifestFile       = "mayhem-item-sets-manifest.json"
	mayhemItemSetManifestSchema     = 1
	mayhemItemSetManifestLimit      = 128 << 10
	mayhemItemSetManifestMaxEntries = 128

	// mayhemAutoMaxTrackedGames 进程内保留的「账号+对局」去重记录上限，防止长驻内存膨胀。
	mayhemAutoMaxTrackedGames = 16
)

// managedMayhemItemSetPattern 精确约束助手自建海斗装备方案的 UID 形状，
// 任何不符合该形状的方案文件都不视作本助手所有，绝不覆盖或删除。
var managedMayhemItemSetPattern = regexp.MustCompile(`^deep-legends-mayhem-([1-9][0-9]*)-(topWinRate|topGames)$`)

// mayhemAutoWriteDebounce 海斗选人切换英雄后的自动写入防抖时长，沿用 R298 在 ARAM/海斗模式下的 1500ms 策略。
// 设为包级变量便于单元测试将其调整为 0 以加速验证。
var mayhemAutoWriteDebounce = 1500 * time.Millisecond

// mayhemAutoRetryBaseBackoff 与 mayhemAutoRetryMaxBackoff 控制自动写入遇到 502 等瞬时失败时的指数退避窗口。
var (
	mayhemAutoRetryBaseBackoff = 10 * time.Second
	mayhemAutoRetryMaxBackoff  = 60 * time.Second
)

// errMayhemUserModified 表示目标文件不是由助手写入或写入后已被用户修改，必须保留原文件。
var errMayhemUserModified = errors.New("目标推荐文件非助手受管或已被修改，已保留原文件")

// mayhemItemSetsApplyRequest 对应 POST /api/mayhem/item-sets/apply 的请求结构（C1）。
// Kinds 使用 json.RawMessage 以严格区分“省略字段（默认两套）”与“显式空数组 [] / null（返回 400）”。
type mayhemItemSetsApplyRequest struct {
	ChampionID int             `json:"championId"`
	Kinds      json.RawMessage `json:"kinds,omitempty"`
}

// mayhemItemSetWritten 表示已成功写入的一套海斗流派装备方案。
type mayhemItemSetWritten struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`
}

// mayhemItemSetSkipped 表示被跳过的 kind（如 noStyle 无合格流派、userModified 文件已被修改或不属于助手）。
type mayhemItemSetSkipped struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// mayhemItemSetFailed 表示写入或清理阶段实际失败的条目（仅存在失败项时输出，兼容原有 C1 响应）。
type mayhemItemSetFailed struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// mayhemItemSetsApplyResponse 对应 POST /api/mayhem/item-sets/apply 的响应结构（C1 + 返工扩展）。
type mayhemItemSetsApplyResponse struct {
	Error      string                 `json:"error,omitempty"`
	ChampionID int                    `json:"championId"`
	Patch      string                 `json:"patch"`
	Written    []mayhemItemSetWritten `json:"written"`
	Skipped    []mayhemItemSetSkipped `json:"skipped"`
	Failed     []mayhemItemSetFailed  `json:"failed,omitempty"`
}

type mayhemClientUnavailableError struct {
	err error
}

func (e *mayhemClientUnavailableError) Error() string { return e.err.Error() }
func (e *mayhemClientUnavailableError) Unwrap() error { return e.err }

type mayhemConflictError struct {
	err error
}

func (e *mayhemConflictError) Error() string { return e.err.Error() }
func (e *mayhemConflictError) Unwrap() error { return e.err }

func defaultMayhemItemSetKinds() []string {
	return []string{mayhemItemSetKindTopWinRate, mayhemItemSetKindTopGames}
}

// parseMayhemItemSetKindsRaw 校验并规范化请求中的 kinds：
// 仅省略字段时默认两套都写；空数组 []、null 或任何未知 kind 一律返回错误（400）。
func parseMayhemItemSetKindsRaw(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return defaultMayhemItemSetKinds(), nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, errors.New("kinds must not be null")
	}
	var list []string
	if err := json.Unmarshal(trimmed, &list); err != nil {
		return nil, fmt.Errorf("invalid kinds: %w", err)
	}
	if len(list) == 0 {
		return nil, errors.New("kinds must not be empty")
	}
	return parseMayhemItemSetKinds(list)
}

// parseMayhemItemSetKinds 校验非空 kind 列表并去重保序。
func parseMayhemItemSetKinds(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("kinds must not be empty")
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

func mayhemSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func mayhemRandomHex(byteLen int) string {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf)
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

// ---------------------------------------------------------------------------
// 归属清单（Manifest）：在应用数据根目录记录助手实际写出的文件与 SHA-256 摘要。
// ---------------------------------------------------------------------------

type mayhemItemSetManifestEntry struct {
	Dir        string `json:"dir"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	ChampionID int    `json:"championId"`
	Kind       string `json:"kind"`
	SHA256     string `json:"sha256"`
	UpdatedAt  string `json:"updatedAt,omitempty"`
}

type mayhemItemSetManifest struct {
	Schema  int                                   `json:"schema"`
	Entries map[string]mayhemItemSetManifestEntry `json:"entries"`
}

func newEmptyMayhemManifest() *mayhemItemSetManifest {
	return &mayhemItemSetManifest{
		Schema:  mayhemItemSetManifestSchema,
		Entries: map[string]mayhemItemSetManifestEntry{},
	}
}

func cloneMayhemManifest(src *mayhemItemSetManifest) *mayhemItemSetManifest {
	out := newEmptyMayhemManifest()
	if src == nil {
		return out
	}
	for k, v := range src.Entries {
		out.Entries[k] = v
	}
	return out
}

func mayhemManifestKey(dir, name string) string {
	cleanDir := filepath.Clean(dir)
	if runtime.GOOS == "windows" {
		return strings.ToLower(cleanDir) + "|" + strings.ToLower(name)
	}
	return cleanDir + "|" + name
}

func (m *mayhemItemSetManifest) lookup(dir, name string) (mayhemItemSetManifestEntry, bool) {
	if m == nil || len(m.Entries) == 0 {
		return mayhemItemSetManifestEntry{}, false
	}
	entry, ok := m.Entries[mayhemManifestKey(dir, name)]
	return entry, ok
}

func (m *mayhemItemSetManifest) record(dir, name, uid string, championID int, kind, digest string) {
	if m.Entries == nil {
		m.Entries = map[string]mayhemItemSetManifestEntry{}
	}
	m.Entries[mayhemManifestKey(dir, name)] = mayhemItemSetManifestEntry{
		Dir:        filepath.Clean(dir),
		Name:       name,
		UID:        uid,
		ChampionID: championID,
		Kind:       kind,
		SHA256:     digest,
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	m.trim()
}

func (m *mayhemItemSetManifest) remove(dir, name string) bool {
	if m == nil || len(m.Entries) == 0 {
		return false
	}
	key := mayhemManifestKey(dir, name)
	if _, exists := m.Entries[key]; !exists {
		return false
	}
	delete(m.Entries, key)
	return true
}

func (m *mayhemItemSetManifest) trim() {
	if len(m.Entries) <= mayhemItemSetManifestMaxEntries {
		return
	}
	type keyedEntry struct {
		key       string
		updatedAt string
	}
	items := make([]keyedEntry, 0, len(m.Entries))
	for k, v := range m.Entries {
		items = append(items, keyedEntry{key: k, updatedAt: v.UpdatedAt})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].updatedAt != items[j].updatedAt {
			return items[i].updatedAt < items[j].updatedAt
		}
		return items[i].key < items[j].key
	})
	excess := len(items) - mayhemItemSetManifestMaxEntries
	for i := 0; i < excess; i++ {
		delete(m.Entries, items[i].key)
	}
}

// loadMayhemManifestLocked 在持有 a.itemSetMu 写锁时读取归属清单。
// 优先从应用数据根目录 mayhem-item-sets-manifest.json 读取；无本地存储时退回进程内内存清单。
// 清单损坏时按保守策略返回空清单（绝不把未知或既有文件当作助手所有）。
func (a *app) loadMayhemManifestLocked() *mayhemItemSetManifest {
	if a == nil || a.storage == nil || strings.TrimSpace(a.storage.root) == "" {
		state := a.mayhemAutoState()
		state.mu.Lock()
		defer state.mu.Unlock()
		return cloneMayhemManifest(state.memManifest)
	}
	root := filepath.Clean(a.storage.root)
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		a.recordDiagnostic(map[string]any{"event": "mayhem_item_sets_manifest_untrusted_root"})
		return newEmptyMayhemManifest()
	}
	manifestPath := filepath.Join(root, mayhemItemSetManifestFile)
	stat, err := os.Lstat(manifestPath)
	if errors.Is(err, os.ErrNotExist) {
		return newEmptyMayhemManifest()
	}
	if err != nil || !stat.Mode().IsRegular() || stat.Mode()&os.ModeSymlink != 0 || stat.Size() > mayhemItemSetManifestLimit {
		a.recordDiagnostic(map[string]any{"event": "mayhem_item_sets_manifest_invalid", "reason": "stat"})
		return newEmptyMayhemManifest()
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil || len(raw) > mayhemItemSetManifestLimit {
		a.recordDiagnostic(map[string]any{"event": "mayhem_item_sets_manifest_invalid", "reason": "read"})
		return newEmptyMayhemManifest()
	}
	var decoded mayhemItemSetManifest
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Schema != mayhemItemSetManifestSchema {
		a.recordDiagnostic(map[string]any{"event": "mayhem_item_sets_manifest_invalid", "reason": "decode"})
		return newEmptyMayhemManifest()
	}
	out := newEmptyMayhemManifest()
	for _, entry := range decoded.Entries {
		champID, kind, ok := parseManagedMayhemItemSetUID(entry.UID)
		if !ok || entry.Dir == "" || entry.Name != entry.UID+".json" || !isValidSHA256Hex(entry.SHA256) {
			continue
		}
		entry.ChampionID = champID
		entry.Kind = kind
		entry.Dir = filepath.Clean(entry.Dir)
		out.Entries[mayhemManifestKey(entry.Dir, entry.Name)] = entry
	}
	out.trim()
	return out
}

// saveMayhemManifestLocked 在持有 a.itemSetMu 写锁时原子持久化归属清单（不新建子目录，参照 auto-config.json 写法）。
func (a *app) saveMayhemManifestLocked(m *mayhemItemSetManifest) error {
	if m == nil {
		m = newEmptyMayhemManifest()
	}
	m.Schema = mayhemItemSetManifestSchema
	m.trim()
	if a == nil || a.storage == nil || strings.TrimSpace(a.storage.root) == "" {
		state := a.mayhemAutoState()
		state.mu.Lock()
		state.memManifest = cloneMayhemManifest(m)
		state.mu.Unlock()
		return nil
	}
	root := filepath.Clean(a.storage.root)
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("本地数据目录不可信")
	}
	raw, err := json.Marshal(m)
	if err != nil || len(raw) > mayhemItemSetManifestLimit {
		return errors.New("海斗归属清单序列化失败")
	}
	return atomicWriteFile(filepath.Join(root, mayhemItemSetManifestFile), raw, 0o600)
}

// ---------------------------------------------------------------------------
// 安装路径只读预检与写锁内目录句柄绑定（消除 TOCTOU 与未授权建目录）。
// ---------------------------------------------------------------------------

// sameResolvedPath 比较规范化路径是否一致；在大小写不敏感的文件系统平台（Windows/macOS）上避免因目录大小写差异误判。
func sameResolvedPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// verifyLocalDirComponent 校验 parentDir/component 为非符号链接的真实子目录且未逃逸出 resolvedRoot（防范 symlink/Windows junction）。
func verifyLocalDirComponent(parentDir, component, resolvedRoot string) (string, os.FileInfo, error) {
	cur := filepath.Join(parentDir, component)
	lstat, err := os.Lstat(cur)
	if err != nil {
		return "", nil, err
	}
	if !lstat.IsDir() || lstat.Mode()&os.ModeSymlink != 0 {
		return "", nil, errors.New("推荐目录不是安全的本地文件夹")
	}
	resolvedComp, err := filepath.EvalSymlinks(cur)
	if err != nil || !sameResolvedPath(cur, resolvedComp) || !pathWithin(resolvedRoot, resolvedComp) {
		return "", nil, errors.New("推荐目录不是安全的本地文件夹")
	}
	evalStat, err := os.Lstat(resolvedComp)
	if err != nil || !evalStat.IsDir() || evalStat.Mode()&os.ModeSymlink != 0 || !os.SameFile(lstat, evalStat) {
		return "", nil, errors.New("推荐目录不是安全的本地文件夹")
	}
	return resolvedComp, evalStat, nil
}

// validateMayhemInstallLocationReadOnly 在不创建任何目录的前提下校验游戏安装目录与可执行文件，
// 用于网络请求前快速识别客户端不可用（409），避免在授权复核前触碰磁盘。
func validateMayhemInstallLocationReadOnly(location settingsLocation) (string, string, error) {
	root := filepath.Clean(location.allowedRoot)
	game := filepath.Dir(location.configRoot)
	if !filepath.IsAbs(root) || !pathWithin(root, game) {
		return "", "", errors.New("游戏安装路径无效")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", errors.New("游戏安装目录不可用")
	}
	resolvedGame, err := filepath.EvalSymlinks(game)
	if err != nil || !pathWithin(resolvedRoot, resolvedGame) {
		return "", "", errors.New("游戏目录超出客户端安装范围")
	}
	executableFound := false
	for _, directory := range []string{resolvedGame, filepath.Join(resolvedGame, "Game")} {
		entry, err := os.Lstat(directory)
		if err != nil || !entry.IsDir() || entry.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if resolvedSub, err := filepath.EvalSymlinks(directory); err != nil || !sameResolvedPath(directory, resolvedSub) || !pathWithin(resolvedRoot, resolvedSub) {
			continue
		}
		if stat, err := os.Lstat(filepath.Join(directory, "League of Legends.exe")); err == nil && stat.Mode().IsRegular() {
			executableFound = true
			break
		}
	}
	if !executableFound {
		return "", "", errors.New("未找到游戏程序，已停止写入推荐方案")
	}
	return resolvedRoot, resolvedGame, nil
}

// locateMayhemGameSettingsReadOnly 通过 LCU 定位客户端安装位置并做纯只读校验（不创建任何目录）。
func locateMayhemGameSettingsReadOnly(ctx context.Context, client *LCUClient) (settingsLocation, error) {
	if client == nil {
		return settingsLocation{}, &mayhemClientUnavailableError{err: errors.New("未连接英雄联盟客户端")}
	}
	location, err := locateGameSettings(ctx, client)
	if err != nil {
		return settingsLocation{}, &mayhemClientUnavailableError{err: err}
	}
	if _, _, err := validateMayhemInstallLocationReadOnly(location); err != nil {
		return settingsLocation{}, &mayhemClientUnavailableError{err: err}
	}
	return location, nil
}

// mayhemDirHandle 绑定已校验的 Config/Global/Recommended 目录句柄（os.Root），
// 防止校验后与实际文件操作之间发生目录替换、符号链接或 Windows 联接点逃逸。
type mayhemDirHandle struct {
	location    settingsLocation
	allowedRoot string
	dir         string
	dirInfo     os.FileInfo
	root        *os.Root
}

func (h *mayhemDirHandle) Close() {
	if h != nil && h.root != nil {
		_ = h.root.Close()
		h.root = nil
	}
}

// openVerifiedMayhemDir 在持有写锁并复核授权后解析、按需创建并绑定 Config/Global/Recommended 目录句柄。
// createIfMissing 为 false 且目标目录尚不存在时返回 (nil, nil)，避免无待写文件时创建空目录。
func openVerifiedMayhemDir(location settingsLocation, createIfMissing bool) (*mayhemDirHandle, error) {
	resolvedRoot, resolvedGame, err := validateMayhemInstallLocationReadOnly(location)
	if err != nil {
		return nil, &mayhemClientUnavailableError{err: err}
	}
	if !createIfMissing {
		cur := resolvedGame
		for _, component := range []string{"Config", "Global", "Recommended"} {
			next, _, compErr := verifyLocalDirComponent(cur, component, resolvedRoot)
			if errors.Is(compErr, os.ErrNotExist) {
				return nil, nil
			}
			if compErr != nil {
				return nil, compErr
			}
			cur = next
		}
	}

	dir, err := recommendedDirectory(location)
	if err != nil {
		switch err.Error() {
		case "游戏安装路径无效", "游戏安装目录不可用", "游戏目录超出客户端安装范围", "未找到游戏程序，已停止写入推荐方案":
			return nil, &mayhemClientUnavailableError{err: err}
		default:
			return nil, err
		}
	}
	cur := resolvedGame
	var dirStat os.FileInfo
	for _, component := range []string{"Config", "Global", "Recommended"} {
		next, stat, compErr := verifyLocalDirComponent(cur, component, resolvedRoot)
		if compErr != nil {
			return nil, compErr
		}
		cur, dirStat = next, stat
	}
	resolvedDir := cur
	if !sameResolvedPath(dir, resolvedDir) {
		return nil, errors.New("推荐目录不是安全的本地文件夹")
	}
	root, err := os.OpenRoot(resolvedDir)
	if err != nil {
		return nil, errors.New("推荐目录不可安全打开")
	}
	dotStat, err := root.Stat(".")
	if err != nil || !dotStat.IsDir() || !os.SameFile(dirStat, dotStat) {
		_ = root.Close()
		return nil, errors.New("推荐目录在打开期间发生变化")
	}
	handle := &mayhemDirHandle{
		location:    location,
		allowedRoot: resolvedRoot,
		dir:         resolvedDir,
		dirInfo:     dotStat,
		root:        root,
	}
	if err := handle.verifyUnchanged(); err != nil {
		handle.Close()
		return nil, err
	}
	return handle, nil
}

// verifyUnchanged 再次核对整条父目录链无符号链接/联接点逃逸，且目标目录身份与打开时完全一致。
func (h *mayhemDirHandle) verifyUnchanged() error {
	if h == nil || h.root == nil {
		return errors.New("推荐目录句柄无效")
	}
	resolvedRoot, resolvedGame, err := validateMayhemInstallLocationReadOnly(h.location)
	if err != nil {
		return err
	}
	if resolvedRoot != h.allowedRoot {
		return errors.New("游戏安装目录已变化")
	}
	cur := resolvedGame
	var latestStat os.FileInfo
	for _, component := range []string{"Config", "Global", "Recommended"} {
		next, stat, compErr := verifyLocalDirComponent(cur, component, resolvedRoot)
		if compErr != nil {
			return errors.New("推荐目录结构已变化")
		}
		cur, latestStat = next, stat
	}
	if !sameResolvedPath(cur, h.dir) || !os.SameFile(h.dirInfo, latestStat) {
		return errors.New("推荐目录身份已变化")
	}
	return nil
}

// ---------------------------------------------------------------------------
// 受管文件检验、独占创建（O_EXCL）、摘要核对替换与安全删除。
// ---------------------------------------------------------------------------

type mayhemFileInspection struct {
	exists   bool
	owned    bool
	conflict bool
	info     os.FileInfo
	sha256   string
	data     []byte
}

// inspectManagedMayhemFile 在已绑定的 os.Root 目录内校验目标文件：
// 1. 不存在 -> 允许 O_EXCL 首次创建；
// 2. 存在 -> 必须是目录内非符号链接常规文件、大小合规、JSON 内 UID 精确匹配、且位于归属清单中且 SHA-256 与记录完全一致；
// 3. 任何未登记（同名同 UID 导入文件）、内容被改（保留 UID 手改文件）或非受管文件一律判为 conflict，绝不覆写或删除。
func inspectManagedMayhemFile(h *mayhemDirHandle, manifest *mayhemItemSetManifest, name, expectedUID string) (mayhemFileInspection, error) {
	if h == nil || h.root == nil {
		return mayhemFileInspection{}, errors.New("推荐目录句柄无效")
	}
	lstat, err := h.root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return mayhemFileInspection{exists: false}, nil
	}
	if err != nil {
		return mayhemFileInspection{}, err
	}
	if !lstat.Mode().IsRegular() || lstat.Mode()&os.ModeSymlink != 0 || lstat.Size() > mayhemItemSetMaxBytes {
		return mayhemFileInspection{exists: true, conflict: true}, nil
	}
	f, err := h.root.Open(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return mayhemFileInspection{exists: false}, nil
		}
		return mayhemFileInspection{}, err
	}
	defer f.Close()

	opened, err := f.Stat()
	if err != nil {
		return mayhemFileInspection{}, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(lstat, opened) {
		return mayhemFileInspection{exists: true, conflict: true}, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, mayhemItemSetMaxBytes+1))
	if err != nil {
		return mayhemFileInspection{}, err
	}
	if len(data) > mayhemItemSetMaxBytes {
		return mayhemFileInspection{exists: true, conflict: true}, nil
	}

	var doc recommendedItemSet
	if json.Unmarshal(data, &doc) != nil || doc.UID != expectedUID {
		return mayhemFileInspection{exists: true, conflict: true, info: opened}, nil
	}
	if _, _, ok := parseManagedMayhemItemSetUID(doc.UID); !ok {
		return mayhemFileInspection{exists: true, conflict: true, info: opened}, nil
	}

	actualSHA := mayhemSHA256Hex(data)
	entry, recorded := manifest.lookup(h.dir, name)
	if !recorded || entry.UID != expectedUID || entry.SHA256 != actualSHA {
		return mayhemFileInspection{exists: true, conflict: true, info: opened, sha256: actualSHA}, nil
	}
	return mayhemFileInspection{
		exists: true,
		owned:  true,
		info:   opened,
		sha256: actualSHA,
		data:   data,
	}, nil
}

// writeTempFileInRoot 在已验证的 os.Root 目录内以 O_CREATE|O_EXCL 语义创建临时文件并落盘同步。
func writeTempFileInRoot(h *mayhemDirHandle, data []byte) (string, error) {
	for attempt := 0; attempt < 8; attempt++ {
		tempName := ".dl-mayhem-" + mayhemRandomHex(8) + ".tmp"
		f, err := h.root.OpenFile(tempName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = h.root.Remove(tempName)
			return "", err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = h.root.Remove(tempName)
			return "", err
		}
		if err := f.Close(); err != nil {
			_ = h.root.Remove(tempName)
			return "", err
		}
		return tempName, nil
	}
	return "", errors.New("无法创建临时海斗推荐文件")
}

// createExclusiveInRoot 以 O_EXCL 语义首次创建目标文件（绝不覆盖已存在文件）。
// 优先通过同目录已同步临时文件 + os.Link 实现原子独占发布；若文件系统不支持硬链接，
// 复核目录不变后退回 h.root.OpenFile(O_CREATE|O_EXCL|O_WRONLY) 保持严格不覆盖语义。
func createExclusiveInRoot(h *mayhemDirHandle, name string, data []byte, beforeWrite func() error) error {
	tempName, err := writeTempFileInRoot(h, data)
	if err != nil {
		return err
	}
	defer func() {
		if tempName != "" {
			_ = h.root.Remove(tempName)
		}
	}()

	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return err
		}
	}
	if err := h.verifyUnchanged(); err != nil {
		return err
	}

	linkErr := os.Link(filepath.Join(h.dir, tempName), filepath.Join(h.dir, name))
	if linkErr == nil {
		_ = h.root.Remove(tempName)
		tempName = ""
		return nil
	}
	if errors.Is(linkErr, os.ErrExist) {
		return errMayhemUserModified
	}
	// 硬链接可能因目录被替换导致 ENOENT 或因文件系统不支持硬链接失败：先复核目录未被替换。
	if err := h.verifyUnchanged(); err != nil {
		return err
	}
	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return err
		}
	}
	f, err := h.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, os.ErrExist) {
		return errMayhemUserModified
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = h.root.Remove(name)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// replaceOwnedInRoot 在替换前再次核对目录与目标文件身份/摘要，然后用同目录临时文件 + rename 原子替换。
func replaceOwnedInRoot(h *mayhemDirHandle, manifest *mayhemItemSetManifest, name, expectedUID string, precheck mayhemFileInspection, data []byte, beforeWrite func() error) error {
	tempName, err := writeTempFileInRoot(h, data)
	if err != nil {
		return err
	}
	defer func() {
		if tempName != "" {
			_ = h.root.Remove(tempName)
		}
	}()

	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return err
		}
	}
	if err := h.verifyUnchanged(); err != nil {
		return err
	}

	latest, err := inspectManagedMayhemFile(h, manifest, name, expectedUID)
	if err != nil {
		return err
	}
	if !latest.exists {
		// 预检与替换之间目标文件被移除：退回 O_EXCL 首次创建语义，绝不无条件覆盖并发创建的新文件。
		_ = h.root.Remove(tempName)
		tempName = ""
		return createExclusiveInRoot(h, name, data, beforeWrite)
	}
	if latest.conflict || !latest.owned || !os.SameFile(precheck.info, latest.info) || latest.sha256 != precheck.sha256 {
		return errMayhemUserModified
	}

	if err := os.Rename(filepath.Join(h.dir, tempName), filepath.Join(h.dir, name)); err != nil {
		return err
	}
	tempName = ""
	return nil
}

// readbackVerifyInRoot 在目录句柄内回读刚刚落盘的文件并校验字节与结构体完全一致。
func readbackVerifyInRoot(h *mayhemDirHandle, name string, expectedSet recommendedItemSet, expectedData []byte) error {
	lstat, err := h.root.Lstat(name)
	if err != nil || !lstat.Mode().IsRegular() || lstat.Mode()&os.ModeSymlink != 0 || lstat.Size() > mayhemItemSetMaxBytes {
		return errors.New("海斗推荐文件写后校验失败")
	}
	f, err := h.root.Open(name)
	if err != nil {
		return errors.New("海斗推荐文件写后回读失败")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(lstat, opened) {
		return errors.New("海斗推荐文件写后身份变化")
	}
	gotData, err := io.ReadAll(io.LimitReader(f, mayhemItemSetMaxBytes+1))
	if err != nil || !bytes.Equal(gotData, expectedData) {
		return errors.New("海斗推荐文件写后字节不一致")
	}
	var verified recommendedItemSet
	if err := json.Unmarshal(gotData, &verified); err != nil || !reflect.DeepEqual(expectedSet, verified) {
		return errors.New("海斗推荐文件写后回读不一致")
	}
	if dirFile, err := h.root.Open("."); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	return nil
}

type mayhemPreparedTarget struct {
	kind     string
	set      recommendedItemSet
	fileName string
	data     []byte
	precheck mayhemFileInspection
}

type mayhemCleanupOptions struct {
	currentChampionID     int
	noStyleKinds          map[string]bool
	writtenUIDs           map[string]bool
	keepChampions         map[int]bool
	onlyChampions         map[int]bool
	cleanupCrossChampions bool
}

// readBoundedRootEntries 通过 os.Root 目录句柄列出最多 limit 个目录项，防止目录逃逸与超大目录阻塞。
func readBoundedRootEntries(h *mayhemDirHandle, limit int) ([]os.DirEntry, error) {
	dirFile, err := h.root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dirFile.Close()
	entries, err := dirFile.ReadDir(limit + 1)
	if len(entries) > limit {
		return nil, errors.New("推荐目录文件过多，已停止清理")
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return entries, nil
}

// cleanupStaleMayhemItemSetsLocked 在持有写锁与已验证目录句柄下清理受管旧海斗方案：
// 1. 只删除归属清单已登记且当前文件 SHA-256 与清单完全一致的常规文件；
// 2. 同名未知文件、用户手改文件、符号链接、R298 推荐文件及受保护英雄一律保留；
// 3. 列目录或删除失败时记录诊断日志并返回 failed 条目，绝不静默忽略。
func (a *app) cleanupStaleMayhemItemSetsLocked(h *mayhemDirHandle, manifest *mayhemItemSetManifest, opts mayhemCleanupOptions, beforeWrite func() error) []mayhemItemSetFailed {
	if h == nil || h.root == nil {
		return nil
	}
	entries, err := readBoundedRootEntries(h, 256)
	if err != nil {
		a.recordDiagnostic(map[string]any{
			"event":  "mayhem_item_sets_cleanup_failed",
			"stage":  "readdir",
			"reason": safeDiagnosticReason(err),
		})
		return []mayhemItemSetFailed{{Kind: "cleanup", Reason: "cleanupFailed"}}
	}

	var failed []mayhemItemSetFailed
	manifestDirty := false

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
		if !ok || opts.writtenUIDs[uid] {
			continue
		}

		if fileChampID == opts.currentChampionID && opts.currentChampionID > 0 {
			// 同英雄只清理本次明确请求但已无合格流派（noStyle）的对应 kind；兄弟 kind 与写失败 kind 均保留。
			if !opts.noStyleKinds[fileKind] {
				continue
			}
		} else {
			if !opts.cleanupCrossChampions {
				continue
			}
			if opts.keepChampions[fileChampID] {
				continue
			}
			if opts.onlyChampions != nil && !opts.onlyChampions[fileChampID] {
				continue
			}
		}

		insp, err := inspectManagedMayhemFile(h, manifest, name, uid)
		if err != nil {
			a.recordDiagnostic(map[string]any{
				"event":       "mayhem_item_sets_cleanup_failed",
				"stage":       "inspect",
				"champion_id": fileChampID,
				"kind":        fileKind,
				"reason":      safeDiagnosticReason(err),
			})
			failed = append(failed, mayhemItemSetFailed{Kind: "cleanup", Reason: "cleanupFailed"})
			continue
		}
		if !insp.exists {
			if manifest.remove(h.dir, name) {
				manifestDirty = true
			}
			continue
		}
		// 未知文件或内容已被用户修改：严格保留不动。
		if insp.conflict || !insp.owned {
			continue
		}

		if beforeWrite != nil {
			if err := beforeWrite(); err != nil {
				break
			}
		}
		if err := h.verifyUnchanged(); err != nil {
			a.recordDiagnostic(map[string]any{
				"event":       "mayhem_item_sets_cleanup_failed",
				"stage":       "verify_dir",
				"champion_id": fileChampID,
				"kind":        fileKind,
				"reason":      safeDiagnosticReason(err),
			})
			failed = append(failed, mayhemItemSetFailed{Kind: "cleanup", Reason: "cleanupFailed"})
			break
		}

		// 删除前再次核对文件身份与摘要，防止竞态误删刚被替换的文件。
		latest, err := inspectManagedMayhemFile(h, manifest, name, uid)
		if err != nil {
			a.recordDiagnostic(map[string]any{
				"event":       "mayhem_item_sets_cleanup_failed",
				"stage":       "recheck",
				"champion_id": fileChampID,
				"kind":        fileKind,
				"reason":      safeDiagnosticReason(err),
			})
			failed = append(failed, mayhemItemSetFailed{Kind: "cleanup", Reason: "cleanupFailed"})
			continue
		}
		if !latest.exists {
			if manifest.remove(h.dir, name) {
				manifestDirty = true
			}
			continue
		}
		if latest.conflict || !latest.owned || !os.SameFile(insp.info, latest.info) || latest.sha256 != insp.sha256 {
			continue
		}

		if err := h.root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			a.recordDiagnostic(map[string]any{
				"event":       "mayhem_item_sets_cleanup_failed",
				"stage":       "remove",
				"champion_id": fileChampID,
				"kind":        fileKind,
				"reason":      safeDiagnosticReason(err),
			})
			failed = append(failed, mayhemItemSetFailed{Kind: "cleanup", Reason: "deleteFailed"})
			continue
		}
		if manifest.remove(h.dir, name) {
			manifestDirty = true
		}
	}

	if manifestDirty {
		if err := a.saveMayhemManifestLocked(manifest); err != nil {
			a.recordDiagnostic(map[string]any{
				"event":  "mayhem_item_sets_manifest_save_failed",
				"stage":  "cleanup",
				"reason": safeDiagnosticReason(err),
			})
		}
	}
	return failed
}

type mayhemApplyOptions struct {
	cleanupCrossChampions bool
	keepChampions         map[int]bool
}

func writeMayhemJSONError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

func writeMayhemJSONStatus(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// applyMayhemItemSets 执行完整的海斗流派装备方案拉取与落盘流程，供手动 HTTP 接口复用。
func (a *app) applyMayhemItemSets(ctx context.Context, client *LCUClient, championID int, kinds []string, source string, beforeWrite func() error) (mayhemItemSetsApplyResponse, int, error) {
	keep := a.mayhemProtectedChampions()
	if keep == nil {
		keep = map[int]bool{}
	}
	keep[championID] = true
	resp, status, _, err := a.applyMayhemItemSetsWithOptions(ctx, client, championID, kinds, source, mayhemApplyOptions{
		cleanupCrossChampions: true,
		keepChampions:         keep,
	}, beforeWrite)
	return resp, status, err
}

// applyMayhemItemSetsWithOptions 先在锁外完成全部网络请求与只读安装校验，
// 拿到写锁并再次确认授权后再创建/校验推荐目录，按“全量预检 -> 逐套落盘 -> 清理旧受管文件”执行。
func (a *app) applyMayhemItemSetsWithOptions(ctx context.Context, client *LCUClient, championID int, kinds []string, source string, opts mayhemApplyOptions, beforeWrite func() error) (mayhemItemSetsApplyResponse, int, settingsLocation, error) {
	// 1. 锁外网络请求与只读安装校验（不创建推荐目录）。
	location, err := locateMayhemGameSettingsReadOnly(ctx, client)
	if err != nil {
		var unavailable *mayhemClientUnavailableError
		if errors.As(err, &unavailable) {
			return mayhemItemSetsApplyResponse{}, http.StatusConflict, settingsLocation{}, err
		}
		return mayhemItemSetsApplyResponse{}, http.StatusInternalServerError, settingsLocation{}, err
	}

	stylesResult, err := a.championDataProvider().loadMayhemStyles(ctx, championID)
	if err != nil {
		return mayhemItemSetsApplyResponse{}, http.StatusBadGateway, location, err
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
	noStyleKinds := map[string]bool{}
	candidates := make([]mayhemPreparedTarget, 0, len(kinds))

	for _, kind := range kinds {
		st, found := styleByKind[kind]
		if !found {
			noStyleKinds[kind] = true
			resp.Skipped = append(resp.Skipped, mayhemItemSetSkipped{Kind: kind, Reason: "noStyle"})
			continue
		}
		set, ok := buildMayhemRecommendedItemSet(championID, st)
		if !ok {
			noStyleKinds[kind] = true
			resp.Skipped = append(resp.Skipped, mayhemItemSetSkipped{Kind: kind, Reason: "noStyle"})
			continue
		}
		parsedChamp, _, uidOK := parseManagedMayhemItemSetUID(set.UID)
		if !uidOK || parsedChamp != championID {
			return mayhemItemSetsApplyResponse{}, http.StatusInternalServerError, location, errors.New("海斗推荐方案标识无效")
		}
		data, marshalErr := json.Marshal(set)
		if marshalErr != nil || len(data) > mayhemItemSetMaxBytes {
			return mayhemItemSetsApplyResponse{}, http.StatusInternalServerError, location, errors.New("海斗推荐方案数据无效")
		}
		candidates = append(candidates, mayhemPreparedTarget{
			kind:     kind,
			set:      set,
			fileName: set.UID + ".json",
			data:     data,
		})
	}

	// 2. 拿到写锁后二次复核授权，再解析/创建推荐目录并执行全量预检与落盘。
	a.itemSetMu.Lock()
	defer a.itemSetMu.Unlock()

	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			var unavailable *mayhemClientUnavailableError
			if errors.As(err, &unavailable) {
				return mayhemItemSetsApplyResponse{}, http.StatusConflict, location, err
			}
			return mayhemItemSetsApplyResponse{}, http.StatusInternalServerError, location, err
		}
	}

	handle, err := openVerifiedMayhemDir(location, len(candidates) > 0)
	if err != nil {
		var unavailable *mayhemClientUnavailableError
		if errors.As(err, &unavailable) {
			return mayhemItemSetsApplyResponse{}, http.StatusConflict, location, err
		}
		return mayhemItemSetsApplyResponse{}, http.StatusInternalServerError, location, err
	}
	if handle == nil {
		// 本次全为 noStyle 且推荐目录尚不存在：无需创建空目录，直接成功返回。
		a.recordDiagnostic(map[string]any{
			"event":         "mayhem_item_sets_apply",
			"source":        source,
			"champion_id":   championID,
			"written_count": 0,
			"skipped_count": len(resp.Skipped),
		})
		return resp, http.StatusOK, location, nil
	}
	defer handle.Close()

	manifest := a.loadMayhemManifestLocked()

	// 3. 写入前预检全部目标，避免写完第一套后因第二套归属冲突留下半截提交。
	readyTargets := make([]mayhemPreparedTarget, 0, len(candidates))
	precheckConflicts := make([]mayhemItemSetSkipped, 0)
	for i := range candidates {
		insp, inspErr := inspectManagedMayhemFile(handle, manifest, candidates[i].fileName, candidates[i].set.UID)
		if inspErr != nil {
			return mayhemItemSetsApplyResponse{}, http.StatusInternalServerError, location, inspErr
		}
		if insp.conflict {
			precheckConflicts = append(precheckConflicts, mayhemItemSetSkipped{
				Kind:   candidates[i].kind,
				Reason: "userModified",
			})
			continue
		}
		candidates[i].precheck = insp
		readyTargets = append(readyTargets, candidates[i])
	}

	if len(precheckConflicts) > 0 {
		resp.Skipped = append(resp.Skipped, precheckConflicts...)
		if source == "manual" {
			// 手动写入在预检发现任意归属冲突时整批拒绝，保留全部磁盘文件并返回 409 conflict。
			resp.Error = "conflict"
			a.recordDiagnostic(map[string]any{
				"event":          "mayhem_item_sets_conflict",
				"source":         source,
				"champion_id":    championID,
				"conflict_count": len(precheckConflicts),
			})
			return resp, http.StatusConflict, location, &mayhemConflictError{err: errMayhemUserModified}
		}
		// 自动写入直接跳过冲突文件，绝不覆盖，其余未冲突套继续写入。
		a.recordDiagnostic(map[string]any{
			"event":          "mayhem_item_sets_auto_skip_conflict",
			"champion_id":    championID,
			"conflict_count": len(precheckConflicts),
		})
	}

	// 4. 逐套提交通过预检的目标；每成功一套立即写后回读并登记 manifest。
	writtenUIDs := make(map[string]bool, len(readyTargets))
	writeFailures := 0
	commitConflicts := make([]mayhemItemSetSkipped, 0)

	for _, target := range readyTargets {
		if beforeWrite != nil {
			if err := beforeWrite(); err != nil {
				if len(resp.Written) == 0 {
					var unavailable *mayhemClientUnavailableError
					if errors.As(err, &unavailable) {
						return mayhemItemSetsApplyResponse{}, http.StatusConflict, location, err
					}
					return mayhemItemSetsApplyResponse{}, http.StatusInternalServerError, location, err
				}
				writeFailures++
				resp.Failed = append(resp.Failed, mayhemItemSetFailed{Kind: target.kind, Reason: "aborted"})
				continue
			}
		}

		var commitErr error
		if !target.precheck.exists {
			commitErr = createExclusiveInRoot(handle, target.fileName, target.data, beforeWrite)
		} else {
			commitErr = replaceOwnedInRoot(handle, manifest, target.fileName, target.set.UID, target.precheck, target.data, beforeWrite)
		}
		if commitErr != nil {
			if errors.Is(commitErr, errMayhemUserModified) {
				if len(resp.Written) > 0 {
					resp.Failed = append(resp.Failed, mayhemItemSetFailed{Kind: target.kind, Reason: "userModified"})
				} else {
					commitConflicts = append(commitConflicts, mayhemItemSetSkipped{Kind: target.kind, Reason: "userModified"})
				}
				a.recordDiagnostic(map[string]any{
					"event":       "mayhem_item_sets_commit_conflict",
					"source":      source,
					"champion_id": championID,
					"kind":        target.kind,
				})
				continue
			}
			writeFailures++
			resp.Failed = append(resp.Failed, mayhemItemSetFailed{Kind: target.kind, Reason: "writeFailed"})
			a.recordDiagnostic(map[string]any{
				"event":       "mayhem_item_sets_write_failed",
				"source":      source,
				"champion_id": championID,
				"kind":        target.kind,
				"reason":      safeDiagnosticReason(commitErr),
			})
			continue
		}

		if err := readbackVerifyInRoot(handle, target.fileName, target.set, target.data); err != nil {
			writeFailures++
			resp.Failed = append(resp.Failed, mayhemItemSetFailed{Kind: target.kind, Reason: "writeFailed"})
			a.recordDiagnostic(map[string]any{
				"event":       "mayhem_item_sets_readback_failed",
				"source":      source,
				"champion_id": championID,
				"kind":        target.kind,
				"reason":      safeDiagnosticReason(err),
			})
			continue
		}

		manifest.record(handle.dir, target.fileName, target.set.UID, championID, target.kind, mayhemSHA256Hex(target.data))
		if err := a.saveMayhemManifestLocked(manifest); err != nil {
			a.recordDiagnostic(map[string]any{
				"event":       "mayhem_item_sets_manifest_save_failed",
				"source":      source,
				"champion_id": championID,
				"kind":        target.kind,
				"reason":      safeDiagnosticReason(err),
			})
		}
		writtenUIDs[target.set.UID] = true
		resp.Written = append(resp.Written, mayhemItemSetWritten{Kind: target.kind, Title: target.set.Title})
	}

	if len(commitConflicts) > 0 {
		resp.Skipped = append(resp.Skipped, commitConflicts...)
	}

	// 5. 根据实际写入结果决定返回状态码。
	if len(resp.Written) == 0 {
		if len(commitConflicts) > 0 && writeFailures == 0 {
			if source == "manual" {
				resp.Error = "conflict"
				return resp, http.StatusConflict, location, &mayhemConflictError{err: errMayhemUserModified}
			}
		}
		if writeFailures > 0 {
			return resp, http.StatusInternalServerError, location, errors.New("海斗推荐文件写入失败，请检查目录权限")
		}
	}

	// 6. 清理受管旧方案并将列目录/删除错误如实上报到 failed 与诊断日志。
	cleanupFailed := a.cleanupStaleMayhemItemSetsLocked(handle, manifest, mayhemCleanupOptions{
		currentChampionID:     championID,
		noStyleKinds:          noStyleKinds,
		writtenUIDs:           writtenUIDs,
		keepChampions:         opts.keepChampions,
		cleanupCrossChampions: opts.cleanupCrossChampions,
	}, beforeWrite)
	if len(cleanupFailed) > 0 {
		resp.Failed = append(resp.Failed, cleanupFailed...)
	}

	a.recordDiagnostic(map[string]any{
		"event":         "mayhem_item_sets_apply",
		"source":        source,
		"champion_id":   championID,
		"written_count": len(resp.Written),
		"skipped_count": len(resp.Skipped),
		"failed_count":  len(resp.Failed),
	})
	return resp, http.StatusOK, location, nil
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
	kinds, err := parseMayhemItemSetKindsRaw(req.Kinds)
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
		var conflict *mayhemConflictError
		if errors.As(err, &conflict) || resp.Error == "conflict" {
			writeMayhemJSONStatus(w, http.StatusConflict, resp)
			return
		}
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

// mayhemAutoGameRecord 保存单个「账号 + 对局」的已写与退避状态，跨断连重连保留，确认新局或对局结束才清理。
type mayhemAutoGameRecord struct {
	appliedChamps map[int]bool
	appliedKinds  map[int]map[string]bool
	writtenChamps map[int]bool
	retryAfter    map[int]time.Time
	retryFailures map[int]int
	updatedAt     time.Time
}

func newMayhemAutoGameRecord() *mayhemAutoGameRecord {
	return &mayhemAutoGameRecord{
		appliedChamps: map[int]bool{},
		appliedKinds:  map[int]map[string]bool{},
		writtenChamps: map[int]bool{},
		retryAfter:    map[int]time.Time{},
		retryFailures: map[int]int{},
		updatedAt:     time.Now(),
	}
}

type mayhemAutoEventHint struct {
	phase string
	cs    *lcuChampSelectSession
	flow  *lcuGameflowSession
}

type mayhemAutoItemSetState struct {
	mu                    sync.Mutex
	client                *LCUClient
	activeAccountKey      string
	activeGameKey         string
	games                 map[string]*mayhemAutoGameRecord
	inFlight              map[string]map[int]bool
	observedPhase         string
	observedCS            *lcuChampSelectSession
	observedCSGameKey     string
	observedFlow          *lcuGameflowSession
	observedFlowGameKey   string
	observedFlowConfirmed bool
	lastAutoLocation      *settingsLocation
	pendingChamp          int
	pendingGameKey        string
	changedAt             time.Time
	cancel                context.CancelFunc
	generation            uint64
	processingSeq         uint64
	nextSeq               uint64
	queued                bool
	queuedHint            *mayhemAutoEventHint
	cleanupCancel         context.CancelFunc
	cleanupWG             sync.WaitGroup
	memManifest           *mayhemItemSetManifest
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
			games:    map[string]*mayhemAutoGameRecord{},
			inFlight: map[string]map[int]bool{},
		}
		mayhemAutoStates[a] = state
	}
	return state
}

// isMayhemAutoMatch 严格确认当前对局属于海克斯大乱斗：
// 要求模式字段与地图字段完整（KIWI / ARAM_MAYHEM 且 map 12），且与 resolveGameplayRecommendationMode=="hextech-aram" 同口径，
// 防止 2400 经典海斗与海克斯海斗共用队列在字段缺失时被误判。
func isMayhemAutoMatch(queueID int64, gameMode string, mapID int64) bool {
	mode := strings.ToUpper(strings.TrimSpace(gameMode))
	if mode != gameModeKIWI && mode != gameModeARAMMayhem {
		return false
	}
	if mapID != mayhemItemSetMapID {
		return false
	}
	return resolveGameplayRecommendationMode(queueID, mode, mapID).InternalMode == "hextech-aram"
}

// isConfirmedMayhemAutoMatch 校验 gameflow 会话数据是否完整并明确确认为海克斯大乱斗。
func isConfirmedMayhemAutoMatch(flow lcuGameflowSession, csQueueID int64) bool {
	queueID := flow.GameData.Queue.ID
	if queueID == 0 {
		queueID = csQueueID
	}
	gameMode := strings.TrimSpace(firstNonEmpty(flow.GameData.Queue.GameMode, flow.Map.GameMode))
	mapID := flow.GameData.Queue.MapID
	if mapID == 0 {
		mapID = flow.Map.ID
	}
	if !isMayhemAutoMatch(queueID, gameMode, mapID) {
		return false
	}
	label := firstNonEmpty(flow.GameData.Queue.Name, flow.GameData.Queue.ShortName, flow.GameData.Queue.Type)
	if queueModeGroupForLabel(queueID, gameMode, mapID, label) == "hextech-classic" {
		return false
	}
	return true
}

func isMayhemAutoActivePhase(phase string) bool {
	switch phase {
	case "ChampSelect", "GameStart", "InProgress", "Reconnect":
		return true
	default:
		return false
	}
}

func mayhemAutoAccountKey(current Summoner) string {
	if puuid := strings.TrimSpace(current.PUUID); puuid != "" {
		return "puuid:" + strings.ToLower(puuid)
	}
	if current.SummonerID > 0 {
		return fmt.Sprintf("summoner:%d", current.SummonerID)
	}
	if current.AccountID > 0 {
		return fmt.Sprintf("account:%d", current.AccountID)
	}
	return "anonymous"
}

func (a *app) currentMayhemAccountKey() (Summoner, string) {
	if a == nil {
		return Summoner{}, "anonymous"
	}
	a.mu.RLock()
	current := a.summoner
	a.mu.RUnlock()
	return current, mayhemAutoAccountKey(current)
}

func mayhemAutoCompositeKey(accountKey, gameKey string) string {
	return accountKey + "|" + gameKey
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

func cloneChampSelectSession(cs lcuChampSelectSession) *lcuChampSelectSession {
	cp := cs
	if cs.LocalPlayerCellID != nil {
		v := *cs.LocalPlayerCellID
		cp.LocalPlayerCellID = &v
	}
	if len(cs.MyTeam) > 0 {
		cp.MyTeam = append([]lcuChampSelectPlayer(nil), cs.MyTeam...)
	}
	return &cp
}

func cloneGameflowSession(flow lcuGameflowSession) *lcuGameflowSession {
	cp := flow
	if len(flow.GameData.TeamOne) > 0 {
		cp.GameData.TeamOne = append([]lcuLivePlayer(nil), flow.GameData.TeamOne...)
	}
	if len(flow.GameData.TeamTwo) > 0 {
		cp.GameData.TeamTwo = append([]lcuLivePlayer(nil), flow.GameData.TeamTwo...)
	}
	return &cp
}

func (s *mayhemAutoItemSetState) trimGamesLocked(keepKey string) {
	if len(s.games) <= mayhemAutoMaxTrackedGames {
		return
	}
	type keyed struct {
		key       string
		updatedAt time.Time
	}
	list := make([]keyed, 0, len(s.games))
	for k, rec := range s.games {
		if k == keepKey {
			continue
		}
		list = append(list, keyed{key: k, updatedAt: rec.updatedAt})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].updatedAt.Before(list[j].updatedAt)
	})
	excess := len(s.games) - mayhemAutoMaxTrackedGames
	for i := 0; i < excess && i < len(list); i++ {
		delete(s.games, list[i].key)
	}
}

func (s *mayhemAutoItemSetState) ensureGameRecordLocked(accountKey, gameKey string) (*mayhemAutoGameRecord, string) {
	if s.games == nil {
		s.games = map[string]*mayhemAutoGameRecord{}
	}
	// 同账号选人初期使用 session:... 键、拿到真实 gameId 后平滑迁移到 game:...，保留已写与退避记录。
	if s.activeAccountKey == accountKey && strings.HasPrefix(s.activeGameKey, "session:") && strings.HasPrefix(gameKey, "game:") {
		oldComposite := mayhemAutoCompositeKey(accountKey, s.activeGameKey)
		newComposite := mayhemAutoCompositeKey(accountKey, gameKey)
		if oldRec, exists := s.games[oldComposite]; exists {
			if existingNew, hasNew := s.games[newComposite]; hasNew {
				for cid := range oldRec.appliedChamps {
					existingNew.appliedChamps[cid] = true
				}
				for cid := range oldRec.writtenChamps {
					existingNew.writtenChamps[cid] = true
				}
				for cid, kinds := range oldRec.appliedKinds {
					if existingNew.appliedKinds[cid] == nil {
						existingNew.appliedKinds[cid] = map[string]bool{}
					}
					for k := range kinds {
						existingNew.appliedKinds[cid][k] = true
					}
				}
			} else {
				s.games[newComposite] = oldRec
			}
			delete(s.games, oldComposite)
		}
		if oldFlight := s.inFlight[oldComposite]; len(oldFlight) > 0 {
			if s.inFlight[newComposite] == nil {
				s.inFlight[newComposite] = map[int]bool{}
			}
			for cid := range oldFlight {
				s.inFlight[newComposite][cid] = true
			}
			delete(s.inFlight, oldComposite)
		}
		if s.observedFlowGameKey == s.activeGameKey {
			s.observedFlowGameKey = gameKey
		}
		s.activeGameKey = gameKey
	} else if s.activeAccountKey == accountKey && s.activeGameKey != "" && s.activeGameKey != gameKey {
		// 确认进入同一账号的新对局：删除该账号已结束的旧局去重记录。
		if strings.HasPrefix(gameKey, "game:") || strings.HasPrefix(s.activeGameKey, "game:") {
			delete(s.games, mayhemAutoCompositeKey(accountKey, s.activeGameKey))
		}
	}

	s.activeAccountKey = accountKey
	s.activeGameKey = gameKey
	composite := mayhemAutoCompositeKey(accountKey, gameKey)
	rec := s.games[composite]
	if rec == nil {
		rec = newMayhemAutoGameRecord()
		s.games[composite] = rec
		s.trimGamesLocked(composite)
	}
	rec.updatedAt = time.Now()
	return rec, composite
}

func (s *mayhemAutoItemSetState) lookupGameRecordLocked(accountKey, gameKey string) (*mayhemAutoGameRecord, string) {
	composite := mayhemAutoCompositeKey(accountKey, gameKey)
	if rec := s.games[composite]; rec != nil {
		return rec, composite
	}
	if s.activeAccountKey == accountKey && s.activeGameKey != "" && strings.HasPrefix(gameKey, "session:") && strings.HasPrefix(s.activeGameKey, "game:") {
		activeComposite := mayhemAutoCompositeKey(accountKey, s.activeGameKey)
		if rec := s.games[activeComposite]; rec != nil {
			return rec, activeComposite
		}
	}
	return nil, composite
}

func (s *mayhemAutoItemSetState) shouldShortCircuitLocked(accountKey, gameKey string, champID int, now time.Time) bool {
	if champID <= 0 || gameKey == "" {
		return false
	}
	rec, composite := s.lookupGameRecordLocked(accountKey, gameKey)
	if s.inFlight[composite][champID] {
		return true
	}
	if rec == nil {
		return false
	}
	if rec.appliedChamps[champID] {
		return true
	}
	if until, ok := rec.retryAfter[champID]; ok && now.Before(until) {
		return true
	}
	return false
}

func (s *mayhemAutoItemSetState) clearConnectionScopedLocked(newClient *LCUClient) {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.client = newClient
	s.observedPhase = ""
	s.observedCS = nil
	s.observedCSGameKey = ""
	s.observedFlow = nil
	s.observedFlowGameKey = ""
	s.observedFlowConfirmed = false
	s.pendingChamp = 0
	s.pendingGameKey = ""
	s.changedAt = time.Time{}
	s.inFlight = map[string]map[int]bool{}
	s.processingSeq = 0
	s.queued = false
	s.queuedHint = nil
	s.generation++
}

// mayhemProtectedChampions 返回当前活跃海斗对局已写入或飞行中的英雄集合，
// 防止同局内手动或结束清理误删本局已写英雄方案。
func (a *app) mayhemProtectedChampions() map[int]bool {
	if a == nil {
		return nil
	}
	mayhemAutoStatesMu.Lock()
	state := mayhemAutoStates[a]
	mayhemAutoStatesMu.Unlock()
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.activeAccountKey == "" || state.activeGameKey == "" {
		return nil
	}
	composite := mayhemAutoCompositeKey(state.activeAccountKey, state.activeGameKey)
	out := map[int]bool{}
	if rec := state.games[composite]; rec != nil {
		for cid := range rec.writtenChamps {
			out[cid] = true
		}
		for cid := range rec.appliedChamps {
			out[cid] = true
		}
	}
	for cid := range state.inFlight[composite] {
		out[cid] = true
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// cancelMayhemAutoItemSetSession 在客户端断开连接或切换客户端实例时调用：
// 立即取消旧连接的防抖与请求任务避免重复 goroutine，但保留按「账号+gameId+championId」的去重记录。
func (a *app) cancelMayhemAutoItemSetSession() {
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
	state.clearConnectionScopedLocked(nil)
	state.mu.Unlock()
}

// finishMayhemAutoGame 在明确感知对局结束（EndOfGame / Lobby / None 等非活跃阶段）时调用：
// 清理本局去重与保护记录，并在自动写入开关仍开启时安全异步清理本局自动写过的受管旧方案。
func (a *app) finishMayhemAutoGame(client *LCUClient, accountKey string) {
	if a == nil {
		return
	}
	mayhemAutoStatesMu.Lock()
	state := mayhemAutoStates[a]
	mayhemAutoStatesMu.Unlock()
	if state == nil {
		return
	}

	var endedChamps map[int]bool
	var locationCopy *settingsLocation
	var cleanupCtx context.Context

	state.mu.Lock()
	if state.cancel != nil {
		state.cancel()
		state.cancel = nil
	}
	state.observedPhase = ""
	state.observedCS = nil
	state.observedCSGameKey = ""
	state.observedFlow = nil
	state.observedFlowGameKey = ""
	state.observedFlowConfirmed = false
	state.pendingChamp = 0
	state.pendingGameKey = ""
	state.changedAt = time.Time{}
	state.inFlight = map[string]map[int]bool{}
	state.processingSeq = 0
	state.queued = false
	state.queuedHint = nil
	state.generation++

	if state.activeGameKey != "" && (accountKey == "" || state.activeAccountKey == accountKey) {
		composite := mayhemAutoCompositeKey(state.activeAccountKey, state.activeGameKey)
		if rec := state.games[composite]; rec != nil && len(rec.writtenChamps) > 0 {
			endedChamps = make(map[int]bool, len(rec.writtenChamps))
			for cid := range rec.writtenChamps {
				endedChamps[cid] = true
			}
		}
		delete(state.games, composite)
		state.activeGameKey = ""
	}
	if len(endedChamps) > 0 && state.lastAutoLocation != nil && a.mayhemAssistEnabled("autoWriteItemSets") {
		loc := *state.lastAutoLocation
		locationCopy = &loc
		if state.cleanupCancel != nil {
			state.cleanupCancel()
		}
		var cancel context.CancelFunc
		cleanupCtx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		state.cleanupCancel = cancel
		state.cleanupWG.Add(1)
	}
	state.mu.Unlock()

	if locationCopy != nil {
		a.goSafe("mayhem-auto-end-cleanup", func() {
			defer state.cleanupWG.Done()
			defer func() {
				state.mu.Lock()
				if state.cleanupCancel != nil {
					state.cleanupCancel()
					state.cleanupCancel = nil
				}
				state.mu.Unlock()
			}()
			a.cleanupEndedMayhemAutoGame(cleanupCtx, client, *locationCopy, endedChamps)
		})
	}
}

// cleanupEndedMayhemAutoGame 在对局结束后安全清理上局自动写入的受管海斗方案。
// 拿写锁后再次校验自动写入开关与目录安全性，跳过任何已被新一局保护的英雄或用户修改过的文件。
func (a *app) cleanupEndedMayhemAutoGame(ctx context.Context, client *LCUClient, location settingsLocation, endedChamps map[int]bool) {
	if a == nil || len(endedChamps) == 0 || ctx.Err() != nil {
		return
	}
	if !a.mayhemAssistEnabled("autoWriteItemSets") {
		return
	}
	beforeWrite := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !a.mayhemAssistEnabled("autoWriteItemSets") {
			return errors.New("海斗自动写入已关闭")
		}
		if client != nil {
			currClient, _, err := a.gameplayClient()
			if err != nil || currClient != client {
				return errors.New("客户端连接已变化")
			}
		}
		return nil
	}

	a.itemSetMu.Lock()
	defer a.itemSetMu.Unlock()

	if err := beforeWrite(); err != nil {
		return
	}
	handle, err := openVerifiedMayhemDir(location, false)
	if err != nil || handle == nil {
		return
	}
	defer handle.Close()

	manifest := a.loadMayhemManifestLocked()
	keep := a.mayhemProtectedChampions()
	_ = a.cleanupStaleMayhemItemSetsLocked(handle, manifest, mayhemCleanupOptions{
		keepChampions:         keep,
		onlyChampions:         endedChamps,
		cleanupCrossChampions: true,
	}, beforeWrite)
}

// resetMayhemAutoItemSets 完全重置自动写入内存状态与去重记录并等待清理协程收尾（供测试清理使用）。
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
	if state.cleanupCancel != nil {
		state.cleanupCancel()
		state.cleanupCancel = nil
	}
	state.client = nil
	state.activeAccountKey = ""
	state.activeGameKey = ""
	state.games = map[string]*mayhemAutoGameRecord{}
	state.inFlight = map[string]map[int]bool{}
	state.observedPhase = ""
	state.observedCS = nil
	state.observedCSGameKey = ""
	state.observedFlow = nil
	state.observedFlowGameKey = ""
	state.observedFlowConfirmed = false
	state.lastAutoLocation = nil
	state.pendingChamp = 0
	state.pendingGameKey = ""
	state.changedAt = time.Time{}
	state.processingSeq = 0
	state.queued = false
	state.queuedHint = nil
	state.generation++
	state.mu.Unlock()
	state.cleanupWG.Wait()
}

// observeMayhemAutoItemSetEvent 在 LCU 事件流中感知阶段与选人变化，优先复用事件中的阶段与英雄并在已写时直接短路。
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
		phase = strings.TrimSpace(phase)
		if !isMayhemAutoActivePhase(phase) {
			_, accountKey := a.currentMayhemAccountKey()
			a.finishMayhemAutoGame(client, accountKey)
			return
		}
		_, accountKey := a.currentMayhemAccountKey()
		state := a.mayhemAutoState()
		state.mu.Lock()
		if state.client != client {
			state.clearConnectionScopedLocked(client)
		}
		state.observedPhase = phase
		if phase == "ChampSelect" && state.observedCS != nil {
			champID := int(champSelectCurrentChampion(*state.observedCS))
			if champID <= 0 || state.shouldShortCircuitLocked(accountKey, state.observedCSGameKey, champID, time.Now()) {
				state.mu.Unlock()
				return
			}
		}
		state.mu.Unlock()
		if !a.mayhemAssistEnabled("autoWriteItemSets") {
			return
		}
		a.triggerMayhemAutoItemSetWithHint(ctx, client, &mayhemAutoEventHint{phase: phase})

	case "/lol-gameflow/v1/session":
		if !a.mayhemAssistEnabled("autoWriteItemSets") {
			return
		}
		if event.EventType == "Delete" || strings.TrimSpace(string(event.Data)) == "null" {
			return
		}
		var flow lcuGameflowSession
		if json.Unmarshal(event.Data, &flow) != nil {
			return
		}
		phase := strings.TrimSpace(flow.Phase)
		if phase != "" && !isMayhemAutoActivePhase(phase) {
			_, accountKey := a.currentMayhemAccountKey()
			a.finishMayhemAutoGame(client, accountKey)
			return
		}
		current, accountKey := a.currentMayhemAccountKey()
		flowCopy := cloneGameflowSession(flow)
		state := a.mayhemAutoState()
		state.mu.Lock()
		if state.client != client {
			state.clearConnectionScopedLocked(client)
		}
		if phase != "" {
			state.observedPhase = phase
		}
		flowGameKey := mayhemAutoGameKey(0, flow.GameData.GameID, flow.GameData.Queue.ID, nil)
		if flow.GameData.GameID > 0 && isConfirmedMayhemAutoMatch(flow, 0) {
			state.observedFlow = flowCopy
			state.observedFlowGameKey = flowGameKey
			state.observedFlowConfirmed = true
		}
		// 若阶段已进入游戏内且本人英雄在当前局已写过，直接短路不触发额外 LCU 请求。
		if phase != "" && phase != "ChampSelect" && flow.GameData.GameID > 0 {
			if selfChamp := int(mayhemGameflowSelfChampion(flow, current)); selfChamp > 0 && state.shouldShortCircuitLocked(accountKey, flowGameKey, selfChamp, time.Now()) {
				state.mu.Unlock()
				return
			}
		}
		state.mu.Unlock()
		a.triggerMayhemAutoItemSetWithHint(ctx, client, &mayhemAutoEventHint{phase: phase, flow: flowCopy})

	case "/lol-champ-select/v1/session":
		// 开关关闭时直接返回：纯内存缓存，零磁盘 IO、零 LCU 请求。
		if !a.mayhemAssistEnabled("autoWriteItemSets") {
			return
		}
		if event.EventType == "Delete" || strings.TrimSpace(string(event.Data)) == "null" {
			return
		}
		var session lcuChampSelectSession
		if json.Unmarshal(event.Data, &session) != nil {
			return
		}
		csCopy := cloneChampSelectSession(session)
		champID := int(champSelectCurrentChampion(session))
		csGameKey := mayhemAutoGameKey(session.GameID, 0, session.QueueID, session.LocalPlayerCellID)
		_, accountKey := a.currentMayhemAccountKey()
		now := time.Now()

		state := a.mayhemAutoState()
		state.mu.Lock()
		if state.client != client {
			state.clearConnectionScopedLocked(client)
		}
		state.observedPhase = "ChampSelect"
		state.observedCS = csCopy
		state.observedCSGameKey = csGameKey
		if champID != state.pendingChamp || csGameKey != state.pendingGameKey {
			state.pendingChamp = champID
			state.pendingGameKey = csGameKey
			state.changedAt = now
			if state.cancel != nil {
				state.cancel()
				state.cancel = nil
			}
		}
		// 未选定英雄，或当前账号+gameId+championId 已写/在飞/处于瞬时失败退避期内，直接短路，零 LCU 请求。
		if champID <= 0 || state.shouldShortCircuitLocked(accountKey, csGameKey, champID, now) {
			state.mu.Unlock()
			return
		}
		var cachedFlow *lcuGameflowSession
		if session.GameID > 0 && state.observedFlowConfirmed && state.observedFlowGameKey == csGameKey && state.observedFlow != nil {
			cachedFlow = cloneGameflowSession(*state.observedFlow)
		}
		state.mu.Unlock()

		a.triggerMayhemAutoItemSetWithHint(ctx, client, &mayhemAutoEventHint{
			phase: "ChampSelect",
			cs:    csCopy,
			flow:  cachedFlow,
		})
	}
}

// triggerMayhemAutoItemSet 异步单飞触发一次海斗自动写入检查（供每秒选人时钟与事件流就绪调用）。
// 开关关闭时走内存缓存零 IO 零 LCU；已写过当前账号+gameId+championId 时入口直接短路不发 LCU 请求。
func (a *app) triggerMayhemAutoItemSet(parent context.Context, client *LCUClient) {
	if a == nil || client == nil || !a.mayhemAssistEnabled("autoWriteItemSets") {
		return
	}
	current, accountKey := a.currentMayhemAccountKey()
	now := time.Now()

	state := a.mayhemAutoState()
	var cachedHint *mayhemAutoEventHint
	state.mu.Lock()
	if state.client == client {
		switch state.observedPhase {
		case "ChampSelect":
			if state.observedCS != nil {
				champID := int(champSelectCurrentChampion(*state.observedCS))
				if champID <= 0 || state.shouldShortCircuitLocked(accountKey, state.observedCSGameKey, champID, now) {
					state.mu.Unlock()
					return
				}
				cachedHint = &mayhemAutoEventHint{
					phase: "ChampSelect",
					cs:    cloneChampSelectSession(*state.observedCS),
				}
				if state.observedCS.GameID > 0 && state.observedFlowConfirmed && state.observedFlowGameKey == state.observedCSGameKey && state.observedFlow != nil {
					cachedHint.flow = cloneGameflowSession(*state.observedFlow)
				}
			}
		case "GameStart", "InProgress", "Reconnect":
			if state.observedFlow != nil && state.observedFlowConfirmed && state.observedFlow.GameData.GameID > 0 {
				selfChamp := int(mayhemGameflowSelfChampion(*state.observedFlow, current))
				if selfChamp > 0 && state.shouldShortCircuitLocked(accountKey, state.observedFlowGameKey, selfChamp, now) {
					state.mu.Unlock()
					return
				}
			}
		}
	}
	state.mu.Unlock()

	a.triggerMayhemAutoItemSetWithHint(parent, client, cachedHint)
}

func (a *app) triggerMayhemAutoItemSetWithHint(parent context.Context, client *LCUClient, hint *mayhemAutoEventHint) {
	if a == nil || client == nil || parent.Err() != nil || !a.mayhemAssistEnabled("autoWriteItemSets") {
		return
	}
	state := a.mayhemAutoState()
	state.mu.Lock()
	if state.client != nil && state.client != client {
		state.clearConnectionScopedLocked(client)
	}
	if state.processingSeq != 0 {
		state.queued = true
		if hint != nil {
			state.queuedHint = hint
		}
		state.mu.Unlock()
		return
	}
	state.nextSeq++
	seq := state.nextSeq
	state.processingSeq = seq
	state.mu.Unlock()

	a.goSafe("mayhem-auto-item-sets", func() {
		defer func() {
			state.mu.Lock()
			var nextHint *mayhemAutoEventHint
			queued := false
			if state.processingSeq == seq {
				state.processingSeq = 0
				queued = state.queued
				nextHint = state.queuedHint
				state.queued = false
				state.queuedHint = nil
			}
			state.mu.Unlock()
			if queued && parent.Err() == nil && a.mayhemAssistEnabled("autoWriteItemSets") {
				a.triggerMayhemAutoItemSetWithHint(parent, client, nextHint)
			}
		}()
		a.runMayhemAutoItemSetPassWithHint(parent, client, hint)
	})
}

// runMayhemAutoItemSetPass 执行一轮海斗自动写入判定与落盘（无事件提示时主动探测最新 LCU 状态）。
func (a *app) runMayhemAutoItemSetPass(parent context.Context, client *LCUClient) {
	a.runMayhemAutoItemSetPassWithHint(parent, client, nil)
}

func (a *app) runMayhemAutoItemSetPassWithHint(parent context.Context, client *LCUClient, hint *mayhemAutoEventHint) {
	if a == nil || client == nil || parent.Err() != nil || !a.mayhemAssistEnabled("autoWriteItemSets") {
		return
	}
	state := a.mayhemAutoState()
	passCtx, passCancel := context.WithCancel(parent)
	defer passCancel()

	state.mu.Lock()
	if state.client != nil && state.client != client {
		state.clearConnectionScopedLocked(client)
	}
	state.client = client
	if state.cancel != nil {
		state.cancel()
	}
	state.cancel = passCancel
	generation := state.generation
	state.mu.Unlock()

	defer func() {
		state.mu.Lock()
		if state.generation == generation && state.client == client {
			state.cancel = nil
		}
		state.mu.Unlock()
	}()

	probeCtx, probeCancel := context.WithTimeout(passCtx, 12*time.Second)
	defer probeCancel()

	// 1. 阶段：优先复用事件里已有的阶段，缺失时才查 LCU。
	phase := ""
	if hint != nil {
		phase = strings.TrimSpace(hint.phase)
	}
	if phase == "" {
		if err := client.RequestJSON(probeCtx, http.MethodGet, "/lol-gameflow/v1/gameflow-phase", nil, &phase); err != nil {
			return
		}
		phase = strings.TrimSpace(phase)
	}
	if !isMayhemAutoActivePhase(phase) {
		_, accountKey := a.currentMayhemAccountKey()
		a.finishMayhemAutoGame(client, accountKey)
		return
	}

	current, accountKey := a.currentMayhemAccountKey()
	var championID int
	var gameKey string

	if phase == "ChampSelect" {
		// 2a. 选人会话：优先复用事件携带的选人数据，缺失时才查 LCU。
		var cs lcuChampSelectSession
		if hint != nil && hint.cs != nil {
			cs = *hint.cs
		} else {
			if err := client.RequestJSON(probeCtx, http.MethodGet, "/lol-champ-select/v1/session", nil, &cs); err != nil {
				return
			}
		}
		championID = int(champSelectCurrentChampion(cs))
		if championID <= 0 {
			return
		}
		csGameKey := mayhemAutoGameKey(cs.GameID, 0, cs.QueueID, cs.LocalPlayerCellID)
		state.mu.Lock()
		if state.client == client && state.generation == generation {
			state.observedPhase = "ChampSelect"
			state.observedCS = cloneChampSelectSession(cs)
			state.observedCSGameKey = csGameKey
			if cs.GameID > 0 && state.shouldShortCircuitLocked(accountKey, csGameKey, championID, time.Now()) {
				state.mu.Unlock()
				return
			}
		}
		state.mu.Unlock()

		// 3a. 必须取得完整 gameflow 会话并严格确认为海克斯海斗；读取失败或模式/地图字段缺失时直接返回等待下次触发。
		var flow lcuGameflowSession
		hasFlow := false
		if hint != nil && hint.flow != nil && isConfirmedMayhemAutoMatch(*hint.flow, cs.QueueID) {
			flow = *hint.flow
			hasFlow = true
		}
		if !hasFlow {
			if err := client.RequestJSON(probeCtx, http.MethodGet, "/lol-gameflow/v1/session", nil, &flow); err != nil {
				return
			}
		}
		if !isConfirmedMayhemAutoMatch(flow, cs.QueueID) {
			return
		}
		queueID := flow.GameData.Queue.ID
		if queueID == 0 {
			queueID = cs.QueueID
		}
		gameKey = mayhemAutoGameKey(cs.GameID, flow.GameData.GameID, queueID, cs.LocalPlayerCellID)
		if strings.HasPrefix(gameKey, "game:") {
			state.mu.Lock()
			if state.client == client && state.generation == generation {
				state.observedFlow = cloneGameflowSession(flow)
				state.observedFlowGameKey = gameKey
				state.observedFlowConfirmed = true
			}
			state.mu.Unlock()
		}
	} else {
		// 2b. 游戏内阶段：必须取得完整 gameflow 会话并严格确认为海克斯海斗。
		var flow lcuGameflowSession
		if hint != nil && hint.flow != nil {
			flow = *hint.flow
		} else {
			if err := client.RequestJSON(probeCtx, http.MethodGet, "/lol-gameflow/v1/session", nil, &flow); err != nil {
				return
			}
		}
		if !isConfirmedMayhemAutoMatch(flow, 0) {
			return
		}
		_, latestCurrent, err := a.gameplayClient()
		if err != nil {
			return
		}
		current = latestCurrent
		accountKey = mayhemAutoAccountKey(current)
		championID = int(mayhemGameflowSelfChampion(flow, current))
		if championID <= 0 {
			return
		}
		gameKey = mayhemAutoGameKey(0, flow.GameData.GameID, flow.GameData.Queue.ID, nil)
		if strings.HasPrefix(gameKey, "game:") {
			state.mu.Lock()
			if state.client == client && state.generation == generation {
				state.observedPhase = phase
				state.observedFlow = cloneGameflowSession(flow)
				state.observedFlowGameKey = gameKey
				state.observedFlowConfirmed = true
			}
			state.mu.Unlock()
		}
	}

	// 4. 校验去重表、瞬时失败退避、计算待写 kind 与防抖延迟。
	now := time.Now()
	state.mu.Lock()
	if state.generation != generation || state.client != client {
		state.mu.Unlock()
		return
	}
	rec, composite := state.ensureGameRecordLocked(accountKey, gameKey)
	if rec.appliedChamps[championID] || state.inFlight[composite][championID] {
		state.mu.Unlock()
		return
	}
	if until, ok := rec.retryAfter[championID]; ok && now.Before(until) {
		state.mu.Unlock()
		return
	}

	pendingKinds := make([]string, 0, 2)
	doneKinds := rec.appliedKinds[championID]
	for _, kind := range defaultMayhemItemSetKinds() {
		if !doneKinds[kind] {
			pendingKinds = append(pendingKinds, kind)
		}
	}
	if len(pendingKinds) == 0 {
		rec.appliedChamps[championID] = true
		state.mu.Unlock()
		return
	}

	if state.pendingChamp != championID || state.pendingGameKey != gameKey || state.changedAt.IsZero() {
		state.pendingChamp = championID
		state.pendingGameKey = gameKey
		state.changedAt = now
	}
	delay := time.Duration(0)
	if phase == "ChampSelect" && mayhemAutoWriteDebounce > 0 {
		delay = mayhemAutoWriteDebounce - time.Since(state.changedAt)
	}
	state.mu.Unlock()

	writeCtx, writeCancel := context.WithTimeout(passCtx, 18*time.Second)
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

	// 5. 标记飞行中并准备本局保护集合与跨局清理策略：
	// 本局首次自动写入允许清理上一局残留的旧受管英雄方案；同局内换英雄保留已写英雄方案（A->B->A 时 A 仍在）。
	state.mu.Lock()
	if state.generation != generation || state.client != client {
		state.mu.Unlock()
		return
	}
	rec, composite = state.ensureGameRecordLocked(accountKey, gameKey)
	if rec.appliedChamps[championID] || state.inFlight[composite][championID] {
		state.mu.Unlock()
		return
	}
	if until, ok := rec.retryAfter[championID]; ok && time.Now().Before(until) {
		state.mu.Unlock()
		return
	}
	if state.inFlight[composite] == nil {
		state.inFlight[composite] = map[int]bool{}
	}
	state.inFlight[composite][championID] = true
	keepChamps := make(map[int]bool, len(rec.writtenChamps)+1)
	for cid := range rec.writtenChamps {
		keepChamps[cid] = true
	}
	keepChamps[championID] = true
	// 同局内已有已写英雄时不执行跨英雄清理；新局首次写入时清理上一局遗留的旧英雄方案。
	cleanupCross := len(rec.writtenChamps) == 0
	state.mu.Unlock()

	defer func() {
		state.mu.Lock()
		if m := state.inFlight[composite]; m != nil {
			delete(m, championID)
			if len(m) == 0 {
				delete(state.inFlight, composite)
			}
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

	resp, status, loc, err := a.applyMayhemItemSetsWithOptions(writeCtx, client, championID, pendingKinds, "auto", mayhemApplyOptions{
		cleanupCrossChampions: cleanupCross,
		keepChampions:         keepChamps,
	}, beforeWrite)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		// 502 等瞬时失败绝不记为已写：设置指数退避，允许退避期后下次触发自动重试。
		state.mu.Lock()
		var backoff time.Duration
		if rec := state.games[composite]; rec != nil {
			failures := rec.retryFailures[championID] + 1
			rec.retryFailures[championID] = failures
			backoff = mayhemAutoRetryBackoff(failures)
			rec.retryAfter[championID] = time.Now().Add(backoff)
		}
		state.mu.Unlock()
		a.recordDiagnostic(map[string]any{
			"event":       "mayhem_auto_item_sets_failed",
			"champion_id": championID,
			"status":      status,
			"retry_in_ms": backoff.Milliseconds(),
		})
		return
	}

	// 6. 按实际已提交粒度记录成功；若部分 kind 写入失败则保留未完成状态并设置退避以待补写。
	state.mu.Lock()
	if rec := state.games[composite]; rec != nil {
		if rec.appliedKinds[championID] == nil {
			rec.appliedKinds[championID] = map[string]bool{}
		}
		for _, w := range resp.Written {
			rec.appliedKinds[championID][w.Kind] = true
			rec.writtenChamps[championID] = true
		}
		for _, s := range resp.Skipped {
			rec.appliedKinds[championID][s.Kind] = true
		}
		hasWriteFailure := false
		for _, f := range resp.Failed {
			if f.Kind == mayhemItemSetKindTopWinRate || f.Kind == mayhemItemSetKindTopGames {
				hasWriteFailure = true
			}
		}
		allDone := !hasWriteFailure
		for _, kind := range defaultMayhemItemSetKinds() {
			if !rec.appliedKinds[championID][kind] {
				allDone = false
				break
			}
		}
		if allDone {
			rec.appliedChamps[championID] = true
			delete(rec.retryAfter, championID)
			delete(rec.retryFailures, championID)
		} else if hasWriteFailure {
			failures := rec.retryFailures[championID] + 1
			rec.retryFailures[championID] = failures
			rec.retryAfter[championID] = time.Now().Add(mayhemAutoRetryBackoff(failures))
		}
		if len(resp.Written) > 0 && loc.allowedRoot != "" {
			locCopy := loc
			state.lastAutoLocation = &locCopy
		}
	}
	state.mu.Unlock()
}

func mayhemAutoRetryBackoff(failures int) time.Duration {
	if failures <= 0 {
		failures = 1
	}
	base := mayhemAutoRetryBaseBackoff
	if base <= 0 {
		return 0
	}
	maxD := mayhemAutoRetryMaxBackoff
	if maxD < base {
		maxD = base
	}
	backoff := base
	for i := 1; i < failures && backoff < maxD; i++ {
		if backoff > maxD/2 {
			backoff = maxD
			break
		}
		backoff *= 2
	}
	if backoff > maxD {
		backoff = maxD
	}
	return backoff
}
