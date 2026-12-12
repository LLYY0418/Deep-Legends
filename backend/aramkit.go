package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const aramkitDataCN = "data.aramkit.cn"
const aramkitDataCOM = "data.aramkit.com"

// aramkitRetryBackoffDuration 是单个 ARAMKit 路径上游失败后的本地冷却时长。
const aramkitRetryBackoffDuration = 2 * time.Minute

// errARAMKitRetryBackoff 标识请求因命中 ARAMKit 本地冷却窗口被跳过，未实际访问上游。
var errARAMKitRetryBackoff = errors.New("ARAMKit retry backoff")

// aramkitRetryBackoffError 携带本次冷却窗口的截止时刻，供调用方按剩余冷却时长安排重试。
type aramkitRetryBackoffError struct {
	until time.Time
}

func (e *aramkitRetryBackoffError) Error() string {
	return errARAMKitRetryBackoff.Error()
}

func (e *aramkitRetryBackoffError) Unwrap() error {
	return errARAMKitRetryBackoff
}

type aramkitVersion struct {
	Version      string `json:"version"`
	DataPath     string `json:"dataPath"`
	ResourcePath string `json:"resourcePath"`
	DataDate     string `json:"dataDate"`
	AllMatches   int    `json:"allMatches"`
}
type aramkitVersions struct {
	Latest   string           `json:"latest"`
	Versions []aramkitVersion `json:"versions"`
}
type aramkitVersionCache struct {
	Payload        aramkitVersions
	ETag, Modified string
}
type aramkitClient struct {
	provider       *championProvider
	mu             sync.Mutex
	slots          chan struct{}
	flights        map[string]chan struct{}
	memory         map[string][]byte
	singleAugments map[string]map[int]aramkitSingleAugmentBuild
	teamDistCache  map[string]*mayhemTeamDistribution
	retry          map[string]time.Time
	now            func() time.Time
	dir            string
	readFile       func(string) ([]byte, error)
	versions       aramkitVersionCache
	caseDiffPaths  map[string]bool
	checked        time.Time
}

func (p *championProvider) aramkitClient() *aramkitClient {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.aramkit == nil {
		dir := ""
		if p.cache != nil {
			dir = filepath.Join(p.cache.dir, "aramkit")
		}
		p.aramkit = &aramkitClient{provider: p, slots: make(chan struct{}, 2), flights: map[string]chan struct{}{}, memory: map[string][]byte{}, retry: map[string]time.Time{}, dir: dir, readFile: os.ReadFile}
		if dir != "" {
			if b, e := os.ReadFile(filepath.Join(dir, "versions-cache.json")); e == nil {
				_ = json.Unmarshal(b, &p.aramkit.versions)
			}
		}
	}
	return p.aramkit
}
func (c *aramkitClient) clockNow() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *aramkitClient) diagnostic(event string, fields map[string]any) {
	if c.provider.diag != nil {
		fields["event"] = event
		c.provider.diag(fields)
	}
}
func (c *aramkitClient) persist(name string, b []byte) {
	if c.dir == "" {
		return
	}
	target := filepath.Join(c.dir, filepath.FromSlash(name))
	if os.MkdirAll(filepath.Dir(target), 0700) != nil {
		return
	}
	f, e := os.CreateTemp(filepath.Dir(target), ".write-*")
	if e != nil {
		return
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, e = f.Write(b); e != nil {
		f.Close()
		return
	}
	if f.Close() == nil {
		_ = os.Rename(tmp, target)
	}
}
func (c *aramkitClient) request(ctx context.Context, requestPath string, conditional *aramkitVersionCache) ([]byte, http.Header, int, error) {
	if !c.provider.featureGates.enabled(featureGateAramkit) {
		return nil, nil, 0, errors.New("ARAMKit source disabled")
	}
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return nil, nil, 0, ctx.Err()
	}
	var last error
	lastStatus := 0
	for _, host := range []string{aramkitDataCN, aramkitDataCOM} {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/"+requestPath, nil)
		if e != nil {
			return nil, nil, 0, e
		}
		req.Header.Set("User-Agent", "Deep-Legends/"+version)
		if strings.HasPrefix(requestPath, "assets/") {
			req.Header.Set("Accept", "image/webp,image/*")
		} else {
			req.Header.Set("Accept", "application/json")
		}
		if conditional != nil {
			req.Header.Set("If-None-Match", conditional.ETag)
			req.Header.Set("If-Modified-Since", conditional.Modified)
		}
		c.provider.clientMu.RLock()
		client := c.provider.client
		c.provider.clientMu.RUnlock()
		resp, e := client.Do(req)
		if e != nil {
			last = e
			lastStatus = 0
			// 请求被调用方主动取消（context.Canceled）时立即结束，不回退另一域名也不记失败日志；
			// 若底层 transport 未包装 context.Canceled，统一返回 ctx.Err() 避免污染重试退避。
			if isCancellation(e) || isCancellation(ctx.Err()) {
				if !isCancellation(e) && isCancellation(ctx.Err()) {
					return nil, nil, 0, ctx.Err()
				}
				return nil, nil, 0, last
			}
			continue
		}
		if resp.StatusCode == 304 {
			resp.Body.Close()
			return nil, resp.Header, 304, nil
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			lastStatus = resp.StatusCode
			last = fmt.Errorf("ARAMKit HTTP %d", resp.StatusCode)
			continue
		}
		// 单英雄条件出装文件（*-single-augments.json）实测 4–8MB，留足 16MB 防止热门英雄超限。
		limit := int64(8 << 20)
		if strings.HasSuffix(requestPath, "-single-augments.json") {
			limit = 16 << 20
		}
		b, e := readLimited(resp.Body, limit)
		resp.Body.Close()
		if e != nil {
			last = e
			lastStatus = 0
			if isCancellation(e) || isCancellation(ctx.Err()) {
				if !isCancellation(e) && isCancellation(ctx.Err()) {
					return nil, nil, 0, ctx.Err()
				}
				return nil, nil, 0, last
			}
			continue
		}
		if !json.Valid(b) && !strings.HasPrefix(requestPath, "assets/") {
			lastStatus = 0
			last = errors.New("ARAMKit invalid JSON")
			continue
		}
		return b, resp.Header, 200, nil
	}
	// 仅真实读取失败（网络错误/超时/非 200/非法 JSON 等）记录 aramkit_read_failed，主动取消不记误报。
	if !isCancellation(last) && !isCancellation(ctx.Err()) {
		c.diagnostic("aramkit_read_failed", map[string]any{"path": requestPath, "count": 1, "error_kind": aramkitReadErrorKind(last, lastStatus)})
	}
	return nil, nil, 0, last
}

// aramkitReadErrorKind 将 ARAMKit 请求的最终失败归类为清晰的错误类型，避免 HTTP 状态码落入笼统的 other。
func aramkitReadErrorKind(err error, status int) string {
	if status > 0 {
		return fmt.Sprintf("http-%d", status)
	}
	if err != nil && err.Error() == "ARAMKit invalid JSON" {
		return "invalid-json"
	}
	return diagnosticErrorKind(err)
}
func safeARAMKitPath(p string) bool {
	return p != "" && !strings.HasPrefix(p, "/") && !strings.ContainsAny(p, "\\?#") && path.Clean(p) == p && !strings.Contains(p, "..")
}
func (c *aramkitClient) immutable(ctx context.Context, p string) ([]byte, error) {
	return c.immutableCached(ctx, p, true)
}

// immutableCached 读取按 dataPath 不可变的 ARAMKit 文件，优先命中内存与磁盘缓存；
// keepMemory=false 用于单英雄大文件（single-augments），只落磁盘缓存而不在 c.memory 常驻原始字节。
func (c *aramkitClient) immutableCached(ctx context.Context, p string, keepMemory bool) ([]byte, error) {
	if !safeARAMKitPath(p) {
		return nil, errors.New("invalid ARAMKit path")
	}
	for {
		c.mu.Lock()
		if keepMemory {
			if b, ok := c.memory[p]; ok {
				c.mu.Unlock()
				return b, nil
			}
		}
		if done := c.flights[p]; done != nil {
			c.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		retryUntil := c.retry[p]
		backoff := c.clockNow().Before(retryUntil)
		done := make(chan struct{})
		c.flights[p] = done
		c.mu.Unlock()
		var b []byte
		var e error
		fresh := false
		reader := c.readFile
		if reader == nil {
			reader = os.ReadFile
		}
		if c.dir != "" {
			b, e = reader(filepath.Join(c.dir, filepath.FromSlash(p)))
		}
		if e != nil || len(b) == 0 || strings.HasSuffix(p, ".json") && !json.Valid(b) {
			if backoff {
				e = &aramkitRetryBackoffError{until: retryUntil}
			} else {
				fresh = true
				b, _, _, e = c.request(ctx, p, nil)
			}
		} else {
			e = nil
		}

		if e == nil && fresh {
			c.persist(p, b)
		}
		c.mu.Lock()
		if e == nil {
			if keepMemory {
				c.memory[p] = b
			}
		} else if !backoff && !isCancellation(e) && !isCancellation(ctx.Err()) && c.provider.featureGates.enabled(featureGateAramkit) {
			c.retry[p] = c.clockNow().Add(aramkitRetryBackoffDuration)
		}
		delete(c.flights, p)
		close(done)
		c.mu.Unlock()
		return b, e
	}
}
func (c *aramkitClient) current(ctx context.Context) (aramkitVersion, error) {
	// Versions are mutable; serialize refreshes independently of immutable file reads.
	for {
		c.mu.Lock()
		now := c.clockNow()
		if !c.checked.IsZero() && now.Sub(c.checked) < 3*time.Hour && c.versions.Payload.Latest != "" {
			v := c.versions.Payload
			c.mu.Unlock()
			return selectARAMKitVersion(v)
		}
		if done := c.flights["versions"]; done != nil {
			c.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return aramkitVersion{}, ctx.Err()
			}
		}
		if retryUntil := c.retry["versions"]; now.Before(retryUntil) {
			v := c.versions.Payload
			c.mu.Unlock()
			if selected, err := selectARAMKitVersion(v); err == nil {
				return selected, nil
			}
			return aramkitVersion{}, &aramkitRetryBackoffError{until: retryUntil}
		}
		done := make(chan struct{})
		c.flights["versions"] = done
		old := c.versions
		c.mu.Unlock()
		b, h, status, e := c.request(ctx, "data/versions.json", &old)
		next := old
		if e == nil && status == 200 {
			next.Payload = aramkitVersions{}
			e = json.Unmarshal(b, &next.Payload)
			if e == nil {
				_, e = selectARAMKitVersion(next.Payload)
			}
			next.ETag = h.Get("ETag")
			next.Modified = h.Get("Last-Modified")
		}
		if e == nil {
			if saved, err := json.Marshal(next); err == nil {
				c.persist("versions-cache.json", saved)
			}
		}
		c.mu.Lock()
		if e == nil {
			c.versions = next
			c.checked = c.clockNow()
		} else if !isCancellation(e) && c.provider.featureGates.enabled(featureGateAramkit) {
			c.retry["versions"] = c.clockNow().Add(aramkitRetryBackoffDuration)
		}
		v := c.versions.Payload
		delete(c.flights, "versions")
		close(done)
		c.mu.Unlock()
		if selected, err := selectARAMKitVersion(v); err == nil {
			return selected, nil
		}
		if e == nil {
			e = errors.New("ARAMKit versions unavailable")
		}
		return aramkitVersion{}, e
	}
}
func selectARAMKitVersion(v aramkitVersions) (aramkitVersion, error) {
	for _, r := range v.Versions {
		if r.Version == v.Latest && aramkitPatch(r.Version) != "" && strings.HasPrefix(r.DataPath, "data/") && strings.HasPrefix(r.ResourcePath, "resources/") && safeARAMKitPath(r.DataPath) && safeARAMKitPath(r.ResourcePath) {
			return r, nil
		}
	}
	return aramkitVersion{}, errors.New("ARAMKit versions changed")
}
func aramkitPatch(v string) string {
	parts := strings.Split(v, ".")
	if len(parts) != 2 {
		return ""
	}
	major, e := strconv.Atoi(parts[0])
	minor, e2 := strconv.Atoi(parts[1])
	if e != nil || e2 != nil || major < 10 || major > 19 || minor < 1 || minor > 30 {
		return ""
	}
	return fmt.Sprintf("%d.%d", major+10, minor)
}

type aramkitStat struct {
	ID              int     `json:"id"`
	ChampionID      int     `json:"championId"`
	Rank            int     `json:"rank"`
	Tier            string  `json:"tier"`
	SampleCount     int     `json:"sampleCount"`
	WinRate         float64 `json:"winRate"`
	PickRate        float64 `json:"pickRate"`
	BlueWinRate     float64 `json:"blueWinRate"`
	RedWinRate      float64 `json:"redWinRate"`
	ChampionWinRate float64 `json:"championWinRate"`
	AvailableStages []int   `json:"availableStages"`
	StageAgnostic   bool    `json:"stageAgnostic"`
}
type aramkitTable struct {
	All    []aramkitStat            `json:"all"`
	Stages map[string][]aramkitStat `json:"stages"`
}
type aramkitTooltip struct {
	Blocks []struct {
		Spans []struct{ Type, Text, Label string } `json:"spans"`
	} `json:"blocks"`
}

func (t aramkitTooltip) text() string {
	var lines []string
	for _, b := range t.Blocks {
		var s strings.Builder
		for _, v := range b.Spans {
			if v.Type == "text" {
				s.WriteString(v.Text)
			} else if v.Type == "icon" {
				s.WriteString(v.Label)
			}
		}
		if s.Len() > 0 {
			lines = append(lines, s.String())
		}
	}
	return strings.Join(lines, "\n")
}

type aramkitModifier struct {
	Key   string  `json:"key"`
	Unit  string  `json:"unit"`
	Value float64 `json:"value"`
}
type aramkitAbilityChange struct {
	Ability     string   `json:"ability"`
	Key         string   `json:"key"`
	Description string   `json:"description"`
	Lines       []string `json:"lines"`
}
type aramkitBalance struct {
	Modifiers      []aramkitModifier      `json:"modifiers,omitempty"`
	AbilityChanges []aramkitAbilityChange `json:"abilityChanges,omitempty"`
}
type aramkitResource struct {
	Name       string         `json:"name"`
	Title      string         `json:"title"`
	RiotID     string         `json:"riotId"`
	Icon       string         `json:"icon"`
	Slug       string         `json:"slug"`
	Rarity     string         `json:"rarity"`
	Tooltip    aramkitTooltip `json:"tooltip"`
	PriceTotal int            `json:"priceTotal"`
	IsFinal    bool           `json:"isFinal"`
	Balance    aramkitBalance `json:"balance"`
}
type aramkitResources struct {
	Champions, Augments, Items, Spells map[string]aramkitResource
	Archetypes                         map[string]aramkitResource
	Version                            aramkitVersion
	Metadata                           map[int]championMetadata
}

func verifyARAMKitChampions(rows map[string]aramkitResource, meta map[int]championMetadata) (map[string]aramkitResource, []int, []int) {
	valid := map[string]aramkitResource{}
	var cases, mismatch []int
	for key, r := range rows {
		id, e := strconv.Atoi(key)
		m, ok := meta[id]
		if e != nil || !ok || m.Key == "" || !strings.EqualFold(m.Key, r.RiotID) {
			mismatch = append(mismatch, id)
			continue
		}
		if m.Key != r.RiotID {
			cases = append(cases, id)
		}
		valid[key] = r
	}
	sort.Ints(cases)
	sort.Ints(mismatch)
	return valid, cases, mismatch
}
func (p *championProvider) loadARAMKitChampionResources(ctx context.Context, v aramkitVersion) (aramkitResources, error) {
	c := p.aramkitClient()
	r := aramkitResources{Version: v}
	for _, target := range []struct {
		name string
		out  any
	}{{"champions", &r.Champions}} {
		b, e := c.immutable(ctx, v.ResourcePath+"/zh-CN/resources/"+target.name+".json")
		if e != nil {
			return r, e
		}
		if e = json.Unmarshal(b, target.out); e != nil {
			return r, e
		}
	}
	p.mu.Lock()
	meta := make(map[int]championMetadata, len(p.championMeta))
	for id, m := range p.championMeta {
		meta[id] = m
	}
	p.mu.Unlock()
	if len(meta) == 0 {
		if _, e := p.loadCatalog(ctx); e != nil {
			return r, e
		}
		p.mu.Lock()
		for id, m := range p.championMeta {
			meta[id] = m
		}
		p.mu.Unlock()
	}
	r.Metadata = meta
	var cases, mismatch []int
	r.Champions, cases, mismatch = verifyARAMKitChampions(r.Champions, meta)
	if len(cases) > 0 {
		c.mu.Lock()
		if c.caseDiffPaths == nil {
			c.caseDiffPaths = map[string]bool{}
		}
		report := !c.caseDiffPaths[v.DataPath]
		c.caseDiffPaths[v.DataPath] = true
		c.mu.Unlock()
		if report {
			c.diagnostic("aramkit_champion_key_case_diff", map[string]any{"count": len(cases), "ids": cases})
		}
	}
	if len(mismatch) > 0 {
		c.diagnostic("aramkit_champion_id_mismatch", map[string]any{"count": len(mismatch), "ids": mismatch})
	}
	return r, nil
}
func (p *championProvider) loadARAMKitResources(ctx context.Context, v aramkitVersion) (aramkitResources, error) {
	r, e := p.loadARAMKitChampionResources(ctx, v)
	if e != nil {
		return r, e
	}
	c := p.aramkitClient()
	for _, target := range []struct {
		name string
		out  any
	}{{"augments", &r.Augments}, {"items", &r.Items}, {"summoner-spells", &r.Spells}, {"archetypes", &r.Archetypes}} {
		b, e := c.immutable(ctx, v.ResourcePath+"/zh-CN/resources/"+target.name+".json")
		if e != nil {
			return r, e
		}
		if e = json.Unmarshal(b, target.out); e != nil {
			return r, e
		}
	}
	return r, nil
}

// loadARAMKitAugmentResources 仅加载当前版本的中文海克斯资源表，复用不可变缓存且不触发英雄目录拉取。
func (p *championProvider) loadARAMKitAugmentResources(ctx context.Context, v aramkitVersion) (map[string]aramkitResource, error) {
	b, e := p.aramkitClient().immutable(ctx, v.ResourcePath+"/zh-CN/resources/augments.json")
	if e != nil {
		return nil, e
	}
	var out map[string]aramkitResource
	if e = json.Unmarshal(b, &out); e != nil {
		return nil, e
	}
	return out, nil
}
func (r aramkitResources) asset(kind string, id int) (championAsset, bool) {
	rows := r.Items
	switch kind {
	case "augment":
		rows = r.Augments
	case "spell":
		rows = r.Spells
	}
	m, ok := rows[strconv.Itoa(id)]
	if !ok || m.Name == "" || !strings.HasPrefix(m.Icon, "assets/") || !safeARAMKitPath(m.Icon) {
		return championAsset{}, false
	}
	return championAsset{ID: id, Kind: kind, Rarity: m.Rarity, Name: m.Name, Description: m.Tooltip.text(), Source: "aramkit", Path: "/" + m.Icon}, true
}
func validARAMKitRates(s aramkitStat) bool {
	return s.SampleCount > 0 && s.WinRate >= 0 && s.WinRate <= 1 && s.PickRate >= 0 && s.PickRate <= 1
}
func validARAMKitStat(s aramkitStat) bool { return s.ID > 0 && validARAMKitRates(s) }
func (r aramkitResources) metric(s aramkitStat, kind string) (championMetricRow, bool) {
	a, ok := r.asset(kind, s.ID)
	if !ok || !validARAMKitStat(s) {
		return championMetricRow{}, false
	}
	return championMetricRow{Rank: s.Rank, Assets: []championAsset{a}, Rarity: a.Rarity, Grade: s.Tier, WinRate: s.WinRate * 100, PickRate: s.PickRate * 100, Games: s.SampleCount}, true
}
func (r aramkitResources) metrics(rows []aramkitStat, kind string) []championMetricRow {
	var out []championMetricRow
	for _, s := range rows {
		if row, ok := r.metric(s, kind); ok {
			out = append(out, row)
		}
	}
	return out
}
