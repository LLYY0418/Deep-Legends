package main

import (
	"context"
	"errors"
	"time"
)

var errUpdateGamePaused = errors.New("automatic update paused for an active game")

func updateGamePhase(phase string) bool {
	switch phase {
	case "GameStart", "Loading", "LoadingScreen", "InProgress", "Reconnect":
		return true
	}
	return false
}

func (a *app) observeUpdateGamePhase(client *LCUClient, phase string, revision ...uint64) {
	if a.updates == nil || phase == "" {
		return
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.lcu == client && a.clientSessionConnectedLocked() {
		a.updates.setUpdateGamePhase(phase, revision...)
	}
}

func (u *updateManager) updateGamePhaseRevision() uint64 {
	if u == nil {
		return 0
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.gameRevision
}

func (u *updateManager) setUpdateGamePhase(phase string, expected ...uint64) {
	u.mu.Lock()
	if len(expected) > 0 && expected[0] != u.gameRevision {
		u.mu.Unlock()
		return
	}
	if u.detachedGameCancel != nil {
		u.detachedGameCancel()
		u.detachedGameCancel = nil
	}
	changed := u.setUpdateGameActiveLocked(updateGamePhase(phase))
	u.mu.Unlock()
	if changed {
		u.publish()
	}
}

func (u *updateManager) setUpdateGameActiveLocked(active bool) bool {
	if u.gameActive == active {
		return false
	}
	u.gameActive = active
	u.gameRevision++
	if active && u.gameWorkCancel != nil {
		if u.predownloading {
			u.gameWorkCancel(errUpdateGamePaused)
		}
		u.gameWorkContext, u.gameWorkCancel = nil, nil
	}
	u.signalUpdateGameChangeLocked()
	return u.predownloading
}

// Only a confirmed absence of the game process can release a pause while
// disconnected. Run a lightweight probe only for the detached active game.
func (u *updateManager) watchDetachedGame() {
	if u == nil || u.ctx == nil {
		return
	}
	u.mu.Lock()
	if !u.gameActive || u.detachedGameCancel != nil {
		u.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(u.ctx)
	u.detachedGameCancel = cancel
	u.mu.Unlock()
	goSafe("update-detached-game", func() {
		defer cancel()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			running, err := nativeLeagueGameProcessRunning()
			if err != nil || running {
				continue
			}
			u.mu.Lock()
			if ctx.Err() != nil {
				u.mu.Unlock()
				return
			}
			u.detachedGameCancel = nil
			changed := u.setUpdateGameActiveLocked(false)
			u.mu.Unlock()
			if changed {
				u.publish()
			}
			return
		}
	})
}

func (u *updateManager) signalUpdateGameChangeLocked() {
	if u.gameChange != nil {
		close(u.gameChange)
		u.gameChange = nil
	}
}

func (u *updateManager) pausedForGame() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.predownloading && u.gameActive
}

// Park automatic work before opening a connection or touching the file. Active
// requests are canceled on game entry, while the shared scheduler and file stay
// alive. A manual click wakes parked work and takes over the same download.
func (u *updateManager) beginUpdateGameWork(parent context.Context) (context.Context, func(), error) {
	for parent.Err() == nil {
		u.mu.Lock()
		if !u.predownloading {
			u.mu.Unlock()
			return parent, func() {}, nil
		}
		if !u.gameActive {
			if u.gameWorkContext == nil {
				u.gameWorkContext, u.gameWorkCancel = context.WithCancelCause(context.Background())
			}
			game := u.gameWorkContext
			ctx, cancel := context.WithCancelCause(parent)
			stop := context.AfterFunc(game, func() { cancel(errUpdateGamePaused) })
			u.mu.Unlock()
			return ctx, func() { stop(); cancel(nil) }, nil
		}
		if u.gameChange == nil {
			u.gameChange = make(chan struct{})
		}
		changed := u.gameChange
		u.mu.Unlock()
		select {
		case <-parent.Done():
		case <-changed:
		}
	}
	return nil, nil, parent.Err()
}

func (u *updateManager) withUpdateGameWork(parent context.Context, run func(context.Context) error) error {
	for {
		ctx, release, err := u.beginUpdateGameWork(parent)
		if err != nil {
			return err
		}
		err = run(ctx)
		paused := errors.Is(context.Cause(ctx), errUpdateGamePaused)
		release()
		if !paused {
			return err
		}
	}
}
