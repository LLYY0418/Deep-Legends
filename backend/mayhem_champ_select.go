package main

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

const (
	// mayhemChampSelectMaxChampionID 与 handleMayhemStyles 保持一致的英雄 ID 校验上限。
	mayhemChampSelectMaxChampionID = 100000
	// mayhemChampSelectMaxTeamSize 本方已确定英雄上限（含 self）。
	mayhemChampSelectMaxTeamSize = 5
	// mayhemChampSelectMaxBenchSize 备选席英雄数量上限。
	mayhemChampSelectMaxBenchSize = 10
)

// MayhemChampSelectChampion 表示选人阶段单个英雄的海斗排行数据。
// Rank 为 ARAMKit 全英雄排行名次（1 为最好，0 表示无排名数据）。
type MayhemChampSelectChampion struct {
	Tier    string  `json:"tier"`
	WinRate float64 `json:"winRate"`
	Games   int     `json:"games"`
	Rank    int     `json:"rank"`
}

// MayhemChampSelectSwap 表示用备选席英雄替换 self 后的团队强度评估。
type MayhemChampSelectSwap struct {
	ChampionID int                `json:"championId"`
	Team       MayhemTeamStrength `json:"team"`
}

// MayhemChampSelectInsight 是 GET /api/mayhem/champ-select-insight 的响应结构（不输出预估胜率）。
// Team 在 self 无效（≤0 或不在阵容中）、我方 5 人任一缺席或任一成员无排行数据时明确为 nil（JSON 输出 null）。
//
// RankTotal 为参与排名的英雄总数（排名分母，如「第 3 / 58」），无排名数据时为 0。
// 仅候选请求（team 为空、self 未选定）合法：champions 照常返回，team 为 null、swaps 为空。
type MayhemChampSelectInsight struct {
	Patch     string                               `json:"patch"`
	Champions map[string]MayhemChampSelectChampion `json:"champions"`
	Team      *MayhemTeamStrength                  `json:"team"`
	Swaps     []MayhemChampSelectSwap              `json:"swaps"`
	RankTotal int                                  `json:"rankTotal"`
}

// parseMayhemChampIDList 解析逗号分隔的正整数英雄 ID 列表并校验数量范围 [minCount, maxCount]。
func parseMayhemChampIDList(raw string, minCount, maxCount int) ([]int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if minCount > 0 {
			return nil, fmt.Errorf("expected at least %d champion ids", minCount)
		}
		return []int{}, nil
	}
	parts := strings.Split(trimmed, ",")
	if len(parts) < minCount || len(parts) > maxCount {
		return nil, fmt.Errorf("champion id count %d out of range [%d,%d]", len(parts), minCount, maxCount)
	}
	ids := make([]int, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" {
			return nil, fmt.Errorf("empty champion id token")
		}
		id, err := strconv.Atoi(token)
		if err != nil || id <= 0 || id > mayhemChampSelectMaxChampionID {
			return nil, fmt.Errorf("invalid champion id %q", token)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// parseMayhemSelfChampionID 解析 self 参数：空串或 0 表示未选定，其他须为合法正整数。
func parseMayhemSelfChampionID(raw string) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	id, err := strconv.Atoi(trimmed)
	if err != nil || id < 0 || id > mayhemChampSelectMaxChampionID {
		return 0, fmt.Errorf("invalid self champion id %q", trimmed)
	}
	return id, nil
}

// buildMayhemChampSelectInsight 纯函数组装选人洞察结果，便于离线夹具与单元测试复用。
func buildMayhemChampSelectInsight(
	patch string,
	team []int,
	self int,
	bench []int,
	rowByID map[int]championRankingRow,
	winRates map[int]float64,
	duos []MayhemDuoSynergy,
	dist *mayhemTeamDistribution,
) MayhemChampSelectInsight {
	uniqueTeam := make([]int, 0, len(team))
	teamSet := make(map[int]bool, len(team))
	selfIdx := -1
	for _, id := range team {
		if id <= 0 || teamSet[id] {
			continue
		}
		teamSet[id] = true
		if self > 0 && id == self {
			selfIdx = len(uniqueTeam)
		}
		uniqueTeam = append(uniqueTeam, id)
	}

	champions := make(map[string]MayhemChampSelectChampion, len(uniqueTeam)+len(bench))
	addChampion := func(id int) {
		if id <= 0 {
			return
		}
		key := strconv.Itoa(id)
		if _, exists := champions[key]; exists {
			return
		}
		row, ok := rowByID[id]
		if !ok {
			return
		}
		wr := row.WinRate / 100.0
		if wr < 0 || wr > 1 || row.Play <= 0 {
			return
		}
		rank := row.Rank
		if rank < 0 {
			rank = 0
		}
		champions[key] = MayhemChampSelectChampion{
			Tier:    strings.TrimSpace(row.Grade),
			WinRate: wr,
			Games:   row.Play,
			Rank:    rank,
		}
	}
	for _, id := range uniqueTeam {
		addChampion(id)
	}
	if self > 0 {
		addChampion(self)
	}
	for _, id := range bench {
		addChampion(id)
	}

	// 证据不足明确降级：self 无效（≤0 或不在我方阵容中）、我方 5 人任一缺席或任一成员无有效排行数据时，
	// team 明确返回 nil（JSON 输出 null），不按 50% 基准推断；同时 swaps 置空避免暴露推断百分位。
	var currentTeam *MayhemTeamStrength
	if self > 0 && selfIdx >= 0 {
		currentTeam = computeMayhemTeamStrength(uniqueTeam, winRates, duos, dist)
	}
	swaps := []MayhemChampSelectSwap{}
	if currentTeam != nil && self > 0 && selfIdx >= 0 && hasValidMayhemWinRate(winRates, self) && len(bench) > 0 {
		seenBench := make(map[int]bool, len(bench))
		candidate := make([]int, len(uniqueTeam))
		for _, benchID := range bench {
			if benchID <= 0 || seenBench[benchID] || teamSet[benchID] {
				continue
			}
			// 证据不足明确降级：无排行胜率数据的备选英雄不按 50% 推断值参与更强替换推荐。
			if !hasValidMayhemWinRate(winRates, benchID) {
				continue
			}
			seenBench[benchID] = true
			copy(candidate, uniqueTeam)
			candidate[selfIdx] = benchID
			nextTeam := computeMayhemTeamStrength(candidate, winRates, duos, dist)
			if nextTeam != nil && nextTeam.Score > currentTeam.Score {
				swaps = append(swaps, MayhemChampSelectSwap{
					ChampionID: benchID,
					Team:       *nextTeam,
				})
			}
		}
		sort.Slice(swaps, func(i, j int) bool {
			if swaps[i].Team.Score != swaps[j].Team.Score {
				return swaps[i].Team.Score > swaps[j].Team.Score
			}
			return swaps[i].ChampionID < swaps[j].ChampionID
		})
	}

	// 排名分母：参与排名（有正整数名次且有有效场次）的英雄数量。
	rankTotal := 0
	for _, row := range rowByID {
		if row.Rank > 0 && row.Play > 0 {
			rankTotal++
		}
	}

	return MayhemChampSelectInsight{
		Patch:     patch,
		Champions: champions,
		Team:      currentTeam,
		Swaps:     swaps,
		RankTotal: rankTotal,
	}
}

// loadMayhemChampSelectInsight 从 ARAMKit 排行与双人协同表加载数据并计算选人洞察。
func (p *championProvider) loadMayhemChampSelectInsight(ctx context.Context, team []int, self int, bench []int) (MayhemChampSelectInsight, error) {
	rankings, err := p.loadARAMKitRankings(ctx)
	if err != nil {
		return MayhemChampSelectInsight{}, err
	}
	rowByID := make(map[int]championRankingRow, len(rankings.Rows))
	winRates := make(map[int]float64, len(rankings.Rows))
	for _, row := range rankings.Rows {
		if row.ChampionID <= 0 {
			continue
		}
		rowByID[row.ChampionID] = row
		// championRankingRow.WinRate 存储的是百分比（如 52.3），换算回 0..1 概率；仅含有效场次(>0)的条目。
		wr := row.WinRate / 100.0
		if row.Play > 0 && wr > 0 && wr < 1 {
			winRates[row.ChampionID] = wr
		}
	}
	// 仅候选请求（team 为空）不会计算团队强度，跳过协同表与分布请求，避免白等。
	if len(team) == 0 {
		return buildMayhemChampSelectInsight(rankings.Patch, team, self, bench, rowByID, winRates, nil, nil), nil
	}
	// 双人协同表为增强项；拉取失败时降级为空切片，不影响主体团队强度与英雄排行输出。
	duos, _, _ := p.loadARAMKitDuoSynergies(ctx)
	dist := p.cachedMayhemTeamDistribution(rankings.Patch, winRates)
	return buildMayhemChampSelectInsight(rankings.Patch, team, self, bench, rowByID, winRates, duos, dist), nil
}

// handleMayhemChampSelectInsight 处理 GET /api/mayhem/champ-select-insight?team=<id,...>&self=<id>&bench=<id,...>（team 可为空，仅候选请求）。
// 参数非法返回 400；上游失败通过 writeChampionResponse 返回 502；成功返回 Cache-Control: no-store。
func (a *app) handleMayhemChampSelectInsight(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	// R326 T22：全队尚未选人时允许仅候选请求（team 为空），此时 self 必须未选定，且至少有一个合法候选。
	team, err := parseMayhemChampIDList(query.Get("team"), 0, mayhemChampSelectMaxTeamSize)
	if err != nil {
		http.Error(w, "invalid team", http.StatusBadRequest)
		return
	}
	self, err := parseMayhemSelfChampionID(query.Get("self"))
	if err != nil {
		http.Error(w, "invalid self", http.StatusBadRequest)
		return
	}
	bench, err := parseMayhemChampIDList(query.Get("bench"), 0, mayhemChampSelectMaxBenchSize)
	if err != nil {
		http.Error(w, "invalid bench", http.StatusBadRequest)
		return
	}
	if len(team) == 0 && (self != 0 || len(bench) == 0) {
		http.Error(w, "invalid team", http.StatusBadRequest)
		return
	}
	result, err := a.championDataProvider().loadMayhemChampSelectInsight(r.Context(), team, self, bench)
	writeChampionResponse(w, result, err)
}
