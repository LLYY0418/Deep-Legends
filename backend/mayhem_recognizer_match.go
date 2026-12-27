package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	_ "image/png"
	"math"
	"math/bits"
	"strings"
	"sync"
	"time"
	"unicode"
)

// R325 W3 T10：海克斯卡片三层识别融合引擎（图标特征比对 -> 标题指纹缓存 -> OCR 模糊匹配）。
// OCR 实现通过 MayhemTitleOCR 接口解耦（T11 用 WinRT Windows.Media.Ocr 注入，本任务用假实现离线测试）。

const (
	mayhemIconVecSide = 16
	mayhemIconVecLen  = mayhemIconVecSide * mayhemIconVecSide // 256 B/条

	// MayhemTitleCacheMaxEntries 为本地标题指纹缓存条数上限（对齐 T7 §6）。
	MayhemTitleCacheMaxEntries = 512
	// MayhemTitleCacheMaxBytes 为标题指纹缓存 JSON 序列化字节上限（128 KiB）。
	MayhemTitleCacheMaxBytes = 128 * 1024
)

// MayhemOCRResult 为单张卡片标题条的 OCR 识别结果。
type MayhemOCRResult struct {
	Text       string
	Confidence float64
}

// MayhemTitleOCR 抽象标题条文字识别引擎（跨平台，T11 在 Windows 上注入 WinRT 实现）。
type MayhemTitleOCR interface {
	Available() bool
	RecognizeTitle(view MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error)
}

// MayhemBinarizedTitleOCR 为支持白底黑字高对比二值化变体的可选 OCR 扩展接口。
// 原图 OCR 未命中词典时由 RecognizeSlot 按需兜底调用，兼容仅实现 MayhemTitleOCR 的离线测试桩。
type MayhemBinarizedTitleOCR interface {
	RecognizeTitleBinarized(view MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error)
}

// MayhemOCRPreprocessMode 描述标题 OCR 重试时的图像预处理模式。
type MayhemOCRPreprocessMode uint8

const (
	MayhemOCRPreprocessRaw MayhemOCRPreprocessMode = iota
	MayhemOCRPreprocessBinarizedInvert
	MayhemOCRPreprocessContrastStretchInvert
	MayhemOCRPreprocessAdaptiveTightInvert
)

// MayhemOCRPreprocessProfile 描述单次标题 OCR 重试的预处理参数（放大倍数、二值化/反色/对比度方式、上下留白裁切）。
type MayhemOCRPreprocessProfile struct {
	Name          string
	Mode          MayhemOCRPreprocessMode
	Scale         int     // 放大倍数（2 或 3）
	VerticalPadPx int     // 相对原始 TitleRect 上下裁切扩展像素（正值扩张，负值微收以避开副标签）
	PaddingPx     int     // 输出图外圈留白像素
	ThresholdBias float64 // 自适应阈值偏置（负值偏松保细笔画，正值偏紧去光晕）
}

// MayhemProfiledTitleOCR 为支持多参数预处理重试的可选 OCR 扩展接口（Windows WinRT 与跨平台单测共用）。
type MayhemProfiledTitleOCR interface {
	RecognizeTitleWithProfile(view MayhemPixelView, rect image.Rectangle, profile MayhemOCRPreprocessProfile) (MayhemOCRResult, error)
}

const (
	mayhemWinRTOCRPaddingPx     = 16
	mayhemWinRTOCRMinHeightPx   = 44
	mayhemMinAugmentID          = 1000
	mayhemDefaultOCRRetryMax    = 4
	mayhemDefaultOCRRetryBudget = 120 * time.Millisecond
)

// DefaultMayhemOCRRetryProfiles 返回标题 OCR 首次失败后的有界多参数重试配置（覆盖 2x/3x、二值化反色、对比度拉伸与不同上下留白）。
func DefaultMayhemOCRRetryProfiles() []MayhemOCRPreprocessProfile {
	return []MayhemOCRPreprocessProfile{
		{
			Name:          "binarized_2x_default",
			Mode:          MayhemOCRPreprocessBinarizedInvert,
			Scale:         2,
			VerticalPadPx: 0,
			PaddingPx:     16,
			ThresholdBias: 0,
		},
		{
			Name:          "binarized_3x_expand",
			Mode:          MayhemOCRPreprocessBinarizedInvert,
			Scale:         3,
			VerticalPadPx: 4,
			PaddingPx:     24,
			ThresholdBias: -0.06,
		},
		{
			Name:          "contrast_stretch_3x_tight",
			Mode:          MayhemOCRPreprocessContrastStretchInvert,
			Scale:         3,
			VerticalPadPx: -2,
			PaddingPx:     20,
			ThresholdBias: 0,
		},
		{
			Name:          "adaptive_tight_2x_pad",
			Mode:          MayhemOCRPreprocessAdaptiveTightInvert,
			Scale:         2,
			VerticalPadPx: 6,
			PaddingPx:     28,
			ThresholdBias: 0.08,
		},
	}
}

// NormalizeMayhemRarity 将 LCU/内置目录/协议中的稀有度字符串统一为 silver/gold/prismatic/unknown。
func NormalizeMayhemRarity(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "ksilver", "silver", "1", "tier1":
		return MayhemRaritySilver
	case "kgold", "gold", "4", "2", "tier2":
		return MayhemRarityGold
	case "kprismatic", "prismatic", "8", "3", "tier3":
		return MayhemRarityPrismatic
	default:
		if strings.Contains(s, "silver") {
			return MayhemRaritySilver
		}
		if strings.Contains(s, "gold") {
			return MayhemRarityGold
		}
		if strings.Contains(s, "prism") {
			return MayhemRarityPrismatic
		}
		return MayhemRarityUnknown
	}
}

// ExtractMayhemIconVector 从像素视图的图标 ROI 中零堆分配提取 16x16 灰度特征向量。
func ExtractMayhemIconVector(view MayhemPixelView, rect image.Rectangle) ([mayhemIconVecLen]uint8, bool) {
	var out [mayhemIconVecLen]uint8
	r := rect.Intersect(view.Bounds)
	if r.Dx() < 8 || r.Dy() < 8 || view.Empty() {
		return out, false
	}
	pix := view.Pix
	stride := view.Stride
	minX, minY := view.Bounds.Min.X, view.Bounds.Min.Y
	need := (r.Max.Y-1-minY)*stride + (r.Max.X-minX)*4
	if need <= 0 || need > len(pix) {
		return out, false
	}
	rOff, bOff := mayhemPixelChannelOffsets(view.Format)
	bw := float64(r.Dx()) / float64(mayhemIconVecSide)
	bh := float64(r.Dy()) / float64(mayhemIconVecSide)
	cellStepX := mayhemMaxInt(1, int(bw)/3)
	cellStepY := mayhemMaxInt(1, int(bh)/3)
	var xs0, xs1 [mayhemIconVecSide]int
	for gx := 0; gx < mayhemIconVecSide; gx++ {
		x0 := r.Min.X + int(math.Floor(float64(gx)*bw))
		x1 := r.Min.X + int(math.Ceil(float64(gx+1)*bw))
		if x1 <= x0 {
			x1 = x0 + 1
		}
		if x1 > r.Max.X {
			x1 = r.Max.X
		}
		xs0[gx] = (x0 - minX) * 4
		xs1[gx] = (x1 - minX) * 4
	}
	stepBytesX := cellStepX * 4
	rowEnd := (r.Max.X - minX) * 4
	for gy := 0; gy < mayhemIconVecSide; gy++ {
		y0 := r.Min.Y + int(math.Floor(float64(gy)*bh))
		y1 := r.Min.Y + int(math.Ceil(float64(gy+1)*bh))
		if y1 <= y0 {
			y1 = y0 + 1
		}
		if y1 > r.Max.Y {
			y1 = r.Max.Y
		}
		rowIdxBase := gy * mayhemIconVecSide
		for gx := 0; gx < mayhemIconVecSide; gx++ {
			ox0, ox1 := xs0[gx], xs1[gx]
			sum := 0
			cnt := 0
			for y := y0; y < y1; y += cellStepY {
				rowBase := (y - minY) * stride
				row := pix[rowBase : rowBase+rowEnd]
				for ox := ox0; ox < ox1; ox += stepBytesX {
					sum += 299*int(row[ox+rOff]) + 587*int(row[ox+1]) + 114*int(row[ox+bOff])
					cnt++
				}
			}
			if cnt > 0 {
				v := int(math.Round(float64(sum) / float64(cnt*1000)))
				if v < 0 {
					v = 0
				} else if v > 255 {
					v = 255
				}
				out[rowIdxBase+gx] = uint8(v)
			}
		}
	}
	return out, true
}

// ExtractMayhemIconVectorFromImage 从 PNG/RGBA 模板图提取 16x16 特征向量（带 alpha 预乘以匹配游戏暗底渲染）。
func ExtractMayhemIconVectorFromImage(img image.Image) [mayhemIconVecLen]uint8 {
	var out [mayhemIconVecLen]uint8
	if img == nil {
		return out
	}
	b := img.Bounds()
	if b.Empty() {
		return out
	}
	bw := float64(b.Dx()) / float64(mayhemIconVecSide)
	bh := float64(b.Dy()) / float64(mayhemIconVecSide)
	for gy := 0; gy < mayhemIconVecSide; gy++ {
		y0 := b.Min.Y + int(math.Floor(float64(gy)*bh))
		y1 := b.Min.Y + int(math.Ceil(float64(gy+1)*bh))
		if y1 <= y0 {
			y1 = y0 + 1
		}
		if y1 > b.Max.Y {
			y1 = b.Max.Y
		}
		for gx := 0; gx < mayhemIconVecSide; gx++ {
			x0 := b.Min.X + int(math.Floor(float64(gx)*bw))
			x1 := b.Min.X + int(math.Ceil(float64(gx+1)*bw))
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if x1 > b.Max.X {
				x1 = b.Max.X
			}
			var sum float64
			var cnt int
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					r16, g16, b16, a16 := img.At(x, y).RGBA()
					// image.Image.At().RGBA() 已经返回 alpha 预乘 16-bit 值，直接缩放到 0..255 即匹配纯黑底渲染。
					_ = a16
					rf := float64(r16 >> 8)
					gf := float64(g16 >> 8)
					bf := float64(b16 >> 8)
					sum += 0.299*rf + 0.587*gf + 0.114*bf
					cnt++
				}
			}
			if cnt > 0 {
				v := int(math.Round(sum / float64(cnt)))
				if v < 0 {
					v = 0
				} else if v > 255 {
					v = 255
				}
				out[gy*mayhemIconVecSide+gx] = uint8(v)
			}
		}
	}
	return out
}

// normalizeMayhemIconKey 将内置 OPGG 图标 URL 或 LCU IconPath 规范化为统一的图标资源键（小写去扩展名与 _large/_small 后缀）。
func normalizeMayhemIconKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if q := strings.IndexByte(s, '?'); q >= 0 {
		s = s[:q]
	}
	if h := strings.IndexByte(s, '#'); h >= 0 {
		s = s[:h]
	}
	s = strings.ReplaceAll(s, "\\", "/")
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		s = s[idx+1:]
	}
	s = strings.ToLower(strings.TrimSpace(s))
	if dot := strings.LastIndexByte(s, '.'); dot > 0 {
		s = s[:dot]
	}
	s = strings.TrimSuffix(s, "_large")
	s = strings.TrimSuffix(s, "_small")
	return strings.TrimSpace(s)
}

func isHex16IconKey(key string) bool {
	if len(key) != 16 {
		return false
	}
	for i := 0; i < 16; i++ {
		c := key[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

var cachedBundledMayhemCatalog = sync.OnceValue(func() []MayhemCatalogEntry {
	mayhemSnap := readCurrentMayhem()
	bundled := readBundledAugments()

	metaByID := make(map[int64]gameplayAugment, len(bundled.rows))
	for _, row := range bundled.rows {
		metaByID[row.ID] = row
	}

	seen := make(map[int64]bool, len(mayhemSnap.Augments))
	entries := make([]MayhemCatalogEntry, 0, len(mayhemSnap.Augments))
	for _, item := range mayhemSnap.Augments {
		id := int64(item.ID)
		if id <= 0 || strings.TrimSpace(item.Name) == "" || seen[id] {
			continue
		}
		seen[id] = true
		rarity := NormalizeMayhemRarity(augmentRarity(item.Rarity))
		if rarity == MayhemRarityUnknown {
			if m, ok := metaByID[id]; ok {
				rarity = NormalizeMayhemRarity(m.Rarity)
			}
		}
		entry := MayhemCatalogEntry{
			ID:      id,
			Name:    strings.TrimSpace(item.Name),
			Rarity:  rarity,
			IconKey: normalizeMayhemIconKey(item.LargeIcon),
		}
		if span, ok := bundled.icons[id]; ok && span.Offset >= 0 && span.Length > 0 && span.Offset+span.Length <= len(bundled.data) {
			if img, _, err := image.Decode(bytes.NewReader(bundled.data[span.Offset : span.Offset+span.Length])); err == nil {
				vec := ExtractMayhemIconVectorFromImage(img)
				entry.IconVec = append([]byte(nil), vec[:]...)
			}
		}
		entries = append(entries, entry)
	}
	return entries
})

var bundledMayhemTwinIDMap = sync.OnceValue(func() map[int64]int64 {
	mayhemSnap := readCurrentMayhem()
	bundled := readBundledAugments()

	// 先建立海斗统计目录（ID >= mayhemMinAugmentID）的规范名称 -> 主 ID 映射。
	mayhemByNormName := make(map[string]int64, len(mayhemSnap.Augments))
	for _, item := range mayhemSnap.Augments {
		id := int64(item.ID)
		if id < mayhemMinAugmentID {
			continue
		}
		norm := NormalizeMayhemAugmentName(item.Name)
		if norm == "" {
			continue
		}
		if _, exists := mayhemByNormName[norm]; !exists {
			mayhemByNormName[norm] = id
		}
	}

	// 将内置词典中 < mayhemMinAugmentID 的双胞胎 ID（如 54 物法皆修）统一映射到海斗统计主 ID（1054）。
	twins := make(map[int64]int64, 128)
	for _, row := range bundled.rows {
		if row.ID <= 0 || row.ID >= mayhemMinAugmentID {
			continue
		}
		norm := NormalizeMayhemAugmentName(row.Name)
		if norm == "" {
			continue
		}
		if canonID, ok := mayhemByNormName[norm]; ok && canonID >= mayhemMinAugmentID {
			twins[row.ID] = canonID
		}
	}
	return twins
})

// CanonicalizeMayhemAugmentID 将 Arena/双胞胎低 ID（如 54 物法皆修）统一映射到海斗统计主 ID（1054）。
func CanonicalizeMayhemAugmentID(id int64) int64 {
	if id <= 0 || id >= mayhemMinAugmentID {
		return id
	}
	if canonID, ok := bundledMayhemTwinIDMap()[id]; ok && canonID >= mayhemMinAugmentID {
		return canonID
	}
	return id
}

// BuildBundledMayhemCatalog 从仓库内置海斗词典与图标包构建默认离线模板表（深拷贝返回，线程安全）。
func BuildBundledMayhemCatalog() []MayhemCatalogEntry {
	src := cachedBundledMayhemCatalog()
	out := make([]MayhemCatalogEntry, len(src))
	for i, e := range src {
		out[i] = e
		if len(e.IconVec) > 0 {
			out[i].IconVec = append([]byte(nil), e.IconVec...)
		}
	}
	return out
}

type mayhemPreparedTemplate struct {
	id            int64
	name          string
	normName      string
	normRunes     []rune
	punctNormName string // 保留标点、全角半角统一、去空白小写（供纯标点目录名精确匹配及原名感叹号判定）
	rarity        string
	iconKey       string
	isLCUOrigin   bool
	hasIcon       bool
	intensityUnit [mayhemIconVecLen]float32
	gradientUnit  [mayhemIconVecLen]float32
}

// MayhemMatchCandidate 表示图标或文字匹配返回的一个候选海克斯及其得分。
type MayhemMatchCandidate struct {
	AugmentID int64
	Name      string
	Rarity    string
	Score     float64
}

// MayhemIconMatchResult 描述单槽图标特征比对的结果与碰撞候选集。
type MayhemIconMatchResult struct {
	Unique                bool
	FullPoolUnique        bool    // 全池校验通过且不存在与该候选图标可能混淆的缺图条目，满足 D17 直接硬锁条件
	FullPoolRawUnique     bool    // 全池模板本身唯一高分（即使存在可能混淆的缺图条目，也允许先 SoftLock 即时出卡再异步复核）
	UnknownHexMissingRisk bool    // 候选为无内置 IconKey 或 LCU 动态来源且同稀有度存在 16 位哈希缺图（如 3081），无法核验图标键归属
	FullPoolBestScore     float64 // 全池最高图标匹配分（用于区分真实海克斯卡碰撞与设置面板/黑屏遮挡）
	FullPoolBestID        int64   // 全池最高图标匹配分对应的候选海克斯 ID（供未识别诊断上报）
	FullPoolMargin        float64 // 全池 Top1 与 Top2 的得分差
	Best                  MayhemMatchCandidate
	Margin                float64
	Candidates            []MayhemMatchCandidate
	Top5                  []MayhemMatchCandidate // 全池最高分前 5 个图标候选（ID + score，供未识别诊断上报）
}

// MayhemMatchConfig 控制图标唯一性、标题缓存与 OCR 融合门槛。
type MayhemMatchConfig struct {
	IconWeightIntensity    float64       // 图标强度 ZNCC 权重（默认 0.60）
	IconWeightGradient     float64       // 图标梯度幅值 ZNCC 权重（默认 0.40）
	IconUniqueMinScore     float64       // 图标直接唯一锁定最低分
	IconDirectLockMinScore float64       // 图标免 OCR 直接硬锁最低分（低于该值时优先用标题/OCR 复核，防徽标遮挡错认）
	IconUniqueMinMargin    float64       // 图标直接唯一锁定领先第 2 名的最小差值
	IconCandidateMin       float64       // 进入碰撞候选集的最低图标分
	IconCandidateBand      float64       // 与最高分差在此范围内均进入候选集
	TitleCacheMaxHamming   int           // 标题指纹缓存命中最大汉明距离（满分 256 bit）
	TitleCacheMaxAspectD   int           // 标题指纹缓存命中最大宽高比量化差
	TitleCacheWriteMin     float64       // OCR 自动回写缓存所需的最低文本相似度
	OCRCandidateMinSim     float64       // 图标碰撞候选集内 OCR 最低文本相似度
	OCRGlobalMinSim        float64       // 全词典 OCR 兜底最低文本相似度
	OCRMinMargin           float64       // OCR 锁定领先次佳候选的最小融合分差
	OCRRetryMaxAttempts    int           // 单槽标题 OCR 失败后自动换参数重试次数上限（默认 4）
	OCRRetryBudget         time.Duration // 单槽标题 OCR（含重试）总耗时预算上限（默认 120ms，超时即止）
}

// DefaultMayhemMatchConfig 返回基于 261 海斗海克斯与 28 实机帧验证的默认匹配配置。
func DefaultMayhemMatchConfig() MayhemMatchConfig {
	return MayhemMatchConfig{
		IconWeightIntensity:    0.60,
		IconWeightGradient:     0.40,
		IconUniqueMinScore:     0.85,
		IconDirectLockMinScore: 0.92,
		IconUniqueMinMargin:    0.032,
		IconCandidateMin:       0.78,
		IconCandidateBand:      0.042,
		TitleCacheMaxHamming:   34,
		TitleCacheMaxAspectD:   4,
		TitleCacheWriteMin:     0.75,
		OCRCandidateMinSim:     0.55,
		OCRGlobalMinSim:        0.78,
		OCRMinMargin:           0.10,
		OCRRetryMaxAttempts:    mayhemDefaultOCRRetryMax,
		OCRRetryBudget:         mayhemDefaultOCRRetryBudget,
	}
}

// MayhemCatalogMatcher 管理海克斯词典、预计算图标单位向量与三层融合比对。
// 所有导出方法并发安全（由 mu 保护词典读写，cfg 构造后不可变），支持命令协程热重载与帧协程并发比对。
type MayhemCatalogMatcher struct {
	mu                        sync.RWMutex
	cfg                       MayhemMatchConfig
	nowFn                     func() time.Time // 可选时钟注入（供单测确定性验证 OCR 重试耗时预算）
	templates                 []mayhemPreparedTemplate
	byID                      map[int64]int
	canonicalTwinByID         map[int64]int64 // 同名双胞胎低 ID（如 54）-> 有统计的海斗主 ID（如 1054）
	missingIconByRarity       map[string]bool // 各稀有度下是否存在缺图标模板的海斗条目（ID >= 1000）
	missingUnknownKeyByRarity map[string]bool // 各稀有度下是否存在无 iconKey 的缺图条目（无法按图标键排除混淆）
	missingHexKeyByRarity     map[string]bool // 各稀有度下是否存在 16 位哈希 iconKey 的内置缺图条目（如 3081）
	missingIconKeys           map[string]bool // 缺图标条目的规范化 iconKey 集合（用于精准识别同图混淆候选）
	anyMissingIcon            bool
	anyMissingUnknownKey      bool
	anyMissingHexKey          bool
}

// NewMayhemCatalogMatcher 基于初始词典构造匹配器。
func NewMayhemCatalogMatcher(entries []MayhemCatalogEntry, cfg *MayhemMatchConfig) *MayhemCatalogMatcher {
	c := DefaultMayhemMatchConfig()
	if cfg != nil {
		c = *cfg
	}
	m := &MayhemCatalogMatcher{
		cfg:   c,
		nowFn: time.Now,
		byID:  make(map[int64]int, len(entries)),
	}
	m.LoadCatalog(entries, true)
	return m
}

// SetNowFunc 设置匹配器内部耗时预算使用的时钟源（测试可注入确定性时钟）。
func (m *MayhemCatalogMatcher) SetNowFunc(fn func() time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if fn != nil {
		m.nowFn = fn
	} else {
		m.nowFn = time.Now
	}
	m.mu.Unlock()
}

func (m *MayhemCatalogMatcher) now() time.Time {
	if m != nil {
		m.mu.RLock()
		fn := m.nowFn
		m.mu.RUnlock()
		if fn != nil {
			return fn()
		}
	}
	return time.Now()
}

// LoadCatalog 加载或增量追加词典（对应 stdin init_catalog 单条或分片消息）。
func (m *MayhemCatalogMatcher) LoadCatalog(entries []MayhemCatalogEntry, replace bool) {
	// 锁外预先构建模板特征，减少写锁持有时间。
	prepared := make([]mayhemPreparedTemplate, 0, len(entries))
	for _, e := range entries {
		if e.ID <= 0 || strings.TrimSpace(e.Name) == "" {
			continue
		}
		norm := NormalizeMayhemAugmentName(e.Name)
		rawIconKey := strings.TrimSpace(e.IconKey)
		isLCUOrigin := false
		if strings.HasPrefix(rawIconKey, "lcu:") {
			isLCUOrigin = true
			rawIconKey = strings.TrimPrefix(rawIconKey, "lcu:")
		}
		tpl := mayhemPreparedTemplate{
			id:            e.ID,
			name:          strings.TrimSpace(e.Name),
			normName:      norm,
			normRunes:     []rune(norm),
			punctNormName: normalizeMayhemAugmentNameKeepPunct(e.Name),
			rarity:        NormalizeMayhemRarity(e.Rarity),
			iconKey:       normalizeMayhemIconKey(rawIconKey),
			isLCUOrigin:   isLCUOrigin,
		}
		if len(e.IconVec) == mayhemIconVecLen {
			var arr [mayhemIconVecLen]uint8
			copy(arr[:], e.IconVec)
			tpl.intensityUnit, tpl.gradientUnit, tpl.hasIcon = prepareMayhemIconUnitVectors(arr)
		}
		prepared = append(prepared, tpl)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if replace {
		m.templates = m.templates[:0]
		clear(m.byID)
	}
	for _, tpl := range prepared {
		if idx, exists := m.byID[tpl.id]; exists {
			m.templates[idx] = tpl
		} else {
			m.byID[tpl.id] = len(m.templates)
			m.templates = append(m.templates, tpl)
		}
	}
	m.rebuildMissingIconFlagsLocked()
}

func (m *MayhemCatalogMatcher) rebuildMissingIconFlagsLocked() {
	if m.missingIconByRarity == nil {
		m.missingIconByRarity = make(map[string]bool, 4)
	} else {
		clear(m.missingIconByRarity)
	}
	if m.missingUnknownKeyByRarity == nil {
		m.missingUnknownKeyByRarity = make(map[string]bool, 4)
	} else {
		clear(m.missingUnknownKeyByRarity)
	}
	if m.missingHexKeyByRarity == nil {
		m.missingHexKeyByRarity = make(map[string]bool, 4)
	} else {
		clear(m.missingHexKeyByRarity)
	}
	if m.missingIconKeys == nil {
		m.missingIconKeys = make(map[string]bool, 48)
	} else {
		clear(m.missingIconKeys)
	}
	if m.canonicalTwinByID == nil {
		m.canonicalTwinByID = make(map[int64]int64, 32)
	} else {
		clear(m.canonicalTwinByID)
	}
	// 构建同名双胞胎归一映射：同 normName 下优先选择 >= mayhemMinAugmentID 的海斗主 ID（如 54 -> 1054）。
	canonicalByNormName := make(map[string]int64, len(m.templates))
	for i := range m.templates {
		tpl := &m.templates[i]
		if tpl.id < mayhemMinAugmentID || tpl.normName == "" {
			continue
		}
		if prev, exists := canonicalByNormName[tpl.normName]; !exists || tpl.id < prev {
			canonicalByNormName[tpl.normName] = tpl.id
		}
	}
	for i := range m.templates {
		tpl := &m.templates[i]
		if tpl.id <= 0 || tpl.id >= mayhemMinAugmentID || tpl.normName == "" {
			continue
		}
		if canonID, ok := canonicalByNormName[tpl.normName]; ok && canonID >= mayhemMinAugmentID {
			m.canonicalTwinByID[tpl.id] = canonID
		} else if canonID := CanonicalizeMayhemAugmentID(tpl.id); canonID >= mayhemMinAugmentID {
			m.canonicalTwinByID[tpl.id] = canonID
		}
	}
	m.anyMissingIcon = false
	m.anyMissingUnknownKey = false
	m.anyMissingHexKey = false
	for i := range m.templates {
		tpl := &m.templates[i]
		if tpl.id < mayhemMinAugmentID || tpl.hasIcon {
			continue
		}
		m.anyMissingIcon = true
		m.missingIconByRarity[tpl.rarity] = true
		if tpl.iconKey == "" {
			m.anyMissingUnknownKey = true
			m.missingUnknownKeyByRarity[tpl.rarity] = true
		} else {
			m.missingIconKeys[tpl.iconKey] = true
			if isHex16IconKey(tpl.iconKey) {
				m.anyMissingHexKey = true
				m.missingHexKeyByRarity[tpl.rarity] = true
			}
		}
	}
}

func (m *MayhemCatalogMatcher) hasMissingIconForRarityLocked(rarity string) bool {
	if rarity == MayhemRarityUnknown {
		return m.anyMissingIcon
	}
	return m.missingIconByRarity[rarity] || m.missingIconByRarity[MayhemRarityUnknown]
}

func (m *MayhemCatalogMatcher) hasMissingUnknownKeyForRarityLocked(rarity string) bool {
	if rarity == MayhemRarityUnknown {
		return m.anyMissingUnknownKey
	}
	return m.missingUnknownKeyByRarity[rarity] || m.missingUnknownKeyByRarity[MayhemRarityUnknown]
}

func (m *MayhemCatalogMatcher) hasMissingHexKeyForRarityLocked(rarity string) bool {
	if rarity == MayhemRarityUnknown {
		return m.anyMissingHexKey
	}
	return m.missingHexKeyByRarity[rarity] || m.missingHexKeyByRarity[MayhemRarityUnknown]
}

// mayCollideWithMissingIconLocked 判断候选有图模板是否可能与词典中某个缺图条目共享同一图标：
//   - 若词典无缺图条目，直接返回 false；
//   - 若目标稀有度存在无 iconKey 的未知缺图条目，保守返回 true；
//   - 若候选条目自身无 iconKey（如手工注入或无路径 LCU 新增条目 1391），同稀有度存在任意缺图即返回 true；
//   - 若候选条目来自 LCU 动态新增（lcu: 前缀），除精确同键外若同稀有度存在哈希键缺图条目（如 3081）亦返回 true；
//   - 若候选条目为内置具名图标（如 1054/1048/1011/1326/2116），仅当其 iconKey 与某缺图条目同键（如 2009 与缺图 3055 同为 zealot）才返回 true。
func (m *MayhemCatalogMatcher) mayCollideWithMissingIconLocked(candidateID int64, queryRarity string) bool {
	if !m.anyMissingIcon {
		return false
	}
	idx, ok := m.byID[candidateID]
	if !ok {
		return m.hasMissingIconForRarityLocked(queryRarity)
	}
	tpl := &m.templates[idx]
	if m.hasMissingUnknownKeyForRarityLocked(queryRarity) || (tpl.rarity != queryRarity && m.hasMissingUnknownKeyForRarityLocked(tpl.rarity)) {
		return true
	}
	if tpl.iconKey == "" {
		return m.hasMissingIconForRarityLocked(queryRarity) || m.hasMissingIconForRarityLocked(tpl.rarity)
	}
	if m.missingIconKeys[tpl.iconKey] {
		return true
	}
	if tpl.isLCUOrigin {
		return m.hasMissingHexKeyForRarityLocked(queryRarity) || m.hasMissingHexKeyForRarityLocked(tpl.rarity)
	}
	return false
}

// mayCollideWithUnknownHexMissingIconLocked 判断候选条目是否属于无内置 IconKey 或 LCU 动态新增来源，
// 且同稀有度存在 16 位哈希键缺图条目（如 3081）：此类命中无法通过图标键排除真撞图（如 1391 冒充 3081），
// 当 OCR 可用时应在首帧直接标题确认，避免软锁推迟造成首帧错卡闪现。
func (m *MayhemCatalogMatcher) mayCollideWithUnknownHexMissingIconLocked(candidateID int64, queryRarity string) bool {
	if !m.anyMissingHexKey {
		return false
	}
	idx, ok := m.byID[candidateID]
	if !ok {
		return false
	}
	tpl := &m.templates[idx]
	if tpl.iconKey != "" && !tpl.isLCUOrigin {
		return false
	}
	return m.hasMissingHexKeyForRarityLocked(queryRarity) || m.hasMissingHexKeyForRarityLocked(tpl.rarity)
}

// TemplateCount 返回当前已加载带图标特征的模板数量。
func (m *MayhemCatalogMatcher) TemplateCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cnt := 0
	for i := range m.templates {
		if m.templates[i].hasIcon {
			cnt++
		}
	}
	return cnt
}

// CatalogSize 返回当前词典总条目数。
func (m *MayhemCatalogMatcher) CatalogSize() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.templates)
}

// CanonicalizeAugmentID 将词典或内置表中的双胞胎低 ID（如 54）统一映射为有统计的海斗主 ID（1054）。
func (m *MayhemCatalogMatcher) CanonicalizeAugmentID(id int64) int64 {
	if id <= 0 || id >= mayhemMinAugmentID {
		return id
	}
	if m != nil {
		m.mu.RLock()
		canonID := m.canonicalizeAugmentIDLocked(id)
		m.mu.RUnlock()
		return canonID
	}
	return CanonicalizeMayhemAugmentID(id)
}

func (m *MayhemCatalogMatcher) canonicalizeAugmentIDLocked(id int64) int64 {
	if id <= 0 || id >= mayhemMinAugmentID {
		return id
	}
	if canonID, ok := m.canonicalTwinByID[id]; ok && canonID >= mayhemMinAugmentID {
		return canonID
	}
	return CanonicalizeMayhemAugmentID(id)
}

// LookupName 按海克斯 ID 查询名称。
func (m *MayhemCatalogMatcher) LookupName(id int64) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	idx, ok := m.byID[id]
	if !ok {
		return "", false
	}
	return m.templates[idx].name, true
}

func prepareMayhemIconUnitVectors(vec [mayhemIconVecLen]uint8) (iUnit, gUnit [mayhemIconVecLen]float32, ok bool) {
	var raw [mayhemIconVecLen]float32
	var mean float32
	for i, b := range vec {
		v := float32(b)
		raw[i] = v
		mean += v
	}
	mean /= float32(mayhemIconVecLen)
	var sumSq float64
	for i := 0; i < mayhemIconVecLen; i++ {
		d := raw[i] - mean
		iUnit[i] = d
		sumSq += float64(d * d)
	}
	if sumSq < 1e-4 {
		return iUnit, gUnit, false
	}
	invNorm := float32(1.0 / math.Sqrt(sumSq))
	for i := 0; i < mayhemIconVecLen; i++ {
		iUnit[i] *= invNorm
	}

	// 计算 16x16 梯度幅值并做零均值 L2 归一化，提升相似剪影图标间的区分度。
	var grad [mayhemIconVecLen]float32
	var gMean float32
	for y := 0; y < mayhemIconVecSide; y++ {
		for x := 0; x < mayhemIconVecSide; x++ {
			idx := y*mayhemIconVecSide + x
			var gx, gy float32
			if x+1 < mayhemIconVecSide {
				gx = raw[idx+1] - raw[idx]
			}
			if y+1 < mayhemIconVecSide {
				gy = raw[idx+mayhemIconVecSide] - raw[idx]
			}
			mag := float32(math.Hypot(float64(gx), float64(gy)))
			grad[idx] = mag
			gMean += mag
		}
	}
	gMean /= float32(mayhemIconVecLen)
	var gSumSq float64
	for i := 0; i < mayhemIconVecLen; i++ {
		d := grad[i] - gMean
		gUnit[i] = d
		gSumSq += float64(d * d)
	}
	if gSumSq > 1e-4 {
		invG := float32(1.0 / math.Sqrt(gSumSq))
		for i := 0; i < mayhemIconVecLen; i++ {
			gUnit[i] *= invG
		}
	}
	return iUnit, gUnit, true
}

func dot256Float32(a, b *[mayhemIconVecLen]float32) float64 {
	var sum float32
	for i := 0; i < mayhemIconVecLen; i++ {
		sum += a[i] * b[i]
	}
	return float64(sum)
}

// MatchIcon 对完整模板池校验图标唯一性并结合稀有度筛选，杜绝因边框稀有度误判或子池过滤制造假唯一。
func (m *MayhemCatalogMatcher) MatchIcon(vec [mayhemIconVecLen]uint8, rarity string) MayhemIconMatchResult {
	iUnit, gUnit, ok := prepareMayhemIconUnitVectors(vec)
	if !ok {
		return MayhemIconMatchResult{}
	}
	rarity = NormalizeMayhemRarity(rarity)

	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.templates) == 0 {
		return MayhemIconMatchResult{}
	}

	// 始终先对完整模板池求最优与差值，确保任何子池结果都要接受全池校验。
	fullRes := m.matchIconPool(&iUnit, &gUnit, MayhemRarityUnknown)
	fullRes.FullPoolMargin = fullRes.Margin
	fullRes.FullPoolBestScore = fullRes.Best.Score
	fullRes.FullPoolBestID = fullRes.Best.AugmentID
	if rarity == MayhemRarityUnknown {
		fullRes.FullPoolRawUnique = fullRes.Unique
		fullRes.FullPoolUnique = fullRes.Unique && !m.mayCollideWithMissingIconLocked(fullRes.Best.AugmentID, MayhemRarityUnknown)
		fullRes.UnknownHexMissingRisk = fullRes.Unique && !fullRes.FullPoolUnique && m.mayCollideWithUnknownHexMissingIconLocked(fullRes.Best.AugmentID, MayhemRarityUnknown)
		return fullRes
	}

	subRes := m.matchIconPool(&iUnit, &gUnit, rarity)
	subRes.FullPoolMargin = fullRes.Margin
	subRes.FullPoolBestScore = fullRes.Best.Score
	subRes.FullPoolBestID = fullRes.Best.AugmentID
	subRes.Top5 = fullRes.Top5

	// 1. 全池冲突拦截：若完整模板池中存在另一稀有度的模板得分高于当前稀有度子池最优项，
	//    说明边框稀有度可能误判或图标跨稀有度强撞（如棱彩卡误判 silver 撞上白银 1204/1007/1069），
	//    严禁在错池内锁死，直接清掉唯一标记并交由标题缓存/OCR 裁决。
	if fullRes.Best.AugmentID > 0 &&
		fullRes.Best.AugmentID != subRes.Best.AugmentID &&
		fullRes.Best.Score > subRes.Best.Score+0.002 {
		fullRes.Unique = false
		fullRes.FullPoolRawUnique = false
		fullRes.FullPoolUnique = false
		fullRes.Candidates = mergeMayhemIconCandidates(fullRes.Candidates, subRes.Candidates)
		return fullRes
	}

	// 2. 若按稀有度过滤整体得分偏低而全池更高，退回全池候选并取消唯一标记。
	if subRes.Best.Score < m.cfg.IconCandidateMin && fullRes.Best.Score > subRes.Best.Score+0.05 {
		fullRes.Unique = false
		fullRes.FullPoolRawUnique = false
		fullRes.FullPoolUnique = false
		return fullRes
	}

	// 3. 若全池存在几乎同分（差值 < 0.002）的其他卡，认为图标高度碰撞，取消唯一标记转走 OCR。
	if subRes.Unique && fullRes.Margin < 0.002 && fullRes.Best.Score >= m.cfg.IconUniqueMinScore {
		subRes.Unique = false
		subRes.FullPoolRawUnique = false
		subRes.FullPoolUnique = false
		subRes.Candidates = mergeMayhemIconCandidates(fullRes.Candidates, subRes.Candidates)
		return subRes
	}

	// 4. 当本稀有度子池唯一达标（Score>=0.85, Margin>=0.032）、全池最优 ID 一致且全池仍清晰领先（Margin>=0.015 排除跨稀有度同图双胞胎），
	//    且不存在与该候选图标可能混淆的缺图条目时，标记 FullPoolUnique=true 允许直接零 OCR 硬锁；
	//    若仅 FullPoolRawUnique=true（存在可能混淆的缺图条目），允许按单帧预算先 SoftLock 即时出卡再单槽异步 OCR 复核。
	const fullPoolClearMargin = 0.015
	rawFullUnique := subRes.Unique &&
		subRes.Best.AugmentID == fullRes.Best.AugmentID &&
		(fullRes.Unique || fullRes.Margin >= fullPoolClearMargin)
	subRes.FullPoolRawUnique = rawFullUnique
	subRes.FullPoolUnique = rawFullUnique && !m.mayCollideWithMissingIconLocked(subRes.Best.AugmentID, rarity)
	subRes.UnknownHexMissingRisk = rawFullUnique && !subRes.FullPoolUnique && m.mayCollideWithUnknownHexMissingIconLocked(subRes.Best.AugmentID, rarity)
	return subRes
}

func mergeMayhemIconCandidates(a, b []MayhemMatchCandidate) []MayhemMatchCandidate {
	if len(b) == 0 {
		return a
	}
	seen := make(map[int64]bool, len(a)+len(b))
	out := make([]MayhemMatchCandidate, 0, len(a)+len(b))
	for _, c := range a {
		if c.AugmentID <= 0 || seen[c.AugmentID] {
			continue
		}
		seen[c.AugmentID] = true
		out = append(out, c)
	}
	for _, c := range b {
		if c.AugmentID <= 0 || seen[c.AugmentID] {
			continue
		}
		seen[c.AugmentID] = true
		out = append(out, c)
	}
	return out
}

func (m *MayhemCatalogMatcher) matchIconPool(iUnit, gUnit *[mayhemIconVecLen]float32, rarity string) MayhemIconMatchResult {
	const maxTop = 16
	var top [maxTop]MayhemMatchCandidate
	topN := 0

	wI := m.cfg.IconWeightIntensity
	wG := m.cfg.IconWeightGradient

	for i := range m.templates {
		tpl := &m.templates[i]
		if !tpl.hasIcon {
			continue
		}
		if rarity != MayhemRarityUnknown && tpl.rarity != MayhemRarityUnknown && tpl.rarity != rarity {
			continue
		}
		score := wI*dot256Float32(iUnit, &tpl.intensityUnit) + wG*dot256Float32(gUnit, &tpl.gradientUnit)
		canonID := m.canonicalizeAugmentIDLocked(tpl.id)
		// 同规范 ID（如双胞胎 54 与 1054）去重取较高分，防止双胞胎互相拉低 Margin。
		existingIdx := -1
		for k := 0; k < topN; k++ {
			if top[k].AugmentID == canonID {
				existingIdx = k
				break
			}
		}
		if existingIdx >= 0 {
			if score <= top[existingIdx].Score {
				continue
			}
			cand := top[existingIdx]
			cand.Score = score
			pos := existingIdx
			for pos > 0 && score > top[pos-1].Score {
				top[pos] = top[pos-1]
				pos--
			}
			top[pos] = cand
			continue
		}
		if topN == maxTop && score <= top[topN-1].Score {
			continue
		}
		candName := tpl.name
		candRarity := tpl.rarity
		if canonID != tpl.id {
			if cIdx, ok := m.byID[canonID]; ok {
				candName = m.templates[cIdx].name
				candRarity = m.templates[cIdx].rarity
			}
		}
		cand := MayhemMatchCandidate{
			AugmentID: canonID,
			Name:      candName,
			Rarity:    candRarity,
			Score:     score,
		}
		pos := topN
		if pos == maxTop {
			pos = maxTop - 1
		} else {
			topN++
		}
		for pos > 0 && score > top[pos-1].Score {
			top[pos] = top[pos-1]
			pos--
		}
		top[pos] = cand
	}

	if topN == 0 {
		return MayhemIconMatchResult{}
	}
	res := MayhemIconMatchResult{Best: top[0]}
	top5Count := mayhemMinInt(5, topN)
	res.Top5 = make([]MayhemMatchCandidate, top5Count)
	copy(res.Top5, top[:top5Count])
	if topN > 1 {
		res.Margin = top[0].Score - top[1].Score
	} else {
		res.Margin = top[0].Score
	}
	if top[0].Score >= m.cfg.IconUniqueMinScore && (topN == 1 || res.Margin >= m.cfg.IconUniqueMinMargin) {
		res.Unique = true
		res.Candidates = []MayhemMatchCandidate{top[0]}
		return res
	}
	minCand := math.Max(m.cfg.IconCandidateMin, top[0].Score-m.cfg.IconCandidateBand)
	for i := 0; i < topN; i++ {
		if top[i].Score >= minCand {
			res.Candidates = append(res.Candidates, top[i])
		}
	}
	return res
}

// MayhemTitleFingerprint 表示卡片标题文字的 256-bit 紧包围盒差分感知指纹（32x8 dHash + 宽高比）。
type MayhemTitleFingerprint struct {
	Bits    [4]uint64
	AspectQ int // round(10 * tightW / tightH)
	Valid   bool
}

// Hex 返回 64 字符十六进制指纹键（不含任何原始图像像素）。
func (f MayhemTitleFingerprint) Hex() string {
	if !f.Valid {
		return ""
	}
	var raw [32]byte
	for i := 0; i < 4; i++ {
		v := f.Bits[i]
		for b := 0; b < 8; b++ {
			raw[i*8+b] = byte(v >> uint(56-b*8))
		}
	}
	return hex.EncodeToString(raw[:])
}

// ParseMayhemTitleFingerprintHex 从十六进制字符串还原标题指纹。
func ParseMayhemTitleFingerprintHex(hexStr string, aspectQ int) (MayhemTitleFingerprint, bool) {
	raw, err := hex.DecodeString(strings.TrimSpace(hexStr))
	if err != nil || len(raw) != 32 {
		return MayhemTitleFingerprint{}, false
	}
	var fp MayhemTitleFingerprint
	for i := 0; i < 4; i++ {
		var v uint64
		for b := 0; b < 8; b++ {
			v = (v << 8) | uint64(raw[i*8+b])
		}
		fp.Bits[i] = v
	}
	fp.AspectQ = aspectQ
	fp.Valid = true
	return fp, true
}

// MayhemTitleFingerprintDistance 计算两个 256-bit 标题指纹的汉明距离。
func MayhemTitleFingerprintDistance(a, b MayhemTitleFingerprint) int {
	if !a.Valid || !b.Valid {
		return 256
	}
	return bits.OnesCount64(a.Bits[0]^b.Bits[0]) +
		bits.OnesCount64(a.Bits[1]^b.Bits[1]) +
		bits.OnesCount64(a.Bits[2]^b.Bits[2]) +
		bits.OnesCount64(a.Bits[3]^b.Bits[3])
}

// ComputeMayhemTitleFingerprint 在标题 ROI 中采用居中连通文字抠取 + 紧包围盒 32x8 dHash 提取抗光标干扰的标题指纹。
func ComputeMayhemTitleFingerprint(view MayhemPixelView, rect image.Rectangle) MayhemTitleFingerprint {
	r := rect.Intersect(view.Bounds)
	w, h := r.Dx(), r.Dy()
	if w < 16 || h < 8 || view.Empty() {
		return MayhemTitleFingerprint{}
	}
	pix := view.Pix
	stride := view.Stride
	minX, minY := view.Bounds.Min.X, view.Bounds.Min.Y
	need := (r.Max.Y-1-minY)*stride + (r.Max.X-minX)*4
	if need <= 0 || need > len(pix) {
		return MayhemTitleFingerprint{}
	}
	rOff, bOff := mayhemPixelChannelOffsets(view.Format)
	rowEnd := (r.Max.X - minX) * 4

	// 内缩垂直带避开顶部/底部悬停发光与边线残留。
	yLo := r.Min.Y + mayhemRoundInt(0.14*float64(h))
	yHi := r.Min.Y + mayhemRoundInt(0.86*float64(h))
	if yHi <= yLo+4 {
		yLo, yHi = r.Min.Y, r.Max.Y
	}

	// 栈上抽样计算背景基线（p15）与最大文字亮度。
	var samples [256]float64
	sCount := 0
	maxL := 0.0
	stepX := mayhemMaxInt(1, w/32)
	stepY := mayhemMaxInt(1, (yHi-yLo)/8)
	for y := yLo; y < yHi && sCount < len(samples); y += stepY {
		rowBase := (y - minY) * stride
		row := pix[rowBase : rowBase+rowEnd]
		for x := r.Min.X; x < r.Max.X && sCount < len(samples); x += stepX {
			o := (x - minX) * 4
			l := float64(299*int(row[o+rOff])+587*int(row[o+1])+114*int(row[o+bOff])) * 0.001
			samples[sCount] = l
			sCount++
			if l > maxL {
				maxL = l
			}
		}
	}
	if sCount < 8 {
		return MayhemTitleFingerprint{}
	}
	bg := quickSelectFloat64(samples[:sCount], sCount/7)
	if maxL-bg < 65.0 {
		return MayhemTitleFingerprint{} // 无有效亮色文字（空框或烟雾/黑框遮蔽）
	}
	thr := bg + math.Max(48.0, 0.42*(maxL-bg))
	thr1000 := int(math.Ceil(thr*1000.0 - 1e-9))

	// 列投影（栈上固定数组，支持最高 1024px 宽标题 ROI，超大宽步进降采样）。
	// 当 colStep==1 且高度 <=64 时同步填充栈定位图，直接免除第 2 遍全区域像素扫描计算紧包围盒。
	var colCnt [1024]uint16
	colStep := 1
	if w > len(colCnt) {
		colStep = (w + len(colCnt) - 1) / len(colCnt)
	}
	numCols := (w + colStep - 1) / colStep
	bandH := yHi - yLo
	useBrightBits := colStep == 1 && bandH <= 64
	var brightBits [64][16]uint64
	startByteX := (r.Min.X - minX) * 4
	colStepBytes := colStep * 4
	for y := yLo; y < yHi; y++ {
		rowBase := (y - minY) * stride
		row := pix[rowBase : rowBase+rowEnd]
		ry := y - yLo
		if useBrightBits {
			o := startByteX
			for cx := 0; cx < numCols; cx++ {
				if 299*int(row[o+rOff])+587*int(row[o+1])+114*int(row[o+bOff]) >= thr1000 {
					colCnt[cx]++
					brightBits[ry][cx>>6] |= 1 << uint(cx&63)
				}
				o += 4
			}
		} else {
			o := startByteX
			for cx := 0; cx < numCols; cx++ {
				if 299*int(row[o+rOff])+587*int(row[o+1])+114*int(row[o+bOff]) >= thr1000 {
					colCnt[cx]++
				}
				o += colStepBytes
			}
		}
	}

	// 标题严格水平居中：从中心点向左右扩展，遇到超过 0.75 倍字高的空白即截断（切掉偏离文字的鼠标光标）。
	minColPixels := uint16(2)
	if bandH < 14 {
		minColPixels = 1
	}
	maxGapCols := mayhemMaxInt(4, mayhemRoundInt(0.75*float64(bandH)/float64(colStep)))
	mid := numCols / 2
	seed := -1
	for d := 0; d <= numCols/4; d++ {
		if mid+d < numCols && colCnt[mid+d] >= minColPixels {
			seed = mid + d
			break
		}
		if mid-d >= 0 && colCnt[mid-d] >= minColPixels {
			seed = mid - d
			break
		}
	}
	if seed < 0 {
		return MayhemTitleFingerprint{}
	}
	minC, maxC := seed, seed
	gap := 0
	for cx := seed - 1; cx >= 0; cx-- {
		if colCnt[cx] >= minColPixels {
			minC = cx
			gap = 0
		} else {
			gap++
			if gap > maxGapCols {
				break
			}
		}
	}
	gap = 0
	for cx := seed + 1; cx < numCols; cx++ {
		if colCnt[cx] >= minColPixels {
			maxC = cx
			gap = 0
		} else {
			gap++
			if gap > maxGapCols {
				break
			}
		}
	}

	tightMinX := r.Min.X + minC*colStep
	tightMaxX := mayhemMinInt(r.Max.X-1, r.Min.X+(maxC+1)*colStep-1)
	tightMinY, tightMaxY := yHi, yLo
	if useBrightBits {
		wLo, wHi := minC>>6, maxC>>6
		loMask := ^uint64(0) << uint(minC&63)
		hiMask := ^uint64(0) >> uint(63-(maxC&63))
		needCnt := int(minColPixels)
		for ry := 0; ry < bandH; ry++ {
			cnt := 0
			if wLo == wHi {
				cnt = bits.OnesCount64(brightBits[ry][wLo] & loMask & hiMask)
			} else {
				cnt = bits.OnesCount64(brightBits[ry][wLo] & loMask)
				for wi := wLo + 1; wi < wHi && cnt < needCnt; wi++ {
					cnt += bits.OnesCount64(brightBits[ry][wi])
				}
				if cnt < needCnt {
					cnt += bits.OnesCount64(brightBits[ry][wHi] & hiMask)
				}
			}
			if cnt >= needCnt {
				y := yLo + ry
				if y < tightMinY {
					tightMinY = y
				}
				if y > tightMaxY {
					tightMaxY = y
				}
			}
		}
	} else {
		needCnt := int(minColPixels)
		for y := yLo; y < yHi; y++ {
			rowBase := (y - minY) * stride
			row := pix[rowBase : rowBase+rowEnd]
			cnt := 0
			for x := tightMinX; x <= tightMaxX; x++ {
				o := (x - minX) * 4
				if 299*int(row[o+rOff])+587*int(row[o+1])+114*int(row[o+bOff]) >= thr1000 {
					cnt++
					if cnt >= needCnt {
						break
					}
				}
			}
			if cnt >= needCnt {
				if y < tightMinY {
					tightMinY = y
				}
				if y > tightMaxY {
					tightMaxY = y
				}
			}
		}
	}
	tightW := tightMaxX - tightMinX + 1
	tightH := tightMaxY - tightMinY + 1
	if tightW < 8 || tightH < 5 {
		return MayhemTitleFingerprint{}
	}

	const cols, rows = 33, 8
	var grid [rows][cols]float64
	bw := float64(tightW) / float64(cols)
	bh := float64(tightH) / float64(rows)
	var xs0, xs1 [cols]int
	for gx := 0; gx < cols; gx++ {
		sx0 := tightMinX + int(math.Floor(float64(gx)*bw))
		sx1 := tightMinX + int(math.Ceil(float64(gx+1)*bw))
		if sx1 <= sx0 {
			sx1 = sx0 + 1
		}
		if sx1 > tightMaxX+1 {
			sx1 = tightMaxX + 1
		}
		xs0[gx] = (sx0 - minX) * 4
		xs1[gx] = (sx1 - minX) * 4
	}
	bg1000 := int(math.Round(bg * 1000.0))
	for gy := 0; gy < rows; gy++ {
		sy0 := tightMinY + int(math.Floor(float64(gy)*bh))
		sy1 := tightMinY + int(math.Ceil(float64(gy+1)*bh))
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		if sy1 > tightMaxY+1 {
			sy1 = tightMaxY + 1
		}
		for gx := 0; gx < cols; gx++ {
			ox0, ox1 := xs0[gx], xs1[gx]
			sum := 0
			cnt := 0
			for y := sy0; y < sy1; y++ {
				rowBase := (y - minY) * stride
				row := pix[rowBase : rowBase+rowEnd]
				for ox := ox0; ox < ox1; ox += 4 {
					l := 299*int(row[ox+rOff]) + 587*int(row[ox+1]) + 114*int(row[ox+bOff]) - bg1000
					if l > 0 {
						sum += l
					}
					cnt++
				}
			}
			if cnt > 0 {
				grid[gy][gx] = float64(sum) / float64(cnt)
			}
		}
	}

	out := MayhemTitleFingerprint{
		AspectQ: mayhemRoundInt(10.0 * float64(tightW) / float64(tightH)),
		Valid:   true,
	}
	bitIdx := 0
	for gy := 0; gy < rows; gy++ {
		for gx := 0; gx < cols-1; gx++ {
			if grid[gy][gx] > grid[gy][gx+1] {
				out.Bits[bitIdx/64] |= 1 << uint(bitIdx%64)
			}
			bitIdx++
		}
	}
	return out
}

type mayhemTitleCacheItem struct {
	fp          MayhemTitleFingerprint
	hexKey      string
	augmentID   int64
	rarity      string
	lastUsed    uint64
	sessionOnly bool // 仅内存会话级去重条目，不导出落盘以保持磁盘指纹库高纯度
}

// MayhemTitleCache 为有界 LRU 标题指纹缓存（上限 512 条 / 128 KiB），仅内存维护与 JSON 序列化，不直接操作磁盘。
type MayhemTitleCache struct {
	mu      sync.Mutex
	maxSize int
	clock   uint64
	items   []mayhemTitleCacheItem
}

// NewMayhemTitleCache 创建有界标题指纹缓存。
func NewMayhemTitleCache(maxSize int) *MayhemTitleCache {
	if maxSize <= 0 || maxSize > MayhemTitleCacheMaxEntries {
		maxSize = MayhemTitleCacheMaxEntries
	}
	return &MayhemTitleCache{
		maxSize: maxSize,
		items:   make([]mayhemTitleCacheItem, 0, mayhemMinInt(maxSize, 64)),
	}
}

// Len 返回当前缓存条目数。
func (c *MayhemTitleCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

// Put 写入或更新一条标题指纹到海克斯 ID 的映射（可持久化，拒绝 ID < 1000 的非海斗条目），超上限时按 LRU 淘汰最久未用项。
func (c *MayhemTitleCache) Put(fp MayhemTitleFingerprint, augmentID int64, rarity string) {
	if !fp.Valid || augmentID < mayhemMinAugmentID {
		return
	}
	hexKey := fp.Hex()
	rarity = NormalizeMayhemRarity(rarity)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(fp, hexKey, augmentID, rarity, false)
}

// PutSession 写入仅在当前进程内存生效的会话级标题去重映射（拒绝 ID < 1000 的非海斗条目），不随 ExportEntries/MarshalJSON 落盘。
func (c *MayhemTitleCache) PutSession(fp MayhemTitleFingerprint, augmentID int64, rarity string) {
	if !fp.Valid || augmentID < mayhemMinAugmentID {
		return
	}
	hexKey := fp.Hex()
	rarity = NormalizeMayhemRarity(rarity)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(fp, hexKey, augmentID, rarity, true)
}

func (c *MayhemTitleCache) putLocked(fp MayhemTitleFingerprint, hexKey string, augmentID int64, rarity string, sessionOnly bool) {
	c.clock++
	for i := range c.items {
		if c.items[i].hexKey == hexKey {
			keepPersistent := !c.items[i].sessionOnly && c.items[i].augmentID == augmentID
			c.items[i].augmentID = augmentID
			c.items[i].rarity = rarity
			c.items[i].fp = fp
			c.items[i].lastUsed = c.clock
			if !keepPersistent {
				c.items[i].sessionOnly = sessionOnly
			}
			return
		}
	}
	if len(c.items) >= c.maxSize {
		evictIdx := 0
		for i := 1; i < len(c.items); i++ {
			if c.items[i].lastUsed < c.items[evictIdx].lastUsed {
				evictIdx = i
			}
		}
		c.items[evictIdx] = mayhemTitleCacheItem{
			fp:          fp,
			hexKey:      hexKey,
			augmentID:   augmentID,
			rarity:      rarity,
			lastUsed:    c.clock,
			sessionOnly: sessionOnly,
		}
		return
	}
	c.items = append(c.items, mayhemTitleCacheItem{
		fp:          fp,
		hexKey:      hexKey,
		augmentID:   augmentID,
		rarity:      rarity,
		lastUsed:    c.clock,
		sessionOnly: sessionOnly,
	})
}

// Lookup 在缓存中检索最匹配指纹（支持精确与可控汉明近邻匹配，若给定 allowedIDs 则仅匹配候选集以防误命中）。
func (c *MayhemTitleCache) Lookup(
	fp MayhemTitleFingerprint,
	rarity string,
	allowedIDs []int64,
	maxHamming int,
	maxAspectDelta int,
) (augmentID int64, confidence float64, ok bool) {
	if !fp.Valid {
		return 0, 0, false
	}
	rarity = NormalizeMayhemRarity(rarity)
	if maxHamming <= 0 {
		maxHamming = 34
	}
	if maxAspectDelta <= 0 {
		maxAspectDelta = 4
	}
	allowed := func(id int64) bool {
		if len(allowedIDs) == 0 {
			return true
		}
		for _, a := range allowedIDs {
			if a == id {
				return true
			}
		}
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	bestIdx := -1
	bestDist := maxHamming + 1
	secondOtherDist := 256
	for i := range c.items {
		it := &c.items[i]
		// 过滤历史或异常残留的斗魂竞技场（ID < 1000）条目，防止无 allowedIDs 补查误命中脏数据。
		if it.augmentID < mayhemMinAugmentID {
			continue
		}
		if !allowed(it.augmentID) {
			continue
		}
		if rarity != MayhemRarityUnknown && it.rarity != MayhemRarityUnknown && it.rarity != rarity {
			continue
		}
		ad := fp.AspectQ - it.fp.AspectQ
		if ad < 0 {
			ad = -ad
		}
		if ad > maxAspectDelta {
			continue
		}
		d := MayhemTitleFingerprintDistance(fp, it.fp)
		if d < bestDist {
			if bestIdx >= 0 && c.items[bestIdx].augmentID != it.augmentID && bestDist < secondOtherDist {
				secondOtherDist = bestDist
			}
			bestDist = d
			bestIdx = i
		} else if bestIdx >= 0 && c.items[bestIdx].augmentID != it.augmentID && d < secondOtherDist {
			secondOtherDist = d
		}
	}
	if bestIdx < 0 || bestDist > maxHamming {
		return 0, 0, false
	}
	// 若存在极近的不同海克斯指纹竞争，拒绝模糊命中以守住准确性红线。
	if secondOtherDist <= maxHamming && secondOtherDist-bestDist < 10 {
		return 0, 0, false
	}
	c.clock++
	c.items[bestIdx].lastUsed = c.clock
	conf := 1.0
	if bestDist > 12 {
		conf = 1.0 - 0.10*float64(bestDist-12)/float64(mayhemMaxInt(1, maxHamming-12))
	}
	return c.items[bestIdx].augmentID, conf, true
}

// ExportEntries 导出当前可持久化缓存条目（跳过会话级临时条目与 ID < 1000 的非海斗条目），供协议下发或主后端落盘。
func (c *MayhemTitleCache) ExportEntries() []MayhemTitleCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]MayhemTitleCacheEntry, 0, len(c.items))
	for _, it := range c.items {
		if it.sessionOnly || it.augmentID < mayhemMinAugmentID {
			continue
		}
		out = append(out, MayhemTitleCacheEntry{
			Fingerprint: it.hexKey,
			AspectQ:     it.fp.AspectQ,
			AugmentID:   it.augmentID,
			Rarity:      it.rarity,
		})
	}
	return out
}

// ImportEntries 批量导入标题指纹条目（忽略非法条目与 ID < 1000 的非海斗脏条目，并受 maxSize 上限保护，单次持锁原子生效）。
func (c *MayhemTitleCache) ImportEntries(entries []MayhemTitleCacheEntry, replace bool) {
	type parsedEntry struct {
		fp        MayhemTitleFingerprint
		hexKey    string
		augmentID int64
		rarity    string
	}
	parsed := make([]parsedEntry, 0, len(entries))
	for _, e := range entries {
		fp, ok := ParseMayhemTitleFingerprintHex(e.Fingerprint, e.AspectQ)
		if !ok || e.AugmentID < mayhemMinAugmentID {
			continue
		}
		parsed = append(parsed, parsedEntry{
			fp:        fp,
			hexKey:    fp.Hex(),
			augmentID: e.AugmentID,
			rarity:    NormalizeMayhemRarity(e.Rarity),
		})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if replace {
		c.items = c.items[:0]
	}
	for _, p := range parsed {
		c.putLocked(p.fp, p.hexKey, p.augmentID, p.rarity, false)
	}
}

// MarshalJSON 将标题指纹缓存序列化为受 128 KiB 保护的 JSON。
func (c *MayhemTitleCache) MarshalJSON() ([]byte, error) {
	entries := c.ExportEntries()
	payload := struct {
		Version int                     `json:"version"`
		Entries []MayhemTitleCacheEntry `json:"entries"`
	}{
		Version: 1,
		Entries: entries,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if len(data) > MayhemTitleCacheMaxBytes {
		return nil, errors.New("mayhem title cache exceeds 128 KiB limit")
	}
	return data, nil
}

// UnmarshalJSON 反序列化标题指纹缓存（强校验 ≤128 KiB）。
func (c *MayhemTitleCache) UnmarshalJSON(data []byte) error {
	if len(data) > MayhemTitleCacheMaxBytes {
		return errors.New("mayhem title cache payload exceeds 128 KiB limit")
	}
	var payload struct {
		Version int                     `json:"version"`
		Entries []MayhemTitleCacheEntry `json:"entries"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	c.ImportEntries(payload.Entries, true)
	return nil
}

// NormalizeMayhemAugmentName 归一化海克斯名称（去空白/标点/感叹号、全角转半角、异体字归一化、转小写），提升 OCR 鲁棒性。
func NormalizeMayhemAugmentName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0 // 全角 ASCII 转半角
		}
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		// R332 T18：归一化 WinRT OCR 识别简中时偶发的日文/异体字（如「快歩」→「快步」）。
		switch r {
		case '歩':
			r = '步'
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// normalizeMayhemAugmentNameKeepPunct 归一化海克斯名称但保留标点与符号（去空白、全角转半角、异体字归一化、转小写）。
// 专用于去标点后为空的纯标点目录名（如 1424「？？？」）精确匹配，以及判断单字目录项原名是否带感叹号（如 2111「邦！」）。
func normalizeMayhemAugmentNameKeepPunct(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0 // 全角 ASCII 转半角（含 ！->!、？->?）
		}
		if unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '歩':
			r = '步'
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// stripMayhemOCRSkillKeyPrefix 剥离英雄专属海克斯卡 OCR 偶发带入的前导技能键位标记（如 "[W]快步"、"【Q】 快步"）。
func stripMayhemOCRSkillKeyPrefix(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	runes := []rune(s)
	if len(runes) < 4 {
		return raw, false
	}
	open := runes[0]
	var wantClose rune
	switch open {
	case '[':
		wantClose = ']'
	case '【':
		wantClose = '】'
	case '(':
		wantClose = ')'
	case '（':
		wantClose = '）'
	default:
		return raw, false
	}
	// 允许括号内为单个技能键字母（Q/W/E/R/P，兼容大小写与前后空白）。
	idx := 1
	for idx < len(runes) && unicode.IsSpace(runes[idx]) {
		idx++
	}
	if idx >= len(runes) {
		return raw, false
	}
	key := unicode.ToUpper(runes[idx])
	if key != 'Q' && key != 'W' && key != 'E' && key != 'R' && key != 'P' {
		return raw, false
	}
	idx++
	for idx < len(runes) && unicode.IsSpace(runes[idx]) {
		idx++
	}
	if idx >= len(runes) || runes[idx] != wantClose {
		return raw, false
	}
	rest := strings.TrimSpace(string(runes[idx+1:]))
	if rest == "" {
		return raw, false
	}
	return rest, true
}

// mayhemCardSubTagSuffixes 为海克斯卡片标题正下方可能被 OCR 连带读入的已知中文副标签集合。
// 仅在剥离后与词典标题「完全一致且唯一」时生效，绝不放宽模糊匹配门槛。
// 长标签置前，覆盖真实卡片上出现的单标签与双标签组合（如「伤害」「复原力」「任务」「综合」「速度」「功能」）。
var mayhemCardSubTagSuffixes = []string{
	"复原力",
	"伤害", "任务",
	"综合", "速度", "功能", "通用", "攻击", "防御", "法术",
	"治疗", "护盾", "控制", "冷却", "增益", "坦克", "射手",
	"刺客", "法师", "战士", "辅助",
}

// mayhemStripOCRSubTagSuffixCandidates 依次尝试剥离 1~2 个尾部已知副标签（覆盖单标签与真实双标签如「伤害 任务」「伤害 功能」）。
// 仅返回剥离后非空的候选串，后续交由精确唯一匹配校验，避免误剥正常海克斯原名。
func mayhemStripOCRSubTagSuffixCandidates(s string) []string {
	var out []string
	seen := make(map[string]bool, 4)
	appendUnique := func(v string) {
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
	}
	for _, tag1 := range mayhemCardSubTagSuffixes {
		if !strings.HasSuffix(s, tag1) {
			continue
		}
		t1 := strings.TrimSuffix(s, tag1)
		if t1 == "" {
			continue
		}
		appendUnique(t1)
		// 支持双副标签连读（如「威能之追求伤害任务」->「威能之追求伤害」->「威能之追求」）。
		for _, tag2 := range mayhemCardSubTagSuffixes {
			if !strings.HasSuffix(t1, tag2) {
				continue
			}
			t2 := strings.TrimSuffix(t1, tag2)
			if t2 != "" {
				appendUnique(t2)
			}
		}
	}
	return out
}

// stripMayhemOCRExclamationConfusableSuffix 处理单字带感叹号海克斯（如 2111「邦！」）
// 在 OCR 中感叹号被误读为 1 / l / I / 丨 形成的 2 字符文本（归一化后末尾为 1/l/i/丨）。
func stripMayhemOCRExclamationConfusableSuffix(norm string) (string, bool) {
	runes := []rune(norm)
	if len(runes) != 2 {
		return "", false
	}
	switch runes[1] {
	case '1', 'l', 'i', '丨':
		return string(runes[:1]), true
	default:
		return "", false
	}
}

// mayhemOCRConfusableCost 返回两个汉字/字符的 OCR 替换代价：相同为 0，常见形近易混字为 0.35，其余为 1.0。
func mayhemOCRConfusableCost(a, b rune) float64 {
	if a == b {
		return 0
	}
	if a > b {
		a, b = b, a
	}
	switch [2]rune{a, b} {
	case [2]rune{'进', '迸'}, [2]rune{'己', '已'}, [2]rune{'已', '巳'}, [2]rune{'己', '巳'},
		[2]rune{'士', '土'}, [2]rune{'日', '曰'}, [2]rune{'未', '末'}, [2]rune{'大', '太'},
		[2]rune{'人', '入'}, [2]rune{'刀', '力'}, [2]rune{'千', '干'}, [2]rune{'王', '玉'},
		[2]rune{'拔', '拨'}, [2]rune{'冶', '治'}, [2]rune{'拆', '折'}, [2]rune{'钓', '钩'},
		[2]rune{'竞', '竟'}, [2]rune{'辩', '辨'}, [2]rune{'即', '既'}, [2]rune{'幻', '幼'}:
		return 0.35
	}
	return 1.0
}

// MayhemNameSimilarity 计算 OCR 文本与词典海克斯名称的模糊相似度（[0, 1]）。
func MayhemNameSimilarity(ocrText, dictName string) float64 {
	a := []rune(NormalizeMayhemAugmentName(ocrText))
	b := []rune(NormalizeMayhemAugmentName(dictName))
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	if len(a) == len(b) {
		same := true
		for i := range a {
			if a[i] != b[i] {
				same = false
				break
			}
		}
		if same {
			return 1.0
		}
	}
	// 加权 Levenshtein 距离（行滚动，极短标题通常 <= 12 字，栈上小缓冲即可）。
	const maxRunes = 32
	if len(a) > maxRunes {
		a = a[:maxRunes]
	}
	if len(b) > maxRunes {
		b = b[:maxRunes]
	}
	var prev [maxRunes + 1]float64
	var curr [maxRunes + 1]float64
	for j := 0; j <= len(b); j++ {
		prev[j] = float64(j)
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = float64(i)
		for j := 1; j <= len(b); j++ {
			cost := mayhemOCRConfusableCost(a[i-1], b[j-1])
			del := prev[j] + 1.0
			ins := curr[j-1] + 1.0
			sub := prev[j-1] + cost
			best := del
			if ins < best {
				best = ins
			}
			if sub < best {
				best = sub
			}
			curr[j] = best
		}
		prev, curr = curr, prev
	}
	dist := prev[len(b)]
	maxLen := float64(mayhemMaxInt(len(a), len(b)))
	editSim := math.Max(0, 1.0-dist/maxLen)

	// 辅助字符集合重合度（对抗 OCR 少字/多噪点字符）。
	common := 0
	var used [maxRunes]bool
	for _, ra := range a {
		for j, rb := range b {
			if !used[j] && mayhemOCRConfusableCost(ra, rb) <= 0.35 {
				used[j] = true
				common++
				break
			}
		}
	}
	overlapSim := 2.0 * float64(common) / float64(len(a)+len(b))
	return 0.72*editSim + 0.28*overlapSim
}

// MatchOCRText 将 OCR 识别文本与词典模糊匹配（可选限定在图标碰撞候选集与稀有度范围内）。
func (m *MayhemCatalogMatcher) MatchOCRText(
	ocrText string,
	rarity string,
	iconCandidates []MayhemMatchCandidate,
) (best MayhemMatchCandidate, margin float64, textSim float64) {
	// 若 OCR 偶发带入英雄技能键前缀（如 "[W]快步"、"[Q]邦！"），先剥离再归一化。
	cleanedText, strippedPrefix := stripMayhemOCRSkillKeyPrefix(ocrText)
	norm := NormalizeMayhemAugmentName(cleanedText)
	punctNorm := normalizeMayhemAugmentNameKeepPunct(cleanedText)
	rarity = NormalizeMayhemRarity(rarity)

	m.mu.RLock()
	defer m.mu.RUnlock()

	// 同名同分时优先海斗命名空间（ID >= 1000），避免残留 Arena 同名项抢占或抵消 margin。
	preferSameName := func(curID, prevID int64) bool {
		return curID >= mayhemMinAugmentID && prevID < mayhemMinAugmentID
	}

	// R344 P3：归一化后不足 2 个字的单字目录名（如 2111「邦！」）专用精确匹配通道。
	// 严格限定在同稀有度、海斗命名空间（ID >= 1000）内且唯一命中，不依赖图标、不放宽模糊门槛。
	findShortExactUnique := func(targetNorm string, requireExclamation bool) (MayhemMatchCandidate, float64, bool) {
		if rarity == MayhemRarityUnknown || len([]rune(targetNorm)) != 1 {
			return MayhemMatchCandidate{}, 0, false
		}
		var found MayhemMatchCandidate
		var uniqueID int64
		hasExclamation := false
		for i := range m.templates {
			tpl := &m.templates[i]
			if tpl.rarity != rarity || len(tpl.normRunes) != 1 || tpl.normName != targetNorm {
				continue
			}
			canonID := m.canonicalizeAugmentIDLocked(tpl.id)
			if canonID < mayhemMinAugmentID {
				continue
			}
			if uniqueID == 0 {
				uniqueID = canonID
				found = MayhemMatchCandidate{
					AugmentID: canonID,
					Name:      tpl.name,
					Rarity:    tpl.rarity,
					Score:     1.0,
				}
				hasExclamation = strings.ContainsRune(tpl.punctNormName, '!')
			} else if uniqueID != canonID {
				// 同稀有度下存在多个不同规范海斗 ID 共享同一单字归一化名：拒绝猜测。
				return MayhemMatchCandidate{}, 0, false
			} else if strings.ContainsRune(tpl.punctNormName, '!') {
				hasExclamation = true
			}
		}
		if uniqueID == 0 {
			return MayhemMatchCandidate{}, 0, false
		}
		if requireExclamation && !hasExclamation {
			return MayhemMatchCandidate{}, 0, false
		}
		return found, 1.0, true
	}

	// R344 P3：去标点后为空的纯标点目录名（如 1424「？？？」）专用精确匹配通道。
	// 使用保留标点并统一全角/半角后的原文，严格限定在同稀有度、海斗命名空间（ID >= 1000）内且唯一命中。
	findPunctExactUnique := func(targetPunct string) (MayhemMatchCandidate, float64, bool) {
		if rarity == MayhemRarityUnknown || targetPunct == "" || NormalizeMayhemAugmentName(targetPunct) != "" {
			return MayhemMatchCandidate{}, 0, false
		}
		var found MayhemMatchCandidate
		var uniqueID int64
		for i := range m.templates {
			tpl := &m.templates[i]
			if tpl.rarity != rarity || tpl.normName != "" || tpl.punctNormName != targetPunct {
				continue
			}
			canonID := m.canonicalizeAugmentIDLocked(tpl.id)
			if canonID < mayhemMinAugmentID {
				continue
			}
			if uniqueID == 0 {
				uniqueID = canonID
				found = MayhemMatchCandidate{
					AugmentID: canonID,
					Name:      tpl.name,
					Rarity:    tpl.rarity,
					Score:     1.0,
				}
			} else if uniqueID != canonID {
				// 同稀有度下存在多个纯标点同名海斗 ID：拒绝猜测。
				return MayhemMatchCandidate{}, 0, false
			}
		}
		if uniqueID == 0 {
			return MayhemMatchCandidate{}, 0, false
		}
		return found, 1.0, true
	}

	// 1. 去标点后为空时，仅尝试纯标点目录名精确通道（如 1424「？？？」），不进入模糊匹配。
	if norm == "" {
		if cand, mg, ok := findPunctExactUnique(punctNorm); ok {
			return cand, mg, 1.0
		}
		if strippedPrefix {
			if cand, mg, ok := findPunctExactUnique(normalizeMayhemAugmentNameKeepPunct(ocrText)); ok {
				return cand, mg, 1.0
			}
		}
		return MayhemMatchCandidate{}, 0, 0
	}

	// 2. 归一化后仅 1 个字时，先尝试同稀有度单字精确唯一通道（如 2111「邦！」）；
	//    未命中时仅当图标给出高分难分候选组才在组内做受限特有字符消歧，绝不放宽全局模糊匹配。
	if len([]rune(norm)) < 2 {
		if cand, mg, ok := findShortExactUnique(norm, false); ok {
			return cand, mg, 1.0
		}
		if cand, mg, sim, ok := m.matchRestrictedIconGroupLocked(norm, rarity, iconCandidates); ok {
			return cand, mg, sim
		}
		return MayhemMatchCandidate{}, 0, 0
	}

	// R332 T18：标题 OCR 与目录名「完全一致且唯一」时，图标不一致不得否决。
	// 先在当前稀有度内查找精确唯一命中，未命中再查全池；仅匹配海斗命名空间（ID >= 1000）。
	findExactUnique := func(targetNorm string) (MayhemMatchCandidate, float64, bool) {
		lookup := func(filterRarity string) (MayhemMatchCandidate, float64, bool) {
			var found MayhemMatchCandidate
			var uniqueID int64
			for i := range m.templates {
				tpl := &m.templates[i]
				if filterRarity != MayhemRarityUnknown && tpl.rarity != MayhemRarityUnknown && tpl.rarity != filterRarity {
					continue
				}
				if tpl.normName != targetNorm {
					continue
				}
				canonID := m.canonicalizeAugmentIDLocked(tpl.id)
				if canonID < mayhemMinAugmentID {
					continue
				}
				if uniqueID == 0 {
					uniqueID = canonID
					found = MayhemMatchCandidate{
						AugmentID: canonID,
						Name:      tpl.name,
						Rarity:    tpl.rarity,
						Score:     1.0,
					}
				} else if uniqueID != canonID {
					// 同稀有度/同池存在多个不同规范海斗 ID 共享同一名称：不视为唯一，交回后续融合判别。
					return MayhemMatchCandidate{}, 0, false
				}
			}
			if uniqueID == 0 {
				return MayhemMatchCandidate{}, 0, false
			}
			// 计算次佳不同名条目的相似度以给出真实 margin。
			secondSim := 0.0
			for i := range m.templates {
				tpl := &m.templates[i]
				if filterRarity != MayhemRarityUnknown && tpl.rarity != MayhemRarityUnknown && tpl.rarity != filterRarity {
					continue
				}
				if tpl.normName == targetNorm {
					continue
				}
				if sim := MayhemNameSimilarity(targetNorm, tpl.normName); sim > secondSim {
					secondSim = sim
				}
			}
			return found, 1.0 - secondSim, true
		}
		if rarity != MayhemRarityUnknown {
			if c, mg, ok := lookup(rarity); ok {
				return c, mg, true
			}
		}
		return lookup(MayhemRarityUnknown)
	}

	if exactCand, exactMargin, ok := findExactUnique(norm); ok {
		return exactCand, exactMargin, 1.0
	}
	// 处理单字带感叹号目录项被 OCR 误读感叹号为 1/l/I/丨（如 "邦1"、"邦l"、"邦I"、"邦丨"）。
	if shortBase, ok := stripMayhemOCRExclamationConfusableSuffix(norm); ok {
		if exactCand, exactMargin, ok := findShortExactUnique(shortBase, true); ok {
			return exactCand, exactMargin, 1.0
		}
	}
	// 若 OCR 连带读入标题正下方 1~2 个已知副标签（如「快步综合」「邦！伤害」「邦1伤害」「？？？功能」「威能之追求伤害任务」），
	// 仅在剥离副标签后精确唯一命中时采纳，绝不放宽模糊门槛。
	for _, noTagPunct := range mayhemStripOCRSubTagSuffixCandidates(punctNorm) {
		if exactCand, exactMargin, ok := findPunctExactUnique(noTagPunct); ok {
			return exactCand, exactMargin, 1.0
		}
	}
	for _, noTagNorm := range mayhemStripOCRSubTagSuffixCandidates(norm) {
		if len([]rune(noTagNorm)) >= 2 {
			if exactCand, exactMargin, ok := findExactUnique(noTagNorm); ok {
				return exactCand, exactMargin, 1.0
			}
			if shortBase, ok := stripMayhemOCRExclamationConfusableSuffix(noTagNorm); ok {
				if exactCand, exactMargin, ok := findShortExactUnique(shortBase, true); ok {
					return exactCand, exactMargin, 1.0
				}
			}
		} else {
			if exactCand, exactMargin, ok := findShortExactUnique(noTagNorm, false); ok {
				return exactCand, exactMargin, 1.0
			}
		}
	}

	var bestScore, secondScore float64
	var bestCand MayhemMatchCandidate
	var bestNormName string
	var bestTextSim float64

	if len(iconCandidates) > 0 {
		type scoredIconCand struct {
			cand     MayhemMatchCandidate
			normName string
			score    float64
			sim      float64
		}
		scored := make([]scoredIconCand, 0, len(iconCandidates))
		for _, ic := range iconCandidates {
			idx, ok := m.byID[ic.AugmentID]
			if !ok {
				continue
			}
			tpl := &m.templates[idx]
			// 归一化不足 2 字的目录项仅走上方精确唯一通道，不参与普通模糊匹配。
			if len(tpl.normRunes) < 2 {
				continue
			}
			sim := MayhemNameSimilarity(norm, tpl.normName)
			fused := 0.35*clamp01(ic.Score) + 0.65*sim
			sc := scoredIconCand{
				cand: MayhemMatchCandidate{
					AugmentID: ic.AugmentID,
					Name:      tpl.name,
					Rarity:    tpl.rarity,
					Score:     fused,
				},
				normName: tpl.normName,
				score:    fused,
				sim:      sim,
			}
			scored = append(scored, sc)
			if fused > bestScore+1e-9 || (bestCand.AugmentID > 0 && math.Abs(fused-bestScore) <= 1e-9 && tpl.normName == bestNormName && preferSameName(ic.AugmentID, bestCand.AugmentID)) {
				bestScore = fused
				bestCand = sc.cand
				bestNormName = tpl.normName
				bestTextSim = sim
			}
		}
		for _, sc := range scored {
			if sc.normName == bestNormName {
				continue
			}
			if sc.score > secondScore {
				secondScore = sc.score
			}
		}
	}

	// 兜底：在同稀有度（或全词典）中检索，兼容 LCU 图标未收录、徽标遮挡错认或新版新海克斯。
	scanPool := func(filterRarity string) (cand MayhemMatchCandidate, marginVal float64, simVal float64) {
		var bScore, sScore, bTextSim float64
		var bCand MayhemMatchCandidate
		var bNormName string
		for i := range m.templates {
			tpl := &m.templates[i]
			if len(tpl.normRunes) < 2 {
				continue
			}
			if filterRarity != MayhemRarityUnknown && tpl.rarity != MayhemRarityUnknown && tpl.rarity != filterRarity {
				continue
			}
			sim := MayhemNameSimilarity(norm, tpl.normName)
			canonID := m.canonicalizeAugmentIDLocked(tpl.id)
			if sim > bScore+1e-9 || (bCand.AugmentID > 0 && math.Abs(sim-bScore) <= 1e-9 && tpl.normName == bNormName && preferSameName(canonID, bCand.AugmentID)) {
				bScore = sim
				bCand = MayhemMatchCandidate{
					AugmentID: canonID,
					Name:      tpl.name,
					Rarity:    tpl.rarity,
					Score:     sim,
				}
				bNormName = tpl.normName
				bTextSim = sim
			}
		}
		if bCand.AugmentID == 0 {
			return MayhemMatchCandidate{}, 0, 0
		}
		for i := range m.templates {
			tpl := &m.templates[i]
			if len(tpl.normRunes) < 2 {
				continue
			}
			if filterRarity != MayhemRarityUnknown && tpl.rarity != MayhemRarityUnknown && tpl.rarity != filterRarity {
				continue
			}
			if tpl.normName == bNormName {
				continue
			}
			sim := MayhemNameSimilarity(norm, tpl.normName)
			if sim > sScore {
				sScore = sim
			}
		}
		return bCand, bScore - sScore, bTextSim
	}

	if len(iconCandidates) > 0 && bestTextSim >= m.cfg.OCRCandidateMinSim {
		bestCand.AugmentID = m.canonicalizeAugmentIDLocked(bestCand.AugmentID)
		// 若图标候选集内的名称匹配并不高（<0.85），复查全词典是否存在更清晰的标题命中；
		// 标题文字清晰且与图标候选冲突时，以 OCR 名称为准。
		if bestTextSim < 0.85 {
			gCand, gMargin, gSim := scanPool(rarity)
			if gSim < m.cfg.OCRGlobalMinSim && rarity != MayhemRarityUnknown {
				gCand, gMargin, gSim = scanPool(MayhemRarityUnknown)
			}
			if gCand.AugmentID >= mayhemMinAugmentID && gSim >= m.cfg.OCRGlobalMinSim && gSim >= bestTextSim+0.15 {
				return gCand, gMargin, gSim
			}
		}
		return bestCand, bestScore - secondScore, bestTextSim
	}

	gCand, gMargin, gSim := scanPool(rarity)
	if gSim < m.cfg.OCRGlobalMinSim && rarity != MayhemRarityUnknown {
		gCand, gMargin, gSim = scanPool(MayhemRarityUnknown)
	}
	gCand.AugmentID = m.canonicalizeAugmentIDLocked(gCand.AugmentID)
	// R345 P7：常规候选集与全局匹配均未达标时，仅当图标给出高分且分不开的候选组，
	// 才在该组内做受限特有字符消歧（解决如「溢流」错 1 字「溢留」或连读副标签「溢伤害」），绝不放宽全局门槛。
	if gSim < m.cfg.OCRGlobalMinSim {
		if rCand, rMargin, rSim, ok := m.matchRestrictedIconGroupLocked(norm, rarity, iconCandidates); ok {
			return rCand, rMargin, rSim
		}
	}
	return gCand, gMargin, gSim
}

// extractHighScoreAmbiguousIconGroupLocked 从图标候选集中提取「高分且分不开」的紧凑碰撞组：
// 要求最高分达到高置信图标门槛（IconUniqueMinScore=0.85），且至少 2 个不同规范海斗 ID 的得分落入
// [max(IconUniqueMinScore, topScore-IconUniqueMinMargin), topScore] 窗口内。
func (m *MayhemCatalogMatcher) extractHighScoreAmbiguousIconGroupLocked(
	iconCandidates []MayhemMatchCandidate,
	rarity string,
) []MayhemMatchCandidate {
	if len(iconCandidates) < 2 {
		return nil
	}
	topScore := 0.0
	for _, ic := range iconCandidates {
		canonID := m.canonicalizeAugmentIDLocked(ic.AugmentID)
		if canonID < mayhemMinAugmentID {
			continue
		}
		if ic.Score > topScore {
			topScore = ic.Score
		}
	}
	if topScore < m.cfg.IconUniqueMinScore {
		return nil
	}
	minTieScore := math.Max(m.cfg.IconUniqueMinScore, topScore-m.cfg.IconUniqueMinMargin)

	seen := make(map[int64]bool, len(iconCandidates))
	rawGroup := make([]MayhemMatchCandidate, 0, len(iconCandidates))
	sameRarityCount := 0
	for _, ic := range iconCandidates {
		canonID := m.canonicalizeAugmentIDLocked(ic.AugmentID)
		if canonID < mayhemMinAugmentID || ic.Score < minTieScore || seen[canonID] {
			continue
		}
		idx, ok := m.byID[canonID]
		if !ok {
			continue
		}
		tpl := &m.templates[idx]
		seen[canonID] = true
		c := MayhemMatchCandidate{
			AugmentID: canonID,
			Name:      tpl.name,
			Rarity:    tpl.rarity,
			Score:     ic.Score,
		}
		if rarity != MayhemRarityUnknown && tpl.rarity == rarity {
			sameRarityCount++
		}
		rawGroup = append(rawGroup, c)
	}
	if len(rawGroup) < 2 {
		return nil
	}
	// 当已知稀有度且该稀有度内已有 >=2 个高分难分候选时，仅保留同稀有度及几乎同分（差值<=0.002）的跨稀有度同图项，
	// 既避免异稀有度低分噪声干扰，又防止跨稀有度同图双胞胎漏查。
	if rarity != MayhemRarityUnknown && sameRarityCount >= 2 {
		filtered := make([]MayhemMatchCandidate, 0, len(rawGroup))
		for _, c := range rawGroup {
			if c.Rarity == rarity || c.Rarity == MayhemRarityUnknown || c.Score >= topScore-0.002 {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) >= 2 {
			return filtered
		}
	}
	return rawGroup
}

// matchRestrictedIconGroupLocked 仅在高分难分图标候选组内执行受限特有字符消歧：
// 若 OCR 文本命中组内唯一一个候选的特有字符（未命中其他候选特有字，且不与同图缺图条目冲突，
// 同时满足字符占比与长度安全门禁），即可认定该候选；否则返回 ok=false 保持未识别。
func (m *MayhemCatalogMatcher) matchRestrictedIconGroupLocked(
	norm string,
	rarity string,
	iconCandidates []MayhemMatchCandidate,
) (MayhemMatchCandidate, float64, float64, bool) {
	if norm == "" {
		return MayhemMatchCandidate{}, 0, 0, false
	}
	group := m.extractHighScoreAmbiguousIconGroupLocked(iconCandidates, rarity)
	if len(group) < 2 {
		return MayhemMatchCandidate{}, 0, 0, false
	}

	type groupMember struct {
		cand      MayhemMatchCandidate
		normName  string
		normRunes []rune
		runeSet   map[rune]bool
	}
	members := make([]groupMember, 0, len(group))
	groupIconKeys := make(map[string]bool, len(group))
	runeOwnerCount := make(map[rune]int, 32)

	for _, c := range group {
		idx, ok := m.byID[c.AugmentID]
		if !ok {
			continue
		}
		tpl := &m.templates[idx]
		if len(tpl.normRunes) == 0 {
			continue
		}
		if tpl.iconKey != "" {
			groupIconKeys[tpl.iconKey] = true
		}
		rset := make(map[rune]bool, len(tpl.normRunes))
		for _, r := range tpl.normRunes {
			if !rset[r] {
				rset[r] = true
				runeOwnerCount[r]++
			}
		}
		members = append(members, groupMember{
			cand:      c,
			normName:  tpl.normName,
			normRunes: tpl.normRunes,
			runeSet:   rset,
		})
	}
	if len(members) < 2 {
		return MayhemMatchCandidate{}, 0, 0, false
	}

	// 将与本组共享 iconKey（或同稀有度无 iconKey）的缺图标海斗条目字符计入竞争集合，
	// 防止缺图条目与本组共用图标时误凭单字错认成有图成员。
	var missingCompetitors []map[rune]bool
	if m.anyMissingIcon {
		for i := range m.templates {
			tpl := &m.templates[i]
			if tpl.id < mayhemMinAugmentID || tpl.hasIcon || len(tpl.normRunes) == 0 {
				continue
			}
			if rarity != MayhemRarityUnknown && tpl.rarity != MayhemRarityUnknown && tpl.rarity != rarity {
				continue
			}
			sameKey := tpl.iconKey != "" && groupIconKeys[tpl.iconKey]
			unknownKey := tpl.iconKey == ""
			if !sameKey && !unknownKey {
				continue
			}
			rset := make(map[rune]bool, len(tpl.normRunes))
			for _, r := range tpl.normRunes {
				if !rset[r] {
					rset[r] = true
					runeOwnerCount[r]++
				}
			}
			missingCompetitors = append(missingCompetitors, rset)
		}
	}

	// 依次尝试规范化文本本身及剥离已知副标签后的候选文本（如「溢 伤害」->「溢」）。
	queries := make([]string, 0, 4)
	queries = append(queries, norm)
	queries = append(queries, mayhemStripOCRSubTagSuffixCandidates(norm)...)

	for _, q := range queries {
		qRunes := []rune(q)
		if len(qRunes) == 0 {
			continue
		}
		// 若命中了竞争缺图条目的特有字，说明很可能是该缺图条目，直接拒绝组内猜测。
		hitMissingUnique := false
		for _, mr := range missingCompetitors {
			for _, qr := range qRunes {
				if mr[qr] && runeOwnerCount[qr] == 1 {
					hitMissingUnique = true
					break
				}
			}
			if hitMissingUnique {
				break
			}
		}
		if hitMissingUnique {
			continue
		}

		winnerIdx := -1
		conflict := false
		for idx := range members {
			mem := &members[idx]
			uniqueHit := false
			for _, qr := range qRunes {
				if mem.runeSet[qr] && runeOwnerCount[qr] == 1 {
					uniqueHit = true
					break
				}
			}
			if uniqueHit {
				if winnerIdx >= 0 {
					conflict = true
					break
				}
				winnerIdx = idx
			}
		}
		if conflict || winnerIdx < 0 {
			continue
		}

		win := &members[winnerIdx]
		// 安全门禁：防无关长串噪音偶发撞中单个字，也防单字名（如「邦！」）被多字错串（如「邦2」）误命中。
		if len(win.normRunes) == 1 && len(qRunes) != 1 {
			continue
		}
		if len(qRunes) > len(win.normRunes)+1 {
			continue
		}
		matchedPos := 0
		for _, qr := range qRunes {
			if win.runeSet[qr] {
				matchedPos++
			}
		}
		if matchedPos*2 < len(qRunes) {
			continue
		}

		actualSim := MayhemNameSimilarity(q, win.normName)
		// 对少字/错字通过特有字符消歧的命中：保证满足候选集门槛（OCRCandidateMinSim），
		// 但若真实字面相似度不足 TitleCacheWriteMin（0.75），刻意维持在落盘门槛之下，仅走会话级缓存不污染磁盘缓存。
		effectiveSim := actualSim
		minQualifiedSim := math.Min(0.68, math.Max(m.cfg.OCRCandidateMinSim+0.05, actualSim))
		if effectiveSim < minQualifiedSim {
			effectiveSim = minQualifiedSim
		}
		fusedScore := clamp01(0.35*clamp01(win.cand.Score) + 0.65*effectiveSim)
		cand := MayhemMatchCandidate{
			AugmentID: win.cand.AugmentID,
			Name:      win.cand.Name,
			Rarity:    win.cand.Rarity,
			Score:     fusedScore,
		}
		margin := math.Max(0.25, m.cfg.OCRMinMargin+0.10)
		return cand, margin, effectiveSim, true
	}

	return MayhemMatchCandidate{}, 0, 0, false
}

// MayhemSlotRecognitionResult 汇总单张卡片融合识别结果。
type MayhemSlotRecognitionResult struct {
	Status                    string
	AugmentID                 int64
	Method                    string
	Reason                    string
	Confidence                float64
	TooltipBlocked            bool
	TitleFP                   MayhemTitleFingerprint
	LearnedTitleCache         *MayhemTitleCacheEntry // 本次 OCR 高置信命中新学到的标题指纹条目，供回传主后端落盘
	OCRCalls                  int                    // 本次识别实际触发的 OCR 调用次数（原图 + 二值化）
	BinarizedCalled           bool                   // 本次识别是否实际调用了白底黑字二值化 OCR（用于单帧预算控制）
	BinarizedTried            bool                   // 本次识别是否已完成一次无报错的二值化 OCR（超时或报错时保持 false）
	IconFullPoolUnique        bool                   // 图标匹配满足全池唯一且无可能混淆的缺图条目（D17 直接硬锁判据）
	IconFullPoolRawUnique     bool                   // 图标匹配在全池有图模板中唯一达标（存在缺图混淆风险时先 SoftLock 再异步复核）
	IconUnknownHexMissingRisk bool                   // 无内置 IconKey 或 LCU 动态新增模板遇同稀有度哈希缺图（高危未知映射）
	IconBestScore             float64                // 全池最高图标匹配分（用于判断偏离槽内是否为真实海克斯卡）
	IconBestCandidateID       int64                  // 全池最高图标匹配分对应的候选海克斯 ID（未识别诊断）
	IconFullPoolMargin        float64                // 图标匹配的全池 Top1-Top2 差值
	Top5IconCandidates        []MayhemMatchCandidate // 全池前 5 个图标候选及得分（未识别诊断）
	OCRNonEmpty               bool                   // 本槽 OCR 是否读出非空标题文字（用于判断全槽出词典）
	RawOCRText                string                 // 本槽 OCR 读到的原始标题文本（用于未识别诊断记录）
	NormOCRText               string                 // 本槽 OCR 规范化后的标题文本（用于未识别诊断记录）
	TopNameSimilarity         float64                // 本槽 OCR 名称匹配最高相似度（未识别诊断）
	TopNameCandidateID        int64                  // 本槽 OCR 名称匹配最高相似度对应的候选海克斯 ID（未识别诊断）
	ForgeTitleHit             bool                   // 本槽 OCR 标题是否命中属性锻造器/碎片关键词
}

// mayhemOCRStrategy 控制 RecognizeSlot 在第 3 层 OCR 阶段的调用模式，避免静止帧重试与多槽并发失败时单帧叠加过多 OCR 耗时。
type mayhemOCRStrategy uint8

const (
	mayhemOCRStrategyRawThenBinarized mayhemOCRStrategy = iota // 先原图 OCR，未命中时再兜底二值化 OCR
	mayhemOCRStrategyRawOnly                                   // 仅调用原图 OCR（单次调用）
	mayhemOCRStrategyBinarizedOnly                             // 仅调用二值化 OCR（不支持时退回单次原图 OCR）
)

// RecognizeSlot 对单张卡片执行完整三层融合识别：
// 1) 图标比对（抗 Tooltip 遮挡，唯一时直接锁定）；
// 2) 标题指纹缓存查表（仅在未受 Tooltip 遮挡时查询，且结合图标碰撞候选集约束）；
// 3) 标题 OCR + 模糊匹配融合（仅对碰撞/低分槽按需触发，高置信命中后自动回写缓存）。
func (m *MayhemCatalogMatcher) RecognizeSlot(
	view MayhemPixelView,
	slot MayhemCardLayout,
	rarity string,
	tooltipBlocked bool,
	cache *MayhemTitleCache,
	ocr MayhemTitleOCR,
) MayhemSlotRecognitionResult {
	return m.recognizeSlotWithOCRStrategy(view, slot, rarity, tooltipBlocked, cache, ocr, mayhemOCRStrategyRawThenBinarized)
}

func (m *MayhemCatalogMatcher) recognizeSlotWithOCRStrategy(
	view MayhemPixelView,
	slot MayhemCardLayout,
	rarity string,
	tooltipBlocked bool,
	cache *MayhemTitleCache,
	ocr MayhemTitleOCR,
	ocrStrategy mayhemOCRStrategy,
) MayhemSlotRecognitionResult {
	return m.recognizeSlotWithOCRStrategyOpts(view, slot, rarity, tooltipBlocked, cache, ocr, ocrStrategy, 0, nil)
}

func (m *MayhemCatalogMatcher) recognizeSlotWithOCRStrategyOpts(
	view MayhemPixelView,
	slot MayhemCardLayout,
	rarity string,
	tooltipBlocked bool,
	cache *MayhemTitleCache,
	ocr MayhemTitleOCR,
	ocrStrategy mayhemOCRStrategy,
	retryProfileIdx int,
	nowFn func() time.Time,
) MayhemSlotRecognitionResult {
	var res MayhemSlotRecognitionResult
	res.Status = MayhemSlotStatusUnknown
	res.Method = MayhemMethodUnknown
	res.TooltipBlocked = tooltipBlocked
	clockNow := nowFn
	if clockNow == nil {
		clockNow = m.now
	}

	// 第 1 层：图标比对（位于 y=0.22~0.35H，不受中央/底部 Tooltip 遮挡）。
	var iconRes MayhemIconMatchResult
	iconExtracted := false
	if vec, ok := ExtractMayhemIconVector(view, slot.IconRect); ok {
		iconExtracted = true
		iconRes = m.MatchIcon(vec, rarity)
		res.IconBestScore = iconRes.FullPoolBestScore
		if len(iconRes.Top5) > 0 {
			res.Top5IconCandidates = make([]MayhemMatchCandidate, len(iconRes.Top5))
			for i, c := range iconRes.Top5 {
				c.AugmentID = m.CanonicalizeAugmentID(c.AugmentID)
				c.Score = roundConfidence(clamp01(c.Score))
				res.Top5IconCandidates[i] = c
			}
		}
		bestIconID := iconRes.FullPoolBestID
		if bestIconID <= 0 {
			bestIconID = iconRes.Best.AugmentID
		}
		if bestIconID > 0 {
			res.IconBestCandidateID = m.CanonicalizeAugmentID(bestIconID)
		}
		res.IconFullPoolMargin = iconRes.FullPoolMargin
		if iconRes.Unique {
			iconID := m.CanonicalizeAugmentID(iconRes.Best.AugmentID)
			directLockMin := m.cfg.IconDirectLockMinScore
			if directLockMin <= 0 {
				directLockMin = 0.92
			}
			res.Status = MayhemSlotStatusReady
			res.AugmentID = iconID
			res.Method = MayhemMethodIcon
			res.Confidence = roundConfidence(clamp01(iconRes.Best.Score))
			res.IconFullPoolUnique = iconRes.FullPoolUnique
			res.IconFullPoolRawUnique = iconRes.FullPoolRawUnique
			res.IconUnknownHexMissingRisk = iconRes.UnknownHexMissingRisk
			res.Reason = "icon_unique"
			if !tooltipBlocked {
				res.TitleFP = ComputeMayhemTitleFingerprint(view, slot.TitleRect)
			}
			// 当图标命中分低于直接硬锁门槛（如 0.895，可能因左上角徽标遮挡或缺失模板落到相似图标）时，
			// 在无遮挡条件下优先用标题缓存/OCR 复核：若 OCR 清晰读出标题且与图标冲突，以 OCR 名称为准；
			// 若无法完成 OCR 复核，则降级为非全池硬锁并适度下调置信度，交由后续帧继续复核。
			if iconRes.Best.Score < directLockMin {
				res.IconFullPoolUnique = false
				verified := false
				if !tooltipBlocked && (cache != nil || (ocr != nil && ocr.Available())) {
					verifyStrategy := ocrStrategy
					if verifyStrategy == mayhemOCRStrategyRawThenBinarized {
						verifyStrategy = mayhemOCRStrategyRawOnly
					}
					titleRec := m.recognizeSlotByTitleOnly(view, slot, rarity, false, cache, ocr, verifyStrategy, iconID, nil)
					res.OCRCalls += titleRec.OCRCalls
					res.BinarizedCalled = res.BinarizedCalled || titleRec.BinarizedCalled
					res.BinarizedTried = res.BinarizedTried || titleRec.BinarizedTried
					if titleRec.OCRNonEmpty {
						res.OCRNonEmpty = true
					}
					if titleRec.TopNameSimilarity > res.TopNameSimilarity || (titleRec.TopNameSimilarity == res.TopNameSimilarity && res.TopNameCandidateID == 0 && titleRec.TopNameCandidateID > 0) {
						res.TopNameSimilarity = titleRec.TopNameSimilarity
						res.TopNameCandidateID = titleRec.TopNameCandidateID
					}
					if titleRec.ForgeTitleHit {
						res.ForgeTitleHit = true
						res.Status = MayhemSlotStatusUnknown
						res.AugmentID = 0
						res.Method = MayhemMethodUnknown
						res.Confidence = 0
						res.Reason = "forge_title_hit"
						return res
					}
					if titleRec.Status == MayhemSlotStatusReady && titleRec.AugmentID >= mayhemMinAugmentID {
						canonTitleID := m.CanonicalizeAugmentID(titleRec.AugmentID)
						res.AugmentID = canonTitleID
						res.Method = titleRec.Method
						res.Confidence = titleRec.Confidence
						res.IconFullPoolUnique = true
						if titleRec.TitleFP.Valid {
							res.TitleFP = titleRec.TitleFP
						}
						res.LearnedTitleCache = titleRec.LearnedTitleCache
						if canonTitleID != iconID {
							if titleRec.Method == MayhemMethodCache {
								res.Reason = "cache_override_icon"
							} else {
								res.Reason = "ocr_override_icon"
							}
						} else {
							res.Reason = "ocr_confirmed_icon"
						}
						verified = true
					}
				}
				if !verified {
					if res.Confidence > 0.78 {
						res.Confidence = 0.78
					}
					res.Reason = "icon_unverified_low_score"
				}
			}
			return res
		}
	}

	// 标题受中央 Tooltip 遮挡时，不查询/不写入脏指纹、不送脏图给 OCR，等待 Tooltip 移开后补识。
	if tooltipBlocked {
		res.Reason = "tooltip_blocked"
		return res
	}

	// 计算标题指纹（供缓存查表与后续刷新帧比对）。
	fp := ComputeMayhemTitleFingerprint(view, slot.TitleRect)
	res.TitleFP = fp

	// 若图标有明确碰撞候选集，将候选 ID 列表作为后续缓存和 OCR 的强先验约束。
	var allowedIDs []int64
	if len(iconRes.Candidates) > 0 {
		allowedIDs = make([]int64, len(iconRes.Candidates))
		for i, c := range iconRes.Candidates {
			allowedIDs[i] = c.AugmentID
		}
	}

	// 第 2 层：标题指纹缓存查表（<1ms），仅接受海斗命名空间 ID >= 1000。
	if cache != nil && fp.Valid {
		if id, conf, hit := cache.Lookup(fp, rarity, allowedIDs, m.cfg.TitleCacheMaxHamming, m.cfg.TitleCacheMaxAspectD); hit && id >= mayhemMinAugmentID {
			res.Status = MayhemSlotStatusReady
			res.AugmentID = m.CanonicalizeAugmentID(id)
			res.Method = MayhemMethodCache
			res.Reason = "cache_hit"
			res.Confidence = roundConfidence(conf)
			return res
		}
		// 若受图标候选集约束未命中，对缺图标模板（如 3000+ 新海斗）或英雄专属技能图标场景，
		// 用更严格的低汉明距与宽高比门槛补查一次无 allowedIDs 约束的缓存，防止重复回落 OCR；严拒 ID < 1000 脏条目。
		if len(allowedIDs) > 0 {
			strictHamming := mayhemMinInt(16, m.cfg.TitleCacheMaxHamming)
			strictAspect := mayhemMinInt(2, m.cfg.TitleCacheMaxAspectD)
			if id, conf, hit := cache.Lookup(fp, rarity, nil, strictHamming, strictAspect); hit && id >= mayhemMinAugmentID {
				res.Status = MayhemSlotStatusReady
				res.AugmentID = m.CanonicalizeAugmentID(id)
				res.Method = MayhemMethodCache
				res.Reason = "cache_hit_strict"
				res.Confidence = roundConfidence(conf)
				return res
			}
		}
	}

	// 第 3 层：按需调用标题 OCR 并与图标候选融合匹配；根据 ocrStrategy 控制原图与多参数重试次数，并受次数与耗时预算上限保护。
	var lastOCRRejectReason string
	var bestRawOCRSim float64 = -1
	if ocr != nil && ocr.Available() {
		slotOCRStart := clockNow()
		tryOCR := func(ocrOut MayhemOCRResult, err error) bool {
			trimmedRaw := strings.TrimSpace(ocrOut.Text)
			if err != nil || trimmedRaw == "" {
				return false
			}
			res.OCRNonEmpty = true
			cleanedRaw, _ := stripMayhemOCRSkillKeyPrefix(trimmedRaw)
			normRaw := NormalizeMayhemAugmentName(cleanedRaw)
			if normRaw == "" {
				normRaw = normalizeMayhemAugmentNameKeepPunct(cleanedRaw)
			}
			// 优先拦截属性锻造器/碎片卡名，防止「力量碎片」等文本模糊撞词典（如 3171 力量）或写入标题缓存。
			if IsMayhemForgeTitleText(ocrOut.Text) {
				res.RawOCRText = trimmedRaw
				res.NormOCRText = normRaw
				res.ForgeTitleHit = true
				lastOCRRejectReason = "forge_title_hit"
				return false
			}
			cand, margin, textSim := m.MatchOCRText(ocrOut.Text, rarity, iconRes.Candidates)
			candID := m.CanonicalizeAugmentID(cand.AugmentID)
			simRounded := roundConfidence(clamp01(textSim))
			if simRounded > bestRawOCRSim || (res.RawOCRText == "" && trimmedRaw != "") {
				bestRawOCRSim = simRounded
				res.RawOCRText = trimmedRaw
				res.NormOCRText = normRaw
			}
			if simRounded > res.TopNameSimilarity || (simRounded == res.TopNameSimilarity && res.TopNameCandidateID == 0 && candID > 0) {
				res.TopNameSimilarity = simRounded
				res.TopNameCandidateID = candID
			}
			ocrConf := ocrOut.Confidence
			if ocrConf <= 0 || ocrConf > 1 {
				ocrConf = 1.0
			}
			inIconCand := false
			for _, id := range allowedIDs {
				if id == cand.AugmentID {
					inIconCand = true
					break
				}
			}
			qualified := false
			if inIconCand {
				qualified = textSim >= m.cfg.OCRCandidateMinSim && (len(iconRes.Candidates) == 1 || margin >= m.cfg.OCRMinMargin || textSim >= 0.90)
			} else {
				qualified = textSim >= m.cfg.OCRGlobalMinSim && (margin >= m.cfg.OCRMinMargin || textSim >= 0.92)
			}
			if !qualified || cand.AugmentID < mayhemMinAugmentID {
				switch {
				case candID == 0:
					lastOCRRejectReason = "ocr_text_too_short"
				case cand.AugmentID < mayhemMinAugmentID:
					lastOCRRejectReason = "non_mayhem_candidate"
				case (inIconCand && textSim < m.cfg.OCRCandidateMinSim) || (!inIconCand && textSim < m.cfg.OCRGlobalMinSim):
					lastOCRRejectReason = "ocr_low_similarity"
				default:
					lastOCRRejectReason = "ocr_low_margin"
				}
				return false
			}
			canonID := candID
			finalConf := clamp01(cand.Score * (0.75 + 0.25*ocrConf))
			res.Status = MayhemSlotStatusReady
			res.AugmentID = canonID
			res.Method = MayhemMethodOCR
			if !inIconCand && len(allowedIDs) > 0 {
				res.Reason = "ocr_override_icon"
			} else {
				res.Reason = "ocr_match"
			}
			res.Confidence = roundConfidence(finalConf)
			if fp.Valid {
				normRarity := NormalizeMayhemRarity(rarity)
				if textSim >= m.cfg.TitleCacheWriteMin {
					// 高置信度 OCR 命中且无 Tooltip 遮挡时回写标题指纹缓存，并导出条目供主后端经 writeLocalStoreFile 落盘。
					if cache != nil {
						cache.Put(fp, canonID, normRarity)
					}
					entry := MayhemTitleCacheEntry{
						Fingerprint: fp.Hex(),
						AspectQ:     fp.AspectQ,
						AugmentID:   canonID,
						Rarity:      normRarity,
					}
					res.LearnedTitleCache = &entry
				} else if cache != nil {
					// 通过候选集门槛但低于落盘阈值时，仅写入会话级内存去重缓存，避免重复调用 OCR 且不污染落盘缓存。
					cache.PutSession(fp, canonID, normRarity)
				}
			}
			return true
		}

		switch ocrStrategy {
		case mayhemOCRStrategyBinarizedOnly:
			if profiledOCR, ok := ocr.(MayhemProfiledTitleOCR); ok {
				profiles := DefaultMayhemOCRRetryProfiles()
				idx := retryProfileIdx
				if idx < 0 {
					idx = 0
				}
				prof := profiles[idx%len(profiles)]
				res.OCRCalls++
				res.BinarizedCalled = true
				pOut, pErr := profiledOCR.RecognizeTitleWithProfile(view, slot.TitleRect, prof)
				if pErr == nil {
					res.BinarizedTried = true
				}
				if tryOCR(pOut, pErr) {
					return res
				}
				break
			}
			if binOCR, ok := ocr.(MayhemBinarizedTitleOCR); ok {
				res.OCRCalls++
				res.BinarizedCalled = true
				binOut, binErr := binOCR.RecognizeTitleBinarized(view, slot.TitleRect)
				if binErr == nil {
					res.BinarizedTried = true
				}
				if tryOCR(binOut, binErr) {
					return res
				}
				break
			}
			res.OCRCalls++
			ocrOut, err := ocr.RecognizeTitle(view, slot.TitleRect)
			if tryOCR(ocrOut, err) {
				return res
			}
		case mayhemOCRStrategyRawOnly:
			res.OCRCalls++
			ocrOut, err := ocr.RecognizeTitle(view, slot.TitleRect)
			if tryOCR(ocrOut, err) {
				return res
			}
		default:
			res.OCRCalls++
			ocrOut, err := ocr.RecognizeTitle(view, slot.TitleRect)
			if tryOCR(ocrOut, err) {
				return res
			}
			// 原图已明确命中属性锻造器/碎片关键词时直接短路，避免再浪费重试 OCR。
			if res.ForgeTitleHit {
				return res
			}
			// R345 P7：首次标题 OCR 失败时，在次数上限与单格总耗时预算上限内自动换预处理参数（2x/3x、二值化/反色/对比度拉伸、不同上下留白）再试。
			if profiledOCR, ok := ocr.(MayhemProfiledTitleOCR); ok {
				profiles := DefaultMayhemOCRRetryProfiles()
				maxRetries := m.cfg.OCRRetryMaxAttempts
				if maxRetries <= 0 {
					maxRetries = mayhemDefaultOCRRetryMax
				}
				if maxRetries > len(profiles) {
					maxRetries = len(profiles)
				}
				// 无图标候选且原图已读出非空文字时仅做 1 次标准二值化兜底，存在图标候选（尤其高分难分组）或原图读空时允许走满多参数重试。
				if len(iconRes.Candidates) == 0 && res.OCRNonEmpty && maxRetries > 1 {
					maxRetries = 1
				}
				budget := m.cfg.OCRRetryBudget
				if budget <= 0 {
					budget = mayhemDefaultOCRRetryBudget
				}
				for i := 0; i < maxRetries; i++ {
					if elapsed := clockNow().Sub(slotOCRStart); elapsed >= budget {
						break
					}
					res.OCRCalls++
					res.BinarizedCalled = true
					retryOut, retryErr := profiledOCR.RecognizeTitleWithProfile(view, slot.TitleRect, profiles[i])
					if retryErr == nil {
						res.BinarizedTried = true
					}
					if tryOCR(retryOut, retryErr) {
						return res
					}
					if res.ForgeTitleHit {
						return res
					}
				}
				break
			}
			if binOCR, ok := ocr.(MayhemBinarizedTitleOCR); ok {
				res.OCRCalls++
				res.BinarizedCalled = true
				binOut, binErr := binOCR.RecognizeTitleBinarized(view, slot.TitleRect)
				if binErr == nil {
					res.BinarizedTried = true
				}
				if tryOCR(binOut, binErr) {
					return res
				}
			}
		}
	}

	// 所有层级均未达标：明确降级为 unknown 并记录脱敏未识别原因（严禁猜测或保存截图）。
	if res.Reason == "" {
		switch {
		case res.ForgeTitleHit:
			res.Reason = "forge_title_hit"
		case !iconExtracted:
			res.Reason = "icon_extract_failed"
		case ocr == nil || !ocr.Available():
			res.Reason = "ocr_unavailable"
		case !res.OCRNonEmpty:
			res.Reason = "ocr_empty"
		case lastOCRRejectReason != "":
			res.Reason = lastOCRRejectReason
		default:
			res.Reason = "unrecognized"
		}
	}
	return res
}

// recognizeSlotByTitleOnly 跳过图标单锁路径，直接使用严格标题指纹缓存与全词典 OCR 复核卡片真实 ID。
// 用于：1) D17 软锁（仅子池唯一或同稀有度存在缺图标条目如 3081）升级硬锁前的标题校验；
// 2) 同组出现重复 ID 时强制走 OCR 破除碰撞；支持 excludeIDs 排除同组已硬锁占用的 ID。
func (m *MayhemCatalogMatcher) recognizeSlotByTitleOnly(
	view MayhemPixelView,
	slot MayhemCardLayout,
	rarity string,
	tooltipBlocked bool,
	cache *MayhemTitleCache,
	ocr MayhemTitleOCR,
	ocrStrategy mayhemOCRStrategy,
	softCandidateID int64,
	excludeIDs []int64,
) MayhemSlotRecognitionResult {
	var res MayhemSlotRecognitionResult
	res.Status = MayhemSlotStatusUnknown
	res.Method = MayhemMethodUnknown
	res.TooltipBlocked = tooltipBlocked
	if tooltipBlocked {
		return res
	}
	isExcluded := func(id int64) bool {
		for _, ex := range excludeIDs {
			if ex == id {
				return true
			}
		}
		return false
	}

	fp := ComputeMayhemTitleFingerprint(view, slot.TitleRect)
	res.TitleFP = fp

	// 1. 优先查严格标题指纹缓存（<0.1ms，零 OCR 开销），确保已学过的卡零重复 OCR。
	if cache != nil && fp.Valid {
		strictHamming := mayhemMinInt(16, m.cfg.TitleCacheMaxHamming)
		strictAspect := mayhemMinInt(2, m.cfg.TitleCacheMaxAspectD)
		if id, conf, hit := cache.Lookup(fp, rarity, nil, strictHamming, strictAspect); hit && id >= mayhemMinAugmentID && !isExcluded(id) {
			res.Status = MayhemSlotStatusReady
			res.AugmentID = id
			res.Method = MayhemMethodCache
			res.Confidence = roundConfidence(conf)
			return res
		}
	}

	if ocr == nil || !ocr.Available() {
		return res
	}

	tryOCR := func(ocrOut MayhemOCRResult, err error) bool {
		if err != nil || strings.TrimSpace(ocrOut.Text) == "" {
			return false
		}
		res.OCRNonEmpty = true
		if IsMayhemForgeTitleText(ocrOut.Text) {
			res.ForgeTitleHit = true
			return false
		}
		cand, margin, textSim := m.MatchOCRText(ocrOut.Text, rarity, nil)
		candID := m.CanonicalizeAugmentID(cand.AugmentID)
		simRounded := roundConfidence(clamp01(textSim))
		if simRounded > res.TopNameSimilarity || (simRounded == res.TopNameSimilarity && res.TopNameCandidateID == 0 && candID > 0) {
			res.TopNameSimilarity = simRounded
			res.TopNameCandidateID = candID
		}
		if cand.AugmentID < mayhemMinAugmentID || isExcluded(cand.AugmentID) {
			return false
		}
		ocrConf := ocrOut.Confidence
		if ocrConf <= 0 || ocrConf > 1 {
			ocrConf = 1.0
		}
		var qualified bool
		if softCandidateID >= mayhemMinAugmentID && cand.AugmentID == softCandidateID {
			// 与软锁候选一致时采用候选集门槛确认，即可安全转硬锁。
			qualified = textSim >= m.cfg.OCRCandidateMinSim && (margin >= m.cfg.OCRMinMargin || textSim >= 0.85)
		} else {
			qualified = textSim >= m.cfg.OCRGlobalMinSim && (margin >= m.cfg.OCRMinMargin || textSim >= 0.92)
		}
		if !qualified {
			return false
		}
		finalConf := clamp01(cand.Score * (0.75 + 0.25*ocrConf))
		res.Status = MayhemSlotStatusReady
		res.AugmentID = cand.AugmentID
		res.Method = MayhemMethodOCR
		res.Confidence = roundConfidence(finalConf)
		if fp.Valid {
			normRarity := NormalizeMayhemRarity(rarity)
			if textSim >= m.cfg.TitleCacheWriteMin {
				if cache != nil {
					cache.Put(fp, cand.AugmentID, normRarity)
				}
				entry := MayhemTitleCacheEntry{
					Fingerprint: fp.Hex(),
					AspectQ:     fp.AspectQ,
					AugmentID:   cand.AugmentID,
					Rarity:      normRarity,
				}
				res.LearnedTitleCache = &entry
			} else if cache != nil {
				cache.PutSession(fp, cand.AugmentID, normRarity)
			}
		}
		return true
	}

	switch ocrStrategy {
	case mayhemOCRStrategyBinarizedOnly:
		if binOCR, ok := ocr.(MayhemBinarizedTitleOCR); ok {
			res.OCRCalls++
			res.BinarizedCalled = true
			binOut, binErr := binOCR.RecognizeTitleBinarized(view, slot.TitleRect)
			if binErr == nil {
				res.BinarizedTried = true
			}
			if tryOCR(binOut, binErr) {
				return res
			}
			break
		}
		res.OCRCalls++
		ocrOut, err := ocr.RecognizeTitle(view, slot.TitleRect)
		if tryOCR(ocrOut, err) {
			return res
		}
	case mayhemOCRStrategyRawOnly:
		res.OCRCalls++
		ocrOut, err := ocr.RecognizeTitle(view, slot.TitleRect)
		if tryOCR(ocrOut, err) {
			return res
		}
	default:
		res.OCRCalls++
		ocrOut, err := ocr.RecognizeTitle(view, slot.TitleRect)
		if tryOCR(ocrOut, err) {
			return res
		}
		if res.ForgeTitleHit {
			return res
		}
		if binOCR, ok := ocr.(MayhemBinarizedTitleOCR); ok {
			res.OCRCalls++
			res.BinarizedCalled = true
			binOut, binErr := binOCR.RecognizeTitleBinarized(view, slot.TitleRect)
			if binErr == nil {
				res.BinarizedTried = true
			}
			if tryOCR(binOut, binErr) {
				return res
			}
		}
	}
	return res
}

type mayhemOCRTitleStats struct {
	bg        float64
	maxL      float64
	thrLo     float64
	thrHi     float64
	hasBright bool
	tight     image.Rectangle
	tightOK   bool
	shortWord bool
}

// analyzeMayhemOCRTitleStats 提取标题条背景/亮字亮度统计与居中亮字紧包围盒，用于 2 字短词放大与白底黑字二值化。
func analyzeMayhemOCRTitleStats(view MayhemPixelView, r image.Rectangle) mayhemOCRTitleStats {
	var st mayhemOCRTitleStats
	w, h := r.Dx(), r.Dy()
	if w < 8 || h < 6 || view.Empty() {
		return st
	}
	var samples [256]float64
	sCount := 0
	maxL := 0.0
	stepX := mayhemMaxInt(1, w/32)
	stepY := mayhemMaxInt(1, h/8)
	for y := r.Min.Y; y < r.Max.Y && sCount < len(samples); y += stepY {
		for x := r.Min.X; x < r.Max.X && sCount < len(samples); x += stepX {
			l := view.pixelLumaInline(x, y)
			samples[sCount] = l
			sCount++
			if l > maxL {
				maxL = l
			}
		}
	}
	if sCount < 8 {
		return st
	}
	bg := quickSelectFloat64(samples[:sCount], sCount/7)
	st.bg = bg
	st.maxL = maxL
	if maxL-bg < 45.0 {
		return st
	}
	st.hasBright = true
	st.thrHi = bg + math.Max(42.0, 0.40*(maxL-bg))
	st.thrLo = bg + math.Max(18.0, 0.20*(maxL-bg))

	// 定位亮字紧包围盒（从水平中线向外连通扩展，自动切掉两侧卡片边框与离群噪点）。
	var colCnt [1024]uint16
	colStep := 1
	if w > len(colCnt) {
		colStep = (w + len(colCnt) - 1) / len(colCnt)
	}
	numCols := (w + colStep - 1) / colStep
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for cx := 0; cx < numCols; cx++ {
			x := r.Min.X + cx*colStep
			if view.pixelLumaInline(x, y) >= st.thrHi {
				colCnt[cx]++
			}
		}
	}
	minColPixels := uint16(2)
	if h < 14 {
		minColPixels = 1
	}
	maxGapCols := mayhemMaxInt(4, mayhemRoundInt(0.75*float64(h)/float64(colStep)))
	mid := numCols / 2
	seed := -1
	for d := 0; d <= numCols/3; d++ {
		if mid+d < numCols && colCnt[mid+d] >= minColPixels {
			seed = mid + d
			break
		}
		if mid-d >= 0 && colCnt[mid-d] >= minColPixels {
			seed = mid - d
			break
		}
	}
	if seed < 0 {
		return st
	}
	minC, maxC := seed, seed
	gap := 0
	for cx := seed - 1; cx >= 0; cx-- {
		if colCnt[cx] >= minColPixels {
			minC = cx
			gap = 0
		} else {
			gap++
			if gap > maxGapCols {
				break
			}
		}
	}
	gap = 0
	for cx := seed + 1; cx < numCols; cx++ {
		if colCnt[cx] >= minColPixels {
			maxC = cx
			gap = 0
		} else {
			gap++
			if gap > maxGapCols {
				break
			}
		}
	}
	minX := r.Min.X + minC*colStep
	maxX := mayhemMinInt(r.Max.X-1, r.Min.X+(maxC+1)*colStep-1)
	minY, maxY := r.Max.Y, r.Min.Y
	for y := r.Min.Y; y < r.Max.Y; y++ {
		cnt := 0
		for x := minX; x <= maxX; x++ {
			if view.pixelLumaInline(x, y) >= st.thrHi {
				cnt++
			}
		}
		if cnt >= int(minColPixels) {
			if y < minY {
				minY = y
			}
			if y > maxY {
				maxY = y
			}
		}
	}
	if maxX > minX+4 && maxY > minY+3 {
		st.tight = image.Rect(minX, minY, maxX+1, maxY+1)
		st.tightOK = true
		// 2 字短标题宽高比通常在 1.8~2.8，<= 3.2 视为短词以启用 2x 放大。
		st.shortWord = float64(st.tight.Dx()) <= float64(st.tight.Dy())*3.2
	}
	return st
}

// prepareMayhemOCRTitleBGRA 在内存中裁剪卡片标题条并做适度放大与 16px 暗底留白，提高 Windows.Media.Ocr 小字与 2 字短标题识别率。
func prepareMayhemOCRTitleBGRA(view MayhemPixelView, rect image.Rectangle) ([]byte, int, int, bool) {
	r := rect.Intersect(view.Bounds)
	if r.Dx() < 8 || r.Dy() < 6 || view.Empty() {
		return nil, 0, 0, false
	}
	stats := analyzeMayhemOCRTitleStats(view, r)
	scale := 1
	if r.Dy() < mayhemWinRTOCRMinHeightPx || stats.shortWord {
		scale = 2
	}
	contentW := r.Dx() * scale
	contentH := r.Dy() * scale
	outW := contentW + mayhemWinRTOCRPaddingPx*2
	if rem := outW % 16; rem != 0 {
		outW += 16 - rem
	}
	outH := contentH + mayhemWinRTOCRPaddingPx*2
	if outW > 2048 || outH > 512 {
		scale = 1
		contentW = r.Dx()
		contentH = r.Dy()
		outW = contentW + mayhemWinRTOCRPaddingPx*2
		if rem := outW % 16; rem != 0 {
			outW += 16 - rem
		}
		outH = contentH + mayhemWinRTOCRPaddingPx*2
		if outW > 2048 || outH > 512 {
			return nil, 0, 0, false
		}
	}

	buf := make([]byte, outW*outH*4)
	// 用暗底填充 16px 留白，Alpha 置 255。
	for i := 0; i < len(buf); i += 4 {
		buf[i] = 18
		buf[i+1] = 14
		buf[i+2] = 12
		buf[i+3] = 255
	}
	for y := 0; y < r.Dy(); y++ {
		for x := 0; x < r.Dx(); x++ {
			red, green, blue, ok := view.PixelRGB(r.Min.X+x, r.Min.Y+y)
			if !ok {
				continue
			}
			for sy := 0; sy < scale; sy++ {
				dy := mayhemWinRTOCRPaddingPx + y*scale + sy
				rowOff := dy * outW * 4
				for sx := 0; sx < scale; sx++ {
					dx := mayhemWinRTOCRPaddingPx + x*scale + sx
					off := rowOff + dx*4
					buf[off] = blue
					buf[off+1] = green
					buf[off+2] = red
					buf[off+3] = 255
				}
			}
		}
	}
	return buf, outW, outH, true
}

// prepareMayhemOCRTitleBinarizedBGRA 将暗底亮字标题条转为高对比白底黑字图像（带自适应阈值、2 字短词 2x 放大与 16px 纯白留白），
// 显著提升 WinRT OCR 对 2 字短中文标题（「快步」「侵蚀」「溢流」）的召回率。
func prepareMayhemOCRTitleBinarizedBGRA(view MayhemPixelView, rect image.Rectangle) ([]byte, int, int, bool) {
	return prepareMayhemOCRTitleWithProfileBGRA(view, rect, DefaultMayhemOCRRetryProfiles()[0])
}

// prepareMayhemOCRTitleWithProfileBGRA 按指定预处理配置（放大倍数 2x/3x、二值化/反色/对比度拉伸/自适应紧阈值、上下留白裁切）
// 在内存中构造供 WinRT OCR 使用的 BGRA 图像，不落盘、无外部依赖，跨平台可单测验证。
func prepareMayhemOCRTitleWithProfileBGRA(view MayhemPixelView, rect image.Rectangle, profile MayhemOCRPreprocessProfile) ([]byte, int, int, bool) {
	if view.Empty() {
		return nil, 0, 0, false
	}
	adjRect := rect
	if profile.VerticalPadPx != 0 {
		adjRect.Min.Y -= profile.VerticalPadPx
		adjRect.Max.Y += profile.VerticalPadPx
		if adjRect.Dy() < 6 {
			adjRect = rect
		}
	}
	r := adjRect.Intersect(view.Bounds)
	if r.Dx() < 8 || r.Dy() < 6 {
		r = rect.Intersect(view.Bounds)
		if r.Dx() < 8 || r.Dy() < 6 {
			return nil, 0, 0, false
		}
	}
	if profile.Mode == MayhemOCRPreprocessRaw {
		return prepareMayhemOCRTitleBGRA(view, r)
	}

	stats := analyzeMayhemOCRTitleStats(view, r)
	if !stats.hasBright {
		return nil, 0, 0, false
	}
	crop := r
	if stats.tightOK {
		marginX := mayhemMaxInt(4, stats.tight.Dy()/4)
		marginY := mayhemMaxInt(4, stats.tight.Dy()/4) + profile.VerticalPadPx
		if marginY < 2 {
			marginY = 2
		}
		crop = image.Rect(
			stats.tight.Min.X-marginX,
			stats.tight.Min.Y-marginY,
			stats.tight.Max.X+marginX,
			stats.tight.Max.Y+marginY,
		).Intersect(r)
		if crop.Dx() < 8 || crop.Dy() < 6 {
			crop = r
		}
	}

	scale := profile.Scale
	if scale <= 0 {
		scale = 1
		if crop.Dy() < mayhemWinRTOCRMinHeightPx || stats.shortWord {
			scale = 2
		}
	}
	if scale > 3 {
		scale = 3
	}
	padPx := profile.PaddingPx
	if padPx <= 0 {
		padPx = mayhemWinRTOCRPaddingPx
	}

	calcDims := func(sc int) (int, int) {
		cw := crop.Dx() * sc
		ch := crop.Dy() * sc
		ow := cw + padPx*2
		if rem := ow % 16; rem != 0 {
			ow += 16 - rem
		}
		oh := ch + padPx*2
		return ow, oh
	}
	outW, outH := calcDims(scale)
	for scale > 1 && (outW > 2048 || outH > 512) {
		scale--
		outW, outH = calcDims(scale)
	}
	if outW > 2048 || outH > 512 {
		return nil, 0, 0, false
	}

	buf := make([]byte, outW*outH*4)
	// 用纯白填充留白，Alpha 置 255。
	for i := 0; i < len(buf); i += 4 {
		buf[i] = 255
		buf[i+1] = 255
		buf[i+2] = 255
		buf[i+3] = 255
	}

	lumaSpan := stats.maxL - stats.bg
	if lumaSpan < 1.0 {
		lumaSpan = 1.0
	}
	thrHi := stats.thrHi + profile.ThresholdBias*lumaSpan
	thrLo := stats.thrLo + profile.ThresholdBias*lumaSpan
	if thrHi <= thrLo+4.0 {
		thrHi = thrLo + 4.0
	}
	span := thrHi - thrLo
	if span < 1.0 {
		span = 1.0
	}

	// 自适应紧阈值模式：基于亮字区域均值进一步压低暗部光晕干扰，增强 2 字短标题笔画锐度。
	var adaptiveCut float64
	if profile.Mode == MayhemOCRPreprocessAdaptiveTightInvert {
		adaptiveCut = stats.bg + (0.48+profile.ThresholdBias)*lumaSpan
	}

	for y := 0; y < crop.Dy(); y++ {
		for x := 0; x < crop.Dx(); x++ {
			luma := view.pixelLumaInline(crop.Min.X+x, crop.Min.Y+y)
			var gray uint8
			switch profile.Mode {
			case MayhemOCRPreprocessContrastStretchInvert:
				// 线性对比度拉伸并反色：保留完整灰度笔画梯度，提升细笔画汉字（如「溢流」）在 WinRT OCR 中的完整性。
				lo := stats.bg + 0.12*lumaSpan
				hi := stats.maxL - 0.05*lumaSpan
				if hi <= lo+4.0 {
					hi = lo + 4.0
				}
				t := (luma - lo) / (hi - lo)
				if t < 0 {
					t = 0
				} else if t > 1 {
					t = 1
				}
				gray = uint8(math.Round(255.0 * (1.0 - t)))
			case MayhemOCRPreprocessAdaptiveTightInvert:
				// 硬/半硬自适应阈值反色：将低于局部阈值的背景光晕彻底置白，保留清晰黑字主体。
				lo := adaptiveCut - 0.10*lumaSpan
				hi := adaptiveCut + 0.06*lumaSpan
				if hi <= lo+2.0 {
					hi = lo + 2.0
				}
				switch {
				case luma >= hi:
					gray = 0
				case luma <= lo:
					gray = 255
				default:
					v := int(math.Round(255.0 * (hi - luma) / (hi - lo)))
					if v < 0 {
						v = 0
					} else if v > 255 {
						v = 255
					}
					gray = uint8(v)
				}
			default:
				// 标准白底黑字抗锯齿二值化反色。
				switch {
				case luma >= thrHi:
					gray = 0
				case luma <= thrLo:
					gray = 255
				default:
					v := int(math.Round(255.0 * (thrHi - luma) / span))
					if v < 0 {
						v = 0
					} else if v > 255 {
						v = 255
					}
					gray = uint8(v)
				}
			}
			for sy := 0; sy < scale; sy++ {
				dy := padPx + y*scale + sy
				rowOff := dy * outW * 4
				for sx := 0; sx < scale; sx++ {
					dx := padPx + x*scale + sx
					off := rowOff + dx*4
					buf[off] = gray
					buf[off+1] = gray
					buf[off+2] = gray
					buf[off+3] = 255
				}
			}
		}
	}
	return buf, outW, outH, true
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func roundConfidence(v float64) float64 {
	return math.Round(v*1000) / 1000
}
