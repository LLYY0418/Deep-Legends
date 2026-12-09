package main

import (
	"context"
	"math"
	"math/rand/v2"
	"sort"
)

const (
	// mayhemTeamSize 海克斯大乱斗单边标准阵容人数。
	mayhemTeamSize = 5
	// mayhemTeamDistMinSamples 随机 5 人阵容分布的最少模拟次数，保证百分位稳定。
	mayhemTeamDistMinSamples = 20000
	// mayhemTeamDistSeed1/2 固定 PRNG 种子，确保同版本同输入下模拟分布完全可重复。
	mayhemTeamDistSeed1 uint64 = 0x523332354d415948
	mayhemTeamDistSeed2 uint64 = 0x444545504c454745
	// mayhemTeamDistMaxCachedPatches 内存中最多保留的按 patch 缓存的分布数量。
	mayhemTeamDistMaxCachedPatches = 4
	// mayhemLogitMinProb/MaxProb 对胜率做安全钳制，避免 0 或 1 导致 logit 发散为 ±Inf。
	mayhemLogitMinProb = 0.01
	mayhemLogitMaxProb = 0.99
)

// MayhemDuoSynergy 表示全服双人协同榜中的一对英雄及其胜率增量。
type MayhemDuoSynergy struct {
	ChampionA int     `json:"championA"`
	ChampionB int     `json:"championB"`
	Delta     float64 `json:"delta"` // 胜率增量，0.031 表示 +3.1%
}

// MayhemTeamStrength 表示选人阶段己方阵容的相对强度评估（不输出任何预估胜率）。
type MayhemTeamStrength struct {
	Tier       string            `json:"tier"`       // OP/S/A/B/C/D
	Label      string            `json:"label"`      // 很强/较强/中等/较弱/很弱
	Percentile float64           `json:"percentile"` // 0..100
	Score      float64           `json:"score"`
	Duo        *MayhemDuoSynergy `json:"duo,omitempty"`
}

// mayhemTeamDistribution 保存某版本下通过固定种子蒙特卡洛模拟得到的随机 5 人阵容团队分分布（升序）。
type mayhemTeamDistribution struct {
	Patch  string
	Scores []float64
}

func clampMayhemProb(p float64) float64 {
	if math.IsNaN(p) || math.IsInf(p, 0) {
		return 0.5
	}
	if p < mayhemLogitMinProb {
		return mayhemLogitMinProb
	}
	if p > mayhemLogitMaxProb {
		return mayhemLogitMaxProb
	}
	return p
}

// mayhemLogit 计算对数几率 ln(p / (1-p))，在安全区间 [0.01, 0.99] 内保持严格单调递增。
func mayhemLogit(p float64) float64 {
	clamped := clampMayhemProb(p)
	return math.Log(clamped / (1 - clamped))
}

// mayhemDuoLogitDelta 将双人协同的胜率增量（如 +0.031）映射到与个体 logit 相同的对数几率尺度：
// logit(0.5 + delta) - logit(0.5)，在 0.5 附近约等于 4*delta，且对 delta 严格单调递增。
func mayhemDuoLogitDelta(delta float64) float64 {
	if math.IsNaN(delta) || math.IsInf(delta, 0) || delta == 0 {
		return 0
	}
	return mayhemLogit(0.5+delta) - mayhemLogit(0.5)
}

// buildMayhemTeamDistribution 使用固定种子对全英雄胜率分布做无放回 5 人随机抽样（至少 20000 次），
// 返回升序排列的团队分分布用于计算「强于 xx% 的阵容」。
func buildMayhemTeamDistribution(patch string, winRates map[int]float64, samples int) *mayhemTeamDistribution {
	if samples < mayhemTeamDistMinSamples {
		samples = mayhemTeamDistMinSamples
	}
	ids := make([]int, 0, len(winRates))
	for id, wr := range winRates {
		if id <= 0 || math.IsNaN(wr) || math.IsInf(wr, 0) || wr <= 0 || wr >= 1 {
			continue
		}
		ids = append(ids, id)
	}
	// 先按英雄 ID 排序，消除 Go map 随机遍历顺序，保证同输入完全可重复。
	sort.Ints(ids)
	n := len(ids)
	if n == 0 {
		return &mayhemTeamDistribution{Patch: patch}
	}

	baseline := mayhemLogit(0.5)
	logits := make([]float64, n)
	for i, id := range ids {
		logits[i] = mayhemLogit(winRates[id]) - baseline
	}

	rng := rand.New(rand.NewPCG(mayhemTeamDistSeed1, mayhemTeamDistSeed2))
	scores := make([]float64, samples)

	if n >= mayhemTeamSize {
		// 使用部分 Fisher-Yates 抽 5 个不重复英雄，并在每次抽样后逆序还原交换位置，
		// 实现 O(1) 抽样且零额外切片分配。
		indices := make([]int, n)
		for i := range indices {
			indices[i] = i
		}
		var picked [mayhemTeamSize]int
		for s := 0; s < samples; s++ {
			sum := 0.0
			for i := 0; i < mayhemTeamSize; i++ {
				j := i + rng.IntN(n-i)
				picked[i] = j
				indices[i], indices[j] = indices[j], indices[i]
				sum += logits[indices[i]]
			}
			for i := mayhemTeamSize - 1; i >= 0; i-- {
				j := picked[i]
				indices[i], indices[j] = indices[j], indices[i]
			}
			scores[s] = sum
		}
	} else {
		// 极端小英雄池（<5 个英雄，仅测试或异常数据场景）退化为有放回抽 5 次，保持 5 人分数尺度。
		for s := 0; s < samples; s++ {
			sum := 0.0
			for i := 0; i < mayhemTeamSize; i++ {
				sum += logits[rng.IntN(n)]
			}
			scores[s] = sum
		}
	}

	sort.Float64s(scores)
	return &mayhemTeamDistribution{Patch: patch, Scores: scores}
}

// percentile 计算 score 在模拟阵容分布中的百分位（0..100），表示「强于 xx% 的阵容」。
// 采用中点秩 (below + 0.5*equal) / n * 100，在所有英雄胜率完全相同时给出 50.0% 而非 0%。
func (d *mayhemTeamDistribution) percentile(score float64) float64 {
	if d == nil || len(d.Scores) == 0 {
		return 50.0
	}
	n := len(d.Scores)
	below := sort.Search(n, func(i int) bool { return d.Scores[i] >= score })
	le := sort.Search(n, func(i int) bool { return d.Scores[i] > score })
	equal := le - below
	pct := (float64(below) + 0.5*float64(equal)) / float64(n) * 100.0
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// mayhemTeamTierAndLabel 按百分位分档映射梯度（OP/S/A/B/C/D，与 backend/web/tier-icons 一致）与档位文案。
// 分档阈值设计（5 个 Label 按每档 20% 对称均分，50% 均值正落「中等」正中；前 20%「很强」细分 OP 与 S）：
//   - >= 92: OP / 很强（前 8% 超模顶配阵容）
//   - >= 80: S  / 很强（80%–92%，前 20% 强势阵容）
//   - >= 60: A  / 较强（60%–80%）
//   - >= 40: B  / 中等（40%–60%，50% 均值居中）
//   - >= 20: C  / 较弱（20%–40%）
//   - <  20: D  / 很弱（后 20%）
func mayhemTeamTierAndLabel(percentile float64) (string, string) {
	switch {
	case percentile >= 92:
		return "OP", "很强"
	case percentile >= 80:
		return "S", "很强"
	case percentile >= 60:
		return "A", "较强"
	case percentile >= 40:
		return "B", "中等"
	case percentile >= 20:
		return "C", "较弱"
	default:
		return "D", "很弱"
	}
}

type mayhemChampPair struct {
	a int
	b int
}

func makeMayhemChampPair(x, y int) mayhemChampPair {
	if x > y {
		return mayhemChampPair{a: y, b: x}
	}
	return mayhemChampPair{a: x, b: y}
}

// hasValidMayhemWinRate 判断给定英雄在胜率映射中是否存在有效 (0, 1) 排行胜率。
func hasValidMayhemWinRate(winRates map[int]float64, id int) bool {
	wr, ok := winRates[id]
	return ok && !math.IsNaN(wr) && !math.IsInf(wr, 0) && wr > 0 && wr < 1
}

// computeMayhemTeamStrength 计算标准 5 人英雄阵容的团队强度（Score、Percentile、Tier、Label 与最高双人协同 Duo）。
// 严守数据准确性红线：不把缺席成员或无排行数据成员按 50% 基准填补计分；
// 若有效不重复英雄不是标准 5 人、任一成员无有效 (0,1) 排行胜率或无有效模拟分布，返回 nil 表示明确降级。
// 仅输出相对强度指标，不输出任何预估胜率。
func computeMayhemTeamStrength(
	champIDs []int,
	winRates map[int]float64,
	duos []MayhemDuoSynergy,
	dist *mayhemTeamDistribution,
) *MayhemTeamStrength {
	baseline := mayhemLogit(0.5)
	score := 0.0
	present := make(map[int]bool, len(champIDs))

	for _, id := range champIDs {
		if id <= 0 || present[id] {
			continue
		}
		if !hasValidMayhemWinRate(winRates, id) {
			return nil
		}
		present[id] = true
		score += mayhemLogit(winRates[id]) - baseline
	}
	// 我方 5 人任一缺席（或超出标准 5 人规模）均不推断，直接降级返回 nil。
	if len(present) != mayhemTeamSize {
		return nil
	}

	// 匹配命中的双人协同对（按无序对去重，防止列表重复导致重复加分）。
	matched := make(map[mayhemChampPair]MayhemDuoSynergy)
	for _, duo := range duos {
		if duo.ChampionA <= 0 || duo.ChampionB <= 0 || duo.ChampionA == duo.ChampionB {
			continue
		}
		if !present[duo.ChampionA] || !present[duo.ChampionB] {
			continue
		}
		pair := makeMayhemChampPair(duo.ChampionA, duo.ChampionB)
		if prev, exists := matched[pair]; !exists || duo.Delta > prev.Delta {
			matched[pair] = duo
		}
	}

	var bestDuo *MayhemDuoSynergy
	var bestPair mayhemChampPair
	for pair, duo := range matched {
		score += mayhemDuoLogitDelta(duo.Delta)
		if bestDuo == nil || duo.Delta > bestDuo.Delta ||
			(duo.Delta == bestDuo.Delta && (pair.a < bestPair.a || (pair.a == bestPair.a && pair.b < bestPair.b))) {
			copyDuo := duo
			bestDuo = &copyDuo
			bestPair = pair
		}
	}

	activeDist := dist
	if (activeDist == nil || len(activeDist.Scores) == 0) && len(winRates) > 0 {
		activeDist = buildMayhemTeamDistribution("", winRates, mayhemTeamDistMinSamples)
	}
	if activeDist == nil || len(activeDist.Scores) == 0 {
		return nil
	}
	pct := activeDist.percentile(score)
	tier, label := mayhemTeamTierAndLabel(pct)

	return &MayhemTeamStrength{
		Tier:       tier,
		Label:      label,
		Percentile: pct,
		Score:      score,
		Duo:        bestDuo,
	}
}

// cachedMayhemTeamDistribution 按 patch 缓存并返回随机 5 人阵容分布，避免每次请求重复做 20000 次蒙特卡洛模拟。
func (p *championProvider) cachedMayhemTeamDistribution(patch string, winRates map[int]float64) *mayhemTeamDistribution {
	c := p.aramkitClient()
	cacheKey := patch
	if cacheKey == "" {
		cacheKey = "__default__"
	}

	c.mu.Lock()
	if cached, ok := c.teamDistCache[cacheKey]; ok && cached != nil && len(cached.Scores) >= mayhemTeamDistMinSamples {
		c.mu.Unlock()
		return cached
	}
	c.mu.Unlock()

	dist := buildMayhemTeamDistribution(patch, winRates, mayhemTeamDistMinSamples)
	if len(dist.Scores) == 0 {
		return dist
	}

	c.mu.Lock()
	if c.teamDistCache == nil {
		c.teamDistCache = map[string]*mayhemTeamDistribution{}
	}
	if len(c.teamDistCache) >= mayhemTeamDistMaxCachedPatches {
		c.teamDistCache = map[string]*mayhemTeamDistribution{}
	}
	c.teamDistCache[cacheKey] = dist
	c.mu.Unlock()
	return dist
}

// computeMayhemTeamStrengthFromARAMKit 供选人阶段集成调用：从 ARAMKit 全英雄排行与 fun-stats 加载输入，
// 复用按 patch 缓存的随机阵容分布并计算己方阵容团队强度；阵容不满 5 人或存在无排行数据成员时返回 nil。
func (p *championProvider) computeMayhemTeamStrengthFromARAMKit(ctx context.Context, champIDs []int) (*MayhemTeamStrength, error) {
	rankings, err := p.loadARAMKitRankings(ctx)
	if err != nil {
		return nil, err
	}
	winRates := make(map[int]float64, len(rankings.Rows))
	for _, row := range rankings.Rows {
		if row.ChampionID <= 0 {
			continue
		}
		// championRankingRow.WinRate 存储的是百分比（如 52.3），换算回 0..1 概率。
		wr := row.WinRate / 100.0
		if row.Play > 0 && wr > 0 && wr < 1 {
			winRates[row.ChampionID] = wr
		}
	}
	// 双人协同表为增强项；拉取失败时降级为空切片，不影响主体团队强度计算。
	duos, _, _ := p.loadARAMKitDuoSynergies(ctx)
	dist := p.cachedMayhemTeamDistribution(rankings.Patch, winRates)
	return computeMayhemTeamStrength(champIDs, winRates, duos, dist), nil
}
