package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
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
		Fourth  string `json:"forth_details"`
		Fifth   string `json:"fifth_details"`
		Sixth   string `json:"sixth_details"`
		Core    string `json:"core_details"`
		Boots   string `json:"shoe_details"`
		Starter string `json:"out_details"`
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
	boots := parseQQ101ItemMetricSection(body.Boots)
	starter := parseQQ101ItemMetricSection(body.Starter)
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

// parseQQ101SpellRows 解析 QQ101 18029 召唤师技能组合（spell1_spell2_pickRate_winRate），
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
	rows := make([]championMetricRow, 0, 3)
	for _, record := range splitQQ101Records(body.Details) {
		fields := strings.Split(record, "_")
		if len(fields) != 4 {
			continue
		}
		spell1, err1 := strconv.Atoi(strings.TrimSpace(fields[0]))
		spell2, err2 := strconv.Atoi(strings.TrimSpace(fields[1]))
		pickRate, pickOK := parseQQ101Percent(fields[2])
		winRate, winOK := parseQQ101Percent(fields[3])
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
		if len(rows) == 3 {
			break
		}
	}
	if len(rows) == 0 {
		return nil, errors.New("QQ101 spell response is empty")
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

// parseQQ101RunePages 严格对照 Data Dragon 符文树槽位验证 QQ101 18119 符文记录：
// 仅当记录完整且无歧义地匹配 1 个主系（4 个不同行）+ 1 个副系（2 个不同非基石行）时才产出，
// 任何格式漂移或不完整记录一律跳过，避免推测性拼凑错误符文。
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
		Top     string `json:"top_details"`
		Runes   string `json:"rune_details"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return nil
	}
	var records []string
	for _, value := range []string{body.RuneTop, body.Top, body.Runes} {
		if records = splitQQ101Records(value); len(records) > 0 {
			break
		}
	}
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
	pages := make([]championRunePage, 0, 2)
	seenSignature := make(map[string]bool, 2)
	for _, record := range records {
		tokens := strings.FieldsFunc(record, func(r rune) bool {
			return r == '_' || r == ',' || r == '|' || r == ';' || r == ':' || r == ' ' || r == '\t' || r == '"' || r == '[' || r == ']' || r == '{' || r == '}'
		})
		perStyleSlots := make(map[int]map[int]int)
		var styleOrder []int
		var rawShards []int
		var rates []float64
		for _, tok := range tokens {
			if id, convErr := strconv.Atoi(tok); convErr == nil {
				if pos, ok := runePos[id]; ok {
					slots := perStyleSlots[pos.styleID]
					if slots == nil {
						slots = make(map[int]int)
						perStyleSlots[pos.styleID] = slots
						styleOrder = append(styleOrder, pos.styleID)
					}
					if _, exists := slots[pos.slotIdx]; !exists {
						slots[pos.slotIdx] = id
					}
					continue
				}
				if id == 5001 || id == 5005 || id == 5007 || id == 5008 || id == 5010 || id == 5011 || id == 5013 {
					if len(rawShards) < 3 {
						rawShards = append(rawShards, id)
					}
					continue
				}
			}
			if strings.Contains(tok, ".") {
				if val, ok := parseQQ101Percent(tok); ok {
					rates = append(rates, val)
				}
			}
		}
		primaryStyleID, subStyleID := 0, 0
		for _, styleID := range styleOrder {
			slots := perStyleSlots[styleID]
			if primaryStyleID == 0 && len(slots) == 4 && slots[0] > 0 && slots[1] > 0 && slots[2] > 0 && slots[3] > 0 {
				primaryStyleID = styleID
				continue
			}
		}
		if primaryStyleID == 0 {
			continue
		}
		for _, styleID := range styleOrder {
			if styleID == primaryStyleID {
				continue
			}
			slots := perStyleSlots[styleID]
			nonKeystone := 0
			for idx := range slots {
				if idx > 0 {
					nonKeystone++
				}
			}
			if nonKeystone == 2 {
				subStyleID = styleID
				break
			}
		}
		if subStyleID == 0 {
			continue
		}
		primaryStyle := styleByID[primaryStyleID]
		secondaryStyle := styleByID[subStyleID]
		selected := make(map[int]bool, 9)
		var sigParts []string
		sigParts = append(sigParts, strconv.Itoa(primaryStyleID), strconv.Itoa(subStyleID))
		for idx := 0; idx < 4; idx++ {
			id := perStyleSlots[primaryStyleID][idx]
			selected[id] = true
			sigParts = append(sigParts, strconv.Itoa(id))
		}
		for idx := 1; idx < len(secondaryStyle.Slots); idx++ {
			if id := perStyleSlots[subStyleID][idx]; id > 0 {
				selected[id] = true
				sigParts = append(sigParts, strconv.Itoa(id))
			}
		}
		var statMods []int
		if len(rawShards) == 3 && shardRowSets[0][rawShards[0]] && shardRowSets[1][rawShards[1]] && shardRowSets[2][rawShards[2]] {
			statMods = rawShards
			for _, id := range statMods {
				selected[id] = true
				sigParts = append(sigParts, strconv.Itoa(id))
			}
		}
		sig := strings.Join(sigParts, "-")
		if seenSignature[sig] {
			continue
		}
		seenSignature[sig] = true
		var pickRate, winRate float64
		if len(rates) >= 2 {
			pickRate, winRate = rates[len(rates)-2], rates[len(rates)-1]
		}
		page := championRunePage{
			PrimaryStyle: runeStyleAsset(primaryStyle),
			SubStyle:     runeStyleAsset(secondaryStyle),
			PickRate:     pickRate,
			WinRate:      winRate,
		}
		page.PrimarySlots = runeStyleSlots(primaryStyle, selected, &page.Selected)
		if subSlots := runeStyleSlots(secondaryStyle, selected, &page.Selected); len(subSlots) > 1 {
			page.SubSlots = subSlots[1:]
		} else {
			page.SubSlots = subSlots
		}
		page.ShardSlots = runeShardSlots(statMods, &page.Selected)
		if len(page.Selected) >= 6 {
			pages = append(pages, page)
			if len(pages) == 2 {
				break
			}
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
	// R60 cleanup marker: _runeinfo and _skill below are diagnostic-only probes;
	// their row counts never enter the UI model.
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
