package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	qq101VersionPath    = "/go/database/versionlist"
	qq101RiftPath       = "/go/battle_info/odp_proxy/lol_101strategy"
	qq101ResponseMax    = 2 << 20
	qq101RequestTimeout = 8 * time.Second
	qq101DetailWait     = 1500 * time.Millisecond
	qq101RetryDelay     = 250 * time.Millisecond
	qq101ProbeCooldown  = 30 * time.Minute
)

type qq101Envelope struct {
	Code   int             `json:"code"`
	Data   json.RawMessage `json:"data"`
	Result json.RawMessage `json:"result"`
}

type qq101ProbePart struct {
	Name      string `json:"name"`
	Outcome   string `json:"outcome"`
	Count     int    `json:"count"`
	Bytes     int    `json:"bytes"`
	ErrorKind string `json:"errorKind,omitempty"`
}

func (p *championProvider) fetchQQ101(ctx context.Context, requestPath string, query url.Values) ([]byte, error) {
	data, _, err := p.fetchWithMetadataCacheKeyLoader(ctx, qq101Host, requestPath, query, qq101ResponseMax, "application/json", "", func(loadCtx context.Context) ([]byte, error) {
		var lastErr error
		for attempt := 0; attempt < 2; attempt++ {
			attemptCtx, cancel := context.WithTimeout(loadCtx, qq101RequestTimeout)
			data, err := p.fetchDirect(attemptCtx, qq101Host, requestPath, query, qq101ResponseMax, "application/json")
			cancel()
			if err == nil {
				return data, nil
			}
			lastErr = err
			if loadCtx.Err() != nil || !qq101Retryable(err) || attempt == 1 {
				break
			}
			timer := time.NewTimer(qq101RetryDelay << attempt)
			select {
			case <-loadCtx.Done():
				timer.Stop()
				return nil, loadCtx.Err()
			case <-timer.C:
			}
		}
		return nil, lastErr
	})
	return data, err
}

func qq101Retryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || strings.Contains(strings.ToLower(err.Error()), "disabled by feature gate") {
		return false
	}
	status := championUpstreamHTTPStatus(err)
	return status == 0 || status == httpStatusTooManyRequests || status >= 500
}

const httpStatusTooManyRequests = 429

func parseQQ101LatestPatch(data []byte) (string, error) {
	var envelope qq101Envelope
	if json.Unmarshal(data, &envelope) != nil || envelope.Code != 0 {
		return "", errors.New("QQ101 patch response changed")
	}
	var patches []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(envelope.Data, &patches) != nil || len(patches) == 0 {
		return "", errors.New("QQ101 patch list is empty")
	}
	patch := strings.TrimSpace(patches[0].Name)
	if !validQQ101PatchName(patch) {
		return "", errors.New("QQ101 patch name is invalid")
	}
	return patch, nil
}

func validQQ101PatchName(value string) bool {
	major, minor, ok := parsePatchVersion(value)
	return ok && major > 0 && minor >= 0 && strings.Contains(value, ".")
}

func qq101InnerPayload(data []byte, fieldID string) ([]byte, error) {
	var envelope qq101Envelope
	if json.Unmarshal(data, &envelope) != nil || envelope.Code != 0 {
		return nil, errors.New("QQ101 upstream returned an error")
	}
	var payload json.RawMessage
	if len(envelope.Data) > 0 && string(envelope.Data) != "null" {
		var body struct {
			Result      json.RawMessage            `json:"result"`
			FieldValues map[string]json.RawMessage `json:"_fieldValues"`
		}
		if json.Unmarshal(envelope.Data, &body) == nil {
			payload = body.FieldValues["R"+fieldID]
			if len(payload) == 0 {
				payload = body.Result
			}
		} else {
			payload = envelope.Data
		}
	}
	if len(payload) == 0 {
		payload = envelope.Result
	}
	return normalizeQQ101Payload(payload)
}

func normalizeQQ101Payload(payload json.RawMessage) ([]byte, error) {
	payload = json.RawMessage(strings.TrimSpace(string(payload)))
	if len(payload) == 0 || string(payload) == "null" {
		return nil, errors.New("QQ101 returned an empty response")
	}
	if payload[0] == '"' {
		var value string
		if json.Unmarshal(payload, &value) != nil {
			return nil, errors.New("QQ101 returned an invalid embedded payload")
		}
		value = strings.TrimSpace(value)
		if value == "" || value == "-1" {
			return nil, errors.New("QQ101 returned an empty response")
		}
		return []byte(value), nil
	}
	return payload, nil
}

func (p *championProvider) loadQQ101LatestPatch(ctx context.Context) (string, error) {
	data, err := p.fetchQQ101(ctx, qq101VersionPath, url.Values{"zone": {"lol"}, "from": {"h5"}})
	if err != nil {
		return "", err
	}
	return parseQQ101LatestPatch(data)
}

func qq101TierID(tier string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "all":
		return 255, true
	case "gold_plus":
		return 24, true
	case "platinum_plus":
		return 25, true
	case "emerald_plus":
		return 26, true
	case "diamond_plus":
		return 27, true
	case "master":
		return 8, true
	case "master_plus":
		return 28, true
	case "grandmaster":
		return 9, true
	case "challenger":
		return 10, true
	default:
		return 0, false
	}
}

func qq101PositionName(position string) string {
	switch strings.ToLower(strings.TrimSpace(position)) {
	case "top":
		return "TOP"
	case "jungle":
		return "JUNGLE"
	case "mid", "middle":
		return "MIDDLE"
	case "adc", "bottom":
		return "BOTTOM"
	case "support", "utility":
		return "SUPPORT"
	default:
		return "ALL"
	}
}

func qq101RiftQuery(patch, tier, position string, championID int) (url.Values, error) {
	tierID, ok := qq101TierID(tier)
	if !ok {
		return nil, fmt.Errorf("QQ101 tier %q is unsupported", tier)
	}
	return url.Values{
		"itier":      {strconv.Itoa(tierID)},
		"version_id": {patch},
		"lane":       {qq101PositionName(position)},
		"championid": {strconv.Itoa(championID)},
	}, nil
}

func (p *championProvider) loadQQ101Positions(ctx context.Context, championID int, tier string) ([]championPositionOption, string, error) {
	patch, err := p.loadQQ101LatestPatch(ctx)
	if err != nil {
		return nil, "", err
	}
	query, err := qq101RiftQuery(patch, tier, "", championID)
	if err != nil {
		return nil, patch, err
	}
	query.Del("lane")
	data, err := p.fetchQQ101(ctx, qq101RiftPath+"_newlane", query)
	if err != nil {
		return nil, patch, err
	}
	positions, err := parseQQ101Positions(data)
	return positions, patch, err
}

func parseQQ101Positions(data []byte) ([]championPositionOption, error) {
	payload, err := qq101InnerPayload(data, "18122")
	if err != nil {
		return nil, err
	}
	var body struct {
		LaneDetails string `json:"lane_details"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return nil, errors.New("QQ101 positions payload changed")
	}
	result := make([]championPositionOption, 0, 5)
	for _, record := range splitQQ101Records(body.LaneDetails) {
		positionName, values, ok := strings.Cut(record, "：")
		if !ok {
			positionName, values, ok = strings.Cut(record, ":")
		}
		if !ok {
			continue
		}
		position := normalizeQQ101Position(positionName)
		fields := strings.Split(strings.TrimSpace(values), "_")
		if position == "" || len(fields) < 6 {
			continue
		}
		pickRate, pickOK := parseQQ101Percent(fields[0])
		winRate, winOK := parseQQ101Percent(fields[1])
		banRate, banOK := parseQQ101Percent(fields[2])
		roleRate, roleOK := parseQQ101Percent(fields[5])
		if !pickOK || !winOK || !banOK || !roleOK || roleRate <= 0 {
			continue
		}
		tierValue, _ := strconv.Atoi(strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(fields[3])), "T"))
		rankValue, _ := strconv.Atoi(strings.TrimSpace(fields[4]))
		result = append(result, championPositionOption{Position: position, PickRate: pickRate, WinRate: winRate, BanRate: banRate, RoleRate: roleRate, Tier: tierValue, Rank: rankValue})
	}
	if len(result) == 0 {
		return nil, errors.New("QQ101 positions response is empty")
	}
	return result, nil
}

func normalizeQQ101Position(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "TOP":
		return "top"
	case "JUNGLE":
		return "jungle"
	case "MIDDLE", "MID":
		return "mid"
	case "BOTTOM", "ADC":
		return "adc"
	case "SUPPORT", "UTILITY":
		return "support"
	default:
		return ""
	}
}

func parseQQ101Percent(value string) (float64, bool) {
	parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	return parsed, err == nil && parsed >= 0 && parsed <= 100
}

func mergeQQ101PositionShares(existing, official []championPositionOption) []championPositionOption {
	if len(official) == 0 {
		return existing
	}
	result := make([]championPositionOption, 0, len(existing)+len(official))
	merged := make(map[string]bool, len(existing))
	for _, current := range existing {
		merged[current.Position] = true
		result = append(result, current)
	}
	for _, item := range official {
		if !merged[item.Position] {
			result = append(result, item)
		}
	}
	return result
}

func splitQQ101Records(value string) []string {
	parts := strings.Split(strings.TrimSpace(value), "#")
	result := parts[:0]
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" && part != "-1" {
			result = append(result, part)
		}
	}
	return result
}

type qq101FallbackBuild struct {
	depths  map[int][]championMetricRow
	starter []championMetricRow
	boots   []championMetricRow
	core    []championMetricRow
}

func parseQQ101ItemMetricSection(raw string) []championMetricRow {
	var rows []championMetricRow
	for _, record := range splitQQ101Records(raw) {
		fields := strings.Split(record, "_")
		if len(fields) != 4 {
			continue
		}
		rank, rankErr := strconv.Atoi(strings.TrimSpace(fields[1]))
		pickRate, pickOK := parseQQ101Percent(fields[2])
		winRate, winOK := parseQQ101Percent(fields[3])
		assets := make([]championAsset, 0, 3)
		for _, rawID := range strings.Split(fields[0], ",") {
			itemID, itemErr := strconv.Atoi(strings.TrimSpace(rawID))
			if itemErr != nil || itemID <= 0 {
				assets = nil
				break
			}
			assets = append(assets, championAsset{ID: itemID, Kind: "item", Name: strconv.Itoa(itemID), Source: "ddragon"})
		}
		if rankErr != nil || rank <= 0 || !pickOK || !winOK || len(assets) == 0 {
			continue
		}
		rows = append(rows, championMetricRow{
			Assets: assets, PickRate: pickRate, WinRate: winRate, GamesUnavailable: true,
		})
	}
	return rows
}

// parseQQ101FallbackBuild 复用 18087 响应解析 4/5/6 件套，并在上游携带标准格式的
// 出门装/鞋子/核心装字段时一并提取供 OP.GG 软超时首屏兜底使用。
func parseQQ101FallbackBuild(data []byte) (qq101FallbackBuild, error) {
	payload, err := qq101InnerPayload(data, "18087")
	if err != nil {
		return qq101FallbackBuild{}, err
	}
	var body struct {
		Fourth      string `json:"forth_details"`
		Fifth       string `json:"fifth_details"`
		Sixth       string `json:"sixth_details"`
		Core        string `json:"core_details"`
		Shoes       string `json:"shoes_details"`
		BootsLegacy string `json:"shoe_details"`
		Starting    string `json:"starting_details"`
		OutLegacy   string `json:"out_details"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return qq101FallbackBuild{}, errors.New("QQ101 build payload changed")
	}
	depths := make(map[int][]championMetricRow, 3)
	for depth, raw := range map[int]string{4: body.Fourth, 5: body.Fifth, 6: body.Sixth} {
		if rows := parseQQ101ItemMetricSection(raw); len(rows) > 0 {
			depths[depth] = rows
		}
	}
	core := parseQQ101ItemMetricSection(body.Core)
	bootsRaw := body.Shoes
	if strings.TrimSpace(bootsRaw) == "" {
		bootsRaw = body.BootsLegacy
	}
	boots := parseQQ101ItemMetricSection(bootsRaw)
	starterRaw := body.Starting
	if strings.TrimSpace(starterRaw) == "" {
		starterRaw = body.OutLegacy
	}
	starter := parseQQ101ItemMetricSection(starterRaw)
	if len(depths[4])+len(depths[5])+len(depths[6])+len(core)+len(boots)+len(starter) == 0 {
		return qq101FallbackBuild{}, errors.New("QQ101 build response is empty")
	}
	return qq101FallbackBuild{
		depths:  depths,
		starter: starter,
		boots:   boots,
		core:    core,
	}, nil
}

func parseQQ101BuildRows(data []byte) (map[int][]championMetricRow, error) {
	parsed, err := parseQQ101FallbackBuild(data)
	if err != nil {
		return nil, err
	}
	if len(parsed.depths[4])+len(parsed.depths[5])+len(parsed.depths[6]) == 0 {
		return nil, errors.New("QQ101 build response is empty")
	}
	return parsed.depths, nil
}

func parseQQ101BuildCounts(data []byte) (int, int, int, error) {
	rows, err := parseQQ101BuildRows(data)
	if err != nil {
		return 0, 0, 0, err
	}
	return len(rows[4]), len(rows[5]), len(rows[6]), nil
}

func (p *championProvider) hydrateQQ101MetricPaths(rows []championMetricRow) {
	for rowIndex := range rows {
		for assetIndex := range rows[rowIndex].Assets {
			asset := &rows[rowIndex].Assets[assetIndex]
			asset.Path = p.ddragonAssetPath(asset.Kind, asset.ID)
		}
	}
}

func (p *championProvider) loadQQ101FallbackBuild(ctx context.Context, championID int, tier, position string) (qq101FallbackBuild, string, error) {
	patch, err := p.loadQQ101LatestPatch(ctx)
	if err != nil {
		return qq101FallbackBuild{}, "", err
	}
	query, err := qq101RiftQuery(patch, tier, position, championID)
	if err != nil {
		return qq101FallbackBuild{}, patch, err
	}
	data, err := p.fetchQQ101(ctx, qq101RiftPath+"_build", query)
	if err != nil {
		return qq101FallbackBuild{}, patch, err
	}
	parsed, err := parseQQ101FallbackBuild(data)
	if err == nil {
		for _, depth := range []int{4, 5, 6} {
			p.hydrateQQ101MetricPaths(parsed.depths[depth])
		}
		p.hydrateQQ101MetricPaths(parsed.starter)
		p.hydrateQQ101MetricPaths(parsed.boots)
		p.hydrateQQ101MetricPaths(parsed.core)
	}
	return parsed, patch, err
}

func (p *championProvider) loadQQ101BuildRows(ctx context.Context, championID int, tier, position string) (map[int][]championMetricRow, string, error) {
	parsed, patch, err := p.loadQQ101FallbackBuild(ctx, championID, tier, position)
	if err != nil {
		return nil, patch, err
	}
	if len(parsed.depths[4])+len(parsed.depths[5])+len(parsed.depths[6]) == 0 {
		return nil, patch, errors.New("QQ101 build response is empty")
	}
	return parsed.depths, patch, nil
}

func parseQQ101RuneCount(data []byte) (int, error) {
	payload, err := qq101InnerPayload(data, "18119")
	if err != nil {
		return 0, err
	}
	var body struct {
		RuneTop string `json:"rune_top_details"`
		Top     string `json:"top_details"`
		Runes   string `json:"rune_details"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return 0, errors.New("QQ101 rune payload changed")
	}
	count := 0
	for _, value := range []string{body.RuneTop, body.Top, body.Runes} {
		if count = len(splitQQ101Records(value)); count > 0 {
			break
		}
	}
	if count == 0 {
		return 0, errors.New("QQ101 rune response is empty")
	}
	return count, nil
}

func parseQQ101SpellCount(data []byte) (int, error) {
	payload, err := qq101InnerPayload(data, "18029")
	if err != nil {
		return 0, err
	}
	var body struct {
		Details string `json:"data_details"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return 0, errors.New("QQ101 spell payload changed")
	}
	count := len(splitQQ101Records(body.Details))
	if count == 0 {
		return 0, errors.New("QQ101 spell response is empty")
	}
	return count, nil
}

// parseQQ101SpellRows 解析 QQ101 18029 召唤师技能组合（真实线上格式为 spell1_spell2_winRate_pickRate，
// 且按技能 ID 字典序排列而非按出场率降序），按出场率降序取前 3 组；
// 仅在 OP.GG 主详情超过软超时预算时作为对局首屏兜底，后续 OP.GG 到达后由增量补齐覆盖。
func parseQQ101SpellRows(data []byte) ([]championMetricRow, error) {
	payload, err := qq101InnerPayload(data, "18029")
	if err != nil {
		return nil, err
	}
	var body struct {
		Details string `json:"data_details"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return nil, errors.New("QQ101 spell payload changed")
	}
	rows := make([]championMetricRow, 0, 5)
	for _, record := range splitQQ101Records(body.Details) {
		fields := strings.Split(record, "_")
		if len(fields) != 4 {
			continue
		}
		spell1, err1 := strconv.Atoi(strings.TrimSpace(fields[0]))
		spell2, err2 := strconv.Atoi(strings.TrimSpace(fields[1]))
		winRate, winOK := parseQQ101Percent(fields[2])
		pickRate, pickOK := parseQQ101Percent(fields[3])
		if err1 != nil || err2 != nil || spell1 <= 0 || spell2 <= 0 || spell1 == spell2 || !pickOK || !winOK {
			continue
		}
		rows = append(rows, championMetricRow{
			Assets: []championAsset{
				{ID: spell1, Kind: "spell", Name: strconv.Itoa(spell1), Source: "ddragon"},
				{ID: spell2, Kind: "spell", Name: strconv.Itoa(spell2), Source: "ddragon"},
			},
			PickRate: pickRate, WinRate: winRate, GamesUnavailable: true,
		})
	}
	if len(rows) == 0 {
		return nil, errors.New("QQ101 spell response is empty")
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].PickRate != rows[j].PickRate {
			return rows[i].PickRate > rows[j].PickRate
		}
		return rows[i].WinRate > rows[j].WinRate
	})
	if len(rows) > 3 {
		rows = rows[:3]
	}
	return rows, nil
}

func (p *championProvider) loadQQ101SpellRows(ctx context.Context, championID int, tier, position string) ([]championMetricRow, string, error) {
	patch, err := p.loadQQ101LatestPatch(ctx)
	if err != nil {
		return nil, "", err
	}
	query, err := qq101RiftQuery(patch, tier, position, championID)
	if err != nil {
		return nil, patch, err
	}
	data, err := p.fetchQQ101(ctx, qq101RiftPath+"_skill", query)
	if err != nil {
		return nil, patch, err
	}
	rows, err := parseQQ101SpellRows(data)
	if err == nil {
		p.hydrateQQ101MetricPaths(rows)
	}
	return rows, patch, err
}

// qq101RuneSubStyleID 映射 QQ101 18119 rune_top_details 第 3 字段的副系拼音缩写到 Data Dragon 符文系 ID。
var qq101RuneSubStyleID = map[string]int{
	"jm": 8000, // 精密 Precision
	"zz": 8100, // 主宰 Domination
	"ws": 8200, // 巫术 Sorcery
	"qd": 8300, // 启迪 Inspiration
	"jj": 8400, // 坚决 Resolve
}

// parseQQ101RunePages 严格按真实 QQ101 18119 `rune_top_details` 结构解析并对照 Data Dragon 符文树校验：
// 每条记录须严格为 7 段：rank_keystoneID_subStyleCode_9个逗号分隔ID_pickRate_winRate_games；
// 前 6 个符文必须恰好归属主副 2 系、任意同槽冲突直接拒绝、主系覆盖 0..3 四槽且首枚等于 keystoneID、
// 副系不含基石且与 subStyleCode 一致、后 3 个属性碎片完整逐行匹配；
// 任意条件不满足直接拒绝（绝不编造或输出缺碎片残缺页），并按 rank 升序纠正上游字典序（10,11,12,1,2...）。
func parseQQ101RunePages(data []byte, styles []ddragonRuneStyle) []championRunePage {
	if len(styles) == 0 {
		return nil
	}
	payload, err := qq101InnerPayload(data, "18119")
	if err != nil {
		return nil
	}
	var body struct {
		RuneTop string `json:"rune_top_details"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return nil
	}
	records := splitQQ101Records(body.RuneTop)
	if len(records) == 0 {
		return nil
	}
	type runeSlotPos struct {
		styleID int
		slotIdx int
	}
	styleByID := make(map[int]ddragonRuneStyle, len(styles))
	runePos := make(map[int]runeSlotPos, 64)
	for _, style := range styles {
		styleByID[style.ID] = style
		for slotIdx, slot := range style.Slots {
			for _, perk := range slot.Runes {
				if perk.ID > 0 {
					runePos[perk.ID] = runeSlotPos{styleID: style.ID, slotIdx: slotIdx}
				}
			}
		}
	}
	shardRowSets := []map[int]bool{
		{5005: true, 5008: true, 5007: true},
		{5008: true, 5010: true, 5001: true},
		{5011: true, 5013: true, 5001: true},
	}
	type parsedQQ101RuneRecord struct {
		rank int
		sig  string
		page championRunePage
	}
	candidates := make([]parsedQQ101RuneRecord, 0, len(records))
	for _, record := range records {
		fields := strings.Split(record, "_")
		if len(fields) != 7 {
			continue
		}
		rank, rankErr := strconv.Atoi(strings.TrimSpace(fields[0]))
		keystoneID, keystoneErr := strconv.Atoi(strings.TrimSpace(fields[1]))
		expectedSubStyleID, subCodeOK := qq101RuneSubStyleID[strings.ToLower(strings.TrimSpace(fields[2]))]
		pickRate, pickOK := parseQQ101Percent(fields[4])
		winRate, winOK := parseQQ101Percent(fields[5])
		games, gamesErr := strconv.Atoi(strings.TrimSpace(fields[6]))
		if rankErr != nil || rank <= 0 || keystoneErr != nil || keystoneID <= 0 || !subCodeOK || !pickOK || !winOK || gamesErr != nil || games < 0 {
			continue
		}
		rawIDs := strings.Split(strings.TrimSpace(fields[3]), ",")
		if len(rawIDs) != 9 {
			continue
		}
		ids := make([]int, 9)
		idsValid := true
		for i, rawID := range rawIDs {
			val, convErr := strconv.Atoi(strings.TrimSpace(rawID))
			if convErr != nil || val <= 0 {
				idsValid = false
				break
			}
			ids[i] = val
		}
		if !idsValid || ids[0] != keystoneID {
			continue
		}
		// 校验前 6 个主副系符文：必须全部已知、无同槽冲突、且恰好 2 个符文系。
		perStyleSlots := make(map[int]map[int]int, 2)
		conflictOrUnknown := false
		for _, id := range ids[:6] {
			pos, ok := runePos[id]
			if !ok {
				conflictOrUnknown = true
				break
			}
			slots := perStyleSlots[pos.styleID]
			if slots == nil {
				slots = make(map[int]int, 4)
				perStyleSlots[pos.styleID] = slots
			}
			// 同槽冲突（同系同槽出现多个或重复符文）直接拒绝该条记录。
			if _, exists := slots[pos.slotIdx]; exists {
				conflictOrUnknown = true
				break
			}
			slots[pos.slotIdx] = id
		}
		if conflictOrUnknown || len(perStyleSlots) != 2 {
			continue
		}
		// 主系校验：前 4 个均属主系，首枚必为 slot 0 基石，覆盖 0/1/2/3 全部 4 槽。
		keystonePos := runePos[ids[0]]
		if keystonePos.slotIdx != 0 {
			continue
		}
		primaryStyleID := keystonePos.styleID
		primarySlots := perStyleSlots[primaryStyleID]
		if len(primarySlots) != 4 || primarySlots[0] != keystoneID || primarySlots[1] == 0 || primarySlots[2] == 0 || primarySlots[3] == 0 {
			continue
		}
		primaryOrderValid := true
		for _, id := range ids[:4] {
			if runePos[id].styleID != primaryStyleID {
				primaryOrderValid = false
				break
			}
		}
		if !primaryOrderValid {
			continue
		}
		// 副系校验：必须与 subStyleCode 一致、不同于主系、不含基石（slot 0 为空）、恰好 2 个不同非基石槽位。
		if expectedSubStyleID == primaryStyleID {
			continue
		}
		subSlots := perStyleSlots[expectedSubStyleID]
		if len(subSlots) != 2 || subSlots[0] != 0 {
			continue
		}
		subOrderValid := true
		for _, id := range ids[4:6] {
			pos := runePos[id]
			if pos.styleID != expectedSubStyleID || pos.slotIdx <= 0 {
				subOrderValid = false
				break
			}
		}
		if !subOrderValid {
			continue
		}
		// 属性碎片校验：必须 3 行完整逐一匹配，缺任意一枚直接拒绝。
		statMods := ids[6:9]
		if !shardRowSets[0][statMods[0]] || !shardRowSets[1][statMods[1]] || !shardRowSets[2][statMods[2]] {
			continue
		}
		primaryStyle, hasPrimary := styleByID[primaryStyleID]
		secondaryStyle, hasSecondary := styleByID[expectedSubStyleID]
		if !hasPrimary || !hasSecondary {
			continue
		}
		selected := make(map[int]bool, 9)
		sigParts := make([]string, 0, 11)
		sigParts = append(sigParts, strconv.Itoa(primaryStyleID), strconv.Itoa(expectedSubStyleID))
		for idx := 0; idx < 4; idx++ {
			id := primarySlots[idx]
			selected[id] = true
			sigParts = append(sigParts, strconv.Itoa(id))
		}
		for idx := 1; idx < len(secondaryStyle.Slots); idx++ {
			if id := subSlots[idx]; id > 0 {
				selected[id] = true
				sigParts = append(sigParts, strconv.Itoa(id))
			}
		}
		for _, id := range statMods {
			selected[id] = true
			sigParts = append(sigParts, strconv.Itoa(id))
		}
		page := championRunePage{
			PrimaryStyle: runeStyleAsset(primaryStyle),
			SubStyle:     runeStyleAsset(secondaryStyle),
			PickRate:     pickRate,
			WinRate:      winRate,
			Games:        games,
		}
		page.PrimarySlots = runeStyleSlots(primaryStyle, selected, &page.Selected)
		if subSlotRows := runeStyleSlots(secondaryStyle, selected, &page.Selected); len(subSlotRows) > 1 {
			page.SubSlots = subSlotRows[1:]
		} else {
			page.SubSlots = subSlotRows
		}
		page.ShardSlots = runeShardSlots(statMods, &page.Selected)
		if len(page.Selected) != 9 {
			continue
		}
		candidates = append(candidates, parsedQQ101RuneRecord{
			rank: rank,
			sig:  strings.Join(sigParts, "-"),
			page: page,
		})
	}
	if len(candidates) == 0 {
		return nil
	}
	// 上游 rune_top_details 按字符串字典序排列（10, 11, 12, 1, 2...），须按数值 rank 升序还原真实排名。
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].rank != candidates[j].rank {
			return candidates[i].rank < candidates[j].rank
		}
		if candidates[i].page.PickRate != candidates[j].page.PickRate {
			return candidates[i].page.PickRate > candidates[j].page.PickRate
		}
		return candidates[i].page.Games > candidates[j].page.Games
	})
	pages := make([]championRunePage, 0, 2)
	seenSignature := make(map[string]bool, 2)
	for _, cand := range candidates {
		if seenSignature[cand.sig] {
			continue
		}
		seenSignature[cand.sig] = true
		pages = append(pages, cand.page)
		if len(pages) == 2 {
			break
		}
	}
	return pages
}

func (p *championProvider) loadQQ101RunePages(ctx context.Context, championID int, tier, position string) ([]championRunePage, string, error) {
	patch, err := p.loadQQ101LatestPatch(ctx)
	if err != nil {
		return nil, "", err
	}
	query, err := qq101RiftQuery(patch, tier, position, championID)
	if err != nil {
		return nil, patch, err
	}
	data, err := p.fetchQQ101(ctx, qq101RiftPath+"_runeinfo", query)
	if err != nil {
		return nil, patch, err
	}
	p.mu.Lock()
	ddPatch := p.patch
	p.mu.Unlock()
	if ddPatch == "" {
		return nil, patch, errors.New("Data Dragon patch unavailable for QQ101 rune validation")
	}
	refData, refErr := p.fetch(ctx, dataDragonHost, "/cdn/"+ddPatch+"/data/zh_CN/runesReforged.json", nil, championJSONMax, "application/json")
	if refErr != nil {
		return nil, patch, refErr
	}
	var styles []ddragonRuneStyle
	if json.Unmarshal(refData, &styles) != nil {
		return nil, patch, errors.New("Data Dragon runesReforged parse failed")
	}
	pages := parseQQ101RunePages(data, styles)
	if len(pages) == 0 {
		return nil, patch, errors.New("QQ101 rune response had no verifiable rune pages")
	}
	return pages, patch, nil
}

func (p *championProvider) startQQ101Probe(ctx context.Context, champion string, championID int, tier, position string) {
	// R60 cleanup marker: _runeinfo and _skill probes below remain diagnostic-only
	// (their probe counts never enter the UI model); live soft-timeout fallback consumes
	// structured 18029/18119 payloads separately via loadQQ101SpellRows / loadQQ101RunePages
	// and is superseded once OP.GG settles via supplement=1.
	if p.diag == nil || !p.featureGates.enabled(featureGateQQ101) || championID <= 0 {
		return
	}
	baseKey := fmt.Sprintf("%d|%s|%s", championID, strings.ToLower(strings.TrimSpace(tier)), qq101PositionName(position))
	p.qq101ProbeMu.Lock()
	if p.qq101ProbeRunning == nil {
		p.qq101ProbeRunning = make(map[string]bool)
		p.qq101ProbeAt = make(map[string]time.Time)
	}
	if p.qq101ProbeRunning[baseKey] {
		p.qq101ProbeMu.Unlock()
		return
	}
	p.qq101ProbeRunning[baseKey] = true
	p.qq101ProbeMu.Unlock()
	go func() {
		defer recoverPanic("qq101.startQQ101Probe.1")

		started := time.Now()
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 36*time.Second)
		defer cancel()
		patch, patchErr := p.loadQQ101LatestPatch(probeCtx)
		key := baseKey + "|" + patch
		p.qq101ProbeMu.Lock()
		if patchErr == nil && time.Since(p.qq101ProbeAt[key]) < qq101ProbeCooldown {
			delete(p.qq101ProbeRunning, baseKey)
			p.qq101ProbeMu.Unlock()
			return
		}
		p.qq101ProbeMu.Unlock()
		event := p.qq101ProbeWithPatch(probeCtx, champion, championID, tier, position, patch, patchErr, started)
		if event != nil {
			p.diag(event)
		}
		p.qq101ProbeMu.Lock()
		delete(p.qq101ProbeRunning, baseKey)
		p.qq101ProbeAt[key] = time.Now()
		p.qq101ProbeMu.Unlock()
	}()
}

func (p *championProvider) qq101ProbeWithPatch(ctx context.Context, champion string, championID int, tier, position, patch string, err error, started time.Time) map[string]any {
	if err != nil {
		if isCancellation(err) {
			return nil
		}
		return map[string]any{"event": "qq101_probe", "champion": champion, "tier": tier, "patch": "", "ok": false, "ms": time.Since(started).Milliseconds(), "bytes": 0, "errorKind": championProviderErrorKind(err)}
	}
	query, err := qq101RiftQuery(patch, tier, position, championID)
	if err != nil {
		return map[string]any{"event": "qq101_probe", "champion": champion, "tier": tier, "patch": patch, "ok": false, "ms": time.Since(started).Milliseconds(), "bytes": 0, "errorKind": championProviderErrorKind(err)}
	}
	type request struct {
		name  string
		path  string
		parse func([]byte) (int, error)
	}
	requests := []request{
		{name: "build", path: qq101RiftPath + "_build", parse: func(data []byte) (int, error) {
			fourth, fifth, sixth, err := parseQQ101BuildCounts(data)
			return fourth + fifth + sixth, err
		}},
		{name: "runes", path: qq101RiftPath + "_runeinfo", parse: parseQQ101RuneCount},
		{name: "spells", path: qq101RiftPath + "_skill", parse: parseQQ101SpellCount},
	}
	parts := make([]qq101ProbePart, len(requests))
	var fourthN, fifthN, sixthN int
	var wait sync.WaitGroup
	for index := range requests {
		wait.Add(1)
		go func(index int) {
			defer recoverPanic("qq101.qq101ProbeWithPatch.1")

			defer wait.Done()
			item := requests[index]
			data, loadErr := p.fetchQQ101(ctx, item.path, query)
			part := qq101ProbePart{Name: item.name, Bytes: len(data)}
			if loadErr == nil {
				part.Count, loadErr = item.parse(data)
			}
			if loadErr != nil {
				part.Outcome = "failed"
				part.ErrorKind = championProviderErrorKind(loadErr)
			} else {
				part.Outcome = "success"
			}
			if item.name == "build" && loadErr == nil {
				fourthN, fifthN, sixthN, _ = parseQQ101BuildCounts(data)
			}
			parts[index] = part
		}(index)
	}
	wait.Wait()
	ok, totalBytes := true, 0
	for _, part := range parts {
		totalBytes += part.Bytes
		ok = ok && part.Outcome == "success"
	}
	return map[string]any{
		"event": "qq101_probe", "champion": champion, "tier": tier, "patch": patch, "ok": ok,
		"forth_n": fourthN, "fifth_n": fifthN, "sixth_n": sixthN,
		"rune_pages_n": parts[1].Count, "spells_n": parts[2].Count,
		"ms": time.Since(started).Milliseconds(), "bytes": totalBytes, "attempts": parts,
	}
}
