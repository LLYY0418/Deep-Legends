package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
)

// Account cache transactions must return a route decision to their owner,
// never store a lower-level relay result under a direct credential cache key.
type riotAccountRouteBoundaryKey struct{}

type riotLookupIdentityKey struct{}
type riotLookupIdentity struct{ name, tag, puuid, scope string }
type riotPUUIDRecovery struct {
	done  chan struct{}
	puuid string
	scope string
	err   error
}
type riotPUUIDState struct {
	mu         sync.Mutex
	recoveries map[string]*riotPUUIDRecovery
}

func riotCredentialScope(ctx context.Context) string {
	key, source := riotRequestCredential(ctx)
	if source == "user" || source == "env" || source == "embedded" {
		sum := sha256.Sum256([]byte(key))
		return fmt.Sprintf("user:%x", sum[:4])
	}
	return source
}
func (p *riotProvider) identityContextKey(ctx context.Context, identity string) string {
	return riotIdentityKey(identity + "|platform:" + p.region() + "|credential:" + riotCredentialScope(ctx))
}
func riotAccountMemoryKey(ctx context.Context, name, tag string) string {
	return strings.ToLower(strings.TrimSpace(name)) + "\x1f" + strings.ToLower(strings.TrimSpace(tag)) + "|credential:" + riotCredentialScope(ctx)
}

// Account lookups are pinned to their credential route. Never cache a relay
// PUUID as a direct identity when a metadata request falls back mid-flight.
func riotPinnedIdentityContext(ctx context.Context) context.Context {
	if _, pinned := ctx.Value(riotPinnedCredentialKey{}).(riotPinnedCredential); !pinned {
		key, source := riotRequestCredential(ctx)
		ctx = context.WithValue(ctx, riotPinnedCredentialKey{}, riotPinnedCredential{key, source})
	}
	if route, _ := ctx.Value(riotRouteKey{}).(string); route != "" {
		return ctx
	}
	_, source := riotRequestCredential(ctx)
	route := "direct"
	if source == "relay" {
		route = "relay"
	}
	if source == "embedded" {
		if isRiotBackground(ctx) {
			route = "relay"
		} else {
			riotUserKeys.mu.Lock()
			cooling, reason, _ := embeddedRouteCooldownLocked(riotUserKeys, riotUserKeys.authNowLocked())
			riotUserKeys.mu.Unlock()
			if cooling {
				// 网络故障冷却照旧走中转；429 冷却仅在中转健康且够快时走中转，
				// 否则保持 direct 交由 getLimited 本地直接拒绝（绝不打上游也不走慢中转）。
				if reason == riotRouteReasonNetwork || (riotRelayRecentlyHealthy() && riotRelayMedianFastEnough()) {
					route = "relay"
				}
			}
		}
	}
	return context.WithValue(ctx, riotRouteKey{}, route)
}

func (p *riotProvider) recoverPUUID(ctx context.Context, id riotLookupIdentity) (string, string, error) {
	state := p.puuidState
	state.mu.Lock()
	key := riotIdentityKey(p.region() + "|" + strings.ToLower(id.name+"#"+id.tag) + "|" + riotCredentialScope(ctx))
	if prior := state.recoveries[key]; prior != nil {
		state.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-prior.done:
			return prior.puuid, prior.scope, prior.err
		}
	}
	if len(state.recoveries) >= 8192 {
		state.mu.Unlock()
		return "", "", errors.New("identity recovery limit reached")
	}
	flight := &riotPUUIDRecovery{done: make(chan struct{})}
	state.recoveries[key] = flight
	state.mu.Unlock()
	p.accountMu.Lock()
	delete(p.accountCache, riotAccountMemoryKey(ctx, id.name, id.tag))
	p.accountMu.Unlock()
	if p.identityDisk != nil {
		p.identityDisk.invalidate(p.identityContextKey(ctx, "account:"+strings.ToLower(id.name+"#"+id.tag)))
		p.identityDisk.invalidate(riotIdentityKey("account:" + strings.ToLower(id.name+"#"+id.tag) + "|platform:" + p.region()))
	}
	account, err := p.accountByRiotID(ctx, id.name, id.tag)
	state.mu.Lock()
	flight.puuid, flight.scope, flight.err = account.PUUID, account.scope, err
	close(flight.done)
	state.mu.Unlock()
	p.routeRecord(map[string]any{"event": "riot_identity_recovery", "scope": strings.Split(riotCredentialScope(ctx), ":")[0], "ok": err == nil})
	return account.PUUID, account.scope, err
}

// Both direct and relay enter here, so an automatic route change resolves the
// Riot ID under the new key before sending any by-puuid request.
func (p *riotProvider) getScopedPUUID(ctx context.Context, host, path string, query url.Values, out any, max int64) error {
	return p.get_scoped_puuid_tracked(ctx, host, path, query, out, max, nil)
}

// get_scoped_puuid_tracked 保留 getScopedPUUID 外部签名，同时通过栈上 bool 指针向非固定 embedded 外层反馈
// 是否仍由外层负责直连记账；身份解析错误、身份解析/恢复转中转或实际走中转时均关闭外层直连记账。
func (p *riotProvider) get_scoped_puuid_tracked(ctx context.Context, host, path string, query url.Values, out any, max int64, outer_direct_accounting *bool) error {
	disable_outer_direct_accounting := func() {
		if outer_direct_accounting != nil {
			*outer_direct_accounting = false
		}
	}
	id, _ := ctx.Value(riotLookupIdentityKey{}).(riotLookupIdentity)
	marker := "/by-puuid/"
	index := strings.Index(path, marker)
	if index < 0 || id.name == "" || id.tag == "" {
		return p.get_limited_route_tracked(ctx, host, path, query, out, max, outer_direct_accounting)
	}
	ctx = riotPinnedIdentityContext(ctx)
	token := id.puuid
	if riotCredentialScope(ctx) != id.scope {
		account, err := p.accountByRiotID(ctx, id.name, id.tag)
		if err != nil {
			// 身份解析阶段由 accountByRiotID 自行记账与回退，外层原样返回。
			disable_outer_direct_accounting()
			return err
		}
		token = account.PUUID
		if account.scope == "relay" {
			// 身份解析已切中转，后续 by-puuid 实际走中转，不再由外层按直连记账。
			disable_outer_direct_accounting()
			ctx = context.WithValue(ctx, riotRouteKey{}, "relay")
		}
	}
	prefix := path[:index+len(marker)]
	tail := path[index+len(marker):]
	suffix := ""
	if slash := strings.Index(tail, "/"); slash >= 0 {
		suffix = tail[slash:]
	}
	request := func(value string) error {
		target_prov := p
		cur_route, _ := ctx.Value(riotRouteKey{}).(string)
		if cur_route == "relay" {
			disable_outer_direct_accounting()
		}
		if cur_route == "relay" && !p.is_relay_instance {
			target_prov = p.ensure_relay_provider()
		} else if cur_route == "direct" && p.is_relay_instance {
			target_prov = p.direct_provider_for_platform()
		}
		return target_prov.get_limited_route_tracked(ctx, host, prefix+url.PathEscape(value)+suffix, query, out, max, outer_direct_accounting)
	}
	err := request(token)
	var status *riotStatusError
	if !errors.As(err, &status) || !status.puuidMismatch {
		return err
	}
	fresh, scope, lookupErr := p.recoverPUUID(ctx, id)
	if lookupErr != nil {
		// recoverPUUID 内部经 accountByRiotID 自行记账与回退，外层原样返回。
		disable_outer_direct_accounting()
		return lookupErr
	}
	if scope == "relay" {
		disable_outer_direct_accounting()
		ctx = context.WithValue(ctx, riotRouteKey{}, "relay")
	}
	// A run reuses the one completed recovery and never performs another lookup.
	return request(fresh)
}

func riotMatchSubjectPUUID(match *riotMatch, puuid, name, tag string) string {
	for _, row := range match.Info.Participants {
		if row.PUUID == puuid {
			return puuid
		}
	}
	for _, row := range match.Info.Participants {
		if strings.EqualFold(row.RiotIDGameName, name) && strings.EqualFold(row.RiotIDTagline, tag) {
			return row.PUUID
		}
	}
	return puuid
}
