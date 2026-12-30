package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
)

const uiPreferencesLimit = 128 << 10

var uiPreferenceKey = regexp.MustCompile(`^lol-loot-[a-z0-9-]{1,64}$`)

// MayhemAssistSettings 保存海斗助手总开关与各子开关的持久化设置。
type MayhemAssistSettings struct {
	Enabled           bool `json:"enabled"`
	AugmentCards      bool `json:"augmentCards"`
	RecommendBadge    bool `json:"recommendBadge"`
	StyleFitHint      bool `json:"styleFitHint"`
	ChampSelectRoster bool `json:"champSelectRoster"`
	ChampSelectPanel  bool `json:"champSelectPanel"`
	LiveStyles        bool `json:"liveStyles"`
	AutoWriteItemSets bool `json:"autoWriteItemSets"`
}

// defaultMayhemAssistSettings 返回海斗助手的默认开关值。
func defaultMayhemAssistSettings() MayhemAssistSettings {
	return MayhemAssistSettings{
		Enabled:           true,
		AugmentCards:      true,
		RecommendBadge:    true,
		StyleFitHint:      true,
		ChampSelectRoster: true,
		ChampSelectPanel:  true,
		LiveStyles:        true,
		AutoWriteItemSets: false,
	}
}

// Effective 判断指定海斗助手子开关是否生效；总开关关闭或未知 key 一律返回 false。
func (s MayhemAssistSettings) Effective(key string) bool {
	if !s.Enabled {
		return false
	}
	switch key {
	case "augmentCards":
		return s.AugmentCards
	case "recommendBadge":
		return s.RecommendBadge
	case "styleFitHint":
		return s.StyleFitHint
	case "champSelectRoster":
		return s.ChampSelectRoster
	case "champSelectPanel":
		return s.ChampSelectPanel
	case "liveStyles":
		return s.LiveStyles
	case "autoWriteItemSets":
		return s.AutoWriteItemSets
	default:
		return false
	}
}

func decodeMayhemAssistPatch(raw json.RawMessage, base MayhemAssistSettings) (MayhemAssistSettings, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return MayhemAssistSettings{}, errors.New("invalid mayhemAssist settings")
	}
	next := base
	d := json.NewDecoder(bytes.NewReader(trimmed))
	d.DisallowUnknownFields()
	var extra any
	if d.Decode(&next) != nil || d.Decode(&extra) != io.EOF {
		return MayhemAssistSettings{}, errors.New("invalid mayhemAssist settings")
	}
	return next, nil
}

func validUIPreference(key, value string) bool {
	return (uiPreferenceKey.MatchString(key) && !strings.HasPrefix(key, "lol-loot-demo") || key == "deep-legends-announcements-read-v1" || key == "deep-legends-announcements-dismissed-v1") && len(value) <= 8192
}

// SpellTimerSettings 保存敌方技能计时与 Tab 装备价值开关的持久化设置（默认关闭，不进备份恢复）。
type SpellTimerSettings struct {
	Enabled   bool `json:"enabled"`
	Equipment bool `json:"equipment"`
}

func defaultSpellTimerSettings() SpellTimerSettings {
	return SpellTimerSettings{Enabled: false, Equipment: false}
}

type uiPreferences struct {
	Schema       int                  `json:"schema"`
	Values       map[string]string    `json:"values"`
	MayhemAssist MayhemAssistSettings `json:"mayhemAssist"`
	SpellTimer   SpellTimerSettings   `json:"spellTimer"`
}

func (s *localStore) readUIPreferencesWithMetaLocked() (uiPreferences, bool, error) {
	value := uiPreferences{
		Schema:       1,
		Values:       map[string]string{},
		MayhemAssist: defaultMayhemAssistSettings(),
		SpellTimer:   defaultSpellTimerSettings(),
	}
	raw, err := readLocalStoreFile(s, "ui-preferences.json")
	if errors.Is(err, os.ErrNotExist) {
		return value, false, nil
	}
	if err != nil {
		return value, false, err
	}
	var topKeys map[string]json.RawMessage
	if len(raw) > uiPreferencesLimit || json.Unmarshal(raw, &topKeys) != nil || json.Unmarshal(raw, &value) != nil || value.Schema != 1 || len(value.Values) > 256 {
		return uiPreferences{}, false, errors.New("invalid UI preferences")
	}
	for key, v := range value.Values {
		if !validUIPreference(key, v) {
			return uiPreferences{}, false, errors.New("invalid UI preference")
		}
	}
	if value.Values == nil {
		value.Values = map[string]string{}
	}
	_, hasMayhem := topKeys["mayhemAssist"]
	return value, hasMayhem, nil
}

func (s *localStore) readUIPreferencesLocked() (uiPreferences, error) {
	value, _, err := s.readUIPreferencesWithMetaLocked()
	return value, err
}

var (
	// mayhemAssistCache 按 *localStore 缓存海斗助手开关，避免高频轮询与事件重复同步读盘。
	mayhemAssistCacheMu sync.RWMutex
	mayhemAssistCache   = map[*localStore]MayhemAssistSettings{}
)

func getCachedMayhemAssistSettings(s *localStore) (MayhemAssistSettings, bool) {
	if s == nil {
		return defaultMayhemAssistSettings(), true
	}
	mayhemAssistCacheMu.RLock()
	settings, ok := mayhemAssistCache[s]
	mayhemAssistCacheMu.RUnlock()
	return settings, ok
}

func setCachedMayhemAssistSettings(s *localStore, settings MayhemAssistSettings) {
	if s == nil {
		return
	}
	mayhemAssistCacheMu.Lock()
	if len(mayhemAssistCache) >= 128 {
		if _, exists := mayhemAssistCache[s]; !exists {
			mayhemAssistCache = map[*localStore]MayhemAssistSettings{}
		}
	}
	mayhemAssistCache[s] = settings
	mayhemAssistCacheMu.Unlock()
}

func (s *localStore) writeUIPreferencesLocked(value uiPreferences) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(raw) > uiPreferencesLimit || len(value.Values) > 256 {
		return errors.New("preferences limit")
	}
	if err := writeLocalStoreFile(s, "ui-preferences.json", raw); err != nil {
		return err
	}
	setCachedMayhemAssistSettings(s, value.MayhemAssist)
	return nil
}

// mayhemAssistSettings 优先从内存缓存读取海斗助手设置，未命中时懒加载磁盘并缓存，异常或无存储时回退默认值。
func (s *localStore) mayhemAssistSettings() MayhemAssistSettings {
	if s == nil {
		return defaultMayhemAssistSettings()
	}
	if cached, ok := getCachedMayhemAssistSettings(s); ok {
		return cached
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cached, ok := getCachedMayhemAssistSettings(s); ok {
		return cached
	}
	value, err := s.readUIPreferencesLocked()
	if err != nil {
		defaults := defaultMayhemAssistSettings()
		setCachedMayhemAssistSettings(s, defaults)
		return defaults
	}
	setCachedMayhemAssistSettings(s, value.MayhemAssist)
	return value.MayhemAssist
}

// mayhemAssistSettings 返回当前应用的海斗助手开关配置。
func (a *app) mayhemAssistSettings() MayhemAssistSettings {
	if a == nil {
		return defaultMayhemAssistSettings()
	}
	return a.storage.mayhemAssistSettings()
}

// mayhemAssistEnabled 判断指定海斗助手子开关当前是否生效。
func (a *app) mayhemAssistEnabled(key string) bool {
	return a.mayhemAssistSettings().Effective(key)
}

// spellTimerSettings 读取敌方技能计时设置；旧文件缺少该字段或出错时默认关闭。
func (s *localStore) spellTimerSettings() SpellTimerSettings {
	if s == nil {
		return defaultSpellTimerSettings()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	value, err := s.readUIPreferencesLocked()
	if err != nil {
		return defaultSpellTimerSettings()
	}
	return value.SpellTimer
}

// setSpellTimerEnabled 仅更新 spellTimer.enabled，不改动 values、mayhemAssist 与 equipment。
func (s *localStore) setSpellTimerEnabled(enabled bool) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	value, err := s.readUIPreferencesLocked()
	if err != nil {
		return err
	}
	value.SpellTimer.Enabled = enabled
	return s.writeUIPreferencesLocked(value)
}

// setSpellTimerEquipment 仅更新 spellTimer.equipment，不改动 values、mayhemAssist 与 enabled。
func (s *localStore) setSpellTimerEquipment(enabled bool) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	value, err := s.readUIPreferencesLocked()
	if err != nil {
		return err
	}
	value.SpellTimer.Equipment = enabled
	return s.writeUIPreferencesLocked(value)
}

func (a *app) handleUIPreferences(w http.ResponseWriter, r *http.Request) {
	if a.storage == nil {
		http.Error(w, "本地偏好暂不可用", 503)
		return
	}
	var req struct {
		Mode         string             `json:"mode"`
		Values       map[string]*string `json:"values"`
		MayhemAssist json.RawMessage    `json:"mayhemAssist"`
	}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, uiPreferencesLimit)
		defer r.Body.Close()
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		var extra any
		if d.Decode(&req) != nil || d.Decode(&extra) != io.EOF || (req.Mode != "update" && req.Mode != "migrate") || len(req.Values) > 256 {
			http.Error(w, "invalid preferences", 400)
			return
		}
		for k, v := range req.Values {
			if !validUIPreference(k, "") || v != nil && !validUIPreference(k, *v) {
				http.Error(w, "invalid preference", 400)
				return
			}
		}
		if len(req.MayhemAssist) > 0 {
			if _, err := decodeMayhemAssistPatch(req.MayhemAssist, defaultMayhemAssistSettings()); err != nil {
				http.Error(w, "invalid preferences", 400)
				return
			}
		}
	}
	s := a.storage
	var value uiPreferences
	var mayhemChanged bool
	statusCode := 0
	statusMsg := ""
	func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		var hasMayhem bool
		var err error
		value, hasMayhem, err = s.readUIPreferencesWithMetaLocked()
		if err != nil {
			statusCode, statusMsg = 500, "本地偏好读取失败"
			return
		}
		if r.Method != http.MethodPost {
			setCachedMayhemAssistSettings(s, value.MayhemAssist)
		}
		if r.Method == http.MethodPost {
			prevMayhem := value.MayhemAssist
			for k, v := range req.Values {
				if _, exists := value.Values[k]; req.Mode == "migrate" && exists {
					continue
				}
				if v == nil {
					delete(value.Values, k)
				} else {
					value.Values[k] = *v
				}
			}
			if len(req.MayhemAssist) > 0 && (req.Mode == "update" || !hasMayhem) {
				nextMayhem, err := decodeMayhemAssistPatch(req.MayhemAssist, value.MayhemAssist)
				if err != nil {
					statusCode, statusMsg = 400, "invalid preferences"
					return
				}
				value.MayhemAssist = nextMayhem
			}
			if len(value.Values) > 256 {
				statusCode, statusMsg = 400, "preferences limit"
				return
			}
			if err := s.writeUIPreferencesLocked(value); err != nil {
				if err.Error() == "preferences limit" {
					statusCode, statusMsg = 400, "preferences limit"
				} else {
					statusCode, statusMsg = 500, "本地偏好保存失败"
				}
				return
			}
			mayhemChanged = value.MayhemAssist != prevMayhem
		}
	}()
	if statusCode != 0 {
		http.Error(w, statusMsg, statusCode)
		return
	}
	if mayhemChanged {
		payload, _ := json.Marshal(struct {
			Type         string               `json:"type"`
			MayhemAssist MayhemAssistSettings `json:"mayhemAssist"`
		}{
			Type:         "mayhem-assist-changed",
			MayhemAssist: value.MayhemAssist,
		})
		a.broadcastEvent(string(payload))
	}
	w.Header().Set("Cache-Control", "no-store")
	respondJSON(w, value)
}
