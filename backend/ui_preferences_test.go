package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestMayhemAssistDefaultsAndJSONContract(t *testing.T) {
	got := defaultMayhemAssistSettings()
	want := MayhemAssistSettings{
		Enabled:           true,
		AugmentCards:      true,
		RecommendBadge:    true,
		StyleFitHint:      true,
		ChampSelectRoster: true,
		ChampSelectPanel:  true,
		LiveStyles:        true,
		AutoWriteItemSets: false,
	}
	if got != want {
		t.Fatalf("defaultMayhemAssistSettings() = %+v, want %+v", got, want)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	var decoded map[string]bool
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	expected := map[string]bool{
		"enabled":           true,
		"augmentCards":      true,
		"recommendBadge":    true,
		"styleFitHint":      true,
		"champSelectRoster": true,
		"champSelectPanel":  true,
		"liveStyles":        true,
		"autoWriteItemSets": false,
	}
	if len(decoded) != len(expected) {
		t.Fatalf("json keys count = %d, want %d: %v", len(decoded), len(expected), decoded)
	}
	for k, v := range expected {
		if gotV, ok := decoded[k]; !ok || gotV != v {
			t.Fatalf("json field %q = (%v, %v), want (%v, true)", k, gotV, ok, v)
		}
	}
}

func TestMayhemAssistEffective(t *testing.T) {
	allKeys := []string{
		"augmentCards",
		"recommendBadge",
		"styleFitHint",
		"champSelectRoster",
		"champSelectPanel",
		"liveStyles",
		"autoWriteItemSets",
	}
	s := MayhemAssistSettings{
		Enabled:           true,
		AugmentCards:      true,
		RecommendBadge:    false,
		StyleFitHint:      true,
		ChampSelectRoster: false,
		ChampSelectPanel:  true,
		LiveStyles:        false,
		AutoWriteItemSets: true,
	}
	expectedWhenOn := map[string]bool{
		"augmentCards":      true,
		"recommendBadge":    false,
		"styleFitHint":      true,
		"champSelectRoster": false,
		"champSelectPanel":  true,
		"liveStyles":        false,
		"autoWriteItemSets": true,
	}
	for _, key := range allKeys {
		if got := s.Effective(key); got != expectedWhenOn[key] {
			t.Fatalf("Effective(%q) when enabled=true = %v, want %v", key, got, expectedWhenOn[key])
		}
	}
	for _, invalid := range []string{"", "enabled", "unknownKey", "AugmentCards"} {
		if s.Effective(invalid) {
			t.Fatalf("Effective(%q) = true, want false", invalid)
		}
	}

	// 总开关关闭时所有子项一律返回 false，且子项原值保留。
	s.Enabled = false
	for _, key := range allKeys {
		if s.Effective(key) {
			t.Fatalf("Effective(%q) when enabled=false = true, want false", key)
		}
	}
	// 重新打开总开关后恢复原值。
	s.Enabled = true
	for _, key := range allKeys {
		if got := s.Effective(key); got != expectedWhenOn[key] {
			t.Fatalf("Effective(%q) after re-enabling = %v, want %v", key, got, expectedWhenOn[key])
		}
	}
}

func TestMayhemAssistLegacyConfigDefaults(t *testing.T) {
	// 场景 1：全新目录无配置文件。
	emptyStore := &localStore{root: t.TempDir()}
	emptyApp := &app{storage: emptyStore, token: "tok"}
	if got := emptyApp.mayhemAssistSettings(); got != defaultMayhemAssistSettings() {
		t.Fatalf("missing file settings = %+v, want defaults", got)
	}
	if !emptyApp.mayhemAssistEnabled("augmentCards") || emptyApp.mayhemAssistEnabled("autoWriteItemSets") {
		t.Fatalf("unexpected default effective results on empty store")
	}

	// 场景 2：旧版 ui-preferences.json 不含 mayhemAssist 字段。
	legacyRoot := t.TempDir()
	legacyJSON := `{"schema":1,"values":{"lol-loot-theme":"dark","lol-loot-mask-names":"true"}}`
	if err := os.WriteFile(filepath.Join(legacyRoot, "ui-preferences.json"), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{storage: &localStore{root: legacyRoot}, token: "tok"}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:47391/api/ui-preferences", nil)
	r.Header.Set("X-Local-Token", a.token)
	a.authorized(a.handleUIPreferences)(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET legacy config status = %d: %s", w.Code, w.Body.String())
	}
	var got uiPreferences
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.MayhemAssist != defaultMayhemAssistSettings() {
		t.Fatalf("legacy config mayhemAssist = %+v, want defaults %+v", got.MayhemAssist, defaultMayhemAssistSettings())
	}
	if got.Values["lol-loot-theme"] != "dark" || got.Values["lol-loot-mask-names"] != "true" {
		t.Fatalf("legacy values lost: %+v", got.Values)
	}

	// 场景 3：仅含部分字段的旧/部分配置，缺失字段回退默认值。
	partialRoot := t.TempDir()
	partialJSON := `{"schema":1,"values":{},"mayhemAssist":{"enabled":false,"autoWriteItemSets":true}}`
	if err := os.WriteFile(filepath.Join(partialRoot, "ui-preferences.json"), []byte(partialJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	partialApp := &app{storage: &localStore{root: partialRoot}, token: "tok"}
	wantPartial := defaultMayhemAssistSettings()
	wantPartial.Enabled = false
	wantPartial.AutoWriteItemSets = true
	if gotPartial := partialApp.mayhemAssistSettings(); gotPartial != wantPartial {
		t.Fatalf("partial config mayhemAssist = %+v, want %+v", gotPartial, wantPartial)
	}
}

func TestMayhemAssistPersistReloadAndBroadcast(t *testing.T) {
	root := t.TempDir()
	events := make(chan string, 4)
	a := &app{
		storage:          &localStore{root: root},
		token:            "tok",
		eventSubscribers: map[chan string]struct{}{events: {}},
	}

	post := func(target *app, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:47391/api/ui-preferences", bytes.NewBufferString(body))
		r.Header.Set("X-Local-Token", target.token)
		target.authorized(target.handleUIPreferences)(w, r)
		return w
	}

	// 1. 保存修改后的开关，并验证广播事件。
	saved := MayhemAssistSettings{
		Enabled:           false,
		AugmentCards:      true,
		RecommendBadge:    false,
		StyleFitHint:      true,
		ChampSelectRoster: false,
		ChampSelectPanel:  true,
		LiveStyles:        false,
		AutoWriteItemSets: true,
	}
	reqBytes, _ := json.Marshal(map[string]any{
		"mode":         "update",
		"values":       map[string]any{},
		"mayhemAssist": saved,
	})
	w := post(a, string(reqBytes))
	if w.Code != http.StatusOK {
		t.Fatalf("POST save status = %d: %s", w.Code, w.Body.String())
	}
	select {
	case msg := <-events:
		var ev struct {
			Type         string               `json:"type"`
			MayhemAssist MayhemAssistSettings `json:"mayhemAssist"`
		}
		if err := json.Unmarshal([]byte(msg), &ev); err != nil {
			t.Fatalf("decode broadcast event %q: %v", msg, err)
		}
		if ev.Type != "mayhem-assist-changed" || ev.MayhemAssist != saved {
			t.Fatalf("broadcast event = %+v, want mayhem-assist-changed with %+v", ev, saved)
		}
	default:
		t.Fatal("expected mayhem-assist-changed broadcast event")
	}

	// 2. 更新普通 values 不应覆盖 mayhemAssist，也不应重复广播 mayhem-assist-changed。
	w = post(a, `{"mode":"update","values":{"lol-loot-theme":"light"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("POST values update status = %d: %s", w.Code, w.Body.String())
	}
	select {
	case msg := <-events:
		t.Fatalf("unexpected broadcast when mayhemAssist unchanged: %q", msg)
	default:
	}

	// 3. 非法 mayhemAssist 请求返回 400 且不污染持久化状态。
	for _, bad := range []string{
		`{"mode":"update","mayhemAssist":{"unknown":true}}`,
		`{"mode":"update","mayhemAssist":null}`,
		`{"mode":"update","mayhemAssist":[]}`,
		`{"mode":"update","mayhemAssist":{"enabled":"yes"}}`,
	} {
		bw := post(a, bad)
		if bw.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", bad, bw.Code)
		}
	}

	// 4. 模拟重启：新建 localStore 和 app，验证读回与 Effective 逻辑完全一致。
	restarted := &app{storage: &localStore{root: root}, token: "new-tok"}
	rw := httptest.NewRecorder()
	rr := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:47391/api/ui-preferences", nil)
	rr.Header.Set("X-Local-Token", restarted.token)
	restarted.authorized(restarted.handleUIPreferences)(rw, rr)
	if rw.Code != http.StatusOK {
		t.Fatalf("GET after restart status = %d: %s", rw.Code, rw.Body.String())
	}
	var reloaded uiPreferences
	if err := json.Unmarshal(rw.Body.Bytes(), &reloaded); err != nil {
		t.Fatalf("decode restarted GET: %v", err)
	}
	if reloaded.MayhemAssist != saved {
		t.Fatalf("reloaded mayhemAssist = %+v, want %+v", reloaded.MayhemAssist, saved)
	}
	if reloaded.Values["lol-loot-theme"] != "light" {
		t.Fatalf("reloaded values lost: %+v", reloaded.Values)
	}
	if restarted.mayhemAssistEnabled("augmentCards") || restarted.mayhemAssistEnabled("autoWriteItemSets") {
		t.Fatal("expected all keys disabled when restarted with enabled=false")
	}

	// 5. 仅打开总开关（部分更新），原有子项值应完整恢复并生效。
	w = post(restarted, `{"mode":"update","mayhemAssist":{"enabled":true}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("POST re-enable status = %d: %s", w.Code, w.Body.String())
	}
	restartedAgain := &app{storage: &localStore{root: root}, token: "tok3"}
	if !restartedAgain.mayhemAssistEnabled("augmentCards") ||
		restartedAgain.mayhemAssistEnabled("recommendBadge") ||
		!restartedAgain.mayhemAssistEnabled("autoWriteItemSets") ||
		restartedAgain.mayhemAssistEnabled("liveStyles") {
		t.Fatalf("re-enabled settings mismatch: %+v", restartedAgain.mayhemAssistSettings())
	}
}
