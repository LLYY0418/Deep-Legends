package main

import (
	"context"
	"encoding/json"
	"image"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// R327 T29 单元测试：覆盖末局 6 次收起展开回放、真下一轮推进、判据不确定保护、
// Hub 轮次结果锁定与单向升级、重随/设置刷新、去重探窗、unknown 250ms 自动重试与上限、
// supervisor 过滤 Arena ID<1000 与配额 64、1028 同名修复无新误识、标题缓存补查与 OCR 二值化。

type r327ReplayFixture struct {
	Version         int                                      `json:"version"`
	GameIDHash      string                                   `json:"gameIdHash"`
	ChampionID      int                                      `json:"championId"`
	Patch           string                                   `json:"patch"`
	ChampionWinRate float64                                  `json:"championWinRate"`
	GameRect        MayhemRecognizerRect                     `json:"gameRect"`
	AugmentNames    map[string]string                        `json:"augmentNames"`
	Stages          map[string]map[string]r327ReplayStatJSON `json:"stages"`
	All             map[string]r327ReplayStatJSON            `json:"all"`
	Steps           []r327ReplayStep                         `json:"steps"`
}

type r327ReplayStatJSON struct {
	Tier       string  `json:"tier"`
	WinRate    float64 `json:"winRate"`
	PickRate   float64 `json:"pickRate"`
	StageRank  int     `json:"stageRank"`
	StageTotal int     `json:"stageTotal"`
	Games      int     `json:"games"`
}

type r327ReplayStep struct {
	OffsetMs         int64   `json:"offsetMs"`
	Action           string  `json:"action"`
	Rarity           string  `json:"rarity"`
	Slots            []int64 `json:"slots"`
	RerollSlot       int     `json:"rerollSlot"`
	FailFirstOCRSlot int     `json:"failFirstOcrSlot"`
	ExpectedRound    int     `json:"expectedRound"`
	Note             string  `json:"note"`
}

// r327SynthIconVec 为测试海克斯 ID 生成高区分度 16x16 低频分块灰度特征向量（4x4 象限块避免重采样混叠）。
func r327SynthIconVec(seed int64) []byte {
	vec := make([]byte, mayhemIconVecLen)
	s := uint64(seed)*2654435761 + 0x9e3779b97f4a7c15
	// 16 个 4x4 大块按确定性掩码分配不同灰度档位，保证任意两个不同 ID 既低频抗下采样又具有大 ZNCC 区分度与大 MAD。
	var blocks [16]uint8
	brightCount := 0
	for b := 0; b < 16; b++ {
		code := (s >> uint((b*3)%48)) & 3
		switch code {
		case 0:
			blocks[b] = 24
		case 1:
			blocks[b] = 72
		case 2:
			blocks[b] = 188
			brightCount++
		default:
			blocks[b] = 240
			brightCount++
		}
	}
	// 保证每张图标既有高对比亮块又有暗块（满足门禁图标方差要求）。
	if brightCount < 4 {
		blocks[0], blocks[5], blocks[10], blocks[15] = 240, 225, 210, 235
	}
	if brightCount > 12 {
		blocks[1], blocks[6], blocks[11], blocks[12] = 24, 30, 28, 22
	}
	for y := 0; y < mayhemIconVecSide; y++ {
		for x := 0; x < mayhemIconVecSide; x++ {
			b := (y/4)*4 + (x / 4)
			vec[y*mayhemIconVecSide+x] = blocks[b]
		}
	}
	return vec
}

// r327DrawTitleGlyphs 在指定标题 ROI 居中绘制与 seed 强绑定的高熵亮字笔画图案，保证不同海克斯 dHash 汉明距显著不同。
func r327DrawTitleGlyphs(img *image.NRGBA, tr image.Rectangle, seed int64, shortTwoChar bool) {
	fillRect := func(r image.Rectangle, red, green, blue uint8) {
		r = r.Intersect(img.Bounds())
		if r.Empty() {
			return
		}
		for y := r.Min.Y; y < r.Max.Y; y++ {
			row := img.Pix[img.PixOffset(r.Min.X, y):img.PixOffset(r.Max.X, y)]
			for off := 0; off < len(row); off += 4 {
				row[off+0] = red
				row[off+1] = green
				row[off+2] = blue
				row[off+3] = 255
			}
		}
	}
	// 先清空标题 ROI 为卡片极暗底色。
	fillRect(tr, 6, 14, 18)
	h := tr.Dy()
	w := tr.Dx()
	charH := mayhemMaxInt(12, h*58/100)
	var spanW int
	if shortTwoChar {
		// 2 字短标题：紧凑宽度约为 2.1x 字高。
		spanW = mayhemMinInt(w-8, mayhemMaxInt(18, charH*21/10))
	} else {
		spanW = mayhemMinInt(w-12, mayhemMaxInt(48, w*60/100))
	}
	x0 := tr.Min.X + (w-spanW)/2
	y0 := tr.Min.Y + (h-charH)/2

	// 按 seed 在 16x4 精细栅格上填充差异化亮暗笔画：
	// 左右边界和中心保持亮像素锚点确保居中连通紧包围盒稳定，其余列按不同亮度级别形成高熵水平梯度（dHash 汉明距 > 80）。
	const cols, rows = 16, 4
	cw := float64(spanW) / float64(cols)
	rh := float64(charH) / float64(rows)
	hash := uint64(seed)*6364136223846793005 + 1442695040888963407
	for r := 0; r < rows; r++ {
		for c := 0; c < cols; c++ {
			idx := uint(r*cols + c)
			v := (hash >> (idx % 56)) ^ (hash >> ((idx*7 + 13) % 56))
			var lum uint8
			switch {
			case c == 0 || c == cols-1 || c == cols/2:
				if (v+uint64(r))%2 == 0 {
					lum = 245
				} else {
					lum = 195
				}
			case v&1 == 1:
				if (v>>1)&1 == 1 {
					lum = 242
				} else {
					lum = 155
				}
			default:
				if (v>>2)&1 == 1 {
					lum = 65
				} else {
					lum = 12
				}
			}
			sx0 := x0 + int(float64(c)*cw)
			sx1 := x0 + int(float64(c+1)*cw)
			sy0 := y0 + int(float64(r)*rh)
			sy1 := y0 + int(float64(r+1)*rh)
			if sx1 <= sx0 {
				sx1 = sx0 + 1
			}
			if sy1 <= sy0 {
				sy1 = sy0 + 1
			}
			fillRect(image.Rect(sx0, sy0, sx1, sy1).Intersect(tr), lum, lum, lum)
		}
	}
}

type r327BaseFrameKey struct {
	rect           MayhemRecognizerRect
	cardCount      int
	rarity         string
	tooltipBlocked bool
	emptyPanel     bool
}

var (
	r327FrameCacheMu    sync.Mutex
	r327BaseFrameCache  = map[r327BaseFrameKey]MayhemPixelView{}
	r327CardsFrameCache = map[string]MayhemPixelView{}
)

func r327CachedBasePanelFrame(rect MayhemRecognizerRect, cardCount int, rarity string, tooltipBlocked, emptyPanel bool) MayhemPixelView {
	key := r327BaseFrameKey{
		rect:           rect,
		cardCount:      cardCount,
		rarity:         rarity,
		tooltipBlocked: tooltipBlocked,
		emptyPanel:     emptyPanel,
	}
	r327FrameCacheMu.Lock()
	if v, ok := r327BaseFrameCache[key]; ok {
		r327FrameCacheMu.Unlock()
		return v
	}
	r327FrameCacheMu.Unlock()

	built := buildSyntheticPanelFrame(rect, cardCount, rarity, tooltipBlocked, emptyPanel, false)
	r327FrameCacheMu.Lock()
	if existing, ok := r327BaseFrameCache[key]; ok {
		r327FrameCacheMu.Unlock()
		return existing
	}
	r327BaseFrameCache[key] = built
	r327FrameCacheMu.Unlock()
	return built
}

func r327HashIconBytes(vec []byte) uint64 {
	var h uint64 = 14695981039346656037
	for _, b := range vec {
		h ^= uint64(b)
		h *= 1099511628211
	}
	return h
}

func r327CardsCacheKey(
	rect MayhemRecognizerRect,
	rarity string,
	slotAugmentIDs []int64,
	iconOverride map[int64][]byte,
	titleSeedOverride map[int64]int64,
) string {
	var b strings.Builder
	b.WriteString(strconv.Itoa(rect.X))
	b.WriteByte(':')
	b.WriteString(strconv.Itoa(rect.Y))
	b.WriteByte(':')
	b.WriteString(strconv.Itoa(rect.W))
	b.WriteByte('x')
	b.WriteString(strconv.Itoa(rect.H))
	b.WriteByte('|')
	b.WriteString(rarity)
	b.WriteByte('|')
	for _, augID := range slotAugmentIDs {
		b.WriteString(strconv.FormatInt(augID, 10))
		b.WriteByte('@')
		if ov := iconOverride[augID]; len(ov) == mayhemIconVecLen {
			b.WriteString(strconv.FormatUint(r327HashIconBytes(ov), 16))
		}
		b.WriteByte('#')
		if ts, ok := titleSeedOverride[augID]; ok {
			b.WriteString(strconv.FormatInt(ts, 10))
		}
		b.WriteByte(',')
	}
	return b.String()
}

// r327BuildCardsPanelFrame 构造含指定卡组图标与标题纹样的合成选卡面板帧（带进程级只读缓存，显著加速 -race 测试）。
func r327BuildCardsPanelFrame(
	rect MayhemRecognizerRect,
	rarity string,
	slotAugmentIDs []int64,
	iconOverride map[int64][]byte,
	titleSeedOverride map[int64]int64,
) MayhemPixelView {
	cacheKey := r327CardsCacheKey(rect, rarity, slotAugmentIDs, iconOverride, titleSeedOverride)
	r327FrameCacheMu.Lock()
	if cached, ok := r327CardsFrameCache[cacheKey]; ok {
		r327FrameCacheMu.Unlock()
		return cached
	}
	r327FrameCacheMu.Unlock()

	cardCount := len(slotAugmentIDs)
	base := r327CachedBasePanelFrame(rect, cardCount, rarity, false, false)
	img := image.NewNRGBA(image.Rect(0, 0, rect.W, rect.H))
	copy(img.Pix, base.Pix)

	lay, _ := ComputeMayhemLayout(rect, cardCount, 1.0, nil)
	for i, augID := range slotAugmentIDs {
		vec := iconOverride[augID]
		if len(vec) != mayhemIconVecLen {
			vec = r327SynthIconVec(augID)
		}
		ir := lay.Slots[i].IconRect.Intersect(img.Bounds())
		dx := mayhemMaxInt(1, ir.Dx())
		dy := mayhemMaxInt(1, ir.Dy())
		for y := ir.Min.Y; y < ir.Max.Y; y++ {
			gy := (y - ir.Min.Y) * mayhemIconVecSide / dy
			row := img.Pix[img.PixOffset(ir.Min.X, y):img.PixOffset(ir.Max.X, y)]
			for x := 0; x < ir.Dx(); x++ {
				gx := x * mayhemIconVecSide / dx
				v := vec[gy*mayhemIconVecSide+gx]
				off := x * 4
				row[off+0] = v
				row[off+1] = v
				row[off+2] = v
				row[off+3] = 255
			}
		}
		tSeed := augID
		if ov, ok := titleSeedOverride[augID]; ok {
			tSeed = ov
		}
		r327DrawTitleGlyphs(img, lay.Slots[i].TitleRect, tSeed, false)
	}
	built := NewMayhemPixelViewFromImage(img, image.Point{})
	r327FrameCacheMu.Lock()
	if existing, ok := r327CardsFrameCache[cacheKey]; ok {
		r327FrameCacheMu.Unlock()
		return existing
	}
	r327CardsFrameCache[cacheKey] = built
	r327FrameCacheMu.Unlock()
	return built
}

// r327CloneModifySlotROIs 复制一帧并仅在指定槽位的图标/标题 ROI 上施加亮度偏移或清零，返回全新像素视图不污染缓存。
func r327CloneModifySlotROIs(
	src MayhemPixelView,
	lay MayhemPanelLayout,
	slotIndices []int,
	iconDelta int,
	titleDelta int,
	clearTitle bool,
) MayhemPixelView {
	pix := make([]byte, len(src.Pix))
	copy(pix, src.Pix)
	clampByte := func(v int) uint8 {
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return uint8(v)
	}
	shiftRect := func(r image.Rectangle, delta int) {
		r = r.Intersect(src.Bounds)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			rowOff := (y - src.Bounds.Min.Y) * src.Stride
			for x := r.Min.X; x < r.Max.X; x++ {
				off := rowOff + (x-src.Bounds.Min.X)*4
				pix[off+0] = clampByte(int(pix[off+0]) + delta)
				pix[off+1] = clampByte(int(pix[off+1]) + delta)
				pix[off+2] = clampByte(int(pix[off+2]) + delta)
			}
		}
	}
	for _, idx := range slotIndices {
		if idx < 0 || idx >= lay.CardCount {
			continue
		}
		if iconDelta != 0 {
			shiftRect(lay.Slots[idx].IconRect, iconDelta)
		}
		if clearTitle {
			r := lay.Slots[idx].TitleRect.Intersect(src.Bounds)
			for y := r.Min.Y; y < r.Max.Y; y++ {
				rowOff := (y - src.Bounds.Min.Y) * src.Stride
				for x := r.Min.X; x < r.Max.X; x++ {
					off := rowOff + (x-src.Bounds.Min.X)*4
					pix[off+0] = 6
					pix[off+1] = 14
					pix[off+2] = 18
					pix[off+3] = 255
				}
			}
		} else if titleDelta != 0 {
			shiftRect(lay.Slots[idx].TitleRect, titleDelta)
		}
	}
	return MayhemPixelView{
		Pix:    pix,
		Stride: src.Stride,
		Format: src.Format,
		Bounds: src.Bounds,
	}
}

type r327ScriptedSlotOCR struct {
	mu            sync.Mutex
	available     bool
	layout        MayhemPanelLayout
	slotTexts     map[int]string
	failCounts    map[int]int
	binTexts      map[int]string
	binFailCounts map[int]int
	binErrCounts  map[int]int
	binErr        error
	totalCalls    int
	binCalls      int
	callsPerSlot  [4]int
	callKinds     []string // 记录按时间顺序触发的 "raw" / "bin" 调用序列
}

func (o *r327ScriptedSlotOCR) Available() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.available
}

func (o *r327ScriptedSlotOCR) slotForRectLocked(rect image.Rectangle) int {
	cx := (rect.Min.X + rect.Max.X) / 2
	for i, s := range o.layout.Slots {
		if cx >= s.CardRect.Min.X && cx <= s.CardRect.Max.X {
			return i
		}
	}
	return -1
}

func (o *r327ScriptedSlotOCR) RecognizeTitle(_ MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.totalCalls++
	o.callKinds = append(o.callKinds, "raw")
	idx := o.slotForRectLocked(rect)
	if idx >= 0 && idx < len(o.callsPerSlot) {
		o.callsPerSlot[idx]++
		if rem := o.failCounts[idx]; rem > 0 {
			o.failCounts[idx] = rem - 1
			return MayhemOCRResult{}, nil
		}
		if txt, ok := o.slotTexts[idx]; ok && txt != "" {
			return MayhemOCRResult{Text: txt, Confidence: 0.95}, nil
		}
	}
	return MayhemOCRResult{}, nil
}

func (o *r327ScriptedSlotOCR) RecognizeTitleBinarized(_ MayhemPixelView, rect image.Rectangle) (MayhemOCRResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.binCalls++
	o.callKinds = append(o.callKinds, "bin")
	idx := o.slotForRectLocked(rect)
	if idx >= 0 {
		if rem := o.binErrCounts[idx]; rem > 0 {
			o.binErrCounts[idx] = rem - 1
			err := o.binErr
			if err == nil {
				err = context.DeadlineExceeded
			}
			return MayhemOCRResult{}, err
		}
		if rem := o.binFailCounts[idx]; rem > 0 {
			o.binFailCounts[idx] = rem - 1
			return MayhemOCRResult{}, nil
		}
		if txt, ok := o.binTexts[idx]; ok && txt != "" {
			return MayhemOCRResult{Text: txt, Confidence: 0.93}, nil
		}
	}
	return MayhemOCRResult{}, nil
}

func (o *r327ScriptedSlotOCR) snapshotCallKinds() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.callKinds...)
}

func (o *r327ScriptedSlotOCR) setLayoutAndTexts(layout MayhemPanelLayout, texts map[int]string) {
	o.mu.Lock()
	o.layout = layout
	o.slotTexts = make(map[int]string, len(texts))
	for k, v := range texts {
		o.slotTexts[k] = v
	}
	o.mu.Unlock()
}

func (o *r327ScriptedSlotOCR) setFailCount(slotIdx, count int) {
	o.mu.Lock()
	if o.failCounts == nil {
		o.failCounts = map[int]int{}
	}
	o.failCounts[slotIdx] = count
	o.mu.Unlock()
}

func (o *r327ScriptedSlotOCR) snapshotTotalCalls() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.totalCalls
}

func r327DrainLastInGameMsg(t *testing.T, sub *mayhemOverlaySubscriber) (MayhemOverlayInGameMessage, bool) {
	t.Helper()
	frames := sub.drain()
	var last MayhemOverlayInGameMessage
	found := false
	for _, raw := range frames {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &head) == nil && head.Type == mayhemOverlayTargetInGame {
			var msg MayhemOverlayInGameMessage
			if err := json.Unmarshal(raw, &msg); err != nil {
				t.Fatalf("unmarshal in-game msg failed: %v raw=%s", err, raw)
			}
			last = msg
			found = true
		}
	}
	return last, found
}

// TestR327T29ReplayLastMatchSixCollapseExpandRoundAndCardsLocked 验收 AC1 + AC2：
// 回放末局发条(ch=61)事件序列：第 1 轮出现 -> 3 次重随（含 1028 首次未知 250ms 重试恢复）->
// 6 次收起再展开（含闪展开未落稳即收起），验证轮次始终保持 1、推荐结果逐字段完全一致、
// 已 ready 槽零额外 OCR、去重探窗生效；最后进入真实第 2 轮不同三张卡，正确递增到轮次 2 并取 Stage2 数据。
func TestR327T29ReplayLastMatchSixCollapseExpandRoundAndCardsLocked(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "r327-mayhem-round-lock-replay.json"))
	if err != nil {
		t.Fatalf("read replay fixture failed: %v", err)
	}
	var fx r327ReplayFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatalf("unmarshal replay fixture failed: %v", err)
	}

	// 构造发条英雄统计快照（与 T25.md 核验数据一致）。
	hero := &mayhemInGameHeroData{
		ChampionID:      fx.ChampionID,
		Patch:           fx.Patch,
		ChampionWinRate: fx.ChampionWinRate,
		Stages:          map[int]map[int64]mayhemInGameAugmentStat{},
		All:             map[int64]mayhemInGameAugmentStat{},
		AugmentNames:    map[int64]string{},
		Styles: []MayhemStyle{
			{
				Kind:      "topWinRate",
				Name:      "大招流",
				WinRate:   0.531,
				Games:     5200,
				CoreItems: []int{3089, 3157},
				Augments: []MayhemAugmentRef{
					{ID: 3055, Name: "终极循环往复", Core: true},
					{ID: 1088, Name: "虚幻武器", Core: true},
				},
			},
		},
	}
	for idStr, name := range fx.AugmentNames {
		id, _ := strconv.ParseInt(idStr, 10, 64)
		hero.AugmentNames[id] = name
	}
	for stStr, m := range fx.Stages {
		st, _ := strconv.Atoi(stStr)
		stageMap := make(map[int64]mayhemInGameAugmentStat, len(m))
		for idStr, v := range m {
			id, _ := strconv.ParseInt(idStr, 10, 64)
			stageMap[id] = mayhemInGameAugmentStat{
				Tier:       v.Tier,
				WinRate:    v.WinRate,
				PickRate:   v.PickRate,
				StageRank:  v.StageRank,
				StageTotal: v.StageTotal,
				Games:      v.Games,
			}
		}
		hero.Stages[st] = stageMap
	}
	for idStr, v := range fx.All {
		id, _ := strconv.ParseInt(idStr, 10, 64)
		hero.All[id] = mayhemInGameAugmentStat{
			Tier:       v.Tier,
			WinRate:    v.WinRate,
			PickRate:   v.PickRate,
			StageRank:  v.StageRank,
			StageTotal: v.StageTotal,
			Games:      v.Games,
		}
	}

	// 构造词典：3055 故意无图标模板（还原 3000+ 缺图走 OCR/缓存），1056/1028 共享碰撞图标（走 OCR），其余有唯一图标。
	collidingIcon := r327SynthIconVec(99001)
	iconOverride := map[int64][]byte{
		1056: collidingIcon,
		1028: collidingIcon,
	}
	var catalog []MayhemCatalogEntry
	for id, name := range hero.AugmentNames {
		rarity := MayhemRaritySilver
		if id == 1029 || id == 1068 || id == 1088 {
			rarity = MayhemRarityGold
		}
		entry := MayhemCatalogEntry{ID: id, Name: name, Rarity: rarity}
		if id != 3055 {
			if ov := iconOverride[id]; len(ov) == mayhemIconVecLen {
				entry.IconVec = ov
			} else {
				entry.IconVec = r327SynthIconVec(id)
			}
		}
		catalog = append(catalog, entry)
	}

	t0 := time.Date(2026, 12, 12, 11, 56, 8, 0, time.UTC)
	var clockMu sync.Mutex
	curNow := t0
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}

	matcher := NewMayhemCatalogMatcher(catalog, nil)
	titleCache := NewMayhemTitleCache(MayhemTitleCacheMaxEntries)
	ocr := &r327ScriptedSlotOCR{available: true}
	engCfg := DefaultMayhemEngineConfig()
	engCfg.Now = getNow
	eng := NewMayhemRecognizerEngine(matcher, titleCache, ocr, nil, nil, &engCfg)
	settings := MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true}
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:        MayhemCmdStart,
		Seq:        1,
		GameIDHash: fx.GameIDHash,
		ChampionID: fx.ChampionID,
		Patch:      fx.Patch,
		Settings:   &settings,
	})
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 15.0, Level: 3, GameMode: "KIWI"})

	// 搭建真实 app + mayhemOverlayHub + SSE 订阅者。
	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)
	hub := a.mayhemOverlayHub()
	var probeCalls atomic.Int32
	hub.mu.Lock()
	hub.inGameWarmNow = getNow
	hub.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) { return hero, nil }
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		probeCalls.Add(1)
		return MayhemGameWindow{
			Found:         true,
			Visible:       true,
			Foreground:    true,
			ScaleFactor:   1.0,
			ClientRect:    MayhemWindowRect{X: fx.GameRect.X, Y: fx.GameRect.Y, W: fx.GameRect.W, H: fx.GameRect.H},
			ClientRectDip: MayhemWindowRect{X: fx.GameRect.X, Y: fx.GameRect.Y, W: fx.GameRect.W, H: fx.GameRect.H},
		}, true
	}
	hub.mu.Unlock()
	sub, _, _, _, _ := hub.subscribe()
	defer hub.unsubscribe(sub)

	lay3, _ := ComputeMayhemLayout(fx.GameRect, 3, 1.0, nil)
	emptyView := r327CachedBasePanelFrame(fx.GameRect, 3, MayhemRaritySilver, false, true)

	pushToHub := func(stepOut MayhemStepOutput) {
		for _, ev := range stepOut.StateEvents {
			a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
				GameIDHash:  fx.GameIDHash,
				ChampionID:  fx.ChampionID,
				Patch:       fx.Patch,
				WindowMode:  MayhemWindowModeBorderless,
				OverlayEmit: true,
				Settings:    settings,
				State:       ev,
			})
		}
	}

	stepFrame := func(view MayhemPixelView, ts time.Time) MayhemStepOutput {
		setNow(ts)
		out := eng.ProcessFrame(MayhemFrameInput{
			View:      view,
			GameRect:  fx.GameRect,
			DPIScale:  1.0,
			Timestamp: ts,
		})
		pushToHub(out)
		return out
	}

	setSlotTexts := func(ids []int64) {
		m := make(map[int]string, len(ids))
		for i, id := range ids {
			m[i] = hero.AugmentNames[id]
		}
		ocr.setLayoutAndTexts(lay3, m)
	}

	var baselineMsg MayhemOverlayInGameMessage
	baselineCaptured := false
	ocrCallsAtBaseline := 0
	expandVerifyCount := 0
	var lastRound2Msg MayhemOverlayInGameMessage

	for stepIdx, st := range fx.Steps {
		baseTS := t0.Add(time.Duration(st.OffsetMs) * time.Millisecond)
		switch st.Action {
		case "appear":
			setSlotTexts(st.Slots)
			view := r327BuildCardsPanelFrame(fx.GameRect, st.Rarity, st.Slots, iconOverride, nil)
			stepFrame(view, baseTS)
			stepFrame(view, baseTS.Add(80*time.Millisecond))
			msg, ok := r327DrainLastInGameMsg(t, sub)
			if !ok || msg.Round != st.ExpectedRound {
				t.Fatalf("step %d appear: ok=%v round=%d want %d", stepIdx, ok, msg.Round, st.ExpectedRound)
			}

		case "reroll":
			setSlotTexts(st.Slots)
			if st.FailFirstOCRSlot > 0 {
				ocr.setFailCount(st.FailFirstOCRSlot, 1)
			}
			// 模拟单槽刷新烟雾（高帧差清旧）-> 新卡停稳 2 帧。
			smokeSlots := append([]int64(nil), st.Slots...)
			smokeSlots[st.RerollSlot] = 90000 + int64(stepIdx)
			smokeView := r327BuildCardsPanelFrame(fx.GameRect, st.Rarity, smokeSlots, iconOverride, nil)
			newView := r327BuildCardsPanelFrame(fx.GameRect, st.Rarity, st.Slots, iconOverride, nil)
			stepFrame(smokeView, baseTS)
			stepFrame(newView, baseTS.Add(80*time.Millisecond))
			stepFrame(newView, baseTS.Add(160*time.Millisecond))
			stepFrame(newView, baseTS.Add(240*time.Millisecond))
			if st.FailFirstOCRSlot > 0 {
				// 首次失败为 unknown，250ms 后自动重试恢复 ready。
				stepFrame(newView, baseTS.Add(520*time.Millisecond))
			}
			msg, ok := r327DrainLastInGameMsg(t, sub)
			if !ok || msg.Round != 1 {
				t.Fatalf("step %d reroll: expected visible round=1 msg, ok=%v msg=%+v", stepIdx, ok, msg)
			}
			if st.Slots[0] == 3055 && st.Slots[1] == 1056 && st.Slots[2] == 1028 {
				baselineMsg = msg
				baselineCaptured = true
				ocrCallsAtBaseline = ocr.snapshotTotalCalls()
				// R328 D16：校验第 1 轮口径：Games>0 全部下发原始胜率（3055: 48.5%, 1056: 48.9%/291场, 1028: 46.2%/186场），
				// 按贝叶斯收缩胜率（m=200）由 1056 获 ★推荐，且后续 6 次收起展开逐字段锁定不变。
				if baselineMsg.Cards[0].AugmentID != 3055 || baselineMsg.Cards[0].Recommended || baselineMsg.Cards[0].WinRate == nil || *baselineMsg.Cards[0].WinRate != 0.485 {
					t.Fatalf("unexpected round-1 baseline slot0: %+v", baselineMsg.Cards[0])
				}
				if baselineMsg.Cards[1].AugmentID != 1056 || baselineMsg.Cards[1].WinRate == nil || *baselineMsg.Cards[1].WinRate != 0.489 || baselineMsg.Cards[1].Games != 291 || !baselineMsg.Cards[1].Recommended {
					t.Fatalf("expected round-1 slot1 (1056) raw winRate 0.489 and D16 recommended, got %+v", baselineMsg.Cards[1])
				}
				if baselineMsg.Cards[2].AugmentID != 1028 || baselineMsg.Cards[2].WinRate == nil || *baselineMsg.Cards[2].WinRate != 0.462 || baselineMsg.Cards[2].Games != 186 || baselineMsg.Cards[2].Recommended {
					t.Fatalf("expected round-1 slot2 (1028) raw winRate 0.462 / 186 games, got %+v", baselineMsg.Cards[2])
				}
			}

		case "collapse":
			stepFrame(emptyView, baseTS)
			stepFrame(emptyView, baseTS.Add(80*time.Millisecond))
			if eng.Phase() != MayhemPhaseIdle || eng.CompletedRounds() != 0 || eng.CurrentRound() != st.ExpectedRound {
				t.Fatalf("step %d collapse: phase=%v completed=%d current=%d", stepIdx, eng.Phase(), eng.CompletedRounds(), eng.CurrentRound())
			}
			_ = sub.drain()

		case "flash_expand_collapse":
			// 模拟 L1623 闪展开：出现 2 帧后立刻收起，验证不会递增轮次也不会洗掉挂起的已识别槽位。
			setSlotTexts(st.Slots)
			view := r327BuildCardsPanelFrame(fx.GameRect, st.Rarity, st.Slots, iconOverride, nil)
			stepFrame(view, baseTS)
			stepFrame(view, baseTS.Add(80*time.Millisecond))
			stepFrame(emptyView, baseTS.Add(160*time.Millisecond))
			stepFrame(emptyView, baseTS.Add(240*time.Millisecond))
			if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 {
				t.Fatalf("step %d flash_expand_collapse mutated round: completed=%d current=%d", stepIdx, eng.CompletedRounds(), eng.CurrentRound())
			}
			_ = sub.drain()

		case "expand":
			if st.ExpectedRound >= 2 {
				eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdGameTick, GameTimeSec: 180.0, Level: 7, GameMode: "KIWI"})
			}
			setSlotTexts(st.Slots)
			view := r327BuildCardsPanelFrame(fx.GameRect, st.Rarity, st.Slots, iconOverride, nil)
			stepFrame(view, baseTS)
			stepFrame(view, baseTS.Add(80*time.Millisecond))
			msg, ok := r327DrainLastInGameMsg(t, sub)
			if !ok {
				t.Fatalf("step %d expand emitted no in-game message", stepIdx)
			}
			if st.ExpectedRound == 1 {
				expandVerifyCount++
				if !baselineCaptured {
					t.Fatal("baseline not captured before expand")
				}
				if eng.CurrentRound() != 1 || eng.CompletedRounds() != 0 {
					t.Fatalf("step %d expand#%d: engine round=%d completed=%d want 1/0", stepIdx, expandVerifyCount, eng.CurrentRound(), eng.CompletedRounds())
				}
				if msg.Round != 1 {
					t.Fatalf("step %d expand#%d: msg.Round=%d want 1", stepIdx, expandVerifyCount, msg.Round)
				}
				if !reflect.DeepEqual(msg.Cards, baselineMsg.Cards) {
					t.Fatalf("step %d expand#%d cards drifted!\ngot:  %+v\nwant: %+v", stepIdx, expandVerifyCount, msg.Cards, baselineMsg.Cards)
				}
				if gotOCR := ocr.snapshotTotalCalls(); gotOCR != ocrCallsAtBaseline {
					t.Fatalf("step %d expand#%d triggered extra OCR calls: got=%d baseline=%d", stepIdx, expandVerifyCount, gotOCR, ocrCallsAtBaseline)
				}
			} else {
				lastRound2Msg = msg
				if eng.CompletedRounds() != 1 || eng.CurrentRound() != 2 || msg.Round != 2 {
					t.Fatalf("step %d round2 transition failed: completed=%d engRound=%d msgRound=%d",
						stepIdx, eng.CompletedRounds(), eng.CurrentRound(), msg.Round)
				}
			}
		}
	}

	if expandVerifyCount != 5 {
		t.Fatalf("expected 5 full expands (+1 flash = 6 collapse/expand cycles), got %d", expandVerifyCount)
	}
	// 验证第 2 轮精准使用 Stages[2] 数据（1088 虚幻武器 56.4% OP #1/118 ★推荐）。
	if lastRound2Msg.Round != 2 || len(lastRound2Msg.Cards) != 3 {
		t.Fatalf("unexpected round 2 message: %+v", lastRound2Msg)
	}
	if lastRound2Msg.Cards[2].AugmentID != 1088 || !lastRound2Msg.Cards[2].Recommended ||
		lastRound2Msg.Cards[2].WinRate == nil || *lastRound2Msg.Cards[2].WinRate != 0.564 ||
		lastRound2Msg.Cards[2].StageTotal != 118 {
		t.Fatalf("round 2 did not load Stages[2] stats: %+v", lastRound2Msg.Cards)
	}
	if probeCalls.Load() == 0 {
		t.Fatal("expected probeGameWindow to be called at least once")
	}
}

// TestR327T29EngineRoundSuspendAdvanceAndUncertainGuard 验证轮次挂起、部分重随恢复、
// 4 卡支持、同图标不同标题换轮、黑屏挂起不递增，以及判据不确定时宁可不自增。
func TestR327T29EngineRoundSuspendAdvanceAndUncertainGuard(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	t.Run("PartialRerollResumeAndSameIconDifferentTitleAdvance", func(t *testing.T) {
		sharedIcon := r327SynthIconVec(77777)
		catalog := []MayhemCatalogEntry{
			{ID: 1101, Name: "甲卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
			{ID: 1102, Name: "乙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
			{ID: 1103, Name: "丙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
			{ID: 1201, Name: "丁卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
			{ID: 1202, Name: "戊卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
			{ID: 1203, Name: "己卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		}
		lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		iconMap := map[int64][]byte{1101: sharedIcon, 1102: sharedIcon, 1103: sharedIcon, 1201: sharedIcon, 1202: sharedIcon, 1203: sharedIcon}
		r1View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, iconMap, nil)
		r1OneChanged := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1203}, iconMap, nil)
		r2SameIconsDiffTitles := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1201, 1202, 1203}, iconMap, nil)
		emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, false, true)

		// 进入第 1 轮。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		out1 := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		if len(out1.StateEvents) != 1 || out1.StateEvents[0].Round != 1 {
			t.Fatalf("expected round 1 appear, got %+v", out1.StateEvents)
		}
		callsAfterR1 := ocr.snapshotTotalCalls()

		// 收起 -> 展开时其中 1 张变化（2/3 重合）：应恢复为同一轮（round=1），且重合的 2 张跳过 OCR。
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(200 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(280 * time.Millisecond)})
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "己卡"})
		eng.ProcessFrame(MayhemFrameInput{View: r1OneChanged, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		outResume := eng.ProcessFrame(MayhemFrameInput{View: r1OneChanged, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		if len(outResume.StateEvents) != 1 || outResume.StateEvents[0].Round != 1 || eng.CompletedRounds() != 0 {
			t.Fatalf("expected 2/3 match to stay round 1, completed=%d events=%+v", eng.CompletedRounds(), outResume.StateEvents)
		}
		// 仅变化的槽 2 调了 1 次 OCR，槽 0/1 复用原状态未调 OCR。
		if delta := ocr.snapshotTotalCalls() - callsAfterR1; delta != 1 {
			t.Fatalf("expected exactly 1 OCR call for the changed slot, got delta=%d", delta)
		}

		// 收起 -> 出现同图标但三张标题全不同的新卡组：必须判定为第 2 轮（不被同图标误导）。
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(600 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(680 * time.Millisecond)})
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "丁卡", 1: "戊卡", 2: "己卡"})
		eng.ProcessFrame(MayhemFrameInput{View: r2SameIconsDiffTitles, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(900 * time.Millisecond)})
		outR2 := eng.ProcessFrame(MayhemFrameInput{View: r2SameIconsDiffTitles, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(980 * time.Millisecond)})
		if len(outR2.StateEvents) != 1 || outR2.StateEvents[0].Round != 2 || eng.CompletedRounds() != 1 {
			t.Fatalf("expected distinct titles with colliding icons to advance to round 2, completed=%d events=%+v", eng.CompletedRounds(), outR2.StateEvents)
		}
	})

	t.Run("UncertainAnimationDoesNotPrematurelyAdvanceThenResolves", func(t *testing.T) {
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		r1View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1001, 1002, 1003}, nil, nil)
		// 模拟淡入动画中两帧像素差异极大（unstable），直到第 3 帧才停稳为真正第 2 轮新卡组。
		animFrameA := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{2001, 2002, 2003}, nil, nil)
		r2Stable := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{3001, 3002, 3003}, nil, nil)
		emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, false, true)

		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 展开两帧互不相同（iconMAD > StableIconMAD），enterActive 时判据不确定 -> 宁可不自增且不向 Hub 推送旧轮 loading！
		eng.ProcessFrame(MayhemFrameInput{View: animFrameA, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		outUncertain := eng.ProcessFrame(MayhemFrameInput{View: r2Stable, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 || len(outUncertain.StateEvents) != 0 {
			t.Fatalf("uncertain animation frame must not increment round or emit stale round loading: completed=%d current=%d events=%+v",
				eng.CompletedRounds(), eng.CurrentRound(), outUncertain.StateEvents)
		}

		// 下一帧 r2Stable 停稳 -> 确认是不同卡组，安全推进到第 2 轮并补发第 2 轮 appear 首帧。
		outConfirmed := eng.ProcessFrame(MayhemFrameInput{View: r2Stable, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
		if eng.CompletedRounds() != 1 || eng.CurrentRound() != 2 || len(outConfirmed.StateEvents) != 1 || outConfirmed.StateEvents[0].Round != 2 || outConfirmed.StateEvents[0].Trigger != MayhemTriggerAppear {
			t.Fatalf("stable new deck should advance to round 2 with appear: completed=%d current=%d events=%+v",
				eng.CompletedRounds(), eng.CurrentRound(), outConfirmed.StateEvents)
		}
	})

	t.Run("BlackFrameSuspendPreservesRound", func(t *testing.T) {
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		r1View := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1010, 1011, 1012}, nil, nil)
		blackView := NewMayhemPixelViewFromImage(image.NewNRGBA(image.Rect(0, 0, 640, 360)), image.Point{})

		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: blackView, GameRect: MayhemRecognizerRect{W: 640, H: 360}, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: blackView, GameRect: MayhemRecognizerRect{W: 640, H: 360}, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		outBack := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 || len(outBack.StateEvents) != 1 || outBack.StateEvents[0].Round != 1 {
			t.Fatalf("resume after black frames must stay on round 1: completed=%d current=%d events=%+v",
				eng.CompletedRounds(), eng.CurrentRound(), outBack.StateEvents)
		}
	})
}

// TestR327T29OverlayHubRoundLockUnidirectionalUpgradeRerollAndSettings 验证 Hub 结果锁、
// 软隐藏保留、单向升级、禁止退化、流派后到不改写已锁定统计、重随更新、设置变更重算与去重探窗。
func TestR327T29OverlayHubRoundLockUnidirectionalUpgradeRerollAndSettings(t *testing.T) {
	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)
	hub := a.mayhemOverlayHub()

	var mu sync.Mutex
	curHero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.492,
		AugmentNames:    map[int64]string{3055: "", 1056: "由心及物", 1028: "侵蚀", 2018: "护盾专家"},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				3055: {Tier: "B", WinRate: 0.485, PickRate: 0.064, StageRank: 43, StageTotal: 111, Games: 1271},
				1056: {Tier: "B", WinRate: 0.489, PickRate: 0.015, StageRank: 36, StageTotal: 111, Games: 291},
				1028: {Tier: "A", WinRate: 0.515, PickRate: 0.050, StageRank: 12, StageTotal: 111, Games: 900},
				2018: {Tier: "S", WinRate: 0.540, PickRate: 0.070, StageRank: 5, StageTotal: 111, Games: 1500},
			},
		},
		Styles: nil, // 首阶段故意未就绪流派
	}
	var statsLoaded atomic.Bool
	var heroLoadCalls atomic.Int32
	var probeCalls atomic.Int32
	nowBase := time.Date(2026, 12, 12, 12, 10, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curTime := nowBase

	hub.mu.Lock()
	hub.inGameWarmNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	hub.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) {
		heroLoadCalls.Add(1)
		if !statsLoaded.Load() {
			return nil, nil
		}
		mu.Lock()
		cp := *curHero
		mu.Unlock()
		return &cp, nil
	}
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		probeCalls.Add(1)
		return MayhemGameWindow{
			Found:         true,
			Visible:       true,
			Foreground:    true,
			ScaleFactor:   1.0,
			ClientRect:    MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
			ClientRectDip: MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
		}, true
	}
	hub.mu.Unlock()

	sub, _, _, _, _ := hub.subscribe()
	defer hub.unsubscribe(sub)

	mkUpdate := func(trigger string, rect MayhemRecognizerRect, slots ...MayhemRecognizerSlotState) MayhemInGameStateUpdate {
		return MayhemInGameStateUpdate{
			GameIDHash:  "lockhash00000001",
			ChampionID:  61,
			Patch:       "16.24",
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type:      MayhemMsgState,
				Visible:   true,
				Trigger:   trigger,
				Round:     1,
				Rarity:    MayhemRaritySilver,
				CardCount: len(slots),
				GameRect:  rect,
				Slots:     slots,
			},
		}
	}
	rect1080 := MayhemRecognizerRect{W: 1920, H: 1080}

	// 1. 首帧 statsReady=false，且槽 2 为 loading -> 骨架态。
	a.HandleMayhemRecognizerInGameState(mkUpdate(MayhemTriggerAppear, rect1080,
		MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
		MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusLoading, AugmentID: 0},
	))
	m1, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m1.StatsReady || m1.StylesReady || m1.Cards[0].WinRate != nil {
		t.Fatalf("step 1 expected pending stats skeleton, got ok=%v msg=%+v", ok, m1)
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("expected 1 window probe on initial frame, got %d", probeCalls.Load())
	}

	// 2. statsReady: false -> true（此时仍无流派，槽 2 从 loading -> unknown）：
	// 按 D9 槽 2 仍为 unknown 时整组不得亮推荐角标，但已识别槽 0 照常展示胜率 48.5%。
	statsLoaded.Store(true)
	a.HandleMayhemRecognizerInGameState(mkUpdate(MayhemTriggerUpdate, rect1080,
		MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
		MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusUnknown, AugmentID: 0},
	))
	m2, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || !m2.StatsReady || m2.StylesReady || m2.Cards[0].WinRate == nil || *m2.Cards[0].WinRate != 0.485 || m2.Cards[0].Recommended || m2.Cards[1].Recommended || m2.Cards[2].Recommended {
		t.Fatalf("step 2 expected statsReady=true with slot0 stats and D9 no recommended while slot2 unknown, got %+v", m2)
	}
	// 同一游戏窗口尺寸且 2s TTL 内，probeGameWindow 绝不重复调用！
	if probeCalls.Load() != 1 {
		t.Fatalf("expected cached window probe (still 1 call), got %d", probeCalls.Load())
	}

	// 3. 纯函数严格过滤非法 Arena ID (<1000)：传入 ID=28 时清空该槽指标且整组不亮推荐。
	a.HandleMayhemRecognizerInGameState(mkUpdate(MayhemTriggerUpdate, rect1080,
		MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
		MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 28},
	))
	m3, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m3.Cards[2].WinRate != nil || m3.Cards[2].Name != "" || m3.Cards[0].Recommended || m3.Cards[2].Recommended {
		t.Fatalf("Arena ID (<1000) must clear card metrics and suppress recommendation, got %+v", m3.Cards)
	}

	// 4. stylesReady: false -> true 单向升级：单局冻结快照保护已加载的统计不被底层篡改（仍为 0.485），仅补齐 StyleFit 和空名称；
	// 且槽 2 仍为 unknown，按 D9 依然不亮推荐角标。
	mu.Lock()
	curHero.AugmentNames[3055] = "终极循环往复"
	curHero.Stages[1][3055] = mayhemInGameAugmentStat{Tier: "OP", WinRate: 0.99, PickRate: 0.99, StageRank: 1, StageTotal: 111, Games: 99999}
	curHero.Styles = []MayhemStyle{
		{
			Kind:      "topWinRate",
			Name:      "大招冷却流",
			CoreItems: []int{3089, 3157},
			Augments:  []MayhemAugmentRef{{ID: 3055, Name: "终极循环往复", Core: true}},
		},
	}
	mu.Unlock()
	a.HandleMayhemRecognizerInGameState(mkUpdate(MayhemTriggerUpdate, rect1080,
		MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
		MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusUnknown, AugmentID: 0},
	))
	m4, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || !m4.StylesReady || m4.Cards[0].StyleFit == nil || m4.Cards[0].StyleFit.Name != "大招冷却流" || m4.Cards[0].Name != "终极循环往复" {
		t.Fatalf("step 4 expected StyleFit & Name backfill, got %+v", m4)
	}
	if m4.Cards[0].WinRate == nil || *m4.Cards[0].WinRate != 0.485 || m4.Cards[0].Tier != "B" || m4.Cards[0].Games != 1271 || m4.Cards[0].Recommended {
		t.Fatalf("frozen hero snapshot must keep stats 0.485 and D9 no recommended while slot2 unknown, got %+v", m4.Cards[0])
	}

	// 5. 槽 2 从 unknown -> ready(1028)（卡组一直可见）：全部槽位就绪后一次性点亮唯一推荐角标（槽 2 51.5%），
	// 同可见轮 2s TTL 内连续 update 复用探窗缓存，不额外探窗。
	mu.Lock()
	curHero.Stages[1][3055] = mayhemInGameAugmentStat{Tier: "B", WinRate: 0.485, PickRate: 0.064, StageRank: 43, StageTotal: 111, Games: 1271}
	mu.Unlock()
	a.HandleMayhemRecognizerInGameState(mkUpdate(MayhemTriggerUpdate, rect1080,
		MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
		MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	))
	m6, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m6.Cards[0].Status != MayhemSlotStatusReady || m6.Cards[0].AugmentID != 3055 {
		t.Fatalf("slot 0 unexpected after slot 2 ready: %+v", m6.Cards)
	}
	if m6.Cards[2].Status != MayhemSlotStatusReady || m6.Cards[2].AugmentID != 1028 || !m6.Cards[2].Recommended || m6.Cards[0].Recommended {
		t.Fatalf("all slots ready should compute recommendation to slot2 (51.5%%), got %+v", m6.Cards)
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("expected cached window probe on update within TTL (still 1 call), got %d", probeCalls.Load())
	}

	// 6. 软隐藏（收起）后再展开同卡组：命中记忆化缓存与完整英雄缓存，零额外调 loadInGameHeroFn，结果逐字段一致；
	// 同时软隐藏清除了探窗缓存且 appear 首帧重新探窗，避免 Alt+Tab 后陈旧前台状态滞留。
	loadsBeforeCollapse := heroLoadCalls.Load()
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	a.HandleMayhemRecognizerInGameState(mkUpdate(MayhemTriggerAppear, rect1080,
		MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
		MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	))
	m5, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || !reflect.DeepEqual(m5.Cards, m6.Cards) {
		t.Fatalf("expand after soft hide must hit memo cache identically!\ngot:  %+v\nwant: %+v", m5.Cards, m6.Cards)
	}
	if heroLoadCalls.Load() != loadsBeforeCollapse {
		t.Fatalf("cached expand should skip hero reload: before=%d after=%d", loadsBeforeCollapse, heroLoadCalls.Load())
	}
	if probeCalls.Load() != 2 {
		t.Fatalf("soft hide + appear must re-probe game window (2 calls), got %d", probeCalls.Load())
	}

	// 6b. 误识别纠正更新：非 reroll 帧将 ready(1056) 纠正为有效新 ID ready(2018) 必须放行并重算推荐角标，
	// 同时同步更新追踪器 slotIDs/deckIDs，确保纠错后收起再展开仍保持第 1 轮、推荐与胜率逐字段不变。
	a.HandleMayhemRecognizerInGameState(mkUpdate(MayhemTriggerUpdate, rect1080,
		MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2018},
		MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	))
	m6b, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m6b.Round != 1 || m6b.Cards[1].Status != MayhemSlotStatusReady || m6b.Cards[1].AugmentID != 2018 || !m6b.Cards[1].Recommended || m6b.Cards[2].Recommended {
		t.Fatalf("misrecognition correction ready(1056)->ready(2018) must update card and recommendation, got round=%d cards=%+v", m6b.Round, m6b.Cards)
	}
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	a.HandleMayhemRecognizerInGameState(mkUpdate(MayhemTriggerAppear, rect1080,
		MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2018},
		MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	))
	m6bExpand, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m6bExpand.Round != 1 || !reflect.DeepEqual(m6bExpand.Cards, m6b.Cards) {
		t.Fatalf("collapse and expand after visible correction must keep round 1 and identical cards!\ngot:  round=%d cards=%+v\nwant: round=1 cards=%+v", m6bExpand.Round, m6bExpand.Cards, m6b.Cards)
	}
	if probeCalls.Load() != 3 {
		t.Fatalf("expected re-probe on appear after 6b soft hide (3 calls), got %d", probeCalls.Load())
	}

	// 7. 真实重随 trigger="reroll"：槽 1 重随回 1056 -> 合法更新并切回槽 2 推荐，随后再重随成 2018。
	a.HandleMayhemRecognizerInGameState(mkUpdate(MayhemTriggerReroll, rect1080,
		MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1056},
		MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	))
	_ = sub.drain()
	a.HandleMayhemRecognizerInGameState(mkUpdate(MayhemTriggerReroll, rect1080,
		MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2018},
		MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	))
	m7, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m7.Cards[1].AugmentID != 2018 || !m7.Cards[1].Recommended || m7.Cards[2].Recommended {
		t.Fatalf("reroll should update card and recompute recommendation to slot1 (54.0%%), got %+v", m7.Cards)
	}

	// 8. 设置变更（关闭 RecommendBadge 与 StyleFitHint）：清空锁并立即重算。
	offSub := defaultMayhemAssistSettings()
	offSub.RecommendBadge = false
	offSub.StyleFitHint = false
	setCachedMayhemAssistSettings(a.storage, offSub)
	hub.onSettingsChanged()
	m8, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m8.Cards[1].Recommended || m8.Cards[0].StyleFit != nil {
		t.Fatalf("settings change should clear lock and disable badge/styleFit, got %+v", m8.Cards)
	}

	// 9. 窗口探测 TTL 过期触发重新探窗。
	clockMu.Lock()
	curTime = curTime.Add(mayhemInGameWindowProbeCacheTTL + 100*time.Millisecond)
	clockMu.Unlock()
	a.HandleMayhemRecognizerInGameState(mkUpdate(MayhemTriggerUpdate, rect1080,
		MayhemRecognizerSlotState{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055},
		MayhemRecognizerSlotState{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2018},
		MayhemRecognizerSlotState{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	))
	_ = sub.drain()
	if probeCalls.Load() != 4 {
		t.Fatalf("expected window re-probe after TTL expiry (4 calls), got %d", probeCalls.Load())
	}

	// 10. 离局 destroy=true 清空当前轮次追踪、记忆化缓存与探窗缓存。
	a.HideMayhemInGameOverlay(true)
	hub.mu.Lock()
	roundValid := hub.inGameCurrentRound.valid
	memoLen := len(hub.inGameMemoCache)
	probeValid := hub.inGameWindowProbeCache.valid
	hub.mu.Unlock()
	if roundValid || memoLen != 0 || probeValid {
		t.Fatalf("destroy hide must clear round tracker, memo cache and probe cache: round=%v memo=%d probe=%v", roundValid, memoLen, probeValid)
	}
}

// TestR327T29UnknownRetryIntervalCapAndMicroChangeRecovery 验收 AC3 引擎重试部分：
// 非遮挡 unknown 槽按 250ms 间隔自动重试，最多 5 次；重试成功即转 ready 并发出 update 事件；
// 持续失败达 5 次上限后停止调 OCR；Tooltip 遮挡槽不触发非遮挡定时重试。
func TestR327T29UnknownRetryIntervalCapAndMicroChangeRecovery(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 12, 20, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(88001)
	catalog := []MayhemCatalogEntry{
		{ID: 1028, Name: "侵蚀", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 2064, Name: "快步", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 2018, Name: "护盾专家", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2018)},
		{ID: 1087, Name: "台风", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1087)},
	}
	iconOverride := map[int64][]byte{1028: sharedIcon, 2064: sharedIcon}
	panelView := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{2018, 2064, 1087}, iconOverride, nil)

	t.Run("RecoversOnSecondRetryWith250msInterval", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{
			available:     true,
			binTexts:      map[int]string{1: "快步"},
			binFailCounts: map[int]int{1: 1}, // 初识二值化空返回，第 2 次重试（交替至二值化）成功
		}
		ocr.setLayoutAndTexts(lay3, map[int]string{1: "快步"})
		// 初识与第 1 次重试（RawOnly）均失败，第 2 次重试（BinarizedOnly）成功。
		ocr.setFailCount(1, 2)

		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 出现 2 帧：slot 1 首帧 Raw+Bin 均失败 -> unknown（raw=1, bin=1）。
		eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		outAppear := eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		if len(outAppear.StateEvents) != 1 || outAppear.StateEvents[0].Slots[1].Status != MayhemSlotStatusUnknown {
			t.Fatalf("expected slot 1 initial unknown, got %+v", outAppear.StateEvents)
		}
		if ocr.snapshotTotalCalls() != 1 {
			t.Fatalf("expected 1 raw OCR call on appear, got %d", ocr.snapshotTotalCalls())
		}

		// 未满 250ms（+160ms, +240ms）：不触发重试。
		eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(320 * time.Millisecond)})
		if ocr.snapshotTotalCalls() != 1 {
			t.Fatalf("should not retry before 250ms elapsed, calls=%d", ocr.snapshotTotalCalls())
		}

		// 满 250ms（t0+330ms）：第 1 次重试走 RawOnly（仍失败 -> raw=2, bin=1，不发射多余状态事件）。
		outRetry1 := eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(330 * time.Millisecond)})
		if ocr.snapshotTotalCalls() != 2 || len(outRetry1.StateEvents) != 0 {
			t.Fatalf("retry #1 should run once and stay quiet on failure: calls=%d events=%+v", ocr.snapshotTotalCalls(), outRetry1.StateEvents)
		}

		// 再满 250ms（t0+580ms）：第 2 次重试交替走 BinarizedOnly 成功 -> slot 1 转 ready(2064) 并立刻发出 MayhemTriggerUpdate！
		outRetry2 := eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(580 * time.Millisecond)})
		ocr.mu.Lock()
		gotRaw, gotBin := ocr.totalCalls, ocr.binCalls
		ocr.mu.Unlock()
		if gotRaw != 2 || gotBin != 2 {
			t.Fatalf("expected raw=2 bin=2 after alternating 2nd retry, got raw=%d bin=%d", gotRaw, gotBin)
		}
		if len(outRetry2.StateEvents) != 1 || outRetry2.StateEvents[0].Trigger != MayhemTriggerUpdate ||
			outRetry2.StateEvents[0].Slots[1].Status != MayhemSlotStatusReady || outRetry2.StateEvents[0].Slots[1].AugmentID != 2064 {
			t.Fatalf("expected update event with slot 1 ready(2064), got %+v", outRetry2.StateEvents)
		}
		if len(outRetry2.DiagEvents) != 1 || outRetry2.DiagEvents[0].Payload["trigger"] != MayhemTriggerUpdate {
			t.Fatalf("expected update diag event after unknown recovery, got %+v", outRetry2.DiagEvents)
		}
	})

	t.Run("StopsAfterMaxFiveRetries", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{1: "快步"})
		ocr.setFailCount(1, 99) // 永远失败

		engCfg := DefaultMayhemEngineConfig()
		if engCfg.UnknownRetryInterval != 250*time.Millisecond || engCfg.UnknownMaxRetries != 5 {
			t.Fatalf("unexpected default retry config: interval=%v max=%d", engCfg.UnknownRetryInterval, engCfg.UnknownMaxRetries)
		}
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})

		// 持续推进 20 次 300ms 静止帧（共 6 秒），严格最多只重试 5 次（初识 2 次 + 5 次重试每次严格 1 次 = 总 7 次），
		// 且静止重试按奇偶交替使用 RawOnly / BinarizedOnly（raw=1+3=4, bin=1+2=3）。
		for k := 1; k <= 20; k++ {
			eng.ProcessFrame(MayhemFrameInput{
				View:      panelView,
				GameRect:  rect,
				DPIScale:  1.0,
				Timestamp: t0.Add(80*time.Millisecond + time.Duration(k)*300*time.Millisecond),
			})
		}
		ocr.mu.Lock()
		gotRaw, gotBin := ocr.totalCalls, ocr.binCalls
		ocr.mu.Unlock()
		if gotRaw != 4 || gotBin != 3 || gotRaw+gotBin != 7 {
			t.Fatalf("expected initial(raw+bin) + 5 alternating retries (raw=4, bin=3, total=7), got raw=%d bin=%d", gotRaw, gotBin)
		}
	})

	t.Run("MicroChangeHardCappedAtFiveRetries", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{1: "快步"})
		ocr.setFailCount(1, 99) // 永远失败

		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 构造两帧微弱图标抖动（iconMAD ~ 3，介于 1.5 与 StableIconMAD=5.5 之间），交替输入模拟流光微变。
		jitterView := r327CloneModifySlotROIs(panelView, lay3, []int{1}, 3, 0, false)
		eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})

		for k := 1; k <= 25; k++ {
			v := panelView
			if k%2 == 1 {
				v = jitterView
			}
			eng.ProcessFrame(MayhemFrameInput{
				View:      v,
				GameRect:  rect,
				DPIScale:  1.0,
				Timestamp: t0.Add(80*time.Millisecond + time.Duration(k)*120*time.Millisecond),
			})
		}
		ocr.mu.Lock()
		rawCalls := ocr.totalCalls
		binCalls := ocr.binCalls
		ocr.mu.Unlock()
		if rawCalls != 4 || binCalls != 3 || rawCalls+binCalls != 7 {
			t.Fatalf("micro-change must NOT exceed 5 alternating retries: got rawCalls=%d binCalls=%d (want 4/3)", rawCalls, binCalls)
		}
	})

	t.Run("ThreeUnknownSlotsControlPerFrameOCRBudget", func(t *testing.T) {
		allColliding := map[int64][]byte{2018: sharedIcon, 2064: sharedIcon, 1087: sharedIcon}
		cat3 := []MayhemCatalogEntry{
			{ID: 1028, Name: "侵蚀", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
			{ID: 2064, Name: "快步", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
			{ID: 2018, Name: "护盾专家", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
			{ID: 1087, Name: "台风", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		}
		allUnknownView := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{2018, 2064, 1087}, allColliding, nil)
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "", 1: "", 2: ""})

		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(cat3, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		snapshotBoth := func() int {
			ocr.mu.Lock()
			defer ocr.mu.Unlock()
			return ocr.totalCalls + ocr.binCalls
		}

		// 初识帧：3 槽均需 OCR，但单帧最多追加 1 次二值化兜底（总 OCR <= 4，而非 6）。
		eng.ProcessFrame(MayhemFrameInput{View: allUnknownView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: allUnknownView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		afterInit := snapshotBoth()
		if afterInit > 4 {
			t.Fatalf("initial frame with 3 unknown slots exceeded OCR budget: got %d calls (want <= 4)", afterInit)
		}

		// 随后每次 300ms 静止重试帧：3 槽每槽严格仅 1 次 OCR（单帧增量 <= 3，绝不跑到 6）。
		prev := afterInit
		for k := 1; k <= 5; k++ {
			eng.ProcessFrame(MayhemFrameInput{
				View:      allUnknownView,
				GameRect:  rect,
				DPIScale:  1.0,
				Timestamp: t0.Add(80*time.Millisecond + time.Duration(k)*300*time.Millisecond),
			})
			cur := snapshotBoth()
			if delta := cur - prev; delta > 3 {
				t.Fatalf("retry #%d with 3 unknown slots ran %d OCR calls in one frame (want <= 3)", k, delta)
			}
			prev = cur
		}
		// 超过 5 次重试后零新增 OCR。
		eng.ProcessFrame(MayhemFrameInput{
			View:      allUnknownView,
			GameRect:  rect,
			DPIScale:  1.0,
			Timestamp: t0.Add(80*time.Millisecond + 6*300*time.Millisecond),
		})
		if afterCap := snapshotBoth(); afterCap != prev {
			t.Fatalf("expected 0 OCR calls after 5 retries cap, got delta=%d", afterCap-prev)
		}
	})

	t.Run("TooltipBlockedSlotDoesNotUseNonBlockedTimerRetry", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{1: "快步"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		blockedView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, true, false)
		eng.ProcessFrame(MayhemFrameInput{View: blockedView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: blockedView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		for k := 1; k <= 5; k++ {
			eng.ProcessFrame(MayhemFrameInput{
				View:      blockedView,
				GameRect:  rect,
				DPIScale:  1.0,
				Timestamp: t0.Add(80*time.Millisecond + time.Duration(k)*300*time.Millisecond),
			})
		}
		if got := ocr.snapshotTotalCalls(); got != 0 {
			t.Fatalf("tooltip-blocked slots must never call OCR via timer retry, got %d", got)
		}
	})
}

// TestR327T29SupervisorCatalogFilterArenaAndQuota64 验收 AC3 supervisor 词典过滤与配额 64：
// 过滤全部 ID < 1000 的斗魂竞技场重复条目，防止同名冲突与配额耗尽，确保 3000+ 新海斗项顺利拉到图标且配额上限为 64。
func TestR327T29SupervisorCatalogFilterArenaAndQuota64(t *testing.T) {
	if defaultMayhemSupervisorMaxLCUIconFetch != 64 {
		t.Fatalf("defaultMayhemSupervisorMaxLCUIconFetch = %d, want 64", defaultMayhemSupervisorMaxLCUIconFetch)
	}
	bundled := []MayhemCatalogEntry{
		{ID: 1028, Name: "侵蚀", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1028)},
		{ID: 1056, Name: "由心及物", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1056)},
	}

	// 构造 120 条 Arena (ID 1..120，含 3/28/56) + 45 条 3000+ 新海斗项（含 3055 终极循环往复）。
	var lcu []gameplayAugment
	for id := int64(1); id <= 120; id++ {
		name := "斗魂海克斯" + strconv.FormatInt(id, 10)
		if id == 28 {
			name = "侵蚀"
		} else if id == 56 {
			name = "由心及物"
		}
		lcu = append(lcu, gameplayAugment{
			ID:       id,
			Name:     name,
			Rarity:   "kSilver",
			IconPath: "/lol-game-data/assets/v1/arena/" + strconv.FormatInt(id, 10) + ".png",
		})
	}
	for i := 0; i < 45; i++ {
		id := int64(3050 + i)
		name := "海斗新卡" + strconv.FormatInt(id, 10)
		if id == 3055 {
			name = "终极循环往复"
		}
		lcu = append(lcu, gameplayAugment{
			ID:       id,
			Name:     name,
			Rarity:   "kSilver",
			IconPath: "/lol-game-data/assets/v1/mayhem/" + strconv.FormatInt(id, 10) + ".png",
		})
	}

	var fetchedPaths []string
	var fetchMu sync.Mutex
	merged := mergeLCUMayhemCatalog(bundled, lcu, defaultMayhemSupervisorMaxLCUIconFetch, func(primary, _ string) ([]byte, bool) {
		fetchMu.Lock()
		fetchedPaths = append(fetchedPaths, primary)
		fetchMu.Unlock()
		return r327SynthIconVec(int64(len(fetchedPaths) + 5000)), true
	})

	byID := map[int64]MayhemCatalogEntry{}
	for _, e := range merged {
		if e.ID < 1000 {
			t.Fatalf("Arena augment ID < 1000 leaked into mayhem catalog: %+v", e)
		}
		byID[e.ID] = e
	}
	for _, p := range fetchedPaths {
		if strings.Contains(p, "/arena/") {
			t.Fatalf("Arena augment consumed LCU icon fetch quota: %s", p)
		}
	}
	if len(fetchedPaths) != 45 {
		t.Fatalf("expected all 45 new 3000+ mayhem augments to fetch icons, got %d", len(fetchedPaths))
	}
	if e3055, ok := byID[3055]; !ok || len(e3055.IconVec) != mayhemIconVecLen {
		t.Fatalf("expected 3055 with fetched icon vector, got ok=%v entry=%+v", ok, e3055)
	}

	// 验证超过 64 条缺图标海斗项时严格遵守配额上限 64。
	var manyMayhem []gameplayAugment
	for i := 0; i < 80; i++ {
		id := int64(4000 + i)
		manyMayhem = append(manyMayhem, gameplayAugment{
			ID:       id,
			Name:     "新海斗" + strconv.FormatInt(id, 10),
			Rarity:   "kGold",
			IconPath: "/lol-game-data/assets/v1/mayhem/" + strconv.FormatInt(id, 10) + ".png",
		})
	}
	var quotaCount atomic.Int32
	mergedMany := mergeLCUMayhemCatalog(nil, manyMayhem, defaultMayhemSupervisorMaxLCUIconFetch, func(_, _ string) ([]byte, bool) {
		n := quotaCount.Add(1)
		return r327SynthIconVec(int64(n)), true
	})
	if quotaCount.Load() != 64 {
		t.Fatalf("expected icon fetch quota strictly capped at 64, got %d", quotaCount.Load())
	}
	if len(mergedMany) != 80 {
		t.Fatalf("all 80 mayhem text entries should remain in catalog even past icon quota, got %d", len(mergedMany))
	}
}

// TestR327T29OCRMatch1028NoFalsePositiveCacheAndBinarization 验收 AC3 OCR 修复全链路：
// 1. 1028 侵蚀同名竞争不互抵 margin 且优先海斗 ID>=1000；
// 2. 不引入新误识（相近不同名、错字、单字、乱码严格拒绝）；
// 3. 无图标模板条目 3055 命中严格低汉明距缓存补查 + 低落盘阈值会话级去重缓存不污染落盘；
// 4. OCR 白底黑字二值化预处理（16px 白边、2 字短词 2x 放大、反色高对比、低对比降级）及 RecognizeSlot 二值化兜底。
func TestR327T29OCRMatch1028NoFalsePositiveCacheAndBinarization(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)

	// 1. 1028 同名互抵修复 + 严格防新误识。
	sameIcon := r327SynthIconVec(1028)
	matcher := NewMayhemCatalogMatcher([]MayhemCatalogEntry{
		{ID: 28, Name: "侵蚀", Rarity: MayhemRaritySilver, IconVec: sameIcon},
		{ID: 1028, Name: "侵蚀", Rarity: MayhemRaritySilver, IconVec: sameIcon},
		{ID: 2064, Name: "快步", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2064)},
		{ID: 2099, Name: "快跑", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2099)},
		{ID: 2100, Name: "侵害", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2100)},
		{ID: 3055, Name: "终极循环往复", Rarity: MayhemRaritySilver}, // 缺图标模板
	}, nil)

	iconCands := []MayhemMatchCandidate{
		{AugmentID: 28, Name: "侵蚀", Rarity: MayhemRaritySilver, Score: 0.96},
		{AugmentID: 1028, Name: "侵蚀", Rarity: MayhemRaritySilver, Score: 0.96},
	}
	cand, margin, sim := matcher.MatchOCRText("侵蚀", MayhemRaritySilver, iconCands)
	if cand.AugmentID != 1028 || sim < 0.99 || margin < 0.10 {
		t.Fatalf("expected 1028 with healthy margin when 28/1028 share name, got cand=%+v margin=%.3f sim=%.3f", cand, margin, sim)
	}
	// 带 1 个噪点字（sim=0.704）在候选集内应仍可匹配 1028。
	candNoisy, marginNoisy, simNoisy := matcher.MatchOCRText("侵蚀1", MayhemRaritySilver, iconCands)
	if candNoisy.AugmentID != 1028 || simNoisy < 0.55 || marginNoisy < 0.10 {
		t.Fatalf("expected noisy 2-char title in candidate pool to match 1028, got cand=%+v margin=%.3f sim=%.3f", candNoisy, marginNoisy, simNoisy)
	}

	// 不引入新误识：不同名相近词（侵蚀 vs 侵害、快步 vs 快跑）、错 1 无关字、单字、乱码均不得误识！
	// R330 T04 起 28/1028 双胞胎 ID 归一为 1028：同图标满分命中时图标即可唯一确定 1028，不再依赖 OCR。
	twinView := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1028, 2064, 3055}, map[int64][]byte{1028: sameIcon}, nil)
	twinOCR := &r327ScriptedSlotOCR{available: true}
	twinOCR.setLayoutAndTexts(lay3, map[int]string{0: "侵"})
	if twinRes := matcher.RecognizeSlot(twinView, lay3.Slots[0], MayhemRaritySilver, false, NewMayhemTitleCache(16), twinOCR); twinRes.AugmentID != 1028 || twinRes.Method != MayhemMethodIcon {
		t.Fatalf("twin 28/1028 icon must canonicalize to 1028 via icon, got %+v", twinRes)
	}
	// 误识防护针对图标无法确定时的 OCR 路径：卡面画目录外图标（9999），只能靠 OCR 文本。
	noIconView := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{9999, 2064, 3055}, nil, nil)
	slot0View := twinView
	falsePositives := []string{"侵", "侵甲", "快甲", "阿巴阿巴", "未知乱码词"}
	for _, badTxt := range falsePositives {
		badOCR := &r327ScriptedSlotOCR{available: true}
		badOCR.setLayoutAndTexts(lay3, map[int]string{0: badTxt})
		res := matcher.RecognizeSlot(noIconView, lay3.Slots[0], MayhemRaritySilver, false, NewMayhemTitleCache(16), badOCR)
		if res.Status != MayhemSlotStatusUnknown || res.AugmentID != 0 {
			t.Fatalf("OCR text %q must NOT false-positive match, got %+v", badTxt, res)
		}
	}
	// 同池中两个不同名相近词（快步 vs 快跑）当 OCR 错成含糊文本「快X」时必须因低分/低 margin 拒绝。
	ambigMatcher := NewMayhemCatalogMatcher([]MayhemCatalogEntry{
		{ID: 2064, Name: "快步", Rarity: MayhemRaritySilver, IconVec: sameIcon},
		{ID: 2099, Name: "快跑", Rarity: MayhemRaritySilver, IconVec: sameIcon},
	}, nil)
	ambigOCR := &r327ScriptedSlotOCR{available: true}
	ambigOCR.setLayoutAndTexts(lay3, map[int]string{0: "快走"})
	ambigRes := ambigMatcher.RecognizeSlot(slot0View, lay3.Slots[0], MayhemRaritySilver, false, NewMayhemTitleCache(16), ambigOCR)
	if ambigRes.Status != MayhemSlotStatusUnknown {
		t.Fatalf("ambiguous near-name OCR must not false-positive, got %+v", ambigRes)
	}

	// R330 T04 起 28/1028 归一后图标会直接锁定 1028，第 2、3 段要测的是「图标无法唯一、只能靠 OCR」的路径，
	// 因此另建 ocrMatcher：加入一个不同规范 ID、不同名的诱饵条目 2200 与 1028 共用同一图标向量，
	// 使 slot0View 上的图标在 1028 与 2200 之间并列无法唯一，候选池仍包含 1028，继续走 OCR。
	ocrMatcher := NewMayhemCatalogMatcher([]MayhemCatalogEntry{
		{ID: 28, Name: "侵蚀", Rarity: MayhemRaritySilver, IconVec: sameIcon},
		{ID: 1028, Name: "侵蚀", Rarity: MayhemRaritySilver, IconVec: sameIcon},
		{ID: 2200, Name: "坚韧不拔", Rarity: MayhemRaritySilver, IconVec: sameIcon}, // 诱饵：同图标不同名
		{ID: 2064, Name: "快步", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2064)},
		{ID: 2099, Name: "快跑", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2099)},
		{ID: 2100, Name: "侵害", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2100)},
		{ID: 3055, Name: "终极循环往复", Rarity: MayhemRaritySilver}, // 缺图标模板
	}, nil)
	if probe := ocrMatcher.RecognizeSlot(slot0View, lay3.Slots[0], MayhemRaritySilver, false, NewMayhemTitleCache(16), &r327ScriptedSlotOCR{available: false}); probe.Method == MayhemMethodIcon {
		t.Fatalf("decoy 2200 must make icon non-unique so OCR path is exercised, got %+v", probe)
	}

	// 2. 会话级内存去重缓存验证：带 1 噪点字「侵蚀1」(0.55 <= sim=0.704 < 0.75) 命中 1028 后，
	// 不落盘（LearnedTitleCache==nil 且 ExportEntries==0），但第 2 次直接命中内存 cache、零额外 OCR！
	sessionCache := NewMayhemTitleCache(32)
	noisyOCR := &r327ScriptedSlotOCR{available: true}
	noisyOCR.setLayoutAndTexts(lay3, map[int]string{0: "侵蚀1"})
	resFirst := ocrMatcher.RecognizeSlot(slot0View, lay3.Slots[0], MayhemRaritySilver, false, sessionCache, noisyOCR)
	if resFirst.Status != MayhemSlotStatusReady || resFirst.AugmentID != 1028 || resFirst.Method != MayhemMethodOCR || resFirst.LearnedTitleCache != nil {
		t.Fatalf("expected candidate-pool noisy OCR hit 1028 without disk persist, got %+v", resFirst)
	}
	if len(sessionCache.ExportEntries()) != 0 {
		t.Fatalf("session-only dedup entry must not leak into ExportEntries(), got %d", len(sessionCache.ExportEntries()))
	}
	resSecond := ocrMatcher.RecognizeSlot(slot0View, lay3.Slots[0], MayhemRaritySilver, false, sessionCache, noisyOCR)
	if resSecond.Status != MayhemSlotStatusReady || resSecond.AugmentID != 1028 || resSecond.Method != MayhemMethodCache || noisyOCR.snapshotTotalCalls() != 1 {
		t.Fatalf("expected second recognition to hit session cache with 0 new OCR calls, got %+v calls=%d", resSecond, noisyOCR.snapshotTotalCalls())
	}

	// 3. 缺图标模板 3055 缓存补查验证：即使 3055 的画面图标撞进 28/1028 的 allowedIDs，
	// 首次 OCR 回写缓存后，第 2 次必须通过严格低汉明距无 allowedIDs 补查命中 cache，零额外 OCR！
	view3055 := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{3055, 2064, 1028}, map[int64][]byte{3055: sameIcon}, nil)
	cache3055 := NewMayhemTitleCache(32)
	ocr3055 := &r327ScriptedSlotOCR{available: true}
	ocr3055.setLayoutAndTexts(lay3, map[int]string{0: "终极循环往复"})
	r3055First := ocrMatcher.RecognizeSlot(view3055, lay3.Slots[0], MayhemRaritySilver, false, cache3055, ocr3055)
	if r3055First.Status != MayhemSlotStatusReady || r3055First.AugmentID != 3055 || r3055First.Method != MayhemMethodOCR || ocr3055.snapshotTotalCalls() != 1 {
		t.Fatalf("expected 3055 first OCR hit, got %+v calls=%d", r3055First, ocr3055.snapshotTotalCalls())
	}
	r3055Second := ocrMatcher.RecognizeSlot(view3055, lay3.Slots[0], MayhemRaritySilver, false, cache3055, ocr3055)
	if r3055Second.Status != MayhemSlotStatusReady || r3055Second.AugmentID != 3055 || r3055Second.Method != MayhemMethodCache || ocr3055.snapshotTotalCalls() != 1 {
		t.Fatalf("expected 3055 second call to hit strict fallback title cache with 0 OCR, got %+v calls=%d", r3055Second, ocr3055.snapshotTotalCalls())
	}

	// 4. OCR 二值化预处理（2880x1800 高 58px 的 2 字短标题）验证。
	titleImg := image.NewNRGBA(image.Rect(0, 0, 260, 58))
	r327DrawTitleGlyphs(titleImg, image.Rect(0, 0, 260, 58), 2064, true)
	titleView := NewMayhemPixelViewFromImage(titleImg, image.Point{})

	binBGRA, bw, bh, ok := prepareMayhemOCRTitleBinarizedBGRA(titleView, image.Rect(0, 0, 260, 58))
	if !ok || len(binBGRA) != bw*bh*4 || bw%16 != 0 {
		t.Fatalf("prepareMayhemOCRTitleBinarizedBGRA failed: ok=%v w=%d h=%d len=%d", ok, bw, bh, len(binBGRA))
	}
	// 2 字短标题即使原高 58px >= 44px 也应触发 2x 放大，且四周 16px 为纯白留白。
	if bh < 90 {
		t.Fatalf("expected 2x upscaled binarized short-title height >= 90, got %d", bh)
	}
	// 检查四角 16px 留白像素为纯白 (255,255,255,255)。
	for _, pt := range [][2]int{{0, 0}, {15, 15}, {bw - 1, 0}, {0, bh - 1}, {bw - 1, bh - 1}} {
		off := (pt[1]*bw + pt[0]) * 4
		if binBGRA[off] != 255 || binBGRA[off+1] != 255 || binBGRA[off+2] != 255 || binBGRA[off+3] != 255 {
			t.Fatalf("expected white 16px padding at (%d,%d), got BGRA=%v", pt[0], pt[1], binBGRA[off:off+4])
		}
	}
	// 检查中心区域存在反色纯黑文字像素 (0,0,0,255) 且存在纯白背景像素。
	blackCount, whiteCount := 0, 0
	for y := mayhemWinRTOCRPaddingPx; y < bh-mayhemWinRTOCRPaddingPx; y++ {
		for x := mayhemWinRTOCRPaddingPx; x < bw-mayhemWinRTOCRPaddingPx; x++ {
			off := (y*bw + x) * 4
			if binBGRA[off] == 0 && binBGRA[off+1] == 0 && binBGRA[off+2] == 0 {
				blackCount++
			} else if binBGRA[off] == 255 && binBGRA[off+1] == 255 && binBGRA[off+2] == 255 {
				whiteCount++
			}
		}
	}
	if blackCount < 50 || whiteCount < 50 {
		t.Fatalf("expected high-contrast black-on-white pixels in binarized output, black=%d white=%d", blackCount, whiteCount)
	}

	// 原图预处理也应对 2 字短标题应用 16px 留白与 2x 放大。
	rawBGRA, rw, rh, rawOK := prepareMayhemOCRTitleBGRA(titleView, image.Rect(0, 0, 260, 58))
	if !rawOK || len(rawBGRA) != rw*rh*4 || rw%16 != 0 || rh != 58*2+mayhemWinRTOCRPaddingPx*2 {
		t.Fatalf("expected 2x upscaled + 16px padded raw OCR prep, got ok=%v w=%d h=%d", rawOK, rw, rh)
	}

	// 低对比全黑图不得输出伪影二值图。
	darkView := NewMayhemPixelViewFromImage(image.NewNRGBA(image.Rect(0, 0, 120, 40)), image.Point{})
	if _, _, _, darkOK := prepareMayhemOCRTitleBinarizedBGRA(darkView, image.Rect(0, 0, 120, 40)); darkOK {
		t.Fatal("low-contrast dark ROI must return ok=false from binarizer")
	}

	// 5. RecognizeSlot 在原图 OCR 返回空时自动触发 MayhemBinarizedTitleOCR 兜底并回写缓存。
	binFallbackOCR := &r327ScriptedSlotOCR{
		available: true,
		layout:    lay3,
		slotTexts: map[int]string{0: ""},   // 原图未识别出字
		binTexts:  map[int]string{0: "快步"}, // 二值化高对比图成功识别
	}
	binMatcher := NewMayhemCatalogMatcher([]MayhemCatalogEntry{
		{ID: 2064, Name: "快步", Rarity: MayhemRaritySilver, IconVec: sameIcon},
		{ID: 2099, Name: "快跑", Rarity: MayhemRaritySilver, IconVec: sameIcon},
	}, nil)
	binCache := NewMayhemTitleCache(16)
	resBin := binMatcher.RecognizeSlot(slot0View, lay3.Slots[0], MayhemRaritySilver, false, binCache, binFallbackOCR)
	if resBin.Status != MayhemSlotStatusReady || resBin.AugmentID != 2064 || resBin.Method != MayhemMethodOCR {
		t.Fatalf("expected binarized OCR fallback to recognize 2064 快步, got %+v", resBin)
	}
	binFallbackOCR.mu.Lock()
	gotBinCalls := binFallbackOCR.binCalls
	binFallbackOCR.mu.Unlock()
	if gotBinCalls != 1 {
		t.Fatalf("expected exactly 1 binarized OCR fallback call, got %d", gotBinCalls)
	}
	// 再次识别直接命中缓存，零 OCR 与零二值化调用。
	resBinCached := binMatcher.RecognizeSlot(slot0View, lay3.Slots[0], MayhemRaritySilver, false, binCache, binFallbackOCR)
	if resBinCached.Status != MayhemSlotStatusReady || resBinCached.AugmentID != 2064 || resBinCached.Method != MayhemMethodCache || binFallbackOCR.snapshotTotalCalls() != 1 {
		t.Fatalf("expected cached hit after binarized fallback, got %+v calls=%d", resBinCached, binFallbackOCR.snapshotTotalCalls())
	}
}

// TestR327T29EndToEndExpandWithOneCardChangedUpdatesHub 验收 Engine->Hub 端到端「收起后展开改了 1 张卡（2/3 重合）」：
// 引擎保持第 1 轮且未变 2 槽零额外 OCR，Hub 必须放行变化槽的 ready(A)->ready(B) 并重算推荐角标，而非锁死旧卡。
func TestR327T29EndToEndExpandWithOneCardChangedUpdatesHub(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 12, 30, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(77881)
	iconMap := map[int64][]byte{1101: sharedIcon, 1102: sharedIcon, 1103: sharedIcon, 1203: sharedIcon}
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1203, Name: "己卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
	}

	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.500,
		AugmentNames:    map[int64]string{1101: "甲卡", 1102: "乙卡", 1103: "丙卡", 1203: "己卡"},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "B", WinRate: 0.490, PickRate: 0.05, StageRank: 40, StageTotal: 110, Games: 1200},
				1102: {Tier: "A", WinRate: 0.515, PickRate: 0.06, StageRank: 20, StageTotal: 110, Games: 1400},
				1103: {Tier: "B", WinRate: 0.480, PickRate: 0.04, StageRank: 55, StageTotal: 110, Games: 1100},
				1203: {Tier: "OP", WinRate: 0.562, PickRate: 0.08, StageRank: 1, StageTotal: 110, Games: 2000},
			},
			2: {
				1101: {Tier: "B", WinRate: 0.490, PickRate: 0.05, StageRank: 40, StageTotal: 110, Games: 1200},
				1102: {Tier: "A", WinRate: 0.515, PickRate: 0.06, StageRank: 20, StageTotal: 110, Games: 1400},
				1203: {Tier: "OP", WinRate: 0.562, PickRate: 0.08, StageRank: 1, StageTotal: 110, Games: 2000},
			},
		},
		Styles: []MayhemStyle{},
	}

	var clockMu sync.Mutex
	curNow := t0
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}

	ocr := &r327ScriptedSlotOCR{available: true}
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
	engCfg := DefaultMayhemEngineConfig()
	engCfg.Now = getNow
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
	settings := MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true}
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:        MayhemCmdStart,
		Seq:        1,
		GameIDHash: "e2eonecard000001",
		ChampionID: 61,
		Patch:      "16.24",
		Settings:   &settings,
	})

	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.inGameWarmNow = getNow
	hub.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) { return hero, nil }
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		return MayhemGameWindow{
			Found:         true,
			Visible:       true,
			Foreground:    true,
			ScaleFactor:   1.0,
			ClientRect:    MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
			ClientRectDip: MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
		}, true
	}
	hub.mu.Unlock()
	sub, _, _, _, _ := hub.subscribe()
	defer hub.unsubscribe(sub)

	step := func(view MayhemPixelView, ts time.Time) {
		setNow(ts)
		out := eng.ProcessFrame(MayhemFrameInput{View: view, GameRect: rect, DPIScale: 1.0, Timestamp: ts})
		for _, ev := range out.StateEvents {
			a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
				GameIDHash:  "e2eonecard000001",
				ChampionID:  61,
				Patch:       "16.24",
				OverlayEmit: true,
				Settings:    settings,
				State:       ev,
			})
		}
	}

	r1View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, iconMap, nil)
	r1ChangedView := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1203}, iconMap, nil)
	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, false, true)

	// 第 1 轮出现：锁定 [1101, 1102, 1103]，槽 1（51.5%）推荐。
	step(r1View, t0)
	step(r1View, t0.Add(80*time.Millisecond))
	m1, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m1.Round != 1 || m1.Cards[2].AugmentID != 1103 || !m1.Cards[1].Recommended {
		t.Fatalf("unexpected initial e2e msg: ok=%v msg=%+v", ok, m1)
	}
	callsAfterR1 := ocr.snapshotTotalCalls()

	// 收起（软隐藏保留锁）。
	step(emptyView, t0.Add(200*time.Millisecond))
	step(emptyView, t0.Add(280*time.Millisecond))
	_ = sub.drain()

	// 展开时第 3 张卡已更换为 1203：Engine 侧未变 2 槽零额外 OCR（仅新卡调 1 次 OCR）；
	// Hub 侧按 D10 规则 2，卡组消失后再出现包含不在旧轮 deckIDs 中的 1203，立刻判为新一轮（Round=2），
	// 并放行槽 2 更新为 1203、查 Stages[2] 重算推荐切到槽 2！
	ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "己卡"})
	step(r1ChangedView, t0.Add(400*time.Millisecond))
	step(r1ChangedView, t0.Add(480*time.Millisecond))
	m2, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m2.Round != 2 || eng.CompletedRounds() != 0 {
		t.Fatalf("expected Hub round 2 (D10) with engine completed=0 after disappear+new card 1203, ok=%v round=%d completed=%d", ok, m2.Round, eng.CompletedRounds())
	}
	if m2.Cards[0].AugmentID != 1101 || m2.Cards[1].AugmentID != 1102 || m2.Cards[2].AugmentID != 1203 {
		t.Fatalf("Hub locked stale card instead of updating changed slot 2 to 1203: %+v", m2.Cards)
	}
	if !m2.Cards[2].Recommended || m2.Cards[1].Recommended || m2.Cards[2].Tier != "OP" || m2.Cards[2].WinRate == nil || *m2.Cards[2].WinRate != 0.562 {
		t.Fatalf("expected slot 2 (1203 OP 56.2%%) to be enriched and recommended, got %+v", m2.Cards)
	}
	if delta := ocr.snapshotTotalCalls() - callsAfterR1; delta != 1 {
		t.Fatalf("expected exactly 1 OCR call for changed slot 2, got delta=%d", delta)
	}
}

// TestR327T29FadeOutFramesGrayZoneAndRarityPriority 验收问题 #1 与稀有度优先级：
// 1. 灰区（10 < iconMAD < 18 且无明确标题不同）不算「不匹配」，返回 uncertain 绝不误增轮次；
// 2. 收起前 1 帧轻度淡出帧（10 < iconMAD < 18）不污染 prevIconThumb 与 lastTitleFP；
// 3. 收起前 1 帧重度多槽淡出帧（iconMAD >= 18）不发全槽 reroll、不污染 prevIconThumb 与 lastTitleFP；
// 4. 两轮稀有度均已知且明确变化时，共享图标且无标题匹配不误判为同一轮 resume。
func TestR327T29FadeOutFramesGrayZoneAndRarityPriority(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 12, 40, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(66001)
	iconMap := map[int64][]byte{1101: sharedIcon, 1102: sharedIcon, 1103: sharedIcon}
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
	}
	r1View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, iconMap, nil)
	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, false, true)

	// 构造灰区帧：3 槽图标整体偏移 -13（10 < iconMAD ≈ 13 < 18），标题区清空（无有效标题指纹）。
	grayZoneView := r327CloneModifySlotROIs(r1View, lay3, []int{0, 1, 2}, -13, 0, true)
	if g := EvaluateMayhemGate(grayZoneView, rect, 1.0, nil, nil); !g.Present {
		t.Fatalf("grayZoneView must pass gate to test gray-zone classification, got %+v", g)
	}

	t.Run("GrayZoneDoesNotCountAsMismatch", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮稳态 -> 收起挂起。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 展开连续 2 帧均为灰区稳定帧（iconMAD≈13，落在 (10,18) 灰区，且无明确标题不同）：
		// 绝不得计为不匹配进而误增轮次，且 uncertain 期间不向 Hub 推旧轮 loading。
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		out := eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 || len(out.StateEvents) != 0 {
			t.Fatalf("gray-zone frame (iconMAD~13) must NOT increment round or emit old loading: completed=%d current=%d events=%+v",
				eng.CompletedRounds(), eng.CurrentRound(), out.StateEvents)
		}
	})

	t.Run("MildFadeFrameBeforeCollapseDoesNotPolluteSnapshot", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		callsBeforeCollapse := ocr.snapshotTotalCalls()

		// 收起前插入 1 帧轻度淡出帧（iconMAD≈13，超过 StableIconMAD 但低于 RerollIconMAD）。
		outFade := eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		if len(outFade.StateEvents) != 0 {
			t.Fatalf("mild fade frame must not emit reroll/state event, got %+v", outFade.StateEvents)
		}
		// 收起 2 帧 -> 再展开原清晰卡组。
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(320 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		outExpand := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 || len(outExpand.StateEvents) != 1 || outExpand.StateEvents[0].Round != 1 {
			t.Fatalf("expand after mild fade collapse must stay round 1: completed=%d current=%d events=%+v",
				eng.CompletedRounds(), eng.CurrentRound(), outExpand.StateEvents)
		}
		if ocr.snapshotTotalCalls() != callsBeforeCollapse {
			t.Fatalf("expand after mild fade collapse must reuse ready slots with 0 OCR: before=%d after=%d",
				callsBeforeCollapse, ocr.snapshotTotalCalls())
		}
	})

	t.Run("HeavyFadeMultiSlotSurgeBeforeCollapseDoesNotPolluteSnapshot", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		callsBeforeCollapse := ocr.snapshotTotalCalls()

		// 构造重度淡出帧：3 槽图标整体剧变 -24（>= RerollIconMAD=18）且标题被淡出清空，但门禁仍勉强通过。
		heavyFadeView := r327CloneModifySlotROIs(r1View, lay3, []int{0, 1, 2}, -24, 0, true)
		if g := EvaluateMayhemGate(heavyFadeView, rect, 1.0, nil, nil); !g.Present {
			t.Fatalf("heavyFadeView must pass gate to test multi-slot fade guard, got %+v", g)
		}
		outHeavy := eng.ProcessFrame(MayhemFrameInput{View: heavyFadeView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		if len(outHeavy.StateEvents) != 0 {
			t.Fatalf("heavy multi-slot fade frame before collapse must NOT emit reroll event, got %+v", outHeavy.StateEvents)
		}

		// 紧接着 2 帧消失收起 -> 再展开原清晰卡组：挂起保留稳态快照，零额外 OCR 且保持第 1 轮。
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(320 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		outExpand := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 || len(outExpand.StateEvents) != 1 || outExpand.StateEvents[0].Round != 1 {
			t.Fatalf("expand after heavy fade collapse must stay round 1: completed=%d current=%d events=%+v",
				eng.CompletedRounds(), eng.CurrentRound(), outExpand.StateEvents)
		}
		for idx, sl := range outExpand.StateEvents[0].Slots {
			if sl.Status != MayhemSlotStatusReady {
				t.Fatalf("slot %d should restore ready after heavy fade collapse, got %+v", idx, sl)
			}
		}
		if ocr.snapshotTotalCalls() != callsBeforeCollapse {
			t.Fatalf("expand after heavy fade collapse must reuse ready slots with 0 OCR: before=%d after=%d",
				callsBeforeCollapse, ocr.snapshotTotalCalls())
		}
	})

	t.Run("RarityChangedWithSharedIconAndNoTitleAdvances", func(t *testing.T) {
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮（银色）：槽 0/1 共享同一图标，槽 2 为不同图标；标题区清空模拟标题指纹无效。
		r1Silver := r327CloneModifySlotROIs(
			r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 2001}, map[int64][]byte{1101: sharedIcon, 1102: sharedIcon}, nil),
			lay3, []int{0, 1, 2}, 0, 0, true,
		)
		// 第 2 轮（金色）：槽 0/1 恰好撞同一共享图标且标题指纹无效，但稀有度明确变为金且槽 2 明确不同。
		r2Gold := r327CloneModifySlotROIs(
			r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 3001}, map[int64][]byte{1101: sharedIcon, 1102: sharedIcon}, nil),
			lay3, []int{0, 1, 2}, 0, 0, true,
		)

		eng.ProcessFrame(MayhemFrameInput{View: r1Silver, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1Silver, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: r2Gold, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		outR2 := eng.ProcessFrame(MayhemFrameInput{View: r2Gold, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		if eng.CompletedRounds() != 1 || eng.CurrentRound() != 2 || len(outR2.StateEvents) != 1 || outR2.StateEvents[0].Round != 2 {
			t.Fatalf("known silver->gold transition with no title match must advance to round 2: completed=%d current=%d events=%+v",
				eng.CompletedRounds(), eng.CurrentRound(), outR2.StateEvents)
		}
	})
}

// TestR327T29PendingRoundCheckRerollCancelTimeoutAndResumeRestore 验收问题 #2：
// 1. pendingRoundCheck 期间活跃期发生单槽重随，立即取消复核并落定当前轮，绝不中途自增轮次；
// 2. pendingRoundCheck 超过固定帧数/时间窗口仍不确定，自动落定在当前轮并清空 suspended；
// 3. pendingRoundCheck 延迟命中 resume 时，将挂起快照中原已 ready 的槽位直接恢复回来，零额外 OCR。
func TestR327T29PendingRoundCheckRerollCancelTimeoutAndResumeRestore(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 12, 50, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(55001)
	iconMap := map[int64][]byte{1101: sharedIcon, 1102: sharedIcon, 1103: sharedIcon}
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 2101, Name: "新甲", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2101)},
		{ID: 2102, Name: "新乙", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2102)},
	}
	r1View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, iconMap, nil)
	grayZoneView := r327CloneModifySlotROIs(r1View, lay3, []int{0, 1, 2}, -13, 0, true)
	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, false, true)

	t.Run("RerollDuringPendingRoundCheckCancelsAndStaysInCurrentRound", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮出现 -> 收起。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 展开进入灰区：enterActive 返回 uncertain，置 pendingRoundCheck=true，首帧把原 ready 槽保留成 loading；
		// 连续 2 帧灰区停稳后落成非 loading，随后在活跃期单点重随槽 0 必须取消 pendingRoundCheck。
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(640 * time.Millisecond)})
		eng.mu.Lock()
		pendingBeforeReroll := eng.pendingRoundCheck
		eng.mu.Unlock()
		if !pendingBeforeReroll {
			t.Fatal("expected pendingRoundCheck=true after entering active on gray-zone frames")
		}

		// 在活跃期先后重随槽 0 与槽 1（换出 2 张与收起前完全不同的新卡）：
		// 第 1 次单槽真重随必须立刻取消 pendingRoundCheck，后续即使有 2 张卡不同也绝不得在活跃期中途自增轮次！
		reroll0View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{2101, 1102, 1103}, map[int64][]byte{1102: sharedIcon, 1103: sharedIcon}, nil)
		reroll0View = r327CloneModifySlotROIs(reroll0View, lay3, []int{1, 2}, -13, 0, true)
		outReroll0 := eng.ProcessFrame(MayhemFrameInput{View: reroll0View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(720 * time.Millisecond)})
		if len(outReroll0.StateEvents) != 1 || outReroll0.StateEvents[0].Trigger != MayhemTriggerReroll || outReroll0.StateEvents[0].Round != 1 {
			t.Fatalf("expected round 1 reroll on slot 0, got %+v", outReroll0.StateEvents)
		}
		eng.mu.Lock()
		pendingAfterReroll := eng.pendingRoundCheck
		suspendedAfterReroll := eng.suspended.valid
		eng.mu.Unlock()
		if pendingAfterReroll || suspendedAfterReroll {
			t.Fatalf("reroll must cancel pendingRoundCheck and clear suspended: pending=%v suspended=%v", pendingAfterReroll, suspendedAfterReroll)
		}

		// 槽 0 停稳后再重随槽 1 为 2102，轮次全程稳定为 1。
		eng.ProcessFrame(MayhemFrameInput{View: reroll0View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(800 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: reroll0View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(880 * time.Millisecond)})
		reroll01View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{2101, 2102, 1103}, map[int64][]byte{1103: sharedIcon}, nil)
		eng.ProcessFrame(MayhemFrameInput{View: reroll01View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(960 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: reroll01View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(1040 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: reroll01View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(1120 * time.Millisecond)})
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 {
			t.Fatalf("active-phase rerolls after pendingRoundCheck must stay on round 1: completed=%d current=%d",
				eng.CompletedRounds(), eng.CurrentRound())
		}
	})

	t.Run("PendingRoundCheckTimesOutToCurrentRound", func(t *testing.T) {
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(nil, nil, nil, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 展开进入全槽停稳灰区 -> 连续推进达到 5 帧（80ms*5=400ms <= 400ms）后快速超时落定当前轮并补发 appear，且期间不消耗 unknownRetries。
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		var lastOut MayhemStepOutput
		for k := 1; k <= mayhemPendingRoundCheckStableGrayMaxFrames; k++ {
			lastOut = eng.ProcessFrame(MayhemFrameInput{
				View:      grayZoneView,
				GameRect:  rect,
				DPIScale:  1.0,
				Timestamp: t0.Add(480*time.Millisecond + time.Duration(k)*80*time.Millisecond),
			})
		}
		eng.mu.Lock()
		stillPending := eng.pendingRoundCheck
		stillSuspended := eng.suspended.valid
		retries0 := eng.slots[0].unknownRetries
		eng.mu.Unlock()
		if stillPending || stillSuspended || eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 {
			t.Fatalf("pendingRoundCheck stable gray zone must converge within 5 frames/400ms in round 1: pending=%v suspended=%v completed=%d current=%d",
				stillPending, stillSuspended, eng.CompletedRounds(), eng.CurrentRound())
		}
		if retries0 != 0 {
			t.Fatalf("pendingRoundCheck must not consume unknownRetries, got %d", retries0)
		}
		if len(lastOut.StateEvents) != 1 || lastOut.StateEvents[0].Trigger != MayhemTriggerAppear || lastOut.StateEvents[0].Round != 1 {
			t.Fatalf("timeout settlement must emit deferred round 1 appear event, got %+v", lastOut.StateEvents)
		}
	})

	t.Run("PendingRoundCheckResumeRestoresReadySlotsWithZeroOCR", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮通过 OCR 识别全部 3 张卡 -> 收起挂起。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		outR1 := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		if len(outR1.StateEvents) != 1 || outR1.StateEvents[0].Slots[0].AugmentID != 1101 || outR1.StateEvents[0].Slots[2].AugmentID != 1103 {
			t.Fatalf("expected round 1 all slots ready, got %+v", outR1.StateEvents)
		}
		callsAfterR1 := ocr.snapshotTotalCalls()

		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 展开时先来两帧不同亮度淡入过渡帧（互相不稳且落在灰区）：enterActive 判 uncertain，
		// 3 槽保留为 loading 且 uncertain 期间不向 Hub 推送旧轮 loading。
		fadeIn1 := r327CloneModifySlotROIs(r1View, lay3, []int{0, 1, 2}, -20, 0, true)
		fadeIn2 := r327CloneModifySlotROIs(r1View, lay3, []int{0, 1, 2}, -12, 0, true)
		eng.ProcessFrame(MayhemFrameInput{View: fadeIn1, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		outEnter := eng.ProcessFrame(MayhemFrameInput{View: fadeIn2, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		if len(outEnter.StateEvents) != 0 {
			t.Fatalf("uncertain fade-in enterActive must suppress stale round loading event, got %+v", outEnter.StateEvents)
		}

		// 第 3 帧淡入结束恢复清晰原卡组 -> pendingRoundCheck 命中 resume，直接恢复 3 个原 ready 槽、补发 appear 且零额外 OCR！
		outResume := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
		if len(outResume.StateEvents) != 1 || outResume.StateEvents[0].Trigger != MayhemTriggerAppear || outResume.StateEvents[0].Round != 1 {
			t.Fatalf("expected deferred appear event restoring ready slots on pending resume, got %+v", outResume.StateEvents)
		}
		wantIDs := []int64{1101, 1102, 1103}
		for i, wantID := range wantIDs {
			got := outResume.StateEvents[0].Slots[i]
			if got.Status != MayhemSlotStatusReady || got.AugmentID != wantID {
				t.Fatalf("slot %d not restored from suspended ready snapshot: got=%+v wantID=%d", i, got, wantID)
			}
		}
		if ocr.snapshotTotalCalls() != callsAfterR1 {
			t.Fatalf("pendingRoundCheck resume must restore ready slots with 0 extra OCR calls: before=%d after=%d",
				callsAfterR1, ocr.snapshotTotalCalls())
		}
		// 后续稳定帧也不会把刚恢复的槽误判为 reroll。
		outSteady := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(640 * time.Millisecond)})
		if len(outSteady.StateEvents) != 0 {
			t.Fatalf("steady frame after pending resume must stay quiet, got %+v", outSteady.StateEvents)
		}
	})
}

// TestR327T29FourCardsSuspendResumeAndAdvance 验收 4 张卡（CardCount == 4）场景的挂起恢复、3/4 部分变更恢复与 2/4 变更推进新轮。
func TestR327T29FourCardsSuspendResumeAndAdvance(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay4, ok := ComputeMayhemLayout(rect, 4, 1.0, nil)
	if !ok || lay4.CardCount != 4 {
		t.Fatalf("ComputeMayhemLayout(4) failed: ok=%v count=%d", ok, lay4.CardCount)
	}
	t0 := time.Date(2026, 12, 12, 13, 0, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(44001)
	iconMap := map[int64][]byte{
		1101: sharedIcon, 1102: sharedIcon, 1103: sharedIcon, 1104: sharedIcon,
		1201: sharedIcon, 1203: sharedIcon, 1204: sharedIcon,
	}
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "一卡", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		{ID: 1102, Name: "二卡", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		{ID: 1103, Name: "三卡", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		{ID: 1104, Name: "四卡", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		{ID: 1201, Name: "新一", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		{ID: 1203, Name: "新三", Rarity: MayhemRarityGold, IconVec: sharedIcon},
		{ID: 1204, Name: "新四", Rarity: MayhemRarityGold, IconVec: sharedIcon},
	}

	ocr := &r327ScriptedSlotOCR{available: true}
	ocr.setLayoutAndTexts(lay4, map[int]string{0: "一卡", 1: "二卡", 2: "三卡", 3: "四卡"})
	engCfg := DefaultMayhemEngineConfig()
	engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
	eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

	v4Base := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103, 1104}, iconMap, nil)
	v4OneChanged := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1101, 1102, 1103, 1204}, iconMap, nil)
	// 相对于上一步 [1101, 1102, 1103, 1204] 变动槽 0 和槽 2（共 2 张不同，仅 2/4 匹配 < minMatch=3）。
	v4TwoChanged := r327BuildCardsPanelFrame(rect, MayhemRarityGold, []int64{1201, 1102, 1203, 1204}, iconMap, nil)
	empty4 := r327CachedBasePanelFrame(rect, 4, MayhemRarityGold, false, true)

	// 1. 第 1 轮 4 张卡出现。
	eng.ProcessFrame(MayhemFrameInput{View: v4Base, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
	out1 := eng.ProcessFrame(MayhemFrameInput{View: v4Base, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
	if len(out1.StateEvents) != 1 || out1.StateEvents[0].CardCount != 4 || out1.StateEvents[0].Round != 1 {
		t.Fatalf("expected 4-card round 1 appear, got %+v", out1.StateEvents)
	}
	callsAfterR1 := ocr.snapshotTotalCalls()

	// 2. 收起再展开同 4 张卡 -> 保持第 1 轮，零额外 OCR。
	eng.ProcessFrame(MayhemFrameInput{View: empty4, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
	eng.ProcessFrame(MayhemFrameInput{View: empty4, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})
	eng.ProcessFrame(MayhemFrameInput{View: v4Base, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
	outSame := eng.ProcessFrame(MayhemFrameInput{View: v4Base, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
	if len(outSame.StateEvents) != 1 || outSame.StateEvents[0].Round != 1 || eng.CompletedRounds() != 0 || ocr.snapshotTotalCalls() != callsAfterR1 {
		t.Fatalf("4-card identical expand should stay round 1 with 0 OCR: completed=%d calls=%d/%d events=%+v",
			eng.CompletedRounds(), ocr.snapshotTotalCalls(), callsAfterR1, outSame.StateEvents)
	}

	// 3. 收起再展开 3/4 重合（仅槽 3 变 1204）-> 保持第 1 轮，仅槽 3 调 1 次 OCR。
	eng.ProcessFrame(MayhemFrameInput{View: empty4, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
	eng.ProcessFrame(MayhemFrameInput{View: empty4, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(640 * time.Millisecond)})
	ocr.setLayoutAndTexts(lay4, map[int]string{0: "一卡", 1: "二卡", 2: "三卡", 3: "新四"})
	eng.ProcessFrame(MayhemFrameInput{View: v4OneChanged, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(800 * time.Millisecond)})
	out3of4 := eng.ProcessFrame(MayhemFrameInput{View: v4OneChanged, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(880 * time.Millisecond)})
	if len(out3of4.StateEvents) != 1 || out3of4.StateEvents[0].Round != 1 || eng.CompletedRounds() != 0 || out3of4.StateEvents[0].Slots[3].AugmentID != 1204 {
		t.Fatalf("3/4 match should stay round 1 and update slot 3 to 1204: completed=%d events=%+v", eng.CompletedRounds(), out3of4.StateEvents)
	}
	if delta := ocr.snapshotTotalCalls() - callsAfterR1; delta != 1 {
		t.Fatalf("expected 1 OCR call for 3/4 changed slot, got %d", delta)
	}

	// 4. 收起再展开相对上一步改 2 张（槽 0/2 均不同，2/4 < minMatch=3 且 mismatchedStableCount>=2）-> 正确推进第 2 轮。
	eng.ProcessFrame(MayhemFrameInput{View: empty4, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(960 * time.Millisecond)})
	eng.ProcessFrame(MayhemFrameInput{View: empty4, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(1040 * time.Millisecond)})
	ocr.setLayoutAndTexts(lay4, map[int]string{0: "新一", 1: "二卡", 2: "新三", 3: "新四"})
	eng.ProcessFrame(MayhemFrameInput{View: v4TwoChanged, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(1200 * time.Millisecond)})
	outR2 := eng.ProcessFrame(MayhemFrameInput{View: v4TwoChanged, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(1280 * time.Millisecond)})
	if len(outR2.StateEvents) != 1 || outR2.StateEvents[0].Round != 2 || eng.CompletedRounds() != 1 || outR2.StateEvents[0].CardCount != 4 {
		t.Fatalf("4-card 2-changed deck must advance to round 2: completed=%d events=%+v", eng.CompletedRounds(), outR2.StateEvents)
	}
}

// TestR327T29WindowProbeCacheForegroundAndSoftHideBoundaries 验收问题 #4 探窗缓存边界：
// 1. 后台（Foreground=false）、最小化（Minimized=true）、不可见（Visible=false）状态绝不写入 2s 缓存；
// 2. 切回前台同 GameRect 立刻重新探窗并恢复 foreground=true；
// 3. 有效前台窗缓存后 2s 内同轮 update 复用，但软隐藏、appear 首帧与窗口移动均清/绕过缓存重新探窗。
func TestR327T29WindowProbeCacheForegroundAndSoftHideBoundaries(t *testing.T) {
	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)
	hub := a.mayhemOverlayHub()

	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames:    map[int64]string{3055: "终极循环往复"},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {3055: {Tier: "A", WinRate: 0.52, Games: 1000, StageRank: 10, StageTotal: 100}},
		},
		Styles: []MayhemStyle{},
	}

	var probeMu sync.Mutex
	curWin := MayhemGameWindow{
		Found:         true,
		Visible:       true,
		Minimized:     false,
		Foreground:    false, // 初始后台（Alt+Tab 切出）
		ScaleFactor:   1.0,
		ClientRect:    MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
		ClientRectDip: MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
	}
	var probeCalls atomic.Int32
	nowBase := time.Date(2026, 12, 12, 13, 10, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curTime := nowBase

	hub.mu.Lock()
	hub.inGameWarmNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	hub.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) { return hero, nil }
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		probeCalls.Add(1)
		probeMu.Lock()
		w := curWin
		probeMu.Unlock()
		return w, true
	}
	hub.mu.Unlock()

	sub, _, _, _, _ := hub.subscribe()
	defer hub.unsubscribe(sub)

	push := func(trigger string, rect MayhemRecognizerRect) MayhemOverlayInGameMessage {
		a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
			GameIDHash:  "probecache000001",
			ChampionID:  61,
			Patch:       "16.24",
			OverlayEmit: true,
			Settings:    MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true},
			State: MayhemRecognizerStateEvent{
				Type:      MayhemMsgState,
				Visible:   true,
				Trigger:   trigger,
				Round:     1,
				Rarity:    MayhemRaritySilver,
				CardCount: 1,
				GameRect:  rect,
				Slots:     []MayhemRecognizerSlotState{{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 3055}},
			},
		})
		msg, ok := r327DrainLastInGameMsg(t, sub)
		if !ok {
			t.Fatalf("expected in-game message for trigger=%s", trigger)
		}
		return msg
	}
	rectA := MayhemRecognizerRect{X: 0, Y: 0, W: 1920, H: 1080}
	rectMoved := MayhemRecognizerRect{X: 120, Y: 40, W: 1920, H: 1080}

	// 1. 后台状态（Foreground=false）不得写入缓存：紧接着切回前台（100ms 后同 GameRect update）必须立即重新探窗并输出 foreground=true。
	mBg := push(MayhemTriggerAppear, rectA)
	if mBg.Foreground == nil || *mBg.Foreground {
		t.Fatalf("expected foreground=false while game is in background, got %+v", mBg.Foreground)
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("expected 1 probe call, got %d", probeCalls.Load())
	}

	// 验证最小化状态也不写入缓存。
	probeMu.Lock()
	curWin.Minimized = true
	curWin.Foreground = true
	probeMu.Unlock()
	mMin := push(MayhemTriggerUpdate, rectA)
	if mMin.Foreground == nil || *mMin.Foreground || probeCalls.Load() != 2 {
		t.Fatalf("minimized game must re-probe and output foreground=false: fg=%v calls=%d", mMin.Foreground, probeCalls.Load())
	}

	// 切回前台有效游戏窗（200ms 后同 GameRect update）-> 立即重新探窗返回 foreground=true 并写入 2s 缓存。
	clockMu.Lock()
	curTime = curTime.Add(200 * time.Millisecond)
	clockMu.Unlock()
	probeMu.Lock()
	curWin.Minimized = false
	curWin.Visible = true
	curWin.Foreground = true
	probeMu.Unlock()
	mFg := push(MayhemTriggerUpdate, rectA)
	if mFg.Foreground == nil || !*mFg.Foreground || probeCalls.Load() != 3 {
		t.Fatalf("returning to foreground must re-probe immediately without stale 2s cache: fg=%v calls=%d", mFg.Foreground, probeCalls.Load())
	}

	// 2. 有效前台窗在 2s 内同轮 update 命中缓存（不重复探窗）。
	clockMu.Lock()
	curTime = curTime.Add(300 * time.Millisecond)
	clockMu.Unlock()
	mCached := push(MayhemTriggerUpdate, rectA)
	if mCached.Foreground == nil || !*mCached.Foreground || probeCalls.Load() != 3 {
		t.Fatalf("valid foreground window should hit 2s cache on same-round update: fg=%v calls=%d", mCached.Foreground, probeCalls.Load())
	}

	// 3. appear 首帧即使未过 2s 也必须清缓存重新探窗。
	_ = push(MayhemTriggerAppear, rectA)
	if probeCalls.Load() != 4 {
		t.Fatalf("appear first frame must bypass/clear window probe cache: calls=%d want 4", probeCalls.Load())
	}

	// 4. 软隐藏清缓存，随后即使来 update 也必须重新探窗。
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	hub.mu.Lock()
	cacheValidAfterSoftHide := hub.inGameWindowProbeCache.valid
	hub.mu.Unlock()
	if cacheValidAfterSoftHide {
		t.Fatal("soft hide must clear inGameWindowProbeCache")
	}
	_ = push(MayhemTriggerAppear, rectA)
	if probeCalls.Load() != 5 {
		t.Fatalf("expand after soft hide must re-probe: calls=%d want 5", probeCalls.Load())
	}

	// 5. 窗口移动（GameRect 改变）在 2s 内立即重新探窗。
	probeMu.Lock()
	curWin.ClientRect = MayhemWindowRect{X: 120, Y: 40, W: 1920, H: 1080}
	curWin.ClientRectDip = MayhemWindowRect{X: 120, Y: 40, W: 1920, H: 1080}
	probeMu.Unlock()
	_ = push(MayhemTriggerUpdate, rectMoved)
	if probeCalls.Load() != 6 {
		t.Fatalf("window move must invalidate probe cache: calls=%d want 6", probeCalls.Load())
	}
}

// TestR327T29LegacyDirtyTitleCacheCleanupAndMinIDFilter 验收问题 #5：
// 旧版磁盘 mayhem-title-fingerprints.json 残留 Arena ID<1000（如 ID=3、28）在载入时自动过滤并重写清洗磁盘，
// 写入路径与 RecognizeSlot 无 allowedIDs 补查亦严拒 ID<1000。
func TestR327T29LegacyDirtyTitleCacheCleanupAndMinIDFilter(t *testing.T) {
	a := r175App(t)
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	sharedIcon := r327SynthIconVec(33001)

	viewDirty := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{3055, 1028, 2064}, map[int64][]byte{3055: sharedIcon, 1028: sharedIcon}, nil)
	fpDirty := ComputeMayhemTitleFingerprint(viewDirty, lay3.Slots[0].TitleRect)
	fpValid := ComputeMayhemTitleFingerprint(viewDirty, lay3.Slots[1].TitleRect)
	if !fpDirty.Valid || !fpValid.Valid {
		t.Fatalf("expected valid synthetic title fingerprints: dirty=%+v valid=%+v", fpDirty, fpValid)
	}

	// 写入模拟旧版 0.13.13 遗留的脏磁盘缓存（含 Arena ID=3、28 与合法海斗 ID=1028）。
	legacyPayload := struct {
		Version int                     `json:"version"`
		Entries []MayhemTitleCacheEntry `json:"entries"`
	}{
		Version: 1,
		Entries: []MayhemTitleCacheEntry{
			{Fingerprint: fpDirty.Hex(), AspectQ: fpDirty.AspectQ, AugmentID: 3, Rarity: MayhemRaritySilver},
			{Fingerprint: fpDirty.Hex(), AspectQ: fpDirty.AspectQ, AugmentID: 28, Rarity: MayhemRaritySilver},
			{Fingerprint: fpValid.Hex(), AspectQ: fpValid.AspectQ, AugmentID: 1028, Rarity: MayhemRaritySilver},
		},
	}
	legacyRaw, err := json.Marshal(legacyPayload)
	if err != nil {
		t.Fatalf("marshal legacy title cache failed: %v", err)
	}
	if err := writeLocalStoreFile(a.storage, mayhemTitleCacheFileName, legacyRaw); err != nil {
		t.Fatalf("seed legacy title cache failed: %v", err)
	}

	// 1. Supervisor 加载时自动过滤 ID<1000 并把清洗后的干净缓存重存回磁盘。
	sup := NewMayhemRecognizerSupervisor(a, nil)
	sup.ensureTitleCacheLoaded()

	loadedEntries := sup.titleCache.ExportEntries()
	if len(loadedEntries) != 1 || loadedEntries[0].AugmentID != 1028 {
		t.Fatalf("supervisor load must filter legacy ID<1000 entries, got %+v", loadedEntries)
	}
	diskRaw, err := readLocalStoreFile(a.storage, mayhemTitleCacheFileName)
	if err != nil {
		t.Fatalf("read cleaned disk title cache failed: %v", err)
	}
	var diskPayload struct {
		Version int                     `json:"version"`
		Entries []MayhemTitleCacheEntry `json:"entries"`
	}
	if err := json.Unmarshal(diskRaw, &diskPayload); err != nil {
		t.Fatalf("unmarshal cleaned disk cache failed: %v", err)
	}
	if len(diskPayload.Entries) != 1 || diskPayload.Entries[0].AugmentID != 1028 {
		t.Fatalf("legacy dirty entries were not rewritten/cleaned on disk: %+v", diskPayload.Entries)
	}

	// 2. 子进程上报的 ID<1000 脏条目在写入时也必须被过滤，不进入内存也不落盘。
	sup.handleSubprocessTitleCache(MayhemRecognizerTitleCacheEvent{
		Type:    MayhemMsgTitleCache,
		Replace: false,
		Entries: []MayhemTitleCacheEntry{
			{Fingerprint: fpDirty.Hex(), AspectQ: fpDirty.AspectQ, AugmentID: 3, Rarity: MayhemRaritySilver},
		},
	})
	if got := sup.titleCache.ExportEntries(); len(got) != 1 || got[0].AugmentID != 1028 {
		t.Fatalf("handleSubprocessTitleCache must reject ID<1000 entries, got %+v", got)
	}

	// 3. MayhemTitleCache.Put / PutSession / ImportEntries 全部拒绝 ID<1000，且 RecognizeSlot 无 allowedIDs 补查绝不命中 ID<1000。
	cache := NewMayhemTitleCache(16)
	cache.Put(fpDirty, 3, MayhemRaritySilver)
	cache.PutSession(fpDirty, 28, MayhemRaritySilver)
	cache.ImportEntries([]MayhemTitleCacheEntry{{Fingerprint: fpDirty.Hex(), AspectQ: fpDirty.AspectQ, AugmentID: 999, Rarity: MayhemRaritySilver}}, false)
	if cache.Len() != 0 {
		t.Fatalf("MayhemTitleCache must reject all AugmentID < 1000, got len=%d", cache.Len())
	}
	// 即使内存中被人工塞入脏条目，Lookup 与 RecognizeSlot 无 allowedIDs 补查也绝不返回它。
	cache.mu.Lock()
	cache.items = append(cache.items, mayhemTitleCacheItem{
		fp:        fpDirty,
		hexKey:    fpDirty.Hex(),
		augmentID: 3,
		rarity:    MayhemRaritySilver,
		lastUsed:  1,
	})
	cache.mu.Unlock()
	matcher := NewMayhemCatalogMatcher([]MayhemCatalogEntry{
		{ID: 1028, Name: "侵蚀", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 2064, Name: "快步", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
	}, nil)
	res := matcher.RecognizeSlot(viewDirty, lay3.Slots[0], MayhemRaritySilver, false, cache, &r327ScriptedSlotOCR{available: false})
	if res.Status != MayhemSlotStatusUnknown || res.AugmentID != 0 {
		t.Fatalf("RecognizeSlot strict cache fallback must never return Arena ID<1000, got %+v", res)
	}
}

// TestR327T29HubDeckAnchorRoundAndResultFallback 验收 D6 兜底（A）：Hub 按局内已展示卡组锚定轮次与锁定结果。
// 覆盖：收起展开引擎轮次 +1 卡组相同保持原轮次和结果；重随改一张保持同轮且仅更新那张卡；
// 三张全换当作新一轮；4 张卡按 N-1 (>=3) 处理；unknown 和 ID<1000 不参与匹配；对局结束/换局清空记录。
func TestR327T29HubDeckAnchorRoundAndResultFallback(t *testing.T) {
	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)

	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.500,
		AugmentNames: map[int64]string{
			1101: "卡一", 1102: "卡二", 1103: "卡三", 1104: "卡四",
			1203: "改三", 1204: "改四",
			2101: "新甲", 2102: "新乙", 2103: "新丙", 2104: "新丁",
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "B", WinRate: 0.490, PickRate: 0.05, StageRank: 40, StageTotal: 100, Games: 1200},
				1102: {Tier: "A", WinRate: 0.520, PickRate: 0.06, StageRank: 15, StageTotal: 100, Games: 1500},
				1103: {Tier: "B", WinRate: 0.480, PickRate: 0.04, StageRank: 55, StageTotal: 100, Games: 1100},
				1104: {Tier: "C", WinRate: 0.460, PickRate: 0.03, StageRank: 80, StageTotal: 100, Games: 1000},
				1203: {Tier: "OP", WinRate: 0.568, PickRate: 0.09, StageRank: 1, StageTotal: 100, Games: 2200},
				1204: {Tier: "S", WinRate: 0.548, PickRate: 0.07, StageRank: 4, StageTotal: 100, Games: 1800},
			},
			2: {
				1101: {Tier: "OP", WinRate: 0.590, PickRate: 0.11, StageRank: 1, StageTotal: 100, Games: 3000},
				1102: {Tier: "C", WinRate: 0.450, PickRate: 0.03, StageRank: 85, StageTotal: 100, Games: 2000},
				1103: {Tier: "A", WinRate: 0.530, PickRate: 0.07, StageRank: 12, StageTotal: 100, Games: 2100},
				1104: {Tier: "B", WinRate: 0.495, PickRate: 0.05, StageRank: 42, StageTotal: 100, Games: 1600},
				1203: {Tier: "B", WinRate: 0.470, PickRate: 0.04, StageRank: 66, StageTotal: 100, Games: 1400},
				1204: {Tier: "B", WinRate: 0.475, PickRate: 0.04, StageRank: 60, StageTotal: 100, Games: 1300},
				2101: {Tier: "S", WinRate: 0.555, PickRate: 0.08, StageRank: 3, StageTotal: 100, Games: 2500},
				2102: {Tier: "B", WinRate: 0.495, PickRate: 0.05, StageRank: 45, StageTotal: 100, Games: 1900},
				2103: {Tier: "A", WinRate: 0.518, PickRate: 0.06, StageRank: 18, StageTotal: 100, Games: 1700},
				2104: {Tier: "C", WinRate: 0.462, PickRate: 0.03, StageRank: 78, StageTotal: 100, Games: 1200},
			},
		},
		Styles: []MayhemStyle{},
	}

	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) { return hero, nil }
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		return MayhemGameWindow{
			Found:         true,
			Visible:       true,
			Foreground:    true,
			ScaleFactor:   1.0,
			ClientRect:    MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
			ClientRectDip: MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080},
		}, true
	}
	hub.mu.Unlock()

	sub, _, _, _, _ := hub.subscribe()
	defer hub.unsubscribe(sub)

	settings := MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true}
	var seq int64
	push := func(gameHash string, round int, cardCount int, trigger string, slots []MayhemRecognizerSlotState) MayhemOverlayInGameMessage {
		t.Helper()
		seq++
		a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
			GameIDHash:  gameHash,
			ChampionID:  61,
			Patch:       "16.24",
			OverlayEmit: true,
			Settings:    settings,
			State: MayhemRecognizerStateEvent{
				Type:      MayhemMsgState,
				Seq:       seq,
				Visible:   true,
				Trigger:   trigger,
				Round:     round,
				Rarity:    MayhemRarityGold,
				CardCount: cardCount,
				GameRect:  MayhemRecognizerRect{W: 1920, H: 1080},
				Slots:     slots,
			},
		})
		msg, ok := r327DrainLastInGameMsg(t, sub)
		if !ok {
			t.Fatalf("expected in-game message for seq=%d", seq)
		}
		return msg
	}

	// 1. 第 1 轮出现 [1101, 1102, 1103] -> 查 Stage 1（槽 1 52.0% 推荐）。
	m1 := push("match-anchor-0001", 1, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
	})
	if m1.Round != 1 || m1.Cards[0].WinRate == nil || *m1.Cards[0].WinRate != 0.490 || !m1.Cards[1].Recommended {
		t.Fatalf("initial round 1 mismatch: %+v", m1)
	}

	// 收起软隐藏，再展开时引擎误把轮次 +1 成 Round=2（甚至 Round=3），但卡组相同 -> 必须锚定回 Round=1 且结果完全不变！
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	mExpandDrift := push("match-anchor-0001", 2, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
	})
	if mExpandDrift.Round != 1 || !reflect.DeepEqual(mExpandDrift.Cards, m1.Cards) {
		t.Fatalf("expand with drifted engine round=2 must anchor back to round 1 with identical cards: got round=%d cards=%+v want=%+v",
			mExpandDrift.Round, mExpandDrift.Cards, m1.Cards)
	}

	// 2. 重随改一张（槽 2: 1103 -> 1203，即使引擎仍给误增的 Round=2）-> 保持同一轮 Round=1，槽 0/1 指标零变化，仅槽 2 更新为 Stage 1 的 1203 并重算推荐。
	mRerollOne := push("match-anchor-0001", 2, 3, MayhemTriggerReroll, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1203},
	})
	if mRerollOne.Round != 1 {
		t.Fatalf("reroll 1 card (2/3 overlap) must stay on round 1, got round=%d", mRerollOne.Round)
	}
	if mRerollOne.Cards[0].WinRate == nil || *mRerollOne.Cards[0].WinRate != 0.490 ||
		mRerollOne.Cards[1].WinRate == nil || *mRerollOne.Cards[1].WinRate != 0.520 {
		t.Fatalf("unchanged cards must keep Stage 1 locked metrics, got %+v", mRerollOne.Cards)
	}
	if mRerollOne.Cards[2].AugmentID != 1203 || mRerollOne.Cards[2].WinRate == nil || *mRerollOne.Cards[2].WinRate != 0.568 || !mRerollOne.Cards[2].Recommended || mRerollOne.Cards[1].Recommended {
		t.Fatalf("changed slot 2 must enrich with Stage 1 (1203 56.8%%) and take recommended badge, got %+v", mRerollOne.Cards)
	}

	// 3. 卡组消失后再出现：unknown 槽与 ID<1000 不参与新卡判定，仅合法已识别 ID 1101（在 deckIDs 内）暂定保持第 1 轮，
	// 且 Arena ID 28 降级为 unknown、整组按 D9 不亮推荐。
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	mOnlyOneValid := push("match-anchor-0001", 2, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusUnknown, AugmentID: 0},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 28},
	})
	if mOnlyOneValid.Round != 1 || mOnlyOneValid.Cards[2].Status != MayhemSlotStatusUnknown || mOnlyOneValid.Cards[2].AugmentID != 0 {
		t.Fatalf("softHidden frame with only valid ID 1101 in deckIDs and invalid ID 28 must stay round=1 and downgrade slot 2 to unknown, got round=%d cards=%+v", mOnlyOneValid.Round, mOnlyOneValid.Cards)
	}
	if mOnlyOneValid.Cards[0].Recommended || mOnlyOneValid.Cards[1].Recommended || mOnlyOneValid.Cards[2].Recommended {
		t.Fatalf("D9: incomplete slots with unknown/invalid ID must suppress recommended badge, got %+v", mOnlyOneValid.Cards)
	}

	// 4. 消失后三张全换 [2101, 2102, 2103] -> 存在不在 deckIDs 里的 ID，立刻判为新一轮 Round=2（查 Stage 2）。
	mNewRound := push("match-anchor-0001", 2, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 2102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2103},
	})
	if mNewRound.Round != 2 || mNewRound.Cards[0].WinRate == nil || *mNewRound.Cards[0].WinRate != 0.555 || !mNewRound.Cards[0].Recommended {
		t.Fatalf("all 3 cards changed must advance to engine round 2 with Stage 2 stats, got %+v", mNewRound)
	}

	// 5. 4 张卡：收起再展开 4/4 相同保持第 1 轮；可见态重随 1 张保持第 1 轮；选完消失后出现含新卡立刻进入新一轮 Round=2。
	a.HideMayhemInGameOverlay(true)
	_ = sub.drain()
	m4Init := push("match-anchor-4card", 1, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1104},
	})
	if m4Init.Round != 1 {
		t.Fatalf("4-card initial round mismatch: %d", m4Init.Round)
	}
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	// 4 卡软隐藏再展开 4/4 相同（引擎误报 Round=2）-> 准确拉回第 1 轮。
	m4ExpandSame := push("match-anchor-4card", 2, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1104},
	})
	if m4ExpandSame.Round != 1 {
		t.Fatalf("4-card expand 4/4 same must pull back to round 1, got round=%d", m4ExpandSame.Round)
	}
	// 可见态重随 3/4 相同（仅槽 3 换 1204），引擎误报 Round=2 -> 仍沿用第 1 轮且槽 3 查 Stage 1（54.8% 推荐）。
	m4ThreeSame := push("match-anchor-4card", 2, 4, MayhemTriggerReroll, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
		{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1204},
	})
	if m4ThreeSame.Round != 1 || m4ThreeSame.Cards[3].WinRate == nil || *m4ThreeSame.Cards[3].WinRate != 0.548 || !m4ThreeSame.Cards[3].Recommended {
		t.Fatalf("4-card visible reroll 3/4 overlap must stay on round 1 and update slot 3 with Stage 1 stats, got round=%d cards=%+v",
			m4ThreeSame.Round, m4ThreeSame.Cards)
	}
	// 选完消失后再出现含新卡 2101/2103 -> 按 D10 立刻进入新一轮 Round=2。
	a.HideMayhemInGameOverlay(false)
	_ = sub.drain()
	m4TwoSame := push("match-anchor-4card", 2, 4, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 2101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 2103},
		{Slot: 3, Status: MayhemSlotStatusReady, AugmentID: 1204},
	})
	if m4TwoSame.Round != 2 {
		t.Fatalf("4-card disappear then new cards 2101/2103 must start new round 2, got round=%d", m4TwoSame.Round)
	}

	// 6. 换局（GameIDHash 切换）与对局结束（destroy=true）必须清空锚定记录。
	mNewGame := push("match-anchor-0002", 2, 3, MayhemTriggerAppear, []MayhemRecognizerSlotState{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1102},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1103},
	})
	if mNewGame.Round != 2 || mNewGame.Cards[0].WinRate == nil || *mNewGame.Cards[0].WinRate != 0.590 {
		t.Fatalf("new game must clear prior deck anchors and use engine round 2 (Stage 2 59.0%%), got round=%d cards=%+v",
			mNewGame.Round, mNewGame.Cards)
	}
	a.HideMayhemInGameOverlay(true)
	_ = sub.drain()
	hub.mu.Lock()
	roundValidAfterDestroy := hub.inGameCurrentRound.valid
	memoLenAfterDestroy := len(hub.inGameMemoCache)
	hub.mu.Unlock()
	if roundValidAfterDestroy || memoLenAfterDestroy != 0 {
		t.Fatalf("game end destroy=true must clear current round tracker and memo cache, got roundValid=%v memo=%d", roundValidAfterDestroy, memoLenAfterDestroy)
	}
}

// TestR327T29B1NoDeadlockOnPersistentMidRangeChange 复现并验收复审缺陷 B1：
// 已落定槽出现落在 (StableIconMAD=5.5, RerollIconMAD=18.0) 的持久亮度/画面变化（如灰区恢复清晰、鼠标悬停高亮）时，
// 除 multiSlotSurge 拦截帧外必须更新 prevIconThumb/prevTitleThumb，确保下一静止帧立刻收敛 curStable=true 恢复重试不死锁，
// 同时收起前轻度淡出仍靠 settled* 防止污染挂起快照。
func TestR327T29B1NoDeadlockOnPersistentMidRangeChange(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(91001)
	iconMap := map[int64][]byte{1101: sharedIcon, 1102: sharedIcon, 1103: sharedIcon}
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
	}
	clearView := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, iconMap, nil)
	// 偏移 -11 落在 (5.5, 18.0) 中间区间：既不满足 curStable(<=5.5) 也不触发 reroll(>=18.0)。
	midShiftAll := r327CloneModifySlotROIs(clearView, lay3, []int{0, 1, 2}, -11, 0, false)
	hoverSlot1 := r327CloneModifySlotROIs(clearView, lay3, []int{1}, +10, 0, false)

	t.Run("GrayZoneUnknownToClearImageRecoversWithoutDeadlock", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "", 1: "", 2: ""})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 首轮以灰区稳定图入场，3 槽落成 unknown（prevIconThumb = midShiftAll）。
		eng.ProcessFrame(MayhemFrameInput{View: midShiftAll, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		outInit := eng.ProcessFrame(MayhemFrameInput{View: midShiftAll, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		if len(outInit.StateEvents) != 1 || outInit.StateEvents[0].Slots[0].Status != MayhemSlotStatusUnknown {
			t.Fatalf("expected initial unknown slots on gray frame, got %+v", outInit.StateEvents)
		}

		// 随后画面恢复清晰（相对 midShiftAll 的 iconMAD≈11，处于 (5.5, 18.0)）：
		// 原缺陷因非稳态冻结 prevIconThumb 会永远死锁 curStable==false 永不重试；修复后第 1 帧更新 prev*，第 2 帧起即可收敛并重试恢复 ready！
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		ocr.mu.Lock()
		ocr.binTexts = map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"}
		ocr.mu.Unlock()
		eng.ProcessFrame(MayhemFrameInput{View: clearView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		outRec := eng.ProcessFrame(MayhemFrameInput{View: clearView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(420 * time.Millisecond)})
		if len(outRec.StateEvents) != 1 || outRec.StateEvents[0].Trigger != MayhemTriggerUpdate {
			t.Fatalf("expected unknown retry recovery after mid-range brightness shift without deadlock, got %+v", outRec.StateEvents)
		}
		wantIDs := []int64{1101, 1102, 1103}
		for i, wantID := range wantIDs {
			if sl := outRec.StateEvents[0].Slots[i]; sl.Status != MayhemSlotStatusReady || sl.AugmentID != wantID {
				t.Fatalf("slot %d did not recover from mid-range shift: got %+v want %d", i, sl, wantID)
			}
		}
	})

	t.Run("UnknownSlotHoverShiftRecoversWithoutDeadlock", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: clearView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: clearView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})

		// 玩家鼠标悬停槽 1 产生持续高亮（iconMAD≈10，落在 (5.5, 18.0)）后保持静止，250ms 后自动重试恢复 ready(1102)。
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		eng.ProcessFrame(MayhemFrameInput{View: hoverSlot1, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		outHoverRec := eng.ProcessFrame(MayhemFrameInput{View: hoverSlot1, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(420 * time.Millisecond)})
		if len(outHoverRec.StateEvents) != 1 || outHoverRec.StateEvents[0].Slots[1].Status != MayhemSlotStatusReady || outHoverRec.StateEvents[0].Slots[1].AugmentID != 1102 {
			t.Fatalf("unknown slot under persistent hover brightness shift deadlocked: got %+v", outHoverRec.StateEvents)
		}
	})
}

// TestR327T29B2PendingRoundCheckDoesNotSwallowRound2AndRestoresAllSlots 复现并验收复审缺陷 B2：
// 1. 过渡期 3 槽落成 unknown 后清晰第 2 轮到来不被误当单槽重随吞掉，准确推进 Round 2；
// 2. 淡入期仅 1 槽停稳成 unknown、另 2 槽仍 loading 时清晰第 2 轮到来不被吞掉，准确推进 Round 2；
// 3. uncertain 首帧把原 ready 槽保留成 loading；即使后续灰区停稳落成非 loading（unknown/误识），延迟 resume 仍恢复全部匹配原 ready 槽。
func TestR327T29B2PendingRoundCheckDoesNotSwallowRound2AndRestoresAllSlots(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 14, 10, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(92001)
	iconMap := map[int64][]byte{1101: sharedIcon, 1102: sharedIcon, 1103: sharedIcon}
	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "甲卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1102, Name: "乙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 1103, Name: "丙卡", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 2101, Name: "新甲", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2101)},
		{ID: 2102, Name: "新乙", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2102)},
		{ID: 2103, Name: "新丙", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2103)},
	}
	r1View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1102, 1103}, iconMap, nil)
	grayZoneView := r327CloneModifySlotROIs(r1View, lay3, []int{0, 1, 2}, -13, 0, true)
	r2View := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{2101, 2102, 2103}, nil, nil)
	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRaritySilver, false, true)

	t.Run("TransitionUnknownThenClearRound2Advances", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮出现 -> 收起。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 过渡灰区静止 4 帧（enterActive 判 uncertain，后续停稳使 3 槽落成 unknown，但仍在 pendingRoundCheck 内）。
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "", 1: "", 2: ""})
		for k := 0; k < 4; k++ {
			eng.ProcessFrame(MayhemFrameInput{View: grayZoneView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400*time.Millisecond + time.Duration(k)*80*time.Millisecond)})
		}
		eng.mu.Lock()
		allUnknownAndPending := eng.pendingRoundCheck && eng.slots[0].state.Status == MayhemSlotStatusUnknown &&
			eng.slots[1].state.Status == MayhemSlotStatusUnknown && eng.slots[2].state.Status == MayhemSlotStatusUnknown
		eng.mu.Unlock()
		if !allUnknownAndPending {
			t.Fatal("expected all 3 slots settled to unknown while pendingRoundCheck=true before round 2 arrives")
		}

		// 清晰第 2 轮 3 张新卡出现：绝不能被误判为单槽重随吞掉第 2 轮！
		eng.ProcessFrame(MayhemFrameInput{View: r2View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(720 * time.Millisecond)})
		outR2 := eng.ProcessFrame(MayhemFrameInput{View: r2View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(800 * time.Millisecond)})
		if eng.CompletedRounds() != 1 || eng.CurrentRound() != 2 || len(outR2.StateEvents) != 1 || outR2.StateEvents[0].Round != 2 {
			t.Fatalf("clear round 2 after transition unknown was swallowed: completed=%d current=%d events=%+v",
				eng.CompletedRounds(), eng.CurrentRound(), outR2.StateEvents)
		}
		if outR2.StateEvents[0].Slots[0].AugmentID != 2101 || outR2.StateEvents[0].Slots[1].AugmentID != 2102 || outR2.StateEvents[0].Slots[2].AugmentID != 2103 {
			t.Fatalf("expected round 2 new cards recognized, got %+v", outR2.StateEvents[0].Slots)
		}
	})

	t.Run("SingleSlotUnknownWhileOthersLoadingDoesNotSwallowRound2", func(t *testing.T) {
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), nil, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮出现（3 槽图标共享且无 OCR -> 3 槽均为 unknown）-> 收起挂起。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 展开淡入：槽 0 两帧相同停稳落成 unknown，槽 1/2 两帧不同仍在 loading -> enterActive 判 uncertain。
		partialFade1 := r327CloneModifySlotROIs(r1View, lay3, []int{0}, -13, 0, true)
		partialFade1 = r327CloneModifySlotROIs(partialFade1, lay3, []int{1, 2}, -22, 0, true)
		partialFade2 := r327CloneModifySlotROIs(r1View, lay3, []int{0}, -13, 0, true)
		partialFade2 = r327CloneModifySlotROIs(partialFade2, lay3, []int{1, 2}, -12, 0, true)
		eng.ProcessFrame(MayhemFrameInput{View: partialFade1, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: partialFade2, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})

		// 清晰第 2 轮到来：槽 0 变化（changedStableSlots==1）但槽 1/2 处于 loading，不得误当单槽重随吞掉第 2 轮！
		eng.ProcessFrame(MayhemFrameInput{View: r2View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
		outR2 := eng.ProcessFrame(MayhemFrameInput{View: r2View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(640 * time.Millisecond)})
		if eng.CompletedRounds() != 1 || eng.CurrentRound() != 2 || len(outR2.StateEvents) != 1 || outR2.StateEvents[0].Round != 2 {
			t.Fatalf("partial 1-slot unknown + 2-slot loading must not swallow round 2: completed=%d current=%d events=%+v",
				eng.CompletedRounds(), eng.CurrentRound(), outR2.StateEvents)
		}
	})

	t.Run("UncertainFirstFrameKeepsReadyLoadingAndDelayedResumeRestoresNonLoadingSlots", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "甲卡", 1: "乙卡", 2: "丙卡"})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(64), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 第 1 轮 3 槽全部 ready -> 收起。
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(160 * time.Millisecond)})
		eng.ProcessFrame(MayhemFrameInput{View: emptyView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(240 * time.Millisecond)})

		// 构造灰区帧：3 槽图标偏移 -13（落在 (10,18) 灰区），槽 0/2 清空标题（落成 unknown），
		// 槽 1 保留非遮挡但不同于缓存的暗淡标题（不触发 TooltipBlocked），让灰区停稳后槽 1 触发 OCR 误识为 1101，
		// 此时 matched=0、mismatched<=1，enterActive 仍严格判 uncertain。
		r1Slot1DiffTitle := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{1101, 1999, 1103}, map[int64][]byte{1101: sharedIcon, 1999: sharedIcon, 1103: sharedIcon}, nil)
		grayMisrecView := r327CloneModifySlotROIs(r1Slot1DiffTitle, lay3, []int{0, 2}, -13, 0, true)
		grayMisrecView = r327CloneModifySlotROIs(grayMisrecView, lay3, []int{1}, -13, 0, false)

		// 模拟灰区帧若被识别会出错：槽 0 变 unknown，槽 1 误识成同图标候选「甲卡」(1101)，槽 2 变 unknown。
		ocr.setLayoutAndTexts(lay3, map[int]string{0: "", 1: "甲卡", 2: ""})
		eng.ProcessFrame(MayhemFrameInput{View: grayMisrecView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(400 * time.Millisecond)})
		outEnter := eng.ProcessFrame(MayhemFrameInput{View: grayMisrecView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(480 * time.Millisecond)})
		if len(outEnter.StateEvents) != 0 {
			t.Fatalf("uncertain first frame must not emit event, got %+v", outEnter.StateEvents)
		}
		// 断言 uncertain 首帧把原 ready 槽全部保留为 loading（而非立即识别成 unknown/误识 ready）。
		eng.mu.Lock()
		for i := 0; i < 3; i++ {
			if eng.slots[i].state.Status != MayhemSlotStatusLoading {
				t.Fatalf("uncertain first frame must keep originally ready slot %d as loading, got %+v", i, eng.slots[i].state)
			}
		}
		eng.mu.Unlock()

		// 再推进 2 帧灰区静止帧，使 3 槽脱离 loading（落成 unknown 与误识 ready(1101)），期间仍不得向 Hub 发旧轮事件。
		outG1 := eng.ProcessFrame(MayhemFrameInput{View: grayMisrecView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(560 * time.Millisecond)})
		outG2 := eng.ProcessFrame(MayhemFrameInput{View: grayMisrecView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(640 * time.Millisecond)})
		if len(outG1.StateEvents) != 0 || len(outG2.StateEvents) != 0 {
			t.Fatalf("events must stay suppressed during pendingRoundCheck, got %+v / %+v", outG1.StateEvents, outG2.StateEvents)
		}
		eng.mu.Lock()
		s0, s1, s2 := eng.slots[0].state, eng.slots[1].state, eng.slots[2].state
		eng.mu.Unlock()
		if s0.Status != MayhemSlotStatusUnknown || s1.Status != MayhemSlotStatusReady || s1.AugmentID != 1101 {
			t.Fatalf("expected gray-zone steady frames to settle into unknown/misrecognized(1101) before clear resume, got s0=%+v s1=%+v s2=%+v", s0, s1, s2)
		}

		// 清晰原第 1 轮到达 -> 延迟 resume 必须恢复全部 3 个匹配的原 ready 槽（覆盖 unknown 与误识的 1101）！
		outResume := eng.ProcessFrame(MayhemFrameInput{View: r1View, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(720 * time.Millisecond)})
		if eng.CompletedRounds() != 0 || eng.CurrentRound() != 1 || len(outResume.StateEvents) != 1 || outResume.StateEvents[0].Trigger != MayhemTriggerAppear || outResume.StateEvents[0].Round != 1 {
			t.Fatalf("delayed resume should restore round 1 appear, completed=%d current=%d events=%+v",
				eng.CompletedRounds(), eng.CurrentRound(), outResume.StateEvents)
		}
		wantIDs := []int64{1101, 1102, 1103}
		for i, wantID := range wantIDs {
			if sl := outResume.StateEvents[0].Slots[i]; sl.Status != MayhemSlotStatusReady || sl.AugmentID != wantID {
				t.Fatalf("delayed resume failed to restore non-loading slot %d: got %+v want ready(%d)", i, sl, wantID)
			}
		}
	})
}

// TestR327T29B3PendingTimeoutRelaxedAndNoOldLoadingFlashToHub 复现并验收复审缺陷 B3：
// 1. 55ms 轮询下长达 770ms（14 帧）的棱彩淡入动画（loading 动画帧不计入上限）绝不提前超时锁死旧轮次；
// 2. uncertain 期间不向 Hub 推旧轮的 loading，避免新一轮淡入时在叠加层闪现上一轮旧卡。
func TestR327T29B3PendingTimeoutRelaxedAndNoOldLoadingFlashToHub(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 14, 20, 0, 0, time.UTC)

	catalog := []MayhemCatalogEntry{
		{ID: 1101, Name: "旧甲", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(1101)},
		{ID: 1102, Name: "旧乙", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(1102)},
		{ID: 1103, Name: "旧丙", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(1103)},
		{ID: 2101, Name: "棱甲", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(2101)},
		{ID: 2102, Name: "棱乙", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(2102)},
		{ID: 2103, Name: "棱丙", Rarity: MayhemRarityPrismatic, IconVec: r327SynthIconVec(2103)},
	}
	r1View := r327BuildCardsPanelFrame(rect, MayhemRarityPrismatic, []int64{1101, 1102, 1103}, nil, nil)
	r2View := r327BuildCardsPanelFrame(rect, MayhemRarityPrismatic, []int64{2101, 2102, 2103}, nil, nil)
	emptyView := r327CachedBasePanelFrame(rect, 3, MayhemRarityPrismatic, false, true)

	// 基于第 2 轮新卡构造 2 个交替亮度淡入帧（相邻帧 iconMAD≈10 > StableIconMAD(5.5) 且不匹配第 1 轮），模拟棱彩持续淡入未停稳动画。
	fadeA := r327CloneModifySlotROIs(r2View, lay3, []int{0, 1, 2}, -22, 0, true)
	fadeB := r327CloneModifySlotROIs(r2View, lay3, []int{0, 1, 2}, -12, 0, true)

	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.500,
		AugmentNames:    map[int64]string{1101: "旧甲", 1102: "旧乙", 1103: "旧丙", 2101: "棱甲", 2102: "棱乙", 2103: "棱丙"},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				1101: {Tier: "A", WinRate: 0.520, StageRank: 10, StageTotal: 100, Games: 1200},
				1102: {Tier: "B", WinRate: 0.490, StageRank: 40, StageTotal: 100, Games: 1100},
				1103: {Tier: "B", WinRate: 0.485, StageRank: 45, StageTotal: 100, Games: 1000},
			},
			2: {
				2101: {Tier: "OP", WinRate: 0.570, StageRank: 1, StageTotal: 100, Games: 1800},
				2102: {Tier: "A", WinRate: 0.515, StageRank: 18, StageTotal: 100, Games: 1400},
				2103: {Tier: "B", WinRate: 0.495, StageRank: 35, StageTotal: 100, Games: 1300},
			},
		},
		Styles: []MayhemStyle{},
	}

	var clockMu sync.Mutex
	curNow := t0
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}

	engCfg := DefaultMayhemEngineConfig()
	engCfg.ActivePollInterval = 55 * time.Millisecond
	engCfg.Now = getNow
	eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), nil, nil, nil, &engCfg)
	settings := MayhemRecognizerSettings{AugmentCards: true, RecommendBadge: true, StyleFitHint: true}
	eng.HandleCommand(MayhemRecognizerCommand{
		Cmd:        MayhemCmdStart,
		Seq:        1,
		GameIDHash: "prismatic-55ms-01",
		ChampionID: 61,
		Patch:      "16.24",
		Settings:   &settings,
	})

	a := r175App(t)
	a.SetMayhemInGameOverlayEmit(true)
	hub := a.mayhemOverlayHub()
	hub.mu.Lock()
	hub.inGameWarmNow = getNow
	hub.loadInGameHeroFn = func(context.Context, int) (*mayhemInGameHeroData, error) { return hero, nil }
	hub.probeGameWindow = func() (MayhemGameWindow, bool) {
		return MayhemGameWindow{
			Found: true, Visible: true, Foreground: true, ScaleFactor: 1.0,
			ClientRect: MayhemWindowRect{W: 1920, H: 1080}, ClientRectDip: MayhemWindowRect{W: 1920, H: 1080},
		}, true
	}
	hub.mu.Unlock()
	sub, _, _, _, _ := hub.subscribe()
	defer hub.unsubscribe(sub)

	step := func(view MayhemPixelView, ts time.Time) {
		setNow(ts)
		out := eng.ProcessFrame(MayhemFrameInput{View: view, GameRect: rect, DPIScale: 1.0, Timestamp: ts})
		for _, ev := range out.StateEvents {
			a.HandleMayhemRecognizerInGameState(MayhemInGameStateUpdate{
				GameIDHash:  "prismatic-55ms-01",
				ChampionID:  61,
				Patch:       "16.24",
				OverlayEmit: true,
				Settings:    settings,
				State:       ev,
			})
		}
	}

	// 第 1 轮出现并被 Hub 锁定 -> 收起。
	step(r1View, t0)
	step(r1View, t0.Add(55*time.Millisecond))
	m1, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || m1.Round != 1 || m1.Cards[0].AugmentID != 1101 {
		t.Fatalf("expected round 1 locked in hub, ok=%v msg=%+v", ok, m1)
	}
	step(emptyView, t0.Add(110*time.Millisecond))
	step(emptyView, t0.Add(165*time.Millisecond))
	_ = sub.drain()

	// 第 2 轮以 55ms 轮询经历 14 帧（770ms）棱彩淡入动画（全部 loading 动画帧）：
	// 1. 不可提前超时锁死在 Round 1；2. 整个 uncertain 期间 Hub 必须收到 0 条旧轮消息（绝不闪现第 1 轮旧卡）。
	fadeStart := t0.Add(300 * time.Millisecond)
	for k := 0; k < 14; k++ {
		v := fadeA
		if k%2 == 1 {
			v = fadeB
		}
		step(v, fadeStart.Add(time.Duration(k)*55*time.Millisecond))
		if flashed := sub.drain(); len(flashed) != 0 {
			t.Fatalf("uncertain fade-in frame #%d leaked stale round message to Hub: %d frames", k, len(flashed))
		}
	}

	// 淡入结束，第 15-16 帧停稳为清晰第 2 轮新卡 -> 推进 Round 2 并直接向 Hub 推送第 2 轮新卡。
	step(r2View, fadeStart.Add(14*55*time.Millisecond))
	step(r2View, fadeStart.Add(15*55*time.Millisecond))
	m2, ok := r327DrainLastInGameMsg(t, sub)
	if !ok || eng.CompletedRounds() != 1 || eng.CurrentRound() != 2 || m2.Round != 2 {
		t.Fatalf("55ms prismatic fade-in should advance cleanly to round 2 without premature timeout: ok=%v completed=%d current=%d msgRound=%d",
			ok, eng.CompletedRounds(), eng.CurrentRound(), m2.Round)
	}
	if m2.Cards[0].AugmentID != 2101 || m2.Cards[1].AugmentID != 2102 || m2.Cards[2].AugmentID != 2103 || !m2.Cards[0].Recommended {
		t.Fatalf("expected round 2 prismatic cards in hub, got %+v", m2.Cards)
	}
}

// TestR327T29B4StaticRetryAlternatesBinarizedAndTimeoutDoesNotLatch 复现并验收复审缺陷 B4：
// 1. 静止帧重试按奇偶交替使用 RawOnly 与 BinarizedOnly（严格单槽 1 次 OCR，不永久放弃二值化），2 字短标题可在后续二值化重试恢复；
// 2. 初识或重试中二值化 OCR 超时/报错（binErr != nil）时绝不将 binarizedTried 置为 true，下一次重试优先补试 BinarizedOnly。
func TestR327T29B4StaticRetryAlternatesBinarizedAndTimeoutDoesNotLatch(t *testing.T) {
	rect := MayhemRecognizerRect{W: 1920, H: 1080}
	lay3, _ := ComputeMayhemLayout(rect, 3, 1.0, nil)
	t0 := time.Date(2026, 12, 12, 14, 30, 0, 0, time.UTC)

	sharedIcon := r327SynthIconVec(94001)
	catalog := []MayhemCatalogEntry{
		{ID: 1028, Name: "侵蚀", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 2064, Name: "快步", Rarity: MayhemRaritySilver, IconVec: sharedIcon},
		{ID: 2018, Name: "护盾专家", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(2018)},
		{ID: 1087, Name: "台风", Rarity: MayhemRaritySilver, IconVec: r327SynthIconVec(1087)},
	}
	panelView := r327BuildCardsPanelFrame(rect, MayhemRaritySilver, []int64{2018, 1028, 1087}, map[int64][]byte{1028: sharedIcon}, nil)

	t.Run("StaticRetriesAlternateRawAndBinarized", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{available: true}
		ocr.setLayoutAndTexts(lay3, map[int]string{1: ""})
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		// 初识（raw + bin）后推进 5 次 300ms 静止重试。
		eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		for k := 1; k <= 5; k++ {
			eng.ProcessFrame(MayhemFrameInput{
				View:      panelView,
				GameRect:  rect,
				DPIScale:  1.0,
				Timestamp: t0.Add(80*time.Millisecond + time.Duration(k)*300*time.Millisecond),
			})
		}
		wantSeq := []string{"raw", "bin", "raw", "bin", "raw", "bin", "raw"}
		if gotSeq := ocr.snapshotCallKinds(); !reflect.DeepEqual(gotSeq, wantSeq) {
			t.Fatalf("static retries must alternate raw and bin: got=%v want=%v", gotSeq, wantSeq)
		}
	})

	t.Run("BinarizedTimeoutDoesNotSetBinarizedTriedAndRetriesBinarizedNext", func(t *testing.T) {
		ocr := &r327ScriptedSlotOCR{
			available:    true,
			binTexts:     map[int]string{1: "侵蚀"},
			binErrCounts: map[int]int{1: 1}, // 初识二值化触发 WinRT 超时报错
			binErr:       context.DeadlineExceeded,
		}
		ocr.setLayoutAndTexts(lay3, map[int]string{1: ""}) // 原图 OCR 持续空串，只有二值化能认出「侵蚀」
		engCfg := DefaultMayhemEngineConfig()
		engCfg.Now = newDeterministicRecognizerClock(t0, time.Millisecond)
		eng := NewMayhemRecognizerEngine(NewMayhemCatalogMatcher(catalog, nil), NewMayhemTitleCache(32), ocr, nil, nil, &engCfg)
		eng.HandleCommand(MayhemRecognizerCommand{Cmd: MayhemCmdStart, Seq: 1, Settings: &MayhemRecognizerSettings{AugmentCards: true}})

		eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0})
		eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(80 * time.Millisecond)})
		eng.mu.Lock()
		latched := eng.slots[1].binarizedTried
		eng.mu.Unlock()
		if latched {
			t.Fatal("binarized OCR timeout/error must NOT latch binarizedTried=true")
		}

		// 满 250ms 后第 1 次重试必须立刻优先补跑 BinarizedOnly，直接认出「侵蚀」(1028)！
		outRec := eng.ProcessFrame(MayhemFrameInput{View: panelView, GameRect: rect, DPIScale: 1.0, Timestamp: t0.Add(340 * time.Millisecond)})
		if len(outRec.StateEvents) != 1 || outRec.StateEvents[0].Slots[1].Status != MayhemSlotStatusReady || outRec.StateEvents[0].Slots[1].AugmentID != 1028 {
			t.Fatalf("first retry after binarized timeout must immediately retry BinarizedOnly and recover 1028, got %+v", outRec.StateEvents)
		}
		wantSeq := []string{"raw", "bin", "bin"}
		if gotSeq := ocr.snapshotCallKinds(); !reflect.DeepEqual(gotSeq, wantSeq) {
			t.Fatalf("expected raw->bin(timeout)->bin(retry #1) sequence, got %v", gotSeq)
		}
	})
}

// TestR327T29B5HubRejectsArenaIDOverwrite 复现并验收复审缺陷 B5 与建议 #6：
// 首帧与 Reroll 富化统一以 < mayhemMinAugmentID (1000) 严拒 Arena 脏 ID，
// 防止非法 ID 被富化、参与推荐或让整组误亮推荐角标。
func TestR327T29B5HubRejectsArenaIDOverwrite(t *testing.T) {
	hero := &mayhemInGameHeroData{
		ChampionID:      61,
		Patch:           "16.24",
		ChampionWinRate: 0.50,
		AugmentNames: map[int64]string{
			28:   "非法竞技场28",
			999:  "非法竞技场999",
			1101: "合法海斗一",
			1203: "合法海斗二",
			1028: "合法海斗三",
		},
		Stages: map[int]map[int64]mayhemInGameAugmentStat{
			1: {
				28:   {Tier: "OP", WinRate: 0.90, StageRank: 1, StageTotal: 100, Games: 5000},
				999:  {Tier: "OP", WinRate: 0.88, StageRank: 2, StageTotal: 100, Games: 5000},
				1101: {Tier: "A", WinRate: 0.52, StageRank: 10, StageTotal: 100, Games: 1500},
				1203: {Tier: "S", WinRate: 0.56, StageRank: 3, StageTotal: 100, Games: 1800},
				1028: {Tier: "B", WinRate: 0.50, StageRank: 30, StageTotal: 100, Games: 1200},
			},
		},
		Styles: []MayhemStyle{
			{
				Kind:      "topWinRate",
				Name:      "测试流派",
				CoreItems: []int{3089},
				Augments: []MayhemAugmentRef{
					{ID: 28, Name: "非法竞技场28", Core: true},
					{ID: 1203, Name: "合法海斗二", Core: true},
				},
			},
		},
	}
	settings := MayhemOverlayInGameSettings{RecommendBadge: true, StyleFitHint: true}

	// 传入 Arena ID=28、999、3 -> 全部清空指标、无流派契合，且整组不亮推荐。
	dirtyCards := enrichMayhemInGameCards([]MayhemOverlayInGameCard{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 28},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 999},
	}, 1, settings, hero, nil)
	if dirtyCards[1].WinRate != nil || dirtyCards[1].Name != "" || dirtyCards[1].StyleFit != nil ||
		dirtyCards[2].WinRate != nil || dirtyCards[2].Name != "" {
		t.Fatalf("Arena IDs (<1000) must not be enriched: %+v", dirtyCards)
	}
	if dirtyCards[0].Recommended || dirtyCards[1].Recommended || dirtyCards[2].Recommended {
		t.Fatalf("Arena ID (<1000) in group must suppress recommendation badge under D9: %+v", dirtyCards)
	}
	if dirtyCards[0].WinRate == nil || *dirtyCards[0].WinRate != 0.52 {
		t.Fatalf("valid ready slot 0 should still display stats: %+v", dirtyCards[0])
	}

	// 全部替换为合法海斗 ID (>=1000) -> 全部正常富化并唯一推荐 1203。
	cleanCards := enrichMayhemInGameCards([]MayhemOverlayInGameCard{
		{Slot: 0, Status: MayhemSlotStatusReady, AugmentID: 1101},
		{Slot: 1, Status: MayhemSlotStatusReady, AugmentID: 1203},
		{Slot: 2, Status: MayhemSlotStatusReady, AugmentID: 1028},
	}, 1, settings, hero, nil)
	if !cleanCards[1].Recommended || cleanCards[0].Recommended || cleanCards[2].Recommended || cleanCards[1].StyleFit == nil {
		t.Fatalf("all valid mayhem IDs (>=1000) should enrich and recommend 1203: %+v", cleanCards)
	}
}
