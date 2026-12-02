//go:build windows

package main

import "testing"

func TestR323CurrentBackendWorkingSetUsesNativeBytes(t *testing.T) {
	bytes, ok := processWorkingSet()
	if !ok || bytes < 1<<20 {
		t.Fatalf("current process working set in bytes = %d, available=%t", bytes, ok)
	}
}
