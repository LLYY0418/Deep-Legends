package main

import (
	"context"
	"strconv"
	"strings"
)

// Official API reference /api-details/summoner-v4 and match-v5 (2026-10-05).
// Account-V1 has only three clusters: SEA accounts use ASIA, while their
// Match-V5 histories use SEA. Pro directories and specialist leaderboards
// intentionally continue to select KR explicitly.
type riotPlatformRoute struct{ Cluster, Label string }

var riotPlatforms = map[string]riotPlatformRoute{
	"br1": {"americas", "巴西"}, "eun1": {"europe", "欧北东"}, "euw1": {"europe", "欧西"},
	"jp1": {"asia", "日服"}, "kr": {"asia", "韩服"}, "la1": {"americas", "拉北"}, "la2": {"americas", "拉南"},
	"me1": {"europe", "中东"}, "na1": {"americas", "美服"}, "oc1": {"sea", "大洋洲"}, "ru": {"europe", "俄服"},
	"sg2": {"sea", "东南亚"}, "tr1": {"europe", "土耳其"}, "tw2": {"sea", "台服"}, "vn2": {"sea", "越南"},
}

func riotPlatform(region string) string {
	region = strings.ToLower(strings.TrimSpace(region))
	if _, ok := riotPlatforms[region]; ok {
		return region
	}
	return ""
}
func isRiotRegion(region string) bool      { return riotPlatform(region) != "" }
func riotRegionLabel(region string) string { return riotPlatforms[riotPlatform(region)].Label }
func riotHostRoute(host string) string {
	const suffix = ".api.riotgames.com"
	if !strings.HasSuffix(host, suffix) {
		return ""
	}
	route := strings.TrimSuffix(host, suffix)
	switch route {
	case "americas", "asia", "europe", "sea":
		return route
	}
	if route == riotPlatform(route) {
		return route
	}
	return ""
}
func (p *riotProvider) region() string {
	if region := riotPlatform(p.platform); region != "" {
		return region
	}
	// The root provider serves the explicitly Korean pro/specialist directory.
	return riotRegionKR
}
func (p *riotProvider) platformHost() string { return p.region() + ".api.riotgames.com" }
func (p *riotProvider) clusterHost() string {
	return riotPlatforms[p.region()].Cluster + ".api.riotgames.com"
}
func (p *riotProvider) accountHost() string {
	cluster := riotPlatforms[p.region()].Cluster
	if cluster == "sea" {
		cluster = "asia"
	}
	return cluster + ".api.riotgames.com"
}

// Separate providers isolate memory identity caches, flights and conservative
// Personal-Key rate windows. Disk identity keys additionally carry platform.
func (p *riotProvider) forPlatform(region string) *riotProvider {
	region = riotPlatform(region)
	if region == "" || region == p.region() {
		return p
	}
	if p.is_relay_instance {
		return p.root_riot_provider().forPlatform(region).ensure_relay_provider()
	}
	root := p.root_riot_provider()
	if region == root.region() {
		return root
	}
	root.platformMu.Lock()
	if root.platforms == nil {
		root.platforms = make(map[string]*riotProvider)
	}
	if scoped := root.platforms[region]; scoped != nil {
		root.platformMu.Unlock()
		return scoped
	}
	scoped := newRiotProviderWithCaches(root.champions, root.matchDisk, root.identityDisk)
	scoped.root_provider = root
	scoped.foreground = root.foreground
	scoped.puuidState = root.puuidState
	scoped.platform, scoped.matchDisk, scoped.identityDisk = region, root.matchDisk, root.identityDisk
	scoped.limitNow, scoped.limitSleep = root.limitNow, root.limitSleep
	root.platforms[region] = scoped
	root.platformMu.Unlock()
	scoped.seed_shared_host_rates_from_root()
	return scoped
}
func clientRiotPlatform(client *LCUClient) string {
	if client == nil {
		return ""
	}
	region, platform := client.platformInfo()
	if strings.EqualFold(region, "TENCENT") {
		return ""
	}
	if value := riotPlatformFromClientRegion(platform); value != "" {
		return value
	}
	return riotPlatformFromClientRegion(region)
}
func clientRegionInfo(client *LCUClient) (string, string) {
	if client == nil {
		return "", ""
	}
	region, _ := client.platformInfo()
	if strings.EqualFold(region, "TENCENT") {
		return "TENCENT", "国服"
	}
	platform := clientRiotPlatform(client)
	return platform, riotRegionLabel(platform)
}
func riotMatchID(region string, gameID int64) string {
	return strings.ToUpper(riotPlatform(region)) + "_" + strconv.FormatInt(gameID, 10)
}

// Aliases are accepted only for local client region names; API route input
// continues to require canonical platform IDs.
func riotPlatformFromClientRegion(region string) string {
	if p := riotPlatform(region); p != "" {
		return p
	}
	return map[string]string{"JP": "jp1", "NA": "na1", "EUW": "euw1", "EUNE": "eun1", "BR": "br1", "LAN": "la1", "LAS": "la2", "OCE": "oc1", "TR": "tr1", "ME": "me1", "SG": "sg2", "TW": "tw2", "VN": "vn2", "PH": "sg2", "PH2": "sg2", "TH": "sg2", "TH2": "sg2"}[strings.ToUpper(strings.TrimSpace(region))]
}
func clientPlatformDiagnostic(client *LCUClient) map[string]any {
	client.platformInfo()
	return clientPlatformDiagnosticSnapshot(client)
}
func clientPlatformDiagnosticSnapshot(client *LCUClient) map[string]any {
	client.mu.RLock()
	defer client.mu.RUnlock()
	region, platform, source := client.region, client.rsoPlatform, client.platformSource
	if region != "" && region != "TENCENT" && riotPlatformFromClientRegion(region) == "" {
		region = "other"
	}
	if !isRiotRegion(platform) {
		if _, ok := normalizeTencentServerID(platform); !ok || region != "TENCENT" {
			platform = ""
		}
	}
	switch source {
	case "startup-args", "command-line-query", "login-data-packet", "region-locale":
	default:
		source = "unknown"
	}
	return map[string]any{"event": "client_platform_resolved", "region": region, "platform": platform, "source": source, "has_region_arg": client.hasRegionArg, "has_platform_arg": client.hasPlatformArg, "attempt": client.platformAttempt}
}

type riotPlatformContextKey struct{}

func withRiotPlatform(ctx context.Context, region string) context.Context {
	return context.WithValue(ctx, riotPlatformContextKey{}, riotPlatform(region))
}
func riotContextPlatform(ctx context.Context) string {
	if region, _ := ctx.Value(riotPlatformContextKey{}).(string); isRiotRegion(region) {
		return region
	}
	return riotRegionKR
}
func opggPlatform(region string) string {
	if region == "" {
		region = riotRegionKR
	} // Legacy explicitly Korean directory callers.
	return map[string]string{"kr": "kr", "jp1": "jp", "na1": "na", "euw1": "euw", "eun1": "eune", "br1": "br", "la1": "lan", "la2": "las", "oc1": "oce", "ru": "ru", "tr1": "tr", "sg2": "sg", "tw2": "tw", "vn2": "vn", "me1": "me"}[riotPlatform(region)]
}
func opggRegionCacheIdentity(region, identity string) string {
	if region == "" || region == riotRegionKR {
		return identity
	}
	return riotPlatform(region) + ":" + identity
}

func isTencentClient(client *LCUClient) bool {
	if client == nil {
		return false
	}
	region, _ := client.platformInfo()
	return strings.EqualFold(region, "TENCENT")
}
