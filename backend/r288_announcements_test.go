package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
)

var r288SampleAnnouncements = []byte(`[{"id":"sample-evening-notice","revision":"1","popup":true,"title":"示例公告","summary":"摘要","content":"从每晚**21**点左右开始维护。","images":[],"publishedAt":"2026-10-14T00:00:00+08:00","updatedAt":"2026-10-19T00:00:00+08:00"}]`)

func TestR288AnnouncementV2AndLegacyFallback(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(map[bool]string{false: "v2", true: "legacy"}[fallback], func(t *testing.T) {
			var callsMu sync.Mutex
			var calls []string
			client := &http.Client{Transport: updateRoundTrip(func(r *http.Request) (*http.Response, error) {
				callsMu.Lock()
				calls = append(calls, r.URL.String())
				callsMu.Unlock()
				if fallback && strings.HasSuffix(r.URL.Path, "announcements.v2.json") {
					return updateResponse(404, nil), nil
				}
				return updateResponse(200, r288SampleAnnouncements), nil
			})}
			_, list, err := fetchAnnouncementDocument(context.Background(), client)
			if err != nil || len(list) == 0 {
				t.Fatalf("%v %#v", err, list)
			}
			callsMu.Lock()
			gotCalls := append([]string(nil), calls...)
			callsMu.Unlock()
			if !strings.HasSuffix(gotCalls[0], "announcements.v2.json") {
				t.Fatalf("v2 not preferred: %v", gotCalls)
			}
			if fallback && !strings.HasSuffix(gotCalls[len(gotCalls)-1], "announcements.json") {
				t.Fatalf("no legacy fallback: %v", gotCalls)
			}
			if !fallback && len(gotCalls) != 1 {
				t.Fatalf("unexpected requests: %v", gotCalls)
			}
		})
	}
}

func TestR288AnnouncementSameRevisionReplacesOldBody(t *testing.T) {
	list, err := decodeAnnouncements(r288SampleAnnouncements)
	if err != nil {
		t.Fatal(err)
	}
	old := list[0]
	old.Content = "近期晚间时段"
	old.UpdatedAt = "2026-10-14T00:00:00+08:00"
	for _, pair := range [][2][]announcement{{list, {old}}, {{old}, list}} {
		got := mergeAnnouncements(pair[0], pair[1])
		if len(got) != 1 || got[0].Revision != "1" || !strings.Contains(got[0].Content, "从每晚**21**点左右") {
			t.Fatalf("stale body %#v", got)
		}
	}
}
