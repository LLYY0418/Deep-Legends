package main

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func r325ChampionWinRates(t *testing.T) map[int]float64 {
	t.Helper()
	var raw struct {
		Rows []aramkitStat `json:"rows"`
	}
	r325Fixture(t, "champion-rankings", &raw)
	winRates := make(map[int]float64, len(raw.Rows))
	for _, row := range raw.Rows {
		if row.ID > 0 && row.WinRate > 0 && row.WinRate < 1 {
			winRates[row.ID] = row.WinRate
		}
	}
	if len(winRates) < 100 {
		t.Fatalf("expected full champion rankings fixture, got %d", len(winRates))
	}
	return winRates
}

func TestR325MayhemTeamStrengthMonotonicityPercentileDuoAndRepeatability(t *testing.T) {
	winRates := r325ChampionWinRates(t)
	duos, err := parseARAMKitFunStatsDuos(r325Fixture(t, "fun-stats", nil))
	if err != nil {
		t.Fatal(err)
	}

	// 1. 固定种子构建分布（至少 20000 次）并验证可重复性。
	dist1 := buildMayhemTeamDistribution("26.23", winRates, 0)
	dist2 := buildMayhemTeamDistribution("26.23", winRates, 20000)
	if len(dist1.Scores) < 20000 || len(dist1.Scores) != len(dist2.Scores) {
		t.Fatalf("unexpected dist lengths: %d vs %d", len(dist1.Scores), len(dist2.Scores))
	}
	for i := 0; i < len(dist1.Scores); i += 137 {
		if dist1.Scores[i] != dist2.Scores[i] {
			t.Fatalf("distribution not deterministic at %d: %f vs %f", i, dist1.Scores[i], dist2.Scores[i])
		}
	}

	// 2. Score 单调性与 Percentile 0..100 范围验证。
	// 选出低/中/高胜率代表英雄。
	syntheticWR := map[int]float64{}
	for id, wr := range winRates {
		syntheticWR[id] = wr
	}
	syntheticWR[9001] = 0.44
	syntheticWR[9002] = 0.45
	syntheticWR[9003] = 0.46
	syntheticWR[9004] = 0.47
	syntheticWR[9005] = 0.48
	syntheticWR[9006] = 0.57
	syntheticWR[9007] = 0.58
	syntheticWR[9008] = 0.59

	weakTeam := []int{9001, 9002, 9003, 9004, 9005}
	strongerTeam := []int{9001, 9002, 9003, 9004, 9006} // 把 0.48 换成 0.57
	strongTeam := []int{9006, 9007, 9008, 157, 201}

	weak := computeMayhemTeamStrength(weakTeam, syntheticWR, nil, dist1)
	stronger := computeMayhemTeamStrength(strongerTeam, syntheticWR, nil, dist1)
	strong := computeMayhemTeamStrength(strongTeam, syntheticWR, nil, dist1)
	if weak == nil || stronger == nil || strong == nil {
		t.Fatalf("expected non-nil team strengths for complete 5-member teams: weak=%v stronger=%v strong=%v", weak, stronger, strong)
	}

	if !(weak.Score < stronger.Score && stronger.Score < strong.Score) {
		t.Fatalf("Score not monotonic: weak=%f stronger=%f strong=%f", weak.Score, stronger.Score, strong.Score)
	}
	for name, s := range map[string]*MayhemTeamStrength{"weak": weak, "stronger": stronger, "strong": strong} {
		if s.Percentile < 0 || s.Percentile > 100 {
			t.Fatalf("%s percentile out of [0,100]: %f", name, s.Percentile)
		}
	}
	if !(weak.Percentile < stronger.Percentile && stronger.Percentile < strong.Percentile) {
		t.Fatalf("Percentile not monotonic: weak=%f stronger=%f strong=%f", weak.Percentile, stronger.Percentile, strong.Percentile)
	}

	// 3. 同一输入多次计算完全可重复。
	repeat := computeMayhemTeamStrength(strongTeam, syntheticWR, duos, dist2)
	repeat2 := computeMayhemTeamStrength(strongTeam, syntheticWR, duos, dist1)
	if repeat == nil || repeat2 == nil {
		t.Fatalf("expected non-nil repeatable team strength: %v vs %v", repeat, repeat2)
	}
	if repeat.Score != repeat2.Score || repeat.Percentile != repeat2.Percentile || repeat.Tier != repeat2.Tier || repeat.Label != repeat2.Label {
		t.Fatalf("non-deterministic result: %+v vs %+v", repeat, repeat2)
	}

	// 4. 协同加分与最大 Duo 返回（同时命中两对时叠加两对分，Duo 取 Delta 更大者）。
	// fun-stats 中 (117, 804) delta=0.0379，(117, 221) delta=0.0349，(201, 804) delta=0.043。
	teamNoDuo := []int{804, 117, 221, 145, 86}
	baseRes := computeMayhemTeamStrength(teamNoDuo, winRates, nil, dist1)
	withDuoRes := computeMayhemTeamStrength(teamNoDuo, winRates, duos, dist1)
	if baseRes == nil || withDuoRes == nil {
		t.Fatalf("expected non-nil duo team strengths: base=%v withDuo=%v", baseRes, withDuoRes)
	}
	if withDuoRes.Score <= baseRes.Score {
		t.Fatalf("duo synergy did not increase score: base=%f withDuo=%f", baseRes.Score, withDuoRes.Score)
	}
	if withDuoRes.Duo == nil {
		t.Fatal("expected matched Duo to be populated")
	}
	if withDuoRes.Duo.ChampionA != 117 || withDuoRes.Duo.ChampionB != 804 || math.Abs(withDuoRes.Duo.Delta-0.0379) > 1e-9 {
		t.Fatalf("expected largest matched duo (117, 804, 0.0379), got %+v", withDuoRes.Duo)
	}
	// 验证叠加的是两对增量之和，且与输入顺序无关。
	expectedDelta := mayhemDuoLogitDelta(0.0379) + mayhemDuoLogitDelta(0.0349)
	if math.Abs((withDuoRes.Score-baseRes.Score)-expectedDelta) > 1e-9 {
		t.Fatalf("score delta=%f want %f", withDuoRes.Score-baseRes.Score, expectedDelta)
	}

	// 5. JSON 输出检查：不输出任何预估胜率字段，未命中协同省略 duo。
	noDuoJSON, err := json.Marshal(baseRes)
	if err != nil {
		t.Fatal(err)
	}
	lowerJSON := strings.ToLower(string(noDuoJSON))
	if strings.Contains(lowerJSON, "winrate") || strings.Contains(lowerJSON, "win_rate") {
		t.Fatalf("MayhemTeamStrength must not output any predicted win rate: %s", string(noDuoJSON))
	}
	if strings.Contains(string(noDuoJSON), `"duo"`) {
		t.Fatalf("expected duo to be omitted when nil: %s", string(noDuoJSON))
	}
}

func TestR325MayhemTeamTierLabelAndPatchCache(t *testing.T) {
	cases := []struct {
		pct   float64
		tier  string
		label string
	}{
		{95.0, "OP", "很强"},
		{92.0, "OP", "很强"},
		{85.0, "S", "很强"},
		{80.0, "S", "很强"},
		{65.0, "A", "较强"},
		{50.0, "B", "中等"},
		{25.0, "C", "较弱"},
		{10.0, "D", "很弱"},
	}
	for _, tc := range cases {
		tier, label := mayhemTeamTierAndLabel(tc.pct)
		if tier != tc.tier || label != tc.label {
			t.Fatalf("pct=%.1f got (%q,%q) want (%q,%q)", tc.pct, tier, label, tc.tier, tc.label)
		}
	}

	// 验证按 patch 缓存分布不会重复计算，切换 patch 时重新构建。
	p := newChampionProvider()
	winRates := r325ChampionWinRates(t)
	d1 := p.cachedMayhemTeamDistribution("26.23", winRates)
	d2 := p.cachedMayhemTeamDistribution("26.23", winRates)
	if d1 != d2 {
		t.Fatal("same patch should hit cached distribution pointer without recomputing")
	}
	d3 := p.cachedMayhemTeamDistribution("26.24", winRates)
	if d3 == d1 || d3.Patch != "26.24" {
		t.Fatal("new patch should build and cache a separate distribution")
	}
}

func TestR325MayhemTeamStrengthDegradesOnMissingOrUnknownMembers(t *testing.T) {
	winRates := r325ChampionWinRates(t)
	dist := buildMayhemTeamDistribution("26.23", winRates, mayhemTeamDistMinSamples)

	// 缺席（不足 5 人、含 0、重复去重后不足 5 人）与无排行数据成员，严禁按 50% 推断，均返回 nil。
	degradedCases := []struct {
		name string
		ids  []int
	}{
		{"空阵容", nil},
		{"单人缺席", []int{145}},
		{"4人缺席1人", []int{145, 86, 22, 117}},
		{"5槽含0缺席", []int{145, 86, 22, 117, 0}},
		{"重复成员去重后不足5人", []int{145, 145, 86, 22, 117}},
		{"5人中任一成员无排行数据", []int{145, 86, 22, 117, 99999}},
	}
	for _, tc := range degradedCases {
		if got := computeMayhemTeamStrength(tc.ids, winRates, nil, dist); got != nil {
			t.Fatalf("%s: expected nil degraded team strength, got %+v", tc.name, got)
		}
	}

	// 异常胜率（NaN/<=0/>=1）同样视为无有效排行数据，降级返回 nil。
	badWR := map[int]float64{
		145: 0.50,
		86:  0.51,
		22:  0.49,
		117: 0.52,
		51:  math.NaN(),
	}
	if got := computeMayhemTeamStrength([]int{145, 86, 22, 117, 51}, badWR, nil, dist); got != nil {
		t.Fatalf("NaN win rate member must degrade to nil, got %+v", got)
	}

	// 验证 computeMayhemTeamStrengthFromARAMKit 与纯函数降级口径一致。
	p := newR325ChampSelectInsightProvider(t, nil)
	if got, err := p.computeMayhemTeamStrengthFromARAMKit(context.Background(), []int{145, 86, 22, 117}); err != nil || got != nil {
		t.Fatalf("incomplete team via ARAMKit: got=%+v err=%v want nil,nil", got, err)
	}
	if got, err := p.computeMayhemTeamStrengthFromARAMKit(context.Background(), []int{145, 86, 22, 117, 99999}); err != nil || got != nil {
		t.Fatalf("unknown member via ARAMKit: got=%+v err=%v want nil,nil", got, err)
	}
	if got, err := p.computeMayhemTeamStrengthFromARAMKit(context.Background(), []int{145, 86, 22, 117, 51}); err != nil || got == nil {
		t.Fatalf("complete 5-member team via ARAMKit: got=%+v err=%v want non-nil,nil", got, err)
	}
}
