package main

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"
)

type gameplayPhaseIdentity struct {
	Phase     string `json:"phase"`
	Connected bool   `json:"connected"`
	GameID    int64  `json:"gameId,omitempty"`
}

func gameplayIdentityPhase(phase string) bool {
	return phase == "InProgress" || phase == "Reconnect" || phase == "GameStart"
}

const gameflowPhaseSplitDedupWindow = 10 * time.Second

// sanitizeDiagnosticGameflowPhase 仅放行已知对局阶段枚举，避免诊断日志落入任意字符串。
func sanitizeDiagnosticGameflowPhase(phase string) string {
	trimmed := strings.TrimSpace(phase)
	switch trimmed {
	case "None", "Lobby", "Matchmaking", "CheckedIntoTournament", "ReadyCheck", "ChampSelect", "GameStart", "FailedToLaunch", "InProgress", "Reconnect", "WaitingForStats", "PreEndOfGame", "EndOfGame", "TerminatedInError", "Unavailable":
		return trimmed
	default:
		return ""
	}
}

type gameplayPhaseSplitObservation struct {
	gameflowPhase string
	sessionPhase  string
	errorKind     string
	split         bool
}

// This probe reads identity only, never players/recommendations. A fresh gameId
// survives a missed phase window even after the full live roster stops polling.
func readGameplayPhaseIdentityObserved(ctx context.Context, client *LCUClient) (gameplayPhaseIdentity, gameplayPhaseSplitObservation) {
	result := gameplayPhaseIdentity{Connected: true}
	var gameflowPhase string
	if err := client.RequestJSON(ctx, http.MethodGet, "/lol-gameflow/v1/gameflow-phase", nil, &gameflowPhase); err != nil {
		var split gameplayPhaseSplitObservation
		if !isCancellation(err) {
			split = gameplayPhaseSplitObservation{errorKind: diagnosticErrorKind(err), split: true}
		}
		return result, split
	}
	if strings.TrimSpace(gameflowPhase) == "" {
		return result, gameplayPhaseSplitObservation{errorKind: "empty", split: true}
	}
	result.Phase = gameflowPhase
	if !gameplayIdentityPhase(result.Phase) {
		return result, gameplayPhaseSplitObservation{} // ChampSelect gameData may still identify the previous match.
	}
	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	var session lcuGameflowSession
	if err := client.RequestJSON(probeCtx, http.MethodGet, "/lol-gameflow/v1/session", nil, &session); err != nil {
		var split gameplayPhaseSplitObservation
		if !isCancellation(err) {
			split = gameplayPhaseSplitObservation{
				gameflowPhase: sanitizeDiagnosticGameflowPhase(gameflowPhase),
				errorKind:     diagnosticErrorKind(err),
				split:         true,
			}
		}
		return result, split
	}
	if session.Phase != "" {
		result.Phase = session.Phase
	}
	if gameplayIdentityPhase(result.Phase) && session.GameData.GameID > 0 {
		result.GameID = session.GameData.GameID
	}
	trimmedSessionPhase := strings.TrimSpace(session.Phase)
	trimmedGameflowPhase := strings.TrimSpace(gameflowPhase)
	if trimmedSessionPhase != "" && trimmedSessionPhase != trimmedGameflowPhase {
		return result, gameplayPhaseSplitObservation{
			gameflowPhase: sanitizeDiagnosticGameflowPhase(trimmedGameflowPhase),
			sessionPhase:  sanitizeDiagnosticGameflowPhase(trimmedSessionPhase),
			errorKind:     "none",
			split:         true,
		}
	}
	return result, gameplayPhaseSplitObservation{}
}

func readGameplayPhaseIdentity(ctx context.Context, client *LCUClient) gameplayPhaseIdentity {
	identity, _ := readGameplayPhaseIdentityObserved(ctx, client)
	return identity
}

// readGameplayPhaseIdentity 在保持既有身份探测行为不变的前提下记录阶段来源分裂诊断。
func (a *app) readGameplayPhaseIdentity(ctx context.Context, client *LCUClient) gameplayPhaseIdentity {
	identity, split := readGameplayPhaseIdentityObserved(ctx, client)
	if split.split {
		a.recordGameflowPhaseSplitAt(split.gameflowPhase, split.sessionPhase, split.errorKind, time.Now())
	}
	return identity
}

// recordGameflowPhaseSplitAt 对同一组 (gameflow_phase, session_phase, error_kind) 做 10 秒窗口去重后写入诊断日志。
func (a *app) recordGameflowPhaseSplitAt(gameflowPhase, sessionPhase, errorKind string, now time.Time) {
	if a == nil {
		return
	}
	key := "gameflow_phase_split|" + gameflowPhase + "|" + sessionPhase + "|" + errorKind
	a.shapeDiagnosticMu.Lock()
	if a.shapeDiagnosticWindows == nil {
		a.shapeDiagnosticWindows = map[string]time.Time{}
	}
	if last := a.shapeDiagnosticWindows[key]; !last.IsZero() && now.Sub(last) < gameflowPhaseSplitDedupWindow {
		a.shapeDiagnosticMu.Unlock()
		return
	}
	if len(a.shapeDiagnosticWindows) >= 256 {
		for existingKey, recordedAt := range a.shapeDiagnosticWindows {
			if strings.HasPrefix(existingKey, "gameflow_phase_split|") && now.Sub(recordedAt) >= gameflowPhaseSplitDedupWindow {
				delete(a.shapeDiagnosticWindows, existingKey)
			}
		}
		if len(a.shapeDiagnosticWindows) >= 256 {
			for existingKey := range a.shapeDiagnosticWindows {
				if strings.HasPrefix(existingKey, "gameflow_phase_split|") {
					delete(a.shapeDiagnosticWindows, existingKey)
					break
				}
			}
		}
	}
	a.shapeDiagnosticWindows[key] = now
	a.shapeDiagnosticMu.Unlock()
	a.recordDiagnostic(map[string]any{
		"event":          "gameflow_phase_split",
		"gameflow_phase": gameflowPhase,
		"session_phase":  sessionPhase,
		"error_kind":     errorKind,
	})
}

// Reuse session event data; do not block the LCU event reader on an extra HTTP
// request. Legacy phase-only events remain available for all other consumers.
func (a *app) broadcastGameplayIdentity(event LCUEvent) {
	if !strings.EqualFold(event.URI, "/lol-gameflow/v1/session") {
		return
	}
	var session lcuGameflowSession
	if json.Unmarshal(event.Data, &session) != nil || !gameplayIdentityPhase(session.Phase) || session.GameData.GameID <= 0 {
		return
	}
	payload, _ := json.Marshal(gameplayPhaseIdentity{Phase: session.Phase, Connected: true, GameID: session.GameData.GameID})
	a.broadcastEvent("gameflow:" + string(payload))
}

type gameflowClientObservation struct {
	Reason           string `json:"reason"`
	Phase            string `json:"phase"`
	PreviousPhase    string `json:"previousPhase"`
	GameID           int64  `json:"gameId"`
	CachedGameID     int64  `json:"cachedGameId"`
	GameIDComparison string `json:"gameIdComparison"`
	Source           string `json:"source"`
	PhaseChanged     bool   `json:"phaseChanged"`
	Invalidated      bool   `json:"invalidated"`
	ReceivedAt       int64  `json:"receivedAt"`
}

var gameflowPhaseDiagnosticPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)

func (a *app) recordGameflowClientObservations(request clientDiagnosticRequest) bool {
	observations := request.Observations
	if len(observations) == 0 || len(observations) > 8 {
		return false
	}
	for _, observation := range observations {
		if observation.Phase != "" && !gameflowPhaseDiagnosticPattern.MatchString(observation.Phase) || observation.PreviousPhase != "" && !gameflowPhaseDiagnosticPattern.MatchString(observation.PreviousPhase) {
			return false
		}
		switch observation.Source {
		case "direct", "event", "sse", "poll", "resync", "interval", "manual":
		default:
			return false
		}
		switch observation.Reason {
		// 允许前端上报 poll-failed（轮询未就绪/失败），避免触发 400 并连带丢弃同批观测。
		case "received", "invalidate", "stale-response", "poll-failed":
		default:
			return false
		}
		if observation.GameID < 0 || observation.CachedGameID < 0 || observation.GameID > 9007199254740991 || observation.CachedGameID > 9007199254740991 {
			return false
		}
	}
	for _, observation := range observations {
		comparison := "same"
		switch {
		case observation.GameID == 0:
			comparison = "unavailable"
		case observation.CachedGameID == 0:
			comparison = "first"
		case observation.GameID != observation.CachedGameID:
			comparison = "different"
		}
		a.recordDiagnostic(map[string]any{
			"event": "gameflow_phase_client", "reason": observation.Reason,
			"phase": observation.Phase, "previous_phase": observation.PreviousPhase, "source": observation.Source,
			"game_id": observation.GameID, "cached_game_id": observation.CachedGameID, "game_id_comparison": comparison,
			"phase_changed": observation.PhaseChanged, "invalidated": observation.Invalidated,
			"received_at":       min(int64(1e13), max(int64(0), observation.ReceivedAt)),
			"transport_failed":  min(1000000, max(0, request.TransportFailed)),
			"transport_dropped": min(1000000, max(0, request.TransportDropped)),
		})
	}
	return true
}
