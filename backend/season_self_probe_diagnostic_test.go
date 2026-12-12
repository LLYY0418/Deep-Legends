package main

import (
	"errors"
	"fmt"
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
	runCase := func(t *testing.T, careerStatus int, wantAfterSecond int32) {
		t.Helper()
		store := trackTestStore(t, &localStore{root: t.TempDir()})
		puuid := "t31-season-supplement-puuid"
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

		var careerHits atomic.Int32
		var historyHits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/lol-career-stats/") {
				careerHits.Add(1)
				http.Error(w, "status", careerStatus)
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

		client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client(), region: "TENCENT", rsoPlatform: "HN1", platformProbe: true}
		flightKey := fmt.Sprintf("%p|%s|%s", client, hash, season)
		t.Cleanup(func() { seasonSupplementFlights.Delete(flightKey) })

		a := &app{storage: store, lcu: client, connected: true, summoner: Summoner{PUUID: puuid}}
		a.startSelfSeasonSupplement(client, gameplayReference{PlayerRef: puuid}, puuid, nil)
		r281WaitUntil(t, "first season supplement pass", func() bool {
			return careerHits.Load() == 3 && historyHits.Load() == 1
		})
		if careerStatus == http.StatusNotFound {
			// 等待 goroutine 收尾后验证 404 未清掉会话锁。
			time.Sleep(30 * time.Millisecond)
			if _, exists := seasonSupplementFlights.Load(flightKey); !exists {
				t.Fatal("404 should keep seasonSupplementFlights lock")
			}
		} else {
			// 临时 500 必须释放锁以便下次刷新重试。
			r281WaitUntil(t, "flight lock released after 500", func() bool {
				_, exists := seasonSupplementFlights.Load(flightKey)
				return !exists
			})
		}

		// 第二次触发同一客户端会话补充探测。
		a.startSelfSeasonSupplement(client, gameplayReference{PlayerRef: puuid}, puuid, nil)
		if careerStatus == http.StatusNotFound {
			time.Sleep(30 * time.Millisecond)
		} else {
			r281WaitUntil(t, "second season supplement pass after transient error", func() bool {
				return careerHits.Load()+historyHits.Load() >= wantAfterSecond
			})
		}
		if got := careerHits.Load() + historyHits.Load(); got != wantAfterSecond {
			t.Fatalf("careerStatus=%d hits=%d (career=%d history=%d), want %d", careerStatus, got, careerHits.Load(), historyHits.Load(), wantAfterSecond)
		}
	}

	t.Run("404不清锁避免重复请求", func(t *testing.T) {
		runCase(t, http.StatusNotFound, 4)
	})
	t.Run("500临时错误清锁允许后续重试", func(t *testing.T) {
		runCase(t, http.StatusInternalServerError, 8)
	})
}
