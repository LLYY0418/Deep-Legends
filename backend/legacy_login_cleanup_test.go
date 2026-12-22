package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestLegacyLoginCleanupRemovesOnlyTargetFiles(t *testing.T) {
	store_root := t.TempDir()
	local_app_data := t.TempDir()

	// 创建需要被清理的三个旧版确切文件。
	config_path := filepath.Join(store_root, legacy_login_config_file)
	cred_path := filepath.Join(store_root, legacy_login_cred_file)
	session_dir := filepath.Join(local_app_data, legacy_login_session_dir)
	session_path := filepath.Join(session_dir, legacy_login_session_file)

	if err := os.MkdirAll(session_dir, 0o700); err != nil {
		t.Fatalf("create session dir: %v", err)
	}
	for _, path := range []string{config_path, cred_path, session_path} {
		if err := os.WriteFile(path, []byte("legacy"), 0o600); err != nil {
			t.Fatalf("write legacy file %s: %v", path, err)
		}
	}

	// 创建旁边其他正常文件，验证清理不会误删。
	keep_paths := []string{
		filepath.Join(store_root, "ui-preferences.json"),
		filepath.Join(store_root, "client-autostart.json"),
		filepath.Join(session_dir, "keep-other.json"),
	}
	for _, path := range keep_paths {
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatalf("write keep file %s: %v", path, err)
		}
	}

	cleanup_legacy_login_files(store_root, local_app_data)

	for _, path := range []string{config_path, cred_path, session_path} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("expected legacy file %s to be removed, err=%v", path, err)
		}
	}
	for _, path := range keep_paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("expected sibling file %s to remain untouched: %v", path, err)
		}
		if string(data) != "keep" {
			t.Fatalf("sibling file %s content changed: %q", path, string(data))
		}
	}
}

func TestLegacyLoginCleanupMissingFilesNoError(t *testing.T) {
	store_root := t.TempDir()
	local_app_data := t.TempDir()

	// 目录均为空时执行清理，不应报错或产生任何副作用。
	cleanup_legacy_login_files(store_root, local_app_data)
	cleanup_legacy_login_files("", "")

	entries, err := os.ReadDir(store_root)
	if err != nil {
		t.Fatalf("readdir store_root: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected store_root to remain empty, got %d entries", len(entries))
	}
}

func TestLegacyLoginCleanupSkipsDirectoryWithTargetName(t *testing.T) {
	store_root := t.TempDir()
	dir_as_target := filepath.Join(store_root, legacy_login_config_file)
	if err := os.MkdirAll(dir_as_target, 0o700); err != nil {
		t.Fatalf("mkdir target dir: %v", err)
	}

	cleanup_legacy_login_files(store_root, "")

	info, err := os.Lstat(dir_as_target)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected directory with target name to be preserved, info=%v err=%v", info, err)
	}
}

func TestLegacyLoginTaskCleanupDeletesWhenPresentAndSkipsWhenAbsent(t *testing.T) {
	const test_sid = "S-1-5-21-100-200-300-1001"
	const want_task = legacy_login_task_prefix + test_sid

	// 场景 1：任务存在时，只查询并删除当前用户对应的任务名。
	var mu sync.Mutex
	var queried []string
	var deleted []string
	cleanup_legacy_login_task_with(
		func() (string, error) { return test_sid, nil },
		func(task_name string) bool {
			mu.Lock()
			queried = append(queried, task_name)
			mu.Unlock()
			return true
		},
		func(task_name string) error {
			mu.Lock()
			deleted = append(deleted, task_name)
			mu.Unlock()
			return nil
		},
	)
	if len(queried) != 1 || queried[0] != want_task {
		t.Fatalf("queried = %v, want [%s]", queried, want_task)
	}
	if len(deleted) != 1 || deleted[0] != want_task {
		t.Fatalf("deleted = %v, want [%s]", deleted, want_task)
	}

	// 场景 2：任务不存在时，不触发删除命令。
	var deleted_when_absent []string
	cleanup_legacy_login_task_with(
		func() (string, error) { return test_sid, nil },
		func(task_name string) bool { return false },
		func(task_name string) error {
			mu.Lock()
			deleted_when_absent = append(deleted_when_absent, task_name)
			mu.Unlock()
			return nil
		},
	)
	if len(deleted_when_absent) != 0 {
		t.Fatalf("expected no delete call when task absent, got %v", deleted_when_absent)
	}

	// 场景 3：获取 SID 失败时静默返回，不查询也不删除。
	var called atomic.Bool
	cleanup_legacy_login_task_with(
		func() (string, error) { return "", errors.New("sid unavailable") },
		func(string) bool { called.Store(true); return true },
		func(string) error { called.Store(true); return nil },
	)
	if called.Load() {
		t.Fatal("expected no task calls when SID lookup fails")
	}
}

func TestLegacyLoginCleanupNeverDeletesSpellInputTaskOrSession(t *testing.T) {
	const test_sid = "S-1-5-21-100-200-300-1001"
	const new_spell_task = "DeepLegendsSpellInputHelper-" + test_sid

	// 护栏 1：旧任务清理前缀绝不命中新的召唤师技能计时助手任务名。
	var mu sync.Mutex
	var queried []string
	var deleted []string
	cleanup_legacy_login_task_with(
		func() (string, error) { return test_sid, nil },
		func(task_name string) bool {
			mu.Lock()
			queried = append(queried, task_name)
			mu.Unlock()
			return task_name == new_spell_task
		},
		func(task_name string) error {
			mu.Lock()
			deleted = append(deleted, task_name)
			mu.Unlock()
			return nil
		},
	)
	for _, name := range queried {
		if name == new_spell_task {
			t.Fatalf("legacy cleanup must never query new spell input task: %s", name)
		}
	}
	if len(deleted) != 0 {
		t.Fatalf("legacy cleanup must never delete new spell input task, deleted=%v", deleted)
	}

	// 护栏 2：旧文件清理绝不删除新的 spell-input-helper-session.json。
	local_app_data := t.TempDir()
	session_dir := filepath.Join(local_app_data, legacy_login_session_dir)
	if err := os.MkdirAll(session_dir, 0o700); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	new_session := filepath.Join(session_dir, "spell-input-helper-session.json")
	if err := os.WriteFile(new_session, []byte(`{"v":1}`), 0o600); err != nil {
		t.Fatalf("write new session: %v", err)
	}
	cleanup_legacy_login_files("", local_app_data)
	if _, err := os.Lstat(new_session); err != nil {
		t.Fatalf("legacy cleanup must not delete new spell input session file: %v", err)
	}
}
