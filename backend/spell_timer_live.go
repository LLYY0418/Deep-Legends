package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"net/http"
	"net/url"
	"strings"
)

const (
	spellTimerLiveGameStatsURL        = "https://127.0.0.1:2999/liveclientdata/gamestats"
	spellTimerLiveActivePlayerNameURL = "https://127.0.0.1:2999/liveclientdata/activeplayername"
	spellTimerLiveEventDataURL        = "https://127.0.0.1:2999/liveclientdata/eventdata"
	spellTimerCosmicInsightPerkID     = 8347
)

// spellTimerGameStats 为 /liveclientdata/gamestats 返回的对局时间与模式信息。
type spellTimerGameStats struct {
	GameMode  string  `json:"gameMode"`
	GameTime  float64 `json:"gameTime"`
	MapName   string  `json:"mapName"`
	MapNumber int     `json:"mapNumber"`
}

// spellTimerLivePlayer 为 /liveclientdata/playerlist 解析后的精简玩家信息。
type spellTimerLivePlayer struct {
	RiotID          string
	RiotIDGameName  string
	RiotIDTagLine   string
	SummonerName    string
	Team            string
	RawChampionName string
	ChampionKey     string
	ChampionName    string
	Level           int
	Position        string
	Items           []int
	Keystone        int
	PrimaryRuneTree int
	SecondaryTree   int
	RawSpells       [2]string
	Spells          [2]string
}

type spellTimerLiveClient interface {
	FetchGameStats(ctx context.Context) (spellTimerGameStats, error)
	FetchPlayerList(ctx context.Context) ([]spellTimerLivePlayer, error)
	FetchActivePlayerName(ctx context.Context) (string, error)
}

// spellTimerEventDataClient 为可选的 /liveclientdata/eventdata 读取接口（仅在按下 Tab 时读一次，不定时轮询）。
type spellTimerEventDataClient interface {
	FetchEventData(ctx context.Context) ([]spellTimerLiveEvent, error)
}

type defaultSpellTimerLiveClient struct {
	app *app
}

func (c *defaultSpellTimerLiveClient) FetchGameStats(ctx context.Context) (spellTimerGameStats, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spellTimerLiveGameStatsURL, nil)
	if err != nil {
		return spellTimerGameStats{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := liveClientDataHTTPClient.Do(req)
	if err != nil {
		return spellTimerGameStats{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return spellTimerGameStats{}, fmt.Errorf("live client gamestats returned HTTP %d", resp.StatusCode)
	}
	data, err := readLimited(resp.Body, 512*1024)
	if err != nil {
		return spellTimerGameStats{}, err
	}
	var out spellTimerGameStats
	if err := json.Unmarshal(data, &out); err != nil {
		return spellTimerGameStats{}, err
	}
	return out, nil
}

func (c *defaultSpellTimerLiveClient) FetchPlayerList(ctx context.Context) ([]spellTimerLivePlayer, error) {
	var data []byte
	var err error
	if c.app != nil {
		data, _, err = c.app.loadLiveClientPlayerList(ctx)
	} else {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, liveClientPlayerListURL, nil)
		if reqErr != nil {
			return nil, reqErr
		}
		req.Header.Set("Accept", "application/json")
		resp, doErr := liveClientDataHTTPClient.Do(req)
		if doErr != nil {
			return nil, doErr
		}
		defer resp.Body.Close()
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			return nil, fmt.Errorf("live client playerlist returned HTTP %d", resp.StatusCode)
		}
		data, err = readLimited(resp.Body, 4*1024*1024)
	}
	if err != nil {
		return nil, err
	}
	return parseSpellTimerPlayerList(data)
}

func (c *defaultSpellTimerLiveClient) FetchActivePlayerName(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spellTimerLiveActivePlayerNameURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := liveClientDataHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("live client activeplayername returned HTTP %d", resp.StatusCode)
	}
	data, err := readLimited(resp.Body, 64*1024)
	if err != nil {
		return "", err
	}
	trimmed := bytes.TrimSpace(data)
	var name string
	if json.Unmarshal(trimmed, &name) == nil {
		return strings.TrimSpace(name), nil
	}
	return strings.Trim(string(trimmed), `"`), nil
}

func (c *defaultSpellTimerLiveClient) FetchEventData(ctx context.Context) ([]spellTimerLiveEvent, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spellTimerLiveEventDataURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := liveClientDataHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("live client eventdata returned HTTP %d", resp.StatusCode)
	}
	data, err := readLimited(resp.Body, 4*1024*1024)
	if err != nil {
		return nil, err
	}
	return parseSpellTimerEventData(data)
}

// parseSpellTimerPlayerList 解析 /liveclientdata/playerlist JSON。
func parseSpellTimerPlayerList(raw []byte) ([]spellTimerLivePlayer, error) {
	var entries []struct {
		RiotID          string `json:"riotId"`
		RiotIDGameName  string `json:"riotIdGameName"`
		RiotIDTagLine   string `json:"riotIdTagLine"`
		SummonerName    string `json:"summonerName"`
		Team            string `json:"team"`
		ChampionName    string `json:"championName"`
		RawChampionName string `json:"rawChampionName"`
		Level           int    `json:"level"`
		Position        string `json:"position"`
		Items           []struct {
			ItemID int `json:"itemID"`
		} `json:"items"`
		Runes struct {
			Keystone struct {
				ID int `json:"id"`
			} `json:"keystone"`
			PrimaryRuneTree struct {
				ID int `json:"id"`
			} `json:"primaryRuneTree"`
			SecondaryRuneTree struct {
				ID int `json:"id"`
			} `json:"secondaryRuneTree"`
		} `json:"runes"`
		SummonerSpells struct {
			One struct {
				RawDisplayName string `json:"rawDisplayName"`
				DisplayName    string `json:"displayName"`
			} `json:"summonerSpellOne"`
			Two struct {
				RawDisplayName string `json:"rawDisplayName"`
				DisplayName    string `json:"displayName"`
			} `json:"summonerSpellTwo"`
		} `json:"summonerSpells"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	out := make([]spellTimerLivePlayer, 0, len(entries))
	for _, entry := range entries {
		items := make([]int, 0, len(entry.Items))
		for _, item := range entry.Items {
			if item.ItemID > 0 {
				items = append(items, item.ItemID)
			}
		}
		rawS1 := strings.TrimSpace(entry.SummonerSpells.One.RawDisplayName)
		if rawS1 == "" {
			rawS1 = strings.TrimSpace(entry.SummonerSpells.One.DisplayName)
		}
		rawS2 := strings.TrimSpace(entry.SummonerSpells.Two.RawDisplayName)
		if rawS2 == "" {
			rawS2 = strings.TrimSpace(entry.SummonerSpells.Two.DisplayName)
		}
		s1, _ := canonicalSpellTimerKey(rawS1)
		s2, _ := canonicalSpellTimerKey(rawS2)
		champKey := extractSpellTimerChampionKey(entry.RawChampionName)
		if champKey == "" {
			champKey = strings.TrimSpace(entry.ChampionName)
		}
		out = append(out, spellTimerLivePlayer{
			RiotID:          strings.TrimSpace(entry.RiotID),
			RiotIDGameName:  strings.TrimSpace(entry.RiotIDGameName),
			RiotIDTagLine:   strings.TrimSpace(entry.RiotIDTagLine),
			SummonerName:    strings.TrimSpace(entry.SummonerName),
			Team:            strings.ToUpper(strings.TrimSpace(entry.Team)),
			RawChampionName: strings.TrimSpace(entry.RawChampionName),
			ChampionKey:     champKey,
			ChampionName:    strings.TrimSpace(entry.ChampionName),
			Level:           entry.Level,
			Position:        strings.ToUpper(strings.TrimSpace(entry.Position)),
			Items:           items,
			Keystone:        entry.Runes.Keystone.ID,
			PrimaryRuneTree: entry.Runes.PrimaryRuneTree.ID,
			SecondaryTree:   entry.Runes.SecondaryRuneTree.ID,
			RawSpells:       [2]string{rawS1, rawS2},
			Spells:          [2]string{s1, s2},
		})
	}
	return out, nil
}

// extractSpellTimerChampionKey 从 rawChampionName（如 game_character_displayname_MonkeyKing）提取英雄键。
func extractSpellTimerChampionKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{
		"game_character_displayname_",
		"game_character_name_",
		"character_displayname_",
		"character_name_",
	} {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimSpace(s[len(prefix):])
		}
	}
	if idx := strings.Index(lower, "_displayname_"); idx >= 0 {
		if rest := strings.TrimSpace(s[idx+len("_displayname_"):]); rest != "" {
			return rest
		}
	}
	return s
}

// lookupBundledChampionIDByName 在内置 173 英雄中文名映射中按名称/称号查找英雄 ID（不依赖外部目录热身）。
func lookupBundledChampionIDByName(championName string) int64 {
	want := strings.TrimSpace(championName)
	if want == "" {
		return 0
	}
	state := readBundledChampionNames()
	for id, name := range state.names {
		if strings.EqualFold(strings.TrimSpace(name), want) {
			return id
		}
	}
	return 0
}

// spellTimerChampionIDResolution 记录单个敌人的英雄 ID 解析结果与命中步骤。
type spellTimerChampionIDResolution struct {
	ID   int64
	Step string
}

// resolveSpellTimerEnemyChampionIDs 按固定顺序为全体敌人解析唯一英雄 ID：
// a. LCU session 的英雄 ID 对应的英雄键
// b. rawChampionName 提取的键
// c. championName 与 NameZH、TitleZH、NameEN（及内置中文名表）比对
// d. 仅剩一个敌人未对上且 session 敌方列表仅剩一个未用 ID 时，用该剩余 ID 补齐
// 一个 ID 绝不分配给两个敌人。
func resolveSpellTimerEnemyChampionIDs(
	enemies []spellTimerLivePlayer,
	meta spellTimerSessionMeta,
	lookupByKey func(string) int64,
	lookupByName func(string) int64,
) []spellTimerChampionIDResolution {
	out := make([]spellTimerChampionIDResolution, len(enemies))
	used := make(map[int64]bool, len(enemies))

	claim := func(i int, id int64, step string) bool {
		if id <= 0 || used[id] {
			return false
		}
		used[id] = true
		out[i] = spellTimerChampionIDResolution{ID: id, Step: step}
		return true
	}

	for i, p := range enemies {
		// a. LCU session 的英雄 ID 对应的英雄键
		if key := strings.ToLower(strings.TrimSpace(p.ChampionKey)); key != "" {
			if claim(i, meta.EnemyChampionIDs[key], "session_key") {
				continue
			}
		}
		if rawKey := strings.ToLower(extractSpellTimerChampionKey(p.RawChampionName)); rawKey != "" {
			if claim(i, meta.EnemyChampionIDs[rawKey], "session_key") {
				continue
			}
		}

		// b. rawChampionName 提取的键
		rawKey := extractSpellTimerChampionKey(p.RawChampionName)
		if rawKey == "" {
			rawKey = strings.TrimSpace(p.ChampionKey)
		}
		if rawKey != "" && lookupByKey != nil {
			if claim(i, lookupByKey(rawKey), "raw_key") {
				continue
			}
		}

		// c. championName 与 NameZH、TitleZH、NameEN 比对（championMeta 未加载时回退内置表）
		if name := strings.TrimSpace(p.ChampionName); name != "" {
			var id int64
			if lookupByName != nil {
				id = lookupByName(name)
			}
			if id <= 0 {
				id = lookupBundledChampionIDByName(name)
			}
			if claim(i, id, "champion_name") {
				continue
			}
		}
	}

	// d. 只剩一个敌人没对上时，用 session 里剩下的那个敌方英雄 ID
	var unresolved []int
	for i := range out {
		if out[i].ID <= 0 {
			unresolved = append(unresolved, i)
		}
	}
	if len(unresolved) == 1 {
		var remaining []int64
		seenRem := make(map[int64]bool)
		for _, ref := range meta.EnemyRosterMeta {
			if ref.ChampionID > 0 && !used[ref.ChampionID] && !seenRem[ref.ChampionID] {
				seenRem[ref.ChampionID] = true
				remaining = append(remaining, ref.ChampionID)
			}
		}
		if len(remaining) == 1 {
			claim(unresolved[0], remaining[0], "session_remaining")
		}
	}

	return out
}

// truncateSpellTimerDiagString 截断诊断字符串至最大 rune 长度，避免日志过长。
func truncateSpellTimerDiagString(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || len(s) == 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// extractSpellTimerSpellAssetKey 从 rawDisplayName 中提取用于查找技能图标的标准键（含惩戒等未计时技能）。
func extractSpellTimerSpellAssetKey(raw string) string {
	if key, ok := canonicalSpellTimerKey(raw); ok {
		return key
	}
	for _, k := range []string{"SummonerSmite", "SummonerTeleport", "SummonerFlash", "SummonerDot", "SummonerBarrier", "SummonerExhaust", "SummonerHeal", "SummonerHaste", "SummonerBoost"} {
		if strings.Contains(raw, k) {
			return k
		}
	}
	return ""
}

// selectSpellTimerEnemies 根据当前玩家身份（优先 LCU riotId，其次 activeplayername）筛选出 1~5 名敌方玩家。
func selectSpellTimerEnemies(players []spellTimerLivePlayer, selfIdentityCandidates []string, activePlayerName string) (selfTeam string, enemies []spellTimerLivePlayer) {
	if len(players) == 0 {
		return "", nil
	}
	matchByCandidates := func(cands []string) string {
		want := make(map[string]bool)
		for _, c := range cands {
			for _, k := range normalizeLiveClientPlayerName(c) {
				want[k] = true
			}
		}
		if len(want) == 0 {
			return ""
		}
		for _, p := range players {
			keys := spellTimerPlayerIdentityKeys(p)
			for _, k := range keys {
				if want[k] {
					return p.Team
				}
			}
		}
		return ""
	}

	selfTeam = matchByCandidates(selfIdentityCandidates)
	if selfTeam == "" && strings.TrimSpace(activePlayerName) != "" {
		selfTeam = matchByCandidates([]string{activePlayerName})
	}
	if selfTeam == "" {
		return "", nil
	}
	for _, p := range players {
		if p.Team == "" || p.Team == selfTeam {
			continue
		}
		enemies = append(enemies, p)
		if len(enemies) == 5 {
			break
		}
	}
	return selfTeam, enemies
}

func spellTimerPlayerIdentityKeys(p spellTimerLivePlayer) []string {
	var out []string
	add := func(v string) {
		out = append(out, normalizeLiveClientPlayerName(v)...)
	}
	add(p.RiotID)
	add(p.SummonerName)
	if p.RiotIDGameName != "" {
		add(p.RiotIDGameName)
		if p.RiotIDTagLine != "" {
			add(p.RiotIDGameName + "#" + p.RiotIDTagLine)
		}
	}
	return out
}

// toSpellTimerTrackedEnemy 将 liveclient 玩家信息转换为 tracker 需要的敌方结构。
func toSpellTimerTrackedEnemy(id int, p spellTimerLivePlayer) spellTimerTrackedEnemy {
	return spellTimerTrackedEnemy{
		ID:        id,
		Champion:  p.ChampionKey,
		Level:     p.Level,
		Items:     append([]int(nil), p.Items...),
		Cosmic:    spellTimerCosmicUnknown,
		Keystone:  p.Keystone,
		Unsealed:  p.Keystone == spellTimerSpellbook,
		Spells:    p.Spells,
		Position:  p.Position,
		RuneTrees: [2]int{p.PrimaryRuneTree, p.SecondaryTree},
	}
}

// buildSpellTimerFaceTemplate 从英雄头像原始字节生成 24x24 遮罩归一化向量（四周各裁 5%）。
func buildSpellTimerFaceTemplate(pngBytes []byte) ([]float32, error) {
	img, _, err := image.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return nil, err
	}
	v := NewMayhemPixelViewFromImage(img, image.Point{})
	b := v.Bounds
	dx := int(math.Round(float64(b.Dx()) * 0.05))
	dy := int(math.Round(float64(b.Dy()) * 0.05))
	crop := image.Rect(b.Min.X+dx, b.Min.Y+dy, b.Max.X-dx, b.Max.Y-dy).Intersect(b)
	if crop.Dx() < 4 || crop.Dy() < 4 {
		crop = b
	}
	return newSpellTimerFace(resizeSpellTimer(v, crop, spellTimerFaceN, spellTimerLuma)), nil
}

// decodeSpellTimerIconView 将图标 PNG/JPEG 字节解码为 MayhemPixelView。
func decodeSpellTimerIconView(imgBytes []byte) (*MayhemPixelView, error) {
	img, _, err := image.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		return nil, err
	}
	v := NewMayhemPixelViewFromImage(img, image.Point{})
	return &v, nil
}

// spellTimerSpectatorResult 为外服 spectator-v5 返回的敌方星界洞悉结果（按 championID 映射）。
type spellTimerSpectatorResult struct {
	ByChampionID map[int64]spellTimerCosmic
}

// fetchSpellTimerSpectatorPerks 外服开局后台请求一次 spectator-v5，按英雄+队伍取完整 perkIds，一并确认所有符文与属性碎片。
// 失败静默返回 nil，不重试。
func (a *app) fetchSpellTimerSpectatorPerks(ctx context.Context, region, selfPUUID string, selfTeamID int64) map[int64]spellTimerEnemyPerks {
	if a == nil || a.riot == nil || strings.TrimSpace(region) == "" || strings.TrimSpace(selfPUUID) == "" {
		return nil
	}
	provider := a.riot.forPlatform(region)
	if provider == nil {
		return nil
	}
	var payload struct {
		Participants []struct {
			TeamID     int64  `json:"teamId"`
			ChampionID int64  `json:"championId"`
			PUUID      string `json:"puuid"`
			Perks      struct {
				PerkIDs []int64 `json:"perkIds"`
			} `json:"perks"`
		} `json:"participants"`
	}
	path := "/lol/spectator/v5/active-games/by-summoner/" + url.PathEscape(strings.TrimSpace(selfPUUID))
	if err := provider.get(ctx, provider.platformHost(), path, nil, &payload); err != nil {
		return nil
	}
	if selfTeamID == 0 {
		for _, p := range payload.Participants {
			if strings.EqualFold(strings.TrimSpace(p.PUUID), strings.TrimSpace(selfPUUID)) && p.TeamID != 0 {
				selfTeamID = p.TeamID
				break
			}
		}
	}
	if selfTeamID == 0 {
		return nil
	}
	out := make(map[int64]spellTimerEnemyPerks, 5)
	for _, p := range payload.Participants {
		if p.TeamID == 0 || p.TeamID == selfTeamID || p.ChampionID <= 0 || len(p.Perks.PerkIDs) == 0 {
			continue
		}
		out[p.ChampionID] = spellTimerPerksFromIDs(p.Perks.PerkIDs, "spectator")
	}
	return out
}

// fetchSpellTimerSpectatorCosmic 兼容旧接口：基于同一次 spectator-v5 请求返回星界洞悉结论。
func (a *app) fetchSpellTimerSpectatorCosmic(ctx context.Context, region, selfPUUID string, selfTeamID int64) map[int64]spellTimerCosmic {
	perksByChamp := a.fetchSpellTimerSpectatorPerks(ctx, region, selfPUUID, selfTeamID)
	if len(perksByChamp) == 0 {
		return nil
	}
	out := make(map[int64]spellTimerCosmic, len(perksByChamp))
	for cid, p := range perksByChamp {
		out[cid] = p.Cosmic
	}
	return out
}

// lookupCachedSpellTimerCosmicFromMatches 纯只读检查近期战绩缓存（绝不触发网络请求）。
// 工单第 4 节规则：同英雄、主副系相同、至少 3 场且每场都带 8347 -> 按「有」算；其余全部返回未知。
func lookupCachedSpellTimerCosmicFromMatches(matches []gameplayMatch, championID, primaryStyleID, subStyleID int64) (spellTimerCosmic, string) {
	if championID <= 0 || primaryStyleID <= 0 || subStyleID <= 0 {
		return spellTimerCosmicUnknown, ""
	}
	matched := 0
	for _, m := range matches {
		for _, p := range m.Participants {
			if p.ChampionID != championID {
				continue
			}
			if p.PrimaryStyleID != primaryStyleID || p.SubStyleID != subStyleID {
				continue
			}
			has8347 := false
			for _, perk := range p.PerkIDs {
				if perk == spellTimerCosmicInsightPerkID {
					has8347 = true
					break
				}
			}
			if !has8347 {
				return spellTimerCosmicUnknown, ""
			}
			matched++
			break
		}
	}
	if matched >= 3 {
		return spellTimerCosmicYes, "history"
	}
	return spellTimerCosmicUnknown, ""
}

// lookupCachedSpellTimerPerks 只读查询内存中的 livePlayerMatchCache，一并确认所有符文与属性碎片，绝不发任何请求。
func (a *app) lookupCachedSpellTimerPerks(playerRefs []string, championID, primaryStyleID, subStyleID int64) spellTimerEnemyPerks {
	if a == nil || championID <= 0 || primaryStyleID <= 0 || subStyleID <= 0 || len(playerRefs) == 0 {
		return spellTimerEnemyPerks{}
	}
	wantRefs := make(map[string]bool, len(playerRefs))
	for _, ref := range playerRefs {
		if r := strings.TrimSpace(ref); r != "" {
			wantRefs[r] = true
		}
	}
	if len(wantRefs) == 0 {
		return spellTimerEnemyPerks{}
	}

	a.livePlayerMatchesMu.Lock()
	var matched []gameplayMatch
	for key, entry := range a.livePlayerMatchCache {
		if len(entry.Matches) == 0 {
			continue
		}
		parts := strings.Split(key, "\x00")
		hit := false
		for _, part := range parts {
			if wantRefs[part] {
				hit = true
				break
			}
		}
		if hit {
			matched = append(matched, entry.Matches...)
		}
	}
	a.livePlayerMatchesMu.Unlock()

	if len(matched) == 0 {
		return spellTimerEnemyPerks{}
	}
	return lookupCachedSpellTimerPerksFromMatches(matched, championID, primaryStyleID, subStyleID)
}

// lookupCachedSpellTimerCosmic 只读查询内存中的 livePlayerMatchCache，不发任何请求。
func (a *app) lookupCachedSpellTimerCosmic(playerRefs []string, championID, primaryStyleID, subStyleID int64) (spellTimerCosmic, string) {
	perks := a.lookupCachedSpellTimerPerks(playerRefs, championID, primaryStyleID, subStyleID)
	if perks.Cosmic == spellTimerCosmicYes {
		return spellTimerCosmicYes, perks.Source
	}
	return spellTimerCosmicUnknown, ""
}
