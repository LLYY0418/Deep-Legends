package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	specialistRuneCacheTTL     = 6 * time.Hour
	specialistRunePlayerLimit  = 3
	specialistRuneMatchIDCount = 30
	specialistRuneMatchScanMax = 10
	specialistRunePerPlayerMax = 3
	// Account, filtered match list, and up to ten details for each of three players.
	specialistRuneRequestBudget    = specialistRunePlayerLimit * (2 + specialistRuneMatchScanMax)
	specialistRuneRequestTimeout   = 25 * time.Second
	specialistRunePartialCacheTTL  = 30 * time.Minute
	specialistRuneEmptyCacheTTL    = 30 * time.Minute
	specialistRuneNegativeCacheTTL = 90 * time.Second
	specialistAccountTimeout       = 5 * time.Second
	specialistMatchIDsTimeout      = 5 * time.Second
	specialistMatchDetailTimeout   = 4 * time.Second
	specialistRiotQueueTimeout     = 3 * time.Second
	specialistSlotQueueTimeout     = 3 * time.Second
	specialistMatchConcurrency     = 3
	specialistRecentSummaryTTL     = 30 * time.Minute
	specialistMatchFailureLimit    = 3
	// 对手段位补全软时限：超时后不阻塞正式行返回，剩余段位在后台异步回填缓存。
	specialistOpponentRankSoftWait = 400 * time.Millisecond
	// Stop scanning a player after this many examined details without one
	// game on the requested champion and lane (two detail windows).
	specialistNoSampleProbe = 2 * specialistMatchConcurrency
)

type specialistOutcome string

const (
	specialistOutcomeSuccess          specialistOutcome = ""
	specialistOutcomeNoPositionSample specialistOutcome = "no-position-sample"
	specialistOutcomeTimeout          specialistOutcome = "upstream-timeout"
	specialistOutcomeThrottled        specialistOutcome = "upstream-throttled"
	specialistOutcomeError            specialistOutcome = "upstream-error"
)

type specialistRuneCacheEntry struct {
	expiresAt    time.Time
	position     string
	runes        []gameplayRecommendationRune
	outcome      specialistOutcome
	ranksPending bool
}

type specialistRuneFlight struct {
	done         chan struct{}
	first        chan struct{}
	partialMu    sync.Mutex
	partial      []gameplayRecommendationRune
	position     string
	runes        []gameplayRecommendationRune
	outcome      specialistOutcome
	ranksPending bool
	waiters      int
}

func (f *specialistRuneFlight) snapshotPartial() []gameplayRecommendationRune {
	if f == nil {
		return nil
	}
	f.partialMu.Lock()
	defer f.partialMu.Unlock()
	return cloneSpecialistRunes(f.partial)
}

type specialistMatchSummary struct {
	matchID     string
	championID  int64
	position    string
	gameCreated int64
}

type specialistRecentSummaryCacheEntry struct {
	expiresAt time.Time
	summaries []specialistMatchSummary
}

type specialistFailureTracker struct {
	mu        sync.Mutex
	timedOut  bool
	throttled bool
	failed    bool
}

type specialistMatchDetailResult struct {
	matchID string
	match   *riotMatch
	err     error
}

type specialistRequestBudget struct {
	remaining int
}

type specialistOpponentRankBatch struct {
	ctx       context.Context
	lookup    func(context.Context, string) rankScoreEntry
	semaphore chan struct{}
	mu        sync.Mutex
	requested map[string]struct{}
	entries   map[string]rankScoreEntry
	wait      sync.WaitGroup
}

func (b *specialistRequestBudget) take() bool {
	if b.remaining <= 0 {
		return false
	}
	b.remaining--
	return true
}

// Keep cache and single-flight entries independent per champion and lane.
// A delimited string avoids collisions between champion IDs and lane ordinals.
func specialistRuneKey(championID int64, position string) string {
	return fmt.Sprintf("%d|%s", championID, canonicalSpecialistPosition(position))
}

func canonicalSpecialistPosition(position string) string {
	switch strings.ToLower(strings.TrimSpace(position)) {
	case "middle":
		return "mid"
	case "bottom":
		return "adc"
	case "utility":
		return "support"
	default:
		return strings.ToLower(strings.TrimSpace(position))
	}
}

func (a *app) handleGameplaySpecialistRunes(w http.ResponseWriter, r *http.Request) {
	championID, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("championId")), 10, 64)
	if err != nil || championID <= 0 || championID > 10000 {
		http.Error(w, "推荐英雄无效", http.StatusBadRequest)
		return
	}
	query := r.URL.Query()
	position, err := normalizeOPGGPosition(query.Get("position"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	provider := a.championDataProvider()
	started := time.Now()
	progressive := query.Get("progressive") == "1"
	autoPosition := progressive && query.Get("resolvePosition") == "1"
	recordHandler := func(outcome, reason string) {
		if provider.diag != nil {
			provider.diag(map[string]any{"event": "specialist_runes_handler", "champion_id": championID, "position": canonicalSpecialistPosition(position), "outcome": outcome, "reason": reason,
				"duration_ms": time.Since(started).Milliseconds(), "progressive": progressive, "resolve_position": autoPosition})
		}
	}
	if !riotKeyConfigured() || a.riot == nil {
		recordHandler("skipped", "riot-key-missing")
		respondJSON(w, map[string]any{"reason": "riot-key-missing", "runes": []gameplayRecommendationRune{}})
		return
	}
	if riotActiveKeyInvalid() {
		recordHandler("skipped", "riot-key-invalid")
		respondJSON(w, map[string]any{"reason": "riot-key-invalid", "runes": []gameplayRecommendationRune{}})
		return
	}
	if riotKeySource() == "relay" {
		if _, err := a.riot.relayOrigin(r.Context()); err != nil {
			recordHandler("skipped", "riot-relay-unavailable")
			respondJSON(w, map[string]any{"reason": "riot-relay-unavailable", "runes": []gameplayRecommendationRune{}})
			return
		}
	}
	recordHandler("accepted", "")
	ctx, cancel := context.WithTimeout(r.Context(), specialistRuneRequestTimeout)
	defer cancel()
	metadata, err := provider.championMetadataByID(ctx, int(championID))
	if err != nil {
		recordHandler("failed", "champion-metadata")
		http.Error(w, "暂时无法识别当前英雄", http.StatusNotFound)
		return
	}
	if autoPosition {
		tier, tierErr := gameplayRecommendationTier(opggModeSpecs["ranked"], query.Get("tier"))
		if tierErr != nil {
			http.Error(w, "推荐段位无效", http.StatusBadRequest)
			return
		}
		if position == "" && !strings.EqualFold(strings.TrimSpace(query.Get("gameMode")), "PRACTICETOOL") && query.Get("smite") == "1" {
			position = "jungle"
		}
		// Warm one candidate's leaderboard while OP.GG confirms the lane.
		// QQ101 can identify a candidate early when the client has no lane.
		// Only the confirmed lane permits Riot lookups.
		warmLeaderboard := func(candidate string) {
			if candidate != "" {
				a.riot.prefetchSpecialistLeaderboard(metadata.Slug, candidate, "handler-position")
			}
		}
		var onOfficialPositions func([]championPositionOption)
		if position != "" {
			warmLeaderboard(position)
		} else {
			onOfficialPositions = func(rows []championPositionOption) {
				candidate, _, err := resolveGameplayRecommendationPosition("", rows)
				if err == nil {
					warmLeaderboard(candidate)
				}
			}
		}
		livePosCtx := context.WithValue(ctx, liveRecommendationLoadKey{}, true)
		positions, positionErr := provider.loadRecommendationPositions(livePosCtx, int(championID), position, tier, onOfficialPositions)
		if positionErr != nil {
			recordHandler("failed", "position-source-unavailable")
			// 与诊断事件及前端补拉条件保持一致，返回明确的分路源不可用原因。
			respondJSON(w, map[string]any{"reason": "position-source-unavailable", "runes": []gameplayRecommendationRune{}})
			return
		}
		position, _, err = resolveGameplayRecommendationPosition(position, positions)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	runes, outcome, pending, ranksPending := a.riot.requestSpecialistRunes(ctx, championID, metadata.Slug, metadata.NameZH, position, progressive && query.Get("complete") != "1")
	if len(runes) == 0 {
		reason := string(outcome)
		if riotActiveKeyInvalid() {
			reason = "riot-key-invalid"
		}
		if riotKeySource() == "relay" && riotRelays.unavailable() {
			reason = "riot-relay-unavailable"
		}
		if reason == "" {
			reason = string(specialistOutcomeNoPositionSample)
		}
		recordHandler("empty", reason)
		respondJSON(w, map[string]any{"reason": reason, "runes": runes, "position": position})
		return
	}
	a.riot.attachReadySpecialistStarters(runes)
	if progressive {
		recordHandler("ready", "")
		payload := map[string]any{"runes": runes, "position": position, "pending": pending}
		if ranksPending {
			payload["ranksPending"] = true
		}
		respondJSON(w, payload)
		return
	}
	respondJSON(w, runes)
}

func (p *riotProvider) specialistRunes(ctx context.Context, championID int64, championSlug, championName string, positions ...string) ([]gameplayRecommendationRune, specialistOutcome) {
	position := ""
	if len(positions) > 0 {
		position = positions[0]
	}
	runes, outcome, _, _ := p.requestSpecialistRunes(ctx, championID, championSlug, championName, position, false)
	return runes, outcome
}

func (p *riotProvider) requestSpecialistRunes(ctx context.Context, championID int64, championSlug, championName, position string, progressive bool) ([]gameplayRecommendationRune, specialistOutcome, bool, bool) {
	if p == nil || p.champions == nil || !riotKeyConfigured() || championID <= 0 || strings.TrimSpace(championSlug) == "" {
		return []gameplayRecommendationRune{}, specialistOutcomeError, false, false
	}
	now := time.Now()
	position = canonicalSpecialistPosition(position)
	key := specialistRuneKey(championID, position)
	p.specialistMu.Lock()
	pruneTTLCache(p.specialistCache, now, 256, func(v specialistRuneCacheEntry) time.Time { return v.expiresAt })
	if cached, ok := p.specialistCache[key]; ok && cached.position == position && now.Before(cached.expiresAt) {
		result := cloneSpecialistRunes(cached.runes)
		ranksPending := cached.ranksPending
		p.specialistMu.Unlock()
		p.attachReadySpecialistStarters(result)
		return result, cached.outcome, false, ranksPending
	}
	if flight := p.specialistFlights[key]; flight != nil {
		flight.waiters++
		p.specialistMu.Unlock()
		return p.finishSpecialistWait(ctx, flight, progressive)
	}
	flight := &specialistRuneFlight{done: make(chan struct{}), first: make(chan struct{}), position: position}
	p.specialistFlights[key] = flight
	p.specialistMu.Unlock()
	if ctx.Err() != nil {
		p.finishSpecialistRuneFlight(key, flight, nil, specialistOutcomeTimeout, time.Now())
		return []gameplayRecommendationRune{}, specialistOutcomeTimeout, false, false
	}
	if progressive {
		// The initial response can close its request while the shared scan and
		// rank enrichment continue under their own bounded lifetime.
		go func() {
			defer recoverPanic("specialist_runes.requestSpecialistRunes")
			loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), specialistRuneRequestTimeout)
			defer cancel()
			p.runSpecialistRuneFlight(loadCtx, key, flight, championID, championSlug, championName, true)
		}()
		return p.finishSpecialistWait(ctx, flight, true)
	}
	p.runSpecialistRuneFlight(ctx, key, flight, championID, championSlug, championName, false)
	result := cloneSpecialistRunes(flight.runes)
	p.attachReadySpecialistStarters(result)
	return result, flight.outcome, false, flight.ranksPending
}

func (p *riotProvider) finishSpecialistWait(ctx context.Context, flight *specialistRuneFlight, progressive bool) ([]gameplayRecommendationRune, specialistOutcome, bool, bool) {
	runes, outcome, pending, ranksPending := waitSpecialistRuneFlight(ctx, flight, progressive)
	if len(runes) > 0 {
		if pending {
			p.waitSpecialistStarterReady(ctx, runes, specialistPartialStarterWait)
		}
		p.attachReadySpecialistStarters(runes)
	}
	return runes, outcome, pending, ranksPending
}

func waitSpecialistRuneFlight(ctx context.Context, flight *specialistRuneFlight, progressive bool) ([]gameplayRecommendationRune, specialistOutcome, bool, bool) {
	var first <-chan struct{}
	if progressive {
		first = flight.first
	}
	select {
	case <-flight.done:
		return cloneSpecialistRunes(flight.runes), flight.outcome, false, flight.ranksPending
	case <-first:
		select {
		case <-flight.done:
			return cloneSpecialistRunes(flight.runes), flight.outcome, false, flight.ranksPending
		default:
			return flight.snapshotPartial(), specialistOutcomeSuccess, true, false
		}
	case <-ctx.Done():
		select {
		case <-flight.done:
			return cloneSpecialistRunes(flight.runes), flight.outcome, false, flight.ranksPending
		default:
			return []gameplayRecommendationRune{}, specialistOutcomeTimeout, false, false
		}
	}
}

func (p *riotProvider) runSpecialistRuneFlight(ctx context.Context, key string, flight *specialistRuneFlight, championID int64, championSlug, championName string, progressive bool) {
	var runes []gameplayRecommendationRune
	outcome := specialistOutcomeError
	ranksPending := false
	defer func() {
		flight.ranksPending = ranksPending
		p.finishSpecialistRuneFlight(key, flight, runes, outcome, time.Now())
	}()
	if err := acquireSpecialistSlot(ctx, p.specialistSlots, specialistSlotQueueTimeout); err != nil {
		outcome = specialistOutcomeTimeout
		if errors.Is(err, errThrottled) {
			p.recordSpecialistDiagnostic(map[string]any{"event": "specialist_runes_step_failed", "step": "flight_slot", "errorKind": "rate-limit", "budget_remaining": specialistRuneRequestBudget})
			outcome = specialistOutcomeThrottled
		}
		return
	}
	defer func() { <-p.specialistSlots }()
	started := time.Now()
	var first sync.Once
	publish := func(rune gameplayRecommendationRune) bool {
		published := false
		first.Do(func() {
			published = true
			flight.partialMu.Lock()
			flight.partial = cloneSpecialistRunes([]gameplayRecommendationRune{rune})
			flight.partialMu.Unlock()
			p.recordSpecialistDiagnostic(map[string]any{"event": "specialist_runes_first", "champion_id": championID, "position": flight.position,
				"runes_returned": 1, "parallel": true, "duration_ms": time.Since(started).Milliseconds()})
			close(flight.first)
		})
		return published
	}
	runes, outcome, ranksPending = p.scanSpecialistRunes(ctx, championID, championSlug, championName, flight.position, progressive, flight, publish)
}

func (p *riotProvider) finishSpecialistRuneFlight(key string, flight *specialistRuneFlight, runes []gameplayRecommendationRune, outcome specialistOutcome, fetchedAt time.Time) {
	result := cloneSpecialistRunes(runes)
	p.specialistMu.Lock()
	if p.specialistFlights[key] == flight && (len(result) > 0 || outcome == specialistOutcomeNoPositionSample || outcome == specialistOutcomeThrottled || outcome == specialistOutcomeTimeout) {
		ttl := specialistRuneCacheTTL
		if len(result) == 0 {
			ttl = specialistRuneEmptyCacheTTL
			if outcome == specialistOutcomeThrottled || outcome == specialistOutcomeTimeout {
				ttl = specialistRuneNegativeCacheTTL
			}
		} else if len(result) < specialistRunePlayerLimit*specialistRunePerPlayerMax {
			ttl = specialistRunePartialCacheTTL
		}
		p.specialistCache[key] = specialistRuneCacheEntry{expiresAt: fetchedAt.Add(ttl), position: flight.position, runes: result, outcome: outcome, ranksPending: flight.ranksPending}
		pruneTTLCache(p.specialistCache, fetchedAt, 256, func(v specialistRuneCacheEntry) time.Time { return v.expiresAt })
	}
	flight.runes = cloneSpecialistRunes(result)
	flight.outcome = outcome
	if p.specialistFlights[key] == flight {
		delete(p.specialistFlights, key)
	}
	close(flight.done)
	p.specialistMu.Unlock()
}

func (p *riotProvider) loadSpecialistRunes(ctx context.Context, championID int64, championSlug, championName, position string) ([]gameplayRecommendationRune, specialistOutcome) {
	runes, outcome, _ := p.scanSpecialistRunes(ctx, championID, championSlug, championName, position, false, nil, nil)
	return runes, outcome
}

func (p *riotProvider) scanSpecialistRunes(ctx context.Context, championID int64, championSlug, championName, position string, progressive bool, flight *specialistRuneFlight, publish func(gameplayRecommendationRune) bool) (result []gameplayRecommendationRune, outcome specialistOutcome, ranksPending bool) {
	started := time.Now()
	var prefetchStarted atomic.Int64
	var firstPreviewClaimed atomic.Bool
	var prefetchMu sync.Mutex
	prefetchQueue := p.newSpecialistStarterPrefetchQueue(ctx, specialistStarterPrefetchConcurrency)
	enqueuePrefetch := func(rows ...gameplayRecommendationRune) {
		prefetchMu.Lock()
		n := prefetchQueue.enqueue(rows...)
		prefetchMu.Unlock()
		if n > 0 {
			prefetchStarted.Add(int64(n))
		}
	}
	defer func() {
		prefetchMu.Lock()
		if ctx.Err() != nil {
			prefetchQueue.cancel()
		} else {
			prefetchQueue.detach()
		}
		prefetchQueue.close()
		prefetchMu.Unlock()
	}()
	// 提前建立独立 5 秒时限的段位补全批次，随对局扫出并发触发，避免扫描结束后再串行阻塞。
	rankCtx, rankCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	opponentRanks := newSpecialistOpponentRankBatch(rankCtx, p.opponentRankScore)
	players, boardLookup := p.specialistLeaderboard(ctx, championSlug, position, false)
	if len(players) > specialistRunePlayerLimit {
		players = players[:specialistRunePlayerLimit]
	}
	leaderboardMS := time.Since(started).Milliseconds()
	result = make([]gameplayRecommendationRune, 0, len(players)*specialistRunePerPlayerMax)
	type playerTiming struct {
		AccountMS      int64 `json:"account_ms"`
		MatchIDsMS     int64 `json:"match_ids_ms"`
		MatchDetailsMS int64 `json:"match_details_ms"`
	}
	timings := make([]playerTiming, len(players))
	var ranksMS int64
	budget := specialistRequestBudget{remaining: specialistRuneRequestBudget}
	var budgetMu sync.Mutex
	failures := &specialistFailureTracker{}
	var noSampleShortCircuits atomic.Int64
	p.recordSpecialistDiagnostic(map[string]any{"event": "specialist_runes_start", "champion_id": championID, "position": canonicalSpecialistPosition(position), "players_parsed": len(players), "leaderboard_ms": leaderboardMS, "parallel": true,
		"cache_hit": boardLookup.CacheHit, "prefetch_hit": boardLookup.PrefetchHit, "leaderboard_joined": boardLookup.Joined})
	defer func() {
		budgetMu.Lock()
		remaining := budget.remaining
		budgetMu.Unlock()
		p.recordSpecialistDiagnostic(map[string]any{"event": "specialist_runes_done", "champion_id": championID, "position": canonicalSpecialistPosition(position), "runes_returned": len(result), "outcome": outcome, "budget_used": specialistRuneRequestBudget - remaining, "prefetch_started": int(prefetchStarted.Load()), "duration_ms": time.Since(started).Milliseconds(), "parallel": true,
			"leaderboard_ms": leaderboardMS, "players_ms": timings, "opponent_ranks_ms": ranksMS,
			"cache_hit": boardLookup.CacheHit, "prefetch_hit": boardLookup.PrefetchHit, "no_sample_short_circuits": noSampleShortCircuits.Load()})
	}()
	playerResults := make([][]gameplayRecommendationRune, len(players))
	var workers sync.WaitGroup
	for playerIndex, player := range players {
		playerIndex, player := playerIndex, player
		workers.Add(1)
		go func() {
			defer recoverPanic("specialist_runes.loadSpecialistRunes.1")

			defer workers.Done()
			take := func() bool { budgetMu.Lock(); defer budgetMu.Unlock(); return budget.take() }
			remaining := func() int { budgetMu.Lock(); defer budgetMu.Unlock(); return budget.remaining }
			recordFailure := func(step string, err error) {
				failures.record(err)
				p.recordSpecialistDiagnostic(map[string]any{"event": "specialist_runes_step_failed", "step": step, "errorKind": specialistErrorKind(err), "budget_remaining": remaining()})
			}
			if strings.TrimSpace(player.Name) == "" || strings.TrimSpace(player.Tagline) == "" {
				recordFailure("player", errors.New("specialist player identity is incomplete"))
				return
			}
			if !take() {
				recordFailure("account_budget", errThrottled)
				return
			}
			stageStarted := time.Now()
			accountCtx, accountCancel := specialistStepContext(ctx, specialistAccountTimeout)
			account, err := p.accountByRiotID(accountCtx, player.Name, player.Tagline)
			accountCancel()
			timings[playerIndex].AccountMS = time.Since(stageStarted).Milliseconds()
			if err != nil {
				recordFailure("account", err)
				return
			}
			summaries, summaryHit := p.specialistRecentSummaries(account.PUUID, time.Now())
			matchIDs := specialistSummaryCandidates(summaries, championID, position)
			if !summaryHit {
				if !take() {
					recordFailure("match_ids_budget", errThrottled)
					return
				}
				stageStarted = time.Now()
				idsCtx, idsCancel := specialistStepContext(ctx, specialistMatchIDsTimeout)
				matchIDs, err = p.matchIDsFiltered(idsCtx, account.PUUID, 0, specialistRuneMatchIDCount, 420, "ranked")
				idsCancel()
				timings[playerIndex].MatchIDsMS = time.Since(stageStarted).Milliseconds()
				if err != nil {
					recordFailure("match_ids", err)
					return
				}
				if len(matchIDs) > specialistRuneMatchScanMax {
					matchIDs = matchIDs[:specialistRuneMatchScanMax]
				}
			}
			matches := make([]gameplayRecommendationRune, 0, specialistRunePerPlayerMax)
			consecutiveDetailFailures := 0
			stageStarted = time.Now()
			defer func() { timings[playerIndex].MatchDetailsMS = time.Since(stageStarted).Milliseconds() }()
			scanComplete := true
			detailCtx, cancelDetails := context.WithCancel(ctx)
			var detailWorkers sync.WaitGroup
			defer detailWorkers.Wait()
			defer cancelDetails()
			details := make([]chan specialistMatchDetailResult, len(matchIDs))
			next := 0
			startDetails := func(end int) {
				for ; next < min(end, len(matchIDs)); next++ {
					matchID := matchIDs[next]
					ready := make(chan specialistMatchDetailResult, 1)
					details[next] = ready
					if !take() {
						ready <- specialistMatchDetailResult{matchID: matchID, err: errThrottled}
						continue
					}
					detailWorkers.Add(1)
					go func() {
						defer recoverPanic("specialist_runes.scanSpecialistRunes.detail")
						defer detailWorkers.Done()
						defer close(ready)
						stepCtx, cancel := specialistStepContext(detailCtx, specialistMatchDetailTimeout)
						defer cancel()
						match, detailErr := p.matchByID(stepCtx, matchID)
						ready <- specialistMatchDetailResult{matchID: matchID, match: match, err: detailErr}
					}()
				}
			}
			// A player whose first probe windows hold no game on this champion
			// and lane will almost never fill the remaining slots, so no detail
			// beyond the probe is requested until one matching game is found.
			refillEnd := func(end int) int {
				if len(matches) == 0 && end > specialistNoSampleProbe {
					return specialistNoSampleProbe
				}
				return end
			}
			startDetails(specialistMatchConcurrency)
			freshSummaries := make([]specialistMatchSummary, 0, len(matchIDs))
			for index := 0; index < next; index++ {
				if index > 0 && index%specialistMatchConcurrency == 0 &&
					(consecutiveDetailFailures >= specialistMatchFailureLimit || ctx.Err() != nil) {
					scanComplete = false
					break
				}
				detail, ok := <-details[index]
				if !ok || (detail.err == nil && detail.match == nil) {
					detail.err = errors.New("Riot match detail is missing")
				}
				if detail.err != nil {
					recordFailure("match_detail", detail.err)
					consecutiveDetailFailures++
					scanComplete = false
					// Keep the existing failure cutoff at each old batch boundary.
					if (index+1)%specialistMatchConcurrency == 0 && consecutiveDetailFailures < specialistMatchFailureLimit && ctx.Err() == nil {
						startDetails(refillEnd(index + 1 + specialistMatchConcurrency))
					}
					continue
				}
				consecutiveDetailFailures = 0
				// Refill the ordered window after a success. On consecutive
				// failures, finish the existing window before sending more.
				if ctx.Err() == nil {
					startDetails(refillEnd(index + 1 + specialistMatchConcurrency))
				}
				match := detail.match
				participant, found := specialistParticipant(match, account.PUUID)
				if !found {
					recordFailure("match_participant", errors.New("Riot match detail is missing the requested participant"))
					scanComplete = false
					continue
				}
				positionKey := canonicalSpecialistPosition(riotPositionKey(participant))
				freshSummaries = append(freshSummaries, specialistMatchSummary{matchID: detail.matchID, championID: participant.ChampionID, position: positionKey, gameCreated: match.Info.GameCreation})
				if participant.ChampionID != championID || positionKey != canonicalSpecialistPosition(position) || len(matches) >= specialistRunePerPlayerMax {
					continue
				}
				rune, ok := specialistRuneFromParticipant(championID, championName, player, match, participant, 0)
				if !ok {
					continue
				}
				rune.Position = positionKey
				if opponent := specialistOpponent(match, participant, positionKey); opponent.ChampionID > 0 {
					rune.OpponentChampionID = opponent.ChampionID
					rune.OpponentChampionName = p.specialistChampionName(opponent.ChampionID)
					rune.OpponentPlayerName = firstNonEmpty(strings.TrimSpace(opponent.RiotIDGameName), strings.TrimSpace(opponent.SummonerName))
					rune.OpponentTagLine = strings.TrimSpace(opponent.RiotIDTagline)
					rune.opponentPUUID = strings.TrimSpace(opponent.PUUID)
				}
				matches = append(matches, rune)
				opponentRanks.add(rune.opponentPUUID)
				if ctx.Err() == nil {
					startDetails(index + 1 + specialistMatchConcurrency)
				}
				// 首位选手的前 3 条对局一扫出即刻预取；progressive 下若其他选手抢先产出首条预览行，
				// 也须在 publish 关闭 flight.first 之前登记预取，避免等待者错过 ready 信号。
				if playerIndex == 0 || (progressive && publish != nil && firstPreviewClaimed.CompareAndSwap(false, true)) {
					enqueuePrefetch(rune)
				}
				if publish != nil {
					firstPreviewClaimed.Store(true)
					preview := rune
					preview.Key = "specialist-preview-" + strconv.Itoa(playerIndex) + "-" + strconv.Itoa(len(matches)-1)
					publish(preview)
				}
			}
			if len(matches) == 0 && next == specialistNoSampleProbe && len(matchIDs) > specialistNoSampleProbe {
				noSampleShortCircuits.Add(1)
				scanComplete = false
			}
			if !summaryHit && scanComplete && len(freshSummaries) == len(matchIDs) {
				p.cacheSpecialistRecentSummaries(account.PUUID, freshSummaries, time.Now())
			}
			playerResults[playerIndex] = matches
		}()
	}
	workers.Wait()
	for _, matches := range playerResults {
		for _, rune := range matches {
			rune.Key = "specialist-" + strconv.Itoa(len(result))
			result = append(result, rune)
		}
	}
	if len(result) > 0 {
		// 补齐全部行的预取（最多 runeStarterRowLimit 行，已预取成功的会由 starterPrefetches 键去重）。
		enqueuePrefetch(result...)
	}
	// 短软窗口内等待对手段位补全；超时则先应用已就绪段位并返回正式行，
	// 剩余段位等 flight 落入 specialistCache 后再拷贝回填，不原地改已返回快照。
	ranksStarted := time.Now()
	if opponentRanks.waitWithTimeout(specialistOpponentRankSoftWait) {
		opponentRanks.applyReady(result)
		rankCancel()
	} else {
		opponentRanks.applyReady(result)
		if len(result) == 0 || errors.Is(ctx.Err(), context.Canceled) {
			rankCancel()
		} else {
			ranksPending = true
			cacheKey := specialistRuneKey(championID, position)
			var flightDone <-chan struct{}
			if flight != nil {
				flightDone = flight.done
			}
			goSafe("specialist-opponent-ranks-tail", func() {
				defer rankCancel()
				if flightDone != nil {
					<-flightDone
				}
				opponentRanks.wait.Wait()
				p.specialistMu.Lock()
				if entry, ok := p.specialistCache[cacheKey]; ok && entry.ranksPending && len(entry.runes) > 0 {
					updated := cloneSpecialistRunes(entry.runes)
					opponentRanks.applyReady(updated)
					entry.runes = updated
					entry.ranksPending = false
					p.specialistCache[cacheKey] = entry
				}
				p.specialistMu.Unlock()
			})
		}
	}
	ranksMS = time.Since(ranksStarted).Milliseconds()
	if len(result) > 0 {
		return result, specialistOutcomeSuccess, ranksPending
	}
	return result, failures.outcome(ctx.Err()), false
}

func specialistStepContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	return withRiotQueueLimit(stepCtx, specialistRiotQueueTimeout), cancel
}

func acquireSpecialistSlot(ctx context.Context, slots chan struct{}, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return nil
	case <-timer.C:
		return errThrottled
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *specialistFailureTracker) record(err error) {
	if f == nil || err == nil {
		return
	}
	kind := specialistErrorKind(err)
	f.mu.Lock()
	switch kind {
	case "timeout", "canceled":
		f.timedOut = true
	case "rate-limit":
		f.throttled = true
	default:
		f.failed = true
	}
	f.mu.Unlock()
}

func (f *specialistFailureTracker) outcome(ctxErr error) specialistOutcome {
	if f == nil {
		return specialistOutcomeNoPositionSample
	}
	f.mu.Lock()
	timedOut, throttled, failed := f.timedOut, f.throttled, f.failed
	f.mu.Unlock()
	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(ctxErr, context.Canceled) || timedOut {
		return specialistOutcomeTimeout
	}
	if throttled {
		return specialistOutcomeThrottled
	}
	if failed {
		return specialistOutcomeError
	}
	return specialistOutcomeNoPositionSample
}

func (p *riotProvider) specialistRecentSummaries(puuid string, now time.Time) ([]specialistMatchSummary, bool) {
	puuid = strings.TrimSpace(puuid)
	if p == nil || puuid == "" {
		return nil, false
	}
	p.specialistMu.Lock()
	pruneTTLCache(p.specialistRecent, now, 256, func(v specialistRecentSummaryCacheEntry) time.Time { return v.expiresAt })
	entry, ok := p.specialistRecent[puuid]
	if ok && !now.Before(entry.expiresAt) {
		delete(p.specialistRecent, puuid)
		ok = false
	}
	p.specialistMu.Unlock()
	if !ok {
		return nil, false
	}
	return append([]specialistMatchSummary(nil), entry.summaries...), true
}

func (p *riotProvider) cacheSpecialistRecentSummaries(puuid string, summaries []specialistMatchSummary, fetchedAt time.Time) {
	puuid = strings.TrimSpace(puuid)
	if p == nil || puuid == "" {
		return
	}
	p.specialistMu.Lock()
	p.specialistRecent[puuid] = specialistRecentSummaryCacheEntry{
		expiresAt: fetchedAt.Add(specialistRecentSummaryTTL),
		summaries: append([]specialistMatchSummary(nil), summaries...),
	}
	pruneTTLCache(p.specialistRecent, fetchedAt, 256, func(v specialistRecentSummaryCacheEntry) time.Time { return v.expiresAt })
	p.specialistMu.Unlock()
}

func specialistSummaryCandidates(summaries []specialistMatchSummary, championID int64, position string) []string {
	position = canonicalSpecialistPosition(position)
	result := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		if summary.championID == championID && canonicalSpecialistPosition(summary.position) == position && strings.TrimSpace(summary.matchID) != "" {
			result = append(result, summary.matchID)
		}
	}
	return result
}

func newSpecialistOpponentRankBatch(ctx context.Context, lookup func(context.Context, string) rankScoreEntry) *specialistOpponentRankBatch {
	return &specialistOpponentRankBatch{
		ctx:       ctx,
		lookup:    lookup,
		semaphore: make(chan struct{}, matchTiersRankConcurrency),
		requested: make(map[string]struct{}),
		entries:   make(map[string]rankScoreEntry),
	}
}

func (b *specialistOpponentRankBatch) add(puuid string) {
	puuid = strings.TrimSpace(puuid)
	if b == nil || b.lookup == nil || puuid == "" {
		return
	}
	b.mu.Lock()
	if _, exists := b.requested[puuid]; exists {
		b.mu.Unlock()
		return
	}
	b.requested[puuid] = struct{}{}
	b.wait.Add(1)
	b.mu.Unlock()
	go func() {
		defer recoverPanic("specialist_runes.add.1")

		defer b.wait.Done()
		select {
		case b.semaphore <- struct{}{}:
			defer func() { <-b.semaphore }()
		case <-b.ctx.Done():
			return
		}
		entry := b.lookup(b.ctx, puuid)
		b.mu.Lock()
		b.entries[puuid] = entry
		b.mu.Unlock()
	}()
}

func (b *specialistOpponentRankBatch) apply(runes []gameplayRecommendationRune) {
	if b == nil {
		return
	}
	b.wait.Wait()
	b.applyReady(runes)
}

func (b *specialistOpponentRankBatch) waitWithTimeout(timeout time.Duration) bool {
	if b == nil {
		return true
	}
	done := make(chan struct{})
	go func() {
		defer recoverPanic("specialist_runes.waitWithTimeout")
		b.wait.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func (b *specialistOpponentRankBatch) applyReady(runes []gameplayRecommendationRune) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for index := range runes {
		entry, ok := b.entries[strings.TrimSpace(runes[index].opponentPUUID)]
		if !ok || !entry.known {
			continue
		}
		runes[index].OpponentTier = entry.tier
		runes[index].OpponentDivision = entry.division
		if entry.winRateKnown {
			winRate := entry.winRate
			runes[index].OpponentWinRate = &winRate
		}
	}
}

func (p *riotProvider) recordSpecialistDiagnostic(event map[string]any) {
	if p != nil && p.champions != nil && p.champions.diag != nil {
		p.champions.diag(event)
	}
}

func specialistErrorKind(err error) string {
	if err == nil {
		return "other"
	}
	if errors.Is(err, errThrottled) {
		return "rate-limit"
	}
	value := strings.ToLower(err.Error())
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(value, "timeout") || strings.Contains(value, "deadline") {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, errRiotNotFound) || strings.Contains(value, "404") || strings.Contains(value, "未找到") {
		return "404"
	}
	var statusErr *riotStatusError
	if errors.As(err, &statusErr) {
		switch {
		case statusErr.status == http.StatusTooManyRequests:
			return "rate-limit"
		case statusErr.status == http.StatusUnauthorized || statusErr.status == http.StatusForbidden:
			return "forbidden"
		case statusErr.status >= 500 && statusErr.status <= 599:
			return "5xx"
		}
	}
	if strings.Contains(value, "429") || strings.Contains(value, "限流") {
		return "rate-limit"
	}
	if strings.Contains(value, "403") || strings.Contains(value, "api key") || strings.Contains(value, "无权") {
		return "forbidden"
	}
	if strings.Contains(value, "无法解析") || strings.Contains(value, "缺少必要字段") || strings.Contains(value, "invalid") || strings.Contains(value, "json") {
		return "parse"
	}
	return "other"
}

func specialistParticipant(match *riotMatch, puuid string) (riotParticipant, bool) {
	if match == nil || strings.TrimSpace(puuid) == "" {
		return riotParticipant{}, false
	}
	for _, participant := range match.Info.Participants {
		if participant.PUUID == puuid {
			return participant, true
		}
	}
	return riotParticipant{}, false
}

func specialistOpponent(match *riotMatch, subject riotParticipant, requestedPosition string) riotParticipant {
	if match == nil {
		return riotParticipant{}
	}
	position := strings.ToLower(strings.TrimSpace(requestedPosition))
	if position == "mid" {
		position = "middle"
	}
	if position == "adc" {
		position = "bottom"
	}
	if position == "support" {
		position = "utility"
	}
	for _, candidate := range match.Info.Participants {
		if candidate.TeamID == subject.TeamID || candidate.ChampionID <= 0 {
			continue
		}
		candidatePosition := strings.ToLower(strings.TrimSpace(candidate.TeamPosition))
		if candidatePosition == "" {
			candidatePosition = strings.ToLower(strings.TrimSpace(candidate.IndividualPosition))
		}
		if position != "" && candidatePosition == position {
			return candidate
		}
	}
	return riotParticipant{}
}

func (p *riotProvider) specialistChampionName(championID int64) string {
	if p == nil || p.champions == nil {
		return ""
	}
	p.champions.mu.Lock()
	metadata := p.champions.championMeta[int(championID)]
	p.champions.mu.Unlock()
	if strings.TrimSpace(metadata.NameZH) != "" {
		return metadata.NameZH
	}
	if strings.TrimSpace(metadata.Key) != "" {
		return metadata.Key
	}
	if championID > 0 {
		return "英雄 " + strconv.FormatInt(championID, 10)
	}
	return ""
}

func specialistRuneFromParticipant(championID int64, championName string, player championTopPlayer, match *riotMatch, participant riotParticipant, index int) (gameplayRecommendationRune, bool) {
	selected := make([]int64, 0, 9)
	var primaryStyleID, subStyleID int64
	for styleIndex, style := range participant.Perks.Styles {
		description := strings.ToLower(strings.TrimSpace(style.Description))
		switch {
		case strings.Contains(description, "primary"):
			primaryStyleID = style.Style
		case strings.Contains(description, "sub") || strings.Contains(description, "secondary"):
			subStyleID = style.Style
		case styleIndex == 0 && primaryStyleID == 0:
			primaryStyleID = style.Style
		case subStyleID == 0:
			subStyleID = style.Style
		}
		for _, selection := range style.Selections {
			if selection.Perk > 0 {
				selected = append(selected, selection.Perk)
			}
		}
	}
	statMods := compactPositiveInt64(participant.Perks.StatPerks.Offense, participant.Perks.StatPerks.Flex, participant.Perks.StatPerks.Defense)
	items := itemSlots(participant.Item0, participant.Item1, participant.Item2, participant.Item3, participant.Item4, participant.Item5, participant.Item6)
	selected = append(selected, statMods...)
	request := gameplayRuneApplyRequest{
		ChampionName: championName, Source: "绝活哥", ChampionID: championID,
		PrimaryStyleID: primaryStyleID, SubStyleID: subStyleID, SelectedPerkIDs: selected,
	}
	if validateRuneApplyRequest(request) != nil {
		return gameplayRecommendationRune{}, false
	}
	tier, division := specialistTier(player.Tier)
	games := specialistGames(player.Games)
	riotID := strings.TrimSpace(player.Name) + "#" + strings.TrimSpace(player.Tagline)
	result := "loss"
	if riotMatchInfoIsRemake(&match.Info) {
		result = "remake"
	} else if participant.Win {
		result = "win"
	}
	winRate := player.WinRate
	gameCount := games
	return gameplayRecommendationRune{
		Key: "specialist-" + strconv.Itoa(index), Title: riotID, ChampionID: championID, ChampionName: championName,
		PrimaryStyleID: primaryStyleID, SubStyleID: subStyleID, Spell1ID: participant.Summoner1ID, Spell2ID: participant.Summoner2ID,
		SelectedPerkIDs: selected, StatModIDs: statMods, ItemIDs: items,
		runeMatchID: match.Metadata.MatchID, runeParticipantID: participant.ParticipantID,
		Stats:      gameplayRecommendationStats{WinRate: &winRate, Games: &gameCount},
		PlayerName: strings.TrimSpace(player.Name), TagLine: strings.TrimSpace(player.Tagline), Tier: tier, Division: division,
		LeaguePoints: strings.TrimSpace(player.LP), ChampionGames: games, PlayedAt: normalizeEpochMillis(match.Info.GameCreation), Result: result, Region: riotRegionKR,
	}, true
}

func specialistTier(value string) (string, string) {
	parts := strings.Fields(strings.ToLower(strings.TrimSpace(value)))
	if len(parts) == 0 {
		return "", ""
	}
	division := ""
	if len(parts) > 1 {
		division = map[string]string{"1": "I", "2": "II", "3": "III", "4": "IV"}[parts[1]]
		if division == "" {
			division = strings.ToUpper(parts[1])
		}
	}
	return parts[0], division
}

func specialistGames(value string) int {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, value)
	games, _ := strconv.Atoi(digits)
	return games
}

func cloneSpecialistRunes(source []gameplayRecommendationRune) []gameplayRecommendationRune {
	result := make([]gameplayRecommendationRune, len(source))
	copy(result, source)
	for index := range result {
		result[index].SelectedPerkIDs = append([]int64(nil), source[index].SelectedPerkIDs...)
		result[index].StatModIDs = append([]int64(nil), source[index].StatModIDs...)
		result[index].ItemIDs = append([]int64(nil), source[index].ItemIDs...)
		result[index].StarterItemIDs = append([]int64(nil), source[index].StarterItemIDs...)
		if source[index].Build != nil {
			build := *source[index].Build
			build.SkillOrder = append([]string(nil), source[index].Build.SkillOrder...)
			result[index].Build = &build
		}
		if source[index].OpponentWinRate != nil {
			winRate := *source[index].OpponentWinRate
			result[index].OpponentWinRate = &winRate
		}
	}
	return result
}
