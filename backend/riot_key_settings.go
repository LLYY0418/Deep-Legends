package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const riotUserKeyFile = "riot-user-key.dat"
const riotUserKeyStatePrefix = "deep-legends-riot-key-v1\n"

type persistedRiotKey struct {
	Key        string `json:"key"`
	Unverified bool   `json:"unverified"`
}

// Credentials never enter a response, diagnostic, cache key, or error string.
// An empty file remembers an explicit clear, so upgrade migration cannot undo it.
type riotKeyStore struct {
	mu               sync.Mutex
	store            *localStore
	key              string
	invalidKey       string
	rejected         bool
	exists           bool
	authUntil        time.Time
	authProbeDone    chan struct{}
	now              func() time.Time
	embeddedRejected bool
	networkFailures  int
	// 并发网络失败去重与递增停用状态（首次 30s、再次 60s、上限 5min，成功一次清零）。
	failure_epoch           uint64
	last_network_failure_at time.Time
	network_disable_count   int
	last_probe_at           time.Time
	probe_done              chan struct{}
	routeUntil              time.Time
	quotaWindowAt           time.Time
	probing                 bool
	unverified              bool
	migrationResult         string
	verified                func()
}

var riotUserKeys = &riotKeyStore{}

func loadRiotKeyStore(store *localStore) *riotKeyStore {
	s := &riotKeyStore{store: store}
	if store == nil {
		return s
	}
	path := filepath.Join(store.root, riotUserKeyFile)
	info, err := os.Lstat(path)
	if err != nil {
		return s
	}
	s.exists = true
	if !info.Mode().IsRegular() || info.Size() > 16384 {
		s.rejected = true
		return s
	}
	data, err := os.ReadFile(path)
	if err != nil {
		s.rejected = true
		return s
	}
	if len(data) == 0 {
		return s
	}
	plain, err := unprotectRiotUserKey(data)
	if err != nil {
		s.rejected = true
		return s
	}
	value := string(plain)
	if strings.HasPrefix(value, riotUserKeyStatePrefix) {
		var saved persistedRiotKey
		if json.Unmarshal([]byte(strings.TrimPrefix(value, riotUserKeyStatePrefix)), &saved) != nil || saved.Key == "" {
			s.rejected = true
			return s
		}
		s.key, s.unverified = saved.Key, saved.Unverified
	} else {
		// Existing installations stored only the protected credential.
		s.key = strings.TrimSpace(value)
	}
	_ = s.migrateEmbedded(nil)
	return s
}

func (s *riotKeyStore) authNowLocked() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// direct_network_cooldown_duration 计算直连网络连续停用的递增时长：首次 30 秒，再次 60 秒，之后最长 5 分钟。
func direct_network_cooldown_duration(disable_count int) time.Duration {
	switch {
	case disable_count <= 1:
		return 30 * time.Second
	case disable_count == 2:
		return 60 * time.Second
	default:
		return 5 * time.Minute
	}
}

// begin_direct_attempt 记录直连请求发起时的失败纪元与开始时刻，用于同一时段并发失败去重。
func (s *riotKeyStore) begin_direct_attempt() (uint64, time.Time) {
	if s == nil {
		return 0, time.Now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failure_epoch, s.authNowLocked()
}

// note_direct_network_success 在直连成功一次后立即清零网络失败计数、递增档位与网络冷却。
func (s *riotKeyStore) note_direct_network_success() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.networkFailures = 0
	s.network_disable_count = 0
	s.last_network_failure_at = time.Time{}
	cooling, reason, _ := embeddedRouteCooldownLocked(s, s.authNowLocked())
	if cooling && reason == riotRouteReasonNetwork {
		setEmbeddedRouteCooldownLocked(s, time.Time{}, "")
	}
}

// note_direct_network_failure 按「次」记录独立网络失败：开始时间早于上次失败记录时刻或同轮并发请求不再累加；满 3 次独立失败停用直连。
func (s *riotKeyStore) note_direct_network_failure(start_epoch uint64, started_at time.Time) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.authNowLocked()
	if start_epoch != s.failure_epoch || (!s.last_network_failure_at.IsZero() && started_at.Before(s.last_network_failure_at)) {
		return false
	}
	s.failure_epoch++
	s.last_network_failure_at = now
	s.networkFailures++
	if s.networkFailures >= 3 {
		s.network_disable_count++
		setEmbeddedRouteCooldownLocked(s, now.Add(direct_network_cooldown_duration(s.network_disable_count)), riotRouteReasonNetwork)
		return true
	}
	return false
}

// direct_credential_if_healthy 返回当前未处于 401/403/429/网络停用且可直接请求的直连凭据与来源。
func (s *riotKeyStore) direct_credential_if_healthy(now time.Time) (string, string, bool) {
	if s == nil {
		return "", "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.IsZero() {
		now = s.authNowLocked()
	}
	if value := strings.TrimSpace(os.Getenv("RIOT_API_KEY")); value != "" {
		if value == s.invalidKey {
			return "", "", false
		}
		return value, "env", true
	}
	if s.key != "" {
		if s.rejected || s.key == s.invalidKey {
			return "", "", false
		}
		return s.key, "user", true
	}
	if value := riotEmbeddedKey(); value != "" {
		if s.embeddedRejected && now.Before(s.authUntil) {
			return "", "", false
		}
		cooling, _, _ := embeddedRouteCooldownLocked(s, now)
		if cooling || s.networkFailures >= 3 || s.probing {
			return "", "", false
		}
		return value, "embedded", true
	}
	return "", "", false
}

// has_configured_direct_credential 判断当前是否配置了直连 Key（无论是否暂时处于网络停用或额度冷却）。
func (s *riotKeyStore) has_configured_direct_credential(now time.Time) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.IsZero() {
		now = s.authNowLocked()
	}
	if strings.TrimSpace(os.Getenv("RIOT_API_KEY")) != "" {
		return true
	}
	if s.key != "" && !s.rejected {
		return true
	}
	if riotEmbeddedKey() != "" && (!s.embeddedRejected || !now.Before(s.authUntil)) {
		return true
	}
	return false
}

func (s *riotKeyStore) effective() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effectiveLocked()
}

func (s *riotKeyStore) effectiveLocked() (string, string) {
	if value := strings.TrimSpace(os.Getenv("RIOT_API_KEY")); value != "" {
		return value, "env"
	}
	if s.key != "" {
		return s.key, "user"
	}
	if value := riotEmbeddedKey(); value != "" && (!s.embeddedRejected || !s.authNowLocked().Before(s.authUntil)) {
		return value, "embedded"
	}
	if len(configuredRiotRelays()) > 0 {
		return "", "relay"
	}
	return "", "none"
}

// One unpredictable salt for this process. Digests never leave memory.
var riotCredentialDiagnosticSalt = sync.OnceValue(func() [32]byte {
	var salt [32]byte
	if _, err := rand.Read(salt[:]); err != nil {
		panic("credential diagnostic entropy unavailable")
	}
	return salt
})

func riotSameCredentialDiagnostic(key, embedded, source string) map[string]any {
	if source != "env" && source != "user" && source != "embedded" && source != "relay" {
		return nil
	}
	salt := riotCredentialDiagnosticSalt()
	digest := func(value string) []byte {
		h := hmac.New(sha256.New, salt[:])
		h.Write([]byte(value))
		return h.Sum(nil)
	}
	same := key != "" && embedded != "" && subtle.ConstantTimeCompare(digest(key), digest(embedded)) == 1
	return map[string]any{"event": "same_credential", "same_credential": same, "source": source}
}

func riotKeySource() string { _, source := riotUserKeys.effective(); return source }
func riotActiveKeyInvalid() bool {
	key, _ := riotUserKeys.effective()
	riotUserKeys.mu.Lock()
	defer riotUserKeys.mu.Unlock()
	return key != "" && key == riotUserKeys.invalidKey
}
func riotKeyState() string {
	key, source := riotUserKeys.effective()
	riotUserKeys.mu.Lock()
	defer riotUserKeys.mu.Unlock()
	if riotUserKeys.embeddedRejected && riotUserKeys.authNowLocked().Before(riotUserKeys.authUntil) && (source == "embedded" || source == "relay" || source == "none") {
		return "cooldown"
	}
	if riotUserKeys.rejected || key != "" && key == riotUserKeys.invalidKey {
		return "invalid"
	}
	if key == "" && source != "relay" {
		return "unconfigured"
	}
	if source == "user" && riotUserKeys.unverified {
		return "unverified"
	}
	return "configured"
}

func (s *riotKeyStore) observe(key string, status int) {
	s.mu.Lock()
	current, source := s.effectiveLocked()
	if key == "" || current != key {
		s.mu.Unlock()
		return
	}
	wasUnverified := source == "user" && s.unverified
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		s.invalidKey = key
	}
	if status == http.StatusOK && wasUnverified {
		// Keep the credential and its verification state in one atomic,
		// protected payload. A late response cannot certify a replacement key.
		_ = s.writeStateLocked(key, false)
		s.unverified = false
	}
	if status == http.StatusOK && s.invalidKey == key {
		s.invalidKey = ""
	}
	notify := wasUnverified && status == http.StatusOK
	callback := s.verified
	s.mu.Unlock()
	if notify && callback != nil {
		callback()
	}
}

func (s *riotKeyStore) writeLocked(key string) error {
	return s.writeStateLocked(key, false)
}

func (s *riotKeyStore) writeStateLocked(key string, unverified bool) error {
	if s.store == nil {
		return errors.New("本地存储不可用")
	}
	var data []byte
	var err error
	if key != "" {
		plain, _ := json.Marshal(persistedRiotKey{Key: key, Unverified: unverified})
		data, err = protectRiotUserKey(append([]byte(riotUserKeyStatePrefix), plain...))
		if err != nil {
			return errors.New("Riot Key 保存失败")
		}
	}
	if err = writeLocalStoreFile(s.store, riotUserKeyFile, data); err != nil {
		return errors.New("Riot Key 保存失败")
	}
	s.key, s.exists, s.rejected, s.invalidKey = key, true, false, ""
	s.unverified = key != "" && unverified
	return nil
}

func (s *riotKeyStore) save(ctx context.Context, client *http.Client, key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 512 || strings.ContainsAny(key, "\r\n\x00") {
		return "", errors.New("请输入有效的 Riot Key")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://kr.api.riotgames.com/lol/status/v4/platform-data", nil)
	if err != nil {
		return "", errors.New("Riot Key 验证失败")
	}
	request.Header.Set("X-Riot-Token", key)
	validationClient := *client
	validationClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, requestErr := validationClient.Do(request)
	result := "ok"
	if requestErr != nil {
		result = "network_error"
	}
	if response != nil {
		response.Body.Close()
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			s.mu.Lock()
			s.rejected = true
			s.mu.Unlock()
			return "invalid", nil
		}
		if response.StatusCode != http.StatusOK {
			result = "network_error"
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.writeStateLocked(key, result == "network_error")
	return result, err
}

func (s *riotKeyStore) migrateEmbedded(record func(map[string]any)) error {
	s.mu.Lock()
	result := "skipped_no_embedded"
	if s.migrationResult != "" {
		result = s.migrationResult
	}
	var err error
	if s.exists {
		result = "skipped_exists"
	}
	if embedded := riotEmbeddedKey(); embedded != "" && s.key != "" && subtle.ConstantTimeCompare([]byte(s.key), []byte(embedded)) == 1 {
		err = os.Remove(filepath.Join(s.store.root, riotUserKeyFile))
		if err == nil || os.IsNotExist(err) {
			s.key = ""
			s.exists = false
			s.rejected = false
			s.unverified = false
			result = "dropped_builtin_copy"
			s.migrationResult = result
			err = nil
		} else {
			result = "failed"
		}
	}
	s.mu.Unlock()
	if record != nil {
		record(map[string]any{"event": "riot_key_migrated", "result": result})
	}
	return err
}

func (a *app) handleRiotKeySettings(w http.ResponseWriter, r *http.Request) {
	result := ""
	priorScope := riotCredentialScope(r.Context())
	var err error
	switch r.Method {
	case http.MethodPost:
		var input struct {
			Key string `json:"key"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil {
			http.Error(w, "Riot Key 请求无效", http.StatusBadRequest)
			return
		}
		result, err = riotUserKeys.save(r.Context(), a.championDataProvider().httpClient(), input.Key)
		if result != "" {
			a.recordDiagnostic(map[string]any{"event": "riot_key_saved", "result": result, "hasUserKey": riotHasUserKey()})
		}
	case http.MethodDelete:
		riotUserKeys.mu.Lock()
		err = riotUserKeys.writeLocked("")
		riotUserKeys.mu.Unlock()
	case http.MethodGet:
	default:
		http.Error(w, "方法不支持", http.StatusMethodNotAllowed)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Method != http.MethodGet && result != "invalid" {
		same := priorScope == riotCredentialScope(r.Context())
		if !same {
			a.clearRiotCredentialFailures()
		}
		a.recordDiagnostic(map[string]any{"event": "riot_credential_switch", "same_credential": same})
		a.broadcastEvent("riot-key-updated")
	}
	respondJSON(w, map[string]any{"status": riotKeyState(), "source": riotKeySource(), "result": result, "hasUserKey": riotHasUserKey()})
}

func (a *app) clearRiotCredentialFailures() {
	if p := a.riot; p != nil {
		p.accountMu.Lock()
		p.accountCache = make(map[string]riotAccountCacheEntry)
		p.accountFlights = make(map[string]*riotAccountFlight)
		p.accountMu.Unlock()
		p.specialistMu.Lock()
		p.specialistCache = make(map[string]specialistRuneCacheEntry)
		p.specialistFlights = make(map[string]*specialistRuneFlight)
		p.specialistRecent = make(map[string]specialistRecentSummaryCacheEntry)
		p.specialist_ranked_ids = make(map[string]specialist_ranked_ids_cache_entry)
		targets := p.specialistTargets
		p.specialistTargets = make(map[string]*specialistTargetState)
		p.specialistMu.Unlock()
		// 旧 Key 的等待状态、续扫位置和自动续扫定时器一并作废，新 Key 从头取数。
		for _, target := range targets {
			if target == nil {
				continue
			}
			target.mu.Lock()
			target.retired = true
			target.cancelPendingLocked()
			target.mu.Unlock()
		}
	}
}

func riotHasUserKey() bool {
	riotUserKeys.mu.Lock()
	defer riotUserKeys.mu.Unlock()
	return riotUserKeys.key != ""
}
