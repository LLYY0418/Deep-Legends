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

	// 清单只剩被手改的那一项（保留，不再被视作可删除）；诊断日志记录了删除数、保留数与原因。
	application.itemSetMu.Lock()
	manifest := application.loadMayhemManifestLocked()
	application.itemSetMu.Unlock()
	if len(manifest.Entries) != 1 {
		t.Fatalf("manifest entries=%d want 1 (user-modified kept)", len(manifest.Entries))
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

	// 直接重复清扫：幂等，不再删除任何文件。
	res := application.sweepMayhemManagedItemSets(context.Background(), client, mayhemSweepReasonGameEnd, time.Now())
	if res.removed != 0 || res.failed != 0 || res.kept != 1 {
		t.Fatalf("repeat sweep result=%+v want removed=0 failed=0 kept=1", res)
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

// 新一局已开始（观察到活跃阶段）时，迟到的清扫必须中止，不得删除新一局刚写入的方案。
func TestR326SweepAbortsWhenNewGameActive(t *testing.T) {
	installRoot, recDir := newR325MayhemInstallDir(t)
	fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880060))
	application := r326NewApp(t, fake, t.TempDir())
	client := application.lcu
	if rec := r326PostApply(application, `{"championId":145}`); rec.Code != http.StatusOK {
		t.Fatalf("seed write status=%d body=%s", rec.Code, rec.Body.String())
	}
	file := filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")

	state := application.mayhemAutoState()
	state.mu.Lock()
	state.observedPhase = "ChampSelect"
	state.mu.Unlock()
	res := application.sweepMayhemManagedItemSets(context.Background(), client, mayhemSweepReasonGameEnd, time.Now())
	if res.removed != 0 || !r326Exists(file) {
		t.Fatalf("活跃阶段清扫必须中止: %+v", res)
	}

	state.mu.Lock()
	state.observedPhase = ""
	state.mu.Unlock()
	if res := application.sweepMayhemManagedItemSets(context.Background(), client, mayhemSweepReasonGameEnd, time.Now()); res.removed != 2 || r326Exists(file) {
		t.Fatalf("阶段恢复非活跃后应清扫: %+v", res)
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

	mayhemRemoveFile = func(*mayhemDirHandle, string) error { return errors.New("injected remove failure") }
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
	fake := newR326FakeLCU(installRoot, "InProgress", r326MayhemFlow("InProgress", 880080))
	application := r326NewApp(t, fake, t.TempDir())
	client := application.lcu
	if rec := r326PostApply(application, `{"championId":145,"kinds":["topWinRate"]}`); rec.Code != http.StatusOK {
		t.Fatalf("seed write status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := os.Remove(filepath.Join(recDir, mayhemItemSetUID(145, "topWinRate")+".json")); err != nil {
		t.Fatal(err)
	}
	res := application.sweepMayhemManagedItemSets(context.Background(), client, mayhemSweepReasonGameEnd, time.Now())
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
