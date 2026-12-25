package main

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR337PriorTableCoversAllBundledChampions 验证内置先验表完整覆盖 bundledChampionNames() 中的全部正数英雄，
// 且每个英雄的五分路概率均非负且总和约等于 1。
func TestR337PriorTableCoversAllBundledChampions(t *testing.T) {
	bundled := bundledChampionNames()
	if len(bundled) == 0 {
		t.Fatal("bundledChampionNames returned empty map")
	}
	positiveCount := 0
	for id, name := range bundled {
		if id <= 0 {
			continue
		}
		positiveCount++
		dist, ok := championLanePriors[id]
		if !ok {
			t.Fatalf("championLanePriors missing bundled champion id=%d (%s)", id, name)
		}
		sum := 0.0
		for laneIdx, p := range dist {
			if math.IsNaN(p) || math.IsInf(p, 0) || p < 0 || p > 1 {
				t.Fatalf("invalid prior prob for champion id=%d (%s) lane=%s: %v", id, name, canonicalInferenceLanes[laneIdx], p)
			}
			sum += p
		}
		if math.Abs(sum-1.0) > 1e-6 {
			t.Fatalf("prior sum for champion id=%d (%s) = %.6f, want ~1.0", id, name, sum)
		}
	}
	if positiveCount != 173 {
		t.Fatalf("expected 173 bundled positive champions, got %d", positiveCount)
	}
	if len(championLanePriors) != positiveCount {
		t.Fatalf("championLanePriors size=%d does not match bundled count=%d", len(championLanePriors), positiveCount)
	}
}

// TestR337EnemyCompletedPickAndUncompletedHoverGuard 验证敌方已完成 pick action 写入 ChampionID & ChampionLocked=true，
// 而未完成 pick action（Completed=false）绝不标 ChampionLocked=true 也不以悬停英雄污染 ChampionID。
func TestR337EnemyCompletedPickAndUncompletedHoverGuard(t *testing.T) {
	c0, c5, c6, c7, c8 := int64(0), int64(5), int64(6), int64(7), int64(8)
	session := lcuChampSelectSession{
		GameID:            33701,
		QueueID:           420,
		LocalPlayerCellID: &c0,
		MyTeam: []lcuChampSelectPlayer{
			{CellID: &c0, PUUID: "r337-self-puuid", ChampionID: 103, AssignedPosition: "MIDDLE"},
		},
		TheirTeam: []lcuChampSelectPlayer{
			// c5: theirTeam.ChampionID==0，但 actions 中有 completed pick -> 补齐并标已锁
			{CellID: &c5, PUUID: "r337-enemy-5", ChampionID: 0},
			// c6: 未完成预选（theirTeam.ChampionID==0, action.Completed==false）-> 绝不标已锁
			{CellID: &c6, PUUID: "r337-enemy-6", ChampionID: 0},
			// c7: LCU 同步了悬停英雄到 theirTeam，但 action.Completed==false -> 绝不标已锁
			{CellID: &c7, PUUID: "r337-enemy-7", ChampionID: 157},
			// c8: 无 actions 时 theirTeam 自身已有正数 ChampionID -> 保持已锁
			{CellID: &c8, PUUID: "r337-enemy-8", ChampionID: 412},
		},
		Actions: [][]lcuChampSelectAction{
			{
				{ActorCellID: 5, Type: "PICK", ChampionID: 222, Completed: true},
				{ActorCellID: 6, Type: "pick", ChampionID: 236, Completed: false, IsInProgress: true},
				{ActorCellID: 7, Type: "pick", ChampionID: 157, Completed: false, IsInProgress: true},
			},
		},
	}

	merged := mergeChampSelectPlayers(nil, session, 0)
	byCell := map[int64]lcuLivePlayer{}
	for _, row := range merged {
		if row.player.CellID != nil {
			byCell[*row.player.CellID] = row.player
		}
	}
	if p := byCell[5]; p.ChampionID != 222 || !p.ChampionLocked {
		t.Fatalf("cell 5 completed pick: got champ=%d locked=%v, want 222/true", p.ChampionID, p.ChampionLocked)
	}
	if p := byCell[6]; p.ChampionID != 0 || p.ChampionLocked {
		t.Fatalf("cell 6 uncompleted hover must not lock: got champ=%d locked=%v", p.ChampionID, p.ChampionLocked)
	}
	if p := byCell[7]; p.ChampionID != 0 || p.ChampionLocked {
		t.Fatalf("cell 7 uncompleted hover with echoed championId must not lock: got champ=%d locked=%v", p.ChampionID, p.ChampionLocked)
	}
	if p := byCell[8]; p.ChampionID != 412 || !p.ChampionLocked {
		t.Fatalf("cell 8 direct theirTeam championId without action: got champ=%d locked=%v, want 412/true", p.ChampionID, p.ChampionLocked)
	}

	// 验证 champSelectLiteFromSession 与 mergeChampSelectPlayers 语义完全一致。
	lite := champSelectLiteFromSession(session)
	liteByCell := map[int64]champSelectLiteCell{}
	for _, cell := range lite.Cells {
		liteByCell[cell.CellID] = cell
	}
	if cell := liteByCell[5]; cell.ChampionID != 222 || !cell.Locked || cell.InferredPosition != "adc" {
		t.Fatalf("lite cell 5 = %+v, want champ=222 locked=true inferred=adc", cell)
	}
	if cell := liteByCell[6]; cell.ChampionID != 0 || cell.Locked || cell.InferredPosition != "" {
		t.Fatalf("lite cell 6 uncompleted hover = %+v, want unlocked & empty inferred", cell)
	}
	if cell := liteByCell[7]; cell.ChampionID != 0 || cell.Locked || cell.InferredPosition != "" {
		t.Fatalf("lite cell 7 uncompleted hover = %+v, want unlocked & empty inferred", cell)
	}
	if cell := liteByCell[8]; cell.ChampionID != 412 || !cell.Locked || cell.InferredPosition != "support" {
		t.Fatalf("lite cell 8 = %+v, want champ=412 locked=true inferred=support", cell)
	}
}

// TestR337ExtractChampSelectBans 验证 Ban 位按 ActorCellID 正确归属我方/敌方、去重保序，且忽略未完成 Ban。
func TestR337ExtractChampSelectBans(t *testing.T) {
	c0, c1, c5, c6 := int64(0), int64(1), int64(5), int64(6)
	session := lcuChampSelectSession{
		GameID:  33702,
		QueueID: 420,
		MyTeam: []lcuChampSelectPlayer{
			{CellID: &c0}, {CellID: &c1},
		},
		TheirTeam: []lcuChampSelectPlayer{
			{CellID: &c5}, {CellID: &c6},
		},
		Actions: [][]lcuChampSelectAction{
			{
				{ActorCellID: 0, Type: "ban", ChampionID: 157, Completed: true},
				{ActorCellID: 1, Type: "BAN", ChampionID: 238, Completed: true},
				{ActorCellID: 0, Type: "ban", ChampionID: 157, Completed: true},  // 重复 Ban 应去重
				{ActorCellID: 1, Type: "ban", ChampionID: 777, Completed: false}, // 未完成 Ban 应忽略
				{ActorCellID: 5, Type: "ban", ChampionID: 122, Completed: true},
				{ActorCellID: 6, Type: "ban", ChampionID: 266, Completed: true},
				{ActorCellID: 6, Type: "ban", ChampionID: 0, Completed: true},    // 0 ID 忽略
				{ActorCellID: 5, Type: "ban", ChampionID: 103, Completed: false}, // 敌方未完成 Ban 忽略
				{ActorCellID: 5, Type: "pick", ChampionID: 222, Completed: true}, // pick 不进 ban
			},
		},
	}
	myBans, theirBans := extractChampSelectBans(session)
	if !reflect.DeepEqual(myBans, []int64{157, 238}) {
		t.Fatalf("myTeamBans = %v, want [157 238]", myBans)
	}
	if !reflect.DeepEqual(theirBans, []int64{122, 266}) {
		t.Fatalf("theirTeamBans = %v, want [122 266]", theirBans)
	}
	lite := champSelectLiteFromSession(session)
	if !reflect.DeepEqual(lite.MyTeamBans, []int64{157, 238}) || !reflect.DeepEqual(lite.TheirTeamBans, []int64{122, 266}) {
		t.Fatalf("lite bans = my:%v their:%v", lite.MyTeamBans, lite.TheirTeamBans)
	}
}

// TestR337GameplayRosterMatchupPhases 验证对位阶段白名单已放开 ChampSelect 与 GameStart。
func TestR337GameplayRosterMatchupPhases(t *testing.T) {
	for _, want := range []string{"ChampSelect", "GameStart", "InProgress", "Reconnect"} {
		if !slices.Contains(gameplayRosterMatchupPhases, want) {
			t.Fatalf("gameplayRosterMatchupPhases = %v, missing %q", gameplayRosterMatchupPhases, want)
		}
	}
}

// TestR337FlexDisambiguationLucianAndJinx 验证单锁摇摆卢锡安暂不输出，加入金克丝后立即消歧出金克丝=adc、卢锡安=mid。
func TestR337FlexDisambiguationLucianAndJinx(t *testing.T) {
	// 阶段 1：仅敌方单锁卢锡安（mid 0.35 / adc 0.60，0.60/0.35 < 1.8）-> 暂不输出 InferredPosition。
	players := []gameplayLivePlayer{
		{gameplayPlayer: gameplayPlayer{IsCurrent: true}, TeamID: 100, IsAlly: true, ChampionID: 103, ChampionLocked: true},
		{TeamID: 200, ChampionID: 236, ChampionLocked: true}, // 卢锡安
	}
	inferEnemyLanePositions("ChampSelect", players, nil)
	if players[0].InferredPosition != "" {
		t.Fatalf("ally must never get inferredPosition, got %q", players[0].InferredPosition)
	}
	if players[1].InferredPosition != "" {
		t.Fatalf("single-locked flex Lucian should stay empty, got %q", players[1].InferredPosition)
	}

	// 阶段 2：敌方再锁定金克丝（adc 0.99）-> 联合消歧立即输出金克丝=adc、卢锡安=mid。
	players = append(players, gameplayLivePlayer{TeamID: 200, ChampionID: 222, ChampionLocked: true})
	inferEnemyLanePositions("ChampSelect", players, nil)
	if players[1].InferredPosition != "mid" {
		t.Fatalf("Lucian inferredPosition = %q, want mid", players[1].InferredPosition)
	}
	if players[2].InferredPosition != "adc" {
		t.Fatalf("Jinx inferredPosition = %q, want adc", players[2].InferredPosition)
	}
}

// TestR337SameLaneConflictDoubleTopSuppressed 验证双上单（诺手+剑魔）不足 5 人时因同路冲突不误输出。
func TestR337SameLaneConflictDoubleTopSuppressed(t *testing.T) {
	players := []gameplayLivePlayer{
		{gameplayPlayer: gameplayPlayer{IsCurrent: true}, TeamID: 100, IsAlly: true, ChampionID: 103, ChampionLocked: true},
		{TeamID: 200, ChampionID: 122, ChampionLocked: true}, // 诺手
		{TeamID: 200, ChampionID: 266, ChampionLocked: true}, // 剑魔
	}
	inferEnemyLanePositions("ChampSelect", players, nil)
	if players[1].InferredPosition != "" || players[2].InferredPosition != "" {
		t.Fatalf("conflicting double top (<5 locked) should not emit inferred lanes: darius=%q aatrox=%q", players[1].InferredPosition, players[2].InferredPosition)
	}
}

// TestR337SmitePinningOnlyAfterChampSelect 验证 GameStart/InProgress/Reconnect 阶段惩戒强制固定打野，
// 但 ChampSelect 阶段不依赖惩戒强行定死。
func TestR337SmitePinningOnlyAfterChampSelect(t *testing.T) {
	// 用纯 ADC 金克丝携带惩戒，验证惩戒固定优先级高于先验概率。
	makePlayers := func(spell1, spell2 int64) []gameplayLivePlayer {
		return []gameplayLivePlayer{
			{gameplayPlayer: gameplayPlayer{IsCurrent: true}, TeamID: 100, IsAlly: true, ChampionID: 103, ChampionLocked: true},
			{TeamID: 200, ChampionID: 222, ChampionLocked: true, Spell1ID: spell1, Spell2ID: spell2},
		}
	}

	// ChampSelect 不启用惩戒固定：金克丝仍按先验判为 adc。
	csPlayers := makePlayers(11, 4)
	inferEnemyLanePositions("ChampSelect", csPlayers, nil)
	if csPlayers[1].InferredPosition != "adc" {
		t.Fatalf("ChampSelect should not force smite pinning: got %q, want adc", csPlayers[1].InferredPosition)
	}

	// GameStart / InProgress / Reconnect 无论 Spell1ID 还是 Spell2ID 为 11 均强制固定 jungle。
	for _, phase := range []string{"GameStart", "InProgress", "Reconnect"} {
		for _, spells := range [][2]int64{{11, 4}, {4, 11}} {
			players := makePlayers(spells[0], spells[1])
			inferEnemyLanePositions(phase, players, nil)
			if players[1].InferredPosition != "jungle" {
				t.Fatalf("phase=%s spells=%v: got %q, want jungle", phase, spells, players[1].InferredPosition)
			}
		}
	}
}

// TestR337UnlockedEnemyExcludedFromInference 验证敌方未锁定英雄不参与推断也不输出 InferredPosition。
func TestR337UnlockedEnemyExcludedFromInference(t *testing.T) {
	// 卢锡安已锁 + 金克丝未锁：金克丝不得参与消歧，因此卢锡安保持空，金克丝也为空。
	players := []gameplayLivePlayer{
		{gameplayPlayer: gameplayPlayer{IsCurrent: true}, TeamID: 100, IsAlly: true, ChampionID: 103, ChampionLocked: true},
		{TeamID: 200, ChampionID: 236, ChampionLocked: true},
		{TeamID: 200, ChampionID: 222, ChampionLocked: false},
	}
	inferEnemyLanePositions("ChampSelect", players, nil)
	if players[1].InferredPosition != "" || players[2].InferredPosition != "" {
		t.Fatalf("unlocked enemy participated in inference: lucian=%q jinx=%q", players[1].InferredPosition, players[2].InferredPosition)
	}
}

// TestR337FullFiveEnemiesAndExplicitPositionConflict 验证敌方锁满 5 人直接输出最优无冲突分路，
// 且已有明确 Position 的敌方槽位参与冲突消除但不覆盖其 Position 或写入 InferredPosition。
func TestR337FullFiveEnemiesAndExplicitPositionConflict(t *testing.T) {
	players := []gameplayLivePlayer{
		{gameplayPlayer: gameplayPlayer{IsCurrent: true}, TeamID: 200, IsAlly: true, ChampionID: 103, ChampionLocked: true},
		// 敌方位于蓝色方 TeamID=100（测试本人在红方场景）
		{TeamID: 100, ChampionID: 122, ChampionLocked: true, Position: "top"}, // 明确分路 top
		{TeamID: 100, ChampionID: 64, ChampionLocked: true},                   // 盲僧 -> jungle
		{TeamID: 100, ChampionID: 236, ChampionLocked: true},                  // 卢锡安 -> mid
		{TeamID: 100, ChampionID: 222, ChampionLocked: true},                  // 金克丝 -> adc
		{TeamID: 100, ChampionID: 412, ChampionLocked: true},                  // 锤石 -> support
	}
	inferEnemyLanePositions("GameStart", players, nil)
	if players[1].Position != "top" || players[1].InferredPosition != "" {
		t.Fatalf("explicit position slot must stay unchanged: pos=%q inferred=%q", players[1].Position, players[1].InferredPosition)
	}
	want := []string{"", "", "jungle", "mid", "adc", "support"}
	for i := 2; i <= 5; i++ {
		if players[i].InferredPosition != want[i] {
			t.Fatalf("player[%d] champ=%d inferred=%q, want %q", i, players[i].ChampionID, players[i].InferredPosition, want[i])
		}
	}
}

// TestR337CachedOPGGLaneSharesTakePriorityWithZeroNetwork 验证进程内 OP.GG 内存缓存优先于内置先验表，
// 且读取过程严格零网络请求。
func TestR337CachedOPGGLaneSharesTakePriorityWithZeroNetwork(t *testing.T) {
	var netCalls atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			netCalls.Add(1)
			t.Errorf("unexpected network call during lane inference: %s", r.URL.String())
			return nil, io.EOF
		}),
	}
	cache := newChampionDataCache(nil)
	// 注入一条内存中的 OP.GG 详情缓存：把安妮（ID=1，内置先验中单 0.72）覆盖为上单 0.90。
	now := time.Now()
	payload := `{"data":{"summary":{"id":1,"average_stats":{"play":1000},"positions":[{"name":"TOP","stats":{"role_rate":0.90,"play":900}},{"name":"MID","stats":{"role_rate":0.10,"play":100}}]}}}`
	key := opggDetailCacheKey("ranked", "KR", 1, "MID", "emerald_plus", "16.19")
	cache.mu.Lock()
	cache.storeMemoryLocked(key, championCacheEnvelope{
		Schema:     championCacheSchema,
		Key:        key,
		FetchedAt:  now,
		ExpiresAt:  now.Add(time.Hour),
		StaleUntil: now.Add(24 * time.Hour),
		Data:       []byte(payload),
	})
	cache.mu.Unlock()

	provider := &championProvider{client: client, cache: cache}
	a := &app{champions: provider}
	players := []gameplayLivePlayer{
		{gameplayPlayer: gameplayPlayer{IsCurrent: true}, TeamID: 100, IsAlly: true, ChampionID: 103, ChampionLocked: true},
		{TeamID: 200, ChampionID: 1, ChampionLocked: true}, // 安妮
	}
	inferEnemyLanePositions("ChampSelect", players, a.cachedChampionLaneSharesLookup())
	if players[1].InferredPosition != "top" {
		t.Fatalf("expected OP.GG memory cache to override prior (top), got %q", players[1].InferredPosition)
	}
	if netCalls.Load() != 0 {
		t.Fatalf("expected 0 network calls, got %d", netCalls.Load())
	}
}

// TestR337SkipNonSummonersRiftAndOversizedRosters 验证大乱斗（MapID==12）、斗魂（MapID==30）及敌方 >5 人异常阵容不乱推断。
func TestR337SkipNonSummonersRiftAndOversizedRosters(t *testing.T) {
	if shouldInferEnemyLanes("ChampSelect", 12, 450, "ARAM") {
		t.Fatal("MapID=12 ARAM must skip inference")
	}
	if shouldInferEnemyLanes("ChampSelect", 12, 2400, "KIWI") {
		t.Fatal("MapID=12 KIWI mayhem must skip inference")
	}
	if shouldInferEnemyLanes("InProgress", 30, 1700, "CHERRY") {
		t.Fatal("MapID=30 Arena must skip inference")
	}
	if !shouldInferEnemyLanes("ChampSelect", 11, 420, "CLASSIC") {
		t.Fatal("MapID=11 ranked must enable inference")
	}
	if !shouldInferEnemyLanes("ChampSelect", 0, 0, "") {
		t.Fatal("fixture without mapID/queueID should allow inference")
	}

	// 敌方 6 人异常阵容直接跳过。
	oversized := make([]gameplayLivePlayer, 0, 7)
	oversized = append(oversized, gameplayLivePlayer{gameplayPlayer: gameplayPlayer{IsCurrent: true}, TeamID: 100, IsAlly: true, ChampionID: 103, ChampionLocked: true})
	for _, cid := range []int64{122, 64, 103, 222, 412, 86} {
		oversized = append(oversized, gameplayLivePlayer{TeamID: 200, ChampionID: cid, ChampionLocked: true})
	}
	inferEnemyLanePositions("ChampSelect", oversized, nil)
	for i := 1; i < len(oversized); i++ {
		if oversized[i].InferredPosition != "" {
			t.Fatalf("oversized roster player[%d] unexpectedly got inferred=%q", i, oversized[i].InferredPosition)
		}
	}

	// 大乱斗选人会话（BenchEnabled=true）通过 champSelectLiteFromSession 也不推断。
	c5 := int64(5)
	aramLite := champSelectLiteFromSession(lcuChampSelectSession{
		GameID:       33709,
		QueueID:      450,
		BenchEnabled: true,
		TheirTeam:    []lcuChampSelectPlayer{{CellID: &c5, ChampionID: 222}},
	})
	if len(aramLite.Cells) != 1 || aramLite.Cells[0].InferredPosition != "" {
		t.Fatalf("ARAM lite must not infer enemy lane: %+v", aramLite.Cells)
	}
}

// TestR337ChampSelectLiteMergeAndLiveEndToEnd 验证 champSelectLiteFromSession、signature、mergeChampSelectLite
// 与 /api/gameplay/live（含 progress 与最终 response）端到端一致传递敌方锁定、InferredPosition 与 Ban 位。
func TestR337ChampSelectLiteMergeAndLiveEndToEnd(t *testing.T) {
	c0, c5, c6, c7 := int64(0), int64(5), int64(6), int64(7)
	session := lcuChampSelectSession{
		GameID:            33710,
		QueueID:           420,
		LocalPlayerCellID: &c0,
		MyTeam: []lcuChampSelectPlayer{
			{CellID: &c0, PUUID: "r337-e2e-self-0001", GameName: "Self", TagLine: "CN1", ChampionID: 103, AssignedPosition: "MIDDLE"},
		},
		TheirTeam: []lcuChampSelectPlayer{
			{CellID: &c5, PUUID: "r337-e2e-foe-0005", ChampionID: 0},
			{CellID: &c6, PUUID: "r337-e2e-foe-0006", ChampionID: 0},
			{CellID: &c7, PUUID: "r337-e2e-foe-0007", ChampionID: 0},
		},
		Actions: [][]lcuChampSelectAction{
			{
				{ActorCellID: 0, Type: "ban", ChampionID: 157, Completed: true},
				{ActorCellID: 5, Type: "ban", ChampionID: 238, Completed: true},
				{ActorCellID: 6, Type: "ban", ChampionID: 777, Completed: false},
			},
			{
				{ActorCellID: 5, Type: "pick", ChampionID: 236, Completed: true},  // 卢锡安已锁
				{ActorCellID: 6, Type: "pick", ChampionID: 222, Completed: true},  // 金克丝已锁
				{ActorCellID: 7, Type: "pick", ChampionID: 122, Completed: false}, // 诺手仅预选未锁
			},
		},
	}

	// 1. 验证 mergeChampSelectLite 同步传递 bans / locked / inferredPosition 且签名响应变更。
	baseResp := gameplayLiveResponse{
		Phase:   "ChampSelect",
		GameID:  33710,
		QueueID: 420,
		MapID:   11,
		Players: []gameplayLivePlayer{
			{CellID: &c0, gameplayPlayer: gameplayPlayer{IsCurrent: true}, TeamID: 100, IsAlly: true, ChampionID: 103, ChampionLocked: true, Position: "middle"},
			{CellID: &c5, TeamID: 200},
			{CellID: &c6, TeamID: 200},
			{CellID: &c7, TeamID: 200},
		},
	}
	lite := champSelectLiteFromSession(session)
	if champSelectResponseSignature(baseResp) == lite.signature() {
		t.Fatal("signature must differ before merging bans and enemy completed picks")
	}
	merged := mergeChampSelectLite(baseResp, lite)
	if !reflect.DeepEqual(merged.MyTeamBans, []int64{157}) || !reflect.DeepEqual(merged.TheirTeamBans, []int64{238}) {
		t.Fatalf("merged bans = my:%v their:%v", merged.MyTeamBans, merged.TheirTeamBans)
	}
	if merged.Players[1].ChampionID != 236 || !merged.Players[1].ChampionLocked || merged.Players[1].InferredPosition != "mid" {
		t.Fatalf("merged player 1 (Lucian) = %+v", merged.Players[1])
	}
	if merged.Players[2].ChampionID != 222 || !merged.Players[2].ChampionLocked || merged.Players[2].InferredPosition != "adc" {
		t.Fatalf("merged player 2 (Jinx) = %+v", merged.Players[2])
	}
	if merged.Players[3].ChampionID != 0 || merged.Players[3].ChampionLocked || merged.Players[3].InferredPosition != "" {
		t.Fatalf("merged player 3 (hover Darius) = %+v", merged.Players[3])
	}

	// 2. 验证 loadGameplayLive（progress 与最终 response）端到端一致。
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lol-gameflow/v1/session":
			http.NotFound(w, r)
		case r.URL.Path == "/lol-champ-select/v1/session":
			_ = json.NewEncoder(w).Encode(session)
		case r.URL.Path == "/lol-champ-select/v1/current-champion":
			_, _ = io.WriteString(w, `103`)
		case r.URL.Path == "/lol-lobby/v2/lobby":
			_, _ = io.WriteString(w, `{"gameConfig":{"queueId":420,"mapId":11,"gameMode":"CLASSIC"}}`)
		case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
			puuid := strings.TrimPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/")
			_ = json.NewEncoder(w).Encode(Summoner{PUUID: puuid, GameName: "Player", TagLine: "CN1"})
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/"):
			_, _ = io.WriteString(w, `{"queues":[]}`)
		case strings.HasPrefix(r.URL.Path, "/lol-match-history/"):
			_, _ = io.WriteString(w, `{"games":{"gameCount":0,"games":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
	subscriber := make(chan string, 8)
	a := &app{eventSubscribers: map[chan string]struct{}{subscriber: {}}}
	var progressMu sync.Mutex
	var firstProgress *gameplayLiveResponse
	ctx := context.WithValue(context.Background(), liveProgressListenerKey{}, func(p gameplayLiveResponse) {
		progressMu.Lock()
		defer progressMu.Unlock()
		if firstProgress == nil {
			copied := p
			copied.Players = append([]gameplayLivePlayer(nil), p.Players...)
			firstProgress = &copied
		}
	})
	resp := a.cachedGameplayLive(ctx, client, Summoner{PUUID: "r337-e2e-self-0001", GameName: "Self", TagLine: "CN1"}, "ChampSelect")

	checkSnapshot := func(label string, snap gameplayLiveResponse) {
		t.Helper()
		if !reflect.DeepEqual(snap.MyTeamBans, []int64{157}) || !reflect.DeepEqual(snap.TheirTeamBans, []int64{238}) {
			t.Fatalf("%s bans = my:%v their:%v", label, snap.MyTeamBans, snap.TheirTeamBans)
		}
		byCell := map[int64]gameplayLivePlayer{}
		for _, p := range snap.Players {
			if p.CellID != nil {
				byCell[*p.CellID] = p
			}
		}
		if p := byCell[5]; p.ChampionID != 236 || !p.ChampionLocked || p.InferredPosition != "mid" {
			t.Fatalf("%s cell 5 (Lucian) = %+v", label, p)
		}
		if p := byCell[6]; p.ChampionID != 222 || !p.ChampionLocked || p.InferredPosition != "adc" {
			t.Fatalf("%s cell 6 (Jinx) = %+v", label, p)
		}
		if p := byCell[7]; p.ChampionID != 0 || p.ChampionLocked || p.InferredPosition != "" {
			t.Fatalf("%s cell 7 (hover) = %+v", label, p)
		}
	}
	progressMu.Lock()
	capturedProgress := firstProgress
	progressMu.Unlock()
	if capturedProgress == nil {
		t.Fatal("expected initial progress event in cachedGameplayLive")
	}
	checkSnapshot("progress", *capturedProgress)
	checkSnapshot("final", resp)

	// 3. 验证 publishChampSelectLite SSE 也推送完全一致的 bans / locked / inferredPosition。
	if !a.publishChampSelectLite(context.Background(), client, time.Now()) {
		t.Fatal("expected publishChampSelectLite to broadcast")
	}
	var sseLite champSelectLite
	if err := json.Unmarshal([]byte(<-subscriber), &sseLite); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sseLite.MyTeamBans, []int64{157}) || !reflect.DeepEqual(sseLite.TheirTeamBans, []int64{238}) {
		t.Fatalf("SSE lite bans = my:%v their:%v", sseLite.MyTeamBans, sseLite.TheirTeamBans)
	}
	sseByCell := map[int64]champSelectLiteCell{}
	for _, c := range sseLite.Cells {
		sseByCell[c.CellID] = c
	}
	if sseByCell[5].InferredPosition != "mid" || sseByCell[6].InferredPosition != "adc" || sseByCell[7].Locked || sseByCell[7].InferredPosition != "" {
		t.Fatalf("unexpected SSE lite cells: %+v", sseLite.Cells)
	}
}

// TestR337GameStartLiveSmiteInference 验证 GameStart 阶段 /api/gameplay/live（含 progress 与最终 response）
// 对敌方带惩戒且无明确分路的英雄固定输出 jungle，同时联合推断其余分路。
func TestR337GameStartLiveSmiteInference(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/lol-gameflow/v1/session":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"phase": "GameStart",
				"gameData": map[string]any{
					"gameId": 33711,
					"queue":  map[string]any{"id": 420, "mapId": 11, "gameMode": "CLASSIC"},
					"teamOne": []map[string]any{
						{"puuid": "r337-gs-self-0001", "championId": 103, "selectedPosition": "MIDDLE", "spell1Id": 4, "spell2Id": 14},
					},
					"teamTwo": []map[string]any{
						// 敌方金克丝带惩戒，GameStart 必须强制固定 jungle
						{"puuid": "r337-gs-foe-0001", "championId": 222, "spell1Id": 11, "spell2Id": 4},
						// 敌方锤石无明确分路 -> support
						{"puuid": "r337-gs-foe-0002", "championId": 412, "spell1Id": 4, "spell2Id": 14},
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/"):
			puuid := strings.TrimPrefix(r.URL.Path, "/lol-summoner/v2/summoners/puuid/")
			_ = json.NewEncoder(w).Encode(Summoner{PUUID: puuid, GameName: "Player", TagLine: "CN1"})
		case strings.HasPrefix(r.URL.Path, "/lol-ranked/"):
			_, _ = io.WriteString(w, `{"queues":[]}`)
		case strings.HasPrefix(r.URL.Path, "/lol-match-history/"):
			_, _ = io.WriteString(w, `{"games":{"gameCount":0,"games":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &LCUClient{baseURL: server.URL, token: "fixture", http: server.Client()}
	a := &app{}
	var progressMu sync.Mutex
	var firstProgress *gameplayLiveResponse
	ctx := context.WithValue(context.Background(), liveProgressPublisherKey{}, func(p gameplayLiveResponse) {
		progressMu.Lock()
		defer progressMu.Unlock()
		if firstProgress == nil {
			copied := p
			copied.Players = append([]gameplayLivePlayer(nil), p.Players...)
			firstProgress = &copied
		}
	})
	resp := a.loadGameplayLive(ctx, client, Summoner{PUUID: "r337-gs-self-0001", GameName: "Self", TagLine: "CN1"}, "GameStart")
	check := func(label string, snap gameplayLiveResponse) {
		t.Helper()
		if len(snap.Players) != 3 {
			t.Fatalf("%s players = %d, want 3", label, len(snap.Players))
		}
		if snap.Players[0].InferredPosition != "" {
			t.Fatalf("%s ally inferred = %q, want empty", label, snap.Players[0].InferredPosition)
		}
		if snap.Players[1].InferredPosition != "jungle" {
			t.Fatalf("%s smite enemy inferred = %q, want jungle", label, snap.Players[1].InferredPosition)
		}
		if snap.Players[2].InferredPosition != "support" {
			t.Fatalf("%s thresh enemy inferred = %q, want support", label, snap.Players[2].InferredPosition)
		}
	}
	progressMu.Lock()
	capturedProgress := firstProgress
	progressMu.Unlock()
	if capturedProgress == nil {
		t.Fatal("expected initial progress event in GameStart loadGameplayLive")
	}
	check("progress", *capturedProgress)
	check("final", resp)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
