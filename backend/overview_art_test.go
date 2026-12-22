package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOverviewBackgroundLocalCacheByPUUID(t *testing.T) {
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	a := &app{storage: store}

	want := gameplayPlayer{
		BackgroundSkinID:     103001,
		BackgroundSkinName:   "高丽风情 阿狸",
		BackgroundSource:     "gtimg",
		BackgroundPath:       gtimgSkinArtworkPrefix + "103001.jpg",
		BackgroundPosterPath: "/lol-game-data/assets/v1/champion-splashes/103/103001.jpg",
		BackgroundVideoPath:  "/lol-game-data/assets/v1/champion-splashes/103/103001.webm",
	}
	a.saveCachedOverviewBackground("puuid-alpha", want)

	got, ok := a.loadCachedOverviewBackground("puuid-alpha")
	if !ok {
		t.Fatal("expected cached background for puuid-alpha")
	}
	if got.BackgroundSkinID != want.BackgroundSkinID ||
		got.BackgroundPath != want.BackgroundPath ||
		got.BackgroundPosterPath != want.BackgroundPosterPath ||
		got.BackgroundVideoPath != want.BackgroundVideoPath {
		t.Fatalf("cached background mismatch: got=%+v want=%+v", got, want)
	}
	if _, ok := a.loadCachedOverviewBackground("puuid-other"); ok {
		t.Fatal("unexpected background hit for unrelated puuid")
	}
}

func TestOverviewBackgroundDoesNotBlockCardsAndBroadcastsUpdate(t *testing.T) {
	store := trackTestStore(t, &localStore{root: t.TempDir()})
	const selfPUUID = "11111111-2222-3333-4444-555555555555"
	backdropRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseBackdrop := func() { releaseOnce.Do(func() { close(backdropRelease) }) }
	defer releaseBackdrop()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lol-summoner/v1/current-summoner":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"summonerId":  1001,
				"puuid":       selfPUUID,
				"displayName": "测试玩家",
				"gameName":    "测试玩家",
				"tagLine":     "1234",
			})
		case r.URL.Path == "/lol-collections/v1/inventories/1001/backdrop":
			select {
			case <-backdropRelease:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"summonerId":       1001,
				"backdropImage":    "/lol-game-data/assets/v1/champion-splashes/103/103002.jpg",
				"championId":       103,
				"profileIconId":    1,
				"puuid":            selfPUUID,
				"backgroundSkinId": 103002,
			})
		case r.URL.Path == "/lol-summoner/v1/current-summoner/summoner-profile":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"backgroundSkinId": 103002,
			})
		case r.URL.Path == "/lol-game-data/assets/v1/skins.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"103002": map[string]any{
					"id":         103002,
					"name":       "暗影妖狐 阿狸",
					"splashPath": "/lol-game-data/assets/v1/champion-splashes/103/103002.jpg",
				},
			})
		case r.URL.Path == "/lol-ranked/v1/current-ranked-stats":
			_ = json.NewEncoder(w).Encode(map[string]any{"queues": []any{}})
		case strings.HasPrefix(r.URL.Path, "/lol-champion-mastery/"):
			_ = json.NewEncoder(w).Encode([]any{})
		case strings.HasPrefix(r.URL.Path, "/lol-match-history/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"games": map[string]any{"games": []any{}}})
		case r.URL.Path == "/lol-game-queues/v1/queues":
			_ = json.NewEncoder(w).Encode([]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	client := &LCUClient{
		baseURL: server.URL,
		token:   "test-token",
		http:    server.Client(),
	}
	events := make(chan string, 16)
	a := &app{
		storage:          store,
		lcu:              client,
		eventSubscribers: map[chan string]struct{}{events: {}},
		summoner: Summoner{
			SummonerID:  1001,
			PUUID:       selfPUUID,
			DisplayName: "测试玩家",
			GameName:    "测试玩家",
			TagLine:     "1234",
		},
	}

	// 预先写入上次保存的背景，验证总览立即使用该背景且不等待慢速 backdrop。
	a.saveCachedOverviewBackground(selfPUUID, gameplayPlayer{
		BackgroundSkinID: 103001,
		BackgroundSource: "gtimg",
		BackgroundPath:   gtimgSkinArtworkPrefix + "103001.jpg",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := time.Now()
	overview := a.loadGameplayOverview(ctx, client, a.summoner, gameplayReference{PlayerRef: selfPUUID}, 0, 5, "all", false)
	elapsed := time.Since(started)
	if elapsed > 1200*time.Millisecond {
		t.Fatalf("loadGameplayOverview blocked on slow backdrop: elapsed=%v", elapsed)
	}
	if overview.Player.BackgroundSkinID != 103001 {
		t.Fatalf("initial overview background = %d, want cached 103001", overview.Player.BackgroundSkinID)
	}

	// 放行 backdrop，验证后台通过 overview-incremental 单独推送新背景并更新本地缓存。
	releaseBackdrop()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case raw := <-events:
			var msg struct {
				Type       string `json:"type"`
				Account    string `json:"account"`
				Background *struct {
					BackgroundSkinID     int64  `json:"backgroundSkinId"`
					BackgroundPath       string `json:"backgroundPath"`
					BackgroundPosterPath string `json:"backgroundPosterPath"`
				} `json:"background"`
			}
			if json.Unmarshal([]byte(raw), &msg) == nil && msg.Type == "overview-incremental" && msg.Background != nil {
				wantPoster := "/lol-game-data/assets/v1/champion-splashes/103/103002.jpg"
				if msg.Background.BackgroundPosterPath != wantPoster && msg.Background.BackgroundPath != wantPoster {
					t.Fatalf("broadcast background = %+v, want poster/path %q", msg.Background, wantPoster)
				}
				cached, ok := a.loadCachedOverviewBackground(selfPUUID)
				if !ok || (cached.BackgroundPosterPath != wantPoster && cached.BackgroundPath != wantPoster) {
					t.Fatalf("updated cached background = %+v (ok=%v), want %q", cached, ok, wantPoster)
				}
				return
			}
		case <-deadline:
			cached, ok := a.loadCachedOverviewBackground(selfPUUID)
			t.Fatalf("timed out waiting for overview-incremental background broadcast (cached=%+v ok=%v)", cached, ok)
		}
	}
}
