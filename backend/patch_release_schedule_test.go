package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func releaseTestTime(value string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", value, patchReleaseLocation)
	if err != nil {
		panic(err)
	}
	return t
}

func TestPatchReleaseScheduleOfficialTableAndMidnight(t *testing.T) {
	raw2026, err := os.ReadFile("patchnotes/release-schedule-2026-source.html")
	if err != nil {
		t.Fatal(err)
	}
	rows2026, err := parseOfficialPatchSchedule(raw2026)
	if err != nil {
		t.Fatal(err)
	}
	raw2027, err := os.ReadFile("patchnotes/release-schedule-2027-source.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw2027), "January 6, 2027 (Wednesday)") || !strings.Contains(string(raw2027), "November 22, 2027 (Monday)") {
		t.Fatal("2027 官方来源表缺少 27.01 周三或 27.23 周一注记")
	}
	rows2027, err := parseOfficialPatchSchedule(raw2027)
	if err != nil {
		t.Fatal(err)
	}
	// 逐项比对 2027 全年 24 个版本日期（27.01 到 27.24）。
	want2027 := []patchRelease{
		{Version: "27.01", Date: "2027-01-06"},
		{Version: "27.02", Date: "2027-01-26"},
		{Version: "27.03", Date: "2027-02-09"},
		{Version: "27.04", Date: "2027-02-23"},
		{Version: "27.05", Date: "2027-03-09"},
		{Version: "27.06", Date: "2027-03-23"},
		{Version: "27.07", Date: "2027-04-06"},
		{Version: "27.08", Date: "2027-04-20"},
		{Version: "27.09", Date: "2027-05-04"},
		{Version: "27.10", Date: "2027-05-18"},
		{Version: "27.11", Date: "2027-06-01"},
		{Version: "27.12", Date: "2027-06-15"},
		{Version: "27.13", Date: "2027-06-29"},
		{Version: "27.14", Date: "2027-07-20"},
		{Version: "27.15", Date: "2027-08-03"},
		{Version: "27.16", Date: "2027-08-17"},
		{Version: "27.17", Date: "2027-08-31"},
		{Version: "27.18", Date: "2027-09-14"},
		{Version: "27.19", Date: "2027-09-28"},
		{Version: "27.20", Date: "2027-10-12"},
		{Version: "27.21", Date: "2027-10-26"},
		{Version: "27.22", Date: "2027-11-09"},
		{Version: "27.23", Date: "2027-11-22"},
		{Version: "27.24", Date: "2027-12-07"},
	}
	if len(rows2027) != 24 || !reflect.DeepEqual(rows2027, want2027) {
		t.Fatalf("2027 官方来源表解析结果与预期不符: got=%+v", rows2027)
	}
	var json2027 struct {
		Releases []patchRelease `json:"releases"`
	}
	if err := json.Unmarshal(bundledPatchReleaseSchedule2027, &json2027); err != nil || !reflect.DeepEqual(json2027.Releases, want2027) {
		t.Fatalf("内置 release-schedule-2027.json 与 2027 官方来源表不一致: err=%v", err)
	}
	bundle := (&app{}).loadPatchReleaseState()
	wantMerged := mergePatchReleases(rows2026, rows2027)
	if len(rows2026) != 24 || len(bundle.Releases) != 48 || !reflect.DeepEqual(wantMerged, bundle.Releases) {
		t.Fatal("bundled dates differ from the verified 2026+2027 official tables")
	}
	state := &patchReleaseState{Releases: bundle.Releases, LastAttemptVersion: "26.21"}
	for _, tc := range []struct{ at, version, next string }{
		{"2026-11-04 23:59:59", "", "2026-11-05 00:00:00"},
		{"2026-11-05 00:00:00", "26.22", "2026-11-19 00:00:00"},
		{"2026-12-01 12:00:00", "26.23", "2026-12-10 00:00:00"},
		{"2026-12-31 23:59:59", "26.24", "2027-01-07 00:00:00"},
		{"2027-01-06 23:59:59", "26.24", "2027-01-07 00:00:00"},
		{"2027-01-07 00:00:00", "27.01", "2027-01-27 00:00:00"},
		{"2027-11-23 00:00:00", "27.23", "2027-12-08 00:00:00"},
	} {
		due, next := state.pending(releaseTestTime(tc.at))
		if due.Version != tc.version || !next.Equal(releaseTestTime(tc.next)) {
			t.Fatal(tc, due, next)
		}
	}
	// Wall-clock policy is Beijing even when the process/machine uses UTC.
	due, _ := state.pending(time.Date(2026, 11, 4, 16, 0, 0, 0, time.UTC))
	if due.Version != "26.22" {
		t.Fatal(due)
	}
	due2027, _ := state.pending(time.Date(2027, 1, 6, 16, 0, 0, 0, time.UTC))
	if due2027.Version != "27.01" {
		t.Fatal(due2027)
	}
	for _, bad := range [][]byte{[]byte("<html>blocked</html>"), []byte(strings.Replace(string(raw2026), "November 4, 2026", "February 30, 2026", 1)), []byte(strings.Replace(string(raw2027), "27.22", "27.21", 1))} {
		if _, err := parseOfficialPatchSchedule(bad); err == nil {
			t.Fatal("invalid/incomplete calendar accepted")
		}
	}
}

func TestPatchReleaseScheduleOnceAfterMissedTimeAndRestart(t *testing.T) {
	a := &app{storage: trackTestStore(t, &localStore{root: t.TempDir()})}
	state := a.loadPatchReleaseState()
	state.LastAttemptVersion = "26.20"
	var calendarCalls, refreshes atomic.Int64
	calendar := func() ([]patchRelease, error) { calendarCalls.Add(1); return nil, errors.New("offline") }
	refresh := func(at time.Time) {
		refreshes.Add(1)
		// The claim must already be durable even when network work fails.
		stored := a.loadPatchReleaseState()
		if stored.LastAttemptVersion != "26.21" || !stored.AttemptedAt.Equal(at) {
			t.Fatal(stored)
		}
	}
	now := releaseTestTime("2026-10-23 14:00:00")
	next := state.step(now, calendar, func() error { return a.savePatchReleaseState(state) }, refresh)
	if refreshes.Load() != 1 || calendarCalls.Load() != 1 || !next.Equal(releaseTestTime("2026-11-05 00:00:00")) {
		t.Fatal(refreshes.Load(), calendarCalls.Load(), next)
	}
	state = (&app{storage: a.storage}).loadPatchReleaseState()
	for _, offset := range []time.Duration{5 * time.Minute, time.Hour, 24 * time.Hour} {
		state.step(now.Add(offset), calendar, func() error { return a.savePatchReleaseState(state) }, refresh)
	}
	if refreshes.Load() != 1 || calendarCalls.Load() != 1 {
		t.Fatal("background retry/restart repeated networking", refreshes.Load(), calendarCalls.Load())
	}
	state.LastAttemptVersion = ""
	due, _ := state.pending(releaseTestTime("2026-12-25 12:00:00"))
	if due.Version != "26.24" {
		t.Fatal("must coalesce missed releases", due)
	}
}

func TestPatchReleaseScheduleRespectsPostponementAndNextYear(t *testing.T) {
	// 1) 验证 2026+2027 合并计划：尊重官网延期、跨年直接衔接 27.01，以及 2027 结束后跨入 2028 每日探测。
	state := (&app{}).loadPatchReleaseState()
	state.LastAttemptVersion = "26.21"
	updated := append([]patchRelease(nil), state.Releases...)
	for i := range updated {
		if updated[i].Version == "26.22" {
			updated[i].Date = "2026-11-06"
		}
	}
	var calls atomic.Int64
	var refreshes atomic.Int64
	calendar := func() ([]patchRelease, error) { calls.Add(1); return updated, nil }
	next := state.step(releaseTestTime("2026-11-05 00:00:00"), calendar, func() error { return nil }, func(time.Time) { refreshes.Add(1) })
	if refreshes.Load() != 0 || calls.Load() != 1 || !next.Equal(releaseTestTime("2026-11-07 00:00:00")) {
		t.Fatal(refreshes.Load(), calls.Load(), next)
	}
	state.step(releaseTestTime("2026-11-07 00:00:00"), calendar, func() error { return nil }, func(time.Time) { refreshes.Add(1) })
	if refreshes.Load() != 1 {
		t.Fatal(refreshes.Load())
	}

	// 26.24 完成后跨年进入 2027：已内置 27.01（2027-01-06），元旦不触发无意义轮询，直接等待 2027-01-07 00:00。
	state.LastAttemptVersion = "26.24"
	callsBefore2027 := calls.Load()
	next = state.step(releaseTestTime("2027-01-01 00:00:00"), calendar, func() error { return nil }, func(time.Time) { refreshes.Add(1) })
	if !next.Equal(releaseTestTime("2027-01-07 00:00:00")) || calls.Load() != callsBefore2027 || refreshes.Load() != 1 {
		t.Fatal(next, calls.Load(), refreshes.Load())
	}
	// 若官网将 27.01 延期至 2027-01-07，2027-01-07 00:00 仅顺延至次日零点，不提前刷新。
	calendar = func() ([]patchRelease, error) {
		calls.Add(1)
		return []patchRelease{{Version: "27.01", Date: "2027-01-07"}}, nil
	}
	next = state.step(releaseTestTime("2027-01-07 00:00:00"), calendar, func() error { return nil }, func(time.Time) { refreshes.Add(1) })
	if !next.Equal(releaseTestTime("2027-01-08 00:00:00")) || refreshes.Load() != 1 {
		t.Fatal(next, refreshes.Load())
	}
	state.step(releaseTestTime("2027-01-08 00:00:00"), calendar, func() error { return nil }, func(time.Time) { refreshes.Add(1) })
	if refreshes.Load() != 2 || state.LastAttemptVersion != "27.01" {
		t.Fatal(state, refreshes.Load())
	}

	// 27.24 完成后跨入 2028：2028 表未内置，断网时按天探测，恢复后读取 28.01。
	state.LastAttemptVersion = "27.24"
	offline2028 := func() ([]patchRelease, error) { calls.Add(1); return nil, errors.New("offline") }
	next = state.step(releaseTestTime("2028-01-01 00:00:00"), offline2028, func() error { return nil }, func(time.Time) { refreshes.Add(1) })
	if !next.Equal(releaseTestTime("2028-01-02 00:00:00")) || refreshes.Load() != 2 {
		t.Fatal(next, refreshes.Load())
	}
	calendar2028 := func() ([]patchRelease, error) {
		calls.Add(1)
		return []patchRelease{{Version: "28.01", Date: "2028-01-05"}}, nil
	}
	next = state.step(releaseTestTime("2028-01-02 00:00:00"), calendar2028, func() error { return nil }, func(time.Time) { refreshes.Add(1) })
	if !next.Equal(releaseTestTime("2028-01-06 00:00:00")) || refreshes.Load() != 2 {
		t.Fatal(next, refreshes.Load())
	}

	// 2) 独立验证 2026 单年表跨年到 2027 的行为（仅含 2026 日期时，2027-01-01 才探测官网新表）。
	var only2026 struct {
		Releases []patchRelease `json:"releases"`
	}
	if err := json.Unmarshal(bundledPatchReleaseSchedule2026, &only2026); err != nil {
		t.Fatal(err)
	}
	singleYear := &patchReleaseState{Schema: 1, Releases: only2026.Releases, LastAttemptVersion: "26.24"}
	var singleCalls, singleRefreshes atomic.Int64
	next = singleYear.step(releaseTestTime("2026-12-10 00:00:00"), func() ([]patchRelease, error) {
		singleCalls.Add(1)
		return nil, nil
	}, func() error { return nil }, func(time.Time) { singleRefreshes.Add(1) })
	if !next.Equal(releaseTestTime("2027-01-01 00:00:00")) || singleCalls.Load() != 0 {
		t.Fatal(next, singleCalls.Load())
	}
	next = singleYear.step(releaseTestTime("2027-01-01 00:00:00"), func() ([]patchRelease, error) {
		singleCalls.Add(1)
		return []patchRelease{{Version: "27.01", Date: "2027-01-06"}}, nil
	}, func() error { return nil }, func(time.Time) { singleRefreshes.Add(1) })
	if !next.Equal(releaseTestTime("2027-01-07 00:00:00")) || singleCalls.Load() != 1 || singleRefreshes.Load() != 0 {
		t.Fatal(next, singleCalls.Load(), singleRefreshes.Load())
	}
}

func TestPatchReleaseScheduleSaveFailureDoesNotRunNetworkRefresh(t *testing.T) {
	state := (&app{}).loadPatchReleaseState()
	state.CalendarChecked = "26.21@2026-10-21"
	state.step(releaseTestTime("2026-10-23 00:00:00"), func() ([]patchRelease, error) { t.Fatal("unexpected calendar request"); return nil, nil }, func() error { return errors.New("disk full") }, func(time.Time) { t.Fatal("refresh without durable claim") })
}

func TestMayhemReleaseBoundaryRefreshesMemoryAndDiskPreservingFallback(t *testing.T) {
	for _, disk := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory", true: "disk"}[disk], func(t *testing.T) {
			store := trackTestStore(t, &localStore{root: t.TempDir()})
			cache := newChampionDataCache(store)
			if err := os.MkdirAll(cache.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			now := releaseTestTime("2026-11-04 23:59:00")
			cache.now = func() time.Time { return now }
			key := "v2|opgg-rsc|aram-mayhem|jinx"
			other := "v2|opgg-rsc|arena|jinx"
			for _, k := range []string{key, other} {
				_, err := cache.load(context.Background(), k, 6*time.Hour, 24*time.Hour, true, func(context.Context) ([]byte, error) { return []byte("old-success"), nil })
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := cache.flushDisk(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := cache.readDisk(key); err != nil {
				t.Fatalf("test seed not persisted: %v; migration: %v", err, cache.migrationErr)
			}
			if disk {
				cache = newChampionDataCache(store)
				cache.now = func() time.Time { return now }
			}
			now = releaseTestTime("2026-11-05 00:00:00")
			cache.setMayhemReleaseBoundary(now)
			var calls atomic.Int64
			data, err := cache.load(context.Background(), key, 6*time.Hour, 24*time.Hour, true, func(context.Context) ([]byte, error) { calls.Add(1); return nil, errors.New("offline") })
			if err != nil || string(data) != "old-success" || calls.Load() != 1 {
				t.Fatal(string(data), err, calls.Load())
			}
			_, err = cache.load(context.Background(), other, 6*time.Hour, 24*time.Hour, true, func(context.Context) ([]byte, error) { t.Fatal("unrelated Arena cache expired"); return nil, nil })
			if err != nil {
				t.Fatal(err)
			}
			data, err = cache.load(context.Background(), key, 6*time.Hour, 24*time.Hour, true, func(context.Context) ([]byte, error) { calls.Add(1); return []byte("new-success"), nil })
			if err != nil || string(data) != "new-success" || calls.Load() != 2 {
				t.Fatal(string(data), err, calls.Load())
			}
			_, err = cache.load(context.Background(), key, 6*time.Hour, 24*time.Hour, true, func(context.Context) ([]byte, error) { t.Fatal("new version fetched again"); return nil, nil })
			if err != nil {
				t.Fatal(err)
			}
			if err := cache.flushDisk(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPatchReleaseScheduleBadStateKeepsBundledCalendar(t *testing.T) {
	a := &app{storage: trackTestStore(t, &localStore{root: t.TempDir()})}
	for _, raw := range [][]byte{[]byte("broken"), []byte(`{"schema":1,"releases":[{"version":"26.22","date":"2026-02-30"}]}`)} {
		if err := writeLocalStoreFile(a.storage, patchReleaseStateFile, raw); err != nil {
			t.Fatal(err)
		}
		if got := a.loadPatchReleaseState(); len(got.Releases) != 48 || got.LastAttemptVersion != "" {
			t.Fatal(got)
		}
	}
	raw, err := json.Marshal(a.loadPatchReleaseState())
	if err != nil || !strings.Contains(string(raw), "2026-11-04") || !strings.Contains(string(raw), "2027-01-06") || !strings.Contains(string(raw), "2027-12-07") {
		t.Fatal(err)
	}
}

// 验证旧版仅含 2026 日期的本地缓存升级后自动合并内置 2027 计划，并保留旧缓存中的延期日期与执行状态。
func TestPatchReleaseScheduleOld2026CacheMerges2027AndCoalescesMissed(t *testing.T) {
	a := &app{storage: trackTestStore(t, &localStore{root: t.TempDir()})}
	var only2026 struct {
		Releases []patchRelease `json:"releases"`
	}
	if err := json.Unmarshal(bundledPatchReleaseSchedule2026, &only2026); err != nil {
		t.Fatal(err)
	}
	for i := range only2026.Releases {
		if only2026.Releases[i].Version == "26.22" {
			only2026.Releases[i].Date = "2026-11-06"
		}
	}
	oldCache := patchReleaseState{
		Schema:             1,
		Releases:           only2026.Releases,
		LastAttemptVersion: "26.24",
		AttemptedAt:        releaseTestTime("2026-12-10 00:00:05"),
		CalendarChecked:    "26.24@2026-12-09",
	}
	raw, err := json.Marshal(oldCache)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeLocalStoreFile(a.storage, patchReleaseStateFile, raw); err != nil {
		t.Fatal(err)
	}
	loaded := a.loadPatchReleaseState()
	if len(loaded.Releases) != 48 || loaded.LastAttemptVersion != "26.24" {
		t.Fatalf("旧缓存合并 2027 计划异常: len=%d last=%s", len(loaded.Releases), loaded.LastAttemptVersion)
	}
	foundPostponed2622 := false
	for _, row := range loaded.Releases {
		if row.Version == "26.22" && row.Date == "2026-11-06" {
			foundPostponed2622 = true
		}
	}
	if !foundPostponed2622 {
		t.Fatal("旧缓存中已记录的 26.22 延期日期未保留")
	}
	// 跨过多个 2027 版本后重启，仅补跑最近一个未尝试版本（27.03）。
	due, next := loaded.pending(releaseTestTime("2027-02-15 12:00:00"))
	if due.Version != "27.03" || !next.Equal(releaseTestTime("2027-02-24 00:00:00")) {
		t.Fatalf("跨多版本补跑未收敛到最近一次: due=%+v next=%v", due, next)
	}
}
