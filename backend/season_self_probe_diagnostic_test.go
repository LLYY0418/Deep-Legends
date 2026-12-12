package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSeasonSelfProbeDiagnosticOmitsReasonOnSuccess(t *testing.T) {
	ok := seasonSelfProbeDiagnostic("career", 0, 3, 2, 1775889886204, 512, nil)
	if ok["failed"] != false {
		t.Fatalf("successful probe marked failed: %#v", ok)
	}
	if _, present := ok["reason"]; present {
		t.Fatalf("successful probe must not carry a failure reason: %#v", ok)
	}
	if ok["event"] != "season_self_source_probe" || ok["source"] != "career" || ok["matches"] != 3 || ok["added"] != 2 || ok["oldest_created_at"] != int64(1775889886204) || ok["bytes"] != 512 {
		t.Fatalf("probe fields changed: %#v", ok)
	}
	failed := seasonSelfProbeDiagnostic("history-1000", 3, 0, 0, 0, 0, errors.New("HTTP 404"))
	if failed["failed"] != true || failed["reason"] != "HTTP 404" {
		t.Fatalf("failed probe must keep its reason: %#v", failed)
	}
}

func TestT31SeasonSupplement404KeepsFlightLockWhileTransientErrorRetries(t *testing.T) {
	setupStore := func(t *testing.T, puuid string) (*localStore, string, string) {
		t.Helper()
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		season, _ := currentRankedSeason(time.Now())
		hash := store.accountHash(Summoner{PUUID: puuid})
		if _, err := store.saveSeasonStatsReported(seasonStatsCache{
			SchemaVersion:    seasonStatsCacheSchemaVersion,
			Source:           seasonStatsSource,
			Season:           season,
			AccountHash:      hash,
			CappedByUpstream: true,
		}); err != nil {
			t.Fatal(err)
		}
		return store, hash, season
	}

	runCareerCase := func(t *testing.T, careerStatus int, keepLock bool, wantAfterSecond int32) {
		t.Helper()
		puuid := "t31-season-supplement-puuid"
		store, hash, season := setupStore(t, puuid)

		var careerHits atomic.Int32
		var historyHits atomic.Int32
		var statusCode atomic.Int32
		statusCode.Store(int32(careerStatus))
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/lol-career-stats/") {
				careerHits.Add(1)
				http.Error(w, "status", int(statusCode.Load()))
				return
			}
			if strings.HasPrefix(r.URL.Path, "/lol-match-history/") {
				historyHits.Add(1)
				_, _ = w.Write([]byte(`{"games":{"games":[]}}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		client := &LCUClient{baseURL: server.URL, port: 22001, token: "fixture", http: server.Client(), region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
		flightKey := hash + "|" + season

		a := &app{storage: store, lcu: client, connected: true, summoner: Summoner{PUUID: puuid}}
		a.startSelfSeasonSupplement(client, gameplayReference{PlayerRef: puuid}, puuid, nil)
		r281WaitUntil(t, "first season supplement pass", func() bool {
			return careerHits.Load() == 3 && historyHits.Load() == 1
		})
		if keepLock {
			// 等待 goroutine 收尾后验证 404/405/501 未清掉会话锁。
			time.Sleep(30 * time.Millisecond)
			if !hasSeasonSupplementFlight(client, flightKey) {
				t.Fatalf("career status %d should keep client flight lock", careerStatus)
			}
		} else {
			// 临时 500 必须释放锁以便下次刷新重试。
			r281WaitUntil(t, "flight lock released after transient error", func() bool {
				return !hasSeasonSupplementFlight(client, flightKey)
			})
		}

		// 第二次触发同一客户端会话补充探测。
		a.startSelfSeasonSupplement(client, gameplayReference{PlayerRef: puuid}, puuid, nil)
		if keepLock {
			time.Sleep(30 * time.Millisecond)
		} else {
			r281WaitUntil(t, "second season supplement pass after transient error", func() bool {
				return careerHits.Load()+historyHits.Load() >= wantAfterSecond
			})
		}
		if got := careerHits.Load() + historyHits.Load(); got != wantAfterSecond {
			t.Fatalf("careerStatus=%d hits=%d (career=%d history=%d), want %d", careerStatus, got, careerHits.Load(), historyHits.Load(), wantAfterSecond)
		}

		// 重连新建 *LCUClient 不受旧客户端会话锁影响，应重新探测一次。
		if keepLock {
			client2 := &LCUClient{baseURL: server.URL, port: 22002, token: "fixture-2", http: server.Client(), region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
			a.mu.Lock()
			a.lcu = client2
			a.mu.Unlock()
			a.startSelfSeasonSupplement(client2, gameplayReference{PlayerRef: puuid}, puuid, nil)
			r281WaitUntil(t, "reconnected client runs fresh season supplement pass", func() bool {
				return careerHits.Load() == 6 && historyHits.Load() == 2
			})
		}
	}

	t.Run("career-stats 404不清锁避免重复请求", func(t *testing.T) {
		runCareerCase(t, http.StatusNotFound, true, 4)
	})
	t.Run("career-stats 405不清锁避免重复请求", func(t *testing.T) {
		runCareerCase(t, http.StatusMethodNotAllowed, true, 4)
	})
	t.Run("career-stats 501不清锁避免重复请求", func(t *testing.T) {
		runCareerCase(t, http.StatusNotImplemented, true, 4)
	})
	t.Run("career-stats 500临时错误清锁允许后续重试", func(t *testing.T) {
		runCareerCase(t, http.StatusInternalServerError, false, 8)
	})
	t.Run("history-1000 首次404不锁死并允许重试", func(t *testing.T) {
		puuid := "t31-season-history-404-puuid"
		store, hash, season := setupStore(t, puuid)

		var careerHits atomic.Int32
		var historyHits atomic.Int32
		var historyStatus atomic.Int32
		historyStatus.Store(http.StatusNotFound)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/lol-career-stats/") {
				careerHits.Add(1)
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			if strings.HasPrefix(r.URL.Path, "/lol-match-history/") {
				historyHits.Add(1)
				code := int(historyStatus.Load())
				if code != http.StatusOK {
					http.Error(w, "not ready", code)
					return
				}
				_, _ = w.Write([]byte(`{"games":{"games":[]}}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		client := &LCUClient{baseURL: server.URL, port: 22003, token: "fixture", http: server.Client(), region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
		flightKey := hash + "|" + season
		a := &app{storage: store, lcu: client, connected: true, summoner: Summoner{PUUID: puuid}}

		// 首次 history-1000 返回 404 时必须释放锁，不能因初期 404 锁死整会话。
		a.startSelfSeasonSupplement(client, gameplayReference{PlayerRef: puuid}, puuid, nil)
		r281WaitUntil(t, "first pass with history-1000 404", func() bool {
			return careerHits.Load() == 3 && historyHits.Load() == 1
		})
		r281WaitUntil(t, "flight lock released after history-1000 404", func() bool {
			return !hasSeasonSupplementFlight(client, flightKey)
		})

		// 第二次 history-1000 恢复 200 后正常完成并锁住本会话不再重复请求。
		historyStatus.Store(http.StatusOK)
		a.startSelfSeasonSupplement(client, gameplayReference{PlayerRef: puuid}, puuid, nil)
		r281WaitUntil(t, "second pass retries history-1000 successfully", func() bool {
			return careerHits.Load() == 6 && historyHits.Load() == 2
		})
		time.Sleep(30 * time.Millisecond)
		if !hasSeasonSupplementFlight(client, flightKey) {
			t.Fatal("successful retry should lock season supplement for this client")
		}
		a.startSelfSeasonSupplement(client, gameplayReference{PlayerRef: puuid}, puuid, nil)
		time.Sleep(30 * time.Millisecond)
		if historyHits.Load() != 2 {
			t.Fatalf("locked session should not retry history-1000 again, got %d", historyHits.Load())
		}
	})
}
