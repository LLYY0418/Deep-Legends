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
	"runtime"
	"strings"
)

// clearableLegacyItemSetPattern 覆盖历史 v1 版本通过 LCU 或本地推荐目录写入的所有位置标识，
// 包含 normalizeGameplayItemSetPosition 生成的 other 及迁移规则中的 none/all。
var clearableLegacyItemSetPattern = regexp.MustCompile(`^deep-legends-v1-[1-9][0-9]*-(top|jungle|middle|bottom|utility|other|none|all)$`)

var (
	clearItemSetWindowsPathPattern = regexp.MustCompile(`(?i)(?:[a-z]:\\|\\\\)[^\s"'<>|]+`)
	clearItemSetPOSIXPathPattern   = regexp.MustCompile(`(^|[\s:("'])(/[^/\s"'<>|:]+(?:/[^/\s"'<>|:]+)+)`)
)

// clearItemSetRemoveFile 允许单测注入删除失败故障，默认直接通过 os.Root 安全删除。
var clearItemSetRemoveFile = func(root *os.Root, name string) error {
	return root.Remove(name)
}

// clearGlobalDirState 表示 Config/Global/Recommended 目录的本次扫描完成状态。
type clearGlobalDirState int

const (
	// clearGlobalDirIncomplete 表示目录校验、打开、列目录或扫描中途失败/中止，不能按差集清空归属清单。
	clearGlobalDirIncomplete clearGlobalDirState = iota
	// clearGlobalDirMissing 表示目录确认不存在，可安全按差集清理指向该目录的过期清单条目。
	clearGlobalDirMissing
	// clearGlobalDirCompleted 表示目录已完整遍历且未中止，可按差集清理清单（失败项除外）。
	clearGlobalDirCompleted
)

// clearMayhemTarget 唯一标识一个海斗流派方案的 (英雄 ID, 流派类型)，用于精准清理进程内去重缓存。
type clearMayhemTarget struct {
	championID int
	kind       string
}

// clearDiskScanResult 汇总一次磁盘推荐目录清理的扫描状态、成功/失败条目与中止标记。
type clearDiskScanResult struct {
	removed             int
	globalRecDir        string
	globalState         clearGlobalDirState
	failedGlobalFiles   map[string]bool
	removedGlobalFiles  map[string]bool
	removedGlobalMayhem map[clearMayhemTarget]bool
	failedGlobalMayhem  map[clearMayhemTarget]bool
	aborted             bool
	err                 error
}

// clearItemSetsWrappedError 向界面和脱敏日志提供中文错误文案，同时保留底层原因供 errors.Is/As 识别状态码与取消信号。
type clearItemSetsWrappedError struct {
	message string
	cause   error
}

func (e *clearItemSetsWrappedError) Error() string {
	return e.message
}

func (e *clearItemSetsWrappedError) Unwrap() error {
	return e.cause
}

// normalizeClearItemSetFileKey 按与 mayhemManifestKey 相同的平台规则归一化文件名键（Windows 忽略大小写）。
func normalizeClearItemSetFileKey(name string) string {
	return normalizeClearItemSetFileKeyForOS(name, runtime.GOOS)
}

func normalizeClearItemSetFileKeyForOS(name, goos string) string {
	if goos == "windows" {
		return strings.ToLower(name)
	}
	return name
}

func wrapClearAbortError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return &clearItemSetsWrappedError{message: "已取消清空出装方案", cause: err}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &clearItemSetsWrappedError{message: "清空出装方案超时，请重试", cause: err}
	}
	var clientUnavailable *mayhemClientUnavailableError
	if errors.As(err, &clientUnavailable) {
		return err
	}
	return err
}

func wrapClearDirError(err error, fallback string) error {
	if err == nil {
		return nil
	}
	var pathErr *os.PathError
	var linkErr *os.LinkError
	var syscallErr *os.SyscallError
	if errors.As(err, &pathErr) || errors.As(err, &linkErr) || errors.As(err, &syscallErr) {
		return errors.New(fallback)
	}
	if strings.Contains(err.Error(), "推荐目录") {
		return err
	}
	return errors.New(fallback)
}

func wrapClearEntriesError(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "推荐目录文件过多") {
		return errors.New("推荐目录文件过多，已停止清理")
	}
	return errors.New("推荐目录读取失败，请检查目录权限")
}

func wrapClearLCUError(err error, fallback string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return wrapClearAbortError(err)
	}
	var clientUnavailable *mayhemClientUnavailableError
	if errors.As(err, &clientUnavailable) {
		return err
	}
	return &clearItemSetsWrappedError{message: fallback, cause: err}
}

// safeClearItemSetDiagnosticReason 返回用于诊断日志的脱敏失败原因，剥离可能出现的本地文件路径与用户名等敏感信息。
func safeClearItemSetDiagnosticReason(err error) string {
	if err == nil {
		return ""
	}
	reason := safeDiagnosticReason(err)
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && pathErr.Path != "" {
		for _, rawPath := range []string{pathErr.Path, filepath.ToSlash(pathErr.Path), filepath.FromSlash(pathErr.Path)} {
			if rawPath != "" {
				reason = strings.ReplaceAll(reason, rawPath, "[本地路径已隐藏]")
			}
		}
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		for _, candidate := range []string{linkErr.Old, linkErr.New} {
			if candidate == "" {
				continue
			}
			for _, rawPath := range []string{candidate, filepath.ToSlash(candidate), filepath.FromSlash(candidate)} {
				if rawPath != "" {
					reason = strings.ReplaceAll(reason, rawPath, "[本地路径已隐藏]")
				}
			}
		}
	}
	reason = clearItemSetWindowsPathPattern.ReplaceAllString(reason, "[本地路径已隐藏]")
	reason = clearItemSetPOSIXPathPattern.ReplaceAllString(reason, "${1}[本地路径已隐藏]")
	return reason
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
//
// 口径说明（D4）：手动「清空出装方案」是用户主动确认的清理操作，只要方案 JSON 内 UID 精确匹配 Deep Legends 专属格式，
// 即使在 R326 归属清单中登记过且内容已被玩家手改（SHA-256 变化、UID 未变），仍照样删除；
// 这与 R326 局末自动清扫保护玩家手改方案的口径不同，本逻辑不会修改局末自动清扫行为。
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
			return wrapClearAbortError(err)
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
	diskRes := clearDeepLegendsRecommendedDiskFiles(ctx, location, resolvedRoot, resolvedGame, guard)
	result.DiskRemoved = diskRes.removed

	// 仅在 Global/Recommended 确认不存在（missing）或完整扫完（completed）时按差集清理归属清单；
	// 扫描未完成/中止（incomplete）时只移除本次确已删除成功的条目，避免破坏未扫描文件的归属追踪与内存缓存。
	expectedGlobalRecDir := diskRes.globalRecDir
	if expectedGlobalRecDir == "" {
		expectedGlobalRecDir = filepath.Join(resolvedGame, "Config", "Global", "Recommended")
	}
	manifestCleared, manifestClearedTargets, manifestErr := a.syncMayhemManifestAfterClearLocked(
		expectedGlobalRecDir,
		diskRes.globalState,
		diskRes.removedGlobalFiles,
		diskRes.failedGlobalFiles,
	)
	result.ManifestCleared = manifestCleared
	a.clearMayhemAutoWrittenRecords(
		diskRes.globalState,
		diskRes.failedGlobalFiles,
		diskRes.removedGlobalMayhem,
		manifestClearedTargets,
		diskRes.failedGlobalMayhem,
	)

	// 中止级错误（ctx 取消、客户端断连/切号、目录校验/OpenRoot/超限/目录链变化）立即停止，不再执行 LCU 清理。
	if diskRes.aborted {
		result.Removed = result.DiskRemoved
		if diskRes.err != nil {
			return result, diskRes.err
		}
		return result, errors.New("出装方案清理已中止")
	}

	// 可恢复的单文件读/删错误不阻断 LCU 清理，继续清理 LCU 后再汇总统计并上报首个错误。
	lcuRemoved, lcuErr := clearDeepLegendsLCUItemSets(ctx, client, current, guard)
	result.LCURemoved = lcuRemoved
	result.Removed = result.DiskRemoved + result.LCURemoved
	if diskRes.err != nil {
		return result, diskRes.err
	}
	if manifestErr != nil {
		return result, manifestErr
	}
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
) clearDiskScanResult {
	res := clearDiskScanResult{
		globalState:         clearGlobalDirIncomplete,
		failedGlobalFiles:   map[string]bool{},
		removedGlobalFiles:  map[string]bool{},
		removedGlobalMayhem: map[clearMayhemTarget]bool{},
		failedGlobalMayhem:  map[clearMayhemTarget]bool{},
	}

	if err := ctx.Err(); err != nil {
		res.aborted = true
		res.err = wrapClearAbortError(err)
		return res
	}
	if guard != nil {
		if err := guard(); err != nil {
			res.aborted = true
			res.err = wrapClearAbortError(err)
			return res
		}
	}

	configDir, _, err := verifyLocalDirComponent(resolvedGame, "Config", resolvedRoot)
	if errors.Is(err, os.ErrNotExist) {
		res.globalState = clearGlobalDirMissing
		return res
	}
	if err != nil {
		res.aborted = true
		res.err = wrapClearDirError(err, "推荐目录不可访问，请检查目录权限")
		return res
	}

	type targetDir struct {
		path      string
		info      os.FileInfo
		isGlobal  bool
		champName string
	}
	var targets []targetDir
	globalMissing := false

	// 1. Config/Global/Recommended（若存在）
	if globalDir, _, err := verifyLocalDirComponent(configDir, "Global", resolvedRoot); err == nil {
		if recDir, recInfo, err := verifyLocalDirComponent(globalDir, "Recommended", resolvedRoot); err == nil {
			res.globalRecDir = recDir
			targets = append(targets, targetDir{path: recDir, info: recInfo, isGlobal: true})
		} else if errors.Is(err, os.ErrNotExist) {
			globalMissing = true
		} else {
			res.aborted = true
			res.err = wrapClearDirError(err, "推荐目录不可访问，请检查目录权限")
			return res
		}
	} else if errors.Is(err, os.ErrNotExist) {
		globalMissing = true
	} else {
		res.aborted = true
		res.err = wrapClearDirError(err, "推荐目录不可访问，请检查目录权限")
		return res
	}

	// 2. Config/Champions/<champion>/Recommended（若存在）
	if championsDir, _, err := verifyLocalDirComponent(configDir, "Champions", resolvedRoot); err == nil {
		champEntries, err := boundedRecommendationEntries(championsDir, 256)
		if err != nil {
			res.aborted = true
			res.err = wrapClearEntriesError(err)
			return res
		}
		for _, entry := range champEntries {
			if err := ctx.Err(); err != nil {
				res.aborted = true
				res.err = wrapClearAbortError(err)
				return res
			}
			if guard != nil {
				if err := guard(); err != nil {
					res.aborted = true
					res.err = wrapClearAbortError(err)
					return res
				}
			}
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
				if res.err == nil {
					res.err = wrapClearDirError(err, "推荐目录不可访问，请检查目录权限")
				}
				continue
			}
			targets = append(targets, targetDir{path: recDir, info: recInfo, champName: entry.Name()})
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		res.aborted = true
		res.err = wrapClearDirError(err, "推荐目录不可访问，请检查目录权限")
		return res
	}

	totalScanned := 0
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			res.aborted = true
			if res.err == nil {
				res.err = wrapClearAbortError(err)
			}
			break
		}
		if guard != nil {
			if err := guard(); err != nil {
				res.aborted = true
				if res.err == nil {
					res.err = wrapClearAbortError(err)
				}
				break
			}
		}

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
			res.aborted = true
			if res.err == nil {
				res.err = errors.New("推荐目录不可安全打开")
			}
			break
		}
		dirRemoved, dirCompleted, dirAborted, dirErr := func() (int, bool, bool, error) {
			defer root.Close()
			dotStat, err := root.Stat(".")
			if err != nil || !dotStat.IsDir() || !os.SameFile(target.info, dotStat) {
				return 0, false, true, errors.New("推荐目录在打开期间发生变化")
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
				return 0, false, true, wrapClearEntriesError(err)
			}
			localRemoved := 0
			var localErr error
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return localRemoved, false, true, wrapClearAbortError(err)
				}
				if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
					continue
				}
				name := entry.Name()
				normName := normalizeClearItemSetFileKey(name)
				isJSON := strings.EqualFold(filepath.Ext(name), ".json")
				isV2Backup := target.isGlobal && strings.EqualFold(name, recommendedItemSetUID+".json.bak")
				if !isJSON && !isV2Backup {
					continue
				}
				totalScanned++
				if totalScanned > 1024 {
					return localRemoved, false, true, errors.New("推荐目录文件过多，已停止清理")
				}
				data, info, exists, unsafe, err := readRegularFileInRoot(handle, name)
				if err != nil {
					// 单文件不可读视为可恢复错误：统一返回中文提示（绝不透传 os.PathError），不中止扫描也不阻断 LCU 清理。
					if localErr == nil {
						localErr = errors.New("部分出装方案文件读取失败，请检查文件占用或目录权限")
					}
					if target.isGlobal {
						res.failedGlobalFiles[normName] = true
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
				// 手动「清空出装方案」按精确 UID 判定归属（D4）：即使清单内海斗方案被玩家手改过内容（SHA 变、UID 未变），
				// 仍照样删除；若玩家已改掉 UID，则跳过并保留。
				if isV2Backup {
					if meta.UID != recommendedItemSetUID {
						continue
					}
				} else if !isDeepLegendsItemSetUID(meta.UID) {
					continue
				}
				mayhemChampID, mayhemKind, isMayhemUID := parseManagedMayhemItemSetUID(meta.UID)

				if guard != nil {
					if err := guard(); err != nil {
						return localRemoved, false, true, wrapClearAbortError(err)
					}
				}
				if err := verifyDirChain(); err != nil {
					return localRemoved, false, true, err
				}
				// 删除前再次核对文件身份与字节内容，防止并发替换误删玩家新建文件。
				latestData, latestInfo, latestExists, latestUnsafe, err := readRegularFileInRoot(handle, name)
				if err != nil {
					if localErr == nil {
						localErr = errors.New("部分出装方案文件读取失败，请检查文件占用或目录权限")
					}
					if target.isGlobal {
						res.failedGlobalFiles[normName] = true
						if isMayhemUID {
							res.failedGlobalMayhem[clearMayhemTarget{championID: mayhemChampID, kind: mayhemKind}] = true
						}
					}
					continue
				}
				if !latestExists {
					if target.isGlobal {
						res.removedGlobalFiles[normName] = true
						if isMayhemUID {
							res.removedGlobalMayhem[clearMayhemTarget{championID: mayhemChampID, kind: mayhemKind}] = true
						}
					}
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
						res.failedGlobalFiles[normName] = true
						if isMayhemUID {
							res.failedGlobalMayhem[clearMayhemTarget{championID: mayhemChampID, kind: mayhemKind}] = true
						}
					}
					continue
				}
				if target.isGlobal {
					res.removedGlobalFiles[normName] = true
					if isMayhemUID {
						res.removedGlobalMayhem[clearMayhemTarget{championID: mayhemChampID, kind: mayhemKind}] = true
					}
				}
				if isJSON {
					localRemoved++
				}
			}
			return localRemoved, true, false, localErr
		}()
		res.removed += dirRemoved
		if target.isGlobal && dirCompleted {
			res.globalState = clearGlobalDirCompleted
		}
		if dirErr != nil && res.err == nil {
			res.err = dirErr
		}
		if dirAborted {
			res.aborted = true
			break
		}
	}

	if globalMissing && !res.aborted {
		res.globalState = clearGlobalDirMissing
	}
	return res
}

// syncMayhemManifestAfterClearLocked 同步归属清单中属于当前推荐目录的条目，并返回清理条数及被移除条目对应的海斗 (championID, kind)：
//   - globalState 为 missing 或 completed 时：按差集清理当前目录条目，仅保留 failedGlobalFiles 中的失败项；
//   - globalState 为 incomplete 时（扫描未完成或中止）：绝不清空未扫描条目，只移除 removedGlobalFiles 中本次确已删除成功的条目。
func (a *app) syncMayhemManifestAfterClearLocked(
	globalRecDir string,
	globalState clearGlobalDirState,
	removedGlobalFiles map[string]bool,
	failedGlobalFiles map[string]bool,
) (int, map[clearMayhemTarget]bool, error) {
	return a.syncMayhemManifestAfterClearForOSLocked(globalRecDir, globalState, removedGlobalFiles, failedGlobalFiles, runtime.GOOS)
}

func (a *app) syncMayhemManifestAfterClearForOSLocked(
	globalRecDir string,
	globalState clearGlobalDirState,
	removedGlobalFiles map[string]bool,
	failedGlobalFiles map[string]bool,
	goos string,
) (int, map[clearMayhemTarget]bool, error) {
	if globalState == clearGlobalDirIncomplete && len(removedGlobalFiles) == 0 {
		return 0, nil, nil
	}
	manifest := a.loadMayhemManifestLocked()
	if len(manifest.Entries) == 0 {
		return 0, nil, nil
	}
	cleared := 0
	clearedTargets := map[clearMayhemTarget]bool{}
	for _, entry := range manifest.Entries {
		if globalRecDir != "" && !sameResolvedPath(entry.Dir, globalRecDir) {
			continue
		}
		normName := normalizeClearItemSetFileKeyForOS(entry.Name, goos)
		if failedGlobalFiles[normName] {
			continue
		}
		if globalState == clearGlobalDirIncomplete && !removedGlobalFiles[normName] {
			continue
		}
		if manifest.remove(entry.Dir, entry.Name) {
			cleared++
			champID, kind := entry.ChampionID, entry.Kind
			if champID <= 0 || kind == "" {
				if parsedChamp, parsedKind, ok := parseManagedMayhemItemSetUID(entry.UID); ok {
					champID, kind = parsedChamp, parsedKind
				}
			}
			if champID > 0 && kind != "" {
				clearedTargets[clearMayhemTarget{championID: champID, kind: kind}] = true
			}
		}
	}
	if cleared == 0 {
		return 0, nil, nil
	}
	if err := a.saveMayhemManifestLocked(manifest); err != nil {
		a.recordDiagnostic(map[string]any{"event": "mayhem_item_sets_manifest_save_failed", "stage": "manual_clear", "reason": safeClearItemSetDiagnosticReason(err)})
		return cleared, clearedTargets, errors.New("出装方案归属清单同步失败")
	}
	return cleared, clearedTargets, nil
}

// clearMayhemAutoWrittenRecords 按本次磁盘清理结果同步进程内本局已写入缓存：
//   - 当 Global/Recommended 确认不存在或完整扫完且无任何失败文件时，整表清空已写缓存；
//   - 其余情况（扫描中止或存在单文件失败）按 (championID, kind) 精准清除已删/已同步移出清单的条目，
//     保留未扫描或失败条目的缓存，同时避免单文件失败导致已删条目的缓存漏清。
func (a *app) clearMayhemAutoWrittenRecords(
	globalState clearGlobalDirState,
	failedGlobalFiles map[string]bool,
	removedGlobalMayhem map[clearMayhemTarget]bool,
	manifestClearedTargets map[clearMayhemTarget]bool,
	failedGlobalMayhem map[clearMayhemTarget]bool,
) {
	state := a.existingMayhemAutoState()
	if state == nil {
		return
	}
	fullClear := (globalState == clearGlobalDirMissing || globalState == clearGlobalDirCompleted) && len(failedGlobalFiles) == 0
	if fullClear {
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
		return
	}

	targets := map[clearMayhemTarget]bool{}
	for target := range removedGlobalMayhem {
		if target.championID > 0 && target.kind != "" && !failedGlobalMayhem[target] {
			targets[target] = true
		}
	}
	for target := range manifestClearedTargets {
		if target.championID > 0 && target.kind != "" && !failedGlobalMayhem[target] {
			targets[target] = true
		}
	}
	if len(targets) == 0 {
		return
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	changed := false
	for _, rec := range state.games {
		if rec == nil {
			continue
		}
		for target := range targets {
			if rec.appliedChamps[target.championID] {
				delete(rec.appliedChamps, target.championID)
				changed = true
			}
			if kinds := rec.appliedKinds[target.championID]; kinds != nil {
				if _, exists := kinds[target.kind]; exists {
					delete(kinds, target.kind)
					changed = true
				}
				if len(kinds) == 0 {
					delete(rec.appliedKinds, target.championID)
				}
			}
			if titles := rec.writtenTitles[target.championID]; titles != nil {
				if _, exists := titles[target.kind]; exists {
					delete(titles, target.kind)
					changed = true
				}
				if len(titles) == 0 {
					delete(rec.writtenTitles, target.championID)
				}
			}
			if len(rec.appliedKinds[target.championID]) == 0 && len(rec.writtenTitles[target.championID]) == 0 && rec.writtenChamps[target.championID] {
				delete(rec.writtenChamps, target.championID)
				changed = true
			}
		}
		if len(rec.writtenTitles) == 0 && len(rec.writtenChamps) == 0 && rec.writtenPatch != "" {
			rec.writtenPatch = ""
			changed = true
		}
	}
	if changed {
		state.activeSeq++
	}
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
		return 0, wrapClearLCUError(err, "客户端出装方案读取失败，请重试")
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
		return 0, wrapClearLCUError(err, "客户端出装方案读取失败，请重试")
	}
	if !sameItemSetDocument(document, latest) {
		return 0, errors.New("装备方案已变化，已保留现有方案")
	}
	encodedKept, err := json.Marshal(kept)
	if err != nil {
		return 0, errors.New("客户端出装方案序列化失败")
	}
	document["itemSets"] = encodedKept
	if guard != nil {
		if err := guard(); err != nil {
			return 0, wrapClearAbortError(err)
		}
	}
	if err := client.RequestJSON(ctx, http.MethodPut, endpoint, document, nil); err != nil {
		return 0, wrapClearLCUError(err, "客户端出装方案写入失败，请重试")
	}
	var verified lcuItemSetDocument
	if err := client.RequestJSON(ctx, http.MethodGet, endpoint, nil, &verified); err != nil {
		return 0, wrapClearLCUError(err, "客户端出装方案清理结果确认失败，请重试")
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
		// 与 sameItemSetDocument 一致启用 UseNumber()，保留大整数精度，避免 float64 截断误差。
		wantDecoder := json.NewDecoder(bytes.NewReader(kept[index]))
		wantDecoder.UseNumber()
		gotDecoder := json.NewDecoder(bytes.NewReader(remaining[index]))
		gotDecoder.UseNumber()
		if wantDecoder.Decode(&want) != nil || gotDecoder.Decode(&got) != nil || !reflect.DeepEqual(want, got) {
			return 0, errors.New("出装方案清理后集合发生变化")
		}
	}
	return removed, nil
}
