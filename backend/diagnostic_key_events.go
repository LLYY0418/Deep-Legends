package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Low-frequency lifecycle events are the evidence for login, client launch and
// Mayhem overlay reports, yet five rotated generations of high-volume rows can
// push them out of an export. A copy of each one is kept in a separate bounded
// file that rotation never touches and every export includes.
const (
	diagnosticKeyEventsFile     = "diagnostics.key.jsonl"
	diagnosticKeyEventsMaxBytes = 256 << 10
)

func isKeyDiagnosticEvent(event string) bool {
	switch {
	case strings.HasPrefix(event, "quick_login_"):
		return true
	case event == "client_launch_candidates":
		return false
	case strings.HasPrefix(event, "client_launch"), event == "official_login_launch":
		return true
	case event == "mayhem_overlay_slots_dispatched", event == "mayhem_champselect_overlay_decision":
		return true
	default:
		return false
	}
}

// appendKeyDiagnosticLocked writes the retained copy. The caller holds
// diagnosticMu; failures never affect the primary diagnostic write.
func (s *localStore) appendKeyDiagnosticLocked(record map[string]any) error {
	name, _ := record["event"].(string)
	if !isKeyDiagnosticEvent(name) {
		return nil
	}
	copied := make(map[string]any, len(record)+1)
	for key, value := range record {
		copied[key] = value
	}
	copied["key_event_copy"] = true
	data, err := marshalDiagnosticRecord(copied, time.Now().UTC())
	if err != nil {
		return err
	}
	dir := filepath.Join(s.root, "logs")
	path := filepath.Join(dir, diagnosticKeyEventsFile)
	if info, statErr := s.statDiagnostic(path); statErr == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("key diagnostic log is not a trusted regular file")
		}
		if info.Size()+int64(len(data)) > diagnosticKeyEventsMaxBytes {
			if err := compactKeyDiagnosticFile(path, diagnosticKeyEventsMaxBytes/2); err != nil {
				return err
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	return errors.Join(writeErr, file.Close())
}

// compactKeyDiagnosticFile keeps the newest whole lines within keepBytes.
func compactKeyDiagnosticFile(path string, keepBytes int) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) > keepBytes {
		data = data[len(data)-keepBytes:]
		if index := bytes.IndexByte(data, '\n'); index >= 0 {
			data = data[index+1:]
		} else {
			data = nil
		}
	}
	temp := path + ".tmp"
	if err := os.WriteFile(temp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temp, path)
}
