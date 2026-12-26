package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// R325 W3 T10：主后端与识别子进程间的 UTF-8 JSONL 协议结构体与编解码器。
// 严格对齐 W3-contracts.md（M2 init_catalog）与 T7-W3-recon.md §3.1。

const (
	// MayhemRecognizerMaxLineBytes 规定 JSONL 单行最大长度（256 KiB）。
	MayhemRecognizerMaxLineBytes = 256 * 1024

	// mayhemInitCatalogSoftLimit 打包 init_catalog 分片时的安全字节上限。
	mayhemInitCatalogSoftLimit = 200 * 1024
)

// 命令类型常量（stdin：主后端 -> 识别子进程）。
const (
	MayhemCmdInitCatalog = "init_catalog"
	MayhemCmdStart       = "start"
	MayhemCmdGameTick    = "game_tick"
	MayhemCmdSettings    = "settings"
	MayhemCmdStop        = "stop"
)

// 输出消息类型常量（stdout：识别子进程 -> 主后端）。
const (
	MayhemMsgReady      = "ready"
	MayhemMsgState      = "state"
	MayhemMsgDiag       = "diag"
	MayhemMsgMetrics    = "metrics"
	MayhemMsgTitleCache = "title_cache"
)

// 槽位识别状态与方法常量。
const (
	MayhemSlotStatusReady   = "ready"
	MayhemSlotStatusLoading = "loading"
	MayhemSlotStatusUnknown = "unknown"

	MayhemMethodIcon    = "icon"
	MayhemMethodCache   = "cache"
	MayhemMethodOCR     = "ocr"
	MayhemMethodNone    = "none"
	MayhemMethodUnknown = "unknown"

	MayhemTriggerAppear    = "appear"
	MayhemTriggerReroll    = "reroll"
	MayhemTriggerUpdate    = "update"
	MayhemTriggerDisappear = "disappear"

	MayhemRaritySilver    = "silver"
	MayhemRarityGold      = "gold"
	MayhemRarityPrismatic = "prismatic"
	MayhemRarityUnknown   = "unknown"

	// 选卡页面类型常量：用于区分真实海克斯选卡页与属性锻造器页（脱敏写入协议与诊断日志）。
	MayhemPageAugment = "augment"
	MayhemPageForge   = "forge"
)

var (
	// ErrMayhemRecognizerLineTooLong 单行 JSONL 超过 256 KiB 限制。
	ErrMayhemRecognizerLineTooLong = errors.New("mayhem recognizer jsonl line exceeds 256 KiB")
	// ErrMayhemRecognizerInvalidMessage 消息结构非法或缺少必需字段。
	ErrMayhemRecognizerInvalidMessage = errors.New("mayhem recognizer invalid protocol message")
)

// MayhemRecognizerRect 表示屏幕或游戏客户区物理像素矩形。
type MayhemRecognizerRect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// MayhemRecognizerSettings 对应识别器消费的局内设置子集。
type MayhemRecognizerSettings struct {
	AugmentCards   bool `json:"augmentCards"`
	RecommendBadge bool `json:"recommendBadge"`
	StyleFitHint   bool `json:"styleFitHint"`
}

// MayhemCatalogEntry 为通过 init_catalog 下发的海克斯词典与图标特征条目。
// IconVec 为 16x16 灰度特征向量（256 字节），经 JSON 自动 base64 编码，零临时文件落盘。
// IconKey 为规范化的图标资源键（可选），用于细化缺图混淆判定而非按整个稀有度粗暴禁用图标直锁。
type MayhemCatalogEntry struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Rarity  string `json:"rarity"`
	IconKey string `json:"iconKey,omitempty"`
	IconVec []byte `json:"iconVec,omitempty"`
}

// MayhemTitleCacheEntry 为标题指纹缓存条目（仅含 256-bit 标题指纹与海克斯 ID，不含像素或玩家标识）。
type MayhemTitleCacheEntry struct {
	Fingerprint string `json:"fp"`
	AspectQ     int    `json:"aspectQ"`
	AugmentID   int64  `json:"augmentId"`
	Rarity      string `json:"rarity,omitempty"`
}

// MayhemRecognizerCommand 为主后端发送到识别子进程 stdin 的单行命令。
// 遵循 W3 M2 约定：词典与标题指纹缓存统一经 init_catalog 内存管道下发，严禁通过临时文件或直写路径交互。
type MayhemRecognizerCommand struct {
	Cmd         string                    `json:"cmd"`
	Seq         int64                     `json:"seq,omitempty"`
	GameIDHash  string                    `json:"gameIdHash,omitempty"`
	ChampionID  int                       `json:"championId,omitempty"`
	Patch       string                    `json:"patch,omitempty"`
	OverlayEmit bool                      `json:"overlayEmit,omitempty"`
	Settings    *MayhemRecognizerSettings `json:"settings,omitempty"`
	GameTimeSec float64                   `json:"gameTimeSec,omitempty"`
	Level       int                       `json:"level,omitempty"`
	GameMode    string                    `json:"gameMode,omitempty"`
	Reason      string                    `json:"reason,omitempty"`
	Replace     bool                      `json:"replace,omitempty"`
	Catalog     []MayhemCatalogEntry      `json:"catalog,omitempty"`
	TitleCache  []MayhemTitleCacheEntry   `json:"titleCache,omitempty"`
}

// MayhemRecognizerReadyEvent 子进程启动就绪通知。
type MayhemRecognizerReadyEvent struct {
	Type           string `json:"type"`
	PID            int    `json:"pid"`
	CaptureEngine  string `json:"captureEngine"`
	OCRZhAvailable bool   `json:"ocrZhAvailable"`
	Templates      int    `json:"templates"`
}

// MayhemRecognizerSlotState 描述单张海克斯卡片槽位的实时识别状态。
type MayhemRecognizerSlotState struct {
	Slot           int     `json:"slot"`
	Status         string  `json:"status"`
	AugmentID      int64   `json:"augmentId"`
	Method         string  `json:"method"`
	Confidence     float64 `json:"confidence"`
	ElapsedMs      int64   `json:"elapsedMs"`
	TooltipBlocked bool    `json:"tooltipBlocked,omitempty"`
}

// MayhemRecognizerStateEvent 子进程输出的选卡面板状态事件（§3.1 state）。
type MayhemRecognizerStateEvent struct {
	Type            string                      `json:"type"`
	Seq             int64                       `json:"seq"`
	Visible         bool                        `json:"visible"`
	Trigger         string                      `json:"trigger"`
	Page            string                      `json:"page,omitempty"`
	ForceNativeHide bool                        `json:"forceNativeHide,omitempty"`
	Round           int                         `json:"round"`
	PlayerLevel     int                         `json:"playerLevel,omitempty"`
	Rarity          string                      `json:"rarity"`
	CardCount       int                         `json:"cardCount"`
	GameRect        MayhemRecognizerRect        `json:"gameRect"`
	DPIScale        float64                     `json:"dpiScale,omitempty"`
	Foreground      *bool                       `json:"foreground,omitempty"`
	Slots           []MayhemRecognizerSlotState `json:"slots"`
	ClearMs         int64                       `json:"clearMs"`
	ReadyMs         int64                       `json:"readyMs"`
}

// MayhemRecognizerDiagSlot 诊断日志中的单槽脱敏摘要（严禁写入截屏像素或长文本）。
// R343 P10-2：未识别槽位附加图标/名称最高分候选与 OCR 可读标记，均采用指针+omitempty：
// 已识别/加载中槽位不输出冗余键，未识别槽位必定显式输出（含 0 / false），严禁保存截图。
type MayhemRecognizerDiagSlot struct {
	Slot               int      `json:"slot"`
	Status             string   `json:"status,omitempty"`
	Reason             string   `json:"reason,omitempty"`
	Method             string   `json:"method"`
	AugmentID          int64    `json:"augment_id"`
	Confidence         float64  `json:"confidence"`
	ElapsedMs          int64    `json:"elapsed_ms"`
	TooltipBlocked     bool     `json:"tooltip_blocked"`
	TopIconScore       *float64 `json:"top_icon_score,omitempty"`
	TopIconCandidateID *int64   `json:"top_icon_candidate_id,omitempty"`
	OCRTextRead        *bool    `json:"ocr_text_read,omitempty"`
	TopNameSimilarity  *float64 `json:"top_name_similarity,omitempty"`
	TopNameCandidateID *int64   `json:"top_name_candidate_id,omitempty"`
}

// MayhemRecognizerDiagEvent 子进程输出的脱敏诊断事件（§3.1 diag）。
type MayhemRecognizerDiagEvent struct {
	Type    string         `json:"type"`
	Event   string         `json:"event"`
	Payload map[string]any `json:"payload"`
}

// MayhemRecognizerHits 记录各识别层级命中次数。
type MayhemRecognizerHits struct {
	Icon    int `json:"icon"`
	Cache   int `json:"cache"`
	OCR     int `json:"ocr"`
	Unknown int `json:"unknown"`
}

// MayhemRecognizerMetricsEvent 子进程周期性上报的性能指标（§3.1 metrics）。
type MayhemRecognizerMetricsEvent struct {
	Type           string               `json:"type"`
	WindowMs       int64                `json:"windowMs"`
	CaptureP50Ms   float64              `json:"captureP50Ms"`
	CaptureP95Ms   float64              `json:"captureP95Ms"`
	RecognizeP50Ms float64              `json:"recognizeP50Ms"`
	RecognizeP95Ms float64              `json:"recognizeP95Ms"`
	Hits           MayhemRecognizerHits `json:"hits"`
	BlackFrames    int                  `json:"blackFrames"`
	CPUPct         float64              `json:"cpuPct"`
	WorkingSetMB   float64              `json:"workingSetMb"`
	ThrottledCount int                  `json:"throttledCount"`
}

// MayhemRecognizerTitleCacheEvent 子进程回传新学到或全量的标题指纹缓存条目（stdout type="title_cache"）。
// 由主后端（T11）经既有 writeLocalStoreFile 统一落盘，识别子进程严禁直接写盘。
type MayhemRecognizerTitleCacheEvent struct {
	Type    string                  `json:"type"`
	Replace bool                    `json:"replace,omitempty"`
	Entries []MayhemTitleCacheEntry `json:"entries"`
}

// MayhemRecognizerMessage 为从 stdout 解码后的统一消息包装。
type MayhemRecognizerMessage struct {
	Type       string
	Ready      *MayhemRecognizerReadyEvent
	State      *MayhemRecognizerStateEvent
	Diag       *MayhemRecognizerDiagEvent
	Metrics    *MayhemRecognizerMetricsEvent
	TitleCache *MayhemRecognizerTitleCacheEvent
}

// EncodeMayhemRecognizerLine 将协议对象编码为单行 JSONL（带结尾换行）并强制校验 ≤ 256 KiB。
func EncodeMayhemRecognizerLine(v any) ([]byte, error) {
	if v == nil {
		return nil, fmt.Errorf("%w: nil payload", ErrMayhemRecognizerInvalidMessage)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if bytes.IndexByte(raw, '\n') >= 0 || bytes.IndexByte(raw, '\r') >= 0 {
		return nil, fmt.Errorf("%w: embedded newline in JSONL", ErrMayhemRecognizerInvalidMessage)
	}
	if len(raw)+1 > MayhemRecognizerMaxLineBytes {
		return nil, fmt.Errorf("%w: encoded size %d", ErrMayhemRecognizerLineTooLong, len(raw)+1)
	}
	raw = append(raw, '\n')
	return raw, nil
}

// DecodeMayhemRecognizerCommand 解析并校验单行 stdin 命令。
func DecodeMayhemRecognizerCommand(line []byte) (MayhemRecognizerCommand, error) {
	if len(line) > MayhemRecognizerMaxLineBytes {
		return MayhemRecognizerCommand{}, fmt.Errorf("%w: got %d bytes", ErrMayhemRecognizerLineTooLong, len(line))
	}
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return MayhemRecognizerCommand{}, fmt.Errorf("%w: empty command line", ErrMayhemRecognizerInvalidMessage)
	}
	var cmd MayhemRecognizerCommand
	if err := json.Unmarshal(trimmed, &cmd); err != nil {
		return MayhemRecognizerCommand{}, fmt.Errorf("%w: %v", ErrMayhemRecognizerInvalidMessage, err)
	}
	if err := validateMayhemRecognizerCommand(&cmd); err != nil {
		return MayhemRecognizerCommand{}, err
	}
	return cmd, nil
}

func validateMayhemTitleCacheEntry(entry MayhemTitleCacheEntry) error {
	if entry.AugmentID <= 0 {
		return errors.New("invalid augmentId")
	}
	if entry.AspectQ < 0 {
		return errors.New("negative aspectQ")
	}
	if len(entry.Rarity) > 32 {
		return errors.New("rarity too long")
	}
	if _, ok := ParseMayhemTitleFingerprintHex(entry.Fingerprint, entry.AspectQ); !ok {
		return errors.New("invalid 256-bit fingerprint hex")
	}
	return nil
}

func validateMayhemRecognizerCommand(cmd *MayhemRecognizerCommand) error {
	switch cmd.Cmd {
	case MayhemCmdInitCatalog:
		for i, entry := range cmd.Catalog {
			if entry.ID <= 0 || strings.TrimSpace(entry.Name) == "" {
				return fmt.Errorf("%w: catalog[%d] invalid id/name", ErrMayhemRecognizerInvalidMessage, i)
			}
			if len(entry.IconVec) != 0 && len(entry.IconVec) != mayhemIconVecLen {
				return fmt.Errorf("%w: catalog[%d] iconVec len=%d", ErrMayhemRecognizerInvalidMessage, i, len(entry.IconVec))
			}
		}
		for i, entry := range cmd.TitleCache {
			if err := validateMayhemTitleCacheEntry(entry); err != nil {
				return fmt.Errorf("%w: titleCache[%d] %v", ErrMayhemRecognizerInvalidMessage, i, err)
			}
		}
		return nil
	case MayhemCmdStart:
		if cmd.Seq < 0 || cmd.ChampionID < 0 {
			return fmt.Errorf("%w: start negative seq/championId", ErrMayhemRecognizerInvalidMessage)
		}
		return nil
	case MayhemCmdGameTick:
		if cmd.GameTimeSec < 0 || cmd.Level < 0 {
			return fmt.Errorf("%w: game_tick negative value", ErrMayhemRecognizerInvalidMessage)
		}
		return nil
	case MayhemCmdSettings:
		if cmd.Settings == nil {
			return fmt.Errorf("%w: settings missing payload", ErrMayhemRecognizerInvalidMessage)
		}
		return nil
	case MayhemCmdStop:
		return nil
	default:
		return fmt.Errorf("%w: unknown cmd %q", ErrMayhemRecognizerInvalidMessage, cmd.Cmd)
	}
}

// DecodeMayhemRecognizerMessage 解析并校验单行 stdout 消息。
func DecodeMayhemRecognizerMessage(line []byte) (MayhemRecognizerMessage, error) {
	if len(line) > MayhemRecognizerMaxLineBytes {
		return MayhemRecognizerMessage{}, fmt.Errorf("%w: got %d bytes", ErrMayhemRecognizerLineTooLong, len(line))
	}
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return MayhemRecognizerMessage{}, fmt.Errorf("%w: empty message line", ErrMayhemRecognizerInvalidMessage)
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(trimmed, &head); err != nil {
		return MayhemRecognizerMessage{}, fmt.Errorf("%w: %v", ErrMayhemRecognizerInvalidMessage, err)
	}
	msg := MayhemRecognizerMessage{Type: head.Type}
	switch head.Type {
	case MayhemMsgReady:
		var ev MayhemRecognizerReadyEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			return MayhemRecognizerMessage{}, fmt.Errorf("%w: %v", ErrMayhemRecognizerInvalidMessage, err)
		}
		msg.Ready = &ev
	case MayhemMsgState:
		var ev MayhemRecognizerStateEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			return MayhemRecognizerMessage{}, fmt.Errorf("%w: %v", ErrMayhemRecognizerInvalidMessage, err)
		}
		msg.State = &ev
	case MayhemMsgDiag:
		var ev MayhemRecognizerDiagEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			return MayhemRecognizerMessage{}, fmt.Errorf("%w: %v", ErrMayhemRecognizerInvalidMessage, err)
		}
		if strings.TrimSpace(ev.Event) == "" {
			return MayhemRecognizerMessage{}, fmt.Errorf("%w: diag missing event", ErrMayhemRecognizerInvalidMessage)
		}
		if badKey := findForbiddenMayhemDiagKey(ev.Payload); badKey != "" {
			return MayhemRecognizerMessage{}, fmt.Errorf("%w: forbidden diagnostic key %q", ErrMayhemRecognizerInvalidMessage, badKey)
		}
		msg.Diag = &ev
	case MayhemMsgMetrics:
		var ev MayhemRecognizerMetricsEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			return MayhemRecognizerMessage{}, fmt.Errorf("%w: %v", ErrMayhemRecognizerInvalidMessage, err)
		}
		msg.Metrics = &ev
	case MayhemMsgTitleCache:
		var ev MayhemRecognizerTitleCacheEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			return MayhemRecognizerMessage{}, fmt.Errorf("%w: %v", ErrMayhemRecognizerInvalidMessage, err)
		}
		if !ev.Replace && len(ev.Entries) == 0 {
			return MayhemRecognizerMessage{}, fmt.Errorf("%w: title_cache incremental message has empty entries", ErrMayhemRecognizerInvalidMessage)
		}
		for i, entry := range ev.Entries {
			if err := validateMayhemTitleCacheEntry(entry); err != nil {
				return MayhemRecognizerMessage{}, fmt.Errorf("%w: title_cache entries[%d] %v", ErrMayhemRecognizerInvalidMessage, i, err)
			}
		}
		msg.TitleCache = &ev
	default:
		return MayhemRecognizerMessage{}, fmt.Errorf("%w: unknown type %q", ErrMayhemRecognizerInvalidMessage, head.Type)
	}
	return msg, nil
}

// findForbiddenMayhemDiagKey 递归检查诊断载荷（含嵌套对象与 JSON 数组元素）中是否误含敏感账号或凭据键，兜底隐私红线。
func findForbiddenMayhemDiagKey(v any) string {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			norm := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(k, "_", ""), "-", ""))
			switch norm {
			case "puuid", "accounthash", "accountid", "summonerid", "summonername",
				"riotid", "gamename", "tagline", "token", "localtoken", "xlocaltoken",
				"accesstoken", "password", "auth", "authorization", "apikey", "secret",
				"requestedparticipantid", "eventparticipantids":
				return k
			}
			if bad := findForbiddenMayhemDiagKey(val); bad != "" {
				return bad
			}
		}
	case []any:
		for _, item := range x {
			if bad := findForbiddenMayhemDiagKey(item); bad != "" {
				return bad
			}
		}
	}
	return ""
}

// EncodeMayhemInitCatalogCommands 将词典与指纹缓存打包为一条或多条 ≤256 KiB 的 init_catalog JSONL 行。
// 常规 260 条海克斯词典仅约 110 KiB，单条即可完成下发；超大规模目录自动分片。
func EncodeMayhemInitCatalogCommands(entries []MayhemCatalogEntry, titleCache []MayhemTitleCacheEntry) ([][]byte, error) {
	// 快速路径：优先尝试单条打包，避免拆包开销。
	fullCmd := MayhemRecognizerCommand{
		Cmd:        MayhemCmdInitCatalog,
		Replace:    true,
		Catalog:    entries,
		TitleCache: titleCache,
	}
	if line, err := EncodeMayhemRecognizerLine(fullCmd); err == nil && len(line) <= MayhemRecognizerMaxLineBytes {
		return [][]byte{line}, nil
	}

	var lines [][]byte
	first := true
	i := 0
	for i < len(entries) || (first && len(entries) == 0 && len(titleCache) == 0) {
		chunk := make([]MayhemCatalogEntry, 0, 64)
		est := 128
		for i < len(entries) {
			entryEst := 112 + len(entries[i].Name)*2 + len(entries[i].IconKey) + (len(entries[i].IconVec)*4)/3
			if len(chunk) > 0 && est+entryEst > mayhemInitCatalogSoftLimit {
				break
			}
			chunk = append(chunk, entries[i])
			est += entryEst
			i++
		}
		cmd := MayhemRecognizerCommand{
			Cmd:     MayhemCmdInitCatalog,
			Replace: first,
			Catalog: chunk,
		}
		line, err := EncodeMayhemRecognizerLine(cmd)
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
		first = false
		if len(entries) == 0 {
			break
		}
	}
	if len(titleCache) > 0 {
		j := 0
		for j < len(titleCache) {
			chunk := make([]MayhemTitleCacheEntry, 0, 128)
			est := 128
			for j < len(titleCache) {
				entryEst := 128 + len(titleCache[j].Fingerprint) + len(titleCache[j].Rarity)
				if len(chunk) > 0 && est+entryEst > mayhemInitCatalogSoftLimit {
					break
				}
				chunk = append(chunk, titleCache[j])
				est += entryEst
				j++
			}
			cmd := MayhemRecognizerCommand{
				Cmd:        MayhemCmdInitCatalog,
				Replace:    first,
				TitleCache: chunk,
			}
			line, err := EncodeMayhemRecognizerLine(cmd)
			if err != nil {
				return nil, err
			}
			lines = append(lines, line)
			first = false
		}
	}
	return lines, nil
}

// EncodeMayhemTitleCacheEvents 将标题指纹缓存条目编码为一条或多条 ≤256 KiB 的 stdout title_cache JSONL 行。
// replace=true 时首片带 replace:true（后续分片 replace:false），支持全量回传与增量追加。
func EncodeMayhemTitleCacheEvents(entries []MayhemTitleCacheEntry, replace bool) ([][]byte, error) {
	for i, entry := range entries {
		if err := validateMayhemTitleCacheEntry(entry); err != nil {
			return nil, fmt.Errorf("%w: title_cache entries[%d] %v", ErrMayhemRecognizerInvalidMessage, i, err)
		}
	}
	if len(entries) == 0 {
		if !replace {
			return nil, nil
		}
		line, err := EncodeMayhemRecognizerLine(MayhemRecognizerTitleCacheEvent{
			Type:    MayhemMsgTitleCache,
			Replace: true,
			Entries: []MayhemTitleCacheEntry{},
		})
		if err != nil {
			return nil, err
		}
		return [][]byte{line}, nil
	}
	fullEv := MayhemRecognizerTitleCacheEvent{
		Type:    MayhemMsgTitleCache,
		Replace: replace,
		Entries: entries,
	}
	if line, err := EncodeMayhemRecognizerLine(fullEv); err == nil && len(line) <= MayhemRecognizerMaxLineBytes {
		return [][]byte{line}, nil
	}

	var lines [][]byte
	first := true
	i := 0
	for i < len(entries) {
		chunk := make([]MayhemTitleCacheEntry, 0, 128)
		est := 128
		for i < len(entries) {
			entryEst := 128 + len(entries[i].Fingerprint) + len(entries[i].Rarity)
			if len(chunk) > 0 && est+entryEst > mayhemInitCatalogSoftLimit {
				break
			}
			chunk = append(chunk, entries[i])
			est += entryEst
			i++
		}
		ev := MayhemRecognizerTitleCacheEvent{
			Type:    MayhemMsgTitleCache,
			Replace: first && replace,
			Entries: chunk,
		}
		line, err := EncodeMayhemRecognizerLine(ev)
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
		first = false
	}
	return lines, nil
}

// MayhemRecognizerLineReader 提供有界单行读取，严格执行 ≤256 KiB 限制且防止超长行耗尽内存。
type MayhemRecognizerLineReader struct {
	br      *bufio.Reader
	maxLine int
	buf     []byte
}

// NewMayhemRecognizerLineReader 创建带单行上限保护的 JSONL 读取器。
func NewMayhemRecognizerLineReader(r io.Reader) *MayhemRecognizerLineReader {
	return &MayhemRecognizerLineReader{
		br:      bufio.NewReaderSize(r, 16*1024),
		maxLine: MayhemRecognizerMaxLineBytes,
		buf:     make([]byte, 0, 4096),
	}
}

// ReadLine 读取下一行原始字节（不含结尾换行）；若超过 256 KiB 则丢弃该行剩余部分并报错。
func (r *MayhemRecognizerLineReader) ReadLine() ([]byte, error) {
	r.buf = r.buf[:0]
	tooLong := false
	for {
		frag, err := r.br.ReadSlice('\n')
		if !tooLong {
			if len(r.buf)+len(frag) > r.maxLine {
				tooLong = true
				r.buf = r.buf[:0]
			} else {
				r.buf = append(r.buf, frag...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if tooLong {
					return nil, ErrMayhemRecognizerLineTooLong
				}
				if len(r.buf) == 0 {
					return nil, io.EOF
				}
				out := make([]byte, len(r.buf))
				copy(out, r.buf)
				return out, nil
			}
			return nil, err
		}
		if tooLong {
			return nil, ErrMayhemRecognizerLineTooLong
		}
		line := bytes.TrimRight(r.buf, "\r\n")
		out := make([]byte, len(line))
		copy(out, line)
		return out, nil
	}
}

// ReadCommand 读取并解析下一条 stdin 命令（跳过空行）。
func (r *MayhemRecognizerLineReader) ReadCommand() (MayhemRecognizerCommand, error) {
	for {
		line, err := r.ReadLine()
		if err != nil {
			return MayhemRecognizerCommand{}, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		return DecodeMayhemRecognizerCommand(line)
	}
}

// ReadMessage 读取并解析下一条 stdout 消息（跳过空行）。
func (r *MayhemRecognizerLineReader) ReadMessage() (MayhemRecognizerMessage, error) {
	for {
		line, err := r.ReadLine()
		if err != nil {
			return MayhemRecognizerMessage{}, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		return DecodeMayhemRecognizerMessage(line)
	}
}

// WriteMayhemRecognizerLine 将协议事件编码为 JSONL 并写入目标输出流。
func WriteMayhemRecognizerLine(w io.Writer, v any) error {
	line, err := EncodeMayhemRecognizerLine(v)
	if err != nil {
		return err
	}
	_, err = w.Write(line)
	return err
}
