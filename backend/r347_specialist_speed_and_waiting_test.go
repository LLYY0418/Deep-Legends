package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR347P4SpecialistStreamingVsBatchFixedDelayComparison 用固定延迟假服务实测对比 0.13.32 批等待基线：
// 榜单 1000ms、账号 400ms、对局列表 400ms、三场详情 500ms/700ms/1000ms、时间线 500ms。
// 0.13.32 批等待模式首条理论 ≈ 1000+400+400+1000+500 = 3300ms（榜单命中 ≈ 2300ms）；
// R347 流式模式冷启动首条 ≈ 2800ms，榜单 7 天 SWR 命中首条 ≈ 1800ms，磁盘行缓存命中 <= 200ms。
func TestR347P4SpecialistStreamingVsBatchFixedDelayComparison(t *testing.T) {
	const champID int64 = 157
	baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()
	detailDelays := map[string]time.Duration{
		"KR_347001": 500 * time.Millisecond,
		"KR_347002": 700 * time.Millisecond,
		"KR_347003": 1000 * time.Millisecond,
		"KR_347004": 500 * time.Millisecond,
	}

	makeMockTransport := func(
		boardPlayers func() []championTopPlayer,
		matchIDsFn func() []string,
		onTLStart func(mid string),
		onDetailDone func(mid string),
	) http.RoundTripper {
		return gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			sleepCtx := func(d time.Duration) error {
				timer := time.NewTimer(d)
				defer timer.Stop()
				select {
				case <-timer.C:
					return nil
				case <-r.Context().Done():
					return r.Context().Err()
				}
			}
			switch {
			case r.URL.Host == opggPageHost:
				if err := sleepCtx(1000 * time.Millisecond); err != nil {
					return nil, err
				}
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(boardPlayers()...))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
				if err := sleepCtx(400 * time.Millisecond); err != nil {
					return nil, err
				}
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-r347-ace","gameName":"StreamAce","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				if err := sleepCtx(400 * time.Millisecond); err != nil {
					return nil, err
				}
				raw, _ := json.Marshal(matchIDsFn())
				return specialistTestResponse(r, http.StatusOK, string(raw))
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				parts := strings.Split(r.URL.Path, "/")
				mid := ""
				if len(parts) >= 2 {
					mid = parts[len(parts)-2]
				}
				if onTLStart != nil {
					onTLStart(mid)
				}
				if err := sleepCtx(500 * time.Millisecond); err != nil {
					return nil, err
				}
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_34700"):
				mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				d := detailDelays[mid]
				if d <= 0 {
					d = 500 * time.Millisecond
				}
				if err := sleepCtx(d); err != nil {
					return nil, err
				}
				if onDetailDone != nil {
					onDetailDone(mid)
				}
				st := baseTime
				switch mid {
				case "KR_347004":
					st = baseTime + int64(time.Hour/time.Millisecond)
				case "KR_347001":
					st = baseTime
				case "KR_347002":
					st = baseTime - int64(time.Hour/time.Millisecond)
				case "KR_347003":
					st = baseTime - 2*int64(time.Hour/time.Millisecond)
				}
				return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-r347-ace", champID, 238, "mid", st, 1800))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})
	}

	newDiskApp := func(t *testing.T, root string, rt http.RoundTripper, clock func() time.Time) (*app, *riotProvider, *sync.Mutex, *[]map[string]any) {
		t.Helper()
		a, p := r334SpecialistApp(t, rt)
		store := trackTestStore(t, &localStore{root: root})
		p.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Key: "Yasuo", Slug: "yasuo", NameZH: "亚索"}
		p.champions.mu.Unlock()
		if clock != nil {
			p.starterNow = clock
			p.specialistBoards.now = clock
		}
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "challenger", division: ""}
		}
		var diagMu sync.Mutex
		var diagEvents []map[string]any
		p.champions.diag = func(event map[string]any) {
			diagMu.Lock()
			copied := make(map[string]any, len(event))
			for k, v := range event {
				copied[k] = v
			}
			diagEvents = append(diagEvents, copied)
			diagMu.Unlock()
		}
		return a, p, &diagMu, &diagEvents
	}

	type apiResp struct {
		Players           []specialistPlayerView       `json:"players"`
		Runes             []gameplayRecommendationRune `json:"runes"`
		Pending           bool                         `json:"pending"`
		BackgroundPending bool                         `json:"backgroundPending"`
		Revision          int64                        `json:"revision"`
	}
	doPoll := func(t *testing.T, a *app, query string) apiResp {
		t.Helper()
		rec := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/specialist-runes?"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("query=%s status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		var out apiResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode query=%s: %v", query, err)
		}
		return out
	}

	var coldFirstRowMS int64
	var swrFirstRowMS int64
	var diskHitFirstRowMS int64

	// 1. 冷启动流式首条：第 1 场 500ms 返回立即拉时间线，不等待第 3 场 1000ms 返回（理论 ~2800ms vs 0.13.32 ~3300ms）。
	root := t.TempDir()
	var tl1StartedNano, detail3DoneNano atomic.Int64
	board := []championTopPlayer{{Name: "StreamAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1300 LP", Games: "210", WinRate: 62}}
	rtCold := makeMockTransport(
		func() []championTopPlayer { return board },
		func() []string { return []string{"KR_347001", "KR_347002", "KR_347003"} },
		func(mid string) {
			if mid == "KR_347001" {
				tl1StartedNano.CompareAndSwap(0, time.Now().UnixNano())
			}
		},
		func(mid string) {
			if mid == "KR_347003" {
				detail3DoneNano.CompareAndSwap(0, time.Now().UnixNano())
			}
		},
	)
	aCold, pCold, diagMuCold, diagCold := newDiskApp(t, root, rtCold, nil)
	defer func() {
		pCold.closeSpecialistState()
		r274Flush(t, pCold.specialistMatchIndexCache())
		r274Flush(t, pCold.champions.cache)
	}()

	coldStart := time.Now()
	firstCold := doPoll(t, aCold, "championId=157&position=mid&progressive=1&complete=1&since=0&player=0&locked=0")
	coldFirstRowMS = time.Since(coldStart).Milliseconds()
	if len(firstCold.Runes) < 1 {
		t.Fatalf("cold first poll expected >=1 rune, got %+v", firstCold)
	}
	if tl1 := tl1StartedNano.Load(); tl1 == 0 {
		t.Fatal("expected KR_347001 timeline to start")
	} else if d3 := detail3DoneNano.Load(); d3 != 0 && tl1 >= d3 {
		t.Fatalf("streaming violated: KR_347001 timeline started after KR_347003 detail finished (tl1=%d d3=%d)", tl1, d3)
	}
	if coldFirstRowMS >= 3150 {
		t.Fatalf("cold streaming first row took %dms (want <3150ms, beating 0.13.32 batch ~3300ms)", coldFirstRowMS)
	}

	// 拉取直到 3 条全部完成并写盘，核对最终排序（PlayedAt 倒序）与 specialist_runes_done 新增 6 字段。
	finalCold := firstCold
	for i := 0; i < 6 && finalCold.Pending; i++ {
		finalCold = doPoll(t, aCold, fmt.Sprintf("championId=157&position=mid&progressive=1&complete=1&since=%d&player=0&locked=0", finalCold.Revision))
	}
	if finalCold.Pending || len(finalCold.Runes) != 3 {
		t.Fatalf("cold final expected 3 runes and pending=false, got pending=%v len=%d", finalCold.Pending, len(finalCold.Runes))
	}
	if !(finalCold.Runes[0].PlayedAt > finalCold.Runes[1].PlayedAt && finalCold.Runes[1].PlayedAt > finalCold.Runes[2].PlayedAt) {
		t.Fatalf("final rows must stay PlayedAt desc: %d, %d, %d",
			finalCold.Runes[0].PlayedAt, finalCold.Runes[1].PlayedAt, finalCold.Runes[2].PlayedAt)
	}

	findDiagDone := func(mu *sync.Mutex, list *[]map[string]any) map[string]any {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range *list {
			if ev["event"] == "specialist_runes_done" {
				return ev
			}
		}
		return nil
	}
	r281WaitUntil(t, "cold specialist_runes_done recorded", func() bool {
		return findDiagDone(diagMuCold, diagCold) != nil
	})
	coldDone := findDiagDone(diagMuCold, diagCold)
	for _, field := range []string{"leaderboard_ms", "account_ms", "ids_ms", "first_detail_ms", "first_timeline_ms", "disk_hit"} {
		if _, ok := coldDone[field]; !ok {
			t.Fatalf("specialist_runes_done missing field %q: %+v", field, coldDone)
		}
	}
	if hit, ok := coldDone["disk_hit"].(bool); !ok || hit {
		t.Fatalf("cold scan specialist_runes_done expected disk_hit=false, got %#v", coldDone["disk_hit"])
	}

	// 2. 榜单 7 天 SWR 命中（旧榜单已过 3 天：>30m 且 <7d），行缓存单独用新目录模拟首次查该选手：
	// 立即用旧榜单跳过 1000ms，首条理论 ~1800ms，同时后台静默刷新榜单且不打断当前选手槽位。
	rootSWR := t.TempDir()
	var clockMu sync.Mutex
	baseNow := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	simNow := baseNow
	clockFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return simNow
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		simNow = simNow.Add(d)
		clockMu.Unlock()
	}

	// 先将旧榜单写入磁盘。
	_, pSeed, _, _ := newDiskApp(t, rootSWR, rtCold, clockFn)
	pSeed.writeSpecialistLeaderboardDisk(specialistLeaderboardKey("yasuo", "mid"), board, baseNow)
	pSeed.closeSpecialistState()

	// 推进 3 天（>30m, <7d）：应立即命中旧榜单并后台异步刷新成 FreshBoardAce。
	advanceClock(3 * 24 * time.Hour)
	var bgBoardRefreshed atomic.Bool
	rtSWR := makeMockTransport(
		func() []championTopPlayer {
			bgBoardRefreshed.Store(true)
			return []championTopPlayer{{Name: "FreshBoardAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1500 LP", Games: "300", WinRate: 65}}
		},
		func() []string { return []string{"KR_347001", "KR_347002", "KR_347003"} },
		nil,
		nil,
	)
	// 用真实 wall clock 测耗时，仅榜单缓存使用 3 天后虚拟时钟触发 SWR。
	aSWR, pSWR, _, _ := newDiskApp(t, rootSWR, rtSWR, nil)
	pSWR.specialistBoards.now = clockFn
	defer func() {
		pSWR.closeSpecialistState()
		r274Flush(t, pSWR.specialistMatchIndexCache())
		r274Flush(t, pSWR.champions.cache)
	}()

	swrStart := time.Now()
	firstSWR := doPoll(t, aSWR, "championId=157&position=mid&progressive=1&complete=1&since=0&player=0&locked=0")
	swrFirstRowMS = time.Since(swrStart).Milliseconds()
	if len(firstSWR.Runes) < 1 || len(firstSWR.Players) == 0 || firstSWR.Players[0].PlayerName != "StreamAce" {
		t.Fatalf("SWR hit must keep old board player immediately: %+v", firstSWR)
	}
	if swrFirstRowMS >= 2200 {
		t.Fatalf("7d SWR leaderboard hit first row took %dms (want <2200ms, beating 0.13.32 cold ~3300ms / cached ~2300ms)", swrFirstRowMS)
	}
	r281WaitUntil(t, "stale 3d leaderboard triggers background refresh", func() bool {
		return bgBoardRefreshed.Load()
	})
	// 等待后台榜单刷新落盘完成，确认正在查看的当前目标槽位与已加载符文不被替换打断。
	finalSWR := firstSWR
	for i := 0; i < 6 && finalSWR.Pending; i++ {
		finalSWR = doPoll(t, aSWR, fmt.Sprintf("championId=157&position=mid&progressive=1&complete=1&since=%d&player=0&locked=0", finalSWR.Revision))
	}
	if len(finalSWR.Players) == 0 || finalSWR.Players[0].PlayerName != "StreamAce" || len(finalSWR.Runes) != 3 {
		t.Fatalf("background board refresh must not disrupt active player slot/runes: players=%+v runes=%d", finalSWR.Players, len(finalSWR.Runes))
	}

	// 3. 磁盘行缓存命中（重启新 provider 复用 root 目录，同慢速假服务）：
	// 立即返回 3 条完整行（<=200ms、Pending=false、BackgroundPending=true、disk_hit=true），
	// 然后后台静默检查最新对局：先测无新对局不增 revision 收敛，再测有新对局增量插入并递增 revision。
	var idsMode atomic.Int32 // 0=无新对局, 1=新增 KR_347004
	rtRestart := makeMockTransport(
		func() []championTopPlayer { return board },
		func() []string {
			if idsMode.Load() == 1 {
				return []string{"KR_347004", "KR_347001", "KR_347002", "KR_347003"}
			}
			return []string{"KR_347001", "KR_347002", "KR_347003"}
		},
		nil,
		nil,
	)
	aDisk, pDisk, diagMuDisk, diagDisk := newDiskApp(t, root, rtRestart, nil)
	defer func() {
		pDisk.closeSpecialistState()
		r274Flush(t, pDisk.specialistMatchIndexCache())
		r274Flush(t, pDisk.champions.cache)
	}()

	diskStart := time.Now()
	diskResp := doPoll(t, aDisk, "championId=157&position=mid&progressive=1&complete=1&since=0&player=0&locked=0")
	diskHitFirstRowMS = time.Since(diskStart).Milliseconds()
	if diskHitFirstRowMS > 200 {
		t.Fatalf("disk row cache hit took %dms (want <=200ms)", diskHitFirstRowMS)
	}
	if diskResp.Pending || !diskResp.BackgroundPending || len(diskResp.Runes) != 3 {
		t.Fatalf("disk hit want pending=false backgroundPending=true runes=3, got pending=%v bgPending=%v runes=%d",
			diskResp.Pending, diskResp.BackgroundPending, len(diskResp.Runes))
	}
	// 验证 specialist_runes_done 记了 disk_hit=true。
	r281WaitUntil(t, "disk hit specialist_runes_done recorded", func() bool {
		return findDiagDone(diagMuDisk, diagDisk) != nil
	})
	diskDone := findDiagDone(diagMuDisk, diagDisk)
	if hit, ok := diskDone["disk_hit"].(bool); !ok || !hit {
		t.Fatalf("disk hit expected disk_hit=true in specialist_runes_done, got %+v", diskDone)
	}
	// 无新对局时，长轮询收敛为 backgroundPending=false，revision 保持不变、已有行不被清空。
	convNoNew := doPoll(t, aDisk, fmt.Sprintf("championId=157&position=mid&progressive=1&complete=1&since=%d&player=0&locked=0", diskResp.Revision))
	if convNoNew.Pending || convNoNew.BackgroundPending || convNoNew.Revision != diskResp.Revision || len(convNoNew.Runes) != 3 {
		t.Fatalf("silent refresh with no new matches should converge unchanged: beforeRev=%d got=%+v", diskResp.Revision, convNoNew)
	}

	// 新建重启实例，服务端出现新对局 KR_347004：命中磁盘立显旧 3 条，后台静默查新后增量插入并递增 revision。
	idsMode.Store(1)
	aDiskNew, pDiskNew, _, _ := newDiskApp(t, root, rtRestart, nil)
	defer func() {
		pDiskNew.closeSpecialistState()
		r274Flush(t, pDiskNew.specialistMatchIndexCache())
		r274Flush(t, pDiskNew.champions.cache)
	}()
	diskResp2 := doPoll(t, aDiskNew, "championId=157&position=mid&progressive=1&complete=1&since=0&player=0&locked=0")
	if diskResp2.Pending || !diskResp2.BackgroundPending || len(diskResp2.Runes) != 3 {
		t.Fatalf("second disk hit want pending=false bgPending=true runes=3, got %+v", diskResp2)
	}
	updated := doPoll(t, aDiskNew, fmt.Sprintf("championId=157&position=mid&progressive=1&complete=1&since=%d&player=0&locked=0", diskResp2.Revision))
	for i := 0; i < 4 && updated.BackgroundPending; i++ {
		updated = doPoll(t, aDiskNew, fmt.Sprintf("championId=157&position=mid&progressive=1&complete=1&since=%d&player=0&locked=0", updated.Revision))
	}
	if updated.Pending || updated.BackgroundPending {
		t.Fatalf("silent refresh with new match did not converge: pending=%v bgPending=%v", updated.Pending, updated.BackgroundPending)
	}
	if updated.Revision <= diskResp2.Revision {
		t.Fatalf("expected revision to increment after new match inserted: before=%d after=%d", diskResp2.Revision, updated.Revision)
	}
	if len(updated.Runes) == 0 || updated.Runes[0].PlayedAt != baseTime+int64(time.Hour/time.Millisecond) {
		t.Fatalf("expected newest match KR_347_NEW inserted at top, got first PlayedAt=%d (want %d)",
			updated.Runes[0].PlayedAt, baseTime+int64(time.Hour/time.Millisecond))
	}

	t.Logf("[R347 P4 实测对比 0.13.32] 0.13.32 批等待理论冷启动≈3300ms / 缓存榜≈2300ms | R347 冷启动流式首条=%dms | 7天SWR榜单命中首条=%dms | 磁盘行缓存命中=%dms",
		coldFirstRowMS, swrFirstRowMS, diskHitFirstRowMS)
}

// TestR347P4SpecialistRowsDiskCacheLimitsTTLAndVersion 验证本地绝活哥行磁盘缓存的：
// 1. 结构版本校验（版本不符自动作废忽略）；
// 2. 7 天保留期（6d23h 命中，7d1h 过期忽略）；
// 3. 200 份条数上限与总大小上限（超限时按最近使用/写入时间淘汰）。
func TestR347P4SpecialistRowsDiskCacheLimitsTTLAndVersion(t *testing.T) {
	root := t.TempDir()
	store := trackTestStore(t, &localStore{root: root})
	cp := newChampionProvider()
	cp.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
	p := newRiotProvider(cp)
	defer p.closeSpecialistState()

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	sampleRow := gameplayRecommendationRune{
		Key:             "specialist-0",
		ChampionID:      157,
		Position:        "mid",
		PlayerName:      "DiskAce",
		TagLine:         "KR1",
		PlayedAt:        now.UnixMilli(),
		TimelineSettled: true,
		runeMatchID:     "KR_DISK_1",
		opponentPUUID:   "opp-disk-1",
	}

	// 1. 写入并读回（含未导出字段 runeMatchID / opponentPUUID 完整保留）。
	p.writeSpecialistRowsDisk(157, "mid", "diskace#kr1", "puuid-disk", []gameplayRecommendationRune{sampleRow}, false, now)
	got, ok := p.readSpecialistRowsDisk(157, "mid", "diskace#kr1", now.Add(6*24*time.Hour+23*time.Hour))
	if !ok || len(got.Rows) != 1 || got.Rows[0].runeMatchID != "KR_DISK_1" || got.Rows[0].opponentPUUID != "opp-disk-1" {
		t.Fatalf("expected valid hit at 6d23h with unexported fields preserved, got ok=%v rec=%+v", ok, got)
	}

	// 2. 超过 7 天自动过期忽略。
	if _, okExpired := p.readSpecialistRowsDisk(157, "mid", "diskace#kr1", now.Add(7*24*time.Hour+time.Hour)); okExpired {
		t.Fatal("entry older than 7 days must expire and be ignored")
	}

	// 3. 结构版本不匹配时自动作废忽略。
	p.writeSpecialistRowsDisk(157, "mid", "verace#kr1", "puuid-ver", []gameplayRecommendationRune{sampleRow}, false, now)
	rowsDir := filepath.Join(root, "specialist-rows")
	entries, err := os.ReadDir(rowsDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected persisted files in %s, err=%v", rowsDir, err)
	}
	for _, ent := range entries {
		full := filepath.Join(rowsDir, ent.Name())
		raw, rerr := os.ReadFile(full)
		if rerr != nil || !strings.Contains(string(raw), "verace#kr1") {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(raw, &doc) == nil {
			doc["version"] = 999
			patched, _ := json.Marshal(doc)
			_ = os.WriteFile(full, patched, 0o600)
		}
	}
	if _, okBadVer := p.readSpecialistRowsDisk(157, "mid", "verace#kr1", now); okBadVer {
		t.Fatal("mismatched disk cache version must be invalidated and ignored")
	}

	// 4. 超过 200 份上限时按时间淘汰最旧条目，总文件数严格 <= 200。
	for i := 0; i < 205; i++ {
		pKey := fmt.Sprintf("evict%03d#kr1", i)
		ts := now.Add(time.Duration(i) * time.Second)
		p.writeSpecialistRowsDisk(157, "mid", pKey, fmt.Sprintf("puuid-%d", i), []gameplayRecommendationRune{sampleRow}, false, ts)
	}
	entriesAfter, err := os.ReadDir(rowsDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", rowsDir, err)
	}
	if len(entriesAfter) > specialistRowsDiskMaxEntries {
		t.Fatalf("expected <= %d disk row entries, got %d", specialistRowsDiskMaxEntries, len(entriesAfter))
	}
	if _, okOldest := p.readSpecialistRowsDisk(157, "mid", "evict000#kr1", now.Add(300*time.Second)); okOldest {
		t.Fatal("oldest entry evict000#kr1 should have been evicted beyond 200 limit")
	}
	if _, okNewest := p.readSpecialistRowsDisk(157, "mid", "evict204#kr1", now.Add(300*time.Second)); !okNewest {
		t.Fatal("newest entry evict204#kr1 must remain cached")
	}
}

// TestR347P4LowQuotaDefersOpponentRankAndUnlockedNoPrefetch 验证：
// 1. Riot 120s 窗口剩余额度 < 40 时延后对手段位查询（0 次 opponentRankScore 调用，RanksPending=true），优先保详情与时间线；
// 2. 剩余额度 >= 40 时照常查询对手段位并填充 OpponentTier。
func TestR347P4LowQuotaDefersOpponentRankAndUnlockedNoPrefetch(t *testing.T) {
	const champID int64 = 103
	baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()

	runCase := func(t *testing.T, initialUsed int) (int32, bool, string, int) {
		t.Helper()
		var rankCalls atomic.Int32
		rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == opggPageHost:
				return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "QuotaAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1100 LP", Games: "180", WinRate: 60},
				))
			case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
				return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-qa","gameName":"QuotaAce","tagLine":"KR1"}`)
			case strings.HasSuffix(r.URL.Path, "/ids"):
				return specialistTestResponse(r, http.StatusOK, `["KR_QA_1"]`)
			case strings.HasSuffix(r.URL.Path, "/timeline"):
				return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
			case strings.Contains(r.URL.Path, "/matches/KR_QA_1"):
				return specialistTestResponse(r, http.StatusOK, r337MatchBody("KR_QA_1", "puuid-qa", champID, 157, "mid", baseTime, 1800))
			default:
				return specialistTestResponse(r, http.StatusNotFound, `{}`)
			}
		})
		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "ahri", NameZH: "阿狸"}
		p.champions.mu.Unlock()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			rankCalls.Add(1)
			return rankScoreEntry{known: true, tier: "GRANDMASTER", division: "I"}
		}
		seedRiotAppWindow(p, 100, initialUsed, 120*time.Second, time.Now().Add(90*time.Second))
		// 对手段位走 kr 平台主机桶（platformHost），与 asia 集群桶同步预置对应使用量。
		p.limitMu.Lock()
		p.rateHosts[p.platformHost()] = &riotHostRate{
			app: riotRateBucket{
				windows: map[time.Duration]*riotRateWindow{
					120 * time.Second: {limit: 100, used: initialUsed, reset: time.Now().Add(90 * time.Second)},
				},
			},
		}
		p.limitMu.Unlock()

		rec := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=103&position=mid&progressive=1&complete=1&player=0&locked=0", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Runes        []gameplayRecommendationRune `json:"runes"`
			RanksPending bool                         `json:"ranksPending"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		// 稍作等待确认 tail goroutine 也不会在低额度时偷跑段位查询。
		time.Sleep(50 * time.Millisecond)
		tier := ""
		if len(resp.Runes) > 0 {
			tier = resp.Runes[0].OpponentTier
		}
		return rankCalls.Load(), resp.RanksPending, tier, len(resp.Runes)
	}

	// 剩余额度 35 (< 40)：延后对手段位查询，对局详情与时间线仍正常产出。
	lowCalls, lowRanksPending, lowTier, lowRows := runCase(t, 65)
	if lowRows != 1 || lowCalls != 0 || !lowRanksPending || lowTier != "" {
		t.Fatalf("remaining=35 (<40) must defer opponent rank: rows=%d rankCalls=%d ranksPending=%v tier=%q",
			lowRows, lowCalls, lowRanksPending, lowTier)
	}

	// 剩余额度 80 (>= 40)：正常查对手段位并回填。
	okCalls, okRanksPending, okTier, okRows := runCase(t, 20)
	if okRows != 1 || okCalls == 0 || okRanksPending || okTier != "GRANDMASTER" {
		t.Fatalf("remaining=80 (>=40) should query opponent rank normally: rows=%d rankCalls=%d ranksPending=%v tier=%q",
			okRows, okCalls, okRanksPending, okTier)
	}
}

// TestR347P5SpecialistWaitingWithRowsNoSkeletonAndZeroRowsKeepsLoading 验证 P5 契约：
// 1. waiting 且已有 >=1 行时：Pending=false、BackgroundPending=true、WaitSeconds>0、Players[0].State="waiting"，额度恢复后静默补齐；
// 2. waiting 且为 0 行时：Pending=true、BackgroundPending=false、WaitSeconds>0。
func TestR347P5SpecialistWaitingWithRowsNoSkeletonAndZeroRowsKeepsLoading(t *testing.T) {
	t.Run("waiting_with_rows_no_skeleton", func(t *testing.T) {
		const champID int64 = 157
		rt := newSpecialistResumeFakeRiot(85, 1, time.Second)
		rt.boards["yasuo"] = []championTopPlayer{
			{Name: "WaitRowAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1200 LP", Games: "220", WinRate: 61},
		}
		ids := []string{"KR_WR_1", "KR_WR_2", "KR_WR_3", "KR_WR_4", "KR_WR_5", "KR_WR_6"}
		rt.playerGames["puuid-WaitRowAce"] = ids
		for i, mid := range ids {
			rt.matchOwners[mid] = "puuid-WaitRowAce"
			if i == 1 || i == 2 {
				rt.matchChamps[mid] = 999
			} else {
				rt.matchChamps[mid] = champID
			}
		}

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		p.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
			return rankScoreEntry{known: true, tier: "MASTER", division: "I"}
		}
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "yasuo", NameZH: "亚索"}
		p.champions.mu.Unlock()
		seedRiotAppWindow(p, 100, 85, time.Second, rt.resetAt)

		rec := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&player=0", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Players           []specialistPlayerView       `json:"players"`
			Runes             []gameplayRecommendationRune `json:"runes"`
			Pending           bool                         `json:"pending"`
			BackgroundPending bool                         `json:"backgroundPending"`
			WaitSeconds       int                          `json:"waitSeconds"`
			Reason            string                       `json:"reason"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Runes) < 1 {
			t.Fatalf("expected >=1 row before quota wait, got %d", len(resp.Runes))
		}
		if resp.Pending {
			t.Fatalf("waiting with >=1 row MUST set pending=false to avoid trailing skeleton: body=%s", rec.Body.String())
		}
		if !resp.BackgroundPending {
			t.Fatalf("waiting with >=1 row MUST set backgroundPending=true: body=%s", rec.Body.String())
		}
		if resp.WaitSeconds <= 0 || len(resp.Players) != 1 || resp.Players[0].State != specialistPlayerStateWaiting || resp.Reason != "" {
			t.Fatalf("unexpected waiting contract: wait=%d players=%+v reason=%q", resp.WaitSeconds, resp.Players, resp.Reason)
		}

		// 等待额度恢复后后端自动静默补齐全部 3 行，收敛为 pending=false & backgroundPending=false。
		r281WaitUntil(t, "waiting with rows silently fills to 3 ready rows", func() bool {
			r2 := httptest.NewRecorder()
			a.handleGameplaySpecialistRunes(r2, httptest.NewRequest(http.MethodGet,
				"/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&player=0", nil))
			var poll struct {
				Players           []specialistPlayerView       `json:"players"`
				Runes             []gameplayRecommendationRune `json:"runes"`
				Pending           bool                         `json:"pending"`
				BackgroundPending bool                         `json:"backgroundPending"`
			}
			if json.Unmarshal(r2.Body.Bytes(), &poll) != nil {
				return false
			}
			return !poll.Pending && !poll.BackgroundPending && len(poll.Runes) == 3 && len(poll.Players) == 1 && poll.Players[0].State == specialistPlayerStateReady
		})
	})

	t.Run("waiting_with_zero_rows_keeps_pending_true", func(t *testing.T) {
		const champID int64 = 157
		rt := newSpecialistResumeFakeRiot(100, 10, 10*time.Second)
		rt.boards["yasuo"] = []championTopPlayer{
			{Name: "ZeroRowAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1200 LP", Games: "220", WinRate: 61},
		}
		rt.playerGames["puuid-ZeroRowAce"] = []string{"KR_ZR_1"}
		rt.matchOwners["KR_ZR_1"] = "puuid-ZeroRowAce"
		rt.matchChamps["KR_ZR_1"] = champID

		a, p := r334SpecialistApp(t, rt)
		defer p.closeSpecialistState()
		p.champions.mu.Lock()
		p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "yasuo", NameZH: "亚索"}
		p.champions.mu.Unlock()
		seedRiotAppWindow(p, 100, 100, 10*time.Second, time.Now().Add(8*time.Second))

		rec := httptest.NewRecorder()
		a.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=157&position=mid&progressive=1&complete=1&player=0", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Players           []specialistPlayerView       `json:"players"`
			Runes             []gameplayRecommendationRune `json:"runes"`
			Pending           bool                         `json:"pending"`
			BackgroundPending bool                         `json:"backgroundPending"`
			WaitSeconds       int                          `json:"waitSeconds"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Runes) != 0 || !resp.Pending || resp.BackgroundPending || resp.WaitSeconds <= 0 {
			t.Fatalf("waiting with 0 rows must keep pending=true and backgroundPending=false: got %+v", resp)
		}
		if len(resp.Players) != 1 || resp.Players[0].State != specialistPlayerStateWaiting {
			t.Fatalf("expected player 0 waiting, got %+v", resp.Players)
		}
	})
}

// TestR347P5UnlockedCancelBeforeWaiterMountStopsOrphanedFlight 验证生产取消止损边界：
// 当 progressive=1&locked=0 刚启动扫描，紧随其后的 complete=1&locked=0 请求在尚未挂载 waiter 前即已 ctx 取消时，
// 生产代码仍须立即通知孤儿未锁定扫描止损，绝不继续发起后续对局请求。
func TestR347P5UnlockedCancelBeforeWaiterMountStopsOrphanedFlight(t *testing.T) {
	const champID int64 = 238
	var batch1Entered, batch2Calls atomic.Int32
	batch1Gate := make(chan struct{})
	batch1Ready := make(chan struct{})
	var readyOnce sync.Once

	ids := []string{"KR_PM_1", "KR_PM_2", "KR_PM_3", "KR_PM_4", "KR_PM_5", "KR_PM_6"}
	rt := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == opggPageHost:
			return specialistTestResponse(r, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "PreMountAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1000 LP", Games: "150", WinRate: 58},
			))
		case strings.Contains(r.URL.Path, "/accounts/by-riot-id/"):
			return specialistTestResponse(r, http.StatusOK, `{"puuid":"puuid-pm","gameName":"PreMountAce","tagLine":"KR1"}`)
		case strings.HasSuffix(r.URL.Path, "/ids"):
			raw, _ := json.Marshal(ids)
			return specialistTestResponse(r, http.StatusOK, string(raw))
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			return specialistTestResponse(r, http.StatusOK, r334TestTimeline)
		case strings.Contains(r.URL.Path, "/matches/KR_PM_"):
			mid := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			if mid == "KR_PM_1" || mid == "KR_PM_2" || mid == "KR_PM_3" {
				if batch1Entered.Add(1) >= 3 {
					readyOnce.Do(func() { close(batch1Ready) })
				}
				<-batch1Gate
				return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-pm", 999, 103, "mid", 1_750_000_000_000, 1800))
			}
			batch2Calls.Add(1)
			return specialistTestResponse(r, http.StatusOK, r337MatchBody(mid, "puuid-pm", champID, 103, "mid", 1_750_000_000_000, 1800))
		default:
			return specialistTestResponse(r, http.StatusNotFound, `{}`)
		}
	})

	a, p := r334SpecialistApp(t, rt)
	defer p.closeSpecialistState()
	p.champions.mu.Lock()
	p.champions.championMeta[int(champID)] = championMetadata{ID: int(champID), Slug: "zed", NameZH: "劫"}
	p.champions.mu.Unlock()

	recInit := httptest.NewRecorder()
	a.handleGameplaySpecialistRunes(recInit, httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=238&position=mid&progressive=1&player=0&locked=0", nil))
	if recInit.Code != http.StatusOK {
		t.Fatalf("init status=%d", recInit.Code)
	}
	select {
	case <-batch1Ready:
	case <-time.After(3 * time.Second):
		close(batch1Gate)
		t.Fatal("batch 1 did not enter")
	}

	// 模拟客户端在 complete=1&locked=0 进入 handler 前就已经断开连接（ctx 已取消）。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	recPoll := httptest.NewRecorder()
	reqPoll := httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=238&position=mid&progressive=1&complete=1&since=0&player=0&locked=0", nil).WithContext(canceledCtx)
	a.handleGameplaySpecialistRunes(recPoll, reqPoll)

	close(batch1Gate)
	p.specialistMu.Lock()
	target := p.specialistTargets[specialistRuneKey(champID, "mid")]
	p.specialistMu.Unlock()
	r281WaitUntil(t, "orphaned unlocked flight stops after pre-mount cancel", func() bool {
		target.mu.Lock()
		defer target.mu.Unlock()
		return target.players[0].flight == nil
	})
	if batch2Calls.Load() != 0 {
		t.Fatalf("pre-mount canceled unlocked request must stop orphaned flight before batch 2, got batch2Calls=%d", batch2Calls.Load())
	}
}
