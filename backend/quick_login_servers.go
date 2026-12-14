package main

import (
	"strings"
	"unicode"
)

// quick_login_server 描述国服 TCLS 登录器中一个经典物理大区条目。
type quick_login_server struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Group    string   `json:"group"`
	Alliance string   `json:"alliance"`
	Pinyin   string   `json:"pinyin"`
	Aliases  []string `json:"aliases,omitempty"`
}

// quick_login_builtin_servers 内置全部 29 个国服经典物理大区清单（19 电信 + 7 网通 + 1 教育网 + 2 全网络），
// 与 backend/web/app.js 中的大区合并对照保持完全一致，零磁盘 I/O、稳定可靠。
var quick_login_builtin_servers = []quick_login_server{
	// 电信（19）
	{ID: "hn1", Name: "艾欧尼亚", Group: "电信", Alliance: "独立大区", Pinyin: "aioniya aony"},
	{ID: "hn2", Name: "祖安", Group: "电信", Alliance: "联盟一区", Pinyin: "zuan za"},
	{ID: "hn3", Name: "诺克萨斯", Group: "电信", Alliance: "联盟二区", Pinyin: "nuokesasi nkss"},
	{ID: "hn4", Name: "班德尔城", Group: "电信", Alliance: "联盟三区", Pinyin: "bandeercheng bdec"},
	{ID: "hn5", Name: "皮尔特沃夫", Group: "电信", Alliance: "联盟一区", Pinyin: "piertewofu petwf"},
	{ID: "hn6", Name: "战争学院", Group: "电信", Alliance: "联盟二区", Pinyin: "zhanzhengxueyuan zzxy"},
	{ID: "hn7", Name: "巨神峰", Group: "电信", Alliance: "联盟一区", Pinyin: "jushenfeng jsf"},
	{ID: "hn8", Name: "雷瑟守备", Group: "电信", Alliance: "联盟二区", Pinyin: "leiseshoubei lssb"},
	{ID: "hn9", Name: "裁决之地", Group: "电信", Alliance: "联盟三区", Pinyin: "caijuezhidi cjzd"},
	{ID: "hn10", Name: "黑色玫瑰", Group: "电信", Alliance: "独立大区", Pinyin: "heisemeigui hsmg"},
	{ID: "hn11", Name: "暗影岛", Group: "电信", Alliance: "联盟二区", Pinyin: "anyingdao ayd"},
	{ID: "hn12", Name: "钢铁烈阳", Group: "电信", Alliance: "联盟三区", Pinyin: "gangtielieyang gtly"},
	{ID: "hn13", Name: "水晶之痕", Group: "电信", Alliance: "联盟三区", Pinyin: "shuijingzhihen sjzh"},
	{ID: "hn14", Name: "均衡教派", Group: "电信", Alliance: "联盟一区", Pinyin: "junhengjiaopai jhjp"},
	{ID: "hn15", Name: "影流", Group: "电信", Alliance: "联盟一区", Pinyin: "yingliu yl"},
	{ID: "hn16", Name: "守望之海", Group: "电信", Alliance: "联盟一区", Pinyin: "shouwangzhihai swzh"},
	{ID: "hn17", Name: "征服之海", Group: "电信", Alliance: "联盟二区", Pinyin: "zhengfuzhihai zfzh"},
	{ID: "hn18", Name: "卡拉曼达", Group: "电信", Alliance: "联盟二区", Pinyin: "kalamanda klmd"},
	{ID: "hn19", Name: "皮城警备", Group: "电信", Alliance: "联盟三区", Pinyin: "pichengjingbei pcjb"},
	// 网通（7）
	{ID: "wt1", Name: "比尔吉沃特", Group: "网通", Alliance: "联盟四区", Pinyin: "bierjiwote bejwt"},
	{ID: "wt2", Name: "德玛西亚", Group: "网通", Alliance: "联盟五区", Pinyin: "demaxiya dmxy"},
	{ID: "wt3", Name: "弗雷尔卓德", Group: "网通", Alliance: "联盟四区", Pinyin: "fuleierzhuode flezd"},
	{ID: "wt4", Name: "无畏先锋", Group: "网通", Alliance: "联盟五区", Pinyin: "wuweixianfeng wwxf"},
	{ID: "wt5", Name: "恕瑞玛", Group: "网通", Alliance: "联盟五区", Pinyin: "shuruima srm"},
	{ID: "wt6", Name: "扭曲丛林", Group: "网通", Alliance: "联盟四区", Pinyin: "niuquconglin nqcl"},
	{ID: "wt7", Name: "巨龙之巢", Group: "网通", Alliance: "联盟五区", Pinyin: "julongzhichao jlzc"},
	// 教育网（1）
	{ID: "edu1", Name: "教育网专区", Group: "教育网", Alliance: "联盟一区", Pinyin: "jiaoyuwangzhuanqu jiaoyuwang jyw", Aliases: []string{"教育网"}},
	// 全网络（2）
	{ID: "bg1", Name: "男爵领域", Group: "全网络", Alliance: "联盟一区", Pinyin: "nanjuelingyu njly"},
	{ID: "bg2", Name: "峡谷之巅", Group: "全网络", Alliance: "独立大区", Pinyin: "xiaguzhidian xgzd"},
}

// all_quick_login_servers 返回 29 个经典物理大区的副本切片，避免调用方修改全局切片。
func all_quick_login_servers() []quick_login_server {
	out := make([]quick_login_server, len(quick_login_builtin_servers))
	for i, item := range quick_login_builtin_servers {
		if len(item.Aliases) > 0 {
			item.Aliases = append([]string(nil), item.Aliases...)
		}
		out[i] = item
	}
	return out
}

// find_quick_login_server 按大区 ID 查找目标大区定义。
func find_quick_login_server(server_id string) (quick_login_server, bool) {
	cleaned := strings.ToLower(strings.TrimSpace(server_id))
	if cleaned == "" {
		return quick_login_server{}, false
	}
	for _, item := range quick_login_builtin_servers {
		if item.ID == cleaned {
			return item, true
		}
	}
	return quick_login_server{}, false
}

// quick_login_server_match_names 返回该大区在 TCLS 界面上可能展示的全部名称（含别名）。
func quick_login_server_match_names(server quick_login_server) []string {
	names := make([]string, 0, 1+len(server.Aliases))
	if server.Name != "" {
		names = append(names, server.Name)
	}
	for _, alias := range server.Aliases {
		if alias != "" {
			names = append(names, alias)
		}
	}
	return names
}

// quick_login_server_tab_keywords 返回服务器列表切换分组 Tab 时依次尝试的分类关键词，
// 同时兼容经典网络分组（电信/网通/教育网/全网络）与跨区合并后的联盟大区 Tab。
func quick_login_server_tab_keywords(server quick_login_server) []string {
	keywords := make([]string, 0, 4)
	add_unique := func(val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		for _, existing := range keywords {
			if existing == val {
				return
			}
		}
		keywords = append(keywords, val)
	}
	switch server.Group {
	case "电信":
		add_unique("电信")
	case "网通":
		add_unique("网通")
	case "教育网":
		add_unique("教育网")
		add_unique("其他")
		add_unique("全网络")
	case "全网络":
		add_unique("全网络")
		add_unique("全区")
		add_unique("其他")
	}
	if server.Alliance != "" && server.Alliance != "独立大区" {
		add_unique(server.Alliance)
	}
	add_unique("全部")
	return keywords
}

// normalize_quick_login_ocr_text 去除空白、标点与不可见字符，并把 ASCII 转为小写，供 OCR 匹配使用。
func normalize_quick_login_ocr_text(raw string) string {
	var builder strings.Builder
	builder.Grow(len(raw))
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsControl(r) {
			continue
		}
		builder.WriteRune(unicode.ToLower(r))
	}
	return builder.String()
}

// rune_edit_distance 计算两个 rune 切片的 Levenshtein 编辑距离，用于容忍极轻微的单字 OCR 偏差。
func rune_edit_distance(left, right []rune) int {
	n, m := len(left), len(right)
	if n == 0 {
		return m
	}
	if m == 0 {
		return n
	}
	prev := make([]int, m+1)
	curr := make([]int, m+1)
	for j := 0; j <= m; j++ {
		prev[j] = j
	}
	for i := 1; i <= n; i++ {
		curr[0] = i
		for j := 1; j <= m; j++ {
			cost := 1
			if left[i-1] == right[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			best := del
			if ins < best {
				best = ins
			}
			if sub < best {
				best = sub
			}
			curr[j] = best
		}
		prev, curr = curr, prev
	}
	return prev[m]
}

// match_quick_login_server_text 将大区轮盘 ROI 的 OCR 文本匹配到 29 个内置大区之一。
// 匹配顺序：精确相等 → 最长子串命中 → 3 字及以上唯一编辑距离 <= 1 容错。
func match_quick_login_server_text(raw_text string) (quick_login_server, bool) {
	norm := normalize_quick_login_ocr_text(raw_text)
	if norm == "" {
		return quick_login_server{}, false
	}
	// 第一层：精确命中
	for _, item := range quick_login_builtin_servers {
		for _, candidate := range quick_login_server_match_names(item) {
			if norm == normalize_quick_login_ocr_text(candidate) {
				return item, true
			}
		}
	}
	// 第二层：最长子串命中（避免短别名覆盖长名）
	var best_sub quick_login_server
	best_sub_len := 0
	for _, item := range quick_login_builtin_servers {
		for _, candidate := range quick_login_server_match_names(item) {
			cand_norm := normalize_quick_login_ocr_text(candidate)
			if cand_norm != "" && strings.Contains(norm, cand_norm) && len([]rune(cand_norm)) > best_sub_len {
				best_sub = item
				best_sub_len = len([]rune(cand_norm))
			}
		}
	}
	if best_sub_len > 0 {
		return best_sub, true
	}
	// 第三层：仅针对 >= 3 个汉字的大区名做单字符编辑距离容错，且要求唯一命中
	norm_runes := []rune(norm)
	if len(norm_runes) < 3 || len(norm_runes) > 10 {
		return quick_login_server{}, false
	}
	var best_fuzzy quick_login_server
	fuzzy_hits := 0
	for _, item := range quick_login_builtin_servers {
		matched_item := false
		for _, candidate := range quick_login_server_match_names(item) {
			cand_runes := []rune(normalize_quick_login_ocr_text(candidate))
			if len(cand_runes) < 3 {
				continue
			}
			if rune_edit_distance(norm_runes, cand_runes) <= 1 {
				matched_item = true
				break
			}
		}
		if matched_item {
			best_fuzzy = item
			fuzzy_hits++
		}
	}
	if fuzzy_hits == 1 {
		return best_fuzzy, true
	}
	return quick_login_server{}, false
}
