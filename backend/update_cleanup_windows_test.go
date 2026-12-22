//go:build windows

package main

import (
	"fmt"
	"testing"

	"golang.org/x/sys/windows"
)

func TestUpdateFileBusyIncludesAccessDeniedAndExtractsCode(t *testing.T) {
	for _, errno := range []windows.Errno{
		windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION,
		windows.ERROR_ACCESS_DENIED,
	} {
		wrapped := fmt.Errorf("remove failed: %w", errno)
		if !updateFileBusy(wrapped) {
			t.Fatalf("updateFileBusy(%v) = false, want true", errno)
		}
		code, ok := updateOSErrorCode(wrapped)
		if !ok || code != uint32(errno) {
			t.Fatalf("updateOSErrorCode(%v) = (%d, %v), want (%d, true)", errno, code, ok, uint32(errno))
		}
	}
}
