package main

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

const (
	specialistStarterPrefetchConcurrency = 3
	specialistStarterPrefetchQueueSize   = 32
	specialistPartialStarterWait         = 600 * time.Millisecond
)

type specialistStarterPrefetchContextKey struct{}

type specialistStarterPrefetch struct {
	at               time.Time
	done             bool
	success          bool
	loadedByPrefetch bool
	ready            chan struct{}
}

type specialistStarterPrefetchItem struct {
	row   gameplayRecommendationRune
	ready chan struct{}
}

// 按 FIFO 顺序消费的预取队列：保证首条与前序行优先占槽，同时限制并发度并响应 ctx 取消。
type specialistStarterPrefetchQueue struct {
	provider  *riotProvider
	ctx       context.Context
	cancel    context.CancelFunc
	stopWatch func() bool
	jobs      chan specialistStarterPrefetchItem
	closed    bool
}

func (p *riotProvider) newSpecialistStarterPrefetchQueue(ctx context.Context, workers int) *specialistStarterPrefetchQueue {
	if workers <= 0 {
		workers = specialistStarterPrefetchConcurrency
	}
	// 扫描期间通过 AfterFunc 监听 ctx 取消并立刻停止预取；扫描正常完成后调用 detach，
	// 避免单次 HTTP 响应结束后的 defer cancel 误杀已入队的后台预取。
	preCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	preCtx = context.WithValue(preCtx, specialistStarterPrefetchContextKey{}, true)
	stopWatch := context.AfterFunc(ctx, cancel)
	q := &specialistStarterPrefetchQueue{
		provider:  p,
		ctx:       preCtx,
		cancel:    cancel,
		stopWatch: stopWatch,
		jobs:      make(chan specialistStarterPrefetchItem, specialistStarterPrefetchQueueSize),
	}
	goSafe("specialist-starter-prefetch-queue", func() {
		defer cancel()
		var done sync.WaitGroup
		for i := 0; i < workers; i++ {
			done.Add(1)
			go func() {
				defer recoverPanic("specialist_starter_prefetch.worker")
				defer done.Done()
				for item := range q.jobs {
					func() {
						var err error
						defer func() {
							p.specialistMu.Lock()
							// 仅当 map 里的记录仍是本次认领（按 ready 通道核对）时才收尾，避免旧 worker 覆盖重新认领的新记录。
							if state, ok := p.starterPrefetches[item.row.runeMatchID]; ok && state.ready == item.ready {
								state.done = true
								if err == nil {
									state.success = true
								}
								p.starterPrefetches[item.row.runeMatchID] = state
							}
							p.specialistMu.Unlock()
							close(item.ready)
						}()
						if q.ctx.Err() != nil {
							err = q.ctx.Err()
							return
						}
						_, err = p.specialistMatchStarters(q.ctx, item.row.runeMatchID, item.row.runeParticipantID)
					}()
				}
			}()
		}
		done.Wait()
	})
	return q
}

func (q *specialistStarterPrefetchQueue) enqueue(rows ...gameplayRecommendationRune) int {
	if q == nil || q.closed || q.ctx.Err() != nil || len(rows) == 0 {
		return 0
	}
	selected := q.provider.claimSpecialistStarterPrefetches(rows)
	enqueued := 0
	for i, item := range selected {
		select {
		case q.jobs <- item:
			enqueued++
		case <-q.ctx.Done():
			// 入队因 ctx 取消而放弃时，将剩余已认领记录标 done 并关闭 ready，不遗留 pending。
			q.provider.abandonSpecialistStarterPrefetches(selected[i:])
			return enqueued
		}
	}
	return enqueued
}

func (p *riotProvider) abandonSpecialistStarterPrefetches(items []specialistStarterPrefetchItem) {
	if len(items) == 0 {
		return
	}
	p.specialistMu.Lock()
	for _, item := range items {
		if state, ok := p.starterPrefetches[item.row.runeMatchID]; ok && state.ready == item.ready {
			state.done = true
			p.starterPrefetches[item.row.runeMatchID] = state
		}
	}
	p.specialistMu.Unlock()
	for _, item := range items {
		close(item.ready)
	}
}

func (q *specialistStarterPrefetchQueue) detach() {
	if q == nil || q.stopWatch == nil {
		return
	}
	q.stopWatch()
}

func (q *specialistStarterPrefetchQueue) close() {
	if q == nil || q.closed {
		return
	}
	q.closed = true
	close(q.jobs)
}

func (p *riotProvider) claimSpecialistStarterPrefetches(rows []gameplayRecommendationRune) []specialistStarterPrefetchItem {
	selected := []specialistStarterPrefetchItem{}
	p.specialistMu.Lock()
	if p.starterPrefetches == nil {
		p.starterPrefetches = map[string]specialistStarterPrefetch{}
	}
	for id, state := range p.starterPrefetches {
		if state.done && (time.Since(state.at) > specialistRuneCacheTTL || len(p.starterPrefetches) >= riotMatchCacheMax) {
			delete(p.starterPrefetches, id)
		}
	}
	for _, row := range rows[:min(runeStarterRowLimit, len(rows))] {
		if !validRiotMatchID(row.runeMatchID) || row.runeParticipantID <= 0 {
			continue
		}
		// 仍在进行或已成功的跳过；已完成但失败的允许重新认领。
		if state, exists := p.starterPrefetches[row.runeMatchID]; exists && (!state.done || state.success) {
			continue
		}
		ready := make(chan struct{})
		p.starterPrefetches[row.runeMatchID] = specialistStarterPrefetch{at: time.Now(), ready: ready}
		selected = append(selected, specialistStarterPrefetchItem{row: row, ready: ready})
	}
	p.specialistMu.Unlock()
	return selected
}

func (p *riotProvider) prefetchSpecialistStarters(ctx context.Context, rows []gameplayRecommendationRune) int {
	if ctx.Err() != nil || len(rows) == 0 {
		return 0
	}
	selected := p.claimSpecialistStarterPrefetches(rows)
	if len(selected) == 0 {
		return 0
	}
	preCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	preCtx = context.WithValue(preCtx, specialistStarterPrefetchContextKey{}, true)
	goSafe("specialist-starter-prefetch", func() {
		defer cancel()
		runeStarterParallel(preCtx, selected, specialistStarterPrefetchConcurrency, func(_ int, item specialistStarterPrefetchItem) {
			var err error
			defer func() {
				p.specialistMu.Lock()
				if state, ok := p.starterPrefetches[item.row.runeMatchID]; ok && state.ready == item.ready {
					state.done = true
					if err == nil {
						state.success = true
					}
					p.starterPrefetches[item.row.runeMatchID] = state
				}
				p.specialistMu.Unlock()
				close(item.ready)
			}()
			_, err = p.specialistMatchStarters(preCtx, item.row.runeMatchID, item.row.runeParticipantID)
		})
	})
	return len(selected)
}

// 首条 partial 响应短等预取就绪（不超过 maxWait）；超时直接返回，不拖慢首条符文展示。
func (p *riotProvider) waitSpecialistStarterReady(ctx context.Context, rows []gameplayRecommendationRune, maxWait time.Duration) {
	if len(rows) == 0 || maxWait <= 0 {
		return
	}
	row := rows[0]
	if !validRiotMatchID(row.runeMatchID) {
		return
	}
	p.specialistMu.Lock()
	cache := p.starterCache
	state, exists := p.starterPrefetches[row.runeMatchID]
	p.specialistMu.Unlock()
	if _, ok := cache.lookupReady(runeStarterCacheKey(row.runeMatchID)); ok {
		return
	}
	if !exists || state.done || state.ready == nil {
		return
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case <-state.ready:
	case <-timer.C:
	case <-ctx.Done():
	}
}
func (p *riotProvider) attachReadySpecialistStarters(rows []gameplayRecommendationRune) {
	p.specialistMu.Lock()
	cache := p.starterCache
	p.specialistMu.Unlock()
	for i := range rows {
		data, ok := cache.lookupReady(runeStarterCacheKey(rows[i].runeMatchID))
		if !ok {
			continue
		}
		var participants map[int64]specialistMatchTimelineData
		if json.Unmarshal(data, &participants) == nil {
			if entry, ok := participants[rows[i].runeParticipantID]; ok {
				rows[i].StarterItemIDs = append([]int64{}, entry.StarterItemIDs...)
				if len(entry.SkillOrder) > 0 {
					// 预取已命中 v2 缓存时一并附带技能加点，首屏可直接渲染。
					if rows[i].Build == nil {
						rows[i].Build = &gameplayRecommendationBuild{}
					}
					rows[i].Build.SkillOrder = append([]string{}, entry.SkillOrder...)
				}
			}
		}
	}
}
