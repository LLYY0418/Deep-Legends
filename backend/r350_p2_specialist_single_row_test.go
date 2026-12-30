package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Test_r350_p2_unlocked_always_single_row_concurrency_one_no_cache_and_refill_rules 验证：
//  1. 未锁定英雄时，即使剩余额度充足（96/100），当前选手也固定只取 1 条完整行（含加点），详情并发为 1，
//     显示后立即停下（pending=false、backgroundPending=false、waitSeconds=0 无尾部骨架），不预取其他选手，不写完整缓存；
//  2. 停留补齐（refill=1）在剩余额度 < 70 时不发新请求；在剩余额度 >= 70 时静默补齐且不闪骨架；
//  3. 补齐期间切走（取消请求）立即停止发新请求并保存游标，切回或锁定后从上次位置继续且不重复请求已读对局。
func Test_r350_p2_unlocked_always_single_row_concurrency_one_no_cache_and_refill_rules(t *testing.T) {
	_, provider, _ := r266Embedded(t)
	provider.shared_relay_key_mode = riot_shared_key_same
	root_dir := t.TempDir()
	store := trackTestStore(t, &localStore{root: root_dir})
	provider.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
	t.Cleanup(func() {
		provider.closeSpecialistState()
		r274Flush(t, provider.specialistMatchIndexCache())
		r274Flush(t, provider.champions.cache)
	})

	const champ_id int64 = 81
	match_ms := time.Now().Add(-40 * time.Minute).UnixMilli()
	provider.champions.mu.Lock()
	provider.champions.championMeta[int(champ_id)] = championMetadata{ID: int(champ_id), Slug: "ezreal", NameZH: "伊泽瑞尔"}
	provider.champions.mu.Unlock()
	provider.opponentRankScore = func(_ context.Context, _ string) rankScoreEntry {
		return rankScoreEntry{known: true, tier: "CHALLENGER", division: "I"}
	}

	var detail_in_flight atomic.Int32
	var max_detail_in_flight atomic.Int32
	var other_player_acc_calls atomic.Int32
	var match_hits sync.Map // match_id -> *atomic.Int32
	var block_m3 atomic.Bool
	m3_entered := make(chan struct{}, 2)
	m3_release := make(chan struct{})

	record_hit := func(mid string) int32 {
		ptr, _ := match_hits.LoadOrStore(mid, &atomic.Int32{})
		return ptr.(*atomic.Int32).Add(1)
	}

	provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == opggMCPHost {
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
		if req.URL.Host == opggPageHost {
			return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(
				championTopPlayer{Name: "EzOne", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1300 LP", Games: "200", WinRate: 62},
				championTopPlayer{Name: "EzTwo", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1200 LP", Games: "180", WinRate: 60},
				championTopPlayer{Name: "EzThree", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1100 LP", Games: "160", WinRate: 59},
			))
		}
		switch {
		case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
			if !strings.Contains(req.URL.Path, "EzOne") {
				other_player_acc_calls.Add(1)
				return specialistTestResponse(req, http.StatusOK, `{"puuid":"puuid-ez-other","gameName":"EzOther","tagLine":"KR1"}`)
			}
			return specialistTestResponse(req, http.StatusOK, `{"puuid":"puuid-ez1","gameName":"EzOne","tagLine":"KR1"}`)
		case strings.HasSuffix(req.URL.Path, "/ids"):
			return specialistTestResponse(req, http.StatusOK, `["KR_8101","KR_8102","KR_8103","KR_8104","KR_8105"]`)
		case strings.HasSuffix(req.URL.Path, "/timeline"):
			return specialistTestResponse(req, http.StatusOK, r334TestTimeline)
		case strings.Contains(req.URL.Path, "/matches/KR_810"):
			cur := detail_in_flight.Add(1)
			for {
				prev := max_detail_in_flight.Load()
				if cur <= prev || max_detail_in_flight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer detail_in_flight.Add(-1)
			mid := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			record_hit(mid)
			if mid == "KR_8103" && block_m3.Load() {
				m3_entered <- struct{}{}
				select {
				case <-m3_release:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			} else {
				time.Sleep(15 * time.Millisecond)
			}
			cid := champ_id
			if mid == "KR_8101" || mid == "KR_8104" {
				cid = 999
			}
			return specialistTestResponse(req, http.StatusOK, r337MatchBody(mid, "puuid-ez1", cid, 145, "adc", match_ms, 1800))
		default:
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
	})}

	test_app := r175App(t)
	test_app.riot = provider
	test_app.champions = provider.champions
	provider.champions.diag = test_app.recordDiagnostic

	// 1) 预置高剩余额度（已用 4/100，剩余 96 >= 70），发起未锁定请求（locked=0）：
	//    必须仍然只取 1 条完整行（含加点），详情并发=1，pending=false，backgroundPending=false，不写完整缓存。
	seedRiotAppWindow(provider, 100, 4, 120*time.Second, time.Now().Add(90*time.Second))
	rec_init := httptest.NewRecorder()
	test_app.handleGameplaySpecialistRunes(rec_init, httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=81&position=adc&progressive=1&complete=1&player=0&locked=0", nil))
	if rec_init.Code != http.StatusOK {
		t.Fatalf("init status=%d body=%s", rec_init.Code, rec_init.Body.String())
	}
	var init_resp struct {
		Runes                []gameplayRecommendationRune `json:"runes"`
		Pending              bool                         `json:"pending"`
		BackgroundPending    bool                         `json:"backgroundPending"`
		WaitSeconds          int                          `json:"waitSeconds"`
		UnlockedSinglePaused bool                         `json:"unlockedSinglePaused"`
	}
	if err := json.Unmarshal(rec_init.Body.Bytes(), &init_resp); err != nil {
		t.Fatal(err)
	}
	if len(init_resp.Runes) != 1 || init_resp.Pending || init_resp.BackgroundPending || init_resp.WaitSeconds != 0 || !init_resp.UnlockedSinglePaused {
		t.Fatalf("unlocked high-quota must stop at 1 complete row with zero skeleton: rows=%d pending=%v bg=%v wait=%d paused=%v",
			len(init_resp.Runes), init_resp.Pending, init_resp.BackgroundPending, init_resp.WaitSeconds, init_resp.UnlockedSinglePaused)
	}
	if init_resp.Runes[0].Build == nil || len(init_resp.Runes[0].Build.SkillOrder) == 0 {
		t.Fatalf("1st row must include complete skill order: %+v", init_resp.Runes[0].Build)
	}
	if got_conc := max_detail_in_flight.Load(); got_conc != 1 {
		t.Fatalf("unlocked initial scan detail concurrency must be 1, got %d", got_conc)
	}
	time.Sleep(60 * time.Millisecond)
	if other_player_acc_calls.Load() != 0 {
		t.Fatalf("unlocked scan must not prefetch unclicked players: calls=%d", other_player_acc_calls.Load())
	}
	provider.specialistMu.Lock()
	_, in_mem_cache := provider.specialistCache[specialistRuneKey(champ_id, "adc")]
	provider.specialistMu.Unlock()
	if in_mem_cache {
		t.Fatal("1-row unlocked pause must not be cached in specialistCache as complete")
	}
	if _, on_disk := provider.readSpecialistRowsDisk(champ_id, "adc", "ezone#kr1", time.Now()); on_disk {
		t.Fatal("1-row unlocked pause must not be persisted to specialistRowsDisk as complete")
	}

	// 2) 当剩余额度低于 70（例如已用 45/100，剩余 55 < 70）时发起停留补齐（refill=1）：必须拒绝发新请求，保持 1 条。
	seedRiotAppWindow(provider, 100, 45, 120*time.Second, time.Now().Add(90*time.Second))
	rec_low_refill := httptest.NewRecorder()
	test_app.handleGameplaySpecialistRunes(rec_low_refill, httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=81&position=adc&progressive=1&complete=1&player=0&locked=0&refill=1", nil))
	var low_refill_resp struct {
		Runes   []gameplayRecommendationRune `json:"runes"`
		Pending bool                         `json:"pending"`
	}
	_ = json.Unmarshal(rec_low_refill.Body.Bytes(), &low_refill_resp)
	if len(low_refill_resp.Runes) != 1 || low_refill_resp.Pending {
		t.Fatalf("refill under quota <70 must stay at 1 row without scanning: rows=%d pending=%v", len(low_refill_resp.Runes), low_refill_resp.Pending)
	}
	if _, hit_8103 := match_hits.Load("KR_8103"); hit_8103 {
		t.Fatal("refill under quota <70 must not send upstream request for KR_8103")
	}

	// 3) 剩余额度 >= 70（已用 15/100，剩余 85）时发起停留补齐（refill=1），并在补齐途中切走取消：
	//    立即停止后续请求（不发 KR_8104/KR_8105），随后锁定该英雄（locked=1）从上次位置补满 3 条且已读 KR_8101/KR_8102 不重拉！
	seedRiotAppWindow(provider, 100, 15, 120*time.Second, time.Now().Add(90*time.Second))
	block_m3.Store(true)
	refill_ctx, cancel_refill := context.WithCancel(context.Background())
	refill_done := make(chan struct{})
	go func() {
		defer close(refill_done)
		req := httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=81&position=adc&progressive=1&complete=1&player=0&locked=0&refill=1", nil).WithContext(refill_ctx)
		test_app.handleGameplaySpecialistRunes(httptest.NewRecorder(), req)
	}()
	select {
	case <-m3_entered:
	case <-time.After(2 * time.Second):
		t.Fatal("dwell refill with quota=85 did not start KR_8103")
	}
	cancel_refill()
	<-refill_done
	block_m3.Store(false)
	close(m3_release)
	time.Sleep(50 * time.Millisecond)
	if _, hit_8105 := match_hits.Load("KR_8105"); hit_8105 {
		t.Fatal("canceling mid-refill must immediately stop new requests (KR_8105 should not be requested)")
	}

	// 锁定英雄（locked=1）：从上次游标补满 3 条，已读完的 KR_8101、KR_8102 计数严格为 1，并落盘 3 条完整结果。
	rec_lock := httptest.NewRecorder()
	test_app.handleGameplaySpecialistRunes(rec_lock, httptest.NewRequest(http.MethodGet,
		"/api/gameplay/specialist-runes?championId=81&position=adc&progressive=1&complete=1&player=0&locked=1", nil))
	var lock_resp struct {
		Runes   []gameplayRecommendationRune `json:"runes"`
		Pending bool                         `json:"pending"`
	}
	if err := json.Unmarshal(rec_lock.Body.Bytes(), &lock_resp); err != nil {
		t.Fatal(err)
	}
	if len(lock_resp.Runes) != 3 || lock_resp.Pending {
		t.Fatalf("locking must fill to 3 complete rows, got rows=%d pending=%v", len(lock_resp.Runes), lock_resp.Pending)
	}
	for _, mid := range []string{"KR_8101", "KR_8102"} {
		raw, ok := match_hits.Load(mid)
		if !ok || raw.(*atomic.Int32).Load() != 1 {
			t.Fatalf("already-read match %s must not be re-requested on refill/lock: hits=%v", mid, raw)
		}
	}
	if snap, ok := provider.readSpecialistRowsDisk(champ_id, "adc", "ezone#kr1", time.Now()); !ok || len(snap.Rows) != 3 {
		t.Fatalf("completed 3-row locked result must persist to disk: ok=%v snap=%+v", ok, snap)
	}
}

// Test_r350_p2_unlocked_disk_hit_defers_refresh_until_locked_and_reuses_ids_and_timelines 验证：
// 1. 未锁定时磁盘已有结果立显且不在后台刷新（0 次 /ids 查新请求、backgroundPending=false、不预取其他选手），锁定后才启动后台刷新与预取；
// 2. 同一位选手出现在不同英雄榜单时，已查到的 PUUID、对局列表（/ids）、对局详情与时间线均直接复用，不重复请求。
func Test_r350_p2_unlocked_disk_hit_defers_refresh_until_locked_and_reuses_ids_and_timelines(t *testing.T) {
	t.Run("unlocked_disk_hit_no_bg_refresh_until_locked", func(t *testing.T) {
		_, provider, _ := r266Embedded(t)
		root_dir := t.TempDir()
		store := trackTestStore(t, &localStore{root: root_dir})
		provider.champions.cache = newPublicBinaryCache(store, "champions", 64, 8<<20)
		t.Cleanup(func() {
			provider.closeSpecialistState()
			r274Flush(t, provider.champions.cache)
		})

		const champ_id int64 = 67
		now := time.Now()
		provider.champions.mu.Lock()
		provider.champions.championMeta[int(champ_id)] = championMetadata{ID: int(champ_id), Slug: "vayne", NameZH: "薇恩"}
		provider.champions.mu.Unlock()

		seed_rows := []gameplayRecommendationRune{
			{Key: "specialist-0", ChampionID: champ_id, Position: "adc", PlayerName: "VnAce", TagLine: "KR1", PlayedAt: now.Add(-2 * time.Hour).UnixMilli(), TimelineSettled: true, runeMatchID: "KR_6701", Build: &gameplayRecommendationBuild{SkillOrder: []string{"Q", "W", "E"}}},
			{Key: "specialist-1", ChampionID: champ_id, Position: "adc", PlayerName: "VnAce", TagLine: "KR1", PlayedAt: now.Add(-3 * time.Hour).UnixMilli(), TimelineSettled: true, runeMatchID: "KR_6702", Build: &gameplayRecommendationBuild{SkillOrder: []string{"Q", "W", "E"}}},
			{Key: "specialist-2", ChampionID: champ_id, Position: "adc", PlayerName: "VnAce", TagLine: "KR1", PlayedAt: now.Add(-4 * time.Hour).UnixMilli(), TimelineSettled: true, runeMatchID: "KR_6703", Build: &gameplayRecommendationBuild{SkillOrder: []string{"Q", "W", "E"}}},
		}
		provider.writeSpecialistRowsDisk(champ_id, "adc", "vnace#kr1", "puuid-vn1", seed_rows, false, now)

		var riot_refresh_calls atomic.Int32
		var p2_prefetch_calls atomic.Int32
		provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == opggMCPHost {
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
			if req.URL.Host == opggPageHost {
				return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "VnAce", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1400 LP", Games: "220", WinRate: 64},
					championTopPlayer{Name: "VnTwo", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1100 LP", Games: "150", WinRate: 58},
				))
			}
			if strings.Contains(req.URL.Path, "VnTwo") || strings.Contains(req.URL.Path, "puuid-vn2") {
				p2_prefetch_calls.Add(1)
				if strings.Contains(req.URL.Path, "/accounts/by-riot-id/") {
					return specialistTestResponse(req, http.StatusOK, `{"puuid":"puuid-vn2","gameName":"VnTwo","tagLine":"KR1"}`)
				}
				return specialistTestResponse(req, http.StatusOK, `[]`)
			}
			riot_refresh_calls.Add(1)
			switch {
			case strings.HasSuffix(req.URL.Path, "/ids"):
				return specialistTestResponse(req, http.StatusOK, `["KR_6700","KR_6701","KR_6702","KR_6703"]`)
			case strings.HasSuffix(req.URL.Path, "/timeline"):
				return specialistTestResponse(req, http.StatusOK, r334TestTimeline)
			case strings.Contains(req.URL.Path, "/matches/KR_6700"):
				return specialistTestResponse(req, http.StatusOK, r337MatchBody("KR_6700", "puuid-vn1", champ_id, 81, "adc", now.Add(-20*time.Minute).UnixMilli(), 1800))
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		})}

		test_app := r175App(t)
		test_app.riot = provider
		test_app.champions = provider.champions
		provider.champions.diag = test_app.recordDiagnostic

		// 未锁定命中磁盘：0 次 Riot 后台查新、0 次其他选手预取、backgroundPending=false。
		rec_u := httptest.NewRecorder()
		test_app.handleGameplaySpecialistRunes(rec_u, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=67&position=adc&progressive=1&complete=1&since=0&player=0&locked=0", nil))
		var resp_u struct {
			Runes             []gameplayRecommendationRune `json:"runes"`
			Pending           bool                         `json:"pending"`
			BackgroundPending bool                         `json:"backgroundPending"`
			Revision          int64                        `json:"revision"`
		}
		if err := json.Unmarshal(rec_u.Body.Bytes(), &resp_u); err != nil {
			t.Fatal(err)
		}
		if len(resp_u.Runes) != 3 || resp_u.Pending || resp_u.BackgroundPending {
			t.Fatalf("unlocked disk hit must return 3 rows with bgPending=false, got %+v", resp_u)
		}
		time.Sleep(80 * time.Millisecond)
		if riot_refresh_calls.Load() != 0 || p2_prefetch_calls.Load() != 0 {
			t.Fatalf("unlocked disk hit must not refresh or prefetch: refresh=%d prefetch=%d", riot_refresh_calls.Load(), p2_prefetch_calls.Load())
		}

		// 玩家锁定英雄（locked=1）：触发之前延后的磁盘后台查新与第 2 位选手预取，插入最新对局 KR_6700。
		rec_l := httptest.NewRecorder()
		test_app.handleGameplaySpecialistRunes(rec_l, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=67&position=adc&progressive=1&player=0&locked=1", nil))
		r281WaitUntil(t, "locked triggers deferred disk refresh and inserts KR_6700", func() bool {
			rec_p := httptest.NewRecorder()
			test_app.handleGameplaySpecialistRunes(rec_p, httptest.NewRequest(http.MethodGet,
				fmt.Sprintf("/api/gameplay/specialist-runes?championId=67&position=adc&progressive=1&complete=1&since=%d&player=0&locked=1", resp_u.Revision), nil))
			var rp struct {
				Runes             []gameplayRecommendationRune `json:"runes"`
				BackgroundPending bool                         `json:"backgroundPending"`
				Revision          int64                        `json:"revision"`
			}
			_ = json.Unmarshal(rec_p.Body.Bytes(), &rp)
			return !rp.BackgroundPending && rp.Revision > resp_u.Revision && len(rp.Runes) == 3 && rp.Runes[0].PlayedAt > seed_rows[0].PlayedAt
		})
		if riot_refresh_calls.Load() == 0 {
			t.Fatal("locking must trigger deferred disk refresh")
		}
	})

	t.Run("cross_champion_reuses_puuid_ids_detail_and_timeline", func(t *testing.T) {
		_, provider, _ := r266Embedded(t)
		t.Cleanup(provider.closeSpecialistState)

		match_ms := time.Now().Add(-30 * time.Minute).UnixMilli()
		provider.champions.mu.Lock()
		provider.champions.championMeta[81] = championMetadata{ID: 81, Slug: "ezreal", NameZH: "伊泽瑞尔"}
		provider.champions.championMeta[429] = championMetadata{ID: 429, Slug: "kalista", NameZH: "卡莉丝塔"}
		provider.champions.mu.Unlock()

		var acc_calls, ids_calls, detail_81_calls, detail_429_calls, tl_429_calls atomic.Int32
		provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == opggMCPHost {
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
			if req.URL.Host == opggPageHost {
				return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(
					championTopPlayer{Name: "SharedOTP", Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1200 LP", Games: "200", WinRate: 61},
				))
			}
			switch {
			case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
				acc_calls.Add(1)
				return specialistTestResponse(req, http.StatusOK, `{"puuid":"puuid-otp","gameName":"SharedOTP","tagLine":"KR1"}`)
			case strings.HasSuffix(req.URL.Path, "/ids"):
				ids_calls.Add(1)
				return specialistTestResponse(req, http.StatusOK, `["KR_5501","KR_5502"]`)
			case strings.Contains(req.URL.Path, "/matches/KR_5501") && !strings.HasSuffix(req.URL.Path, "/timeline"):
				detail_429_calls.Add(1)
				return specialistTestResponse(req, http.StatusOK, r337MatchBody("KR_5501", "puuid-otp", 429, 145, "adc", match_ms, 1800))
			case strings.Contains(req.URL.Path, "/matches/KR_5502") && !strings.HasSuffix(req.URL.Path, "/timeline"):
				detail_81_calls.Add(1)
				return specialistTestResponse(req, http.StatusOK, r337MatchBody("KR_5502", "puuid-otp", 81, 145, "adc", match_ms-60000, 1800))
			case strings.Contains(req.URL.Path, "/matches/KR_5501/timeline"):
				tl_429_calls.Add(1)
				return specialistTestResponse(req, http.StatusOK, r334TestTimeline)
			case strings.HasSuffix(req.URL.Path, "/timeline"):
				return specialistTestResponse(req, http.StatusOK, r334TestTimeline)
			default:
				return specialistTestResponse(req, http.StatusNotFound, `{}`)
			}
		})}

		test_app := r175App(t)
		test_app.riot = provider
		test_app.champions = provider.champions
		provider.champions.diag = test_app.recordDiagnostic

		// 先预热 KR_5501 的时间线缓存；再在英雄 81 上查看 SharedOTP（会读 KR_5501 发现是 429 并缓存详情+小索引，再读 KR_5502 出首条）。
		if _, err := provider.specialistMatchTimeline(context.Background(), "KR_5501", 1); err != nil {
			t.Fatalf("seed timeline failed: %v", err)
		}
		rec_81 := httptest.NewRecorder()
		test_app.handleGameplaySpecialistRunes(rec_81, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=81&position=adc&progressive=1&complete=1&player=0&locked=0", nil))

		// 随后把 asia 窗口额度耗尽到 100/100，切换到英雄 429（同选手 SharedOTP）：
		// 因 PUUID、/ids 列表、KR_5501 详情、KR_5501 时间线全部已在本地缓存，0 次上游请求即可直接出完整行！
		seedRiotAppWindow(provider, 100, 100, 120*time.Second, time.Now().Add(90*time.Second))
		rec_429 := httptest.NewRecorder()
		test_app.handleGameplaySpecialistRunes(rec_429, httptest.NewRequest(http.MethodGet,
			"/api/gameplay/specialist-runes?championId=429&position=adc&progressive=1&complete=1&player=0&locked=0", nil))
		var resp_429 struct {
			Runes []gameplayRecommendationRune `json:"runes"`
		}
		_ = json.Unmarshal(rec_429.Body.Bytes(), &resp_429)
		if len(resp_429.Runes) != 1 || resp_429.Runes[0].Build == nil || len(resp_429.Runes[0].Build.SkillOrder) == 0 {
			t.Fatalf("expected cached PUUID+ids+detail+timeline to produce 1 complete row for 429 even at 0 quota, got %+v", resp_429.Runes)
		}
		if acc_calls.Load() != 1 || ids_calls.Load() != 1 || detail_429_calls.Load() != 1 || tl_429_calls.Load() != 1 {
			t.Fatalf("expected 1 call each across both champions, got acc=%d ids=%d detail429=%d tl429=%d",
				acc_calls.Load(), ids_calls.Load(), detail_429_calls.Load(), tl_429_calls.Load())
		}
	})
}

type r350_six_hero_metrics struct {
	refill_attempt_count              int
	refill_filled_three_count         int
	asia_charged                      int32
	kr_charged                        int32
	direct_asia_charged               int32
	relay_asia_charged                int32
	direct_kr_charged                 int32
	relay_kr_charged                  int32
	post_recovery_direct_asia_charged int32
	post_recovery_direct_kr_charged   int32
	asia_429_count                    int32
	kr_429_count                      int32
	kr_status_probe_count             int32
	direct_dns_fail_count             int32
	direct_asia_remaining             int
	relay_asia_remaining              int
}

// run_r350_six_champions_habit_scenario 执行「连换 6 个无缓存英雄各看首人 5 秒再锁定第 6 个」的完整模拟，
// 使用真实 DNS 解析失败类型（net.OpError{Op:"dial", Err:*net.DNSError}），启用对位段位 kr 计数，
// 核查所有响应状态码与 JSON 解码，区分补齐尝试与实际满 3 条，并硬断言零 429、分桶隔离与路由恢复。
func run_r350_six_champions_habit_scenario(t *testing.T, scenario string, shared_same_key bool) r350_six_hero_metrics {
	t.Helper()
	key_store, provider, _ := r266Embedded(t)
	defer provider.closeSpecialistState()
	if shared_same_key {
		provider.shared_relay_key_mode = riot_shared_key_same
	} else {
		provider.shared_relay_key_mode = riot_shared_key_different
	}

	var clock_mu sync.Mutex
	start_clock := time.Now()
	cur_clock := start_clock
	now_fn := func() time.Time {
		clock_mu.Lock()
		defer clock_mu.Unlock()
		return cur_clock
	}
	advance_clock := func(delta time.Duration) {
		if delta <= 0 {
			return
		}
		clock_mu.Lock()
		cur_clock = cur_clock.Add(delta)
		clock_mu.Unlock()
	}
	key_store.now = now_fn
	provider.limitNow = now_fn
	provider.starterNow = now_fn
	riotRelays.now = now_fn
	riotRelays.mu.Lock()
	riotRelays.lastSuccess = start_clock
	riotRelays.mu.Unlock()
	for _, sample := range []time.Duration{120 * time.Millisecond, 140 * time.Millisecond, 160 * time.Millisecond} {
		riotRelays.recordTTFB(sample)
	}

	prev_emb := riotEmbeddedKey
	if scenario == "relay_only" {
		riotEmbeddedKey = func() string { return "" }
		key_store.mu.Lock()
		key_store.key = ""
		key_store.mu.Unlock()
	}
	defer func() { riotEmbeddedKey = prev_emb }()

	provider.limitSleep = func(ctx context.Context, delay time.Duration) error {
		if delay > 5*time.Second {
			return errThrottled
		}
		advance_clock(delay)
		return ctx.Err()
	}
	_ = provider.ensure_relay_provider()

	type champ_item struct {
		id   int64
		slug string
		name string
	}
	champs := make([]champ_item, 6)
	boards := make(map[string][]championTopPlayer, 6)
	player_matches := make(map[string][]string, 6)
	match_champ := make(map[string]int64, 30)
	match_owner := make(map[string]string, 30)
	var detail_hits sync.Map

	provider.champions.mu.Lock()
	for idx := 0; idx < 6; idx++ {
		cid := int64(301 + idx)
		slug := fmt.Sprintf("habitchamp%d", idx)
		name := fmt.Sprintf("习惯英雄%d", idx)
		champs[idx] = champ_item{id: cid, slug: slug, name: name}
		provider.champions.championMeta[int(cid)] = championMetadata{ID: int(cid), Slug: slug, NameZH: name}
		pname := fmt.Sprintf("HabitP%d", idx)
		puuid := fmt.Sprintf("puuid-habit-%d", idx)
		boards[slug] = []championTopPlayer{{Name: pname, Tagline: "KR1", Tier: "CHALLENGER 1", LP: "1100 LP", Games: "150", WinRate: 60}}
		mids := make([]string, 5)
		for m_idx := 0; m_idx < 5; m_idx++ {
			mid := fmt.Sprintf("KR_%d", 950000+idx*10+m_idx)
			mids[m_idx] = mid
			match_owner[mid] = puuid
			if m_idx == 0 || m_idx == 3 {
				match_champ[mid] = 999
			} else {
				match_champ[mid] = cid
			}
		}
		player_matches[puuid] = mids
	}
	provider.champions.mu.Unlock()

	var shared_asia_used atomic.Int32
	var shared_kr_used atomic.Int32
	var direct_asia_used atomic.Int32
	var relay_asia_used atomic.Int32
	var direct_kr_used atomic.Int32
	var relay_kr_used atomic.Int32
	var asia_req_count atomic.Int32
	var kr_req_count atomic.Int32
	var direct_asia_req atomic.Int32
	var relay_asia_req atomic.Int32
	var direct_kr_req atomic.Int32
	var relay_kr_req atomic.Int32
	var asia_charged_count atomic.Int32
	var kr_charged_count atomic.Int32
	var direct_asia_charged atomic.Int32
	var relay_asia_charged atomic.Int32
	var direct_kr_charged atomic.Int32
	var relay_kr_charged atomic.Int32
	var post_recovery_direct_asia_charged atomic.Int32
	var post_recovery_direct_kr_charged atomic.Int32
	var asia_429_count atomic.Int32
	var kr_429_count atomic.Int32
	var kr_status_probe_count atomic.Int32
	var direct_dns_fail_count atomic.Int32

	// 追踪异步对位段位回调完成集合与在途状态：由于 specialist_runes.go 先 Add 再启动 goroutine，
	// 进回调才递增的 inflight==0 并不代表已派发回调结束；须结合扫描完成信号、按 fixture+阶段核对
	// 本次应完成的 opp-<mid> 对位集合计数、后台重试与探测结束以及在途归零联合收敛。
	var opp_rank_mu sync.Mutex
	opp_rank_inflight := 0
	opp_rank_completed := make(map[string]int)
	opp_rank_changed := make(chan struct{})
	notify_opp_rank_changed_locked := func() {
		close(opp_rank_changed)
		opp_rank_changed = make(chan struct{})
	}
	snapshot_opp_rank_completed := func() map[string]int {
		opp_rank_mu.Lock()
		defer opp_rank_mu.Unlock()
		snap := make(map[string]int, len(opp_rank_completed))
		for k, v := range opp_rank_completed {
			snap[k] = v
		}
		return snap
	}
	hero_opp_puuid := func(idx, m_idx int) string {
		return fmt.Sprintf("opp-KR_%d", 950000+idx*10+m_idx)
	}
	has_detail_hit := func(idx, m_idx int) bool {
		mid := fmt.Sprintf("KR_%d", 950000+idx*10+m_idx)
		raw, ok := detail_hits.Load(mid)
		return ok && raw.(*atomic.Int32).Load() > 0
	}
	find_target_state := func(champion_id int64) *specialistTargetState {
		provider.specialistMu.Lock()
		defer provider.specialistMu.Unlock()
		for _, target := range provider.specialistTargets {
			if target != nil && target.championID == champion_id {
				return target
			}
		}
		return nil
	}
	wait_opp_rank_settled := func(stage_name string, champion_id int64, required_min map[string]int, wait_probe_done bool) {
		deadline_timer := time.NewTimer(3 * time.Second)
		defer deadline_timer.Stop()
		// 优先等待当前英雄正在进行的扫描协程退出，确保本轮所有 opponentRanks.add 已派发。
		if target := find_target_state(champion_id); target != nil {
			target.mu.Lock()
			var flight_done chan struct{}
			if len(target.players) > 0 && target.players[0] != nil && target.players[0].flight != nil {
				flight_done = target.players[0].flight.done
			}
			target.mu.Unlock()
			if flight_done != nil {
				select {
				case <-flight_done:
				case <-deadline_timer.C:
					t.Fatalf("scenario=%s shared=%v 阶段 %s 等待扫描协程结束超时", scenario, shared_same_key, stage_name)
				}
			}
		}
		for {
			opp_rank_mu.Lock()
			inflight := opp_rank_inflight
			missing := make([]string, 0, len(required_min))
			for puuid, want_min := range required_min {
				if opp_rank_completed[puuid] < want_min {
					missing = append(missing, fmt.Sprintf("%s(%d<%d)", puuid, opp_rank_completed[puuid], want_min))
				}
			}
			changed_ch := opp_rank_changed
			opp_rank_mu.Unlock()

			rank_retry_on := false
			if target := find_target_state(champion_id); target != nil {
				target.mu.Lock()
				if len(target.players) > 0 && target.players[0] != nil {
					rank_retry_on = target.players[0].rankRetryOn
				}
				target.mu.Unlock()
			}
			probing := false
			if wait_probe_done {
				key_store.mu.Lock()
				probing = key_store.probing
				key_store.mu.Unlock()
			}
			if inflight == 0 && len(missing) == 0 && !rank_retry_on && !probing {
				return
			}
			// 仅当只剩外部状态（rankRetryOn/probing）待收敛时使用短周期可停止定时器复查，避免死等。
			if inflight == 0 && len(missing) == 0 {
				recheck_timer := time.NewTimer(2 * time.Millisecond)
				select {
				case <-changed_ch:
					recheck_timer.Stop()
				case <-recheck_timer.C:
				case <-deadline_timer.C:
					recheck_timer.Stop()
					t.Fatalf("scenario=%s shared=%v 阶段 %s 等待收尾超时: inflight=%d missing=%v rank_retry_on=%v probing=%v",
						scenario, shared_same_key, stage_name, inflight, missing, rank_retry_on, probing)
				}
				continue
			}
			select {
			case <-changed_ch:
			case <-deadline_timer.C:
				t.Fatalf("scenario=%s shared=%v 阶段 %s 等待在途异步对位段位请求超时: inflight=%d missing=%v rank_retry_on=%v probing=%v",
					scenario, shared_same_key, stage_name, inflight, missing, rank_retry_on, probing)
			}
		}
	}

	// 锁定阶段事件同步：仅在 direct_down_30s 锁定第 6 人（t=30s）时，确保首个实际 Asia 详情先完成直连恢复，
	// 再放行并发候选 KR 段位回调，避免模拟零耗时下中转提前耗尽全部 Asia 请求；绝不阻塞探测本身。
	var in_lock_phase atomic.Bool
	var lock_wait_timeout_count atomic.Int32
	lock_first_asia_recovered := make(chan struct{})
	var lock_first_asia_recovered_once sync.Once
	signal_lock_first_asia_recovered := func() {
		lock_first_asia_recovered_once.Do(func() {
			close(lock_first_asia_recovered)
		})
	}

	match_base_ms := start_clock.Add(-time.Hour).UnixMilli()
	provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == opggMCPHost {
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
		if req.URL.Host == opggPageHost {
			for slug, roster := range boards {
				if strings.Contains(req.URL.Path, "/"+slug+"/") || strings.HasSuffix(req.URL.Path, "/"+slug) {
					return specialistTestResponse(req, http.StatusOK, specialistLeaderboardBody(roster...))
				}
			}
			return specialistTestResponse(req, http.StatusNotFound, `{}`)
		}
		is_relay := req.URL.Host == "relay.example"
		req_elapsed := now_fn().Sub(start_clock)
		if !is_relay && scenario == "direct_down_30s" && req_elapsed < 30*time.Second {
			direct_dns_fail_count.Add(1)
			return nil, r349_new_direct_dns_failure(req.URL.Hostname())
		}
		is_kr := strings.HasPrefix(req.URL.Host, "kr.") || strings.Contains(req.URL.Path, "/r/kr/")
		if is_kr {
			kr_req_count.Add(1)
			if is_relay {
				relay_kr_req.Add(1)
			} else {
				direct_kr_req.Add(1)
			}
		} else {
			asia_req_count.Add(1)
			if is_relay {
				relay_asia_req.Add(1)
			} else {
				direct_asia_req.Add(1)
			}
		}
		if strings.Contains(req.URL.Path, "/lol/status/v4/platform-data") {
			kr_status_probe_count.Add(1)
			return r206RelayResponse(http.StatusOK, []byte(`{"id":"KR","maintenances":[],"incidents":[]}`)), nil
		}

		// 按共享或独立额度桶统计各主机实际扣减（实扣）、恢复后直连与 429 限流次数。
		var used int32
		if is_kr {
			if shared_same_key {
				used = shared_kr_used.Add(1)
			} else if is_relay {
				used = relay_kr_used.Add(1)
			} else {
				used = direct_kr_used.Add(1)
			}
			if used > 100 {
				kr_429_count.Add(1)
				resp_429 := r206RelayResponse(http.StatusTooManyRequests, []byte(`{}`))
				resp_429.Header.Set("Retry-After", "60")
				resp_429.Header.Set("X-Rate-Limit-Type", "application")
				return resp_429, nil
			}
			kr_charged_count.Add(1)
			if is_relay {
				relay_kr_charged.Add(1)
			} else {
				direct_kr_charged.Add(1)
				if scenario == "direct_down_30s" && req_elapsed >= 30*time.Second {
					post_recovery_direct_kr_charged.Add(1)
				}
			}
		} else {
			if shared_same_key {
				used = shared_asia_used.Add(1)
			} else if is_relay {
				used = relay_asia_used.Add(1)
			} else {
				used = direct_asia_used.Add(1)
			}
			if used > 100 {
				asia_429_count.Add(1)
				resp_429 := r206RelayResponse(http.StatusTooManyRequests, []byte(`{}`))
				resp_429.Header.Set("Retry-After", "60")
				resp_429.Header.Set("X-Rate-Limit-Type", "application")
				return resp_429, nil
			}
			asia_charged_count.Add(1)
			if is_relay {
				relay_asia_charged.Add(1)
			} else {
				direct_asia_charged.Add(1)
				if scenario == "direct_down_30s" && req_elapsed >= 30*time.Second {
					post_recovery_direct_asia_charged.Add(1)
					if in_lock_phase.Load() {
						// 锁定阶段首个实际 Asia 详情已走直连到达，说明探测已恢复，立刻放行等待中的 KR 段位回调。
						signal_lock_first_asia_recovered()
					}
				}
			}
		}
		wrap_ok := func(body string) (*http.Response, error) {
			resp := r206RelayResponse(http.StatusOK, []byte(body))
			resp.Header.Set("X-App-Rate-Limit", "100:120,20:1")
			resp.Header.Set("X-App-Rate-Limit-Count", strconv.Itoa(int(used))+":120,1:1")
			return resp, nil
		}
		switch {
		case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"):
			return wrap_ok(`[{"queueType":"RANKED_SOLO_5x5","tier":"MASTER","rank":"I"}]`)
		case strings.Contains(req.URL.Path, "/accounts/by-riot-id/"):
			parts := strings.Split(req.URL.Path, "/accounts/by-riot-id/")
			gname := strings.Split(parts[1], "/")[0]
			var idx_num int
			_, _ = fmt.Sscanf(gname, "HabitP%d", &idx_num)
			puuid := fmt.Sprintf("puuid-habit-%d", idx_num)
			return wrap_ok(fmt.Sprintf(`{"puuid":%q,"gameName":%q,"tagLine":"KR1"}`, puuid, gname))
		case strings.HasSuffix(req.URL.Path, "/ids"):
			marker := "/by-puuid/"
			pos := strings.Index(req.URL.Path, marker)
			rest := req.URL.Path[pos+len(marker):]
			puuid := rest[:strings.Index(rest, "/")]
			raw, _ := json.Marshal(player_matches[puuid])
			return wrap_ok(string(raw))
		case strings.HasSuffix(req.URL.Path, "/timeline"):
			return wrap_ok(r334TestTimeline)
		case strings.Contains(req.URL.Path, "/matches/KR_950"):
			mid := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			ptr, _ := detail_hits.LoadOrStore(mid, &atomic.Int32{})
			ptr.(*atomic.Int32).Add(1)
			return wrap_ok(r337MatchBody(mid, match_owner[mid], match_champ[mid], 238, "mid", match_base_ms, 1800))
		default:
			return r206RelayResponse(http.StatusNotFound, []byte(`{}`)), nil
		}
	})}

	test_app := r175App(t)
	test_app.riot = provider
	test_app.champions = provider.champions
	provider.champions.diag = test_app.recordDiagnostic
	// 启用对位段位查询，确保六英雄模拟真实触发并统计 kr 主机请求与额度。
	provider.opponentRankScore = func(ctx context.Context, puuid string) rankScoreEntry {
		opp_rank_mu.Lock()
		opp_rank_inflight++
		notify_opp_rank_changed_locked()
		opp_rank_mu.Unlock()
		defer func() {
			opp_rank_mu.Lock()
			opp_rank_inflight--
			opp_rank_completed[puuid]++
			notify_opp_rank_changed_locked()
			opp_rank_mu.Unlock()
		}()
		if scenario == "direct_down_30s" && in_lock_phase.Load() {
			// 有上限地等待锁定阶段首个实际 Asia 详情触发恢复后再发出 KR 段位请求，不阻塞探测本身。
			// 严禁在异步回调中调用 t.Errorf，超时经原子计数回传主协程统一断言。
			wait_timer := time.NewTimer(3 * time.Second)
			select {
			case <-lock_first_asia_recovered:
				wait_timer.Stop()
			case <-ctx.Done():
				wait_timer.Stop()
				return rankScoreEntry{}
			case <-wait_timer.C:
				lock_wait_timeout_count.Add(1)
				return rankScoreEntry{}
			}
		}
		entries, err := provider.leagueEntries(ctx, puuid)
		if err != nil || len(entries) == 0 {
			return rankScoreEntry{}
		}
		return rankScoreEntry{known: true, tier: entries[0].Tier, division: entries[0].Rank}
	}

	refill_attempt_count := 0
	refill_filled_three_count := 0
	for idx, ch := range champs {
		base_url := fmt.Sprintf("/api/gameplay/specialist-runes?championId=%d&position=mid&progressive=1&complete=1&player=0&locked=0", ch.id)
		before_init := snapshot_opp_rank_completed()
		can_rank_init := provider.canQuerySpecialistOpponentRank(now_fn())
		rec := httptest.NewRecorder()
		test_app.handleGameplaySpecialistRunes(rec, httptest.NewRequest(http.MethodGet, base_url, nil))
		var resp struct {
			Runes                []gameplayRecommendationRune `json:"runes"`
			UnlockedSinglePaused bool                         `json:"unlockedSinglePaused"`
		}
		if err := r349_decode_specialist_json(rec, &resp); err != nil {
			t.Fatalf("scenario=%s shared=%v hero #%d decode: %v", scenario, shared_same_key, idx+1, err)
		}
		if len(resp.Runes) < 1 || resp.Runes[0].Build == nil || len(resp.Runes[0].Build.SkillOrder) == 0 {
			t.Fatalf("scenario=%s shared=%v hero #%d (%d) failed to show 1st complete row: %+v", scenario, shared_same_key, idx+1, ch.id, resp.Runes)
		}
		// 仅在首条有效对局（m_idx=1）确实被读详情且允许查对位段位时，才要求该对位完成计数 +1。
		init_required := make(map[string]int, 1)
		if has_detail_hit(idx, 1) && (resp.Runes[0].OpponentTier != "" || can_rank_init || provider.canQuerySpecialistOpponentRank(now_fn())) {
			p1 := hero_opp_puuid(idx, 1)
			init_required[p1] = before_init[p1] + 1
		}
		// 等待本轮已派发的异步对位段位请求全部完成，再推进模拟时钟 5 秒，避免时钟无条件瞬间超越在途请求。
		wait_opp_rank_settled(fmt.Sprintf("hero_%d_initial", idx+1), ch.id, init_required, false)
		// 停留补齐计时严格从首条完整行可见时刻（first_shown_sim）起算 5 秒，分别记录补齐尝试与实际满 3 条数。
		first_shown_sim := now_fn()
		dwell_due := r349_dwell_refill_due_at(first_shown_sim)
		advance_clock(dwell_due.Sub(now_fn()))
		if idx < 5 && resp.UnlockedSinglePaused {
			before_refill := snapshot_opp_rank_completed()
			can_rank_refill := provider.canQuerySpecialistOpponentRank(now_fn())
			rec_refill := httptest.NewRecorder()
			test_app.handleGameplaySpecialistRunes(rec_refill, httptest.NewRequest(http.MethodGet, base_url+"&refill=1", nil))
			var refill_resp struct {
				Runes []gameplayRecommendationRune `json:"runes"`
			}
			if err := r349_decode_specialist_json(rec_refill, &refill_resp); err != nil {
				t.Fatalf("scenario=%s shared=%v hero #%d refill decode: %v", scenario, shared_same_key, idx+1, err)
			}
			complete_rows := 0
			for _, row := range refill_resp.Runes {
				if row.Build != nil && len(row.Build.SkillOrder) > 0 {
					complete_rows++
				}
			}
			if complete_rows < 1 {
				t.Fatalf("scenario=%s shared=%v hero #%d refill returned empty complete rows", scenario, shared_same_key, idx+1)
			}
			refill_attempt_count++
			refill_required := make(map[string]int, 2)
			if complete_rows >= 3 {
				refill_filled_three_count++
				if can_rank_refill || provider.canQuerySpecialistOpponentRank(now_fn()) {
					for _, m_idx := range []int{2, 4} {
						if has_detail_hit(idx, m_idx) {
							p_opp := hero_opp_puuid(idx, m_idx)
							refill_required[p_opp] = before_refill[p_opp] + 1
						}
					}
				}
			}
			wait_opp_rank_settled(fmt.Sprintf("hero_%d_refill", idx+1), ch.id, refill_required, false)
		}
	}

	// 锁定第 6 个英雄（locked=1）：必须补满 3 条完整行，且不重复读已读过的对局。
	last_ch := champs[5]
	lock_url := fmt.Sprintf("/api/gameplay/specialist-runes?championId=%d&position=mid&progressive=1&complete=1&player=0&locked=1", last_ch.id)
	before_lock := snapshot_opp_rank_completed()
	can_rank_lock := provider.canQuerySpecialistOpponentRank(now_fn())
	rec_lock := httptest.NewRecorder()
	in_lock_phase.Store(true)
	test_app.handleGameplaySpecialistRunes(rec_lock, httptest.NewRequest(http.MethodGet, lock_url, nil))
	// 兜底释放锁定阶段同步信号，等待本轮锁定新增对位（m_idx=2,4，不拿未锁定旧结果充数）、探测结束及在途归零后再读账。
	signal_lock_first_asia_recovered()
	in_lock_phase.Store(false)
	lock_required := make(map[string]int, 2)
	if can_rank_lock || provider.canQuerySpecialistOpponentRank(now_fn()) {
		for _, m_idx := range []int{2, 4} {
			if has_detail_hit(5, m_idx) {
				p_opp := hero_opp_puuid(5, m_idx)
				lock_required[p_opp] = before_lock[p_opp] + 1
			}
		}
	}
	wait_opp_rank_settled("hero_6_lock_done", last_ch.id, lock_required, true)
	if lock_wait_timeout_count.Load() != 0 {
		t.Fatalf("scenario=%s shared=%v 锁定阶段等待首个 Asia 详情恢复直连超时: count=%d",
			scenario, shared_same_key, lock_wait_timeout_count.Load())
	}
	var lock_resp struct {
		Runes   []gameplayRecommendationRune `json:"runes"`
		Pending bool                         `json:"pending"`
	}
	if err := r349_decode_specialist_json(rec_lock, &lock_resp); err != nil {
		t.Fatalf("scenario=%s shared=%v lock 6th hero decode: %v", scenario, shared_same_key, err)
	}
	lock_complete_rows := 0
	for _, row := range lock_resp.Runes {
		if row.Build != nil && len(row.Build.SkillOrder) > 0 {
			lock_complete_rows++
		}
	}
	if len(lock_resp.Runes) != 3 || lock_complete_rows != 3 || lock_resp.Pending {
		t.Fatalf("scenario=%s shared=%v locking 6th hero must fill 3 complete rows, got rows=%d complete=%d pending=%v",
			scenario, shared_same_key, len(lock_resp.Runes), lock_complete_rows, lock_resp.Pending)
	}
	for m_idx := 0; m_idx < 5; m_idx++ {
		mid := fmt.Sprintf("KR_%d", 950050+m_idx)
		raw, ok := detail_hits.Load(mid)
		if !ok || raw.(*atomic.Int32).Load() != 1 {
			t.Fatalf("scenario=%s shared=%v 6th hero match %s hits=%v, want 1", scenario, shared_same_key, mid, raw)
		}
	}

	// 核对各主机请求与「实扣 + 429 + 探测」账目完全闭环。
	asia_charged := asia_charged_count.Load()
	kr_charged := kr_charged_count.Load()
	d_asia_charged := direct_asia_charged.Load()
	r_asia_charged := relay_asia_charged.Load()
	d_kr_charged := direct_kr_charged.Load()
	r_kr_charged := relay_kr_charged.Load()
	post_rec_d_asia := post_recovery_direct_asia_charged.Load()
	post_rec_d_kr := post_recovery_direct_kr_charged.Load()
	asia_429 := asia_429_count.Load()
	kr_429 := kr_429_count.Load()
	probes := kr_status_probe_count.Load()
	dns_errs := direct_dns_fail_count.Load()

	if asia_charged+asia_429 != asia_req_count.Load() {
		t.Fatalf("scenario=%s shared=%v asia accounting mismatch: req=%d charged=%d rate429=%d",
			scenario, shared_same_key, asia_req_count.Load(), asia_charged, asia_429)
	}
	if kr_charged+kr_429+probes != kr_req_count.Load() {
		t.Fatalf("scenario=%s shared=%v kr accounting mismatch: req=%d charged=%d rate429=%d probes=%d",
			scenario, shared_same_key, kr_req_count.Load(), kr_charged, kr_429, probes)
	}
	if d_asia_charged+r_asia_charged != asia_charged {
		t.Fatalf("scenario=%s shared=%v asia route split mismatch: total=%d d=%d r=%d",
			scenario, shared_same_key, asia_charged, d_asia_charged, r_asia_charged)
	}
	if d_kr_charged+r_kr_charged != kr_charged {
		t.Fatalf("scenario=%s shared=%v kr route split mismatch: total=%d d=%d r=%d",
			scenario, shared_same_key, kr_charged, d_kr_charged, r_kr_charged)
	}

	// 硬断言：零 429、启用 kr 计数、补齐尝试与实际满三条准确。
	if asia_429 != 0 || kr_429 != 0 {
		t.Fatalf("scenario=%s shared=%v must produce zero 429, got asia_429=%d kr_429=%d",
			scenario, shared_same_key, asia_429, kr_429)
	}
	if asia_charged <= 0 || kr_charged <= 0 {
		t.Fatalf("scenario=%s shared=%v must record non-zero asia and kr charges, got asia=%d kr=%d",
			scenario, shared_same_key, asia_charged, kr_charged)
	}
	if refill_attempt_count != 5 {
		t.Fatalf("scenario=%s shared=%v expected 5 dwell refill attempts, got %d",
			scenario, shared_same_key, refill_attempt_count)
	}
	want_filled_three := 3
	if !shared_same_key && scenario == "both_healthy" {
		want_filled_three = 5
	}
	if refill_filled_three_count != want_filled_three {
		t.Fatalf("scenario=%s shared=%v expected %d refills reaching 3 complete rows, got %d",
			scenario, shared_same_key, want_filled_three, refill_filled_three_count)
	}

	direct_asia_snap := provider.riotAppQuotaSnapshot(provider.clusterHost(), now_fn())
	relay_asia_snap := provider.ensure_relay_provider().riotAppQuotaSnapshot(provider.clusterHost(), now_fn())

	if shared_same_key {
		if asia_charged > 100 || kr_charged > 100 {
			t.Fatalf("scenario=%s shared single bucket per-host charged > 100: asia=%d kr=%d", scenario, asia_charged, kr_charged)
		}
		if shared_asia_used.Load() != asia_charged || shared_kr_used.Load() != kr_charged {
			t.Fatalf("scenario=%s shared bucket count mismatch: shared(asia=%d kr=%d) charged(asia=%d kr=%d)",
				scenario, shared_asia_used.Load(), shared_kr_used.Load(), asia_charged, kr_charged)
		}
		if direct_asia_used.Load() != 0 || relay_asia_used.Load() != 0 || direct_kr_used.Load() != 0 || relay_kr_used.Load() != 0 {
			t.Fatalf("scenario=%s shared mode must not charge independent buckets", scenario)
		}
	} else {
		if shared_asia_used.Load() != 0 || shared_kr_used.Load() != 0 {
			t.Fatalf("scenario=%s diff-key mode must not charge shared buckets", scenario)
		}
		if d_asia_charged > 100 || r_asia_charged > 100 || d_kr_charged > 100 || r_kr_charged > 100 {
			t.Fatalf("scenario=%s diff-key individual bucket exceeded 100: d_asia=%d r_asia=%d d_kr=%d r_kr=%d",
				scenario, d_asia_charged, r_asia_charged, d_kr_charged, r_kr_charged)
		}
		if scenario == "both_healthy" && direct_asia_snap.remaining >= relay_asia_snap.remaining {
			t.Fatalf("both_healthy diff-key must keep direct and relay local buckets separate, got direct_rem=%d relay_rem=%d",
				direct_asia_snap.remaining, relay_asia_snap.remaining)
		}
		if scenario == "direct_down_30s" && direct_asia_snap.remaining == relay_asia_snap.remaining {
			t.Fatalf("direct_down_30s diff-key must keep direct and relay local buckets separate, got direct_rem=%d relay_rem=%d",
				direct_asia_snap.remaining, relay_asia_snap.remaining)
		}
	}

	switch scenario {
	case "both_healthy":
		if dns_errs != 0 || d_asia_charged <= 0 || d_kr_charged <= 0 {
			t.Fatalf("both_healthy shared=%v expected zero dns error and direct traffic, got dns=%d d_asia=%d d_kr=%d",
				shared_same_key, dns_errs, d_asia_charged, d_kr_charged)
		}
	case "relay_only":
		if direct_asia_req.Load() != 0 || direct_kr_req.Load() != 0 || d_asia_charged != 0 || d_kr_charged != 0 || dns_errs != 0 {
			t.Fatalf("relay_only shared=%v must have zero direct traffic, got req(d_asia=%d d_kr=%d) charged(d_asia=%d d_kr=%d) dns=%d",
				shared_same_key, direct_asia_req.Load(), direct_kr_req.Load(), d_asia_charged, d_kr_charged, dns_errs)
		}
		if r_asia_charged <= 0 || r_kr_charged <= 0 {
			t.Fatalf("relay_only shared=%v expected relay traffic on asia and kr, got r_asia=%d r_kr=%d",
				shared_same_key, r_asia_charged, r_kr_charged)
		}
	case "direct_down_30s":
		if dns_errs <= 0 || r_asia_charged <= 0 || r_kr_charged <= 0 {
			t.Fatalf("direct_down_30s shared=%v expected dns failures and relay failover, got dns=%d r_asia=%d r_kr=%d",
				shared_same_key, dns_errs, r_asia_charged, r_kr_charged)
		}
		if probes <= 0 || post_rec_d_asia <= 0 || post_rec_d_kr <= 0 {
			t.Fatalf("direct_down_30s shared=%v expected probe and post-30s direct recovery on lock, got probes=%d post_rec_d_asia=%d post_rec_d_kr=%d",
				shared_same_key, probes, post_rec_d_asia, post_rec_d_kr)
		}
	}

	mode_label := "shared"
	if !shared_same_key {
		mode_label = "different_keys"
	}
	t.Logf("R350_HABIT_6HERO mode=%s scenario=%s all_6_shown=true last_locked_rows=%d refill_try=%d refill_full3=%d req(asia=%d kr=%d) charged(asia=%d[d=%d,r=%d] kr=%d[d=%d,r=%d]) post_rec_d(asia=%d kr=%d) probes=%d rem(d_asia=%d r_asia=%d) rate429(asia=%d kr=%d) dns_err=%d",
		mode_label, scenario, len(lock_resp.Runes), refill_attempt_count, refill_filled_three_count,
		asia_req_count.Load(), kr_req_count.Load(),
		asia_charged, d_asia_charged, r_asia_charged,
		kr_charged, d_kr_charged, r_kr_charged,
		post_rec_d_asia, post_rec_d_kr, probes,
		direct_asia_snap.remaining, relay_asia_snap.remaining,
		asia_429, kr_429, dns_errs)

	return r350_six_hero_metrics{
		refill_attempt_count:              refill_attempt_count,
		refill_filled_three_count:         refill_filled_three_count,
		asia_charged:                      asia_charged,
		kr_charged:                        kr_charged,
		direct_asia_charged:               d_asia_charged,
		relay_asia_charged:                r_asia_charged,
		direct_kr_charged:                 d_kr_charged,
		relay_kr_charged:                  r_kr_charged,
		post_recovery_direct_asia_charged: post_rec_d_asia,
		post_recovery_direct_kr_charged:   post_rec_d_kr,
		asia_429_count:                    asia_429,
		kr_429_count:                      kr_429,
		kr_status_probe_count:             probes,
		direct_dns_fail_count:             dns_errs,
		direct_asia_remaining:             direct_asia_snap.remaining,
		relay_asia_remaining:              relay_asia_snap.remaining,
	}
}

// Test_r350_p2_real_habit_six_champions_5s_dwell_then_lock_last 验证真实选人习惯：
// 共用单份 100/120s 额度与独立额度下，连换 6 个无缓存英雄，每个只看第 1 位、停留 5 秒（停留满 5s 且额度 >= 70 时照常补齐），再锁定第 6 个英雄：
// 三种网络情况下 6 位选手必须全部出来，且最后一个锁定后补满 3 条完整行（不重复读已读对局）。
func Test_r350_p2_real_habit_six_champions_5s_dwell_then_lock_last(t *testing.T) {
	shared_results := make(map[string]r350_six_hero_metrics, 3)
	for _, scenario := range []string{"both_healthy", "direct_down_30s", "relay_only"} {
		t.Run(scenario, func(t *testing.T) {
			shared_results[scenario] = run_r350_six_champions_habit_scenario(t, scenario, true)
		})
	}
	t.Run("different_keys", func(t *testing.T) {
		diff_results := make(map[string]r350_six_hero_metrics, 3)
		for _, scenario := range []string{"both_healthy", "direct_down_30s", "relay_only"} {
			t.Run(scenario, func(t *testing.T) {
				diff_results[scenario] = run_r350_six_champions_habit_scenario(t, scenario, false)
			})
		}
		// 跨组对照：双健康独立双桶实际满 3 条补齐数与实扣数均高于共享单桶，证明双桶确实分开。
		if shared_both, ok := shared_results["both_healthy"]; ok {
			diff_both := diff_results["both_healthy"]
			if diff_both.refill_filled_three_count <= shared_both.refill_filled_three_count ||
				diff_both.asia_charged <= shared_both.asia_charged ||
				diff_both.kr_charged <= shared_both.kr_charged {
				t.Fatalf("different_keys/both_healthy must outperform shared/both_healthy due to separate dual buckets: diff=%+v shared=%+v",
					diff_both, shared_both)
			}
		}
	})
}

// Test_r350_p2_direct_recovery_kr_probe_race_and_post_probe_switchback 独立对照验证直连 30 秒停用恢复边界的原始竞争情形：
// 1. t=30s 停用到期时由 KR 段位请求抢先触发单飞探测（/lol/status/v4/platform-data）；
// 2. 探测进行期间（probing=true），并发到达的 Asia 实际业务请求自动暂走中转且不重复探测；
// 3. 探测成功后，探测发起者自身请求与随后新发出的 Asia/KR 实际业务请求全部回切直连。
func Test_r350_p2_direct_recovery_kr_probe_race_and_post_probe_switchback(t *testing.T) {
	key_store, provider, _ := r266Embedded(t)
	defer provider.closeSpecialistState()
	provider.shared_relay_key_mode = riot_shared_key_same

	var clock_mu sync.Mutex
	start_clock := time.Now()
	cur_clock := start_clock
	now_fn := func() time.Time {
		clock_mu.Lock()
		defer clock_mu.Unlock()
		return cur_clock
	}
	advance_clock := func(delta time.Duration) {
		clock_mu.Lock()
		cur_clock = cur_clock.Add(delta)
		clock_mu.Unlock()
	}
	key_store.now = now_fn
	provider.limitNow = now_fn
	provider.starterNow = now_fn
	riotRelays.now = now_fn
	riotRelays.mu.Lock()
	riotRelays.lastSuccess = start_clock
	riotRelays.mu.Unlock()
	for _, sample := range []time.Duration{120 * time.Millisecond, 140 * time.Millisecond, 160 * time.Millisecond} {
		riotRelays.recordTTFB(sample)
	}
	_ = provider.ensure_relay_provider()

	var probe_count atomic.Int32
	var relay_asia_during_probe atomic.Int32
	var direct_asia_during_probe atomic.Int32
	var post_probe_direct_kr atomic.Int32
	var post_probe_direct_asia atomic.Int32
	var post_probe_relay_count atomic.Int32
	var in_probe_window atomic.Bool
	var after_probe_done atomic.Bool

	probe_entered := make(chan struct{}, 1)
	probe_release := make(chan struct{})
	var probe_release_once sync.Once
	release_probe := func() {
		probe_release_once.Do(func() { close(probe_release) })
	}

	match_base_ms := start_clock.Add(-time.Hour).UnixMilli()
	provider.champions.client = &http.Client{Transport: r196RoundTrip(func(req *http.Request) (*http.Response, error) {
		is_relay := req.URL.Host == "relay.example"
		is_kr := strings.HasPrefix(req.URL.Host, "kr.") || strings.Contains(req.URL.Path, "/r/kr/")
		req_elapsed := now_fn().Sub(start_clock)

		if !is_relay && req_elapsed < 30*time.Second {
			return nil, r349_new_direct_dns_failure(req.URL.Hostname())
		}
		if strings.Contains(req.URL.Path, "/lol/status/v4/platform-data") {
			probe_count.Add(1)
			select {
			case probe_entered <- struct{}{}:
			default:
			}
			// 有上限等待并发 Asia 请求在探测期间走中转完成后再返回探测成功。
			probe_wait_timer := time.NewTimer(3 * time.Second)
			select {
			case <-probe_release:
				probe_wait_timer.Stop()
			case <-probe_wait_timer.C:
			}
			return r206RelayResponse(http.StatusOK, []byte(`{"id":"KR","maintenances":[],"incidents":[]}`)), nil
		}

		if in_probe_window.Load() && !is_kr {
			if is_relay {
				relay_asia_during_probe.Add(1)
			} else {
				direct_asia_during_probe.Add(1)
			}
		}
		if after_probe_done.Load() {
			if is_relay {
				post_probe_relay_count.Add(1)
			} else if is_kr {
				post_probe_direct_kr.Add(1)
			} else {
				post_probe_direct_asia.Add(1)
			}
		}

		resp_ok := func(body string) (*http.Response, error) {
			resp := r206RelayResponse(http.StatusOK, []byte(body))
			resp.Header.Set("X-App-Rate-Limit", "100:120,20:1")
			resp.Header.Set("X-App-Rate-Limit-Count", "1:120,1:1")
			return resp, nil
		}
		switch {
		case strings.Contains(req.URL.Path, "/lol/league/v4/entries/by-puuid/"):
			return resp_ok(`[{"queueType":"RANKED_SOLO_5x5","tier":"MASTER","rank":"I"}]`)
		case strings.Contains(req.URL.Path, "/matches/KR_RACE_"):
			mid := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			return resp_ok(r337MatchBody(mid, "puuid-race-owner", 301, 238, "mid", match_base_ms, 1800))
		default:
			return r206RelayResponse(http.StatusNotFound, []byte(`{}`)), nil
		}
	})}

	// 阶段 1：t=0s 触发 3 次独立直连 DNS 失败，进入 30 秒网络停用。
	for seq := 1; seq <= 3; seq++ {
		var entries []riotLeagueEntry
		if err := provider.get(context.Background(), provider.platformHost(), fmt.Sprintf("/lol/league/v4/entries/by-puuid/trip-%d", seq), nil, &entries); err != nil {
			t.Fatalf("触发停用的第 %d 次请求回退中转失败: %v", seq, err)
		}
	}
	key_store.mu.Lock()
	nf_after_trip := key_store.networkFailures
	cooling_after_trip, reason_after_trip, rem_after_trip := embeddedRouteCooldownLocked(key_store, now_fn())
	key_store.mu.Unlock()
	if nf_after_trip != 3 || !cooling_after_trip || reason_after_trip != riotRouteReasonNetwork || rem_after_trip != 30*time.Second {
		t.Fatalf("期望 3 次独立失败后停用 30s，实际 nf=%d cooling=%v reason=%s rem=%v",
			nf_after_trip, cooling_after_trip, reason_after_trip, rem_after_trip)
	}

	// 阶段 2：推进至 t=30s 恢复点，由 KR 段位请求抢先探测；探测期间并发 Asia 业务请求应暂走中转。
	advance_clock(30 * time.Second)
	in_probe_window.Store(true)
	kr_probe_done := make(chan error, 1)
	go func() {
		var entries []riotLeagueEntry
		kr_probe_done <- provider.get(context.Background(), provider.platformHost(), "/lol/league/v4/entries/by-puuid/race-kr-probe", nil, &entries)
	}()
	// 统一兜底清理：任何提前 Fatal 路径均释放探测屏障并有限时收回 kr_probe_done；正常已读时不双读。
	kr_probe_drained := false
	defer func() {
		release_probe()
		if !kr_probe_drained {
			drain_timer := time.NewTimer(3 * time.Second)
			defer drain_timer.Stop()
			select {
			case <-kr_probe_done:
			case <-drain_timer.C:
			}
		}
	}()

	enter_timer := time.NewTimer(3 * time.Second)
	select {
	case <-probe_entered:
		enter_timer.Stop()
	case <-enter_timer.C:
		t.Fatal("t=30s KR 抢先探测未按预期进入 /lol/status/v4/platform-data")
	}

	// 确认探测进行中（probing=true），并发发起真实 Asia 详情请求，核对暂走中转。
	var concurrent_match riotMatch
	if err := provider.get(context.Background(), provider.clusterHost(), "/lol/match/v5/matches/KR_RACE_CONCURRENT", nil, &concurrent_match); err != nil {
		t.Fatalf("探测并发期间 Asia 请求走中转失败: %v", err)
	}
	if concurrent_match.Metadata.MatchID != "KR_RACE_CONCURRENT" {
		t.Fatalf("探测并发期间中转返回对局不匹配: %q", concurrent_match.Metadata.MatchID)
	}
	if relay_asia_during_probe.Load() != 1 || direct_asia_during_probe.Load() != 0 {
		t.Fatalf("探测进行中并发 Asia 请求应暂走中转而非直连: relay=%d direct=%d",
			relay_asia_during_probe.Load(), direct_asia_during_probe.Load())
	}

	// 放行探测返回成功，等待抢先探测的 KR 业务请求完成并回切直连。
	in_probe_window.Store(false)
	after_probe_done.Store(true)
	release_probe()
	done_timer := time.NewTimer(3 * time.Second)
	select {
	case err := <-kr_probe_done:
		done_timer.Stop()
		kr_probe_drained = true
		if err != nil {
			t.Fatalf("KR 抢先探测后自身业务请求失败: %v", err)
		}
	case <-done_timer.C:
		t.Fatal("等待 KR 抢先探测业务请求退出超时")
	}

	// 阶段 3：探测成功后，新的实际 Asia 与 KR 业务请求均应直接回切直连，不再走中转。
	var post_match riotMatch
	if err := provider.get(context.Background(), provider.clusterHost(), "/lol/match/v5/matches/KR_RACE_POST", nil, &post_match); err != nil {
		t.Fatalf("探测成功后新 Asia 业务请求失败: %v", err)
	}
	var post_entries []riotLeagueEntry
	if err := provider.get(context.Background(), provider.platformHost(), "/lol/league/v4/entries/by-puuid/race-kr-post", nil, &post_entries); err != nil {
		t.Fatalf("探测成功后新 KR 业务请求失败: %v", err)
	}

	key_store.mu.Lock()
	nf_after_recover := key_store.networkFailures
	cooling_after_recover, _, _ := embeddedRouteCooldownLocked(key_store, now_fn())
	key_store.mu.Unlock()
	if probe_count.Load() != 1 || nf_after_recover != 0 || cooling_after_recover {
		t.Fatalf("探测恢复状态异常: probes=%d nf=%d cooling=%v", probe_count.Load(), nf_after_recover, cooling_after_recover)
	}
	if post_probe_direct_asia.Load() != 1 || post_probe_direct_kr.Load() != 2 || post_probe_relay_count.Load() != 0 {
		t.Fatalf("探测成功后新实际业务未全部回切直连: direct_asia=%d direct_kr=%d relay=%d",
			post_probe_direct_asia.Load(), post_probe_direct_kr.Load(), post_probe_relay_count.Load())
	}
}
