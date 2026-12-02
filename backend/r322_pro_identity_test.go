package main

import (
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestR322LadderDirectoryIdentities(t *testing.T) {
	member := func(team int, nick, account string) opggProMember {
		return proFixtureMember(team, nick, nick, proFixtureAccount(account, "id-"+account, "", 0, 0))
	}
	kt := opggProTeam{ID: 1111, ShortName: "KT", Name: "KT Rolster"}
	kt.Members = []opggProMember{member(kt.ID, "Directory", "Main"), member(kt.ID, "Coach", "Coach"), member(kt.ID, "Staff", "Staff"), member(385, "Wrong", "Wrong"), member(kt.ID, "", "Empty"), member(kt.ID, "A", "Conflict"), member(kt.ID, "B", "Conflict"), member(kt.ID, "A", "Priority"), member(kt.ID, "B", "Priority")}
	kt.Members[1].Position = "HEAD COACH"
	kt.Members[2].Authority = "STREAMER"
	second := opggProTeam{ID: 1112, Name: "KT Academy", Members: []opggProMember{member(1112, "Junior", "Junior")}}
	reviewed := opggProTeam{ID: 385, Name: "T1", Members: []opggProMember{proFixtureMember(385, "Faker", "이상혁", proFixtureAccount("Priority", "id-Priority", "", 0, 0))}}
	for _, teams := range [][]opggProTeam{{kt, second, reviewed}, {reviewed, second, kt}} {
		a := new(app)
		a.proPlayers.teams = teams
		index := a.proIdentitySnapshot()
		for _, tc := range []struct {
			account, team, name string
			secondary           bool
		}{
			{"Main", "KT", "Directory", false}, {"Junior", "KT Academy", "Junior", true}, {"Priority", "T1", "Faker", false},
			{"Coach", "", "", false}, {"Staff", "", "", false}, {"Wrong", "", "", false}, {"Empty", "", "", false}, {"Conflict", "", "", false}} {
			row := ladderDisplay(ladderSourceRow{ladderRow: ladderRow{GameName: tc.account, TagLine: "KR1"}, OPGGPro: tc.team == ""}, index)
			if !row.ProMark {
				t.Fatalf("missing pro mark for %s", tc.account)
			}
			if tc.team == "" {
				if row.ProPlayer != nil {
					t.Fatalf("unexpected badge for %s", tc.account)
				}
				continue
			}
			if row.ProPlayer == nil || *row.ProPlayer != (ladderProPlayer{Team: tc.team, Name: tc.name, Secondary: tc.secondary}) {
				t.Fatalf("%s: badge=%+v", tc.account, row.ProPlayer)
			}
		}
	}
}

func TestR322ProIdentityStaleRefresh(t *testing.T) {
	for _, age := range []time.Duration{30 * time.Hour, 8 * 24 * time.Hour, 0} {
		t.Run(age.String(), func(t *testing.T) {
			var calls atomic.Int32
			entered := make(chan struct{}, 16)
			release := make(chan struct{})
			a := newProMockApp(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == proPlayersPath {
					calls.Add(1)
					entered <- struct{}{}
					<-release
				}
				return nil, errors.New("offline")
			})
			if age > 0 {
				a.proPlayers.fetchedAt = time.Now().Add(-age)
				a.proPlayers.teams = []opggProTeam{{ID: 1111, Name: "KT", Members: []opggProMember{proFixtureMember(1111, "Test", "Test", proFixtureAccount("Main", "main", "", 0, 0))}}}
			}
			var wg sync.WaitGroup
			for range 20 {
				wg.Add(1)
				go func() { defer wg.Done(); a.refreshProIdentityIfNeeded() }()
			}
			wg.Wait()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("directory refresh did not start")
			}
			hasBadge := a.proIdentitySnapshot().byKey["name:main#kr1"] != nil
			close(release)
			if hasBadge != (age == 30*time.Hour) {
				t.Fatalf("age=%s badge=%t", age, hasBadge)
			}
			r281RequireProgress(t, "refresh did not settle", func() (bool, int, string) {
				a.proPlayers.mu.Lock()
				defer a.proPlayers.mu.Unlock()
				return !a.proPlayers.updating && !a.proPlayers.identityRefreshing && a.proPlayers.flight == nil, 1, fmt.Sprint(calls.Load())
			})
			a.refreshProIdentityIfNeeded()
			if calls.Load() != 1 {
				t.Fatalf("refresh count %d", calls.Load())
			}
		})
	}
}

func TestR322ProIdentityProfileRefreshDoesNotRenewDirectoryOnDisk(t *testing.T) {
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	a := &app{storage: store}
	a.restoreProSnapshot()
	oldDirectory := time.Now().Add(-8 * 24 * time.Hour)
	a.proPlayers.mu.Lock()
	a.proPlayers.teams = []opggProTeam{{ID: 1111, Name: "KT", Members: []opggProMember{proFixtureMember(1111, "Directory", "Directory", proFixtureAccount("Main", "main", "", 0, 0))}}}
	a.proPlayers.directoryFetchedAt = &oldDirectory
	a.proPlayers.fetchedAt = time.Now()
	a.persistProSnapshotLocked()
	a.proPlayers.mu.Unlock()
	r274Flush(t, a.proPlayers.disk)
	reboot := &app{storage: store}
	if !reboot.restoreProSnapshot() || reboot.proPlayers.directoryTime().Sub(oldDirectory) != 0 {
		t.Fatal("lost directory timestamp")
	}
	if reboot.proIdentitySnapshot().byKey["name:main#kr1"] != nil {
		t.Fatal("a scoped refresh extended the directory identity window")
	}
}
