package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const esportsOPGGHost = "esports.op.gg"
const proOPGGPageSize = 100
const proOPGGMaxPages = 20

type proRuneLeague struct {
	ID, Name string
	Domestic bool
}

// Exact IDs from the public esports site's league metadata.
var proOPGGLeagues = []proRuneLeague{
	{"98", "LPL", true}, {"99", "LCK", true},
	{"141", "First Stand", false}, {"100", "MSI", false}, {"166", "EWC", false}, {"96", "Worlds", false},
}

const proOPGGTournamentFields = `tournament{id name serie{id year season}}`
const proOPGGBuildQuery = `query ListBuilds($leagueId:ID,$championId:ID,$page:Int,$limit:Int){builds(leagueId:$leagueId,championId:$championId,page:$page,limit:$limit){id championId position gameVersion items spells perk{primary{style selections}sub{style selections}stats{offense flex defense}}skillLevelUps{skillSlot levelUpType}player{id nickName}team{id acronym}opponentGamePlayer{championId player{nickName}team{acronym}}game{id length beginAt set winner{id}match{id homeTeam{acronym}awayTeam{acronym} ` + proOPGGTournamentFields + `}}}}`
const proOPGGSeriesQuery = `query ListBuilds($leagueId:ID,$page:Int,$limit:Int){builds(leagueId:$leagueId,page:$page,limit:$limit){game{id beginAt match{` + proOPGGTournamentFields + `}}}}`

type proOPGGTournament struct {
	ID, Name string
	Serie    struct {
		ID, Season string
		Year       int
	}
}

type proOPGGTeam struct{ ID, Acronym string }
type proOPGGPlayer struct{ ID, NickName string }
type proOPGGBuild struct {
	ID, ChampionID, Position, GameVersion string
	Items, Spells                         []int64
	Perk                                  *struct {
		Primary, Sub struct {
			Style      int64
			Selections []int64
		}
		Stats struct{ Offense, Flex, Defense int64 }
	}
	SkillLevelUps []struct {
		SkillSlot   int
		LevelUpType string
	}
	Player             proOPGGPlayer
	Team               proOPGGTeam
	OpponentGamePlayer *struct {
		ChampionID string
		Player     proOPGGPlayer
		Team       proOPGGTeam
	}
	Game struct {
		ID      string
		Length  int
		BeginAt time.Time
		Set     int
		Winner  *proOPGGTeam
		Match   struct {
			ID                 string
			HomeTeam, AwayTeam proOPGGTeam
			Tournament         proOPGGTournament
		}
	}
	League string // Set from the exact requested league, never a roster lookup.
}
type proOPGGCache struct {
	Revision          uint64
	ChampionID        int
	Segment           string
	SegmentLabel      string
	FellBackPrevious  bool
	ReadAt, Attempted time.Time
	Rows              []proOPGGBuild
	FailedLeagues     int
	OverallFailed     bool
}

// proOPGGBudgetCache 在独立内存中短暂保存命中翻页预算后的 30 秒冷却截止时间与部分截断兜底样本，不写入主缓存 p.opggBuilds 也不落盘。
type proOPGGBudgetCache struct {
	Segment          string
	SegmentLabel     string
	FellBackPrevious bool
	ReadAt           time.Time
	Rows             []proOPGGBuild
	Until            time.Time
}

// pruneOPGGBudgetCacheLocked 清理所有已过期的预算冷却与部分截断内存条目（调用方须持 p.mu）。
func (p *proRuneProvider) pruneOPGGBudgetCacheLocked(now time.Time) {
	for id, entry := range p.opggBudgetCache {
		if entry.Until.IsZero() || !now.Before(entry.Until) {
			delete(p.opggBudgetCache, id)
		}
	}
}

// setOPGGBudgetCacheLocked 记录英雄预算短冷却与部分截断兜底样本，并在超容量上限时淘汰最早过期条目（调用方须持 p.mu）。
func (p *proRuneProvider) setOPGGBudgetCacheLocked(championID int, entry proOPGGBudgetCache, now time.Time) {
	if p.opggBudgetCache == nil {
		p.opggBudgetCache = map[int]proOPGGBudgetCache{}
	}
	p.pruneOPGGBudgetCacheLocked(now)
	if _, exists := p.opggBudgetCache[championID]; !exists && len(p.opggBudgetCache) >= proOPGGBudgetCacheLimit {
		var oldestID int
		var oldestUntil time.Time
		first := true
		for id, item := range p.opggBudgetCache {
			if first || item.Until.Before(oldestUntil) {
				oldestID, oldestUntil, first = id, item.Until, false
			}
		}
		if !first {
			delete(p.opggBudgetCache, oldestID)
		}
	}
	p.opggBudgetCache[championID] = entry
}

func (p *proRuneProvider) fetchOPGGBuilds(ctx context.Context, championID int, league string, page, limit int) ([]proOPGGBuild, error) {
	if !p.provider.featureGates.enabled(featureGateOPGG) {
		return nil, errors.New("OP.GG source disabled")
	}
	select {
	case p.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-p.gate }()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	query := proOPGGSeriesQuery
	variables := map[string]any{"leagueId": league, "page": page, "limit": limit}
	if championID > 0 {
		query = proOPGGBuildQuery
		variables["championId"] = strconv.Itoa(championID)
	}
	body, _ := json.Marshal(map[string]any{"operationName": "ListBuilds", "query": query, "variables": variables})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+esportsOPGGHost+"/matches/graphql/__query__ListBuilds", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Apollo-Require-Preflight", "true")
	client := *p.provider.httpClient()
	client.Jar = nil
	client.Timeout = 8 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("esports redirect rejected") }
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OP.GG esports HTTP %d", res.StatusCode)
	}
	data, err := readLimited(res.Body, 2<<20)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data   *struct{ Builds []proOPGGBuild }
		Errors []json.RawMessage
	}
	if err = json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	if payload.Data == nil || payload.Data.Builds == nil || len(payload.Errors) > 0 || len(payload.Data.Builds) > limit {
		return nil, errors.New("invalid OP.GG builds response")
	}
	return payload.Data.Builds, nil
}

func (p *proRuneProvider) opggLeagueBuilds(ctx context.Context, championID int, scope proRuneScope, period proRunePeriod, now time.Time) ([]proOPGGBuild, bool, error) {
	rows := []proOPGGBuild{}
	seen := map[string]bool{}
	previous := now.Add(24 * time.Hour)
	started := p.nowTime()
	budget := p.opggWalkBudget()
	for page := 0; page < proOPGGMaxPages; page++ {
		pageCtx := ctx
		var cancel context.CancelFunc
		if budget > 0 {
			remaining := budget - p.nowTime().Sub(started)
			if remaining <= 0 {
				// 首屏第 0 页已拉完后触达翻页预算，立即停止并返回已拿到的最新对局，同时上报 budgetHit。
				if page > 0 {
					return rows, true, nil
				}
				return nil, false, context.DeadlineExceeded
			}
			pageCtx, cancel = context.WithTimeout(ctx, remaining)
		}
		batch, err := p.fetchOPGGBuilds(pageCtx, championID, scope.ID, page, proOPGGPageSize)
		// 必须在 cancel() 前记录 pageCtx 是否因总预算超时，以区分单页 HTTP 自身超时。
		budgetExceeded := cancel != nil && pageCtx.Err() == context.DeadlineExceeded
		if cancel != nil {
			cancel()
		}
		if err != nil {
			if page > 0 && budget > 0 && ctx.Err() == nil && (budgetExceeded || p.nowTime().Sub(started) >= budget) {
				return rows, true, nil
			}
			return nil, false, err
		}
		past := false
		for _, row := range batch {
			if row.Game.BeginAt.IsZero() || row.Game.BeginAt.After(previous) {
				return nil, false, errors.New("unordered OP.GG build dates")
			}
			previous = row.Game.BeginAt
			at, serie := row.Game.BeginAt, row.Game.Match.Tournament.Serie.ID
			if !proNumericID(serie) {
				return nil, false, errors.New("missing OP.GG serie")
			}
			if !period.After.IsZero() && !at.After(period.After) ||
				serie != scope.Serie && at.Before(scope.Last) {
				past = true
				continue
			}
			if past || serie != scope.Serie || at.After(now) || (!period.Before.IsZero() && !at.Before(period.Before)) ||
				row.ChampionID != strconv.Itoa(championID) || seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			row.League = scope.Name
			rows = append(rows, row)
		}
		if past || len(batch) < proOPGGPageSize {
			return rows, false, nil
		}
		if budget > 0 && p.nowTime().Sub(started) >= budget {
			return rows, true, nil
		}
	}
	return nil, false, errors.New("OP.GG builds pagination limit")
}

func (p *proRuneProvider) opggRecommend(ctx context.Context, championID int, position string, force bool) (proRuneResponse, error) {
	response, _, err := p.opggRecommendWithMeta(ctx, championID, position, force)
	return response, err
}

func (p *proRuneProvider) opggRecommendWithMeta(ctx context.Context, championID int, position string, force bool) (proRuneResponse, proRunesResolvedMeta, error) {
	response := proRuneResponse{Pros: []gameplayRecommendationRune{}}
	var resolved proRunesResolvedMeta
	meta, err := p.provider.championMetadataByID(ctx, championID)
	if err != nil {
		return response, resolved, err
	}
	now := p.nowTime()
	state, err := p.opggSegmentState(ctx, now)
	if err != nil {
		response.Reason, response.Stale = proRuneErrorReason(err), true
		return response, resolved, err
	}
	current := proCurrentPeriod(state.Heads)
	resolved.periodKey = current.key()
	resolved.segment = current.segmentLabel()
	if len(current.Scopes) == 0 && state.Attempted.After(state.At) {
		response.Reason, response.Stale = "network-unavailable", true
		return response, resolved, errors.New("OP.GG tournament metadata unavailable")
	}
	key := current.buildKey(championID)
	p.mu.Lock()
	var initialRevision uint64
	if old := p.opggBuilds[championID]; old.Segment == key {
		initialRevision = old.Revision
	}
	p.mu.Unlock()
	var cached proOPGGCache
	walkBudgetHit := false
	priorReason := ""
	err = p.gameResource(ctx, key, func() error {
		checkNow := p.nowTime()
		p.mu.Lock()
		old := p.opggBuilds[championID]
		p.pruneOPGGBudgetCacheLocked(checkNow)
		budgetEntry, hasBudgetEntry := p.opggBudgetCache[championID]
		p.mu.Unlock()
		exists := old.Segment == key
		if !exists {
			old = proOPGGCache{}
			p.readDisk(key, &old)
			if old.Segment != key || old.ChampionID != championID || old.Attempted.After(now) {
				old = proOPGGCache{}
			}
		}
		if force && exists && old.Revision != initialRevision || !force && !old.Attempted.IsZero() && now.Sub(old.Attempted) < proRuneTTL {
			cached = old
		} else if !force && hasBudgetEntry && budgetEntry.Segment == key && checkNow.Before(budgetEntry.Until) {
			// 同一英雄与赛段处于 30 秒翻页预算短冷却期：不重新翻页；优先使用内存中短暂保留的部分截断样本兜底（切位置可直接复用），否则沿用旧有效缓存或保持冷启动空截断可重试态。
			walkBudgetHit = true
			if len(budgetEntry.Rows) > 0 {
				cached = proOPGGCache{
					ChampionID:       championID,
					Segment:          key,
					SegmentLabel:     budgetEntry.SegmentLabel,
					FellBackPrevious: budgetEntry.FellBackPrevious,
					ReadAt:           budgetEntry.ReadAt,
					Rows:             append([]proOPGGBuild(nil), budgetEntry.Rows...),
				}
			} else if len(old.Rows) > 0 && !old.ReadAt.IsZero() {
				cached = old
			} else {
				cached = proOPGGCache{
					ChampionID:       championID,
					Segment:          key,
					SegmentLabel:     budgetEntry.SegmentLabel,
					FellBackPrevious: budgetEntry.FellBackPrevious,
					Rows:             []proOPGGBuild{},
				}
			}
		} else {
			cached = proOPGGCache{Revision: old.Revision + 1, ChampionID: championID, Segment: key, SegmentLabel: current.segmentLabel(), Attempted: now, ReadAt: now, Rows: []proOPGGBuild{}}
			if p.loadOPGGPeriod(ctx, championID, current, now, old, &cached) {
				walkBudgetHit = true
			}
			if !walkBudgetHit && len(current.Scopes) > 0 && len(cached.Rows) == 0 && cached.FailedLeagues == 0 {
				previous, priorErr := p.previousOPGGPeriod(ctx, state, current, now, force)
				if priorErr == nil && len(previous.Scopes) > 0 {
					cached.FellBackPrevious = true
					cached.SegmentLabel = previous.segmentLabel()
					if p.loadOPGGPeriod(ctx, championID, previous, now, old, &cached) {
						walkBudgetHit = true
					}
				} else if errors.Is(priorErr, errOPGGWalkBudgetExceeded) {
					// 翻页总耗时超出预算时立即停止，不误判整体故障；有旧样本则返回已拿到结果，否则归为 no-sample。
					walkBudgetHit = true
				} else if priorErr != nil {
					cached.FailedLeagues, cached.OverallFailed = 1, true
					cached.ReadAt, cached.Rows = old.ReadAt, old.Rows
					priorReason = proRuneErrorReason(priorErr)
				}
			}
			reusedOld := false
			if walkBudgetHit && len(cached.Rows) == 0 {
				if len(old.Rows) > 0 && !old.ReadAt.IsZero() {
					// 预算截断且未拿到新样本时，沿用旧有效结果而不覆盖原有缓存。
					cached.Rows, cached.ReadAt = old.Rows, old.ReadAt
					cached.FellBackPrevious, cached.SegmentLabel = old.FellBackPrevious, old.SegmentLabel
					reusedOld = true
				} else {
					// 冷启动预算截断且结果为空：将 ReadAt 置零使响应 Stale=true，让前端露出重试按钮。
					cached.ReadAt = time.Time{}
				}
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// 命中翻页预算时禁止写盘与污染 5 分钟主缓存；仅在独立结构记录 30 秒短冷却与部分截断兜底结果。
			if walkBudgetHit {
				cooldownNow := p.nowTime()
				var partialRows []proOPGGBuild
				if !reusedOld && len(cached.Rows) > 0 {
					partialRows = append([]proOPGGBuild(nil), cached.Rows...)
				}
				p.mu.Lock()
				if proCurrentPeriod(p.opggSegments.Heads).buildKey(championID) == key {
					p.setOPGGBudgetCacheLocked(championID, proOPGGBudgetCache{
						Segment:          key,
						SegmentLabel:     cached.SegmentLabel,
						FellBackPrevious: cached.FellBackPrevious,
						ReadAt:           cached.ReadAt,
						Rows:             partialRows,
						Until:            cooldownNow.Add(proOPGGBudgetCooldown),
					}, cooldownNow)
				}
				p.mu.Unlock()
			} else {
				p.writeDisk(key, cached)
			}
		}
		// 仅在未命中翻页预算时写入内存主缓存，并清除该英雄遗留的预算短冷却记录。
		if !walkBudgetHit {
			p.mu.Lock()
			if proCurrentPeriod(p.opggSegments.Heads).buildKey(championID) == key {
				if p.opggBuilds == nil {
					p.opggBuilds = map[int]proOPGGCache{}
				}
				p.opggBuilds[championID] = cached
				delete(p.opggBudgetCache, championID)
			}
			p.mu.Unlock()
		}
		return nil
	})
	p.mu.Lock()
	writeFailed := p.cacheWriteFailed
	p.mu.Unlock()
	response.ReadAt = cached.ReadAt
	response.Stale = state.Attempted.After(state.At) || cached.FailedLeagues > 0 || writeFailed || cached.ReadAt.IsZero() || now.Sub(cached.ReadAt) > proRuneTTL
	if state.Attempted.After(state.At) || cached.FailedLeagues > 0 || err != nil {
		if priorReason != "" {
			response.Reason = priorReason
		} else {
			response.Reason = "network-unavailable"
		}
	} else if writeFailed {
		response.Reason = "cache-write-failed"
	}
	response.Pros, response.TotalGames, response.Failed = proOPGGRecommendations(cached.Rows, championID, position, meta.NameZH, now, cached.ReadAt, response.Stale)
	for i := range response.Pros {
		if id := response.Pros[i].OpponentChampionID; id > 0 {
			p.provider.mu.Lock()
			_, known := p.provider.championMeta[int(id)]
			p.provider.mu.Unlock()
			// The champion catalog is already loaded for the selected champion.
			// Missing fixture/old-cache metadata must not introduce another network read.
			if known {
				if opponent, err := p.provider.championMetadataByID(ctx, int(id)); err == nil {
					response.Pros[i].OpponentChampionName = opponent.NameZH
				}
			}
		}
	}
	if response.Failed > 0 {
		response.Stale = true
		if response.Reason == "" {
			response.Reason = "upstream-error"
		}
		for i := range response.Pros {
			response.Pros[i].RecordPartial = true
		}
	}
	if len(response.Pros) == 0 && response.Reason == "" {
		response.Reason = "no-sample"
	}
	if cached.SegmentLabel != "" {
		resolved.segment = cached.SegmentLabel
	}
	resolved.fellBackPrevious = cached.FellBackPrevious
	resolved.rows = len(cached.Rows)
	resolved.walkBudgetHit = walkBudgetHit
	if err != nil {
		return response, resolved, err
	}
	if cached.OverallFailed {
		return response, resolved, errors.New("OP.GG esports unavailable")
	}
	return response, resolved, nil
}

func (p *proRuneProvider) loadOPGGPeriod(ctx context.Context, championID int, period proRunePeriod, now time.Time, old proOPGGCache, next *proOPGGCache) bool {
	var mu sync.Mutex
	failed := map[string]bool{}
	budgetHit := false
	proParallelLimit(ctx, period.Scopes, 3, func(scope proRuneScope) {
		rows, hit, err := p.opggLeagueBuilds(ctx, championID, scope, period, now)
		mu.Lock()
		defer mu.Unlock()
		if hit {
			budgetHit = true
		}
		if err != nil {
			failed[scope.Name] = true
		} else {
			next.Rows = append(next.Rows, rows...)
		}
	})
	next.FailedLeagues = len(failed)
	next.OverallFailed = len(failed) > 0 && len(failed) == len(period.Scopes)
	if next.FailedLeagues > 0 {
		next.ReadAt = old.ReadAt
		for _, row := range old.Rows {
			if failed[row.League] && period.includes(row) {
				next.Rows = append(next.Rows, row)
			}
		}
	}
	return budgetHit
}

func (period proRunePeriod) includes(row proOPGGBuild) bool {
	at := row.Game.BeginAt
	if !at.After(period.After) || !period.Before.IsZero() && !at.Before(period.Before) {
		return false
	}
	for _, scope := range period.Scopes {
		if row.League == scope.Name && row.Game.Match.Tournament.Serie.ID == scope.Serie {
			return true
		}
	}
	return false
}

func proOPGGRecommendations(rows []proOPGGBuild, championID int, position, name string, now, readAt time.Time, stale bool) ([]gameplayRecommendationRune, int, int) {
	selected := []proOPGGBuild{}
	seen := map[string]bool{}
	failed := 0
	for _, row := range rows {
		if row.ChampionID != strconv.Itoa(championID) {
			continue
		}
		if row.Game.BeginAt.IsZero() || row.Game.BeginAt.After(now) {
			continue
		}
		if row.ID == "" || seen[row.ID] {
			continue
		}
		seen[row.ID] = true
		if !proNumericID(row.Game.ID) || !proNumericID(row.Player.ID) || !proNumericID(row.Team.ID) || row.Perk == nil || len(row.Perk.Primary.Selections) != 4 || len(row.Perk.Sub.Selections) != 2 || row.Perk.Primary.Style <= 0 || row.Perk.Sub.Style <= 0 || row.Perk.Stats.Offense <= 0 || row.Perk.Stats.Flex <= 0 || row.Perk.Stats.Defense <= 0 || len(row.Items) == 0 || row.Player.NickName == "" || row.Team.Acronym == "" {
			failed++
			continue
		}
		selected = append(selected, row)
	}
	sort.SliceStable(selected, func(i, j int) bool {
		a, b := selected[i], selected[j]
		// Region belongs to the team, including at international events.
		ap, bp := proOPGGTeamRegion(a.Team.ID) != "", proOPGGTeamRegion(b.Team.ID) != ""
		if ap != bp {
			return ap
		}
		if !a.Game.BeginAt.Equal(b.Game.BeginAt) {
			return a.Game.BeginAt.After(b.Game.BeginAt)
		}
		al, bl := canonicalSpecialistPosition(a.Position) == canonicalSpecialistPosition(position), canonicalSpecialistPosition(b.Position) == canonicalSpecialistPosition(position)
		if al != bl {
			return al
		}
		return a.ID < b.ID
	})
	type record struct {
		games, wins int
		partial     bool
	}
	records := map[string]record{}
	games := map[string]bool{}
	for _, r := range selected {
		games[r.Game.ID] = true
		key := r.Team.ID + "/" + r.Player.ID
		v := records[key]
		if r.Game.Winner == nil || r.Game.Winner.ID == "" {
			v.partial = true
		} else {
			v.games++
			if r.Game.Winner.ID == r.Team.ID {
				v.wins++
			}
		}
		records[key] = v
	}
	result := []gameplayRecommendationRune{}
	counts := map[string]int{}
	for _, r := range selected {
		if len(result) >= 5 {
			break
		}
		key := r.Team.ID + "/" + r.Player.ID
		if counts[key] >= 5 {
			continue
		}
		counts[key]++
		complete, known := true, r.Game.Winner != nil && r.Game.Winner.ID != ""
		v := records[key]
		shards := []int64{r.Perk.Stats.Offense, r.Perk.Stats.Flex, r.Perk.Stats.Defense}
		perks := append(append(append([]int64{}, r.Perk.Primary.Selections...), r.Perk.Sub.Selections...), shards...)
		config := gameplayRecommendationRune{Key: "pro-opgg-" + r.ID, SourceKey: "pro", Title: r.Team.Acronym + " " + r.Player.NickName, ChampionID: int64(championID), ChampionName: name, PlayerName: r.Player.NickName, Position: map[string]string{"top": "上路", "jun": "打野", "mid": "中路", "adc": "下路", "sup": "辅助"}[r.Position], PrimaryStyleID: r.Perk.Primary.Style, SubStyleID: r.Perk.Sub.Style, SelectedPerkIDs: perks, StatModIDs: shards, ShardResolution: "explicit", SelectedComplete: &complete, ItemIDs: r.Items, PlayedAt: r.Game.BeginAt.UnixMilli(), WinKnown: &known, RecordGames: v.games, RecordWins: v.wins, RecordPartial: v.partial || stale, EventLabel: fmt.Sprintf("%s · %s · %s vs %s 第 %d 局", r.League, r.Game.BeginAt.UTC().Format("2006-01-02"), r.Game.Match.HomeTeam.Acronym, r.Game.Match.AwayTeam.Acronym, r.Game.Set)}
		if !readAt.IsZero() {
			config.CacheReadAt = readAt.UTC().Format(time.RFC3339)
		}
		if len(r.Spells) == 2 {
			config.Spell1ID, config.Spell2ID = r.Spells[0], r.Spells[1]
		}
		if known {
			win := r.Game.Winner.ID == r.Team.ID
			config.Win = &win
			if win {
				config.Result = "win"
			} else {
				config.Result = "loss"
			}
		}
		if r.OpponentGamePlayer != nil {
			o := r.OpponentGamePlayer
			config.OpponentChampionID, _ = strconv.ParseInt(o.ChampionID, 10, 64)
			config.OpponentChampionName = bundledChampionNames()[config.OpponentChampionID]
			config.OpponentPlayerName = strings.TrimSpace(o.Team.Acronym + " " + o.Player.NickName)
		}
		order := []string{}
		for _, skill := range r.SkillLevelUps {
			if skill.LevelUpType != "NORMAL" {
				continue
			}
			if skill.SkillSlot < 1 || skill.SkillSlot > 4 {
				order = nil
				break
			}
			order = append(order, []string{"Q", "W", "E", "R"}[skill.SkillSlot-1])
		}
		if len(order) > 0 && len(order) <= 18 {
			config.Build = &gameplayRecommendationBuild{SkillOrder: order}
		}
		result = append(result, config)
	}
	return result, len(games), failed
}
