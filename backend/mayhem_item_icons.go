package main

import (
	"context"
	"encoding/json"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// R326 T22：海斗流派装备图标解析。
// 流派装备 ID 来自 ARAMKit single-augments，其中含六位模式专用 ID（如狂妄 126697），
// 它们在 LCU 装备目录里的真实文件名与 ID 并不一致（6697_Hubris.png），硬拼 /items/<ID>.png 会得到 400。
// 这里按「LCU 装备目录 iconPath → ARAMKit 同版装备资源 → Data Dragon 完整版本目录」的顺序给出精确候选，
// 前端依次尝试，全部失败时隐藏图片并保留等宽占位，不再出现破图。

const (
	// mayhemItemIconLCUCatalogPath 是 LCU 装备目录路径，与 gameplay 装备接口使用同一份缓存。
	mayhemItemIconLCUCatalogPath = "/lol-game-data/assets/v1/items.json"
	// mayhemItemIconLCUTimeout 限制叠加窗取装备目录的等待，超时则跳过 LCU 候选。
	mayhemItemIconLCUTimeout = 3 * time.Second
	// mayhemItemIconMaxCandidates 单个装备最多保留的图标候选数。
	mayhemItemIconMaxCandidates = 4
)

// MayhemItemIcon 描述单个流派装备的图标候选链，Sources 按优先级排列，均为同源相对路径。
type MayhemItemIcon struct {
	ID      int      `json:"id"`
	Name    string   `json:"name,omitempty"`
	Sources []string `json:"sources"`
}

// mayhemItemIconSources 汇总三类可选的装备目录来源，任一为空即跳过该来源。
type mayhemItemIconSources struct {
	// lcu 为 LCU items.json 的 id → iconPath（/lol-game-data/assets/...）。
	lcu map[int]string
	// aramkit 为 ARAMKit 当前数据版本 zh-CN items 资源（键为十进制 ID）。
	aramkit map[string]aramkitResource
	// ddragon 为 Data Dragon 装备目录：id → 含完整版本号的 /cdn/<版本>/img/item/<文件> 路径。
	ddragon map[int]string
}

// mayhemStyleItemIDs 返回流派涉及的全部装备 ID（核心、出门装、鞋子），按首次出现顺序去重。
func mayhemStyleItemIDs(st MayhemStyle) []int {
	seen := map[int]bool{}
	ids := make([]int, 0, len(st.CoreItems)+len(st.StarterItems)+len(st.Boots))
	for _, group := range [][]int{st.CoreItems, st.StarterItems, st.Boots} {
		for _, id := range group {
			if id <= 0 || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

// mayhemLCUItemIconPath 校验并清洗 LCU 装备图标路径，与 handleImage 保持一致的 path.Clean 和 sanitizeClientImagePath 规则：
// 仅接受以 /lol-game-data/assets/ 开头的规范路径，拒绝含 ".."、反斜杠、冗余斜杠、控制字符、查询串、绝对 URL 或本地绝对路径的输入。
func mayhemLCUItemIconPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\\?#\r\n\t\x00") || strings.Contains(trimmed, "..") {
		return ""
	}
	cleaned := path.Clean(trimmed)
	if cleaned != trimmed {
		return ""
	}
	safe := sanitizeClientImagePath(cleaned)
	if safe == "" || !strings.HasPrefix(strings.ToLower(safe), "/lol-game-data/assets/") {
		return ""
	}
	return safe
}

// mayhemLCUItemIconURL 把 LCU 目录里的真实 iconPath 转为同源图片代理地址；路径非法返回空串。
func mayhemLCUItemIconURL(iconPath string) string {
	if clean := mayhemLCUItemIconPath(iconPath); clean != "" {
		return "/api/image?path=" + url.QueryEscape(clean)
	}
	return ""
}

// resolveMayhemItemIcons 为一组装备 ID 生成图标候选链，不引入目录之外的猜测路径。
func resolveMayhemItemIcons(ids []int, src mayhemItemIconSources) []MayhemItemIcon {
	out := make([]MayhemItemIcon, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		entry := MayhemItemIcon{ID: id, Sources: []string{}}
		add := func(candidate string) {
			if candidate == "" || len(entry.Sources) >= mayhemItemIconMaxCandidates {
				return
			}
			for _, existing := range entry.Sources {
				if existing == candidate {
					return
				}
			}
			entry.Sources = append(entry.Sources, candidate)
		}
		if iconPath, ok := src.lcu[id]; ok {
			add(mayhemLCUItemIconURL(iconPath))
		}
		if res, ok := src.aramkit[strconv.Itoa(id)]; ok {
			entry.Name = strings.TrimSpace(res.Name)
			if strings.HasPrefix(res.Icon, "assets/") && safeARAMKitPath(res.Icon) {
				add(augmentIconURL("aramkit", "/"+res.Icon))
			}
		}
		if path, ok := src.ddragon[id]; ok && strings.HasPrefix(path, "/cdn/") {
			add(augmentIconURL("ddragon", path))
		}
		out = append(out, entry)
	}
	return out
}

// attachMayhemItemIcons 为每个流派补齐装备图标候选，返回新切片，不修改入参。
func attachMayhemItemIcons(styles []MayhemStyle, src mayhemItemIconSources) []MayhemStyle {
	if len(styles) == 0 {
		return styles
	}
	out := make([]MayhemStyle, len(styles))
	for i, st := range styles {
		cp := cloneMayhemStyle(st, st.Kind)
		cp.ItemIcons = resolveMayhemItemIcons(mayhemStyleItemIDs(st), src)
		out[i] = cp
	}
	return out
}

// loadARAMKitItemResources 仅加载当前版本中文装备资源表，复用不可变缓存。
func (p *championProvider) loadARAMKitItemResources(ctx context.Context, v aramkitVersion) (map[string]aramkitResource, error) {
	b, err := p.aramkitClient().immutable(ctx, v.ResourcePath+"/zh-CN/resources/items.json")
	if err != nil {
		return nil, err
	}
	var out map[string]aramkitResource
	if err = json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// cachedDDragonItemPaths 只读取已缓存的 Data Dragon 装备目录（不触发网络），返回 id → 完整版本路径。
func (p *championProvider) cachedDDragonItemPaths(ids []int) map[int]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.static) == 0 {
		return nil
	}
	out := make(map[int]string, len(ids))
	for _, id := range ids {
		desc, ok := p.static["item/"+strconv.Itoa(id)+".png"]
		if !ok || !strings.HasPrefix(desc.Path, "/cdn/") {
			continue
		}
		out[id] = desc.Path
	}
	return out
}

// mayhemLCUItemIconCache 缓存已解析的 LCU 装备 iconPath 表，避免每帧重新解析数 MB 的目录。
var mayhemLCUItemIconCache struct {
	mu    sync.Mutex
	key   string
	paths map[int]string
}

// mayhemLCUItemIconPaths 读取 LCU 装备目录（与 gameplay 装备接口共用客户端目录缓存），失败返回 nil。
func (a *app) mayhemLCUItemIconPaths(ctx context.Context) map[int]string {
	if a == nil {
		return nil
	}
	client, _, err := a.gameplayClient()
	if err != nil || client == nil {
		return nil
	}
	key, _ := clientCatalogKey(client)
	mayhemLCUItemIconCache.mu.Lock()
	if mayhemLCUItemIconCache.key == key && len(mayhemLCUItemIconCache.paths) > 0 {
		cached := mayhemLCUItemIconCache.paths
		mayhemLCUItemIconCache.mu.Unlock()
		return cached
	}
	mayhemLCUItemIconCache.mu.Unlock()

	readCtx, cancel := context.WithTimeout(ctx, mayhemItemIconLCUTimeout)
	defer cancel()
	raw, catalogErr := a.clientCatalogBytes(readCtx, client, mayhemItemIconLCUCatalogPath)
	if catalogErr != nil {
		return nil
	}
	paths := parseMayhemLCUItemIconPaths(raw)
	if len(paths) == 0 {
		return nil
	}
	mayhemLCUItemIconCache.mu.Lock()
	mayhemLCUItemIconCache.key = key
	mayhemLCUItemIconCache.paths = paths
	mayhemLCUItemIconCache.mu.Unlock()
	return paths
}

// parseMayhemLCUItemIconPaths 解析 LCU items.json，返回装备 ID → 真实 iconPath；解析失败或无有效条目返回 nil。
func parseMayhemLCUItemIconPaths(raw []byte) map[int]string {
	var rows []struct {
		ID        int64  `json:"id"`
		IconPath  string `json:"iconPath"`
		ImagePath string `json:"imagePath"`
	}
	if json.Unmarshal(raw, &rows) != nil {
		return nil
	}
	paths := make(map[int]string, len(rows))
	for _, item := range rows {
		if item.ID <= 0 {
			continue
		}
		iconPath := mayhemLCUItemIconPath(item.IconPath)
		if iconPath == "" {
			iconPath = mayhemLCUItemIconPath(item.ImagePath)
		}
		if iconPath != "" {
			paths[int(item.ID)] = iconPath
		}
	}
	if len(paths) == 0 {
		return nil
	}
	return paths
}

// enrichMayhemStylesWithLCUIcons 在已有候选前插入 LCU 目录的精确路径；lcu 为空时原样返回。
func enrichMayhemStylesWithLCUIcons(styles []MayhemStyle, lcu map[int]string) []MayhemStyle {
	if len(styles) == 0 || len(lcu) == 0 {
		return styles
	}
	out := make([]MayhemStyle, len(styles))
	for i, st := range styles {
		cp := cloneMayhemStyle(st, st.Kind)
		for j := range cp.ItemIcons {
			icon := &cp.ItemIcons[j]
			lcuURL := mayhemLCUItemIconURL(lcu[icon.ID])
			if lcuURL == "" {
				continue
			}
			merged := make([]string, 0, len(icon.Sources)+1)
			merged = append(merged, lcuURL)
			for _, existing := range icon.Sources {
				if existing != lcuURL && len(merged) < mayhemItemIconMaxCandidates {
					merged = append(merged, existing)
				}
			}
			icon.Sources = merged
		}
		out[i] = cp
	}
	return out
}
