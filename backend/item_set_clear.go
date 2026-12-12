package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
)

// clearableLegacyItemSetPattern 覆盖历史 v1 版本通过 LCU 或本地推荐目录写入的所有位置标识，
// 包含 normalizeGameplayItemSetPosition 生成的 other 及迁移规则中的 none/all。
var clearableLegacyItemSetPattern = regexp.MustCompile(`^deep-legends-v1-[1-9][0-9]*-(top|jungle|middle|bottom|utility|other|none|all)$`)

// clearItemSetRemoveFile 允许单测注入删除失败故障，默认直接通过 os.Root 安全删除。
var clearItemSetRemoveFile = func(root *os.Root, name string) error {
	return root.Remove(name)
}

// clearItemSetsResult 记录一次手动「清空出装方案」的统计结果。
type clearItemSetsResult struct {
	Removed         int `json:"removed"`
	DiskRemoved     int `json:"diskRemoved,omitempty"`
	LCURemoved      int `json:"lcuRemoved,omitempty"`
	ManifestCleared int `json:"manifestCleared,omitempty"`
}

// isDeepLegendsItemSetUID 精确判定方案 UID 是否确认为 Deep Legends 写入：
//   - R325/R326 海斗流派：deep-legends-mayhem-<英雄ID>-(topWinRate|topGames)
//   - R71/R298 推荐文件：deep-legends-v2-recommended
//   - 历史 v1 方案：deep-legends-v1-<英雄ID>-<位置>
//
// 绝不凭标题含 DL 或 startedFrom 判断归属，避免误删玩家自建或第三方方案。
func isDeepLegendsItemSetUID(uid string) bool {
	if uid == recommendedItemSetUID {
		return true
	}
	if clearableLegacyItemSetPattern.MatchString(uid) {
		return true
	}
	_, _, ok := parseManagedMayhemItemSetUID(uid)
	return ok
}

// clearDeepLegendsItemSets 仅清除能确认为 Deep Legends 写入的出装方案（磁盘推荐目录 + LCU 账号方案），
// 并同步清理海斗归属清单与进程内去重记录；玩家自建和其他软件方案一律保留。
func (a *app) clearDeepLegendsItemSets(ctx context.Context, client *LCUClient, current Summoner) (clearItemSetsResult, error) {
	if client == nil {
		return clearItemSetsResult{}, &mayhemClientUnavailableError{err: errors.New("未连接英雄联盟客户端")}
	}
	if current.SummonerID <= 0 {
		return clearItemSetsResult{}, &mayhemClientUnavailableError{err: errors.New("客户端尚未登录账号，无法清空出装方案")}
	}

	// 锁外定位游戏安装目录（纯只读，不创建目录）。
	location, err := locateMayhemGameSettingsReadOnly(ctx, client)
	if err != nil {
		return clearItemSetsResult{}, err
	}

	guard := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		latestClient, latestCurrent, latestErr := a.gameplayClient()
		if latestErr != nil || latestClient != client {
			return &mayhemClientUnavailableError{err: errors.New("英雄联盟客户端连接已断开或发生变化")}
		}
		if latestCurrent.SummonerID != current.SummonerID || (current.AccountID > 0 && latestCurrent.AccountID > 0 && current.AccountID != latestCurrent.AccountID) {
			return &mayhemClientUnavailableError{err: errors.New("客户端登录账号已变化，已停止清空出装方案")}
		}
		return nil
	}

	a.itemSetMu.Lock()
	defer a.itemSetMu.Unlock()

	if err := guard(); err != nil {
		return clearItemSetsResult{}, err
	}

	resolvedRoot, resolvedGame, err := validateMayhemInstallLocationReadOnly(location)
	if err != nil {
		return clearItemSetsResult{}, &mayhemClientUnavailableError{err: err}
	}

	var result clearItemSetsResult
	diskRemoved, failedGlobalFiles, globalRecDir, diskErr := clearDeepLegendsRecommendedDiskFiles(ctx, location, resolvedRoot, resolvedGame, guard)
	result.DiskRemoved = diskRemoved

	// 无论磁盘是否部分失败，先同步归属清单，移除已删除、已不存在及非本应用受管条目，避免局末清扫再报错。
	expectedGlobalRecDir := globalRecDir
	if expectedGlobalRecDir == "" {
		expectedGlobalRecDir = filepath.Join(resolvedGame, "Config", "Global", "Recommended")
	}
	manifestCleared, manifestErr := a.syncMayhemManifestAfterClearLocked(expectedGlobalRecDir, failedGlobalFiles)
	result.ManifestCleared = manifestCleared
	a.clearMayhemAutoWrittenRecords(failedGlobalFiles)

	if diskErr != nil {
		result.Removed = result.DiskRemoved
		return result, diskErr
	}
	if manifestErr != nil {
		result.Removed = result.DiskRemoved
		return result, manifestErr
	}

	lcuRemoved, lcuErr := clearDeepLegendsLCUItemSets(ctx, client, current, guard)
	result.LCURemoved = lcuRemoved
	result.Removed = result.DiskRemoved + result.LCURemoved
	if lcuErr != nil {
		return result, lcuErr
	}
	return result, nil
}

// clearDeepLegendsRecommendedDiskFiles 只读枚举并删除 Config/Global/Recommended 与 Config/Champions/*/Recommended 中
// 确认为 Deep Legends 写入的方案文件，绝不创建不存在的目录，也不跟随符号链接。
func clearDeepLegendsRecommendedDiskFiles(
	ctx context.Context,
	location settingsLocation,
	resolvedRoot, resolvedGame string,
	guard func() error,
) (removed int, failedGlobalFiles map[string]bool, globalRecDir string, firstErr error) {
	failedGlobalFiles = map[string]bool{}
	configDir, _, err := verifyLocalDirComponent(resolvedGame, "Config", resolvedRoot)
	if errors.Is(err, os.ErrNotExist) {
		return 0, failedGlobalFiles, "", nil
	}
	if err != nil {
		return 0, failedGlobalFiles, "", err
	}

	type targetDir struct {
		path      string
		info      os.FileInfo
		isGlobal  bool
		champName string
	}
	var targets []targetDir

	// 1. Config/Global/Recommended（若存在）
	if globalDir, _, err := verifyLocalDirComponent(configDir, "Global", resolvedRoot); err == nil {
		if recDir, recInfo, err := verifyLocalDirComponent(globalDir, "Recommended", resolvedRoot); err == nil {
			globalRecDir = recDir
			targets = append(targets, targetDir{path: recDir, info: recInfo, isGlobal: true})
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, failedGlobalFiles, "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, failedGlobalFiles, "", err
	}

	// 2. Config/Champions/<champion>/Recommended（若存在）
	if championsDir, _, err := verifyLocalDirComponent(configDir, "Champions", resolvedRoot); err == nil {
		champEntries, err := boundedRecommendationEntries(championsDir, 256)
		if err != nil {
			return 0, failedGlobalFiles, globalRecDir, err
		}
		for _, entry := range champEntries {
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			champDir, _, err := verifyLocalDirComponent(championsDir, entry.Name(), resolvedRoot)
			if err != nil {
				continue
			}
			recDir, recInfo, err := verifyLocalDirComponent(champDir, "Recommended", resolvedRoot)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			targets = append(targets, targetDir{path: recDir, info: recInfo, champName: entry.Name()})
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, failedGlobalFiles, globalRecDir, err
	}

	totalScanned := 0
	for _, target := range targets {
		verifyDirChain := func() error {
			latestRoot, latestGame, err := validateMayhemInstallLocationReadOnly(location)
			if err != nil || !sameResolvedPath(latestRoot, resolvedRoot) || !sameResolvedPath(latestGame, resolvedGame) {
				return errors.New("游戏安装目录已变化")
			}
			cfg, _, err := verifyLocalDirComponent(latestGame, "Config", latestRoot)
			if err != nil {
				return errors.New("推荐目录结构已变化")
			}
			var latestRec string
			var latestStat os.FileInfo
			if target.isGlobal {
				g, _, err := verifyLocalDirComponent(cfg, "Global", latestRoot)
				if err != nil {
					return errors.New("推荐目录结构已变化")
				}
				latestRec, latestStat, err = verifyLocalDirComponent(g, "Recommended", latestRoot)
				if err != nil {
					return errors.New("推荐目录结构已变化")
				}
			} else {
				chRoot, _, err := verifyLocalDirComponent(cfg, "Champions", latestRoot)
				if err != nil {
					return errors.New("推荐目录结构已变化")
				}
				chDir, _, err := verifyLocalDirComponent(chRoot, target.champName, latestRoot)
				if err != nil {
					return errors.New("推荐目录结构已变化")
				}
				latestRec, latestStat, err = verifyLocalDirComponent(chDir, "Recommended", latestRoot)
				if err != nil {
					return errors.New("推荐目录结构已变化")
				}
			}
			if !sameResolvedPath(latestRec, target.path) || !os.SameFile(target.info, latestStat) {
				return errors.New("推荐目录身份已变化")
			}
			return nil
		}

		root, err := os.OpenRoot(target.path)
		if err != nil {
			if firstErr == nil {
				firstErr = errors.New("推荐目录不可安全打开")
			}
			continue
		}
		dirRemoved, dirErr := func() (int, error) {
			defer root.Close()
			dotStat, err := root.Stat(".")
			if err != nil || !dotStat.IsDir() || !os.SameFile(target.info, dotStat) {
				return 0, errors.New("推荐目录在打开期间发生变化")
			}
			handle := &mayhemDirHandle{
				location:    location,
				allowedRoot: resolvedRoot,
				dir:         target.path,
				dirInfo:     dotStat,
				root:        root,
			}
			entries, err := readBoundedRootEntries(handle, 256)
			if err != nil {
				return 0, err
			}
			localRemoved := 0
			var localErr error
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return localRemoved, err
				}
				if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
					continue
				}
				name := entry.Name()
				isJSON := strings.EqualFold(filepath.Ext(name), ".json")
				isV2Backup := target.isGlobal && strings.EqualFold(name, recommendedItemSetUID+".json.bak")
				if !isJSON && !isV2Backup {
					continue
				}
				totalScanned++
				if totalScanned > 1024 {
					return localRemoved, errors.New("推荐目录文件过多，已停止清理")
				}
				data, info, exists, unsafe, err := readRegularFileInRoot(handle, name)
				if err != nil {
					if localErr == nil {
						localErr = err
					}
					if target.isGlobal {
						failedGlobalFiles[name] = true
					}
					continue
				}
				if !exists || unsafe {
					continue
				}
				var meta struct {
					UID string `json:"uid"`
				}
				if json.Unmarshal(data, &meta) != nil {
					continue
				}
				if isV2Backup {
					if meta.UID != recommendedItemSetUID {
						continue
					}
				} else if !isDeepLegendsItemSetUID(meta.UID) {
					continue
				}

				if guard != nil {
					if err := guard(); err != nil {
						return localRemoved, err
					}
				}
				if err := verifyDirChain(); err != nil {
					return localRemoved, err
				}
				// 删除前再次核对文件身份与字节内容，防止并发替换误删玩家新建文件。
				latestData, latestInfo, latestExists, latestUnsafe, err := readRegularFileInRoot(handle, name)
				if err != nil {
					if localErr == nil {
						localErr = err
					}
					if target.isGlobal {
						failedGlobalFiles[name] = true
					}
					continue
				}
				if !latestExists {
					continue
				}
				if latestUnsafe || !os.SameFile(info, latestInfo) || !bytes.Equal(data, latestData) {
					continue
				}
				if err := clearItemSetRemoveFile(root, name); err != nil && !errors.Is(err, os.ErrNotExist) {
					if localErr == nil {
						localErr = errors.New("部分出装方案文件删除失败，请检查文件占用或目录权限")
					}
					if target.isGlobal {
						failedGlobalFiles[name] = true
					}
					continue
				}
				if isJSON {
					localRemoved++
				}
			}
			return localRemoved, localErr
		}()
		removed += dirRemoved
		if dirErr != nil && firstErr == nil {
			firstErr = dirErr
		}
	}
	return removed, failedGlobalFiles, globalRecDir, firstErr
}

// syncMayhemManifestAfterClearLocked 同步清理归属清单中属于当前推荐目录的条目（删除失败的文件保留以便后续追踪）。
func (a *app) syncMayhemManifestAfterClearLocked(globalRecDir string, failedGlobalFiles map[string]bool) (int, error) {
	manifest := a.loadMayhemManifestLocked()
	if len(manifest.Entries) == 0 {
		return 0, nil
	}
	cleared := 0
	for _, entry := range manifest.Entries {
		if globalRecDir != "" && !sameResolvedPath(entry.Dir, globalRecDir) {
			continue
		}
		if failedGlobalFiles[entry.Name] {
			continue
		}
		if manifest.remove(entry.Dir, entry.Name) {
			cleared++
		}
	}
	if cleared == 0 {
		return 0, nil
	}
	if err := a.saveMayhemManifestLocked(manifest); err != nil {
		a.recordDiagnostic(map[string]any{"event": "mayhem_item_sets_manifest_save_failed", "stage": "manual_clear", "reason": safeDiagnosticReason(err)})
		return cleared, errors.New("出装方案归属清单同步失败")
	}
	return cleared, nil
}

// clearMayhemAutoWrittenRecords 清空进程内本局已写入缓存，避免清空后同局再次点击写入被旧缓存误跳过。
func (a *app) clearMayhemAutoWrittenRecords(failedGlobalFiles map[string]bool) {
	if len(failedGlobalFiles) > 0 {
		return
	}
	state := a.existingMayhemAutoState()
	if state == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	for _, rec := range state.games {
		rec.appliedChamps = map[int]bool{}
		rec.appliedKinds = map[int]map[string]bool{}
		rec.writtenChamps = map[int]bool{}
		rec.writtenTitles = map[int]map[string]string{}
		rec.writtenPatch = ""
	}
	state.activeSeq++
}

// clearDeepLegendsLCUItemSets 清理当前账号 LCU 装备方案集合中确认为 Deep Legends 写入的条目，
// 保留玩家自建和其他软件写入的全部条目，写前做乐观并发校验，写后回读核对。
func clearDeepLegendsLCUItemSets(ctx context.Context, client *LCUClient, current Summoner, guard func() error) (int, error) {
	if current.SummonerID <= 0 {
		return 0, nil
	}
	endpoint := fmt.Sprintf("/lol-item-sets/v1/item-sets/%d/sets", current.SummonerID)
	var document lcuItemSetDocument
	if err := client.RequestJSON(ctx, http.MethodGet, endpoint, nil, &document); err != nil {
		var httpErr *LCUHTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			return 0, nil
		}
		return 0, err
	}
	if current.AccountID > 0 {
		if rawAccountID, present := document["accountId"]; present {
			var accountID int64
			if json.Unmarshal(rawAccountID, &accountID) != nil || (accountID > 0 && accountID != current.AccountID) {
				return 0, errors.New("装备方案账号已变化")
			}
		}
	}
	rawSets, ok := document["itemSets"]
	if !ok {
		return 0, nil
	}
	var sets []json.RawMessage
	if json.Unmarshal(rawSets, &sets) != nil {
		return 0, errors.New("装备方案结构无法确认")
	}
	kept := make([]json.RawMessage, 0, len(sets))
	removed := 0
	for _, raw := range sets {
		var meta struct {
			UID string `json:"uid"`
		}
		if json.Unmarshal(raw, &meta) != nil || strings.TrimSpace(string(raw)) == "null" {
			return 0, errors.New("装备方案包含无法确认的条目")
		}
		if isDeepLegendsItemSetUID(meta.UID) {
			removed++
			continue
		}
		kept = append(kept, raw)
	}
	if removed == 0 {
		return 0, nil
	}

	var latest lcuItemSetDocument
	if err := client.RequestJSON(ctx, http.MethodGet, endpoint, nil, &latest); err != nil {
		return 0, err
	}
	if !sameItemSetDocument(document, latest) {
		return 0, errors.New("装备方案已变化，已保留现有方案")
	}
	encodedKept, err := json.Marshal(kept)
	if err != nil {
		return 0, err
	}
	document["itemSets"] = encodedKept
	if guard != nil {
		if err := guard(); err != nil {
			return 0, err
		}
	}
	if err := client.RequestJSON(ctx, http.MethodPut, endpoint, document, nil); err != nil {
		return 0, err
	}
	var verified lcuItemSetDocument
	if err := client.RequestJSON(ctx, http.MethodGet, endpoint, nil, &verified); err != nil {
		return 0, err
	}
	if current.AccountID > 0 {
		if rawAccountID, present := verified["accountId"]; present {
			var verifiedAccountID int64
			if json.Unmarshal(rawAccountID, &verifiedAccountID) != nil || (verifiedAccountID > 0 && verifiedAccountID != current.AccountID) {
				return 0, errors.New("出装方案清理后账号已变化")
			}
		}
	}
	var remaining []json.RawMessage
	if json.Unmarshal(verified["itemSets"], &remaining) != nil || len(remaining) != len(kept) {
		return 0, errors.New("出装方案清理结果未确认")
	}
	for index := range kept {
		var want, got any
		if json.Unmarshal(kept[index], &want) != nil || json.Unmarshal(remaining[index], &got) != nil || !reflect.DeepEqual(want, got) {
			return 0, errors.New("出装方案清理后集合发生变化")
		}
	}
	return removed, nil
}
