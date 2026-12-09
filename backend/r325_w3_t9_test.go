package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

const r325WindowModeJSON = "{\r\n  \"files\": [{\"name\":\"Game.cfg\", \"sections\":[{\"name\":\"General\",\"settings\":[{\"name\":\"WindowMode\", \"value\":\"0\"},{\"name\":\"CameraMode\",\"value\":\"2\"}]}]}]\r\n}\r\n"
const r325WindowModeINI = "; untouched\r\n[General]\r\n  WindowMode = 0  ; fullscreen\r\nCameraMode=2\r\n[HUD]\r\nWindowMode=0\r\n"

type r325T9LCUFixture struct {
	mu           sync.Mutex
	app          *app
	client       *LCUClient
	installRoot  string
	configRoot   string
	persisted    string
	gameCfg      string
	lcuSettings  map[string]map[string]any
	wrapGameCfg    bool
	phase          string
	phaseStatus    int
	phaseCalls     int
	phaseFailAfter int // >0 时第 N 次之后的 gameflow-phase 查询返回 500
	getStatus      int
	patchStatus  int
	verifyStatus int
	verifyForce  any // 非 nil 时回读强制返回该值以模拟校验失败
	saveStatus   int
	getCalls     int
	patches      []map[string]map[string]any
	methods      []string
	paths        []string
	installCalls int
}

func newR325T9LCUFixture(t *testing.T, initialWindowMode any) *r325T9LCUFixture {
	t.Helper()
	installRoot := t.TempDir()
	configRoot := filepath.Join(installRoot, "Config")
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	persisted := filepath.Join(configRoot, "PersistedSettings.json")
	gameCfg := filepath.Join(configRoot, "game.cfg")
	if err := os.WriteFile(persisted, []byte(r325WindowModeJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gameCfg, []byte(r325WindowModeINI), 0o600); err != nil {
		t.Fatal(err)
	}

	general := map[string]any{
		"CameraMode": json.Number("2"),
		"Width":      json.Number("1920"),
		"Height":     json.Number("1080"),
	}
	if initialWindowMode != nil {
		general["WindowMode"] = initialWindowMode
	}

	f := &r325T9LCUFixture{
		installRoot: installRoot,
		configRoot:  configRoot,
		persisted:   persisted,
		gameCfg:     gameCfg,
		lcuSettings: map[string]map[string]any{"General": general},
		phase:       "InProgress",
		phaseStatus: http.StatusOK,
		getStatus:   http.StatusOK,
		patchStatus: http.StatusOK,
		saveStatus:  http.StatusOK,
	}

	client := &LCUClient{
		baseURL: "https://127.0.0.1:29999",
		token:   "r325-mock-lcu-token",
		http: &http.Client{
			Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.methods = append(f.methods, r.Method)
				f.paths = append(f.paths, r.URL.Path)

				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/lol-game-settings/v1/game-settings":
					f.getCalls++
					if f.getCalls == 1 && f.getStatus != http.StatusOK {
						return r325JSONResp(f.getStatus, `{"error":"get failed"}`), nil
					}
					if f.getCalls > 1 && f.verifyStatus != 0 && f.verifyStatus != http.StatusOK {
						return r325JSONResp(f.verifyStatus, `{"error":"verify get failed"}`), nil
					}
					snapshot := map[string]map[string]any{}
					for sec, fields := range f.lcuSettings {
						cp := map[string]any{}
						for k, v := range fields {
							cp[k] = v
						}
						snapshot[sec] = cp
					}
					if f.getCalls > 1 && f.verifyForce != nil {
						if snapshot["General"] == nil {
							snapshot["General"] = map[string]any{}
						}
						snapshot["General"]["WindowMode"] = f.verifyForce
					}
					var body []byte
					if f.wrapGameCfg {
						body, _ = json.Marshal(map[string]any{"Game.cfg": snapshot})
					} else {
						body, _ = json.Marshal(snapshot)
					}
					return r325JSONResp(http.StatusOK, string(body)), nil

				case r.Method == http.MethodPatch && r.URL.Path == "/lol-game-settings/v1/game-settings":
					if f.patchStatus != http.StatusOK {
						return r325JSONResp(f.patchStatus, `{"error":"patch failed"}`), nil
					}
					raw, _ := io.ReadAll(r.Body)
					var patch map[string]map[string]any
					dec := json.NewDecoder(bytes.NewReader(raw))
					dec.UseNumber()
					if err := dec.Decode(&patch); err != nil {
						return r325JSONResp(http.StatusBadRequest, `{"error":"bad patch"}`), nil
					}
					f.patches = append(f.patches, patch)
					for sec, fields := range patch {
						if f.lcuSettings[sec] == nil {
							f.lcuSettings[sec] = map[string]any{}
						}
						for k, v := range fields {
							f.lcuSettings[sec][k] = v
						}
					}
					return r325JSONResp(http.StatusNoContent, ""), nil

				case r.Method == http.MethodGet && r.URL.Path == "/help":
					return r325JSONResp(http.StatusOK, `{"functions":{}}`), nil

				case r.Method == http.MethodPost && r.URL.Path == "/lol-game-settings/v1/save":
					return r325JSONResp(f.saveStatus, `{}`), nil

				case r.Method == http.MethodGet && r.URL.Path == "/lol-gameflow/v1/gameflow-phase":
					f.phaseCalls++
					if f.phaseStatus != http.StatusOK || (f.phaseFailAfter > 0 && f.phaseCalls > f.phaseFailAfter) {
						return r325JSONResp(http.StatusInternalServerError, `{"error":"phase failed"}`), nil
					}
					body, _ := json.Marshal(f.phase)
					return r325JSONResp(http.StatusOK, string(body)), nil

				case r.Method == http.MethodGet && r.URL.Path == "/data-store/v1/install-dir":
					f.installCalls++
					body, _ := json.Marshal(f.installRoot)
					return r325JSONResp(http.StatusOK, string(body)), nil

				case r.Method == http.MethodGet && r.URL.Path == "/riotclient/region-locale":
					return r325JSONResp(http.StatusOK, `{"region":"NA","webRegion":"na"}`), nil

				default:
					return r325JSONResp(http.StatusNotFound, `{}`), nil
				}
			}),
		},
	}

	a := r175App(t)
	a.token = "r325-t9-token"
	a.lcu = client
	a.connected = true
	f.client = client
	f.app = a
	return f
}

func r325JSONResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestR325W3T9WindowStubsNonWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("non-Windows stub test")
	}
	clientWin, clientOK := ProbeLeagueClientWindow()
	if clientOK || clientWin.Found {
		t.Fatalf("non-Windows ProbeLeagueClientWindow = (%+v, %v), want zero/false", clientWin, clientOK)
	}
	gameWin, gameOK := ProbeLeagueGameWindow()
	if gameOK || gameWin.Found {
		t.Fatalf("non-Windows ProbeLeagueGameWindow = (%+v, %v), want zero/false", gameWin, gameOK)
	}
}

func TestR325W3T9WindowModeParsingAndClassification(t *testing.T) {
	for raw, want := range map[int]string{
		0:  MayhemWindowModeFullscreen,
		1:  MayhemWindowModeWindowed,
		2:  MayhemWindowModeBorderless,
		-1: MayhemWindowModeUnknown,
		3:  MayhemWindowModeUnknown,
	} {
		if got := MayhemWindowModeFromRaw(raw); got != want {
			t.Fatalf("MayhemWindowModeFromRaw(%d) = %q, want %q", raw, got, want)
		}
	}

	for text, want := range map[string]struct {
		raw int
		ok  bool
	}{
		"fullscreen":   {0, true},
		" WINDOWED ":   {1, true},
		"Borderless":   {2, true},
		"unknown":      {-1, false},
		"invalid-mode": {-1, false},
	} {
		got, ok := MayhemWindowModeToRaw(text)
		if got != want.raw || ok != want.ok {
			t.Fatalf("MayhemWindowModeToRaw(%q) = (%d, %v), want (%d, %v)", text, got, ok, want.raw, want.ok)
		}
	}

	for text, want := range map[string]struct {
		raw int
		ok  bool
	}{
		"0":             {0, true},
		"1":             {1, true},
		"2":             {2, true},
		" 2 ; comment ": {2, true},
		"0 # comment":   {0, true},
		"2.0":           {2, true},
		"1.5":           {-1, false},
		"-1":            {-1, false},
		"3":             {-1, false},
		"":              {-1, false},
		"abc":           {-1, false},
	} {
		got, ok := ParseMayhemWindowModeRaw(text)
		if got != want.raw || ok != want.ok {
			t.Fatalf("ParseMayhemWindowModeRaw(%q) = (%d, %v), want (%d, %v)", text, got, ok, want.raw, want.ok)
		}
	}

	mon1080 := MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080}
	monLeft := MayhemWindowRect{X: -2560, Y: 0, W: 2560, H: 1440}

	cases := []struct {
		name         string
		client       MayhemWindowRect
		monitor      MayhemWindowRect
		style        uint32
		exStyle      uint32
		minimized    bool
		foreground   bool
		d3dExclusive bool
		wantMode     string
		wantRaw      int
		wantExcl     bool
	}{
		{
			name: "最小化返回unknown",
			client: mon1080, monitor: mon1080, minimized: true,
			wantMode: MayhemWindowModeUnknown, wantRaw: -1, wantExcl: false,
		},
		{
			name: "无效矩形返回unknown",
			client: MayhemWindowRect{}, monitor: mon1080,
			wantMode: MayhemWindowModeUnknown, wantRaw: -1, wantExcl: false,
		},
		{
			name: "D3D独占全屏且前台",
			client: mon1080, monitor: mon1080, foreground: true, d3dExclusive: true,
			wantMode: MayhemWindowModeFullscreen, wantRaw: 0, wantExcl: true,
		},
		{
			name: "D3D信号但游戏不在前台且无边框铺满判无边框",
			client: mon1080, monitor: mon1080, foreground: false, d3dExclusive: true,
			wantMode: MayhemWindowModeBorderless, wantRaw: 2, wantExcl: false,
		},
		{
			name: "带WS_CAPTION判窗口化",
			client: MayhemWindowRect{X: 100, Y: 80, W: 1600, H: 900}, monitor: mon1080, style: mayhemWinStyleCaption,
			wantMode: MayhemWindowModeWindowed, wantRaw: 1, wantExcl: false,
		},
		{
			name: "带WS_THICKFRAME判窗口化",
			client: MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080}, monitor: mon1080, style: mayhemWinStyleThickFrame,
			wantMode: MayhemWindowModeWindowed, wantRaw: 1, wantExcl: false,
		},
		{
			name: "铺满整屏带WS_EX_TOPMOST判独占全屏",
			client: MayhemWindowRect{X: 0, Y: 0, W: 1920, H: 1080}, monitor: mon1080, exStyle: mayhemWinExStyleTopmost,
			wantMode: MayhemWindowModeFullscreen, wantRaw: 0, wantExcl: true,
		},
		{
			name: "铺满整屏含1px误差无Topmost判无边框",
			client: MayhemWindowRect{X: 1, Y: 0, W: 1919, H: 1080}, monitor: mon1080,
			wantMode: MayhemWindowModeBorderless, wantRaw: 2, wantExcl: false,
		},
		{
			name: "负坐标副屏铺满无边框",
			client: monLeft, monitor: monLeft,
			wantMode: MayhemWindowModeBorderless, wantRaw: 2, wantExcl: false,
		},
		{
			name: "未铺满监视器且无标题栏判窗口化",
			client: MayhemWindowRect{X: 160, Y: 90, W: 1600, H: 900}, monitor: mon1080,
			wantMode: MayhemWindowModeWindowed, wantRaw: 1, wantExcl: false,
		},
		{
			name: "缺少监视器信息返回unknown",
			client: mon1080, monitor: MayhemWindowRect{},
			wantMode: MayhemWindowModeUnknown, wantRaw: -1, wantExcl: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode, raw, excl := ClassifyMayhemGameWindowMode(tc.client, tc.monitor, tc.style, tc.exStyle, tc.minimized, tc.foreground, tc.d3dExclusive)
			if mode != tc.wantMode || raw != tc.wantRaw || excl != tc.wantExcl {
				t.Fatalf("got (%q, %d, %v), want (%q, %d, %v)", mode, raw, excl, tc.wantMode, tc.wantRaw, tc.wantExcl)
			}
		})
	}
}

func TestR325W3T9WindowDPIScalingAndAspectRatio(t *testing.T) {
	dip100, scale100 := ScaleMayhemRectToDIP(MayhemWindowRect{X: 160, Y: 90, W: 1600, H: 900}, 96)
	if scale100 != 1.0 || dip100 != (MayhemWindowRect{X: 160, Y: 90, W: 1600, H: 900}) {
		t.Fatalf("100%% DPI = (%+v, %v)", dip100, scale100)
	}

	dip125, scale125 := ScaleMayhemRectToDIP(MayhemWindowRect{X: 200, Y: 100, W: 2000, H: 1125}, 120)
	if scale125 != 1.25 || dip125 != (MayhemWindowRect{X: 160, Y: 80, W: 1600, H: 900}) {
		t.Fatalf("125%% DPI = (%+v, %v)", dip125, scale125)
	}

	dip150Neg, scale150 := ScaleMayhemRectToDIP(MayhemWindowRect{X: -1920, Y: -150, W: 2400, H: 1350}, 144)
	if scale150 != 1.5 || dip150Neg != (MayhemWindowRect{X: -1280, Y: -100, W: 1600, H: 900}) {
		t.Fatalf("150%% negative coords = (%+v, %v)", dip150Neg, scale150)
	}

	dipFallback, scaleFallback := ScaleMayhemRectToDIP(MayhemWindowRect{X: 10, Y: 20, W: 1280, H: 720}, 0)
	if scaleFallback != 1.0 || dipFallback != (MayhemWindowRect{X: 10, Y: 20, W: 1280, H: 720}) {
		t.Fatalf("invalid DPI fallback = (%+v, %v)", dipFallback, scaleFallback)
	}

	dipInvalid, _ := ScaleMayhemRectToDIP(MayhemWindowRect{X: 10, Y: 20, W: 0, H: 720}, 144)
	if dipInvalid.Valid() {
		t.Fatalf("expected invalid rect for zero width, got %+v", dipInvalid)
	}

	for _, okRect := range []MayhemWindowRect{
		{W: 1600, H: 900},
		{W: 1280, H: 720},
		{W: 1920, H: 1080},
	} {
		if !MayhemClientWindowAspectValid(okRect) {
			t.Fatalf("expected valid 16:9 rect: %+v", okRect)
		}
	}
	for _, badRect := range []MayhemWindowRect{
		{W: 2878, H: 1798}, // 16:10
		{W: 1024, H: 768},  // 4:3
		{W: 2560, H: 1080}, // 21:9
		{W: 0, H: 900},
	} {
		if MayhemClientWindowAspectValid(badRect) {
			t.Fatalf("expected invalid 16:9 rect: %+v", badRect)
		}
	}
}

func TestR325W3T9WindowRectPhysicalContractAndMultiMonitorDIP(t *testing.T) {
	// 验证结构体 JSON 契约：clientRect 保持约定的物理像素，DIP 另起 clientRectDip，不再导出 physicalRect。
	rightMon := MayhemWindowRect{X: 1920, Y: 0, W: 3840, H: 2160}
	phys := MayhemWindowRect{X: 2240, Y: 180, W: 3200, H: 1800}
	dip, scale := ScaleMayhemRectToDIPOnMonitor(phys, rightMon, 192)
	if scale != 2.0 || dip != (MayhemWindowRect{X: 2080, Y: 90, W: 1600, H: 900}) {
		t.Fatalf("right 200%% monitor DIP = (%+v, %v), want ({2080 90 1600 900}, 2)", dip, scale)
	}

	clientWin := MayhemClientWindow{
		Found:         true,
		Visible:       true,
		Foreground:    true,
		DPI:           192,
		ScaleFactor:   scale,
		ClientRect:    phys,
		ClientRectDip: dip,
		MonitorRect:   rightMon,
	}
	rawClient, err := json.Marshal(clientWin)
	if err != nil {
		t.Fatal(err)
	}
	var clientJSON map[string]json.RawMessage
	if err := json.Unmarshal(rawClient, &clientJSON); err != nil {
		t.Fatal(err)
	}
	if _, hasOld := clientJSON["physicalRect"]; hasOld {
		t.Fatalf("MayhemClientWindow should not export physicalRect; clientRect must hold physical pixels: %s", rawClient)
	}
	var gotClientPhys, gotClientDip MayhemWindowRect
	if err := json.Unmarshal(clientJSON["clientRect"], &gotClientPhys); err != nil || gotClientPhys != phys {
		t.Fatalf("clientRect json = %s, want physical %+v", clientJSON["clientRect"], phys)
	}
	if err := json.Unmarshal(clientJSON["clientRectDip"], &gotClientDip); err != nil || gotClientDip != dip {
		t.Fatalf("clientRectDip json = %s, want dip %+v", clientJSON["clientRectDip"], dip)
	}

	gameWin := MayhemGameWindow{
		Found:               true,
		Visible:             true,
		DPI:                 192,
		ScaleFactor:         scale,
		ClientRect:          phys,
		ClientRectDip:       dip,
		MonitorRect:         rightMon,
		WindowMode:          MayhemWindowModeBorderless,
		WindowModeRaw:       MayhemWindowModeRawBorderless,
		ExclusiveFullscreen: false,
	}
	rawGame, err := json.Marshal(gameWin)
	if err != nil {
		t.Fatal(err)
	}
	var gameJSON map[string]json.RawMessage
	if err := json.Unmarshal(rawGame, &gameJSON); err != nil {
		t.Fatal(err)
	}
	if _, hasOld := gameJSON["physicalRect"]; hasOld {
		t.Fatalf("MayhemGameWindow should not export physicalRect; clientRect must hold physical pixels: %s", rawGame)
	}
	var gotGamePhys, gotGameDip MayhemWindowRect
	if err := json.Unmarshal(gameJSON["clientRect"], &gotGamePhys); err != nil || gotGamePhys != phys {
		t.Fatalf("game clientRect json = %s, want physical %+v", gameJSON["clientRect"], phys)
	}
	if err := json.Unmarshal(gameJSON["clientRectDip"], &gotGameDip); err != nil || gotGameDip != dip {
		t.Fatalf("game clientRectDip json = %s, want dip %+v", gameJSON["clientRectDip"], dip)
	}

	// 覆盖异 DPI 多屏换算场景：以窗口所在显示器物理原点与该显示器 DPI 为基准。
	cases := []struct {
		name      string
		phys      MayhemWindowRect
		monitor   MayhemWindowRect
		dpi       uint32
		wantDIP   MayhemWindowRect
		wantScale float64
	}{
		{
			name:      "主屏100%_右副屏200%4K_铺满副屏原点不漂移",
			phys:      MayhemWindowRect{X: 1920, Y: 0, W: 3840, H: 2160},
			monitor:   MayhemWindowRect{X: 1920, Y: 0, W: 3840, H: 2160},
			dpi:       192,
			wantDIP:   MayhemWindowRect{X: 1920, Y: 0, W: 1920, H: 1080},
			wantScale: 2.0,
		},
		{
			name:      "主屏100%_右副屏200%4K_副屏内偏移按副屏DPI缩放",
			phys:      MayhemWindowRect{X: 2240, Y: 180, W: 3200, H: 1800},
			monitor:   MayhemWindowRect{X: 1920, Y: 0, W: 3840, H: 2160},
			dpi:       192,
			wantDIP:   MayhemWindowRect{X: 2080, Y: 90, W: 1600, H: 900},
			wantScale: 2.0,
		},
		{
			name:      "主屏100%_左副屏150%_负坐标原点基准",
			phys:      MayhemWindowRect{X: -2580, Y: 150, W: 2400, H: 1350},
			monitor:   MayhemWindowRect{X: -2880, Y: 0, W: 2880, H: 1620},
			dpi:       144,
			wantDIP:   MayhemWindowRect{X: -2680, Y: 100, W: 1600, H: 900},
			wantScale: 1.5,
		},
		{
			name:      "主屏100%_下副屏125%_Y原点基准",
			phys:      MayhemWindowRect{X: 200, Y: 1180, W: 2000, H: 1125},
			monitor:   MayhemWindowRect{X: 0, Y: 1080, W: 2560, H: 1440},
			dpi:       120,
			wantDIP:   MayhemWindowRect{X: 160, Y: 1160, W: 1600, H: 900},
			wantScale: 1.25,
		},
		{
			name:      "主屏150%_右副屏100%_副屏按自身100%DPI不误缩",
			phys:      MayhemWindowRect{X: 3040, Y: 90, W: 1600, H: 900},
			monitor:   MayhemWindowRect{X: 2880, Y: 0, W: 1920, H: 1080},
			dpi:       96,
			wantDIP:   MayhemWindowRect{X: 3040, Y: 90, W: 1600, H: 900},
			wantScale: 1.0,
		},
		{
			name:      "主屏150%_原点(0,0)正常缩放",
			phys:      MayhemWindowRect{X: 240, Y: 135, W: 2400, H: 1350},
			monitor:   MayhemWindowRect{X: 0, Y: 0, W: 2880, H: 1620},
			dpi:       144,
			wantDIP:   MayhemWindowRect{X: 160, Y: 90, W: 1600, H: 900},
			wantScale: 1.5,
		},
		{
			name:      "无显示器信息时回退(0,0)原点",
			phys:      MayhemWindowRect{X: 240, Y: 135, W: 2400, H: 1350},
			monitor:   MayhemWindowRect{},
			dpi:       144,
			wantDIP:   MayhemWindowRect{X: 160, Y: 90, W: 1600, H: 900},
			wantScale: 1.5,
		},
		{
			name:      "非法DPI回退96且保持物理坐标",
			phys:      MayhemWindowRect{X: 1920, Y: 100, W: 1600, H: 900},
			monitor:   MayhemWindowRect{X: 1920, Y: 0, W: 1920, H: 1080},
			dpi:       0,
			wantDIP:   MayhemWindowRect{X: 1920, Y: 100, W: 1600, H: 900},
			wantScale: 1.0,
		},
		{
			name:      "无效窗口矩形返回零值",
			phys:      MayhemWindowRect{X: 1920, Y: 0, W: 0, H: 900},
			monitor:   MayhemWindowRect{X: 1920, Y: 0, W: 3840, H: 2160},
			dpi:       192,
			wantDIP:   MayhemWindowRect{},
			wantScale: 2.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, gotScale := ScaleMayhemRectToDIPOnMonitor(tc.phys, tc.monitor, tc.dpi)
			if got != tc.wantDIP || gotScale != tc.wantScale {
				t.Fatalf("ScaleMayhemRectToDIPOnMonitor(%+v, %+v, %d) = (%+v, %v), want (%+v, %v)",
					tc.phys, tc.monitor, tc.dpi, got, gotScale, tc.wantDIP, tc.wantScale)
			}
		})
	}
}

func TestR325W3T9WindowsSourceNeverOpensGameProcess(t *testing.T) {
	files := []string{
		"mayhem_window.go",
		"mayhem_window_windows.go",
		"mayhem_window_other.go",
		"mayhem_runtime_state.go",
	}
	forbidden := []string{
		"OpenProcess",
		"ReadProcessMemory",
		"WriteProcessMemory",
		"VirtualAllocEx",
		"CreateRemoteThread",
		"SetWindowsHookEx",
		"gameCameraProcessRunning",
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		text := string(raw)
		for _, token := range forbidden {
			// 仅允许在注释中出现警示语，禁止出现任何代码调用或标识符引用。
			for _, line := range strings.Split(text, "\n") {
				code := line
				if idx := strings.Index(code, "//"); idx >= 0 {
					code = code[:idx]
				}
				if strings.Contains(code, token) {
					t.Fatalf("%s contains forbidden API/reference %q in code line: %s", file, token, strings.TrimSpace(line))
				}
			}
		}
	}
	winRaw, err := os.ReadFile("mayhem_window_windows.go")
	if err != nil {
		t.Fatal(err)
	}
	winSrc := string(winRaw)
	if !strings.Contains(winSrc, "nativeProcessSnapshot(false,") {
		t.Fatal("mayhem_window_windows.go must verify process PIDs via read-only nativeProcessSnapshot(false, ...)")
	}
	// T9-2 守卫：Z 序遍历上限至少 4096 且不得回退至 256。
	if mayhemLocateWindowMaxSteps < 4096 {
		t.Fatalf("mayhemLocateWindowMaxSteps = %d, want >= 4096", mayhemLocateWindowMaxSteps)
	}
	if !strings.Contains(winSrc, "step < mayhemLocateWindowMaxSteps") || strings.Contains(winSrc, "step < 256") {
		t.Fatal("mayhem_window_windows.go must use mayhemLocateWindowMaxSteps (>= 4096) instead of 256")
	}
	// T9-3 守卫：Windows 探测必须按窗口所在显示器原点与 DPI 换算 ClientRectDip，且 ClientRect 保持物理像素。
	if !strings.Contains(winSrc, "ScaleMayhemRectToDIPOnMonitor(phys, monRect, dpi)") {
		t.Fatal("mayhem_window_windows.go must compute ClientRectDip via ScaleMayhemRectToDIPOnMonitor")
	}
	if !strings.Contains(winSrc, "ClientRect:          phys") || !strings.Contains(winSrc, "result.ClientRect = phys") {
		t.Fatal("mayhem_window_windows.go must assign physical pixels to ClientRect")
	}
}

func TestR325W3T9RuntimeStateFromLCUAndFallback(t *testing.T) {
	origGameProbe := probeLeagueGameWindowFn
	t.Cleanup(func() {
		probeLeagueGameWindowFn = origGameProbe
		RegisterMayhemRuntimeStatusProvider(nil)
	})
	probeLeagueGameWindowFn = func() (MayhemGameWindow, bool) {
		return MayhemGameWindow{}, false
	}

	t.Run("LCU独占全屏且只读无写入", func(t *testing.T) {
		f := newR325T9LCUFixture(t, json.Number("0"))
		rec := httptest.NewRecorder()
		f.app.handleMayhemRuntimeState(rec, httptest.NewRequest(http.MethodGet, "/api/mayhem/runtime-state", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control=%q want no-store", got)
		}
		var state MayhemRuntimeState
		if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
			t.Fatal(err)
		}
		if state.WindowMode != "fullscreen" || state.WindowModeRaw != 0 || !state.ExclusiveFullscreen {
			t.Fatalf("unexpected window state: %+v", state)
		}
		if state.RecognizerState != "off" || state.OverlayMode != "log-only" {
			t.Fatalf("unexpected placeholder state: %+v", state)
		}
		for _, m := range f.methods {
			if m != http.MethodGet {
				t.Fatalf("runtime-state issued non-GET LCU method: %v", f.methods)
			}
		}
	})

	t.Run("LCU嵌套Game.cfg与字符串值2解析无边框", func(t *testing.T) {
		probeLeagueGameWindowFn = func() (MayhemGameWindow, bool) { return MayhemGameWindow{}, false }
		f := newR325T9LCUFixture(t, "2")
		f.wrapGameCfg = true
		rec := httptest.NewRecorder()
		f.app.handleMayhemRuntimeState(rec, httptest.NewRequest(http.MethodGet, "/api/mayhem/runtime-state", nil))
		var state MayhemRuntimeState
		if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
			t.Fatal(err)
		}
		if state.WindowMode != "borderless" || state.WindowModeRaw != 2 || state.ExclusiveFullscreen {
			t.Fatalf("unexpected nested borderless state: %+v", state)
		}
	})

	t.Run("T9-1局内切无边框后LCU为2但实机仍独占全屏_以实机为准", func(t *testing.T) {
		probeLeagueGameWindowFn = func() (MayhemGameWindow, bool) {
			return MayhemGameWindow{
				Found:               true,
				Visible:             true,
				Foreground:          true,
				WindowMode:          MayhemWindowModeFullscreen,
				WindowModeRaw:       MayhemWindowModeRawFullscreen,
				ExclusiveFullscreen: true,
			}, true
		}
		f := newR325T9LCUFixture(t, json.Number("2"))
		state := f.app.CurrentMayhemRuntimeState(context.Background())
		if state.WindowMode != "borderless" || state.WindowModeRaw != 2 || !state.ExclusiveFullscreen {
			t.Fatalf("in-game LCU=borderless + live=fullscreen => %+v, want windowMode=borderless & exclusiveFullscreen=true", state)
		}
	})

	t.Run("T9-1局内LCU配置为0但实机仍无边框_以实机为准", func(t *testing.T) {
		probeLeagueGameWindowFn = func() (MayhemGameWindow, bool) {
			return MayhemGameWindow{
				Found:               true,
				Visible:             true,
				Foreground:          true,
				WindowMode:          MayhemWindowModeBorderless,
				WindowModeRaw:       MayhemWindowModeRawBorderless,
				ExclusiveFullscreen: false,
			}, true
		}
		f := newR325T9LCUFixture(t, json.Number("0"))
		state := f.app.CurrentMayhemRuntimeState(context.Background())
		if state.WindowMode != "fullscreen" || state.WindowModeRaw != 0 || state.ExclusiveFullscreen {
			t.Fatalf("in-game LCU=fullscreen + live=borderless => %+v, want windowMode=fullscreen & exclusiveFullscreen=false", state)
		}
	})

	t.Run("T9-1实机游戏窗最小化返回unknown时回退LCU", func(t *testing.T) {
		probeLeagueGameWindowFn = func() (MayhemGameWindow, bool) {
			return MayhemGameWindow{
				Found:               true,
				Minimized:           true,
				WindowMode:          MayhemWindowModeUnknown,
				WindowModeRaw:       MayhemWindowModeRawUnknown,
				ExclusiveFullscreen: false,
			}, true
		}
		f := newR325T9LCUFixture(t, json.Number("0"))
		state := f.app.CurrentMayhemRuntimeState(context.Background())
		if state.WindowMode != "fullscreen" || state.WindowModeRaw != 0 || !state.ExclusiveFullscreen {
			t.Fatalf("minimized game window should fallback exclusiveFullscreen to LCU: %+v", state)
		}
	})

	t.Run("LCU未连接回退Win32游戏窗探测", func(t *testing.T) {
		probeLeagueGameWindowFn = func() (MayhemGameWindow, bool) {
			return MayhemGameWindow{
				Found:               true,
				WindowMode:          MayhemWindowModeFullscreen,
				WindowModeRaw:       0,
				ExclusiveFullscreen: true,
			}, true
		}
		offline := &app{}
		state := offline.CurrentMayhemRuntimeState(context.Background())
		if state.WindowMode != "fullscreen" || state.WindowModeRaw != 0 || !state.ExclusiveFullscreen {
			t.Fatalf("fallback state = %+v", state)
		}
	})

	t.Run("LCU与窗口探测均不可用返回unknown", func(t *testing.T) {
		probeLeagueGameWindowFn = func() (MayhemGameWindow, bool) { return MayhemGameWindow{}, false }
		offline := &app{}
		state := offline.CurrentMayhemRuntimeState(context.Background())
		if state.WindowMode != "unknown" || state.WindowModeRaw != -1 || state.ExclusiveFullscreen {
			t.Fatalf("unknown state = %+v", state)
		}
	})

	t.Run("T11状态提供者挂点覆盖与清除", func(t *testing.T) {
		RegisterMayhemRuntimeStatusProvider(func(*app) (string, string) {
			return "running", "log-only"
		})
		state := (&app{}).CurrentMayhemRuntimeState(context.Background())
		if state.RecognizerState != "running" || state.OverlayMode != "log-only" {
			t.Fatalf("registered provider state = %+v", state)
		}
		RegisterMayhemRuntimeStatusProvider(nil)
		state = (&app{}).CurrentMayhemRuntimeState(context.Background())
		if state.RecognizerState != "off" || state.OverlayMode != "log-only" {
			t.Fatalf("cleared provider state = %+v", state)
		}
	})
}

func TestR325W3T9BorderlessSuccessInGameSkipsDisk(t *testing.T) {
	origProc := mayhemGameProcessRunningFn
	t.Cleanup(func() { mayhemGameProcessRunningFn = origProc })

	t.Run("局内InProgress单字段PATCH并保留数字类型且不改磁盘", func(t *testing.T) {
		mayhemGameProcessRunningFn = func() (bool, error) { return false, nil }
		f := newR325T9LCUFixture(t, json.Number("0"))
		f.phase = "InProgress"

		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp MayhemWindowModeBorderlessResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.WindowMode != "borderless" || resp.WindowModeRaw != 2 || !resp.EffectiveNextGame || !resp.Saved {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if len(f.patches) != 1 {
			t.Fatalf("patches count=%d want 1", len(f.patches))
		}
		patchRaw, _ := json.Marshal(f.patches[0])
		if string(patchRaw) != `{"General":{"WindowMode":2}}` {
			t.Fatalf("patch=%s want single numeric field", patchRaw)
		}
		if f.installCalls != 0 {
			t.Fatalf("in-game should not locate/touch disk, installCalls=%d", f.installCalls)
		}
		if got := r325ReadFile(t, f.persisted); got != r325WindowModeJSON {
			t.Fatalf("PersistedSettings.json modified during game")
		}
		if got := r325ReadFile(t, f.gameCfg); got != r325WindowModeINI {
			t.Fatalf("game.cfg modified during game")
		}
		events := r175Events(t, f.app, "mayhem_window_mode_borderless")
		if len(events) == 0 {
			t.Fatal("expected mayhem_window_mode_borderless diagnostic event")
		}
		lastEvent := events[len(events)-1]
		if lastEvent["result"] != "ok" || lastEvent["lcu_before"] != "0" || lastEvent["lcu_after"] != "2" || lastEvent["file_skipped"] != "in_game" {
			t.Fatalf("unexpected diagnostic event: %+v", lastEvent)
		}
		eventJSON, _ := json.Marshal(lastEvent)
		if strings.Contains(string(eventJSON), f.installRoot) || strings.Contains(string(eventJSON), f.app.token) {
			t.Fatalf("diagnostic event leaked path or token: %s", eventJSON)
		}
	})

	t.Run("原值为字符串时保留字符串类型且进程运行中不改磁盘", func(t *testing.T) {
		mayhemGameProcessRunningFn = func() (bool, error) { return true, nil }
		f := newR325T9LCUFixture(t, "0")
		f.phase = "Lobby"

		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp MayhemWindowModeBorderlessResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if !resp.EffectiveNextGame || !resp.Saved {
			t.Fatalf("expected effectiveNextGame=true when game process running: %+v", resp)
		}
		patchRaw, _ := json.Marshal(f.patches[0])
		if string(patchRaw) != `{"General":{"WindowMode":"2"}}` {
			t.Fatalf("patch=%s want preserved string type", patchRaw)
		}
		if got := r325ReadFile(t, f.persisted); got != r325WindowModeJSON {
			t.Fatalf("disk modified while game process running")
		}
	})

	t.Run("非Windows进程快照不可用时保守跳过磁盘且effectiveNextGame为true", func(t *testing.T) {
		mayhemGameProcessRunningFn = func() (bool, error) { return false, errors.New("unsupported") }
		f := newR325T9LCUFixture(t, json.Number("0"))
		f.phase = "Lobby"

		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp MayhemWindowModeBorderlessResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if !resp.EffectiveNextGame || !resp.Saved {
			t.Fatalf("expected conservative effectiveNextGame=true when process check unavailable: %+v", resp)
		}
		if got := r325ReadFile(t, f.persisted); got != r325WindowModeJSON {
			t.Fatalf("disk should be skipped when process check is unavailable")
		}
		events := r175Events(t, f.app, "mayhem_window_mode_borderless")
		if len(events) == 0 || events[len(events)-1]["file_skipped"] != "process_check_unavailable" {
			t.Fatalf("expected file_skipped=process_check_unavailable diagnostic event: %+v", events)
		}
	})
}

func TestR325W3T9BorderlessOutOfGameSyncsDiskRespectsReadOnlyAndSymlink(t *testing.T) {
	origProc := mayhemGameProcessRunningFn
	t.Cleanup(func() { mayhemGameProcessRunningFn = origProc })
	mayhemGameProcessRunningFn = func() (bool, error) { return false, nil }

	t.Run("局外可写配置文件同步单值且保留全部其它字节", func(t *testing.T) {
		f := newR325T9LCUFixture(t, json.Number("0"))
		f.phase = "Lobby"

		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp MayhemWindowModeBorderlessResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.EffectiveNextGame || !resp.Saved {
			t.Fatalf("out-of-game response = %+v", resp)
		}
		wantJSON := strings.Replace(r325WindowModeJSON, `"value":"0"`, `"value":"2"`, 1)
		if got := r325ReadFile(t, f.persisted); got != wantJSON {
			t.Fatalf("PersistedSettings.json mismatch:\ngot:  %q\nwant: %q", got, wantJSON)
		}
		wantINI := strings.Replace(r325WindowModeINI, "WindowMode = 0", "WindowMode = 2", 1)
		if got := r325ReadFile(t, f.gameCfg); got != wantINI {
			t.Fatalf("game.cfg mismatch:\ngot:  %q\nwant: %q", got, wantINI)
		}
	})

	t.Run("只读锁定文件绝不强行解锁修改", func(t *testing.T) {
		f := newR325T9LCUFixture(t, json.Number("0"))
		f.phase = "Lobby"
		if err := os.Chmod(f.persisted, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.persisted, 0o600) })

		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if got := r325ReadFile(t, f.persisted); got != r325WindowModeJSON {
			t.Fatalf("read-only PersistedSettings.json must not be modified")
		}
		info, err := os.Stat(f.persisted)
		if err != nil || !gameSettingsReadOnly(f.persisted, info) {
			t.Fatalf("read-only bit must remain intact: err=%v mode=%v", err, info.Mode())
		}
	})

	t.Run("符号链接路径拒绝写入", func(t *testing.T) {
		f := newR325T9LCUFixture(t, json.Number("0"))
		f.phase = "Lobby"
		outside := filepath.Join(t.TempDir(), "outside.json")
		if err := os.WriteFile(outside, []byte(r325WindowModeJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(f.persisted); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, f.persisted); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}

		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if got := r325ReadFile(t, outside); got != r325WindowModeJSON {
			t.Fatalf("symlink target outside install root must never be modified")
		}
	})
}

func TestR325W3T9BorderlessAlreadyBorderlessAndSaveUnsupported(t *testing.T) {
	origProc := mayhemGameProcessRunningFn
	t.Cleanup(func() { mayhemGameProcessRunningFn = origProc })
	mayhemGameProcessRunningFn = func() (bool, error) { return true, nil }

	t.Run("已为无边框时跳过PATCH", func(t *testing.T) {
		f := newR325T9LCUFixture(t, json.Number("2"))
		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if len(f.patches) != 0 {
			t.Fatalf("expected 0 patches when already borderless, got %d", len(f.patches))
		}
		var resp MayhemWindowModeBorderlessResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if !resp.Saved || resp.WindowMode != "borderless" || resp.WindowModeRaw != 2 {
			t.Fatalf("unexpected response: %+v", resp)
		}
	})

	t.Run("save端点404时仍200且saved为false", func(t *testing.T) {
		f := newR325T9LCUFixture(t, json.Number("0"))
		f.saveStatus = http.StatusNotFound
		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp MayhemWindowModeBorderlessResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.Saved {
			t.Fatalf("expected saved=false when /save returns 404: %+v", resp)
		}
	})

	t.Run("LCU初始缺少WindowMode键时补写数字2并回读校验", func(t *testing.T) {
		f := newR325T9LCUFixture(t, nil)
		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		patchRaw, _ := json.Marshal(f.patches[0])
		if string(patchRaw) != `{"General":{"WindowMode":2}}` {
			t.Fatalf("patch=%s want numeric 2", patchRaw)
		}
	})
}

func TestR325W3T9BorderlessErrorCodes(t *testing.T) {
	origLicense := mayhemLicenseSideEffectFn
	t.Cleanup(func() { mayhemLicenseSideEffectFn = origLicense })

	t.Run("400非法请求体", func(t *testing.T) {
		f := newR325T9LCUFixture(t, json.Number("0"))
		for _, body := range []string{`{bad`, `{"unknown":1}`, `[]`, `{}{}`, strings.Repeat(" ", 5000)} {
			rec := httptest.NewRecorder()
			f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(body)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("body=%q status=%d want 400", body, rec.Code)
			}
		}
		if len(f.patches) != 0 {
			t.Fatal("invalid request must not patch LCU")
		}
	})

	t.Run("403授权失效", func(t *testing.T) {
		mayhemLicenseSideEffectFn = func(*app, context.Context) error { return errLicenseLocked }
		f := newR325T9LCUFixture(t, json.Number("0"))
		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status=%d want 403 body=%s", rec.Code, rec.Body.String())
		}
		if len(f.methods) != 0 {
			t.Fatalf("license failure must not touch LCU: %v", f.methods)
		}
		mayhemLicenseSideEffectFn = origLicense
	})

	t.Run("409未连接客户端", func(t *testing.T) {
		offline := &app{}
		rec := httptest.NewRecorder()
		offline.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("status=%d want 409 body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("409无法确认对局阶段_HTTP失败时不写LCU也不写盘", func(t *testing.T) {
		origProc := mayhemGameProcessRunningFn
		t.Cleanup(func() { mayhemGameProcessRunningFn = origProc })
		mayhemGameProcessRunningFn = func() (bool, error) { return false, nil }

		f := newR325T9LCUFixture(t, json.Number("0"))
		f.phaseStatus = http.StatusInternalServerError
		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("status=%d want 409 body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"gameflowPhaseUnknown"`) {
			t.Fatalf("body=%s want gameflowPhaseUnknown", rec.Body.String())
		}
		if len(f.patches) != 0 || f.installCalls != 0 {
			t.Fatalf("unknown phase must not patch LCU or touch disk: patches=%d installCalls=%d", len(f.patches), f.installCalls)
		}
		if got := r325ReadFile(t, f.persisted); got != r325WindowModeJSON {
			t.Fatalf("PersistedSettings.json modified when phase unknown")
		}
		if got := r325ReadFile(t, f.gameCfg); got != r325WindowModeINI {
			t.Fatalf("game.cfg modified when phase unknown")
		}
		events := r175Events(t, f.app, "mayhem_window_mode_borderless")
		if len(events) == 0 || events[len(events)-1]["result"] != "phase_unknown" || events[len(events)-1]["file_skipped"] != "phase_unknown" {
			t.Fatalf("unexpected diagnostic event for unknown phase: %+v", events)
		}
	})

	t.Run("409无法确认对局阶段_空白phase时不写LCU也不写盘", func(t *testing.T) {
		origProc := mayhemGameProcessRunningFn
		t.Cleanup(func() { mayhemGameProcessRunningFn = origProc })
		mayhemGameProcessRunningFn = func() (bool, error) { return false, nil }

		f := newR325T9LCUFixture(t, json.Number("0"))
		f.phase = "   "
		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("status=%d want 409 body=%s", rec.Code, rec.Body.String())
		}
		if len(f.patches) != 0 || f.installCalls != 0 {
			t.Fatalf("blank phase must not patch LCU or touch disk: patches=%d installCalls=%d", len(f.patches), f.installCalls)
		}
		if got := r325ReadFile(t, f.persisted); got != r325WindowModeJSON {
			t.Fatalf("PersistedSettings.json modified when phase blank")
		}
	})

	t.Run("409写盘前复核对局阶段失败时不写盘且返409", func(t *testing.T) {
		origProc := mayhemGameProcessRunningFn
		t.Cleanup(func() { mayhemGameProcessRunningFn = origProc })
		mayhemGameProcessRunningFn = func() (bool, error) { return false, nil }

		f := newR325T9LCUFixture(t, json.Number("0"))
		f.phase = "Lobby"
		f.phaseFailAfter = 1
		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("status=%d want 409 body=%s", rec.Code, rec.Body.String())
		}
		if f.installCalls != 0 {
			t.Fatalf("recheck phase failure must not touch disk: installCalls=%d", f.installCalls)
		}
		if got := r325ReadFile(t, f.persisted); got != r325WindowModeJSON {
			t.Fatalf("PersistedSettings.json modified after phase recheck failed")
		}
	})

	t.Run("502读取失败", func(t *testing.T) {
		f := newR325T9LCUFixture(t, json.Number("0"))
		f.getStatus = http.StatusInternalServerError
		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status=%d want 502", rec.Code)
		}
	})

	t.Run("502写入PATCH失败", func(t *testing.T) {
		f := newR325T9LCUFixture(t, json.Number("0"))
		f.patchStatus = http.StatusInternalServerError
		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status=%d want 502", rec.Code)
		}
	})

	t.Run("502回读校验值不符", func(t *testing.T) {
		f := newR325T9LCUFixture(t, json.Number("0"))
		f.verifyForce = json.Number("0")
		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status=%d want 502 body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("502保存save返回500", func(t *testing.T) {
		f := newR325T9LCUFixture(t, json.Number("0"))
		f.saveStatus = http.StatusInternalServerError
		rec := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/window-mode/borderless", strings.NewReader(`{}`)))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status=%d want 502 body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestR325W3T9WindowModeBytesReplacement(t *testing.T) {
	next, before, err := replaceWindowModeBytes([]byte(r325WindowModeJSON), true, 2)
	if err != nil || before != "0" || !strings.Contains(string(next), `"value":"2"`) || !strings.Contains(string(next), `"CameraMode","value":"2"`) {
		t.Fatalf("json replace failed: err=%v before=%q next=%q", err, before, string(next))
	}

	numJSON := `{"General":{"WindowMode":0,"Other":1}}`
	nextNum, beforeNum, err := replaceWindowModeBytes([]byte(numJSON), true, 2)
	if err != nil || beforeNum != "0" || string(nextNum) != `{"General":{"WindowMode":2,"Other":1}}` {
		t.Fatalf("numeric json replace failed: err=%v before=%q next=%q", err, beforeNum, string(nextNum))
	}

	nextINI, beforeINI, err := replaceWindowModeBytes([]byte("\ufeff"+r325WindowModeINI), false, 2)
	if err != nil || beforeINI != "0" || !strings.Contains(string(nextINI), "WindowMode = 2  ; fullscreen") || !strings.Contains(string(nextINI), "[HUD]\r\nWindowMode=0\r\n") {
		t.Fatalf("ini replace failed: err=%v before=%q next=%q", err, beforeINI, string(nextINI))
	}

	for _, bad := range []string{"", "{", `{"General":{"CameraMode":2}}`, `{"General":{"WindowMode":9}}`} {
		if _, _, err := replaceWindowModeBytes([]byte(bad), true, 2); err == nil {
			t.Fatalf("expected error for invalid json %q", bad)
		}
	}
	if _, _, err := replaceWindowModeBytes([]byte("[General]\nWindowMode=0\nWindowMode=1\n"), false, 2); err == nil {
		t.Fatal("expected error for duplicate INI WindowMode")
	}
	if _, _, err := replaceWindowModeBytes([]byte(r325WindowModeJSON), true, 9); err == nil {
		t.Fatal("expected error for out-of-range target mode")
	}
}

func TestR325W3T9RoutesAuthMethodAndPostOnlyEndToEnd(t *testing.T) {
	origProc := mayhemGameProcessRunningFn
	origGameProbe := probeLeagueGameWindowFn
	t.Cleanup(func() {
		mayhemGameProcessRunningFn = origProc
		probeLeagueGameWindowFn = origGameProbe
	})
	mayhemGameProcessRunningFn = func() (bool, error) { return true, nil }
	probeLeagueGameWindowFn = func() (MayhemGameWindow, bool) { return MayhemGameWindow{}, false }

	f := newR325T9LCUFixture(t, json.Number("0"))
	listener, err := listenLocalUI("127.0.0.1:0", false)
	if err != nil {
		t.Fatal(err)
	}
	mux := f.app.newLocalUIMux(fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html>")},
	})
	handler := f.app.localUIHandler(listener, mux)
	if licenseBuildEnabled {
		// license 构建模式下无授权管理器时 localUIHandler 会先拦截返回 403；
		// 先验证该门禁，再通过不含 license 门禁的同源安全链验证路由/token/方法端到端行为。
		gateSrv := &http.Server{Handler: handler}
		gateListener, gateErr := listenLocalUI("127.0.0.1:0", false)
		if gateErr != nil {
			t.Fatal(gateErr)
		}
		gateSrv.Handler = f.app.localUIHandler(gateListener, mux)
		go func() { _ = gateSrv.Serve(gateListener) }()
		reqGate, _ := http.NewRequest(http.MethodPost, "http://"+gateListener.Addr().String()+"/api/mayhem/window-mode/borderless", strings.NewReader(`{}`))
		reqGate.Header.Set("X-Local-Token", f.app.token)
		respGate, err := (&http.Client{}).Do(reqGate)
		_ = gateSrv.Close()
		if err != nil {
			t.Fatal(err)
		}
		respGate.Body.Close()
		if respGate.StatusCode != http.StatusForbidden {
			t.Fatalf("license gate status=%d want 403", respGate.StatusCode)
		}
		handler = f.app.trackLocalHTTP(securityHeaders(localUIHostGuard(listener, mux)))
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(listener) }()
	defer srv.Close()

	baseURL := "http://" + listener.Addr().String()
	httpClient := &http.Client{}

	t.Run("未鉴权与错误token均返回401", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/mayhem/runtime-state"},
			{http.MethodPost, "/api/mayhem/window-mode/borderless"},
		} {
			req, _ := http.NewRequest(tc.method, baseURL+tc.path, strings.NewReader(`{}`))
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s %s unauth status=%d want 401", tc.method, tc.path, resp.StatusCode)
			}

			reqWrong, _ := http.NewRequest(tc.method, baseURL+tc.path, strings.NewReader(`{}`))
			reqWrong.Header.Set("X-Local-Token", "wrong")
			respWrong, err := httpClient.Do(reqWrong)
			if err != nil {
				t.Fatal(err)
			}
			respWrong.Body.Close()
			if respWrong.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s %s wrong token status=%d want 401", tc.method, tc.path, respWrong.StatusCode)
			}
		}
	})

	t.Run("错误HTTP方法拒绝且写入只经POST", func(t *testing.T) {
		for _, tc := range []struct {
			method     string
			path       string
			wantStatus int
		}{
			{http.MethodPost, "/api/mayhem/runtime-state", http.StatusMethodNotAllowed},
			// newLocalUIMux 注册了 "GET /" 静态文件兜底，因此 GET 命中未注册 GET 的 POST 路由返回 404，同样不进入写处理器。
			{http.MethodGet, "/api/mayhem/window-mode/borderless", http.StatusNotFound},
			{http.MethodPut, "/api/mayhem/window-mode/borderless", http.StatusMethodNotAllowed},
			{http.MethodDelete, "/api/mayhem/window-mode/borderless", http.StatusMethodNotAllowed},
		} {
			req, _ := http.NewRequest(tc.method, baseURL+tc.path, nil)
			req.Header.Set("X-Local-Token", f.app.token)
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("%s %s status=%d want %d", tc.method, tc.path, resp.StatusCode, tc.wantStatus)
			}
		}
		// 直调 handler 验证 handler 级方法守卫返回 405 且零写入。
		recGetBorderless := httptest.NewRecorder()
		f.app.handleMayhemWindowModeBorderless(recGetBorderless, httptest.NewRequest(http.MethodGet, "/api/mayhem/window-mode/borderless", nil))
		if recGetBorderless.Code != http.StatusMethodNotAllowed {
			t.Fatalf("direct GET borderless status=%d want 405", recGetBorderless.Code)
		}
		recPostRuntime := httptest.NewRecorder()
		f.app.handleMayhemRuntimeState(recPostRuntime, httptest.NewRequest(http.MethodPost, "/api/mayhem/runtime-state", nil))
		if recPostRuntime.Code != http.StatusMethodNotAllowed {
			t.Fatalf("direct POST runtime-state status=%d want 405", recPostRuntime.Code)
		}
		if len(f.patches) != 0 {
			t.Fatalf("non-POST calls must never trigger LCU writes: patches=%d", len(f.patches))
		}
	})

	t.Run("端到端GET runtime-state与POST borderless", func(t *testing.T) {
		reqGet, _ := http.NewRequest(http.MethodGet, baseURL+"/api/mayhem/runtime-state", nil)
		reqGet.AddCookie(&http.Cookie{Name: "lol_loot_token", Value: f.app.token})
		respGet, err := httpClient.Do(reqGet)
		if err != nil {
			t.Fatal(err)
		}
		defer respGet.Body.Close()
		if respGet.StatusCode != http.StatusOK || respGet.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("GET runtime-state status=%d cache=%q", respGet.StatusCode, respGet.Header.Get("Cache-Control"))
		}
		var state MayhemRuntimeState
		if err := json.NewDecoder(respGet.Body).Decode(&state); err != nil {
			t.Fatal(err)
		}
		if state.WindowMode != "fullscreen" || state.WindowModeRaw != 0 || !state.ExclusiveFullscreen || state.RecognizerState != "off" || state.OverlayMode != "log-only" {
			t.Fatalf("unexpected initial e2e state: %+v", state)
		}

		reqPost, _ := http.NewRequest(http.MethodPost, baseURL+"/api/mayhem/window-mode/borderless", strings.NewReader(`{}`))
		reqPost.Header.Set("X-Local-Token", f.app.token)
		respPost, err := httpClient.Do(reqPost)
		if err != nil {
			t.Fatal(err)
		}
		defer respPost.Body.Close()
		if respPost.StatusCode != http.StatusOK || respPost.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("POST borderless status=%d cache=%q", respPost.StatusCode, respPost.Header.Get("Cache-Control"))
		}
		var switched MayhemWindowModeBorderlessResponse
		if err := json.NewDecoder(respPost.Body).Decode(&switched); err != nil {
			t.Fatal(err)
		}
		if switched.WindowMode != "borderless" || switched.WindowModeRaw != 2 || !switched.EffectiveNextGame || !switched.Saved {
			t.Fatalf("unexpected e2e borderless response: %+v", switched)
		}

		// 探测不可用时切换后再次读取 runtime-state 回退 LCU，反映为 borderless 且 exclusiveFullscreen=false。
		reqAfter, _ := http.NewRequest(http.MethodGet, baseURL+"/api/mayhem/runtime-state", nil)
		reqAfter.Header.Set("X-Local-Token", f.app.token)
		respAfter, err := httpClient.Do(reqAfter)
		if err != nil {
			t.Fatal(err)
		}
		defer respAfter.Body.Close()
		var afterState MayhemRuntimeState
		if err := json.NewDecoder(respAfter.Body).Decode(&afterState); err != nil {
			t.Fatal(err)
		}
		if afterState.WindowMode != "borderless" || afterState.WindowModeRaw != 2 || afterState.ExclusiveFullscreen {
			t.Fatalf("unexpected e2e state after borderless switch: %+v", afterState)
		}

		// 若当前对局实机窗口仍在独占全屏（切无边框仅下局生效），runtime-state 应保持 windowMode=borderless 但 exclusiveFullscreen=true。
		probeLeagueGameWindowFn = func() (MayhemGameWindow, bool) {
			return MayhemGameWindow{
				Found:               true,
				Visible:             true,
				Foreground:          true,
				WindowMode:          MayhemWindowModeFullscreen,
				WindowModeRaw:       MayhemWindowModeRawFullscreen,
				ExclusiveFullscreen: true,
			}, true
		}
		reqLive, _ := http.NewRequest(http.MethodGet, baseURL+"/api/mayhem/runtime-state", nil)
		reqLive.Header.Set("X-Local-Token", f.app.token)
		respLive, err := httpClient.Do(reqLive)
		if err != nil {
			t.Fatal(err)
		}
		defer respLive.Body.Close()
		var liveState MayhemRuntimeState
		if err := json.NewDecoder(respLive.Body).Decode(&liveState); err != nil {
			t.Fatal(err)
		}
		if liveState.WindowMode != "borderless" || liveState.WindowModeRaw != 2 || !liveState.ExclusiveFullscreen {
			t.Fatalf("in-game live fullscreen should keep exclusiveFullscreen=true after LCU switched: %+v", liveState)
		}
	})
}

func TestR325W3T9PrivacyGuardAndNoAutoBorderlessWrite(t *testing.T) {
	rec := httptest.NewRecorder()
	(&app{}).handlePrivacy(rec, httptest.NewRequest(http.MethodGet, "/api/privacy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("privacy status=%d", rec.Code)
	}
	var privacy struct {
		Reads           []string `json:"reads"`
		ExplicitWrites  []string `json:"explicitWrites"`
		AutomaticWrites []string `json:"automaticWrites"`
		Stores          []string `json:"stores"`
		NeverStores     []string `json:"neverStores"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &privacy); err != nil {
		t.Fatal(err)
	}

	reads := strings.Join(privacy.Reads, "\n")
	for _, want := range []string{"小区域屏幕像素", "不读游戏内存", "不注入", "客户端与游戏窗口位置及显示模式"} {
		if !strings.Contains(reads, want) {
			t.Fatalf("privacy reads missing %q: %s", want, reads)
		}
	}
	explicitWrites := strings.Join(privacy.ExplicitWrites, "\n")
	for _, want := range []string{"切换为无边框", "General.WindowMode", "对局进行中不改写本地配置文件", "绝不强行解除只读锁定"} {
		if !strings.Contains(explicitWrites, want) {
			t.Fatalf("privacy explicitWrites missing %q: %s", want, explicitWrites)
		}
	}
	autoWrites := strings.Join(privacy.AutomaticWrites, "\n")
	if strings.Contains(autoWrites, "WindowMode") || strings.Contains(autoWrites, "无边框") {
		t.Fatalf("window mode borderless must never be an automatic write: %s", autoWrites)
	}
	stores := strings.Join(privacy.Stores, "\n")
	for _, want := range []string{"mayhem-title-fingerprints.json", "256-bit", "由主后端落盘", "识别子进程不直接写文件", "512 条", "128 KiB", "不含截屏像素", "不外发"} {
		if !strings.Contains(stores, want) {
			t.Fatalf("privacy stores missing title cache placeholder %q: %s", want, stores)
		}
	}
	if strings.Contains(stores, "128-bit") {
		t.Fatalf("privacy stores must not claim 128-bit: %s", stores)
	}
	neverStores := strings.Join(privacy.NeverStores, "\n")
	for _, want := range []string{"截屏像素", "像素不落盘", "不上传", "不读游戏内存", "不注入"} {
		if !strings.Contains(neverStores, want) {
			t.Fatalf("privacy neverStores missing %q: %s", want, neverStores)
		}
	}

	// 源码静态守卫：confirm handleMayhemWindowModeBorderless 只挂在 POST 路由，无任何其他非测试调用点。
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	borderlessRouteRefs := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if strings.Contains(text, "handleMayhemWindowModeBorderless") && name != "mayhem_runtime_state.go" {
			if name != "main.go" {
				t.Fatalf("unexpected reference to handleMayhemWindowModeBorderless in %s", name)
			}
			borderlessRouteRefs++
			if !strings.Contains(text, `mux.HandleFunc("POST /api/mayhem/window-mode/borderless", a.authorized(a.handleMayhemWindowModeBorderless))`) {
				t.Fatal("borderless route must be registered with POST and a.authorized")
			}
		}
	}
	if borderlessRouteRefs != 1 {
		t.Fatalf("expected exactly 1 route registration for borderless handler, got %d", borderlessRouteRefs)
	}
}

func r325ReadFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
