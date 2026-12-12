package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// R326-P3（T23）：海斗商店方案「仅海斗写入 / 同局不重复 / 每局结束删除 / 重启后补偿清理」测试。

// r326MayhemFlow 构造一个确认为海克斯大乱斗（KIWI、map 12、队列 2400）的 gameflow 会话。
func r326MayhemFlow(phase string, gameID int64) lcuGameflowSession {
	flow := lcuGameflowSession{Phase: phase}
	flow.GameData.GameID = gameID
	flow.GameData.Queue.ID = 2400
	flow.GameData.Queue.GameMode = "KIWI"
	flow.GameData.Queue.MapID = 12
	flow.Map.ID = 12
	flow.Map.GameMode = "KIWI"
	return flow
}

// r326FakeLCU 是可在测试中切换阶段/对局的模拟客户端，并统计各接口请求次数。
type r326FakeLCU struct {
	mu            sync.Mutex
	installRoot   string
	phase         string
	flow          *lcuGameflowSession // nil 表示 gameflow 会话返回 404
	flowStatus    int                 // 非 0 时 gameflow 会话返回该状态码
	calls         map[string]int
	beforeInstall func()
}

func newR326FakeLCU(installRoot, phase string, flow lcuGameflowSession) *r326FakeLCU {
	return &r326FakeLCU{installRoot: installRoot, phase: phase, flow: &flow, calls: map[string]int{}}
}

func (f *r326FakeLCU) client() *LCUClient {
	return newR325MayhemLCUClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/data-store/v1/install-dir" && f.beforeInstall != nil {
			f.beforeInstall()
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls[req.URL.Path]++
		switch req.URL.Path {
		case "/lol-gameflow/v1/gameflow-phase":
			return r325JSONResponse(http.StatusOK, f.phase), nil
		case "/lol-gameflow/v1/session":
			if f.flowStatus != 0 {
				return r325JSONResponse(f.flowStatus, map[string]string{"message": "fixture"}), nil
			}
			if f.flow == nil {
				return r325JSONResponse(http.StatusNotFound, map[string]string{"message": "no session"}), nil
			}
			return r325JSONResponse(http.StatusOK, *f.flow), nil
		case "/data-store/v1/install-dir":
			return r325JSONResponse(http.StatusOK, f.installRoot), nil
		default:
			return r325JSONResponse(http.StatusNotFound, nil), nil
		}
	})
}

func (f *r326FakeLCU) set(phase string, flow *lcuGameflowSession) {
	f.mu.Lock()
	f.phase, f.flow, f.flowStatus = phase, flow, 0
	f.mu.Unlock()
}

func (f *r326FakeLCU) callCount(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[path]
}

func r326PostApply(app *app, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	app.handleMayhemItemSetsApply(rec, httptest.NewRequest(http.MethodPost, "/api/mayhem/item-sets/apply", strings.NewReader(body)))
	return rec
}

func r326DecodeError(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode error payload: %v body=%s", err, rec.Body.String())
	}
	return payload["error"]
}

// r326CopyFixture 把 backend/testdata/mayhem-sweep 下的夹具复制进推荐目录并返回目标路径。
func r326CopyFixture(t *testing.T, recDir, fixture, targetName string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "mayhem-sweep", fixture))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(recDir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(recDir, targetName)
	if err := os.WriteFile(target, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return target
}

func r326Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func r326NewApp(t *testing.T, fake *r326FakeLCU, storeDir string) *app {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(storeDir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	p, _, _ := newR325ARAMKitProvider(t, nil)
	application := &app{
		champions: p,
		storage:   &localStore{root: storeDir},
		connected: true,
		lcu:       fake.client(),
		summoner:  Summoner{SummonerID: 326, PUUID: "puuid-r326"},
	}
	t.Cleanup(application.resetMayhemAutoItemSets)
	return application
}

func r326PhaseEvent(phase string) LCUEvent {
	return LCUEvent{URI: "/lol-gameflow/v1/gameflow-phase", Data: json.RawMessage(`"` + phase + `"`)}
}

// AC1：非海斗模式（含非活跃阶段、经典版、普通大乱斗、非大乱斗地图、无会话）手动写入返回 409 notMayhem 且磁盘零改动。
func TestR326ManualApplyRejectedOutsideMayhem(t *testing.T) {
	classic := r326MayhemFlow("InProgress", 880010)
	classic.GameData.Queue.GameMode = "ARAM_MAYHEM_CLASSIC"
	classic.Map.GameMode = "ARAM_MAYHEM_CLASSIC"
	classicByLabel := r326MayhemFlow("InProgress", 880011)
	classicByLabel.GameData.Queue.Name = "海克斯大乱斗（经典模式版）"
	aram := r326MayhemFlow("InProgress", 880012)
	aram.GameData.Queue.ID = 450
	aram.GameData.Queue.GameMode = "ARAM"
	aram.Map.GameMode = "ARAM"
	rift := r326MayhemFlow("InProgress", 880013)
	rift.GameData.Queue.ID = 420
	rift.GameData.Queue.GameMode = "CLASSIC"
	rift.GameData.Queue.MapID = 11
	rift.Map.ID = 11
	rift.Map.GameMode = "CLASSIC"
	lobby := r326MayhemFlow("Lobby", 0)
	ended := r326MayhemFlow("WaitingForStats", 880014)
	missingMode := r326MayhemFlow("InProgress", 880015)
	missingMode.GameData.Queue.GameMode = ""
	missingMode.Map.GameMode = ""
	unknownQueue := r326MayhemFlow("InProgress", 880018)
	unknownQueue.GameData.Queue.ID = 123456
	missingQueue := r326MayhemFlow("InProgress", 880019)
	missingQueue.GameData.Queue.ID = 0
	wrongMap := r326MayhemFlow("InProgress", 880020)
	wrongMap.GameData.Queue.MapID = 11
	wrongMap.Map.ID = 11

	cases := []struct {
		name string
		flow *lcuGameflowSession
	}{
		{"经典模式版（模式字段）", &classic},
		{"经典模式版（队列名）", &classicByLabel},
		{"普通极地大乱斗 450", &aram},
		{"召唤师峡谷 map 11", &rift},
		{"大厅阶段", &lobby},
		{"结算等待阶段", &ended},
		{"模式字段缺失", &missingMode},
		{"KIWI 未知队列", &unknownQueue},
		{"KIWI 缺失队列", &missingQueue},
		{"KIWI 错误地图", &wrongMap},
		{"无 gameflow 会话（404）", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installRoot, recDir := newR325MayhemInstallDir(t)
			fake := newR326FakeLCU(installRoot, "InProgress", lcuGameflowSession{})
			fake.set("InProgress", tc.flow)
			storeDir := t.TempDir()
			application := r326NewApp(t, fake, storeDir)

			rec := r326PostApply(application, `{"championId":145}`)
			if rec.Code != http.StatusConflict || r326DecodeError(t, rec) != "notMayhem" {
				t.Fatalf("status=%d body=%s want 409 notMayhem", rec.Code, rec.Body.String())
			}
			if r326Exists(recDir) {
				t.Fatal("拒绝写入时不得创建推荐目录")
			}
			if r326Exists(filepath.Join(storeDir, mayhemItemSetManifestFile)) {
				t.Fatal("拒绝写入时不得产生归属清单")
			}
			if fake.callCount("/data-store/v1/install-dir") != 0 {
				t.Fatal("模式校验必须先于安装目录解析与任何落盘动作")
			}
		})
	}

	t.Run("读取 gameflow 失败按客户端不可用处理", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880016))
		fake.mu.Lock()
		fake.flowStatus = http.StatusInternalServerError
		fake.mu.Unlock()
		application := r326NewApp(t, fake, t.TempDir())
		rec := r326PostApply(application, `{"championId":145}`)
		if rec.Code != http.StatusConflict || r326DecodeError(t, rec) != "clientUnavailable" {
			t.Fatalf("status=%d body=%s want 409 clientUnavailable", rec.Code, rec.Body.String())
		}
		if r326Exists(recDir) {
			t.Fatal("无法确认模式时不得写入")
		}
	})

	t.Run("海斗对局内允许写入", func(t *testing.T) {
		allowedCases := []struct {
			name    string
			queueID int64
			mode    string
		}{
			{"队列2300+KIWI", 2300, "KIWI"},
			{"队列2400+KIWI", 2400, "KIWI"},
			{"队列3270+ARAM_MAYHEM", 3270, "ARAM_MAYHEM"},
		}
		for i, tc := range allowedCases {
			t.Run(tc.name, func(t *testing.T) {
				installRoot, recDir := newR325MayhemInstallDir(t)
				flow := r326MayhemFlow("InProgress", 880017+int64(i))
				flow.GameData.Queue.ID = tc.queueID
				flow.GameData.Queue.GameMode = tc.mode
				flow.Map.GameMode = tc.mode
				fake := newR326FakeLCU(installRoot, "InProgress", flow)
				application := r326NewApp(t, fake, t.TempDir())
				rec := r326PostApply(application, `{"championId":145}`)
				if rec.Code != http.StatusOK {
					t.Fatalf("海斗对局内写入(%s) status=%d body=%s", tc.name, rec.Code, rec.Body.String())
				}
				if !r326Exists(filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")) {
					t.Fatalf("海斗对局内(%s)应写入方案文件", tc.name)
				}
			})
		}
	})
}

// AC2 / AC4：同局同英雄重复点击不重写（文件身份与修改时间不变、不再请求安装目录），返回已写入状态；
// 换英雄、只补写未写 kind、新一局均正常写入。
func TestR326ManualApplySameGameNoRewrite(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880020))
	application := r326NewApp(t, fake, t.TempDir())
	client := application.lcu
	file := filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")

	first := r326PostApply(application, `{"championId":145}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first apply status=%d body=%s", first.Code, first.Body.String())
	}
	var firstResp mayhemItemSetsApplyResponse
	if err := json.Unmarshal(first.Body.Bytes(), &firstResp); err != nil || len(firstResp.Written) != 2 {
		t.Fatalf("first apply written=%+v err=%v", firstResp.Written, err)
	}
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	installCalls := fake.callCount("/data-store/v1/install-dir")
	time.Sleep(20 * time.Millisecond)

	// 同局同英雄重复点击：返回已写入的全部标题，不重写、不再解析安装目录。
	again := r326PostApply(application, `{"championId":145}`)
	if again.Code != http.StatusOK {
		t.Fatalf("repeat apply status=%d body=%s", again.Code, again.Body.String())
	}
	var againResp mayhemItemSetsApplyResponse
	if err := json.Unmarshal(again.Body.Bytes(), &againResp); err != nil {
		t.Fatal(err)
	}
	if len(againResp.Written) != 2 || againResp.Written[0] != firstResp.Written[0] || againResp.Written[1] != firstResp.Written[1] || againResp.Patch != firstResp.Patch {
		t.Fatalf("repeat apply should echo written state: first=%+v again=%+v", firstResp, againResp)
	}
	if !strings.Contains(again.Body.String(), `"skipped":[]`) {
		t.Fatalf("skipped must stay an empty array: %s", again.Body.String())
	}
	after, err := os.Stat(file)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("repeat apply must not rewrite the file: err=%v", err)
	}
	if fake.callCount("/data-store/v1/install-dir") != installCalls {
		t.Fatal("重复点击不应再次解析安装目录/写盘")
	}

	// 自动写入在同一局晚到：本局记录已登记，不再重复写。
	flow := r326MayhemFlow("InProgress", 880020)
	flow.GameData.TeamOne = []lcuLivePlayer{{PUUID: "puuid-r326", ChampionID: 145}}
	fake.set("InProgress", &flow)
	setR325AutoWritePreference(t, application, true, true)
	application.runMayhemAutoItemSetPass(context.Background(), client)
	waitR325MayhemIdle(t, application)
	if fake.callCount("/data-store/v1/install-dir") != installCalls {
		t.Fatal("手动已写入后自动写入不应重复写")
	}

	// 换英雄：盖伦 86 只有 topGames，正常写入；卡莎 145 因本局已写入而受保护（局末统一清扫）。
	other := r326PostApply(application, `{"championId":86,"kinds":["topGames"]}`)
	if other.Code != http.StatusOK {
		t.Fatalf("other champion status=%d body=%s", other.Code, other.Body.String())
	}
	if !r326Exists(file) {
		t.Fatal("同局已写入英雄的方案在局内应保留")
	}

	// 新一局（先经过局末清扫）：同英雄重新写入。
	fake.set("None", nil)
	application.observeMayhemAutoItemSetEvent(context.Background(), client, r326PhaseEvent("None"))
	waitR325MayhemIdle(t, application)
	if r326Exists(file) {
		t.Fatal("局末应删除上一局写入的方案")
	}
	next := r326MayhemFlow("InProgress", 880021)
	fake.set("InProgress", &next)
	redo := r326PostApply(application, `{"championId":145}`)
	if redo.Code != http.StatusOK || !r326Exists(file) {
		t.Fatalf("新一局应重新写入: status=%d body=%s", redo.Code, redo.Body.String())
	}
}

func TestR326ManualAndAutoConcurrentSameChampionNoRewrite(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	flow := r326MayhemFlow("InProgress", 880022)
	flow.GameData.TeamOne = []lcuLivePlayer{{PUUID: "puuid-r326", ChampionID: 145}}
	fake := newR326FakeLCU(installRoot, "InProgress", flow)
	application := r326NewApp(t, fake, t.TempDir())
	setR325AutoWritePreference(t, application, true, true)

	manualInFlight, releaseManual := make(chan struct{}), make(chan struct{})
	var installCalls atomic.Int32
	fake.beforeInstall = func() {
		if installCalls.Add(1) == 1 {
			close(manualInFlight)
			<-releaseManual
		}
	}
	release := sync.OnceFunc(func() { close(releaseManual) })
	defer release()
	type result struct {
		status int
		body   string
	}
	manualDone := make(chan result, 1)
	go func() {
		rec := r326PostApply(application, `{"championId":145}`)
		manualDone <- result{rec.Code, rec.Body.String()}
	}()
	select {
	case <-manualInFlight:
	case <-time.After(5 * time.Second):
		t.Fatal("手动请求未进入安装目录检查")
	}

	application.runMayhemAutoItemSetPass(context.Background(), application.lcu)
	path := filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	release()
	select {
	case result := <-manualDone:
		var response mayhemItemSetsApplyResponse
		if err := json.Unmarshal([]byte(result.body), &response); err != nil || result.status != http.StatusOK || len(response.Written) != 2 {
			t.Fatalf("手动请求应返回当前方案，status=%d body=%s err=%v", result.status, result.body, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("手动请求未完成")
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("手动请求不得重写刚由自动路径写入的方案，err=%v", err)
	}
}

func TestR326ManualApplyRejectsModeChangeWhilePreparing(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880023))
	application := r326NewApp(t, fake, t.TempDir())
	fake.beforeInstall = func() {
		flow := r326MayhemFlow("InProgress", 880024)
		flow.GameData.Queue.ID = 450
		flow.GameData.Queue.GameMode = "ARAM"
		fake.set("InProgress", &flow)
	}

	rec := r326PostApply(application, `{"championId":145}`)
	if rec.Code != http.StatusConflict || r326DecodeError(t, rec) != "notMayhem" || r326Exists(recDir) {
		t.Fatalf("准备期间切到普通大乱斗后必须拒绝写入，status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// 选人初期 gameId 暂缺（session 键），准备期间升级为稳定 gameId 后，manifest 应持久化对局摘要以支撑重启去重与跨局清理。
func TestR326ManualApplySessionUpgradePersistsGameDigest(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	initial := r326MayhemFlow("ChampSelect", 0)
	fake := newR326FakeLCU(installRoot, "ChampSelect", initial)
	storeDir := t.TempDir()
	application := r326NewApp(t, fake, storeDir)
	fake.beforeInstall = func() {
		upgraded := r326MayhemFlow("ChampSelect", 880099)
		fake.set("ChampSelect", &upgraded)
	}

	if rec := r326PostApply(application, `{"championId":145}`); rec.Code != http.StatusOK {
		t.Fatalf("session 升级为稳定 gameId 应写入成功，status=%d body=%s", rec.Code, rec.Body.String())
	}
	application.itemSetMu.Lock()
	manifest := application.loadMayhemManifestLocked()
	application.itemSetMu.Unlock()
	// manifest 登记的是 EvalSymlinks 解析后的真实推荐目录路径（macOS 下 /var 会解析为 /private/var）。
	resolvedRecDir, err := filepath.EvalSymlinks(recDir)
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := manifest.lookup(resolvedRecDir, mayhemItemSetUID(145, "topWinRate")+".json")
	wantDigest := mayhemSHA256Hex([]byte(mayhemAutoCompositeKey("puuid:puuid-r326", "game:880099")))
	if !ok || entry.GameSHA256 != wantDigest {
		t.Fatalf("升级后的 manifest 条目应包含稳定对局摘要: ok=%v got=%q want=%q entry=%+v", ok, entry.GameSHA256, wantDigest, entry)
	}
}

// 同局先写一个 kind，再请求两个 kind：只补写未写的 kind，响应合并展示已写入的全部标题。
func TestR326ManualApplyPartialKindsOnlyWritesMissing(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880030))
	application := r326NewApp(t, fake, t.TempDir())
	winRate := filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")

	if rec := r326PostApply(application, `{"championId":145,"kinds":["topWinRate"]}`); rec.Code != http.StatusOK {
		t.Fatalf("single kind status=%d body=%s", rec.Code, rec.Body.String())
	}
	before, err := os.Stat(winRate)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)

	rec := r326PostApply(application, `{"championId":145,"kinds":["topWinRate","topGames"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("both kinds status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp mayhemItemSetsApplyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Written) != 2 || resp.Written[0].Kind != "topWinRate" || resp.Written[1].Kind != "topGames" {
		t.Fatalf("merged written=%+v err=%v", resp.Written, err)
	}
	after, err := os.Stat(winRate)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("已写入的 topWinRate 不应被重写: err=%v", err)
	}
	if !r326Exists(filepath.Join(recDir, mayhemItemSetUID(145, "topGames")+".json")) {
		t.Fatal("未写入的 topGames 应被补写")
	}
}

// AC3：自动写入开关关闭时，局末（InProgress→WaitingForStats→TerminatedInError→None）也删除本应用写入的方案；
// 用户自建文件、R298 推荐文件与被手改的受管文件全部保留；重复清扫幂等。
func TestR326GameEndSweepDeletesManagedWithAutoSwitchOff(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880040))
	storeDir := t.TempDir()
	application := r326NewApp(t, fake, storeDir)
	client := application.lcu
	setR325AutoWritePreference(t, application, true, false) // 海斗助手开启、自动写入关闭

	if rec := r326PostApply(application, `{"championId":145}`); rec.Code != http.StatusOK {
		t.Fatalf("manual apply status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := r326PostApply(application, `{"championId":86,"kinds":["topGames"]}`); rec.Code != http.StatusOK {
		t.Fatalf("manual apply 86 status=%d body=%s", rec.Code, rec.Body.String())
	}
	owned := []string{
		filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json"),
		filepath.Join(recDir, mayhemItemSetUID(145, "topGames")+".json"),
		filepath.Join(recDir, mayhemItemSetUID(86, "topGames")+".json"),
	}
	userSet := r326CopyFixture(t, recDir, "user-custom-set.json", "user-own-aram-build.json")
	r298Set := r326CopyFixture(t, recDir, "r298-recommended.json", "deep-legends-v2-recommended.json")
	// 未登记在归属清单中的同名海斗前缀文件：即使前缀匹配，也不得被清扫删除。
	unlisted := r326CopyFixture(t, recDir, "user-custom-set.json", mayhemItemSetUID(99, "topWinRate")+".json")
	// 助手写过的 145 topGames 被用户手改：内容与清单 SHA 不符，必须保留。
	edited := r326CopyFixture(t, recDir, "user-edited-mayhem-145-topGames.json", mayhemItemSetUID(145, "topGames")+".json")

	// 局中阶段变化不清扫。
	application.observeMayhemAutoItemSetEvent(context.Background(), client, r326PhaseEvent("InProgress"))
	waitR325MayhemIdle(t, application)
	if !r326Exists(owned[0]) || !r326Exists(owned[2]) {
		t.Fatal("局中不得清扫")
	}

	// 会话事件先报告对局结束，后续阶段事件重复清扫保持幂等。
	for _, phase := range []string{"WaitingForStats", "TerminatedInError", "None"} {
		event := r326PhaseEvent(phase)
		if phase == "WaitingForStats" {
			flow := r326MayhemFlow(phase, 880040)
			data, err := json.Marshal(flow)
			if err != nil {
				t.Fatal(err)
			}
			event = LCUEvent{URI: "/lol-gameflow/v1/session", Data: data}
		}
		application.observeMayhemAutoItemSetEvent(context.Background(), client, event)
		waitR325MayhemIdle(t, application)
		for _, f := range []string{owned[0], owned[2]} {
			if r326Exists(f) {
				t.Fatalf("阶段 %s 后受管文件 %s 应已删除", phase, f)
			}
		}
		if !r326Exists(userSet) || !r326Exists(r298Set) || !r326Exists(unlisted) || !r326Exists(edited) {
			t.Fatalf("阶段 %s 后用户自建/R298/未登记/手改文件必须保留", phase)
		}
	}
	rawEdited, err := os.ReadFile(edited)
	if err != nil || !strings.Contains(string(rawEdited), "玩家手改过的海斗方案") {
		t.Fatalf("手改文件内容被改动: err=%v", err)
	}

	// 确认用户手改的条目在保留磁盘文件的同时已解除受管登记，避免后续清扫因该项反复触发；诊断日志准确记录了删除数、保留数与原因。
	application.itemSetMu.Lock()
	manifest := application.loadMayhemManifestLocked()
	application.itemSetMu.Unlock()
	if len(manifest.Entries) != 0 || application.hasMayhemManagedEntries() {
		t.Fatalf("manifest entries=%d want 0 (user-modified file kept on disk and unregistered)", len(manifest.Entries))
	}
	raw, err := application.storage.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	logText := string(raw)
	for _, want := range []string{`"mayhem_item_sets_sweep"`, `"reason":"game_end"`, `"removed":2`, `"kept":1`, `"candidates":3`} {
		if !strings.Contains(logText, want) {
			t.Fatalf("sweep diagnostic missing %s in %s", want, logText)
		}
	}

	// 直接重复清扫：幂等且清单已空，零删除、零 LCU 请求。
	installCalls := fake.callCount("/data-store/v1/install-dir")
	res := application.sweepMayhemManagedItemSets(context.Background(), client, mayhemSweepReasonGameEnd, time.Now())
	if res != (mayhemSweepResult{}) {
		t.Fatalf("repeat sweep result=%+v want empty result", res)
	}
	if fake.callCount("/data-store/v1/install-dir") != installCalls {
		t.Fatal("手改条目解除受管登记后重复清扫不应再请求 LCU")
	}
	if !r326Exists(userSet) || !r326Exists(r298Set) || !r326Exists(unlisted) || !r326Exists(edited) {
		t.Fatal("重复清扫不得动用户文件")
	}
}

// AC3：应用重启（内存状态全空、仅磁盘有受管文件与清单）后，连接就绪且阶段非活跃时补偿清理；幂等；活跃阶段不清理。
func TestR326StartupSweepAfterRestart(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880050))
	storeDir := t.TempDir()
	first := r326NewApp(t, fake, storeDir)
	if rec := r326PostApply(first, `{"championId":145}`); rec.Code != http.StatusOK {
		t.Fatalf("seed write status=%d body=%s", rec.Code, rec.Body.String())
	}
	managed := []string{
		filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json"),
		filepath.Join(recDir, mayhemItemSetUID(145, "topGames")+".json"),
	}
	userSet := r326CopyFixture(t, recDir, "user-custom-set.json", "user-own-aram-build.json")

	// 模拟应用崩溃重启：同一数据目录的新 app 实例，没有任何内存状态与位置缓存。
	restarted := r326NewApp(t, fake, storeDir)
	restartedClient := restarted.lcu

	// 阶段仍活跃（InProgress）：这是本局的方案，不得清理。
	if res := restarted.runMayhemStartupSweep(context.Background(), restartedClient); res.removed != 0 || res.failed != 0 {
		t.Fatalf("活跃阶段启动补偿应保留本局方案: %+v", res)
	}
	if !r326Exists(managed[0]) || !r326Exists(managed[1]) {
		t.Fatal("活跃阶段不得删除方案")
	}

	before, err := os.Stat(managed[0])
	if err != nil {
		t.Fatal(err)
	}
	if rec := r326PostApply(restarted, `{"championId":145}`); rec.Code != http.StatusOK {
		t.Fatalf("重启后同局写入 status=%d body=%s", rec.Code, rec.Body.String())
	}
	after, err := os.Stat(managed[0])
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("重启后同局不得重写方案，err=%v", err)
	}

	// 阶段非活跃（None）：补偿清理，位置从 LCU 安装目录重新解析。
	fake.set("None", nil)
	res := restarted.runMayhemStartupSweep(context.Background(), restartedClient)
	if res.removed != 2 || res.failed != 0 || res.kept != 0 {
		t.Fatalf("startup sweep result=%+v want removed=2", res)
	}
	for _, f := range managed {
		if r326Exists(f) {
			t.Fatalf("重启补偿后受管文件 %s 应被删除", f)
		}
	}
	if !r326Exists(userSet) {
		t.Fatal("用户自建文件必须保留")
	}
	raw, err := restarted.storage.readDiagnosticLog()
	if err != nil || !strings.Contains(string(raw), `"reason":"startup"`) {
		t.Fatalf("startup sweep diagnostic missing: err=%v log=%s", err, string(raw))
	}

	// 幂等：清单已空，再次触发不做任何 IO、不请求 LCU。
	installCalls := fake.callCount("/data-store/v1/install-dir")
	phaseCalls := fake.callCount("/lol-gameflow/v1/gameflow-phase")
	if again := restarted.runMayhemStartupSweep(context.Background(), restartedClient); again != (mayhemSweepResult{}) {
		t.Fatalf("repeat startup sweep=%+v", again)
	}
	if fake.callCount("/data-store/v1/install-dir") != installCalls || fake.callCount("/lol-gameflow/v1/gameflow-phase") != phaseCalls {
		t.Fatal("清单为空时补偿清理不得再请求 LCU")
	}
}

func TestR326StartupSweepAfterMissingGameEnd(t *testing.T) {
	for _, nextMode := range []string{"ARAM", "KIWI"} {
		t.Run(nextMode, func(t *testing.T) {
			installRoot, recDir := newR325MayhemInstallDir(t)
			fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880051))
			storeDir := t.TempDir()
			first := r326NewApp(t, fake, storeDir)
			if rec := r326PostApply(first, `{"championId":145}`); rec.Code != http.StatusOK {
				t.Fatalf("seed write status=%d body=%s", rec.Code, rec.Body.String())
			}

			next := r326MayhemFlow("InProgress", 880052)
			if nextMode == "ARAM" {
				next.GameData.Queue.ID = 450
				next.GameData.Queue.GameMode = nextMode
			}
			fake.set("InProgress", &next)
			restarted := r326NewApp(t, fake, storeDir)
			res := restarted.runMayhemStartupSweep(context.Background(), restarted.lcu)
			if res.removed != 2 || res.failed != 0 || r326Exists(filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")) {
				t.Fatalf("断线错过结算后，进入新对局时应清理已确认属于上一局的方案，result=%+v", res)
			}
		})
	}
}

// 连接管理在事件流就绪时必须挂上启动补偿清理（只加触发调用）。
func TestR326ConnectionManagerTriggersStartupSweep(t *testing.T) {
	raw, err := os.ReadFile("connection_manager.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	readyIdx := strings.Index(text, "client.ListenEvents(sessionCtx, func() {")
	sweepIdx := strings.Index(text, "a.triggerMayhemStartupSweep(sessionCtx, client)")
	if readyIdx < 0 || sweepIdx < readyIdx {
		t.Fatal("triggerMayhemStartupSweep must be called inside the ListenEvents ready callback")
	}
}

// R326-P3 返工 1 & 2(a)：走真实事件流，自动写入默认关闭且新局事件迟到时，
// 手动写入新局同步更新 observedPhase 与 activeGameKey，迟到的 game_end / startup 清扫必须中止，新局文件保留；
// 真正收到新局 EndOfGame 事件后正常清扫。
func TestR326SweepAbortsWhenNewGameActive(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()

	// 先由上一局写入遗留方案，再用同数据目录的新实例承接局末事件（无内存位置缓存，确保迟到清扫会触发 install-dir 便于确定性卡点）。
	seedFake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880060))
	seedApp := r326NewApp(t, seedFake, storeDir)
	if rec := r326PostApply(seedApp, `{"championId":145,"kinds":["topWinRate"]}`); rec.Code != http.StatusOK {
		t.Fatalf("seed write status=%d body=%s", rec.Code, rec.Body.String())
	}

	fake := newR326FakeLCU(installRoot, "EndOfGame", r326MayhemFlow("EndOfGame", 880060))
	application := r326NewApp(t, fake, storeDir)
	client := application.lcu
	if application.mayhemAssistEnabled("autoWriteItemSets") {
		t.Fatal("autoWriteItemSets 默认必须关闭")
	}

	// 拦截第 1 局真实 EndOfGame 事件触发的异步 game_end 清扫，模拟该清扫迟到。
	sweepPaused, releaseSweep := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseSweep) })
	defer release()
	var installHits atomic.Int32
	fake.beforeInstall = func() {
		if installHits.Add(1) == 1 {
			close(sweepPaused)
			<-releaseSweep
		}
	}

	application.observeMayhemAutoItemSetEvent(context.Background(), client, r326PhaseEvent("EndOfGame"))
	select {
	case <-sweepPaused:
	case <-time.After(5 * time.Second):
		t.Fatal("EndOfGame 触发的局末清扫未进入安装目录定位阶段")
	}

	// 新一局海斗已开始但 LCU 事件迟到（不推送任何新局事件），用户直接手动写入新局英雄 86。
	nextFlow := r326MayhemFlow("InProgress", 880061)
	fake.set("InProgress", &nextFlow)
	if rec := r326PostApply(application, `{"championId":86,"kinds":["topGames"]}`); rec.Code != http.StatusOK {
		t.Fatalf("新局手动写入失败: status=%d body=%s", rec.Code, rec.Body.String())
	}
	newGameFile := filepath.Join(recDir, mayhemItemSetUID(86, "topGames")+".json")
	if !r326Exists(newGameFile) {
		t.Fatal("新局手动写入文件应已落盘")
	}

	state := application.mayhemAutoState()
	state.mu.Lock()
	gotPhase, gotGameKey := state.observedPhase, state.activeGameKey
	state.mu.Unlock()
	if gotPhase != "InProgress" || gotGameKey != "game:880061" {
		t.Fatalf("手动写入成功后应同步活跃阶段与对局键: phase=%q activeGameKey=%q", gotPhase, gotGameKey)
	}

	// 放行迟到的 game_end 清扫：必须中止，不得误删新一局刚写入的方案。
	release()
	waitR325MayhemIdle(t, application)
	if !r326Exists(newGameFile) {
		t.Fatal("迟到的 game_end 清扫误删了新一局手动写入的方案")
	}

	// 即使 observedPhase 为空，只要 activeGameKey 非空或存在当前局写入记录，game_end / startup 清扫也必须中止。
	state.mu.Lock()
	state.observedPhase = ""
	state.mu.Unlock()
	for _, reason := range []string{mayhemSweepReasonGameEnd, mayhemSweepReasonStartup} {
		if res := application.sweepMayhemManagedItemSets(context.Background(), client, reason, time.Now()); res.removed != 0 || !r326Exists(newGameFile) {
			t.Fatalf("存在 activeGameKey/本局写入记录时 %s 清扫必须中止: res=%+v", reason, res)
		}
	}

	// 真正收到新一局 EndOfGame 真实事件后，新局方案应被正常清扫删除。
	fake.set("EndOfGame", nil)
	application.observeMayhemAutoItemSetEvent(context.Background(), client, r326PhaseEvent("EndOfGame"))
	waitR325MayhemIdle(t, application)
	if r326Exists(newGameFile) {
		t.Fatal("新局结束后应正常清扫删除方案")
	}
}

// R326-P3 返工 2(b)：清扫阻塞在 a.itemSetMu 写锁上时，并发开启新一局并写入，新局文件零误删。
func TestR326SweepBlockedOnLockAbortsAfterConcurrentNewGameWrite(t *testing.T) {
	origWriteExclusive := mayhemWriteExclusive
	t.Cleanup(func() { mayhemWriteExclusive = origWriteExclusive })

	installRoot, recDir := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()

	// 先落盘上一局的受管方案，再用共享存储的新实例模拟第 1 局已结束、尚无活跃内存态的场景。
	seedFake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880062))
	seedApp := r326NewApp(t, seedFake, storeDir)
	if rec := r326PostApply(seedApp, `{"championId":145,"kinds":["topWinRate"]}`); rec.Code != http.StatusOK {
		t.Fatalf("seed write status=%d body=%s", rec.Code, rec.Body.String())
	}

	fake := newR326FakeLCU(installRoot, "None", r326MayhemFlow("None", 0))
	application := r326NewApp(t, fake, storeDir)
	client := application.lcu

	sweepAtInstall, releaseSweepInstall := make(chan struct{}), make(chan struct{})
	releaseSweep := sync.OnceFunc(func() { close(releaseSweepInstall) })
	defer releaseSweep()
	var installHits atomic.Int32
	fake.beforeInstall = func() {
		if installHits.Add(1) == 1 {
			close(sweepAtInstall)
			<-releaseSweepInstall
		}
	}

	newGameHoldingLock, releaseNewGameWrite := make(chan struct{}), make(chan struct{})
	releaseWrite := sync.OnceFunc(func() { close(releaseNewGameWrite) })
	defer releaseWrite()
	var writeHits atomic.Int32
	mayhemWriteExclusive = func(h *mayhemDirHandle, name string, data []byte) error {
		if writeHits.Add(1) == 1 {
			close(newGameHoldingLock)
			<-releaseNewGameWrite
		}
		return origWriteExclusive(h, name, data)
	}

	// 1. 启动清扫并在安装目录定位处停住（已完成 hasMayhemManagedEntries，下一步即是拿 a.itemSetMu 锁）。
	sweepDone := make(chan mayhemSweepResult, 1)
	go func() {
		sweepDone <- application.sweepMayhemManagedItemSets(context.Background(), client, mayhemSweepReasonGameEnd, time.Now())
	}()
	select {
	case <-sweepAtInstall:
	case <-time.After(5 * time.Second):
		t.Fatal("清扫未到达安装目录定位阶段")
	}

	// 2. 并发开启新一局海斗并手动写入，待新一局持有 a.itemSetMu 进入写盘钩子时停住。
	nextFlow := r326MayhemFlow("InProgress", 880063)
	fake.set("InProgress", &nextFlow)
	manualDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		manualDone <- r326PostApply(application, `{"championId":86,"kinds":["topGames"]}`)
	}()
	select {
	case <-newGameHoldingLock:
	case <-time.After(5 * time.Second):
		t.Fatal("新局写入未持有写锁进入落盘阶段")
	}

	// 3. 放行清扫让其撞上并阻塞在 a.itemSetMu.Lock() 上，确认其未提前返回后再放行新局完成落盘与登记。
	releaseSweep()
	select {
	case res := <-sweepDone:
		t.Fatalf("清扫本应阻塞在写锁上，却提前返回: %+v", res)
	case <-time.After(25 * time.Millisecond):
	}
	releaseWrite()

	var rec *httptest.ResponseRecorder
	select {
	case rec = <-manualDone:
	case <-time.After(5 * time.Second):
		t.Fatal("新局手动写入未完成")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("新局手动写入应成功: status=%d body=%s", rec.Code, rec.Body.String())
	}

	var sweepRes mayhemSweepResult
	select {
	case sweepRes = <-sweepDone:
	case <-time.After(5 * time.Second):
		t.Fatal("阻塞在写锁上的清扫未完成")
	}
	newGameFile := filepath.Join(recDir, mayhemItemSetUID(86, "topGames")+".json")
	if sweepRes.removed != 0 || sweepRes.failed != 0 || !r326Exists(newGameFile) {
		t.Fatalf("清扫拿到写锁后必须中止且新局文件零误删: sweepRes=%+v exists=%v", sweepRes, r326Exists(newGameFile))
	}
}

// R326-P3 返工 2(c)：清单文件 mayhem-item-sets-manifest.json 损坏时，保守处理，零删除且不覆写既有文件。
func TestR326CorruptManifestConservativeZeroDeletes(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{"非法JSON", `{corrupt-manifest-json`},
		{"不支持的schema", `{"schema":999,"entries":{}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installRoot, recDir := newR325MayhemInstallDir(t)
			storeDir := t.TempDir()
			fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880064))
			seedApp := r326NewApp(t, fake, storeDir)
			if rec := r326PostApply(seedApp, `{"championId":145}`); rec.Code != http.StatusOK {
				t.Fatalf("seed write status=%d body=%s", rec.Code, rec.Body.String())
			}
			managed1 := filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")
			managed2 := filepath.Join(recDir, mayhemItemSetUID(145, "topGames")+".json")
			userSet := r326CopyFixture(t, recDir, "user-custom-set.json", "user-own-aram-build.json")

			// 破坏磁盘上的归属清单，模拟应用重启进入非活跃阶段后触发各类清扫。
			manifestPath := filepath.Join(storeDir, mayhemItemSetManifestFile)
			if err := os.WriteFile(manifestPath, []byte(tc.payload), 0o600); err != nil {
				t.Fatal(err)
			}
			fake.set("None", nil)
			restarted := r326NewApp(t, fake, storeDir)
			client := restarted.lcu

			if restarted.hasMayhemManagedEntries() {
				t.Fatal("清单损坏时应保守视为空清单")
			}
			restarted.observeMayhemAutoItemSetEvent(context.Background(), client, r326PhaseEvent("None"))
			waitR325MayhemIdle(t, restarted)
			if res := restarted.runMayhemStartupSweep(context.Background(), client); res != (mayhemSweepResult{}) {
				t.Fatalf("清单损坏时 startup 清扫必须零删除: %+v", res)
			}
			if res := restarted.sweepMayhemManagedItemSets(context.Background(), client, mayhemSweepReasonGameEnd, time.Now()); res != (mayhemSweepResult{}) {
				t.Fatalf("清单损坏时 game_end 清扫必须零删除: %+v", res)
			}
			for _, f := range []string{managed1, managed2, userSet} {
				if !r326Exists(f) {
					t.Fatalf("清单损坏时必须零删除，文件 %s 不应消失", f)
				}
			}
			raw, err := restarted.storage.readDiagnosticLog()
			if err != nil || !strings.Contains(string(raw), `"mayhem_item_sets_manifest_invalid"`) {
				t.Fatalf("清单损坏应记录诊断日志: err=%v log=%s", err, string(raw))
			}

			// 即使重新进入海斗局手动写入同英雄，也必须保守判为冲突，绝不覆写既有磁盘文件。
			activeFlow := r326MayhemFlow("InProgress", 880065)
			fake.set("InProgress", &activeFlow)
			rec := r326PostApply(restarted, `{"championId":145}`)
			var conflictResp mayhemItemSetsApplyResponse
			if rec.Code != http.StatusConflict || json.Unmarshal(rec.Body.Bytes(), &conflictResp) != nil || conflictResp.Error != "conflict" || len(conflictResp.Skipped) != 2 {
				t.Fatalf("清单损坏时不得覆写既有文件: status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// R326-P3 返工 3：用户手改后保留的条目解除受管登记不再反复触发清扫；
// 即使清单仍非空，同一连接同一非海斗对局内重复 session 事件也只触发一次 non_mayhem 清扫。
func TestR326NonMayhemSweepDedupAndUserModifiedNoRepeat(t *testing.T) {
	sessionEvent := func(t *testing.T, flow lcuGameflowSession) LCUEvent {
		t.Helper()
		raw, err := json.Marshal(flow)
		if err != nil {
			t.Fatal(err)
		}
		return LCUEvent{URI: "/lol-gameflow/v1/session", Data: raw}
	}

	t.Run("用户手改保留项不再反复触发清扫", func(t *testing.T) {
		installRoot, recDir := newR325MayhemInstallDir(t)
		fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880300))
		application := r326NewApp(t, fake, t.TempDir())
		client := application.lcu
		if rec := r326PostApply(application, `{"championId":145}`); rec.Code != http.StatusOK {
			t.Fatalf("seed write status=%d body=%s", rec.Code, rec.Body.String())
		}
		winRate := filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")
		edited := r326CopyFixture(t, recDir, "user-edited-mayhem-145-topGames.json", mayhemItemSetUID(145, "topGames")+".json")

		aram := r326MayhemFlow("InProgress", 880301)
		aram.GameData.Queue.ID = 450
		aram.GameData.Queue.GameMode = "ARAM"
		aram.Map.GameMode = "ARAM"
		fake.set("InProgress", &aram)

		// 第 1 次普通大乱斗 session 事件：清理未手改的 topWinRate，保留手改的 topGames 并解除其受管登记。
		application.observeMayhemAutoItemSetEvent(context.Background(), client, sessionEvent(t, aram))
		waitR325MayhemIdle(t, application)
		if r326Exists(winRate) {
			t.Fatal("未手改的受管方案应被 non_mayhem 清扫删除")
		}
		if !r326Exists(edited) {
			t.Fatal("用户手改方案必须保留")
		}
		if application.hasMayhemManagedEntries() {
			t.Fatal("用户手改条目保留后不应再让 hasMayhemManagedEntries 返回 true")
		}

		// 同一普通大乱斗及后续召唤师峡谷对局中反复收到 session 事件：零额外 LCU 请求、零扫盘。
		installCalls := fake.callCount("/data-store/v1/install-dir")
		sessionCalls := fake.callCount("/lol-gameflow/v1/session")
		for i := 0; i < 3; i++ {
			application.observeMayhemAutoItemSetEvent(context.Background(), client, sessionEvent(t, aram))
			waitR325MayhemIdle(t, application)
		}
		rift := r326MayhemFlow("InProgress", 880302)
		rift.GameData.Queue.ID = 420
		rift.GameData.Queue.GameMode = "CLASSIC"
		rift.GameData.Queue.MapID = 11
		rift.Map.ID = 11
		rift.Map.GameMode = "CLASSIC"
		fake.set("InProgress", &rift)
		for i := 0; i < 2; i++ {
			application.observeMayhemAutoItemSetEvent(context.Background(), client, sessionEvent(t, rift))
			waitR325MayhemIdle(t, application)
		}
		if fake.callCount("/data-store/v1/install-dir") != installCalls || fake.callCount("/lol-gameflow/v1/session") != sessionCalls {
			t.Fatalf("手改条目解除托管后不应再触发 LCU 清扫请求: install=%d->%d session=%d->%d",
				installCalls, fake.callCount("/data-store/v1/install-dir"),
				sessionCalls, fake.callCount("/lol-gameflow/v1/session"))
		}

		// 再回海斗局尝试写入被手改的 kind：仍按未登记冲突拒绝，绝不覆写手改内容。
		nextMayhem := r326MayhemFlow("InProgress", 880303)
		fake.set("InProgress", &nextMayhem)
		rec := r326PostApply(application, `{"championId":145,"kinds":["topGames"]}`)
		var conflictResp mayhemItemSetsApplyResponse
		if rec.Code != http.StatusConflict || json.Unmarshal(rec.Body.Bytes(), &conflictResp) != nil || conflictResp.Error != "conflict" || len(conflictResp.Skipped) != 1 || conflictResp.Skipped[0].Reason != "userModified" {
			t.Fatalf("解除托管后再次写入手改文件必须仍返回 409 conflict: status=%d body=%s", rec.Code, rec.Body.String())
		}
		if raw, err := os.ReadFile(edited); err != nil || !strings.Contains(string(raw), "玩家手改过的海斗方案") {
			t.Fatalf("手改文件内容被破坏: err=%v", err)
		}
	})

	t.Run("同连接同非海斗对局去重", func(t *testing.T) {
		origRemove := mayhemRemoveFile
		t.Cleanup(func() { mayhemRemoveFile = origRemove })

		installRoot, recDir := newR325MayhemInstallDir(t)
		fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880309))
		application := r326NewApp(t, fake, t.TempDir())
		client := application.lcu
		if rec := r326PostApply(application, `{"championId":145,"kinds":["topWinRate"]}`); rec.Code != http.StatusOK {
			t.Fatalf("seed write status=%d body=%s", rec.Code, rec.Body.String())
		}
		winRate := filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")

		// 注入删除失败让清单保持非空，验证同一非海斗对局内多次 session 事件只清扫一次。
		mayhemRemoveFile = func(*mayhemDirHandle, string) error { return errors.New("injected remove failure") }
		aram := r326MayhemFlow("InProgress", 880310)
		aram.GameData.Queue.ID = 450
		aram.GameData.Queue.GameMode = "ARAM"
		aram.Map.GameMode = "ARAM"
		fake.set("InProgress", &aram)

		baseInstall := fake.callCount("/data-store/v1/install-dir")
		baseSession := fake.callCount("/lol-gameflow/v1/session")
		for i := 0; i < 4; i++ {
			application.observeMayhemAutoItemSetEvent(context.Background(), client, sessionEvent(t, aram))
			waitR325MayhemIdle(t, application)
		}
		if gotInstall := fake.callCount("/data-store/v1/install-dir") - baseInstall; gotInstall != 1 {
			t.Fatalf("同连接同普通大乱斗对局重复 session 事件应只查一次 install-dir，实际=%d", gotInstall)
		}
		if gotSession := fake.callCount("/lol-gameflow/v1/session") - baseSession; gotSession != 1 {
			t.Fatalf("同连接同普通大乱斗对局重复 session 事件应只查一次 session，实际=%d", gotSession)
		}

		// 进入下一局新的非海斗对局并恢复删除能力后，应触发新一次 non_mayhem 清扫并删掉遗留文件。
		mayhemRemoveFile = origRemove
		rift := r326MayhemFlow("InProgress", 880311)
		rift.GameData.Queue.ID = 420
		rift.GameData.Queue.GameMode = "CLASSIC"
		rift.GameData.Queue.MapID = 11
		rift.Map.ID = 11
		rift.Map.GameMode = "CLASSIC"
		fake.set("InProgress", &rift)
		application.observeMayhemAutoItemSetEvent(context.Background(), client, sessionEvent(t, rift))
		waitR325MayhemIdle(t, application)
		if r326Exists(winRate) {
			t.Fatal("切换到新的非海斗对局后应重新触发清扫并删除旧海斗方案")
		}
	})
}

// R326-P3 返工 4：首次手动写入时若 state.client == nil，直接绑定而不重置连接态，
// 不得误清已排队的首次自动写入 processingSeq；仅在切换到不同非空客户端时才重置连接态。
func TestR326FirstManualApplyDoesNotClearQueuedAutoProcessingSeq(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	flow := r326MayhemFlow("InProgress", 880400)
	flow.GameData.TeamOne = []lcuLivePlayer{{PUUID: "puuid-r326", ChampionID: 145}}
	fake := newR326FakeLCU(installRoot, "InProgress", flow)
	application := r326NewApp(t, fake, t.TempDir())
	client := application.lcu
	setR325AutoWritePreference(t, application, true, true)

	// 模拟 triggerMayhemAutoItemSetWithHint 已为首次自动写入排队 seq=1，但 goroutine 尚未绑定 state.client。
	state := application.mayhemAutoState()
	state.mu.Lock()
	state.client = nil
	state.nextSeq = 1
	state.processingSeq = 1
	state.queued = true
	state.queuedHint = &mayhemAutoEventHint{phase: "InProgress"}
	initialGen := state.generation
	state.mu.Unlock()

	if rec := r326PostApply(application, `{"championId":145,"kinds":["topWinRate"]}`); rec.Code != http.StatusOK {
		t.Fatalf("first manual apply status=%d body=%s", rec.Code, rec.Body.String())
	}

	state.mu.Lock()
	gotClient := state.client
	gotSeq := state.processingSeq
	gotQueued := state.queued
	gotHint := state.queuedHint
	gotGen := state.generation
	state.mu.Unlock()
	if gotClient != client || gotSeq != 1 || !gotQueued || gotHint == nil || gotGen != initialGen {
		t.Fatalf("首次手动写入不得清空已排队的自动写入状态: sameClient=%v seq=%d queued=%v hint=%v gen=%d wantGen=%d",
			gotClient == client, gotSeq, gotQueued, gotHint != nil, gotGen, initialGen)
	}

	// 排队的首次自动写入 goroutine 随后运行：seq=1 仍有效，应顺利补写未写入的 topGames。
	application.runMayhemAutoItemSetPassWithHint(context.Background(), client, nil, 1)
	if !r326Exists(filepath.Join(recDir, mayhemItemSetUID(145, "topGames")+".json")) {
		t.Fatal("已排队的首次自动写入不应因首次手动写入被丢弃，应补写 topGames")
	}

	// 切换到不同的非空客户端实例时，bindClientLocked 必须重置连接态。
	otherClient := fake.client()
	state.mu.Lock()
	state.processingSeq = 2
	state.queued = true
	state.bindClientLocked(otherClient)
	afterSwitchClient := state.client
	afterSwitchSeq := state.processingSeq
	afterSwitchQueued := state.queued
	afterSwitchPhase := state.observedPhase
	afterSwitchGen := state.generation
	state.mu.Unlock()
	if afterSwitchClient != otherClient || afterSwitchSeq != 0 || afterSwitchQueued || afterSwitchPhase != "" || afterSwitchGen != initialGen+1 {
		t.Fatalf("切换不同客户端时必须重置连接态: sameOther=%v seq=%d queued=%v phase=%q gen=%d",
			afterSwitchClient == otherClient, afterSwitchSeq, afterSwitchQueued, afterSwitchPhase, afterSwitchGen)
	}
}

// 删除失败写 cleanup_failed 与 sweep 日志且保留清单项；故障排除后下次清扫补删。
func TestR326SweepDeleteFailureKeepsManifestAndRetries(t *testing.T) {
	origRemove := mayhemRemoveFile
	t.Cleanup(func() { mayhemRemoveFile = origRemove })

	installRoot, recDir := newR325MayhemInstallDir(t)
	fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880070))
	application := r326NewApp(t, fake, t.TempDir())
	client := application.lcu
	if rec := r326PostApply(application, `{"championId":145,"kinds":["topWinRate"]}`); rec.Code != http.StatusOK {
		t.Fatalf("seed write status=%d body=%s", rec.Code, rec.Body.String())
	}
	file := filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")

	// 先注入删除失败，再通过真实 EndOfGame 事件结束本局（否则活跃局会被安全护栏中止清扫）。
	mayhemRemoveFile = func(*mayhemDirHandle, string) error { return errors.New("injected remove failure") }
	fake.set("EndOfGame", nil)
	application.observeMayhemAutoItemSetEvent(context.Background(), client, r326PhaseEvent("EndOfGame"))
	waitR325MayhemIdle(t, application)

	res := application.sweepMayhemManagedItemSets(context.Background(), client, mayhemSweepReasonGameEnd, time.Now())
	if res.failed != 1 || res.removed != 0 || res.kept != 1 || !r326Exists(file) {
		t.Fatalf("failure sweep=%+v", res)
	}
	raw, err := application.storage.readDiagnosticLog()
	if err != nil || !strings.Contains(string(raw), `"mayhem_item_sets_cleanup_failed"`) || !strings.Contains(string(raw), `"mayhem_item_sets_sweep"`) {
		t.Fatalf("failure diagnostics missing: err=%v log=%s", err, string(raw))
	}

	mayhemRemoveFile = origRemove
	if res := application.sweepMayhemManagedItemSets(context.Background(), client, mayhemSweepReasonGameEnd, time.Now()); res.removed != 1 || res.failed != 0 || r326Exists(file) {
		t.Fatalf("retry sweep=%+v", res)
	}
}

// 用户自行删掉文件后清单里的陈旧条目会被剔除，之后清扫零 IO。
func TestR326SweepPrunesStaleManifestEntries(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	storeDir := t.TempDir()
	fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880080))
	seedApp := r326NewApp(t, fake, storeDir)
	if rec := r326PostApply(seedApp, `{"championId":145,"kinds":["topWinRate"]}`); rec.Code != http.StatusOK {
		t.Fatalf("seed write status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := os.Remove(filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")); err != nil {
		t.Fatal(err)
	}
	fake.set("None", nil)
	application := r326NewApp(t, fake, storeDir)
	res := application.sweepMayhemManagedItemSets(context.Background(), application.lcu, mayhemSweepReasonGameEnd, time.Now())
	if res.candidates != 0 || res.failed != 0 {
		t.Fatalf("stale entry sweep=%+v", res)
	}
	if application.hasMayhemManagedEntries() {
		t.Fatal("陈旧清单项应被剔除")
	}
}

// 盘点新增 mayhem_managed 分类，海斗方案不再混入 other。
func TestR326RecommendationInventoryCountsMayhemManaged(t *testing.T) {
	root := t.TempDir()
	location := settingsLocation{allowedRoot: root, configRoot: filepath.Join(root, "Config")}
	recDir := filepath.Join(location.configRoot, "Global", "Recommended")
	r326CopyFixture(t, recDir, "user-edited-mayhem-145-topGames.json", mayhemItemSetUID(145, "topGames")+".json")
	r326CopyFixture(t, recDir, "user-custom-set.json", "user-own-aram-build.json")
	out := readRecommendationInventory(context.Background(), location)
	if out["mayhem_managed"] != 1 || out["other"] != 1 || out["files"] != 2 {
		t.Fatalf("inventory=%v", out)
	}
}

// AC2：选人初期以 session 键写入英雄 A，拿到稳定 gameId 后换英雄 B 写入，不得误删同局英雄 A，换回 A 也不重写。
func TestR326ManualApplySessionUpgradeKeepsPreviousChampion(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	fake := newR326FakeLCU(installRoot, "ChampSelect", r326MayhemFlow("ChampSelect", 0))
	application := r326NewApp(t, fake, t.TempDir())
	client := application.lcu
	file145 := filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")
	file86 := filepath.Join(recDir, mayhemItemSetUID(86, "topGames")+".json")

	if rec := r326PostApply(application, `{"championId":145}`); rec.Code != http.StatusOK || !r326Exists(file145) {
		t.Fatalf("选人初期写入 145 失败: status=%d body=%s", rec.Code, rec.Body.String())
	}
	before145, err := os.Stat(file145)
	if err != nil {
		t.Fatal(err)
	}

	// 客户端补全真实 gameId 后换英雄写入 86：同局 145 应保留，且 145 再次请求仍命中去重不重写。
	upgraded := r326MayhemFlow("ChampSelect", 880098)
	fake.set("ChampSelect", &upgraded)
	if rec := r326PostApply(application, `{"championId":86,"kinds":["topGames"]}`); rec.Code != http.StatusOK {
		t.Fatalf("升级 gameId 后写入 86 失败: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !r326Exists(file145) || !r326Exists(file86) {
		t.Fatalf("同局升级 gameId 后写入新英雄不得误删旧英雄: 145=%v 86=%v", r326Exists(file145), r326Exists(file86))
	}

	installCalls := fake.callCount("/data-store/v1/install-dir")
	time.Sleep(20 * time.Millisecond)
	if rec := r326PostApply(application, `{"championId":145}`); rec.Code != http.StatusOK {
		t.Fatalf("换回 145 去重返回失败: status=%d body=%s", rec.Code, rec.Body.String())
	}
	after145, err := os.Stat(file145)
	if err != nil || !os.SameFile(before145, after145) || !before145.ModTime().Equal(after145.ModTime()) || fake.callCount("/data-store/v1/install-dir") != installCalls {
		t.Fatalf("换回 145 应命中本局去重且不重写: err=%v", err)
	}

	// 局末统一清扫删除 145 与 86。
	fake.set("EndOfGame", nil)
	application.observeMayhemAutoItemSetEvent(context.Background(), client, r326PhaseEvent("EndOfGame"))
	waitR325MayhemIdle(t, application)
	if r326Exists(file145) || r326Exists(file86) {
		t.Fatalf("局末应清扫本局全部英雄方案: 145=%v 86=%v", r326Exists(file145), r326Exists(file86))
	}
}

// AC4 与自动写入默认关闭：默认配置不自动落盘；开启自动写入后，第 1 局自动写 -> 局末清扫 -> 下一局同英雄自动重新写入。
func TestR326AutoWriteDefaultOffAndNextGameRewrite(t *testing.T) {
	origDebounce := mayhemAutoWriteDebounce
	mayhemAutoWriteDebounce = 0
	t.Cleanup(func() { mayhemAutoWriteDebounce = origDebounce })

	installRoot, recDir := newR325MayhemInstallDir(t)
	flow1 := r326MayhemFlow("InProgress", 880101)
	flow1.GameData.TeamOne = []lcuLivePlayer{{PUUID: "puuid-r326", ChampionID: 145}}
	fake := newR326FakeLCU(installRoot, "InProgress", flow1)
	application := r326NewApp(t, fake, t.TempDir())
	client := application.lcu
	file145 := filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")

	// 默认设置自动写入关闭：不得自动落盘也不请求安装目录。
	if application.mayhemAssistEnabled("autoWriteItemSets") {
		t.Fatal("autoWriteItemSets 默认必须关闭")
	}
	application.runMayhemAutoItemSetPass(context.Background(), client)
	if r326Exists(file145) || fake.callCount("/data-store/v1/install-dir") != 0 {
		t.Fatal("默认关闭自动写入时不得落盘或解析安装目录")
	}

	// 开启自动写入：第 1 局写入成功 -> 局末清扫删除 -> 第 2 局同英雄自动重新写入。
	setR325AutoWritePreference(t, application, true, true)
	application.runMayhemAutoItemSetPass(context.Background(), client)
	if !r326Exists(file145) {
		t.Fatal("开启自动写入后第 1 局应写入方案文件")
	}

	fake.set("EndOfGame", nil)
	application.observeMayhemAutoItemSetEvent(context.Background(), client, r326PhaseEvent("EndOfGame"))
	waitR325MayhemIdle(t, application)
	if r326Exists(file145) {
		t.Fatal("第 1 局结束后应清扫删除方案文件")
	}

	flow2 := r326MayhemFlow("InProgress", 880102)
	flow2.GameData.TeamOne = []lcuLivePlayer{{PUUID: "puuid-r326", ChampionID: 145}}
	fake.set("InProgress", &flow2)
	application.runMayhemAutoItemSetPass(context.Background(), client)
	if !r326Exists(file145) {
		t.Fatal("清理后第 2 局同英雄应重新自动写入")
	}
}
