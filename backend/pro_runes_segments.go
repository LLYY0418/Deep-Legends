package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

const proOPGGSegmentTTL = 30 * time.Minute
const proOPGGSegmentCacheKey = "opgg-segments-v1"

// proOPGGWalkBudget 限制 OP.GG 历史赛段与英雄构建的顺序翻页总耗时，避免冷门英雄触发长翻页逼近 25s 接口超时。
const proOPGGWalkBudget = 8 * time.Second

// proOPGGBudgetCooldown 在命中翻页耗时预算后启用 30 秒短冷却，避免并发排队或短时重入连续打满 OP.GG 翻页。
const proOPGGBudgetCooldown = 30 * time.Second

// proOPGGBudgetCacheLimit 限制内存中预算短冷却与部分截断兜底结构的容量上限，配合过期清理避免内存持续增长。
const proOPGGBudgetCacheLimit = 64

// errOPGGWalkBudgetExceeded 表示顺序翻页已达到总耗时预算并主动停止，调用方应返回已拿到的结果或 no-sample。
var errOPGGWalkBudgetExceeded = errors.New("OP.GG pagination time budget exceeded")

// proOPGGPreviousCache 用于将上一赛段边界持久化到 pro-runes-v1/，避免重启后重复顺序翻页。
type proOPGGPreviousCache struct {
	StateAt  time.Time
	HeadsKey string
	Period   proRunePeriod
}

type proRuneScope struct {
	proRuneLeague
	Serie string
	Last  time.Time
}

type proRunePeriod struct {
	Scopes        []proRuneScope
	After, Before time.Time
}

func (period proRunePeriod) key() string {
	// The last map advances during a tournament. Only changes to eligibility
	// (league/serie or the separating international boundary) change the key.
	h := sha256.New()
	fmt.Fprintf(h, "%s:%s", period.After.UTC().Format(time.RFC3339Nano), period.Before.UTC().Format(time.RFC3339Nano))
	for _, scope := range period.Scopes {
		fmt.Fprintf(h, ":%s=%s", scope.ID, scope.Serie)
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:12])
}

func (period proRunePeriod) buildKey(championID int) string {
	return "opgg-builds-" + strconv.Itoa(championID) + "-" + period.key()
}

// segmentLabel 返回可读的赛段摘要（如 "Worlds:741" 或 "LPL:736,LCK:716"），供诊断事件记录。
func (period proRunePeriod) segmentLabel() string {
	if len(period.Scopes) == 0 {
		return ""
	}
	parts := make([]string, 0, len(period.Scopes))
	for _, scope := range period.Scopes {
		parts = append(parts, scope.Name+":"+scope.Serie)
	}
	return strings.Join(parts, ",")
}

// opggHeadsKey 为各联赛赛段头生成稳定指纹，用于在赛段未变化时跨重启复用已落盘的上一赛段边界。
func opggHeadsKey(heads []proRuneScope) string {
	h := sha256.New()
	for _, head := range heads {
		fmt.Fprintf(h, "%s=%s@%s;", head.ID, head.Serie, head.Last.UTC().Format(time.RFC3339Nano))
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:12])
}

func proLatestInternational(scopes []proRuneScope) (latest proRuneScope) {
	for _, scope := range scopes {
		if !scope.Domestic && scope.Last.After(latest.Last) {
			latest = scope
		}
	}
	return latest
}

func proCurrentPeriod(scopes []proRuneScope) (period proRunePeriod) {
	international := proLatestInternational(scopes)
	for _, scope := range scopes {
		if scope.Domestic && scope.Last.After(international.Last) {
			period.Scopes = append(period.Scopes, scope)
		}
	}
	if len(period.Scopes) > 0 {
		period.After = international.Last
	} else if international.Serie != "" {
		period.Scopes = []proRuneScope{international}
	}
	return period
}

type proOPGGSegmentState struct {
	Heads         []proRuneScope
	At, Attempted time.Time
}

func (p *proRuneProvider) opggSegmentState(ctx context.Context, now time.Time) (state proOPGGSegmentState, err error) {
	err = p.gameResource(ctx, proOPGGSegmentCacheKey, func() error {
		p.mu.Lock()
		state = p.opggSegments
		p.mu.Unlock()
		if state.Attempted.IsZero() && p.readDisk(proOPGGSegmentCacheKey, &state) {
			if state.At.IsZero() || state.At.After(now) {
				state = proOPGGSegmentState{}
			} else {
				state.Attempted = state.At
			}
		}
		if state.Attempted.IsZero() || now.Sub(state.Attempted) >= proOPGGSegmentTTL {
			heads, loadErr := p.opggHeads(ctx, now)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			state.Attempted = now
			if loadErr == nil {
				state.Heads, state.At = heads, now
				p.writeDisk(proOPGGSegmentCacheKey, state)
			}
		}
		p.mu.Lock()
		p.opggSegments = state
		p.mu.Unlock()
		if state.At.IsZero() {
			return errors.New("OP.GG tournament metadata unavailable")
		}
		return nil
	})
	return state, err
}

func opggScope(league proRuneLeague, row proOPGGBuild, now time.Time) (proRuneScope, error) {
	serie, at := row.Game.Match.Tournament.Serie.ID, row.Game.BeginAt
	if !proNumericID(serie) || !proNumericID(row.Game.ID) || at.IsZero() || at.After(now) {
		return proRuneScope{}, errors.New("invalid OP.GG tournament metadata")
	}
	return proRuneScope{league, serie, at}, nil
}

func (p *proRuneProvider) opggHeads(ctx context.Context, now time.Time) ([]proRuneScope, error) {
	heads := make([]proRuneScope, len(proOPGGLeagues))
	var mu sync.Mutex
	var failed bool
	indices := make([]int, len(heads))
	for i := range indices {
		indices[i] = i
	}
	proParallelLimit(ctx, indices, 3, func(i int) {
		league := proOPGGLeagues[i]
		rows, err := p.fetchOPGGBuilds(ctx, 0, league.ID, 0, 1)
		if err == nil && len(rows) == 1 {
			heads[i], err = opggScope(league, rows[0], now)
		}
		if err != nil {
			mu.Lock()
			failed = true
			mu.Unlock()
		}
	})
	if failed || ctx.Err() != nil {
		return nil, errors.New("OP.GG tournament metadata unavailable")
	}
	return heads, nil
}

// Historical reads are only needed for a champion with no rows in the active
// international segment. Visit the global, date-ordered feed without a champion.
func (p *proRuneProvider) walkOPGGSeries(ctx context.Context, league proRuneLeague, now time.Time, visit func(proRuneScope, string) bool) error {
	return p.walkOPGGSeriesWithin(ctx, league, now, p.nowTime(), p.opggWalkBudget(), true, visit)
}

// fetchOPGGSeriesPageWithin 在共享总耗时预算内拉取单页赛段历史，并区分总预算超限与单页上游超时。
func (p *proRuneProvider) fetchOPGGSeriesPageWithin(outerCtx context.Context, league proRuneLeague, page int, started time.Time, budget time.Duration, requirePage bool) ([]proOPGGBuild, error) {
	// 优先响应调用方外部取消，避免总预算恰好耗尽时误判为 errOPGGWalkBudgetExceeded 并触发 30s 短冷却。
	if err := outerCtx.Err(); err != nil {
		return nil, err
	}
	pageCtx := outerCtx
	var cancel context.CancelFunc
	if budget > 0 {
		remaining := budget - p.nowTime().Sub(started)
		if remaining <= 0 {
			if requirePage {
				return nil, context.DeadlineExceeded
			}
			return nil, errOPGGWalkBudgetExceeded
		}
		pageCtx, cancel = context.WithTimeout(outerCtx, remaining)
	}
	rows, err := p.fetchOPGGBuilds(pageCtx, 0, league.ID, page, proOPGGPageSize)
	// 必须在 cancel() 前记录 pageCtx 是否因总预算超时，以区分单页 HTTP 自身超时。
	budgetExceeded := cancel != nil && pageCtx.Err() == context.DeadlineExceeded
	if cancel != nil {
		cancel()
	}
	if err != nil {
		if requirePage {
			return nil, err
		}
		if budget > 0 && outerCtx.Err() == nil && (budgetExceeded || p.nowTime().Sub(started) >= budget) {
			return nil, errOPGGWalkBudgetExceeded
		}
		return nil, err
	}
	return rows, nil
}

// walkOPGGSeriesWithin 在共享总耗时预算内顺序翻页，超出预算即立刻停止，不改成并行狂扫上游。
// requireFirstPage 为 true 时，第 0 页尚未拿到任何历史页就超时会返回原错误，避免掩盖真实上游故障。
func (p *proRuneProvider) walkOPGGSeriesWithin(outerCtx context.Context, league proRuneLeague, now, started time.Time, budget time.Duration, requireFirstPage bool, visit func(proRuneScope, string) bool) error {
	previous := now
	for page := 0; page < proOPGGMaxPages; page++ {
		rows, err := p.fetchOPGGSeriesPageWithin(outerCtx, league, page, started, budget, requireFirstPage && page == 0)
		if err != nil {
			return err
		}
		stopped := false
		for _, row := range rows {
			scope, err := opggScope(league, row, previous)
			if err != nil {
				return err
			}
			previous = scope.Last
			if !stopped {
				stopped = !visit(scope, row.Game.ID)
			}
		}
		if stopped || len(rows) < proOPGGPageSize {
			return nil
		}
		if budget > 0 && p.nowTime().Sub(started) >= budget {
			return errOPGGWalkBudgetExceeded
		}
	}
	return errors.New("OP.GG tournament history pagination limit")
}

// opggSeriesPageResult 描述单页赛段历史扫描后的前缀落点，用于二分定位赛段边界。
type opggSeriesPageResult struct {
	allInPrefix bool
	hasLastIn   bool
	lastIn      proRuneScope
	hasAfter    bool
	firstAfter  proRuneScope
}

// inspectOPGGSeriesPage 校验单页赛段记录的元数据与时间倒序单调性，并返回该页的前缀切换信息。
func inspectOPGGSeriesPage(league proRuneLeague, rows []proOPGGBuild, maxTime, minTime time.Time, inPrefix func(proRuneScope) bool) (opggSeriesPageResult, error) {
	var res opggSeriesPageResult
	if len(rows) == 0 {
		return res, nil
	}
	previous := maxTime
	for _, row := range rows {
		scope, err := opggScope(league, row, previous)
		if err != nil {
			return opggSeriesPageResult{}, err
		}
		previous = scope.Last
		if !res.hasAfter {
			if inPrefix(scope) {
				res.hasLastIn = true
				res.lastIn = scope
			} else {
				res.hasAfter = true
				res.firstAfter = scope
			}
		}
	}
	if !minTime.IsZero() && minTime.After(previous) {
		return opggSeriesPageResult{}, errors.New("invalid OP.GG tournament metadata")
	}
	res.allInPrefix = res.hasLastIn && !res.hasAfter && len(rows) == proOPGGPageSize
	return res, nil
}

// locateOPGGSeriesBoundary 先探测第 0 页，若满页仍在前缀内则在 (0, proOPGGMaxPages) 区间内执行有界二分翻页定位切换点。
// 当前上限 proOPGGMaxPages=20 时，单页赛段仅需 1 次请求，多页赛段最多 1+ceil(log2(20))=6 次请求，避免线性翻页耗尽 8s 预算。
func (p *proRuneProvider) locateOPGGSeriesBoundary(outerCtx context.Context, league proRuneLeague, now, started time.Time, budget time.Duration, requireFirstPage bool, inPrefix func(proRuneScope) bool) (lastIn proRuneScope, hasLastIn bool, firstAfter proRuneScope, err error) {
	rows0, err := p.fetchOPGGSeriesPageWithin(outerCtx, league, 0, started, budget, requireFirstPage)
	if err != nil {
		return proRuneScope{}, false, proRuneScope{}, err
	}
	res0, err := inspectOPGGSeriesPage(league, rows0, now, time.Time{}, inPrefix)
	if err != nil {
		return proRuneScope{}, false, proRuneScope{}, err
	}
	if !res0.allInPrefix {
		return res0.lastIn, res0.hasLastIn, res0.firstAfter, nil
	}

	lo := 0
	loLast := res0.lastIn
	hi := proOPGGMaxPages
	var hiFirst proRuneScope

	for lo+1 < hi {
		mid := lo + (hi-lo)/2
		rows, err := p.fetchOPGGSeriesPageWithin(outerCtx, league, mid, started, budget, false)
		if err != nil {
			return proRuneScope{}, false, proRuneScope{}, err
		}
		res, err := inspectOPGGSeriesPage(league, rows, loLast.Last, hiFirst.Last, inPrefix)
		if err != nil {
			return proRuneScope{}, false, proRuneScope{}, err
		}
		switch {
		case res.allInPrefix:
			lo = mid
			loLast = res.lastIn
		case res.hasLastIn:
			return res.lastIn, true, res.firstAfter, nil
		default:
			hi = mid
			hiFirst = res.firstAfter
		}
	}

	if hi == proOPGGMaxPages {
		return proRuneScope{}, false, proRuneScope{}, errors.New("OP.GG tournament history pagination limit")
	}
	return loLast, true, hiFirst, nil
}

// pruneOPGGPreviousCooldownsLocked 清理已过期的上一赛段翻页短冷却记录（调用方须持 p.mu）。
func (p *proRuneProvider) pruneOPGGPreviousCooldownsLocked(now time.Time) {
	for k, until := range p.opggPreviousCooldowns {
		if until.IsZero() || !now.Before(until) {
			delete(p.opggPreviousCooldowns, k)
		}
	}
}

// setOPGGPreviousCooldownLocked 写入上一赛段翻页 30 秒短冷却，并在超出容量上限时淘汰最早过期条目（调用方须持 p.mu）。
func (p *proRuneProvider) setOPGGPreviousCooldownLocked(key string, now time.Time) {
	if p.opggPreviousCooldowns == nil {
		p.opggPreviousCooldowns = map[string]time.Time{}
	}
	p.pruneOPGGPreviousCooldownsLocked(now)
	if _, exists := p.opggPreviousCooldowns[key]; !exists && len(p.opggPreviousCooldowns) >= proOPGGBudgetCacheLimit {
		var oldestKey string
		var oldestUntil time.Time
		for k, until := range p.opggPreviousCooldowns {
			if oldestKey == "" || until.Before(oldestUntil) {
				oldestKey, oldestUntil = k, until
			}
		}
		if oldestKey != "" {
			delete(p.opggPreviousCooldowns, oldestKey)
		}
	}
	p.opggPreviousCooldowns[key] = now.Add(proOPGGBudgetCooldown)
}

func (p *proRuneProvider) previousOPGGPeriod(ctx context.Context, state proOPGGSegmentState, current proRunePeriod, now time.Time, force bool) (period proRunePeriod, err error) {
	international := proLatestInternational(state.Heads)
	if international.Serie == "" {
		return period, nil
	}
	if len(current.Scopes) != 0 && current.Scopes[0].Domestic {
		return proRunePeriod{Scopes: []proRuneScope{international}}, nil
	}

	cacheKey := "opgg-previous-" + current.key()
	headsKey := opggHeadsKey(state.Heads)
	cooldownKey := cacheKey + "|" + headsKey
	err = p.gameResource(ctx, cacheKey, func() error {
		p.mu.Lock()
		at, cachedKey, cachedHeads, cached := p.opggPreviousAt, p.opggPreviousKey, p.opggPreviousHeads, p.opggPrevious
		p.mu.Unlock()
		if cachedKey == cacheKey && !at.IsZero() && cachedHeads == headsKey {
			period = cached
			return nil
		}
		var disk proOPGGPreviousCache
		if p.readDisk(cacheKey, &disk) && !disk.StateAt.IsZero() && !disk.StateAt.After(now) &&
			(disk.HeadsKey == headsKey || (disk.HeadsKey == "" && disk.StateAt.Equal(state.At))) {
			period = disk.Period
			p.mu.Lock()
			p.opggPreviousAt, p.opggPreviousKey, p.opggPreviousHeads, p.opggPrevious = state.At, cacheKey, headsKey, disk.Period
			delete(p.opggPreviousCooldowns, cooldownKey)
			p.mu.Unlock()
			return nil
		}
		if !force {
			checkNow := p.nowTime()
			p.mu.Lock()
			p.pruneOPGGPreviousCooldownsLocked(checkNow)
			until := p.opggPreviousCooldowns[cooldownKey]
			p.mu.Unlock()
			// 同一赛段头命中翻页预算后的 30 秒短冷却期内不再重扫历史；显式 force=true 可穿透。
			if !until.IsZero() && checkNow.Before(until) {
				return errOPGGWalkBudgetExceeded
			}
		}
		started := p.nowTime()
		budget := p.opggWalkBudget()
		first := international.Last
		lastIn, hasLastIn, earlier, err := p.locateOPGGSeriesBoundary(ctx, international.proRuneLeague, now, started, budget, true, func(scope proRuneScope) bool {
			return scope.Serie == international.Serie
		})
		if err != nil {
			if errors.Is(err, errOPGGWalkBudgetExceeded) {
				p.mu.Lock()
				p.setOPGGPreviousCooldownLocked(cooldownKey, p.nowTime())
				p.mu.Unlock()
			}
			return err
		}
		if hasLastIn {
			first = lastIn.Last
		}
		prior := make([]proRuneScope, len(state.Heads))
		var historyErr error
		var mu sync.Mutex
		indices := make([]int, len(prior))
		for i := range indices {
			indices[i] = i
		}
		proParallelLimit(ctx, indices, 3, func(i int) {
			head := state.Heads[i]
			switch {
			case head.ID == international.ID:
				prior[i] = earlier
			case head.Serie == "" || head.Last.Before(first):
				prior[i] = head
			default:
				_, _, priorScope, err := p.locateOPGGSeriesBoundary(ctx, head.proRuneLeague, now, started, budget, false, func(scope proRuneScope) bool {
					return !scope.Last.Before(first)
				})
				if err == nil {
					prior[i] = priorScope
				} else {
					mu.Lock()
					// 真实上游失败优先于预算截断，避免掩盖上游故障。
					if historyErr == nil || errors.Is(historyErr, errOPGGWalkBudgetExceeded) {
						historyErr = err
					}
					mu.Unlock()
				}
			}
		})
		if historyErr != nil {
			if errors.Is(historyErr, errOPGGWalkBudgetExceeded) {
				p.mu.Lock()
				p.setOPGGPreviousCooldownLocked(cooldownKey, p.nowTime())
				p.mu.Unlock()
			}
			return historyErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		period.After = proLatestInternational(prior).Last
		period.Before = first
		for _, scope := range prior {
			if scope.Domestic && scope.Last.After(period.After) {
				period.Scopes = append(period.Scopes, scope)
			}
		}
		p.mu.Lock()
		p.opggPreviousAt, p.opggPreviousKey, p.opggPreviousHeads, p.opggPrevious = state.At, cacheKey, headsKey, period
		delete(p.opggPreviousCooldowns, cooldownKey)
		p.mu.Unlock()
		// 仅在完整算出上一赛段边界后落盘，供重启后直接复用。
		p.writeDisk(cacheKey, proOPGGPreviousCache{StateAt: state.At, HeadsKey: headsKey, Period: period})
		return nil
	})
	return period, err
}
