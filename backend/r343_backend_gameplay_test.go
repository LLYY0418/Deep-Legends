package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func r343TestPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.NRGBA{R: 255, G: 200, B: 40, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func r343IntPtr(v int) *int { return &v }

// TestR343P3StatModIconsPreferLocalClientAndFallbackDataDragon 验证属性碎片图标本地优先与缺失回退，以及海克斯图标走本地通道。
func TestR343P3StatModIconsPreferLocalClientAndFallbackDataDragon(t *testing.T) {
	pngData := r343TestPNGBytes(t)

	t.Run("connected client prefers local StatMods paths", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/lol-game-data/assets/v1/perkstyles.json":
				// 故意不包含 kStatMod，强制走默认属性碎片构造逻辑。
				_, _ = w.Write([]byte(`[{"id":8000,"name":"精密","iconPath":"/lol-game-data/assets/v1/perk-images/styles/precision/precision.png","slots":[{"perks":[8005]}]}]`))
			case r.URL.Path == "/lol-game-data/assets/v1/perks.json":
				_, _ = w.Write([]byte(`[{"id":8005,"name":"强攻","iconPath":"/lol-game-data/assets/v1/perks/8005.png"}]`))
			case r.URL.Path == "/lol-game-data/assets/v1/cherry-augments.json":
				_, _ = w.Write([]byte(`[{"id":999001,"nameTRA":"测试海克斯","augmentSmallIconPath":"/lol-game-data/assets/assets/ux/cherry/augments/icons/test_aug.png"}]`))
			case strings.HasPrefix(r.URL.Path, "/lol-game-data/assets/v1/perk-images/StatMods/"):
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(pngData)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client(), gameVersion: "16.1.1"}
		a := &app{connected: true, lcu: client, perkCatalog: make(map[string]gameplayPerkCatalogCacheEntry)}
		rec := httptest.NewRecorder()
		a.handleGameplayPerks(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/perks", nil))
		key, _ := clientCatalogKey(client)
		waitR100PerkEnrichment(t, a, key)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
		}
		var payload gameplayPerkCatalogResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.StatModSlots) != 3 {
			t.Fatalf("statModSlots len = %d, want 3", len(payload.StatModSlots))
		}
		for si, slot := range payload.StatModSlots {
			for pi, perk := range slot.Perks {
				if !strings.HasPrefix(perk.IconPath, "/lol-game-data/assets/v1/perk-images/StatMods/") {
					t.Fatalf("slot[%d].perk[%d] (id=%d) IconPath = %q, want local LCU perk-images/StatMods path", si, pi, perk.ID, perk.IconPath)
				}
			}
		}

		// 第二次请求拿到异步补齐的海克斯目录，确认海克斯图标由本机通道提供且不走远端。
		rec2 := httptest.NewRecorder()
		a.handleGameplayPerks(rec2, httptest.NewRequest(http.MethodGet, "/api/gameplay/perks", nil))
		if rec2.Code != http.StatusOK {
			t.Fatalf("second status = %d", rec2.Code)
		}
		var payload2 gameplayPerkCatalogResponse
		if err := json.Unmarshal(rec2.Body.Bytes(), &payload2); err != nil {
			t.Fatal(err)
		}
		foundTestAug := false
		for _, aug := range payload2.Augments {
			if aug.ID == 999001 {
				foundTestAug = true
				if !strings.HasPrefix(aug.IconPath, "/lol-game-data/assets/") {
					t.Fatalf("augment 999001 IconPath = %q, want local LCU path", aug.IconPath)
				}
			}
			if strings.HasPrefix(aug.IconPath, "http://") || strings.HasPrefix(aug.IconPath, "https://") || strings.HasPrefix(aug.IconPath, "ddragon:") {
				t.Fatalf("augment %d unexpectedly routed remotely: %q", aug.ID, aug.IconPath)
			}
		}
		if !foundTestAug {
			t.Fatalf("expected custom LCU augment 999001 in catalog")
		}
	})

	t.Run("missing local StatMod icon falls back to DataDragon", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/lol-game-data/assets/v1/perkstyles.json":
				_, _ = w.Write([]byte(`[{"id":8000,"name":"精密","iconPath":"/lol-game-data/assets/v1/perk-images/styles/precision/precision.png","slots":[{"perks":[8005]}]}]`))
			case "/lol-game-data/assets/v1/perks.json":
				_, _ = w.Write([]byte(`[{"id":8005,"name":"强攻","iconPath":"/lol-game-data/assets/v1/perks/8005.png"}]`))
			case "/lol-game-data/assets/v1/cherry-augments.json":
				_, _ = w.Write([]byte(`[]`))
			case "/lol-game-data/assets/v1/perk-images/StatMods/StatModsAdaptiveForceIcon.png":
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(pngData)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client(), gameVersion: "16.1.2"}
		a := &app{connected: true, lcu: client, perkCatalog: make(map[string]gameplayPerkCatalogCacheEntry)}
		rec := httptest.NewRecorder()
		a.handleGameplayPerks(rec, httptest.NewRequest(http.MethodGet, "/api/gameplay/perks", nil))
		key, _ := clientCatalogKey(client)
		waitR100PerkEnrichment(t, a, key)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		var payload gameplayPerkCatalogResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		got := map[int64]string{}
		for _, slot := range payload.StatModSlots {
			for _, perk := range slot.Perks {
				got[perk.ID] = perk.IconPath
			}
		}
		if got[5008] != "/lol-game-data/assets/v1/perk-images/StatMods/StatModsAdaptiveForceIcon.png" {
			t.Fatalf("5008 IconPath = %q, want local path", got[5008])
		}
		if got[5005] != "ddragon:/cdn/img/perk-images/StatMods/StatModsAttackSpeedIcon.png" {
			t.Fatalf("5005 IconPath = %q, want DataDragon fallback when local 404", got[5005])
		}
	})

	t.Run("disconnected client uses DataDragon StatMods", func(t *testing.T) {
		slots := defaultGameplayStatModSlots()
		if len(slots) != 3 {
			t.Fatalf("slots = %d", len(slots))
		}
		if !strings.HasPrefix(slots[0].Perks[0].IconPath, "ddragon:/cdn/img/perk-images/StatMods/") {
			t.Fatalf("disconnected default IconPath = %q, want ddragon fallback", slots[0].Perks[0].IconPath)
		}
	})
}

// TestR343P6SummonerKeysCompatInheritPreserveAndValidation 验证 P6 设置兼容、首次继承、切回保留与非法校验。
func TestR343P6SummonerKeysCompatInheritPreserveAndValidation(t *testing.T) {
	dir := t.TempDir()
	// 1. 兼容旧版 summoner-keys.json（仅 keys 与 flashSlot）。
	if err := os.WriteFile(filepath.Join(dir, "summoner-keys.json"), []byte(`{"keys":["D","F"],"flashSlot":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{storage: &localStore{root: dir}}

	putJSON := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/settings/summoner-keys", strings.NewReader(body))
		a.handleSummonerKeys(rec, req)
		return rec
	}
	getSettings := func() summonerKeySettings {
		rec := httptest.NewRecorder()
		a.handleSummonerKeys(rec, httptest.NewRequest(http.MethodGet, "/api/settings/summoner-keys", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out summonerKeySettings
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	got := getSettings()
	if got.Mode != "fixed" || got.FlashSlot == nil || *got.FlashSlot != 1 || got.PairInitialized {
		t.Fatalf("legacy load = %+v, want mode=fixed flashSlot=1 pairInitialized=false", got)
	}

	// 2. 首次从 fixed 切到 pair（未传 pairSlots）应将 10 个搭配项全部继承为原 flashSlot=1。
	rec := putJSON(`{"mode":"pair"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch to pair status=%d body=%s", rec.Code, rec.Body.String())
	}
	got = getSettings()
	if got.Mode != "pair" || !got.PairInitialized {
		t.Fatalf("after first pair switch = %+v", got)
	}
	wantPairKeys := []string{"14", "12", "7", "21", "1", "3", "6", "11", "32", "other"}
	for _, k := range wantPairKeys {
		if v, ok := got.PairSlots[k]; !ok || v != 1 {
			t.Fatalf("inherited pairSlots[%q] = (%d,%v), want (1,true); all=%v", k, v, ok, got.PairSlots)
		}
	}

	// 3. 在 pair 模式下修改搭配，验证 "39" 规范化为 "32"，且未列出的项（如 "12"）取消回到按推荐。
	rec = putJSON(`{"mode":"pair","pairSlots":{"14":0,"39":0,"other":1}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update pairSlots status=%d body=%s", rec.Code, rec.Body.String())
	}
	got = getSettings()
	if got.PairSlots["14"] != 0 || got.PairSlots["32"] != 0 || got.PairSlots["other"] != 1 {
		t.Fatalf("normalized pairSlots = %v", got.PairSlots)
	}
	if _, exists := got.PairSlots["39"]; exists {
		t.Fatalf("pairSlots should normalize 39 -> 32, got %v", got.PairSlots)
	}
	if _, exists := got.PairSlots["12"]; exists {
		t.Fatalf("unset key 12 should be omitted, got %v", got.PairSlots)
	}

	// 4. 切回 fixed 与旧版仅传 {flashSlot} 时，必须完整保留 pairSlots 与 pairInitialized。
	if rec := putJSON(`{"mode":"fixed","flashSlot":0}`); rec.Code != http.StatusOK {
		t.Fatalf("switch back to fixed status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := putJSON(`{"flashSlot":1}`); rec.Code != http.StatusOK {
		t.Fatalf("legacy flashSlot-only PUT status=%d body=%s", rec.Code, rec.Body.String())
	}
	got = getSettings()
	if got.Mode != "fixed" || got.FlashSlot == nil || *got.FlashSlot != 1 || !got.PairInitialized {
		t.Fatalf("after fixed & legacy PUT = %+v", got)
	}
	if got.PairSlots["14"] != 0 || got.PairSlots["32"] != 0 || got.PairSlots["other"] != 1 {
		t.Fatalf("pairSlots lost after fixed/legacy PUT: %v", got.PairSlots)
	}

	// 5. 再次切回 pair（已初始化）不得重新覆盖既有 pairSlots。
	if rec := putJSON(`{"mode":"pair"}`); rec.Code != http.StatusOK {
		t.Fatalf("second switch to pair status=%d body=%s", rec.Code, rec.Body.String())
	}
	got = getSettings()
	if got.PairSlots["14"] != 0 || got.PairSlots["32"] != 0 || got.PairSlots["other"] != 1 {
		t.Fatalf("second pair switch overwrote pairSlots: %v", got.PairSlots)
	}

	// 6. 重启重新从磁盘读取，确认持久化完整。
	reloaded := &app{storage: &localStore{root: dir}}
	reloaded.loadSummonerKeysLocked()
	if reloaded.autoConfig.keys.Mode != "pair" || !reloaded.autoConfig.keys.PairInitialized || reloaded.autoConfig.keys.PairSlots["32"] != 0 {
		t.Fatalf("reloaded from disk = %+v", reloaded.autoConfig.keys)
	}

	// 7. 无效参数必须返回 400。
	for _, invalid := range []string{
		`{"mode":"invalid"}`,
		`{"flashSlot":2}`,
		`{"mode":"pair","pairSlots":{"999":0}}`,
		`{"mode":"pair","pairSlots":{"14":2}}`,
		`{"mode":"pair","pairSlots":{"14":-1}}`,
	} {
		if rec := putJSON(invalid); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid body %s status = %d, want 400", invalid, rec.Code)
		}
	}
}

// TestR343P6ReorderFlashSpellsForSettings 验证共享重排函数在固定与按搭配模式下的全部规则。
func TestR343P6ReorderFlashSpellsForSettings(t *testing.T) {
	cases := []struct {
		name          string
		first, second int64
		settings      summonerKeySettings
		want          [2]int64
	}{
		{
			name:  "fixed nil keeps recommended",
			first: 14, second: 4,
			settings: summonerKeySettings{Mode: "fixed", FlashSlot: nil},
			want:     [2]int64{14, 4},
		},
		{
			name:  "fixed D moves flash left",
			first: 14, second: 4,
			settings: summonerKeySettings{Mode: "fixed", FlashSlot: r343IntPtr(0)},
			want:     [2]int64{4, 14},
		},
		{
			name:  "fixed F moves flash right",
			first: 4, second: 12,
			settings: summonerKeySettings{Mode: "fixed", FlashSlot: r343IntPtr(1)},
			want:     [2]int64{12, 4},
		},
		{
			name:  "pair explicit hit puts flash right",
			first: 4, second: 14,
			settings: summonerKeySettings{Mode: "pair", PairSlots: map[string]int{"14": 1, "other": 0}},
			want:     [2]int64{14, 4},
		},
		{
			name:  "pair explicit unset never falls back to other",
			first: 12, second: 4,
			settings: summonerKeySettings{Mode: "pair", PairSlots: map[string]int{"other": 0}},
			want:     [2]int64{12, 4},
		},
		{
			name:  "pair snowball 39 normalizes to 32",
			first: 39, second: 4,
			settings: summonerKeySettings{Mode: "pair", PairSlots: map[string]int{"32": 0, "other": 1}},
			want:     [2]int64{4, 39},
		},
		{
			name:  "pair non-explicit partner uses other",
			first: 4, second: 13,
			settings: summonerKeySettings{Mode: "pair", PairSlots: map[string]int{"other": 1}},
			want:     [2]int64{13, 4},
		},
		{
			name:  "pair non-explicit without other keeps recommended",
			first: 13, second: 4,
			settings: summonerKeySettings{Mode: "pair", PairSlots: map[string]int{"14": 0}},
			want:     [2]int64{13, 4},
		},
		{
			name:  "non-flash pair unchanged",
			first: 14, second: 12,
			settings: summonerKeySettings{Mode: "pair", PairSlots: map[string]int{"14": 0, "12": 1, "other": 0}},
			want:     [2]int64{14, 12},
		},
		{
			name:  "duplicate flash unchanged",
			first: 4, second: 4,
			settings: summonerKeySettings{Mode: "fixed", FlashSlot: r343IntPtr(1)},
			want:     [2]int64{4, 4},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, b := reorderFlashSpellsForSettings(tc.first, tc.second, tc.settings)
			if [2]int64{a, b} != tc.want {
				t.Fatalf("reorderFlashSpellsForSettings(%d,%d) = [%d,%d], want %v", tc.first, tc.second, a, b, tc.want)
			}
		})
	}

	// 验证自动配置（auto_config）应用召唤师技能顺序不受 summoner-keys 的 pair 模式影响。
	t.Run("auto config spell order unaffected by pair settings", func(t *testing.T) {
		var mu sync.Mutex
		cell := int64(7)
		session := lcuChampSelectSession{
			GameID:            343,
			QueueID:           420,
			LocalPlayerCellID: &cell,
			MyTeam:            []lcuChampSelectPlayer{{CellID: &cell, ChampionID: 84, Spell1ID: 12, Spell2ID: 4}},
			Actions:           [][]lcuChampSelectAction{{{ActorCellID: 7, Type: "pick", ChampionID: 84, Completed: true}}},
		}
		var written [2]int64
		c := &LCUClient{baseURL: "https://127.0.0.1", token: "fixture", http: &http.Client{Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			var value any
			switch r.URL.Path {
			case "/lol-gameflow/v1/gameflow-phase":
				value = "ChampSelect"
			case "/lol-champ-select/v1/session":
				value = session
			case "/lol-gameflow/v1/session":
				value = lcuGameflowSession{}
			case "/lol-champ-select/v1/session/my-selection":
				var pair autoConfigSpells
				_ = json.NewDecoder(r.Body).Decode(&pair)
				written = [2]int64{pair.Spell1ID, pair.Spell2ID}
				session.MyTeam[0].Spell1ID, session.MyTeam[0].Spell2ID = pair.Spell1ID, pair.Spell2ID
			}
			raw, _ := json.Marshal(value)
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		})}}
		a := &app{connected: true, lcu: c}
		// 即使按搭配设置了点燃(14)放 F(1)，自动配置明确保存的 [4, 14] 也必须按原顺序写入。
		a.autoConfig.keys = summonerKeySettings{Mode: "pair", PairSlots: map[string]int{"14": 1}, PairInitialized: true, loaded: true}
		settings := defaultAutoConfig()
		settings.Enabled = true
		settings.Champions["84"] = map[string]autoConfigEntry{"ranked": {Spells: &autoConfigSpells{4, 14}}}
		a.autoConfig.settings = settings
		a.autoConfig.loaded = true
		catalog := r298Catalog()
		a.autoConfig.catalog = &catalog
		a.autoConfig.catalogClient = c
		a.autoConfig.catalogKey, _ = clientCatalogKey(c)
		a.autoConfig.catalogAt = time.Now()
		a.triggerAutoConfig(context.Background(), c)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			a.autoConfig.Lock()
			busy := a.autoConfig.processing
			result := a.autoConfig.runtime.Results["spells"]
			a.autoConfig.Unlock()
			if !busy {
				if result != "applied" {
					t.Fatalf("auto config spells result = %q, want applied", result)
				}
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		mu.Lock()
		got := written
		mu.Unlock()
		if got != [2]int64{4, 14} {
			t.Fatalf("auto config wrote %v, want [4 14] untouched by pairSlots", got)
		}
	})
}

// TestR343P7RuneApplySpellsFourSourcesThreeModesAndReadbackRetry 验证 P7 四来源×三模式写入、读回重试与失败提示及诊断事件。
func TestR343P7RuneApplySpellsFourSourcesThreeModesAndReadbackRetry(t *testing.T) {
	sources := []string{"对位战术", "OPGG", "绝活哥", "职业选手"}
	modes := []struct {
		name     string
		settings summonerKeySettings
		req1     int64
		req2     int64
		want1    int64
		want2    int64
	}{
		{
			name:     "fixed_D",
			settings: summonerKeySettings{Mode: "fixed", FlashSlot: r343IntPtr(0), loaded: true},
			req1:     14, req2: 4,
			want1: 4, want2: 14,
		},
		{
			name:     "fixed_F",
			settings: summonerKeySettings{Mode: "fixed", FlashSlot: r343IntPtr(1), loaded: true},
			req1:     4, req2: 12,
			want1: 12, want2: 4,
		},
		{
			name:     "pair",
			settings: summonerKeySettings{Mode: "pair", PairSlots: map[string]int{"14": 1, "12": 0}, PairInitialized: true, loaded: true},
			req1:     4, req2: 14,
			want1: 14, want2: 4,
		},
	}

	for _, source := range sources {
		for _, mode := range modes {
			t.Run(source+"_"+mode.name, func(t *testing.T) {
				root := t.TempDir()
				if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
					t.Fatal(err)
				}
				var mu sync.Mutex
				var currentSpell1, currentSpell2 int64
				var patchCalls [][2]int64
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					switch r.Method + " " + r.URL.Path {
					case "GET /lol-gameflow/v1/gameflow-phase":
						_, _ = w.Write([]byte(`"ChampSelect"`))
					case "GET /lol-champ-select/v1/session":
						_, _ = fmt.Fprintf(w, `{"gameId":42,"queueId":420,"localPlayerCellId":7,"myTeam":[{"cellId":7,"championId":64,"spell1Id":%d,"spell2Id":%d}]}`, currentSpell1, currentSpell2)
					case "GET /lol-perks/v1/pages":
						_, _ = w.Write([]byte(`[]`))
					case "GET /lol-perks/v1/inventory":
						_, _ = w.Write([]byte(`{"canAddCustomPage":true}`))
					case "POST /lol-perks/v1/pages/":
						_, _ = w.Write([]byte(`{"id":7}`))
					case "PUT /lol-perks/v1/pages/7", "PUT /lol-perks/v1/currentpage":
						_, _ = w.Write([]byte(`{}`))
					case "PATCH /lol-champ-select/v1/session/my-selection":
						var body struct {
							Spell1ID int64 `json:"spell1Id"`
							Spell2ID int64 `json:"spell2Id"`
						}
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
							t.Errorf("decode patch: %v", err)
						}
						patchCalls = append(patchCalls, [2]int64{body.Spell1ID, body.Spell2ID})
						currentSpell1, currentSpell2 = body.Spell1ID, body.Spell2ID
						_, _ = w.Write([]byte(`{}`))
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				store := trackTestStore(t, &localStore{root: root})
				a := &app{connected: true, lcu: &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}, storage: store}
				a.autoConfig.keys = mode.settings
				body := fmt.Sprintf(`{"championName":"李青","source":%q,"championId":64,"primaryStyleId":8000,"subStyleId":8100,"selectedPerkIds":[8001,8002,8003,8004,8101,8102,5001,5008,5011],"spell1Id":%d,"spell2Id":%d}`, source, mode.req1, mode.req2)
				rec := httptest.NewRecorder()
				a.handleGameplayRuneApply(rec, httptest.NewRequest(http.MethodPost, "/api/gameplay/runes/apply", strings.NewReader(body)))
				if rec.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				var resp map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				if resp["applied"] != true || resp["spellApplied"] != true {
					t.Fatalf("resp = %#v", resp)
				}
				mu.Lock()
				calls := append([][2]int64(nil), patchCalls...)
				mu.Unlock()
				if len(calls) != 1 || calls[0] != [2]int64{mode.want1, mode.want2} {
					t.Fatalf("patch calls = %v, want [[%d %d]]", calls, mode.want1, mode.want2)
				}
				rawLog, err := store.readDiagnosticLog()
				if err != nil {
					t.Fatal(err)
				}
				logText := string(rawLog)
				for _, wantSubstr := range []string{
					fmt.Sprintf(`"mode":%q`, mode.settings.Mode),
					fmt.Sprintf(`"recommended":[%d,%d]`, mode.req1, mode.req2),
					fmt.Sprintf(`"written":[%d,%d]`, mode.want1, mode.want2),
					fmt.Sprintf(`"readback":[%d,%d]`, mode.want1, mode.want2),
				} {
					if !strings.Contains(logText, wantSubstr) {
						t.Fatalf("diagnostic log missing %s: %s", wantSubstr, logText)
					}
				}
			})
		}
	}

	t.Run("readback mismatch retries once and succeeds", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		patchCount := 0
		var s1, s2 int64 = 14, 4
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch r.Method + " " + r.URL.Path {
			case "GET /lol-gameflow/v1/gameflow-phase":
				_, _ = w.Write([]byte(`"ChampSelect"`))
			case "GET /lol-champ-select/v1/session":
				_, _ = fmt.Fprintf(w, `{"gameId":42,"queueId":420,"localPlayerCellId":7,"myTeam":[{"cellId":7,"championId":64,"spell1Id":%d,"spell2Id":%d}]}`, s1, s2)
			case "GET /lol-perks/v1/pages":
				_, _ = w.Write([]byte(`[]`))
			case "GET /lol-perks/v1/inventory":
				_, _ = w.Write([]byte(`{"canAddCustomPage":true}`))
			case "POST /lol-perks/v1/pages/":
				_, _ = w.Write([]byte(`{"id":7}`))
			case "PUT /lol-perks/v1/pages/7", "PUT /lol-perks/v1/currentpage":
				_, _ = w.Write([]byte(`{}`))
			case "PATCH /lol-champ-select/v1/session/my-selection":
				var body struct {
					Spell1ID int64 `json:"spell1Id"`
					Spell2ID int64 `json:"spell2Id"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				patchCount++
				// 第 1 次写入故意没有生效（模拟 LCU 吞掉或反序），第 2 次重试才真正生效。
				if patchCount >= 2 {
					s1, s2 = body.Spell1ID, body.Spell2ID
				}
				_, _ = w.Write([]byte(`{}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		store := trackTestStore(t, &localStore{root: root})
		a := &app{connected: true, lcu: &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}, storage: store}
		a.autoConfig.keys = summonerKeySettings{Mode: "fixed", FlashSlot: r343IntPtr(0), loaded: true}
		body := `{"championName":"李青","source":"OPGG","championId":64,"primaryStyleId":8000,"subStyleId":8100,"selectedPerkIds":[8001,8002,8003,8004,8101,8102,5001,5008,5011],"spell1Id":14,"spell2Id":4}`
		rec := httptest.NewRecorder()
		a.handleGameplayRuneApply(rec, httptest.NewRequest(http.MethodPost, "/api/gameplay/runes/apply", strings.NewReader(body)))
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || resp["spellApplied"] != true || resp["spellRetried"] != true {
			t.Fatalf("status=%d resp=%#v", rec.Code, resp)
		}
		mu.Lock()
		gotPatches := patchCount
		mu.Unlock()
		if gotPatches != 2 {
			t.Fatalf("patchCount = %d, want 2", gotPatches)
		}
		rawLog, _ := store.readDiagnosticLog()
		if !strings.Contains(string(rawLog), `"spell_retried":true`) || !strings.Contains(string(rawLog), `"spell_synced":true`) {
			t.Fatalf("diagnostic log missing retry/sync fields: %s", string(rawLog))
		}
	})

	t.Run("persistent readback mismatch reports unsynced error after one retry", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
			t.Fatal(err)
		}
		var patchCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method + " " + r.URL.Path {
			case "GET /lol-gameflow/v1/gameflow-phase":
				_, _ = w.Write([]byte(`"ChampSelect"`))
			case "GET /lol-champ-select/v1/session":
				// 始终返回与写入相反的顺序 [14, 4]。
				_, _ = w.Write([]byte(`{"gameId":42,"queueId":420,"localPlayerCellId":7,"myTeam":[{"cellId":7,"championId":64,"spell1Id":14,"spell2Id":4}]}`))
			case "GET /lol-perks/v1/pages":
				_, _ = w.Write([]byte(`[]`))
			case "GET /lol-perks/v1/inventory":
				_, _ = w.Write([]byte(`{"canAddCustomPage":true}`))
			case "POST /lol-perks/v1/pages/":
				_, _ = w.Write([]byte(`{"id":7}`))
			case "PUT /lol-perks/v1/pages/7", "PUT /lol-perks/v1/currentpage":
				_, _ = w.Write([]byte(`{}`))
			case "PATCH /lol-champ-select/v1/session/my-selection":
				patchCount.Add(1)
				_, _ = w.Write([]byte(`{}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		store := trackTestStore(t, &localStore{root: root})
		a := &app{connected: true, lcu: &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}, storage: store}
		a.autoConfig.keys = summonerKeySettings{Mode: "fixed", FlashSlot: r343IntPtr(0), loaded: true}
		body := `{"championName":"李青","source":"对位战术","championId":64,"primaryStyleId":8000,"subStyleId":8100,"selectedPerkIds":[8001,8002,8003,8004,8101,8102,5001,5008,5011],"spell1Id":14,"spell2Id":4}`
		rec := httptest.NewRecorder()
		a.handleGameplayRuneApply(rec, httptest.NewRequest(http.MethodPost, "/api/gameplay/runes/apply", strings.NewReader(body)))
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || resp["applied"] != true || resp["spellApplied"] != false {
			t.Fatalf("status=%d resp=%#v", rec.Code, resp)
		}
		if errMsg, _ := resp["spellError"].(string); !strings.Contains(errMsg, "召唤师技能未能同步") {
			t.Fatalf("resp spellError = %#v, want 召唤师技能未能同步", resp["spellError"])
		}
		if patchCount.Load() != 2 {
			t.Fatalf("patchCount = %d, want 2 (initial + 1 retry)", patchCount.Load())
		}
		rawLog, _ := store.readDiagnosticLog()
		logText := string(rawLog)
		for _, wantSubstr := range []string{
			`"written":[4,14]`,
			`"readback":[14,4]`,
			`"spell_retried":true`,
			`"spell_synced":false`,
		} {
			if !strings.Contains(logText, wantSubstr) {
				t.Fatalf("diagnostic log missing %s: %s", wantSubstr, logText)
			}
		}
	})
}

// TestR343P4SGPFourMinuteCacheCheckLatestAndHistoryHead 验证国服 4 分钟旧缓存通过轻量查新识别新对局并合并缓存。
func TestR343P4SGPFourMinuteCacheCheckLatestAndHistoryHead(t *testing.T) {
	otherPUUID := strings.Repeat("b", 48)
	selfPUUID := strings.Repeat("a", 48)

	var mu sync.Mutex
	var upstreamGames []int64
	for id := int64(1020); id >= 1001; id-- {
		upstreamGames = append(upstreamGames, id)
	}
	var requestedCounts []int

	makeGameJSON := func(gameID int64) map[string]any {
		participants := make([]map[string]any, 0, 10)
		for i := 0; i < 10; i++ {
			puuid := fmt.Sprintf("%048d", i+1)
			if i == 0 {
				puuid = otherPUUID
			}
			teamID := int64(100)
			if i >= 5 {
				teamID = 200
			}
			participants = append(participants, map[string]any{
				"participantId": i + 1,
				"teamId":        teamID,
				"puuid":         puuid,
				"championId":    13 + i,
				"win":           teamID == 100,
				"kills":         6, "deaths": 2, "assists": 7,
			})
		}
		return map[string]any{
			"gameId":       gameID,
			"queueId":      420,
			"gameMode":     "CLASSIC",
			"mapId":        11,
			"gameCreation": time.Now().Add(-time.Duration(1030-gameID) * time.Minute).UnixMilli(),
			"gameDuration": 1800,
			"participants": participants,
		}
	}

	sgpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/match-history-query/"):
			start, _ := strconv.Atoi(r.URL.Query().Get("startIndex"))
			count, _ := strconv.Atoi(r.URL.Query().Get("count"))
			tag := r.URL.Query().Get("tag")
			if tag == "" {
				requestedCounts = append(requestedCounts, count)
			}
			ids := append([]int64(nil), upstreamGames...)
			end := start + count
			if end > len(ids) {
				end = len(ids)
			}
			if start > len(ids) {
				start = len(ids)
			}
			games := make([]map[string]any, 0, end-start)
			for _, id := range ids[start:end] {
				games = append(games, map[string]any{"json": makeGameJSON(id)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"games": games})
		case strings.Contains(r.URL.Path, "/summoner-ledge/"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"puuid": otherPUUID, "name": "其他玩家", "profileIconId": 1, "level": 100, "privacy": "PUBLIC"}})
		case strings.Contains(r.URL.Path, "/leagues-ledge/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"queues": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer sgpServer.Close()

	lcuServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lol-game-queues/v1/queues":
			_, _ = w.Write([]byte(`[{"id":420,"name":"单双排","shortName":"单双排"}]`))
		case strings.Contains(r.URL.Path, "/champion-mastery"):
			_, _ = w.Write([]byte(`[]`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer lcuServer.Close()

	client := &LCUClient{baseURL: lcuServer.URL, token: "fixture", http: lcuServer.Client(), platformProbe: true, region: "TENCENT", rsoPlatform: "HN1"}
	provider := newSGPProvider()
	provider.http = sgpServer.Client()
	provider.serverBases["HN1"] = sgpServer.URL
	provider.token, provider.tokenAt, provider.tokenClient = "ent-token", time.Now(), client
	provider.sessionToken, provider.sessionAt, provider.sessionOwner = "sess-token", time.Now(), client

	a := r175App(t)
	a.connected = true
	a.lcu = client
	a.summoner = Summoner{PUUID: selfPUUID, GameName: "本人", TagLine: "1111"}
	a.sgp = provider
	a.overviewQueries = newOverviewQueryCache()
	waitGameplaySeasonJobsBeforeCleanup(t, a)

	publicRef := a.registerGameplayReferenceDetails(gameplayReference{PlayerRef: otherPUUID, GameName: "其他玩家", TagLine: "2222", ServerID: "HN1"})

	// 首次加载（填充 20 场历史缓存）。
	postOverview := func(body string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/gameplay/overview", strings.NewReader(body))
		a.handleGameplayOverview(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	code, first := postOverview(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, publicRef))
	if code != http.StatusOK {
		t.Fatalf("first overview status = %d", code)
	}
	firstMatches := first["matches"].([]any)
	if len(firstMatches) == 0 || firstMatches[0].(map[string]any)["gameId"] != float64(1020) {
		t.Fatalf("first head gameId = %#v, want 1020", firstMatches[0])
	}
	if err := r281AwaitSeasonJobs(a, "first overview season backfill", 1); err != nil {
		t.Fatal(err)
	}

	// 将 SGP 缓存页的写入时间回拨到 4 分钟前（仍在 5 分钟 TTL 内），并清空 2 秒 overviewQueries 快照，模拟 4 分钟后重新打开页签。
	provider.mu.Lock()
	for k, entry := range provider.historyCache {
		entry.at = time.Now().Add(-4 * time.Minute)
		provider.historyCache[k] = entry
	}
	provider.mu.Unlock()
	a.invalidateOverviewPlayer(otherPUUID)

	// 上游新增一局 1021。
	mu.Lock()
	upstreamGames = append([]int64{1021}, upstreamGames...)
	requestedCounts = nil
	mu.Unlock()

	// 普通打开（freshHistory=false）应立即返回 4 分钟旧缓存且不发 SGP 请求。
	code, cached := postOverview(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, publicRef))
	if code != http.StatusOK {
		t.Fatalf("cached overview status = %d", code)
	}
	cachedMatches := cached["matches"].([]any)
	if cachedMatches[0].(map[string]any)["gameId"] != float64(1020) {
		t.Fatalf("cached overview should serve 1020 first, got %#v", cachedMatches[0])
	}
	mu.Lock()
	if len(requestedCounts) != 0 {
		mu.Unlock()
		t.Fatalf("cached overview unexpectedly hit SGP: counts=%v", requestedCounts)
	}
	mu.Unlock()

	// 后台轻量查新（checkLatest: true）必须穿透 4 分钟旧缓存，仅拉少量最新对局（<=5），识别新局 1021 并合并进缓存。
	code, checked := postOverview(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"checkLatest":true}`, publicRef))
	if code != http.StatusOK {
		t.Fatalf("checkLatest overview status = %d", code)
	}
	checkedMatches := checked["matches"].([]any)
	if len(checkedMatches) == 0 || checkedMatches[0].(map[string]any)["gameId"] != float64(1021) {
		t.Fatalf("checkLatest head gameId = %#v, want 1021", checkedMatches[0])
	}
	if checked["checkedLatest"] != true || checked["unchanged"] == true || checked["newMatchesCount"] != float64(1) {
		t.Fatalf("checkLatest metadata = checkedLatest:%v unchanged:%v newMatchesCount:%v", checked["checkedLatest"], checked["unchanged"], checked["newMatchesCount"])
	}
	mu.Lock()
	countsAfterCheck := append([]int(nil), requestedCounts...)
	requestedCounts = nil
	mu.Unlock()
	for _, c := range countsAfterCheck {
		if c > 5 {
			t.Fatalf("checkLatest should only probe small head (<=5), got SGP count=%d (all=%v)", c, countsAfterCheck)
		}
	}
	if len(countsAfterCheck) == 0 {
		t.Fatalf("checkLatest did not query SGP")
	}

	// 再次普通打开（freshHistory=false）应直接从合并后的缓存看到 1021，0 次 SGP 请求。
	a.invalidateOverviewPlayer(otherPUUID)
	code, reopened := postOverview(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, publicRef))
	if code != http.StatusOK {
		t.Fatalf("reopened overview status = %d", code)
	}
	reopenedMatches := reopened["matches"].([]any)
	if reopenedMatches[0].(map[string]any)["gameId"] != float64(1021) {
		t.Fatalf("reopened overview should already contain merged 1021, got %#v", reopenedMatches[0])
	}
	mu.Lock()
	if len(requestedCounts) != 0 {
		mu.Unlock()
		t.Fatalf("reopened overview unexpectedly hit SGP after merge: %v", requestedCounts)
	}
	mu.Unlock()

	// 无新对局时再次 checkLatest=true，应快速返回 unchanged=true。
	code, unchangedResp := postOverview(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"checkLatest":true}`, publicRef))
	if code != http.StatusOK || unchangedResp["unchanged"] != true || unchangedResp["checkedLatest"] != true {
		t.Fatalf("unchanged checkLatest = code:%d unchanged:%v checkedLatest:%v", code, unchangedResp["unchanged"], unchangedResp["checkedLatest"])
	}

	// 上游再新增 1022，验证既有 POST /api/gameplay/history-head 也穿透缓存并合并。
	mu.Lock()
	upstreamGames = append([]int64{1022}, upstreamGames...)
	requestedCounts = nil
	mu.Unlock()
	recHead := httptest.NewRecorder()
	a.handleGameplayHistoryHead(recHead, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head", strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":5,"matchFilter":"all","freshHistory":true}`, publicRef))))
	if recHead.Code != http.StatusOK {
		t.Fatalf("history-head status=%d body=%s", recHead.Code, recHead.Body.String())
	}
	var headResp map[string]any
	if err := json.Unmarshal(recHead.Body.Bytes(), &headResp); err != nil {
		t.Fatal(err)
	}
	headMatches := headResp["matches"].([]any)
	if len(headMatches) == 0 || headMatches[0].(map[string]any)["gameId"] != float64(1022) {
		t.Fatalf("history-head head gameId = %#v, want 1022", headMatches[0])
	}
	a.invalidateOverviewPlayer(otherPUUID)
	mu.Lock()
	requestedCounts = nil
	mu.Unlock()
	code, afterHead := postOverview(fmt.Sprintf(`{"playerRef":%q,"serverId":"HN1","count":20,"begIndex":0,"freshHistory":false}`, publicRef))
	if code != http.StatusOK || afterHead["matches"].([]any)[0].(map[string]any)["gameId"] != float64(1022) {
		t.Fatalf("after history-head, normal overview did not see merged 1022")
	}
	mu.Lock()
	if len(requestedCounts) != 0 {
		mu.Unlock()
		t.Fatalf("after history-head merge, normal overview hit SGP: %v", requestedCounts)
	}
	mu.Unlock()
}

// TestR343P4RiotCheckLatestRespectsCacheAndFetchesOnlyNewDetails 验证外服 Riot 查新穿透快照缓存、仅拉新增对局详情并遵守现有额度。
func TestR343P4RiotCheckLatestRespectsCacheAndFetchesOnlyNewDetails(t *testing.T) {
	puuid := strings.Repeat("k", 48)
	var mu sync.Mutex
	matchIDs := []string{"KR_2002", "KR_2001"}
	detailCalls := map[string]int{}
	idsCalls := 0

	makeRiotMatch := func(matchID string, gameID int64) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"matchId": matchID, "participants": []string{puuid}},
			"info": map[string]any{
				"gameId":       gameID,
				"queueId":      420,
				"gameMode":     "CLASSIC",
				"mapId":        11,
				"gameCreation": time.Now().Add(-time.Duration(2010-gameID) * time.Minute).UnixMilli(),
				"gameDuration": 1800,
				"participants": []map[string]any{{
					"puuid": puuid, "riotIdGameName": "KRPlayer", "riotIdTagline": "KR1",
					"teamId": 100, "championId": 103, "win": true, "kills": 9, "deaths": 1, "assists": 5,
				}},
			},
		}
	}

	transport := gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		var body []byte
		switch {
		case strings.Contains(r.URL.Path, "/lol/match/v5/matches/by-puuid/"):
			idsCalls++
			count, _ := strconv.Atoi(r.URL.Query().Get("count"))
			out := append([]string(nil), matchIDs...)
			if count > 0 && count < len(out) {
				out = out[:count]
			}
			body, _ = json.Marshal(out)
		case strings.Contains(r.URL.Path, "/lol/match/v5/matches/KR_"):
			id := filepath.Base(r.URL.Path)
			detailCalls[id]++
			num, _ := strconv.ParseInt(strings.TrimPrefix(id, "KR_"), 10, 64)
			body, _ = json.Marshal(makeRiotMatch(id, num))
		case strings.Contains(r.URL.Path, "/riot/account/v1/accounts/by-riot-id/"):
			body = []byte(`{"puuid":"` + puuid + `","gameName":"KRPlayer","tagLine":"KR1"}`)
		case strings.Contains(r.URL.Path, "/lol/summoner/v4/summoners/by-puuid/"):
			body = []byte(`{"puuid":"` + puuid + `","profileIconId":1,"summonerLevel":100}`)
		case strings.Contains(r.URL.Path, "/lol/league/v4/entries/by-puuid/"):
			body = []byte(`[]`)
		case strings.Contains(r.URL.Path, "/lol/champion-mastery/v4/"):
			body = []byte(`[]`)
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
	})

	t.Setenv("RIOT_API_KEY", "RGAPI-test-r343")
	a := r175App(t)
	a.overviewQueries = newOverviewQueryCache()
	champions := newChampionProvider()
	champions.clientMu.Lock()
	champions.client = &http.Client{Transport: transport}
	champions.clientMu.Unlock()
	a.champions = champions
	a.riot = newRiotProvider(champions)

	publicRef := a.registerGameplayReferenceDetails(gameplayReference{PlayerRef: puuid, GameName: "KRPlayer", TagLine: "KR1", Region: "kr"})

	postOverview := func(body string) (int, string, map[string]any) {
		rec := httptest.NewRecorder()
		a.handleGameplayOverview(rec, httptest.NewRequest(http.MethodPost, "/api/gameplay/overview", strings.NewReader(body)))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, rec.Body.String(), out
	}

	// 1. 首次打开，缓存快照和 KR_2002 / KR_2001 详情。
	code, rawBody, first := postOverview(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":20,"begIndex":0}`, publicRef))
	if code != http.StatusOK {
		t.Fatalf("first kr overview status=%d body=%s", code, rawBody)
	}
	if len(first["matches"].([]any)) != 2 {
		t.Fatalf("first kr matches=%d, want 2", len(first["matches"].([]any)))
	}

	// 2. 无新局时调用 checkLatest=true：应返回 unchanged=true，且 0 次详情网络请求。
	mu.Lock()
	detailCalls = map[string]int{}
	mu.Unlock()
	code, rawBody, same := postOverview(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":20,"begIndex":0,"checkLatest":true}`, publicRef))
	if code != http.StatusOK || same["unchanged"] != true || same["checkedLatest"] != true {
		t.Fatalf("unchanged kr checkLatest = code:%d unchanged:%v checkedLatest:%v body=%s", code, same["unchanged"], same["checkedLatest"], rawBody)
	}
	mu.Lock()
	if len(detailCalls) != 0 {
		mu.Unlock()
		t.Fatalf("unchanged kr checkLatest fetched match details: %v", detailCalls)
	}
	// 3. 上游新增 KR_2003（仍在 1 分钟 overviewQueries 快照期内）。
	matchIDs = []string{"KR_2003", "KR_2002", "KR_2001"}
	detailCalls = map[string]int{}
	mu.Unlock()

	code, rawBody, updated := postOverview(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":20,"begIndex":0,"checkLatest":true}`, publicRef))
	if code != http.StatusOK {
		t.Fatalf("updated kr checkLatest status=%d body=%s", code, rawBody)
	}
	matches := updated["matches"].([]any)
	if len(matches) != 3 || matches[0].(map[string]any)["gameId"] != float64(2003) {
		t.Fatalf("updated kr matches=%d head=%#v, want 3 with head 2003", len(matches), matches[0])
	}
	if updated["checkedLatest"] != true || updated["unchanged"] == true || updated["newMatchesCount"] != float64(1) {
		t.Fatalf("updated kr metadata = %v %v %v", updated["checkedLatest"], updated["unchanged"], updated["newMatchesCount"])
	}
	mu.Lock()
	if detailCalls["KR_2003"] != 1 || detailCalls["KR_2002"] != 0 || detailCalls["KR_2001"] != 0 {
		mu.Unlock()
		t.Fatalf("kr detail calls = %v, want only KR_2003=1", detailCalls)
	}
	// 4. 再新增 KR_2004，测试 POST /api/gameplay/history-head 也穿透 1 分钟快照且只拉 KR_2004。
	matchIDs = []string{"KR_2004", "KR_2003", "KR_2002", "KR_2001"}
	detailCalls = map[string]int{}
	mu.Unlock()

	recHead := httptest.NewRecorder()
	a.handleGameplayHistoryHead(recHead, httptest.NewRequest(http.MethodPost, "/api/gameplay/history-head", strings.NewReader(fmt.Sprintf(`{"playerRef":%q,"region":"kr","count":5,"freshHistory":true}`, publicRef))))
	if recHead.Code != http.StatusOK {
		t.Fatalf("kr history-head status=%d body=%s", recHead.Code, recHead.Body.String())
	}
	var headResp map[string]any
	_ = json.Unmarshal(recHead.Body.Bytes(), &headResp)
	if headResp["matches"].([]any)[0].(map[string]any)["gameId"] != float64(2004) {
		t.Fatalf("kr history-head head = %#v, want 2004", headResp["matches"].([]any)[0])
	}
	mu.Lock()
	if detailCalls["KR_2004"] != 1 || detailCalls["KR_2003"] != 0 || detailCalls["KR_2002"] != 0 {
		mu.Unlock()
		t.Fatalf("kr history-head detail calls = %v, want only KR_2004=1", detailCalls)
	}
	mu.Unlock()
}

// TestR343P10ReconnectReusesCompleteTenPlayerRosterAndRecoversRealDisconnect 验证赛后短暂 Reconnect 防重拉与真掉线重连仍能完整恢复。
func TestR343P10ReconnectReusesCompleteTenPlayerRosterAndRecoversRealDisconnect(t *testing.T) {
	makeFixture := func(t *testing.T, gameID int64) (*app, *LCUClient, Summoner, *atomic.Int32, *atomic.Int32) {
		t.Helper()
		var historyCalls, recCalls atomic.Int32
		positions := []string{"TOP", "JUNGLE", "MIDDLE", "BOTTOM", "UTILITY"}
		teamOne := make([]map[string]any, 0, 5)
		teamTwo := make([]map[string]any, 0, 5)
		var selfPUUID string
		for i := 0; i < 10; i++ {
			puuid := fmt.Sprintf("r343p10player%035d", i+1)
			if i == 0 {
				selfPUUID = puuid
			}
			entry := map[string]any{
				"puuid":            puuid,
				"summonerName":     fmt.Sprintf("Player%d", i+1),
				"gameName":         fmt.Sprintf("Player%d", i+1),
				"tagLine":          "1000",
				"championId":       1 + i,
				"selectedPosition": positions[i%5],
				"spell1Id":         4,
				"spell2Id":         14,
			}
			if i < 5 {
				teamOne = append(teamOne, entry)
			} else {
				teamTwo = append(teamTwo, entry)
			}
		}

		lcuServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/lol-gameflow/v1/session":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"gameData": map[string]any{
						"gameId":  gameID,
						"queue":   map[string]any{"id": 420, "gameMode": "CLASSIC", "mapId": 11, "shortName": "单双排"},
						"teamOne": teamOne,
						"teamTwo": teamTwo,
					},
					"map": map[string]any{"id": 11, "gameMode": "CLASSIC"},
				})
			case strings.HasPrefix(r.URL.Path, "/lol-perks/v1/recommended-pages/"):
				recCalls.Add(1)
				_, _ = w.Write([]byte(`[{"position":"TOP","primaryPerkStyleId":8000,"secondaryPerkStyleId":8100,"perks":[{"id":8005},{"id":8006},{"id":8007},{"id":8008},{"id":8101},{"id":8102},{"id":5005},{"id":5008},{"id":5001}],"summonerSpellIds":[4,12]}]`))
			case strings.HasPrefix(r.URL.Path, "/lol-game-data/assets/v1/champions/"):
				_, _ = w.Write([]byte(`{"id":1,"name":"安妮","spells":[]}`))
			case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
				p := filepath.Base(r.URL.Path)
				_ = json.NewEncoder(w).Encode(map[string]any{"puuid": p, "gameName": "Player", "tagLine": "1000", "privacy": "PUBLIC"})
			case strings.HasPrefix(r.URL.Path, "/lol-ranked/v1/ranked-stats/"):
				_, _ = w.Write([]byte(`{"queues":[]}`))
			case strings.HasPrefix(r.URL.Path, "/lol-match-history/v1/products/lol/"):
				historyCalls.Add(1)
				_, _ = w.Write([]byte(`{"games":{"games":[]}}`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		}))
		t.Cleanup(lcuServer.Close)

		sgpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/match-history-query/"):
				historyCalls.Add(1)
				_, _ = w.Write([]byte(`{"games":[]}`))
			case strings.Contains(r.URL.Path, "/summoner-ledge/"):
				_, _ = w.Write([]byte(`[]`))
			case strings.Contains(r.URL.Path, "/leagues-ledge/"):
				_, _ = w.Write([]byte(`{"queues":[]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(sgpServer.Close)

		client := &LCUClient{baseURL: lcuServer.URL, token: "fixture", http: lcuServer.Client(), platformProbe: true, region: "TENCENT", rsoPlatform: "HN1"}
		provider := newSGPProvider()
		provider.http = sgpServer.Client()
		provider.serverBases["HN1"] = sgpServer.URL
		provider.token, provider.tokenAt, provider.tokenClient = "ent", time.Now(), client
		provider.sessionToken, provider.sessionAt, provider.sessionOwner = "sess", time.Now(), client

		a := r175App(t)
		a.connected = true
		a.lcu = client
		a.sgp = provider
		current := Summoner{PUUID: selfPUUID, GameName: "Player1", TagLine: "1000"}
		a.summoner = current
		return a, client, current, &historyCalls, &recCalls
	}

	t.Run("same gameId brief Reconnect skips ten-player history and recommendation refetch", func(t *testing.T) {
		a, client, current, historyCalls, recCalls := makeFixture(t, 888001)
		inProgress := a.cachedGameplayLive(context.Background(), client, current, "InProgress")
		if !inProgress.Available || len(inProgress.Players) != 10 || inProgress.ClientRecommendation == nil {
			t.Fatalf("InProgress snapshot incomplete: available=%v players=%d rec=%v", inProgress.Available, len(inProgress.Players), inProgress.ClientRecommendation != nil)
		}
		histBefore := historyCalls.Load()
		recBefore := recCalls.Load()
		if histBefore == 0 || recBefore == 0 {
			t.Fatalf("expected initial InProgress fetches, got history=%d rec=%d", histBefore, recBefore)
		}

		// 模拟赛后阶段切到 Reconnect（会先 invalidate liveSnapshots 再加载 Reconnect）。
		a.liveSnapshots.invalidate()
		reconnected := a.cachedGameplayLive(context.Background(), client, current, "Reconnect")
		if !reconnected.Available || reconnected.Phase != "Reconnect" || len(reconnected.Players) != 10 || reconnected.ClientRecommendation == nil {
			t.Fatalf("Reconnect reused snapshot invalid: phase=%q available=%v players=%d rec=%v", reconnected.Phase, reconnected.Available, len(reconnected.Players), reconnected.ClientRecommendation != nil)
		}
		if historyCalls.Load() != histBefore {
			t.Fatalf("brief Reconnect refetched ten-player history: before=%d after=%d", histBefore, historyCalls.Load())
		}
		if recCalls.Load() != recBefore {
			t.Fatalf("brief Reconnect refetched recommendation: before=%d after=%d", recBefore, recCalls.Load())
		}
	})

	t.Run("real disconnect without cached gameId still recovers full roster and recommendation", func(t *testing.T) {
		a, client, current, historyCalls, recCalls := makeFixture(t, 888002)
		// 直接以 Reconnect 进入（没有该 gameId 的有效十人名单缓存）。
		recovered := a.cachedGameplayLive(context.Background(), client, current, "Reconnect")
		if !recovered.Available || recovered.Phase != "Reconnect" || len(recovered.Players) != 10 || recovered.ClientRecommendation == nil {
			t.Fatalf("real disconnect Reconnect did not recover: available=%v players=%d rec=%v", recovered.Available, len(recovered.Players), recovered.ClientRecommendation != nil)
		}
		if historyCalls.Load() == 0 || recCalls.Load() == 0 {
			t.Fatalf("real disconnect Reconnect skipped recovery fetches: history=%d rec=%d", historyCalls.Load(), recCalls.Load())
		}
	})
}
