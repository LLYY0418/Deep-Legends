package main

import (
	"strings"
	"testing"
)

func TestT31ChampSelectSkipsGridAndSubsetWhenDisabledOrNotPicking(t *testing.T) {
	t.Run("未开选禁时跳过grid和subset轮询", func(t *testing.T) {
		v := newR200Fixture(t, `[136,75]`)
		s := v.r.currentWatch()
		g := s.ChampSelect.Groups["aram"]
		g.Ban.Enabled = false
		g.Pick.Enabled = false
		g.Bench.Enabled = true
		s.ChampSelect.Groups["aram"] = g
		v.r.apply(s)
		v.tick(t)
		v.tick(t)
		for _, path := range []string{
			champSelectAPI + "/all-grid-champions",
			"/help",
			champSelectSubsetPaths[0],
			champSelectAPI + "/pickable-champion-ids",
			champSelectAPI + "/bannable-champion-ids",
		} {
			if n := v.readCount(path); n != 0 {
				t.Fatalf("disabled ban/pick should skip %s, got %d reads", path, n)
			}
		}
	})

	t.Run("FINALIZATION阶段跳过grid和subset且备战席换人仍生效", func(t *testing.T) {
		v := newR200Fixture(t, `[136,75]`)
		v.benchSetup()
		v.session.AllowSubsetChampionPicks = true
		v.tick(t)
		if v.count() != 1 || !strings.HasSuffix(v.last().Path, "/13") {
			t.Fatalf("bench swap should still work in FINALIZATION: %+v", v.patches)
		}
		for _, path := range []string{
			champSelectAPI + "/all-grid-champions",
			"/help",
			champSelectSubsetPaths[0],
			champSelectAPI + "/pickable-champion-ids",
			champSelectAPI + "/bannable-champion-ids",
		} {
			if n := v.readCount(path); n != 0 {
				t.Fatalf("FINALIZATION should skip %s, got %d reads", path, n)
			}
		}
	})

	t.Run("非选人阶段完全跳过轮询", func(t *testing.T) {
		v := newR200Fixture(t, `[136,75]`)
		v.r.handleChampSelectPhase("InProgress")
		v.r.evaluateChampSelect(v.c, v.r.currentWatch().ChampSelect)
		v.mu.Lock()
		totalReads := len(v.reads)
		v.mu.Unlock()
		if totalReads != 0 {
			t.Fatalf("outside ChampSelect should perform 0 LCU reads, got %d", totalReads)
		}
	})

	t.Run("subset_probe仅首次变化或失败时记录", func(t *testing.T) {
		v := newR200Fixture(t, `[75,99]`)
		countSubsetProbes := func() int {
			v.mu.Lock()
			defer v.mu.Unlock()
			n := 0
			for _, e := range v.events {
				if e["event"] == "subset_probe" {
					n++
				}
			}
			return n
		}
		v.tick(t)
		v.tick(t)
		v.tick(t)
		if n := countSubsetProbes(); n != 1 {
			t.Fatalf("unchanged subset_probe should deduplicate to 1, got %d", n)
		}
		v.setReply(champSelectSubsetPaths[0], 200, `[75,99,101]`)
		v.tick(t)
		if n := countSubsetProbes(); n != 2 {
			t.Fatalf("changed subset_probe should record 2nd event, got %d", n)
		}
		v.setReply(champSelectSubsetPaths[0], 500, `{}`)
		v.tick(t)
		if n := countSubsetProbes(); n != 3 {
			t.Fatalf("failed subset_probe should record 3rd event, got %d", n)
		}
	})
}
