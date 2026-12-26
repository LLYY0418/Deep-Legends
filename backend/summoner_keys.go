package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	summonerFlashModeFixed = "fixed"
	summonerFlashModePair  = "pair"
)

// summonerFlashPairOrder 定义「按搭配」模式的 10 个固定搭配项与首次继承顺序。
var summonerFlashPairOrder = []string{"14", "12", "7", "21", "1", "3", "6", "11", "32", "other"}

// summonerFlashExplicitPairKeys 标记显式搭配项集合；集合内未配置时按推荐，绝不回落到 "other"。
var summonerFlashExplicitPairKeys = map[string]bool{
	"14": true,
	"12": true,
	"7":  true,
	"21": true,
	"1":  true,
	"3":  true,
	"6":  true,
	"11": true,
	"32": true,
}

type summonerKeySettings struct {
	Keys            [2]string      `json:"keys"`
	FlashSlot       *int           `json:"flashSlot"`
	Mode            string         `json:"mode"`
	PairSlots       map[string]int `json:"pairSlots"`
	PairInitialized bool           `json:"pairInitialized"`
	loaded          bool
}

func normalizeSummonerFlashPairKey(raw string) (string, bool) {
	key := strings.TrimSpace(raw)
	if key == "39" {
		return "32", true
	}
	if key == "other" || summonerFlashExplicitPairKeys[key] {
		return key, true
	}
	return "", false
}

func normalizeSummonerKeySettings(k *summonerKeySettings) {
	if k == nil {
		return
	}
	if k.FlashSlot != nil && (*k.FlashSlot < 0 || *k.FlashSlot > 1) {
		k.FlashSlot = nil
	}
	if k.Mode != summonerFlashModeFixed && k.Mode != summonerFlashModePair {
		k.Mode = summonerFlashModeFixed
	}
	clean := make(map[string]int, len(k.PairSlots))
	// 先归一 "39" -> "32"，再写入其余显式键，确保显式 "32" 优先生效且不依赖 map 遍历顺序。
	if slot, ok := k.PairSlots["39"]; ok && (slot == 0 || slot == 1) {
		clean["32"] = slot
	}
	for rawKey, slot := range k.PairSlots {
		if rawKey == "39" || (slot != 0 && slot != 1) {
			continue
		}
		if key, ok := normalizeSummonerFlashPairKey(rawKey); ok {
			clean[key] = slot
		}
	}
	k.PairSlots = clean
}

// cloneSummonerKeySettings 深拷贝召唤师技能键位设置，避免并发读与持久化修改之间产生数据竞争。
func cloneSummonerKeySettings(src summonerKeySettings) summonerKeySettings {
	out := src
	if src.FlashSlot != nil {
		v := *src.FlashSlot
		out.FlashSlot = &v
	}
	out.PairSlots = make(map[string]int, len(src.PairSlots))
	for k, v := range src.PairSlots {
		out.PairSlots[k] = v
	}
	normalizeSummonerKeySettings(&out)
	return out
}

var summonerBindingPart = regexp.MustCompile(`\[([^\]]+)\]`)

func formatSummonerBinding(raw string) string {
	first := strings.Split(raw, ",")[0]
	parts := summonerBindingPart.FindAllStringSubmatch(first, -1)
	out := []string{}
	for _, p := range parts {
		v := strings.TrimSpace(p[1])
		switch strings.ToLower(v) {
		case "shift":
			v = "Shift"
		case "ctrl", "control":
			v = "Ctrl"
		case "alt":
			v = "Alt"
		default:
			v = strings.ToUpper(v)
		}
		if v != "" && v != "<UNBOUND>" {
			out = append(out, v)
		}
	}
	return strings.Join(out, "+")
}
func summonerKeysFromJSON(data []byte) [2]string {
	values := map[string]string{}
	var root any
	if json.Unmarshal(data, &root) != nil {
		return [2]string{}
	}
	var walk func(any, string)
	walk = func(node any, path string) {
		switch n := node.(type) {
		case map[string]any:
			name, _ := n["name"].(string)
			if name != "" {
				path += "." + name
			}
			if value, ok := n["value"].(string); ok {
				values[strings.ToLower(path)] = value
			}
			for key, value := range n {
				if key == "name" || key == "value" {
					continue
				}
				if str, ok := value.(string); ok {
					values[strings.ToLower(path+"."+key)] = str
				} else {
					walk(value, path+"."+key)
				}
			}
		case []any:
			for _, value := range n {
				walk(value, path)
			}
		}
	}
	walk(root, "")
	return summonerKeysFromValues(values)
}
func summonerKeysFromValues(values map[string]string) [2]string {
	out := [2]string{}
	for i, suffix := range []string{"1", "2"} {
		for _, event := range []string{"evtCastAvatarSpell", "evtSmartCastAvatarSpell", "evtSmartPlusSelfCastAvatarSpell", "evtNormalCastAvatarSpell"} {
			for key, value := range values {
				if strings.Contains(strings.ToLower(key), "gameevents") && strings.HasSuffix(strings.ToLower(key), strings.ToLower(event+suffix)) {
					if v := formatSummonerBinding(value); v != "" {
						if out[i] == "" {
							out[i] = v
						}
						if !strings.Contains(v, "+") {
							out[i] = v
							break
						}
					}
				}
			}
			if out[i] != "" && !strings.Contains(out[i], "+") {
				break
			}
		}
	}
	return out
}
func (a *app) loadSummonerKeysLocked() {
	k := &a.autoConfig.keys
	if k.loaded {
		normalizeSummonerKeySettings(k)
		return
	}
	if a.storage != nil {
		if data, err := os.ReadFile(filepath.Join(a.storage.root, "summoner-keys.json")); err == nil && len(data) < 16384 {
			_ = json.Unmarshal(data, k)
		}
	}
	k.loaded = true
	normalizeSummonerKeySettings(k)
}
func (a *app) saveSummonerKeysLocked() error {
	if a.storage == nil {
		return nil
	}
	normalizeSummonerKeySettings(&a.autoConfig.keys)
	data, _ := json.Marshal(a.autoConfig.keys)
	return atomicWriteFile(filepath.Join(a.storage.root, "summoner-keys.json"), data, 0600)
}
func (a *app) refreshSummonerKeys(ctx context.Context, client *LCUClient) {
	if client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var raw json.RawMessage
	keys := [2]string{}
	if client.RequestJSON(ctx, http.MethodGet, "/lol-game-settings/v1/input-settings", nil, &raw) == nil {
		keys = summonerKeysFromJSON(raw)
	}
	if keys[0] == "" || keys[1] == "" {
		if location, err := locateGameSettings(ctx, client); err == nil {
			for _, file := range gameSettingsCandidates(location) {
				if !strings.EqualFold(filepath.Base(file), "input.ini") || !settingsWatchNoSymlinks(location, file) {
					continue
				}
				if data, err := os.ReadFile(file); err == nil && len(data) <= 256<<10 {
					fallback := summonerKeysFromValues(allSettingsFromINI(data, false))
					for i := range keys {
						if keys[i] == "" {
							keys[i] = fallback[i]
						}
					}
				}
			}
		}
	}
	a.autoConfig.Lock()
	defer a.autoConfig.Unlock()
	a.loadSummonerKeysLocked()
	for i, key := range keys {
		if key != "" {
			a.autoConfig.keys.Keys[i] = key
		}
	}
	_ = a.saveSummonerKeysLocked()
}
func (a *app) handleSummonerKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		client, _, _ := a.gameplayClient()
		a.refreshSummonerKeys(r.Context(), client)
	}
	a.autoConfig.Lock()
	defer a.autoConfig.Unlock()
	a.loadSummonerKeysLocked()
	if r.Method == http.MethodPut {
		r.Body = http.MaxBytesReader(w, r.Body, autoConfigMaxBytes)
		var rawFields map[string]json.RawMessage
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&rawFields); err != nil || rawFields == nil {
			http.Error(w, "闪现位置无效", http.StatusBadRequest)
			return
		}
		// 仅允许已定义字段，防止拼写错误静默吞掉配置。
		for field := range rawFields {
			switch field {
			case "flashSlot", "mode", "pairSlots", "pairInitialized", "keys":
			default:
				http.Error(w, "闪现位置无效", http.StatusBadRequest)
				return
			}
		}
		next := cloneSummonerKeySettings(a.autoConfig.keys)
		prevMode := next.Mode
		hasExplicitPairSlots := false

		if raw, ok := rawFields["flashSlot"]; ok {
			var slot *int
			if err := json.Unmarshal(raw, &slot); err != nil || (slot != nil && (*slot < 0 || *slot > 1)) {
				http.Error(w, "闪现位置无效", http.StatusBadRequest)
				return
			}
			next.FlashSlot = slot
		}
		if raw, ok := rawFields["mode"]; ok {
			var mode string
			if err := json.Unmarshal(raw, &mode); err != nil || (mode != summonerFlashModeFixed && mode != summonerFlashModePair) {
				http.Error(w, "闪现模式无效", http.StatusBadRequest)
				return
			}
			next.Mode = mode
		}
		if raw, ok := rawFields["pairSlots"]; ok {
			trimmed := bytes.TrimSpace(raw)
			if !bytes.Equal(trimmed, []byte("null")) {
				var parsed map[string]*int
				if err := json.Unmarshal(trimmed, &parsed); err != nil {
					http.Error(w, "闪现搭配设置无效", http.StatusBadRequest)
					return
				}
				clean := make(map[string]int, len(parsed))
				// 先校验全部键和值，再按确定性顺序规范化（先 "39" 后其余键，显式 "32" 优先）。
				for rawKey, slot := range parsed {
					if _, validKey := normalizeSummonerFlashPairKey(rawKey); !validKey {
						http.Error(w, "闪现搭配技能无效", http.StatusBadRequest)
						return
					}
					if slot != nil && (*slot < 0 || *slot > 1) {
						http.Error(w, "闪现搭配位置无效", http.StatusBadRequest)
						return
					}
				}
				if slot, exists := parsed["39"]; exists && slot != nil {
					clean["32"] = *slot
				}
				for rawKey, slot := range parsed {
					if rawKey == "39" {
						continue
					}
					key, _ := normalizeSummonerFlashPairKey(rawKey)
					if slot == nil {
						delete(clean, key)
						continue
					}
					clean[key] = *slot
				}
				next.PairSlots = clean
				next.PairInitialized = true
				hasExplicitPairSlots = true
			}
		}
		if raw, ok := rawFields["keys"]; ok {
			var ignored [2]string
			if err := json.Unmarshal(raw, &ignored); err != nil {
				http.Error(w, "闪现位置无效", http.StatusBadRequest)
				return
			}
		}
		if raw, ok := rawFields["pairInitialized"]; ok {
			var initialized bool
			if err := json.Unmarshal(raw, &initialized); err != nil {
				http.Error(w, "闪现位置无效", http.StatusBadRequest)
				return
			}
			if !hasExplicitPairSlots && initialized {
				next.PairInitialized = true
			}
		}
		// 首次从 fixed 切到 pair 且未显式提供 pairSlots 时，将 10 个搭配项默认继承为原 flashSlot。
		if prevMode != summonerFlashModePair && next.Mode == summonerFlashModePair && !next.PairInitialized && !hasExplicitPairSlots && next.FlashSlot != nil {
			inherited := make(map[string]int, len(summonerFlashPairOrder))
			for _, key := range summonerFlashPairOrder {
				inherited[key] = *next.FlashSlot
			}
			next.PairSlots = inherited
			next.PairInitialized = true
		}

		old := cloneSummonerKeySettings(a.autoConfig.keys)
		a.autoConfig.keys = next
		if err := a.saveSummonerKeysLocked(); err != nil {
			a.autoConfig.keys = old
			http.Error(w, "保存失败", http.StatusInternalServerError)
			return
		}
	}
	respondJSON(w, a.autoConfig.keys)
}

func reorderFlashSpells(first, second int64, slot *int) (int64, int64) {
	if slot == nil || (first == 4) == (second == 4) {
		return first, second
	}
	partner := second
	if second == 4 {
		partner = first
	}
	if partner <= 0 || partner == 4 {
		return first, second
	}
	if (*slot == 0 && second == 4) || (*slot == 1 && first == 4) {
		return second, first
	}
	return first, second
}

// reorderFlashSpellsForSettings 按用户闪现位置配置（固定 D/F 或按搭配）重排召唤师技能顺序。
func reorderFlashSpellsForSettings(first, second int64, settings summonerKeySettings) (int64, int64) {
	if (first == 4) == (second == 4) {
		return first, second
	}
	partner := second
	if second == 4 {
		partner = first
	}
	if partner <= 0 || partner == 4 {
		return first, second
	}
	if settings.Mode != summonerFlashModePair {
		return reorderFlashSpells(first, second, settings.FlashSlot)
	}
	key := strconv.FormatInt(partner, 10)
	if partner == 39 {
		key = "32"
	}
	if summonerFlashExplicitPairKeys[key] {
		slot, ok := settings.PairSlots[key]
		if !ok && partner == 39 {
			slot, ok = settings.PairSlots["39"]
		}
		if !ok || (slot != 0 && slot != 1) {
			return first, second
		}
		return reorderFlashSpells(first, second, &slot)
	}
	slot, ok := settings.PairSlots["other"]
	if !ok || (slot != 0 && slot != 1) {
		return first, second
	}
	return reorderFlashSpells(first, second, &slot)
}
