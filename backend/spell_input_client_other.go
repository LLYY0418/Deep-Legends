//go:build !windows

package main

import (
	"context"

	"lol-loot-assistant/spellinput"
)

func querySpellInputTask() spellInputTaskState {
	return spellInputTaskUnsupported
}

func installSpellInputTask(context.Context) error {
	return spellinput.ErrUnsupported
}

func startSpellInput(context.Context, spellInputOptions) (spellInputSource, error) {
	return nil, spellinput.ErrUnsupported
}
