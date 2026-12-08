package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// aramkitSingleAugmentsMemoryCap 限制进程内常驻的已解析单英雄条件出装个数，
// 磁盘仍按 dataPath 长期缓存；避免连续切换大量英雄时内存无界增长。
const aramkitSingleAugmentsMemoryCap = 16

// aramkitSingleAugmentBuild 对应 ARAMKit `{id}-single-augments.json` 中 builds 数组的单条记录，
// 描述该英雄拿到指定海克斯后的条件出装流派（archetypes -> profiles -> routes）。
type aramkitSingleAugmentBuild struct {
	AugmentID   int                `json:"augmentId"`
	SampleCount int                `json:"sampleCount"`
	PickRate    float64            `json:"pickRate"`
	Archetypes  []aramkitArchetype `json:"archetypes"`
}

// aramkitSingleAugmentsFile 仅解码流派组装所需的 builds 字段，忽略体积较大的 items 分格位明细。
type aramkitSingleAugmentsFile struct {
	Builds []aramkitSingleAugmentBuild `json:"builds"`
}

// aramkitFunStatsDuoRow 对应 ARAMKit `fun-stats.json` 中 bestDuos/worstDuos 的单条双人协同记录。
type aramkitFunStatsDuoRow struct {
	Rank            int     `json:"rank"`
	ChampionIDs     []int   `json:"championIds"`
	SampleCount     int     `json:"sampleCount"`
	PickRate        float64 `json:"pickRate"`
	WinRate         float64 `json:"winRate"`
	BaselineWinRate float64 `json:"baselineWinRate"`
	Delta           float64 `json:"delta"`
}

type aramkitFunStatsFile struct {
	BestDuos struct {
		Rows []aramkitFunStatsDuoRow `json:"rows"`
	} `json:"bestDuos"`
}

// parseARAMKitSingleAugments 将 single-augments JSON 解析为按海克斯 ID 索引的条件出装表。
func parseARAMKitSingleAugments(b []byte) (map[int]aramkitSingleAugmentBuild, error) {
	var raw aramkitSingleAugmentsFile
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	index := make(map[int]aramkitSingleAugmentBuild, len(raw.Builds))
	for _, entry := range raw.Builds {
		if entry.AugmentID <= 0 || entry.SampleCount <= 0 {
			continue
		}
		index[entry.AugmentID] = entry
	}
	return index, nil
}

// loadARAMKitSingleAugments 按需拉取单个英雄的 single-augments 文件。
// 严格禁止批量预拉：仅请求当前传入的单个 championID，按 dataPath 长期磁盘缓存，
// 内存仅保留解析后的精简 builds 索引而不常驻 4–8MB 原始字节。
func (p *championProvider) loadARAMKitSingleAugments(ctx context.Context, v aramkitVersion, championID int) (map[int]aramkitSingleAugmentBuild, error) {
	if championID <= 0 {
		return nil, errors.New("invalid champion id")
	}
	c := p.aramkitClient()
	remotePath := fmt.Sprintf("%s/stats/all/champion-details/%d-single-augments.json", v.DataPath, championID)
	cacheKey := remotePath

	c.mu.Lock()
	if cached, ok := c.singleAugments[cacheKey]; ok {
		c.mu.Unlock()
		return cached, nil
	}
	c.mu.Unlock()

	b, err := c.immutableCached(ctx, remotePath, false)
	if err != nil {
		return nil, err
	}
	parsed, err := parseARAMKitSingleAugments(b)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	if c.singleAugments == nil {
		c.singleAugments = map[string]map[int]aramkitSingleAugmentBuild{}
	}
	if len(c.singleAugments) >= aramkitSingleAugmentsMemoryCap {
		// 优先清掉旧 dataPath 的缓存条目，仍超限时重置以保证内存有界。
		prefix := v.DataPath + "/"
		for k := range c.singleAugments {
			if !strings.HasPrefix(k, prefix) {
				delete(c.singleAugments, k)
			}
		}
		if len(c.singleAugments) >= aramkitSingleAugmentsMemoryCap {
			c.singleAugments = map[string]map[int]aramkitSingleAugmentBuild{}
		}
	}
	c.singleAugments[cacheKey] = parsed
	c.mu.Unlock()
	return parsed, nil
}

// parseARAMKitFunStatsDuos 从 ARAMKit fun-stats.json 提取全服前 10 对正向双人协同。
func parseARAMKitFunStatsDuos(b []byte) ([]MayhemDuoSynergy, error) {
	var raw aramkitFunStatsFile
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	duos := make([]MayhemDuoSynergy, 0, len(raw.BestDuos.Rows))
	for _, row := range raw.BestDuos.Rows {
		if len(row.ChampionIDs) != 2 || row.ChampionIDs[0] <= 0 || row.ChampionIDs[1] <= 0 || row.ChampionIDs[0] == row.ChampionIDs[1] {
			continue
		}
		if row.SampleCount <= 0 || row.Delta <= 0 {
			continue
		}
		duos = append(duos, MayhemDuoSynergy{
			ChampionA: row.ChampionIDs[0],
			ChampionB: row.ChampionIDs[1],
			Delta:     row.Delta,
		})
	}
	return duos, nil
}

// loadARAMKitDuoSynergies 拉取当前版本 fun-stats.json 中的双人协同榜（全服前 10 对），
// 按 dataPath 复用不可变内存与磁盘缓存，并返回对应的版本 patch。
func (p *championProvider) loadARAMKitDuoSynergies(ctx context.Context) ([]MayhemDuoSynergy, string, error) {
	c := p.aramkitClient()
	v, err := c.current(ctx)
	if err != nil {
		return nil, "", err
	}
	b, err := c.immutable(ctx, v.DataPath+"/stats/all/fun-stats.json")
	if err != nil {
		return nil, "", err
	}
	duos, err := parseARAMKitFunStatsDuos(b)
	if err != nil {
		return nil, "", err
	}
	patch := aramkitPatch(v.Version)
	if patch == "" {
		patch = v.Version
	}
	return duos, patch, nil
}
