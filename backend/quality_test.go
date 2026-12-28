package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

var diagnosticExportFilenamePattern = regexp.MustCompile(`attachment; filename="lol-loot-diagnostics-\d{4}-\d{4}\.jsonl"`)

func inventoryTestClient(t *testing.T, handler http.Handler) *LCUClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &LCUClient{baseURL: server.URL, token: "test-token", http: server.Client()}
}

func TestEmptyOwnedInventoryIsValidWhenTwoSourcesAgree(t *testing.T) {
	client := inventoryTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "skins-minimal") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":1001,"owned":false}]`))
			return
		}
		if r.URL.Path == "/lol-inventory/v2/inventory/CHAMPION_SKIN" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
			return
		}
		http.NotFound(w, r)
	}))
	ids, statuses, err := loadOwnedSkinInventory(client, 42, []Skin{{ID: 1001, Name: "测试皮肤", ChampionID: 1}})
	if err != nil || len(ids) != 0 {
		t.Fatalf("empty permanent inventory should be valid: ids=%#v statuses=%#v err=%v", ids, statuses, err)
	}
	if countSourceState(statuses, "success") != 2 {
		t.Fatalf("success sources = %#v", statuses)
	}
}

func TestEmptyAndNonEmptyOwnedSourcesDisagree(t *testing.T) {
	client := inventoryTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "skins-minimal"):
			_, _ = w.Write([]byte(`[{"id":1001,"owned":false}]`))
		case r.URL.Path == "/lol-inventory/v2/inventory/CHAMPION_SKIN":
			_, _ = w.Write([]byte(`[{"itemId":1001,"inventoryType":"CHAMPION_SKIN"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	ids, statuses, err := loadOwnedSkinInventory(client, 42, []Skin{{ID: 1001, Name: "测试皮肤", ChampionID: 1}})
	if err != nil || len(ids) != 0 || countSourceState(statuses, "warning") != 1 {
		t.Fatalf("explicit full-coverage source should win over presence-only disagreement: ids=%#v statuses=%#v err=%v", ids, statuses, err)
	}
}

func TestOneExplicitFullCoverageSourceIsSufficient(t *testing.T) {
	client := inventoryTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "skins-minimal") {
			_, _ = w.Write([]byte(`[{"id":1001,"owned":true}]`))
			return
		}
		http.NotFound(w, r)
	}))
	ids, _, err := loadOwnedSkinInventory(client, 42, []Skin{{ID: 1001, Name: "测试皮肤", ChampionID: 1}})
	if err != nil || !ids[1001] || len(ids) != 1 {
		t.Fatalf("full-coverage explicit source should be accepted: ids=%#v err=%v", ids, err)
	}
}

func TestTransientOwnedSourceFailureStopsCalculation(t *testing.T) {
	client := inventoryTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "skins-minimal"):
			_, _ = w.Write([]byte(`[{"id":1001,"owned":true}]`))
		case r.URL.Path == "/lol-inventory/v2/inventory/CHAMPION_SKIN":
			_, _ = w.Write([]byte(`[{"itemId":1001,"inventoryType":"CHAMPION_SKIN"}]`))
		case strings.Contains(r.URL.Path, "/champions"):
			http.Error(w, "temporary", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	ids, statuses, err := loadOwnedSkinInventory(client, 42, []Skin{{ID: 1001, Name: "测试皮肤", ChampionID: 1}})
	if err != nil || !ids[1001] || len(ids) != 1 || countSourceState(statuses, "failed") != 1 {
		t.Fatalf("a redundant source failure must not veto verified evidence: ids=%#v statuses=%#v err=%v", ids, statuses, err)
	}
}

func countSourceState(statuses []OwnershipSourceStatus, state string) int {
	count := 0
	for _, status := range statuses {
		if status.State == state {
			count++
		}
	}
	return count
}

func TestExplicitOwnershipDoesNotWalkUnknownNestedObjects(t *testing.T) {
	fixture := map[string]any{
		"metadata": map[string]any{"id": float64(1001), "owned": true},
		"skins":    []any{map[string]any{"id": float64(1002), "owned": true}},
	}
	ids := extractOwnedEvidence(fixture, false).OwnedIDs
	if ids[1001] || !ids[1002] || len(ids) != 1 {
		t.Fatalf("only schema-bound skins container should be traversed: %#v", ids)
	}
}

func TestFailedRefreshStateCannotServeOldSnapshot(t *testing.T) {
	a := &app{
		connected: true, summoner: Summoner{SummonerID: 1, PUUID: "secret"},
		allSkins: []Skin{{ID: 1001}}, allSkinsWithBase: []Skin{{ID: 1000}}, owned: []Skin{{ID: 1001}}, remaining: []Skin{{ID: 2001}},
		poolTotal: 2, poolMatched: 2, poolIssues: []PoolIssue{{Name: "old"}}, lcu: &LCUClient{},
		ownership: []OwnershipSourceStatus{{State: "success"}}, catalog: CatalogStats{SkinCount: 1000},
	}
	a.clearSnapshotLocked("disconnected")
	if a.connected || a.summoner.SummonerID != 0 || a.lcu != nil || len(a.allSkins)+len(a.allSkinsWithBase)+len(a.owned)+len(a.remaining) != 0 || a.poolMatched != 0 || len(a.poolIssues) != 0 {
		t.Fatalf("stale state remained after invalidation: %#v", a)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/skins?view=owned", nil)
	recorder := httptest.NewRecorder()
	a.handleSkins(recorder, request)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("stale skins endpoint status = %d", recorder.Code)
	}
}

func TestChromaEndpointKeepsCatalogAndOwnershipSeparate(t *testing.T) {
	a := &app{
		connected: true, snapshotReady: true,
		chromas: []Chroma{
			{ID: 60_103_001, Name: "臻彩测试", ChampionID: 103, IsPrestige: true, Owned: true},
			{ID: 1_030_011, Name: "普通炫彩", ChampionID: 103, ParentSkinID: 103001},
		},
		chromaState: EndpointCapability{Name: "owned-chromas", State: capabilityAvailable, Count: 1},
	}
	request := httptest.NewRequest(http.MethodGet, "/api/chromas", nil)
	recorder := httptest.NewRecorder()
	a.handleChromas(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("chroma endpoint status = %d", recorder.Code)
	}
	var payload struct {
		Count      int      `json:"count"`
		OwnedCount int      `json:"ownedCount"`
		Items      []Chroma `json:"items"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Count != 2 || payload.OwnedCount != 1 || len(payload.Items) != 2 || !payload.Items[0].IsPrestige {
		t.Fatalf("unexpected chroma response: %#v", payload)
	}
}

func TestSnapshotValidationErrorRetainsHealthyClientButNotSnapshot(t *testing.T) {
	client := &LCUClient{token: "temporary"}
	a := &app{poolTotal: 554, poolMatched: 554, allSkins: []Skin{{ID: 9999}}, allSkinsWithBase: []Skin{{ID: 9000}}, owned: []Skin{{ID: 9999}}, snapshotReady: true}
	a.retainClientAfterSnapshotErrorLocked(client, Snapshot{
		Summoner:  Summoner{SummonerID: 7, GameName: "玩家"},
		Ownership: []OwnershipSourceStatus{{Path: "/skins", State: "conflict", Count: 3}},
		Catalog:   CatalogStats{SkinCount: 1700, ChampionCount: 170},
	}, "库存证据冲突")
	if !a.connected || a.snapshotReady || a.lcu != client || a.summoner.GameName != "玩家" || len(a.ownership) != 1 || a.catalog.SkinCount != 1700 {
		t.Fatalf("healthy client or diagnostics were not retained: %#v", a)
	}
	if len(a.allSkins)+len(a.allSkinsWithBase)+len(a.owned)+len(a.remaining) != 0 || a.calculationOKLocked() {
		t.Fatalf("invalid snapshot remained visible: %#v", a)
	}
}

func TestReadLimitedRejectsOversizedBody(t *testing.T) {
	if data, err := readLimited(bytes.NewReader([]byte("1234")), 4); err != nil || string(data) != "1234" {
		t.Fatalf("exact limit failed: %q %v", data, err)
	}
	if _, err := readLimited(bytes.NewReader([]byte("12345")), 4); err == nil {
		t.Fatal("oversized body must fail explicitly")
	}
}

func TestStatusResponseDoesNotExposeStableAccountIdentifiers(t *testing.T) {
	a := &app{connected: true, poolTotal: 1, poolMatched: 1, summoner: Summoner{SummonerID: 7, AccountID: 8, PUUID: "private-puuid", GameName: "玩家", TagLine: "CN1"}}
	recorder := httptest.NewRecorder()
	a.handleStatus(recorder, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	body := recorder.Body.String()
	for _, secret := range []string{"private-puuid", "summonerId", "accountId", "puuid"} {
		if strings.Contains(body, secret) {
			t.Fatalf("status leaked %q: %s", secret, body)
		}
	}
}

func TestPoolManifestValidationAndHashAreDeterministic(t *testing.T) {
	left, err := validatePoolManifest(PoolManifest{Name: "测试", Names: []string{"皮肤 A", "皮肤 B"}})
	if err != nil {
		t.Fatal(err)
	}
	right, err := validatePoolManifest(PoolManifest{Name: "测试", Names: []string{"皮肤 B", "皮肤 A"}})
	if err != nil {
		t.Fatal(err)
	}
	if left.Hash != right.Hash {
		t.Fatalf("order-independent pool hashes differ: %s %s", left.Hash, right.Hash)
	}
	if _, err := validatePoolManifest(PoolManifest{Name: "重复", Names: []string{"海克斯科技·安妮", "海克斯科技 安妮"}}); err == nil {
		t.Fatal("normalized duplicate pool names must be rejected")
	}
	stableLeft, err := validatePoolManifest(PoolManifest{Name: "稳定", Entries: []PoolEntry{{ID: 1001, Name: "皮肤 A"}, {ID: 2001, Name: "皮肤 B"}}})
	if err != nil {
		t.Fatal(err)
	}
	stableRight, err := validatePoolManifest(PoolManifest{Name: "稳定", Entries: []PoolEntry{{ID: 2001, Name: "皮肤 B"}, {ID: 1001, Name: "皮肤 A"}}})
	if err != nil || stableLeft.Hash != stableRight.Hash || stableLeft.SchemaVersion != 2 {
		t.Fatalf("stable manifest validation failed: left=%#v right=%#v err=%v", stableLeft, stableRight, err)
	}
	if _, err := validatePoolManifest(PoolManifest{Name: "重复 ID", Entries: []PoolEntry{{ID: 1001, Name: "A"}, {ID: 1001, Name: "B"}}}); err == nil {
		t.Fatal("duplicate stable skin IDs must be rejected")
	}
}

func TestCSVFormulaInjectionIsNeutralized(t *testing.T) {
	for _, value := range []string{"=cmd", "+1", "-2", "@SUM(A1)"} {
		if got := safeCSVCell(value); !strings.HasPrefix(got, "'") {
			t.Fatalf("unsafe CSV value %q -> %q", value, got)
		}
	}
}

func TestSnapshotDiffRejectsDifferentAccountOrPool(t *testing.T) {
	base := SnapshotRecord{ID: "a", AccountHash: "account-a", PoolHash: "pool-a"}
	if _, err := diffSnapshots(base, SnapshotRecord{ID: "b", AccountHash: "account-a", PoolHash: "pool-b"}); err == nil {
		t.Fatal("different pools must not be compared")
	}
	if _, err := diffSnapshots(base, SnapshotRecord{ID: "b", AccountHash: "account-b", PoolHash: "pool-a"}); err == nil {
		t.Fatal("different accounts must not be compared")
	}
}

func TestSnapshotPersistenceIsRedacted(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"snapshots", "pools", "logs"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store := trackTestStore(t, &localStore{root: root, salt: bytes.Repeat([]byte{1}, 32)})
	pool, _ := validatePoolManifest(PoolManifest{Name: "测试", Version: "1", Names: []string{"测试皮肤"}})
	snapshot := Snapshot{Summoner: Summoner{SummonerID: 7, PUUID: "private-puuid", GameName: "玩家"}, Owned: []Skin{{ID: 1001, Name: "测试皮肤"}}, Remaining: []Skin{}}
	record, err := store.saveSnapshot(snapshot, pool)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "snapshots", record.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-puuid", "玩家", "summonerId", "accountId"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("snapshot leaked %q: %s", secret, data)
		}
	}
}

func TestLatestMatchingSnapshotRequiresAccountAndPoolIdentity(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"snapshots", "pools", "logs"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store := trackTestStore(t, &localStore{root: root, salt: bytes.Repeat([]byte{7}, 32)})
	pool, err := validatePoolManifest(PoolManifest{Name: "历史奖池", Version: "1", Names: []string{"一", "二"}})
	if err != nil {
		t.Fatal(err)
	}
	account := Summoner{PUUID: "account-a"}
	first, err := store.saveSnapshot(Snapshot{Summoner: account, Owned: []Skin{{ID: 1, Name: "一"}}}, pool)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.saveSnapshot(Snapshot{Summoner: account, Owned: []Skin{{ID: 2, Name: "二"}}}, pool)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID {
		t.Fatal("different snapshot state should not be deduplicated")
	}
	got, ok := store.latestMatchingSnapshot(store.accountHash(account), pool.ID, pool.Hash)
	if !ok || got.ID != second.ID {
		t.Fatalf("latest matching snapshot = %#v, ok=%v; want %s", got, ok, second.ID)
	}
	if _, ok := store.latestMatchingSnapshot(store.accountHash(Summoner{PUUID: "account-b"}), pool.ID, pool.Hash); ok {
		t.Fatal("snapshot must not cross accounts")
	}
	if _, ok := store.latestMatchingSnapshot(store.accountHash(account), pool.ID, "different-pool-hash"); ok {
		t.Fatal("snapshot must not cross pool hashes")
	}
}

func TestSnapshotExportUsesSelectedHistoryRecord(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"snapshots", "pools", "logs"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store := trackTestStore(t, &localStore{root: root, salt: bytes.Repeat([]byte{3}, 32)})
	pool, err := validatePoolManifest(PoolManifest{Name: "历史奖池", Version: "14.5", Names: []string{"已拥有皮肤", "剩余皮肤"}})
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.saveSnapshot(Snapshot{
		Summoner:  Summoner{PUUID: "private-puuid"},
		Owned:     []Skin{{ID: 1001, Name: "已拥有皮肤", ChampionName: "英雄甲", Owned: true}},
		Remaining: []Skin{{ID: 1002, Name: "剩余皮肤", ChampionName: "英雄乙"}},
	}, pool)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{storage: store}
	for _, format := range []string{"json", "csv", "html"} {
		t.Run(format, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/snapshots/record/export?format="+format, nil)
			request.SetPathValue("id", record.ID)
			recorder := httptest.NewRecorder()
			a.handleSnapshotExport(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
			}
			body := recorder.Body.String()
			for _, expected := range []string{"已拥有皮肤", "剩余皮肤"} {
				if !strings.Contains(body, expected) {
					t.Fatalf("%s export missing %q: %s", format, expected, body)
				}
			}
			if disposition := recorder.Header().Get("Content-Disposition"); !strings.Contains(disposition, "."+format) {
				t.Fatalf("unexpected Content-Disposition: %q", disposition)
			}
		})
	}
}

func TestLockfileParsingValidatesProtocolAndClient(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid")
	if err := os.WriteFile(valid, []byte("LeagueClient:123:4567:token:https"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := clientFromLockfile(valid)
	if err != nil || client.port != 4567 {
		t.Fatalf("valid lockfile: client=%#v err=%v", client, err)
	}
	invalid := filepath.Join(dir, "invalid")
	if err := os.WriteFile(invalid, []byte("Other:123:4567:token:http"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := clientFromLockfile(invalid); err == nil {
		t.Fatal("foreign insecure lockfile must be rejected")
	}
	if _, ok := clientFromCommandLine(`C:\\Temp\\fake.exe --app-port=1234 --remoting-auth-token=x`); ok {
		t.Fatal("foreign command line must be rejected")
	}
}

func TestTencentClientCommandLineParsing(t *testing.T) {
	commandLine := `"D:\\WeGameApps\\英雄联盟\\LeagueClient\\LeagueClientUx.exe" --riotclient-tencent --region=TENCENT --rso_platform_id=HN1 --remoting-auth-token=private-token --app-port=63405 --install-directory="D:\\WeGameApps\\英雄联盟\\LeagueClient"`
	client, ok := clientFromCommandLine(commandLine)
	if !ok || client.port != 63405 {
		t.Fatalf("Tencent command line was not parsed: client=%#v ok=%v", client, ok)
	}
	client.Close()
	spaced := `C:\\LeagueClientUx.exe --app-port "54321" --remoting-auth-token "private-token"`
	client, ok = clientFromCommandLine(spaced)
	if !ok || client.port != 54321 {
		t.Fatalf("spaced command line was not parsed: client=%#v ok=%v", client, ok)
	}
	client.Close()
}

func TestSnapshotRecordJSONContainsOnlyExpectedAccountHash(t *testing.T) {
	record := SnapshotRecord{SchemaVersion: 1, ID: "20260807T000000Z", CapturedAt: time.Now(), AccountHash: "hash"}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "PUUID") || strings.Contains(string(data), "Summoner") {
		t.Fatalf("unexpected private schema: %s", data)
	}
}

func TestPrivacyListsEveryClientWrite(t *testing.T) {
	recorder := httptest.NewRecorder()
	(&app{}).handlePrivacy(recorder, httptest.NewRequest(http.MethodGet, "/api/privacy", nil))
	var privacy struct {
		Reads           []string `json:"reads"`
		ExplicitWrites  []string `json:"explicitWrites"`
		AutomaticWrites []string `json:"automaticWrites"`
		ExternalReads   []string `json:"externalReads"`
		Stores          []string `json:"stores"`
		NeverStores     []string `json:"neverStores"`
		Disclosure      string   `json:"mayhemRatingDisclosure"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &privacy); err != nil {
		t.Fatal(err)
	}
	if len(privacy.ExplicitWrites) != 12 {
		t.Fatalf("explicit client writes = %#v", privacy.ExplicitWrites)
	}
	if len(privacy.AutomaticWrites) != 12 {
		t.Fatalf("automatic client writes = %#v", privacy.AutomaticWrites)
	}
	automaticWrites := strings.Join(privacy.AutomaticWrites, "\n")
	for _, expected := range []string{"进入游戏时的镜头模式默认不修改", "General.CameraMode", "原子替换", "不修改 WASD", "默认关闭", "ReadyCheck", "EndOfGame", "Reconnect", "点赞", "任务庆祝", "阵营位置", "房主", "邀请", "匹配", "禁用", "选用", "海斗流派装备方案"} {
		if !strings.Contains(automaticWrites, expected) {
			t.Fatalf("automatic write statement is missing %q: %s", expected, automaticWrites)
		}
	}
	writes := strings.Join(privacy.ExplicitWrites, "\n")
	for _, expected := range []string{"头像", "旗帜", "不动表情", "符文", "装备方案", "清空本应用写入的出装方案", "英雄选择", "[DL] ", "页数已满", "复用或创建一页", "清理多余自建页", "不可编辑或不可删除页", "EndOfGame", "绝不删除其它符文页", "回放", "生涯背景", "个性签名", "头像框", "逐项领取", "客户端界面", "只读属性", "符号链接", "海斗流派装备方案", "切换为无边框", "General.WindowMode", "无边框"} {
		if !strings.Contains(writes, expected) {
			t.Fatalf("privacy statement is missing %q: %s", expected, writes)
		}
	}
	if strings.Contains(writes, "生涯背景皮肤与炫彩") {
		t.Fatalf("privacy statement still claims facade chroma support: %s", writes)
	}
	externalReads := strings.Join(privacy.ExternalReads, "\n")
	for _, expected := range []string{"绝活哥", "OP.GG 韩服专家榜", "第三方玩家 Riot ID", "Riot 官方接口", "公开对局", "不携带本机账号", "6 小时"} {
		if !strings.Contains(externalReads, expected) {
			t.Fatalf("specialist external-read statement is missing %q: %s", expected, externalReads)
		}
	}
	for _, expected := range []string{"ARAMKit", "国服玩家总览", "昵称与 Tag", "第三方估算分", "24 小时", "失败缓存 2 分钟", "韩服不发送"} {
		if !strings.Contains(externalReads, expected) {
			t.Fatalf("ARAMKit external-read statement is missing %q: %s", expected, externalReads)
		}
	}
	if !strings.Contains(privacy.Disclosure, "打开国服玩家总览") || !strings.Contains(privacy.Disclosure, "ARAMKit") {
		t.Fatalf("ARAMKit visible disclosure = %q", privacy.Disclosure)
	}
	reads := strings.Join(privacy.Reads, "\n")
	for _, expected := range []string{"League Client", "RiotClientServices", "aliases/v1/lookup", "独立端口和令牌", "PUUID", "小区域屏幕像素", "不读游戏内存", "不注入", "窗口位置"} {
		if !strings.Contains(reads, expected) {
			t.Fatalf("local read statement is missing %q: %s", expected, reads)
		}
	}
	stores := strings.Join(privacy.Stores, "\n")
	for _, expected := range []string{"mayhem-title-fingerprints.json", "256-bit", "由主后端落盘", "128 KiB", "不外发"} {
		if !strings.Contains(stores, expected) {
			t.Fatalf("mayhem title cache storage statement is missing %q: %#v", expected, privacy.Stores)
		}
	}
	if strings.Contains(stores, "128-bit") {
		t.Fatalf("mayhem title cache storage statement still claims 128-bit: %#v", privacy.Stores)
	}
	if !strings.Contains(stores, "脱敏账号标识") || !strings.Contains(strings.Join(privacy.NeverStores, "\n"), "PUUID") {
		t.Fatalf("LP storage privacy boundary is incomplete: stores=%#v never=%#v", privacy.Stores, privacy.NeverStores)
	}
	if !strings.Contains(strings.Join(privacy.NeverStores, "\n"), "不外发") || !strings.Contains(stores, "锚点") {
		t.Fatal("R99 privacy boundary missing")
	}
	for _, expected := range []string{"战利品", "待领取奖励", "任务", "活动奖励", "截屏像素", "不落盘", "不上传", "不读游戏内存", "不注入"} {
		if !strings.Contains(strings.Join(privacy.NeverStores, "\n"), expected) {
			t.Fatalf("reward/capture storage privacy boundary is missing %q: %#v", expected, privacy.NeverStores)
		}
	}
}

// privacyStoreDirectoryCoverage 把「源码里实际会被创建的本地目录」映射到 stores 声明中
// 必须出现的关键词。声明写的是存了什么内容而不是目录名，所以这里用内容关键词对齐，
// 一个目录的全部关键词都命中才算被声明覆盖。
var privacyStoreDirectoryCoverage = map[string][]string{
	ladderDirectory:  {"kr-solo-ladder-v1", "公开榜单的 Riot ID"},
	"mayhem-ratings": {"mayhem-ratings", "24 小时", "2 分钟", "4 MiB"},
	"client-catalog": {"client-catalog", "装备", "符文", "召唤师技能", "不含账号标识"},
	// storage.go openLocalStore 启动期创建
	"updates":          {"自动更新", "安装包"},
	"pools":            {"奖池清单"},
	"snapshots":        {"历史快照"},
	"season-stats":     {"本赛季个人对局统计", "海克斯与装备 ID", "4 MiB"},
	"logs":             {"诊断事件"},
	"prestige-artwork": {"原画"},
	"champion-data":    {"英雄统计数据的公开信封"},
	// storage.go 之外由 newPublicBinaryCache / MkdirAll 创建
	"champion-images":        {"英雄与皮肤图标"},
	"community-images":       {"英雄与皮肤图标"},
	"profile-icons":          {"玩家头像"},
	"perk-catalog":           {"符文与海克斯目录"},
	"client-history":         {"本人最近战绩快照", "PUUID"},
	"riot-identities":        {"锚点", "Riot ID"},
	"riot-matches":           {"对局内容", "PUUID"},
	"rune-starters":          {"出门装净购买缓存", "600 条", "128 MiB"},
	"specialist-leaderboard": {"绝活哥公开选手名单", "128 条", "不外发"},
	"specialist-match-index": {"绝活哥对局小索引", "2048 条", "不外发"},
	// R127 P1-c.3：按 gameId 落盘的韩服每场平均段位（7 天）。
	"match-tiers":   {"韩服每场平均段位", "4000 条"},
	"pro-runes-v1":  {"职业选手的符文与装备明细"},
	"pro-directory": {"职业名单与账号快照"},
	"pro-profiles":  {"职业名单与账号快照"},
}

// privacyStoreDirectoryExemptions 是显式豁免清单：目录确实会被创建，但刻意不出现在
// stores 里。每条都必须写人话理由，空理由直接判失败。R120 P1-4 拍板后所有目录都已
// 声明，所以现在是空的——将来真要豁免，理由写在这里，而不是把目录从覆盖表里删掉。
var privacyStoreDirectoryExemptions = map[string]string{}

// TestPrivacyStoresDeclareEveryLocalDirectory 是结构性对照：目录清单从源码解析出来，
// 不是写死在本测试里。新增一个未声明的目录、或删掉 stores 里的某一条，都会红。
func TestPrivacyStoresDeclareEveryLocalDirectory(t *testing.T) {
	sources := map[string]string{}
	var packageText strings.Builder
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		sources[name] = string(data)
		packageText.WriteString(sources[name])
		packageText.WriteString("\n")
	}
	if len(sources) < 20 {
		t.Fatalf("只读到 %d 个 Go 源文件，本测试必须在 backend 包目录里运行", len(sources))
	}
	all := packageText.String()
	constantValue := func(identifier string) string {
		match := regexp.MustCompile(regexp.QuoteMeta(identifier) + `\s*=\s*"([a-z0-9-]+)"`).FindStringSubmatch(all)
		if match == nil {
			return ""
		}
		return match[1]
	}
	created := map[string]string{}
	record := func(dir, where string) {
		if dir == "" {
			return
		}
		if _, ok := created[dir]; !ok {
			created[dir] = where
		}
	}
	for name, text := range sources {
		// (a) storage.go 启动期那一个 MkdirAll 循环的目录清单
		if name == "storage.go" {
			list := regexp.MustCompile("for _, path := range \\[\\]string\\{([^\\n]*)\\}").FindStringSubmatch(text)
			if list == nil {
				t.Fatal("storage.go 的启动期目录清单形状变了，请同步更新本测试的解析逻辑")
			}
			// 清单里有 filepath.Join(root, "x") 这种自带逗号的项，按逗号硬切会切碎，
			// 所以只在括号深度 0 的位置切分。
			items, depth, start := []string{}, 0, 0
			for index := 0; index < len(list[1]); index++ {
				switch list[1][index] {
				case '(':
					depth++
				case ')':
					depth--
				case ',':
					if depth == 0 {
						items = append(items, list[1][start:index])
						start = index + 1
					}
				}
			}
			items = append(items, list[1][start:])
			for _, item := range items {
				item = strings.TrimSpace(item)
				if item == "root" {
					// 存储根本身不是子目录；根级散文件由 stores 的「本机偏好与界面令牌」等条目声明
					continue
				}
				if match := regexp.MustCompile(`^filepath\.Join\(root, "([a-z0-9-]+)"\)$`).FindStringSubmatch(item); match != nil {
					record(match[1], name)
					continue
				}
				if match := regexp.MustCompile(`^filepath\.Join\(root, ([A-Za-z_][A-Za-z0-9_]*)\)$`).FindStringSubmatch(item); match != nil {
					value := constantValue(match[1])
					if value == "" {
						t.Fatalf("无法解析 storage.go 里的目录常量 %s", match[1])
					}
					record(value, name)
					continue
				}
				t.Fatalf("storage.go 启动期目录清单里出现无法解析的项 %q，请同步更新本测试", item)
			}
		}
		// R235: client history uses a scoped relative file key; writeLocalStoreFile
		// creates its parent directory instead of a startup MkdirAll entry.
		if name == "client_history_snapshot.go" && strings.Contains(text, `filepath.Join("client-history"`) {
			record("client-history", name)
		}
		if name == "opgg_ladder.go" && strings.Contains(text, "filepath.Join(ladderDirectory,") &&
			strings.Contains(text, "writeLocalStoreFile(p.store, key.file(),") {
			record(ladderDirectory, name)
		}
		// (b) newPublicBinaryCache(store, "dir", 条数上限, 字节上限)
		for _, match := range regexp.MustCompile(`newPublicBinaryCache\([^,]+,\s*"([a-z0-9-]+)"`).FindAllStringSubmatch(text, -1) {
			record(match[1], name)
		}
		// (c) 变量 = filepath.Join(<...>root, "dir")，且同一文件里对该变量调用 MkdirAll
		for _, match := range regexp.MustCompile(`([A-Za-z_][\w.]*)\s*(?::=|=)\s*filepath\.Join\([\w.]*root,\s*"([a-z0-9-]+)"\)`).FindAllStringSubmatch(text, -1) {
			if regexp.MustCompile(`MkdirAll\(` + regexp.QuoteMeta(match[1]) + `\b`).MatchString(text) {
				record(match[2], name)
			}
		}
	}
	// 解析失效时枚举结果会突然变少，那等于本测试悄悄放过一切，所以先钉一个下限。
	if len(created) < 14 {
		t.Fatalf("只枚举到 %d 个本地目录（%v），源码解析逻辑可能已失效", len(created), created)
	}
	dirs := make([]string, 0, len(created))
	for dir := range created {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	t.Logf("从源码枚举到 %d 个本地存储目录：%v", len(dirs), dirs)
	for dir := range privacyStoreDirectoryCoverage {
		if _, ok := created[dir]; !ok {
			t.Errorf("覆盖表登记的目录 %q 在源码里找不到创建点，覆盖表已过期", dir)
		}
	}
	recorder := httptest.NewRecorder()
	(&app{}).handlePrivacy(recorder, httptest.NewRequest(http.MethodGet, "/api/privacy", nil))
	var privacy struct {
		Stores []string `json:"stores"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &privacy); err != nil {
		t.Fatal(err)
	}
	stores := strings.Join(privacy.Stores, "\n")
	for _, dir := range dirs {
		if reason, exempt := privacyStoreDirectoryExemptions[dir]; exempt {
			if strings.TrimSpace(reason) == "" {
				t.Errorf("目录 %q 的豁免没有写理由", dir)
			}
			continue
		}
		keywords, ok := privacyStoreDirectoryCoverage[dir]
		if !ok {
			t.Errorf("目录 %q（创建于 %s）没有登记进隐私声明覆盖表：要么把它的实际内容写进 features.go 的 stores，要么在 privacyStoreDirectoryExemptions 里写明豁免理由", dir, created[dir])
			continue
		}
		if len(keywords) == 0 {
			t.Errorf("目录 %q 的覆盖关键词为空，等于没有断言", dir)
			continue
		}
		for _, keyword := range keywords {
			if !strings.Contains(stores, keyword) {
				t.Errorf("目录 %q 的存储声明缺少关键词 %q；stores=%#v", dir, keyword, privacy.Stores)
			}
		}
	}
}

// P3-1（R120 复测）加固：把生产源码里「创建目录」与「写本地存储」的调用点按
// 文件+次数钉死。TestPrivacyStoresDeclareEveryLocalDirectory 的三条解析规则有已
// 证实的盲区：行内 os.MkdirAll(filepath.Join(store.root, "x"), …)、目录名走常量、
// 根变量不叫 root、以及 writeLocalStoreFile 用 "x/y.json" 隐式建子目录——这四种
// 写法都能绕开枚举。但它们都必然**新增或改动一个调用点**，所以把调用点清单钉死，
// 任何新写法都会先在这里红，逼作者归类：要么进覆盖表并补 stores 声明，要么写豁免
// 理由，不允许悄悄多出一个没人审过的落盘点。
var privacyMkdirCallPins = map[string]int{
	"aramkit.go":                     1, // 不可变公开文件仅在既有champion-data缓存子目录内落盘，不含身份。
	"license_device.go":              1, // 当前用户 DPAPI 设备凭据、计数器和签名租约；stores 明确声明。
	"update_data_migration.go":       2, // 既有本地数据的升级暂存与目标复制；stores 明确声明，不新增采集。
	"champion_images.go":             1, // newPublicBinaryCache：所有公开二进制/数据缓存目录的唯一创建点
	"item_set_authorized_cleanup.go": 1, // 游戏安装目录里的备份标记（非 store root，属 explicitWrites 范畴）
	"item_set_migration.go":          1, // 游戏安装目录里的装备方案备份（同上）
	"item_set_recommended.go":        1, // 游戏 Config/Global/Recommended（同上）
	"pro_runes.go":                   1, // pro-runes-v1 职业赛事缓存
	"storage.go":                     2, // 启动期目录清单 + writeLocalStoreFile 的隐式父目录
	"update.go":                      1, // updates 目录兜底
	"diagnostic_key_events.go":       1, // R330 T06：既有 logs 目录下 diagnostics.key.jsonl 关键诊断副本（上限 256KB，与主诊断日志同口径脱敏，不新增采集）。
	"specialist_match_index.go":      1, // R347 P4：specialist-rows 绝活哥推荐符文行磁盘缓存（上限 200 份 / 8 MiB / 7 天；stores 明确声明，不含本机账号或凭据）。
}
var privacyStoreWriteCallPins = map[string]int{
	// R317 retired observation files no longer own persistent account data.
	// Their exact-file startup cleanup lives in retired_arena_cache.go.
	"patch_release_schedule.go":       1, // Root patch-release-schedule.json: declared public release dates and local refresh status; no account data.
	"ui_preferences.go":               1, // Root ui-preferences.json: local UI choices/read revisions; no new directory.
	"player_tags.go":                  1, // Root player-tags.json: user-authored local player tags/notes; no upload or new directory.
	"patch_notes.go":                  1, // Root patch-notes.json: public official patch text cache; no player data.
	"github_stars.go":                 1, // github-stars.json: fixed public repository star count and timestamp, six-hour cache; no user data.
	"client_autostart.go":             1, // client-autostart.json: declared local original startup bytes for reversible changes.
	"opgg_ladder.go":                  1, // kr-solo-ladder-v1: public Riot IDs and leaderboard metrics, declared in stores.
	"pro_scoped_refresh.go":           1, // pro-account-identities.json: declared permanent public roster Riot ID -> PUUID only; excludes the user/friends.
	"announcements.go":                1, // Public notice cache; no account, player identity or read state.
	"collection_retry_cache.go":       1, // R241: declared blank-entry failure digests + 1h expiry; no account/ownership/quantity.
	"season_head_refresh.go":          1, // R241: existing declared season-stats file, latest GameID/freshness timestamp only; no new directory or source.
	"arena_squad_store.go":            1, // R230: root arena-squad.json; stores explicitly declares identities and 2h expiry.
	"client_history_snapshot.go":      1, // R235: self history snapshot; explicitly declared in stores.
	"match_tags.go":                   1, // match-tags/source/server/gameId: sanitized checkpoints and tags; stores explicitly declares 5000-entry LRU.
	"riot_key_settings.go":            1, // 用户明确保存/清除及升级迁移的本机 Key；stores 明确声明。
	"game_camera_mode.go":             1, // 根级 game-settings-sync.json：stores 的镜头模式偏好；沿用旧文件名以保留升级前的选择。
	"rank_split_state.go":             1, // R316: root rank-split-windows.json; only server/queue and public season id/start/end/next, no account data.
	"arena_self_fame.go":              1, // R318: root arena-self-fame.json; only self fame/level/thresholds/observedAt, no account or player identity.
	"overview_art.go":                 1, // R334: root overview-backgrounds.json; hashed player key + last background skin/art paths, 64 entries; declared in stores.
	"season_stats.go":                 1, // season-stats/<source>/<hash>-<season>.json（source 子目录由 writeLocalStoreFile 隐式创建）
	"update.go":                       3, // 根级 update-settings.json ×1、update-manifest.json ×2
	"update_sources.go":               1, // 根级 update-settings.json 的成功线路偏好；既有 stores 自动更新设置，不含账号数据。
	"mayhem_recognizer_supervisor.go": 1, // R325 W3 T11：根级 mayhem-title-fingerprints.json（256-bit 标题指纹缓存，上限 512 条 / 128 KiB；stores 明确声明，不含像素、账号或凭据）。
}

func TestPrivacyStoreDirectoryCreationCallSitesArePinned(t *testing.T) {
	mkdirPattern := regexp.MustCompile(`os\.Mkdir(?:All)?\(`)
	writePattern := regexp.MustCompile(`writeLocalStoreFile\(`)
	writeDefPattern := regexp.MustCompile(`func writeLocalStoreFile\(`)
	mkdirCounts := map[string]int{}
	writeCounts := map[string]int{}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if n := len(mkdirPattern.FindAllStringIndex(text, -1)); n > 0 {
			mkdirCounts[name] = n
		}
		if n := len(writePattern.FindAllStringIndex(text, -1)) - len(writeDefPattern.FindAllStringIndex(text, -1)); n > 0 {
			writeCounts[name] = n
		}
	}
	check := func(label string, got, pinned map[string]int) {
		t.Helper()
		for file, want := range pinned {
			if got[file] != want {
				t.Errorf("%s调用点清单不符：%s 钉死 %d 处、实际 %d 处。新增/删除落盘点必须先在隐私声明覆盖表（privacyStoreDirectoryCoverage）或豁免清单里归类，再同步更新钉死值", label, file, want, got[file])
			}
		}
		for file, count := range got {
			if _, ok := pinned[file]; !ok {
				t.Errorf("%s调用点出现在未钉死的文件 %s（%d 处）：先归类（stores 声明或豁免理由），再把它加进钉死清单", label, file, count)
			}
		}
	}
	check("目录创建（os.Mkdir/os.MkdirAll）", mkdirCounts, privacyMkdirCallPins)
	check("本地存储写入（writeLocalStoreFile）", writeCounts, privacyStoreWriteCallPins)
}

func TestLootFallbackDiagnosticRuntimePayloadNeverStoresItemDetails(t *testing.T) {
	var eventsMu sync.Mutex
	events := make([]map[string]any, 0, 1)
	items := enrichLootItemsWithMetadata([]LootItem{{
		LootID: "CHAMPION_266", LocalizedName: "未命名战利品", Type: "CHAMPION_RENTAL", Count: 30,
	}}, nil, nil, func(event map[string]any) {
		eventsMu.Lock()
		defer eventsMu.Unlock()
		events = append(events, event)
	})
	eventsMu.Lock()
	defer eventsMu.Unlock()
	if len(items) != 1 || len(events) != 1 {
		t.Fatalf("fallback runtime fixture = items:%#v events:%#v", items, events)
	}
	payload, err := json.Marshal(events[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), "CHAMPION_266") || strings.Contains(string(payload), `"count"`) || strings.Contains(string(payload), `"loot_id"`) {
		t.Fatalf("loot fallback diagnostic leaked item details: %s", payload)
	}
	if events[0]["loot_id_prefix"] != "CHAMPION_" || events[0]["type_empty"] != false {
		t.Fatalf("loot fallback diagnostic lost safe diagnostic fields: %#v", events[0])
	}
}

func TestFriendlyErrorDoesNotExposeLocalDetails(t *testing.T) {
	message := friendlyError(&LCUHTTPError{Path: "/secret/path?token=abc", StatusCode: 500})
	for _, secret := range []string{"/secret/path", "token=abc", "HTTP 500"} {
		if strings.Contains(message, secret) {
			t.Fatalf("friendly error leaked %q: %s", secret, message)
		}
	}
}

func TestFriendlyDiscoveryErrorsAreActionableAndRedacted(t *testing.T) {
	permissionMessage := friendlyError(errLCUCredentialsUnreadable)
	if !strings.Contains(permissionMessage, "管理员身份") || strings.Contains(permissionMessage, "token") {
		t.Fatalf("unexpected permission message: %s", permissionMessage)
	}
	probeMessage := friendlyError(errLCUProbeFailed)
	if !strings.Contains(probeMessage, "本机日志") || strings.Contains(probeMessage, "token") {
		t.Fatalf("unexpected probe message: %s", probeMessage)
	}
}

func TestDiagnosticsExposeOnlyDiscoveryCounts(t *testing.T) {
	a := &app{discovery: LCUDiscoveryStatus{
		AttemptAt: time.Now(), Method: "native", ProcessCount: 2, UnreadableProcesses: 1,
		CommandLineCount: 1, CredentialCandidates: 1, LockfilesChecked: 20, LockfilesFound: 0,
		ProbeFailures: 1, Result: "probe-failed", Detail: "已找到客户端凭据，但本地接口尚未响应",
	}}
	recorder := httptest.NewRecorder()
	a.handleDiagnostics(recorder, httptest.NewRequest(http.MethodGet, "/api/diagnostics", nil))
	body := recorder.Body.String()
	for _, expected := range []string{`"method":"native"`, `"processCount":2`, `"result":"probe-failed"`} {
		if !strings.Contains(body, expected) {
			t.Fatalf("diagnostics missing %s: %s", expected, body)
		}
	}
	for _, secret := range []string{"private-token", "remoting-auth-token", "app-port"} {
		if strings.Contains(body, secret) {
			t.Fatalf("diagnostics leaked %q: %s", secret, body)
		}
	}
}

// Historical whole-file guard: add any new diagnostic-emitting file here.
// TestR86DiagnosticEmittersAreDiscoveredAcrossSourceFiles also discovers direct
// emitters automatically; neither guard replaces runtime schema/privacy review.
func TestDiagnosticSourcesExcludeStableIdentifiers(t *testing.T) {
	forbidden := []string{
		`"queue_type":`, `"queue_types":`,
		`"accountHash":`, `"puuid":`, `"requested_participant_id":`, `"event_participant_ids":`,
		`"region": regionKey`,
	}
	for _, source := range []string{"gameplay.go", "lp_tracker.go", "match_timeline.go", "sgp_api.go"} {
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range forbidden {
			if strings.Contains(string(data), field) {
				t.Errorf("%s contains forbidden diagnostic field %s", source, field)
			}
		}
	}
	// R39/R68 and the R74 item-set trace explicitly permit game ID on
	// aggregate roster/position diagnostics and the bounded recommendation/apply
	// chain. All player/account identity fields remain forbidden above.
	gameplayData, err := os.ReadFile("gameplay.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		`"event": "live_roster_shape", "game_id":`,
		`"game_mode": response.GameMode, "game_id": response.GameID`,
		`"event": "live_recommendations_request"`,
		`"event": "live_recommendations_response"`,
		`"event": "item_set_apply"`,
	} {
		if !strings.Contains(string(gameplayData), required) {
			t.Errorf("gameplay.go missing reviewed game_id diagnostic scope %s", required)
		}
	}
	// R61 permits server_id only on the Tencent Riot-ID lookup outcome event;
	// the value is the reviewed shard identifier, never a player identifier.
	if strings.Count(string(gameplayData), `"server_id":`) != 1 || !strings.Contains(string(gameplayData), `"event": "tencent_riot_id_lookup"`) {
		t.Errorf("gameplay.go server_id diagnostic is not scoped to tencent_riot_id_lookup")
	}
}

func TestConcurrentIdenticalSnapshotsAreDeduplicated(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"snapshots", "pools", "logs"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store := trackTestStore(t, &localStore{root: root, salt: bytes.Repeat([]byte{2}, 32)})
	pool, _ := validatePoolManifest(PoolManifest{Name: "测试", Version: "1", Names: []string{"测试皮肤"}})
	snapshot := Snapshot{Summoner: Summoner{PUUID: "private"}}
	const count = 12
	ids := make(chan string, count)
	errs := make(chan error, count)
	var wait sync.WaitGroup
	for range count {
		wait.Add(1)
		go func() {
			defer wait.Done()
			record, err := store.saveSnapshot(snapshot, pool)
			if err != nil {
				errs <- err
				return
			}
			ids <- record.ID
		}()
	}
	wait.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	unique := map[string]bool{}
	for id := range ids {
		unique[id] = true
	}
	if len(unique) != 1 {
		t.Fatalf("unique snapshot IDs = %d, want 1 exact-state record", len(unique))
	}
	entries, err := os.ReadDir(filepath.Join(root, "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("snapshot files = %d, want 1", len(entries))
	}
}

func TestDiagnosticLogRotationRemainsBounded(t *testing.T) {
	root := t.TempDir()
	logs := filepath.Join(root, "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(logs, "diagnostics.jsonl")
	backup := filepath.Join(logs, "diagnostics.1.jsonl")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 2*1024*1024+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := trackTestStore(t, &localStore{root: root})
	if err := store.appendDiagnostic(map[string]any{"event": "test"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() > 4096 {
		t.Fatalf("active diagnostic log was not rotated: info=%v err=%v", info, err)
	}
	if backupInfo, err := os.Stat(backup); err != nil || backupInfo.Size() <= 2*1024*1024 {
		t.Fatalf("diagnostic backup missing after rotation: info=%v err=%v", backupInfo, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("rotated diagnostic lines = %d: %s", len(lines), data)
	}
	var rotated map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rotated); err != nil {
		t.Fatal(err)
	}
	if rotated["event"] != "log_rotated" || rotated["previous_lines"] != float64(1) || rotated["previous_bytes"] != float64(2*1024*1024+1) {
		t.Fatalf("rotation marker = %#v", rotated)
	}
}

func TestDiagnosticRotationImmediatelyRestoresBuildSnapshot(t *testing.T) {
	root := t.TempDir()
	logs := filepath.Join(root, "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	store := trackTestStore(t, &localStore{root: root})
	a := &app{storage: store}
	a.recordAppStartDiagnostic()
	a.enableDiagnosticRotationSnapshot()
	// Release the writer before an external fixture replaces its file.
	store.diagnosticMu.Lock()
	if err := store.releaseDiagnosticLocked(); err != nil {
		t.Fatal(err)
	}
	store.diagnosticMu.Unlock()
	path := filepath.Join(logs, "diagnostics.jsonl")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 2*1024*1024+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.appendDiagnostic(map[string]any{"event": "after_rotation"}); err != nil {
		t.Fatal(err)
	}
	data, err := store.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 {
		t.Fatalf("rotated log lines = %d, want marker + triggering event + build snapshot: %s", len(lines), data)
	}
	var snapshot map[string]any
	if err := json.Unmarshal([]byte(lines[2]), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot["event"] != "app_start" || snapshot["version"] != version || snapshot["build_fingerprint"] != buildFingerprint || snapshot["riot_key_source"] != riotKeySource() {
		t.Fatalf("post-rotation build snapshot = %#v", snapshot)
	}
}

func TestAppStartDiagnosticIdentifiesBuild(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &app{storage: trackTestStore(t, &localStore{root: root})}
	a.recordAppStartDiagnostic()
	data, err := a.storage.readDiagnosticLog()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("app start should be the first diagnostic line, got %d: %s", len(lines), data)
	}
	var event map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &event); err != nil {
		t.Fatal(err)
	}
	if event["event"] != "app_start" || event["version"] != version || event["build_fingerprint"] != buildFingerprint || event["riot_key_source"] != riotKeySource() || event["time"] == nil {
		t.Fatalf("app start diagnostic = %#v", event)
	}
}

func TestDiagnosticLogDownloadUsesTrustedFixedFile(t *testing.T) {
	root := t.TempDir()
	logs := filepath.Join(root, "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	store := trackTestStore(t, &localStore{root: root})
	if err := store.appendDiagnostic(map[string]any{"event": "lcu_discovery", "result": "process-not-found"}); err != nil {
		t.Fatal(err)
	}
	a := &app{storage: store}
	recorder := httptest.NewRecorder()
	a.handleDiagnosticLog(recorder, httptest.NewRequest(http.MethodGet, "/api/diagnostics/log", nil))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"event":"lcu_discovery"`) {
		t.Fatalf("unexpected diagnostic download: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if disposition := recorder.Header().Get("Content-Disposition"); !diagnosticExportFilenamePattern.MatchString(disposition) {
		t.Fatalf("unexpected disposition: %q", disposition)
	}
	lines := bytes.Split(bytes.TrimSpace(recorder.Body.Bytes()), []byte{'\n'})
	if len(lines) != 3 || !strings.Contains(recorder.Body.String(), `"event":"accept_focus_inspection_end"`) {
		t.Fatalf("expected original event, export checkpoint, focus availability: %s", recorder.Body.String())
	}
	for _, line := range lines {
		var downloaded map[string]any
		if err := json.Unmarshal(line, &downloaded); err != nil || downloaded["time"] == nil {
			t.Fatalf("downloaded diagnostic line has no UTC time field: event=%#v err=%v", downloaded, err)
		}
	}
}

func TestDiagnosticLogExportFilenameChangesWithExportTime(t *testing.T) {
	// 真实事故：导出文件名固定不变，用户删了旧日志重新导出并上传给第三方，
	// 因为文件名一直一样被按名去重，内容其实还是几天前的旧日志。文件名必须
	// 随导出时刻变化，且格式要和前端 web/app.js 的 diagnosticExportFilename() 一致。
	first := diagnosticLogExportFilename(time.Date(2026, 8, 27, 13, 43, 0, 0, time.UTC))
	if first != "lol-loot-diagnostics-0827-1343.jsonl" {
		t.Fatalf("unexpected filename: %q", first)
	}
	second := diagnosticLogExportFilename(time.Date(2026, 8, 28, 9, 5, 0, 0, time.UTC))
	if second == first {
		t.Fatal("filename did not change across export times")
	}
	if second != "lol-loot-diagnostics-0828-0905.jsonl" {
		t.Fatalf("unexpected filename: %q", second)
	}
}

func TestDiagnosticsExposeCurrentLogSizeAndEventCount(t *testing.T) {
	r276IsolateRelaySummary(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	store := trackTestStore(t, &localStore{root: root})
	for _, event := range []string{"first", "second"} {
		if err := store.appendDiagnostic(map[string]any{"event": event}); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{storage: store}
	recorder := httptest.NewRecorder()
	a.handleDiagnostics(recorder, httptest.NewRequest(http.MethodGet, "/api/diagnostics", nil))
	var response diagnosticsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.DiagnosticLogReady || response.DiagnosticLogEvents != 2 || response.DiagnosticLogBytes <= 0 {
		t.Fatalf("diagnostic log stats = ready:%v bytes:%d events:%d", response.DiagnosticLogReady, response.DiagnosticLogBytes, response.DiagnosticLogEvents)
	}
}

func TestDiagnosticLogReaderRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	logs := filepath.Join(root, "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "outside.log")
	if err := os.WriteFile(target, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(logs, "diagnostics.jsonl")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := (trackTestStore(t, &localStore{root: root})).readDiagnosticLog(); err == nil {
		t.Fatal("diagnostic reader accepted a symlink")
	}
}

func TestDiagnosticLogWriterRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	logs := filepath.Join(root, "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "outside.log")
	if err := os.WriteFile(target, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(logs, "diagnostics.jsonl")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := (trackTestStore(t, &localStore{root: root})).appendDiagnostic(map[string]any{"event": "test"}); err == nil {
		t.Fatal("diagnostic writer accepted a symlink")
	}
}
