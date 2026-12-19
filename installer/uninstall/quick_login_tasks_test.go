package main

import (
	"reflect"
	"sync"
	"testing"
)

func Test_Uninstall_CleanupQuickLoginHelperTasks_BatchDeletesOnlyMatchingPrefix(t *testing.T) {
	csv_output := "" +
		`"\DeepLegendsQuickLoginHelper-S-1-5-21-100-200-300-1001","N/A","Ready"` + "\r\n" +
		`"DeepLegendsQuickLoginHelper-S-1-5-21-100-200-300-1002","N/A","Ready"` + "\r\n" +
		`"\DeepLegendsQuickLoginHelper-S-1-5-21-100-200-300-1001","N/A","Ready"` + "\r\n" +
		`"\Microsoft\Windows\UpdateOrchestrator\Schedule Scan","N/A","Ready"` + "\r\n" +
		`"\OtherVendorTask","N/A","Ready"` + "\r\n" +
		`"\SubFolder\DeepLegendsQuickLoginHelper-S-1-5-21-999","N/A","Ready"` + "\r\n"

	var calls_mu sync.Mutex
	var deleted_calls []string
	var removed_dirs []string
	deleted, removed_dir := cleanup_quick_login_helper_tasks_and_dir(
		func() (string, error) { return csv_output, nil },
		func(task_name string) error {
			calls_mu.Lock()
			defer calls_mu.Unlock()
			deleted_calls = append(deleted_calls, task_name)
			return nil
		},
		`C:\Program Files`,
		func(dir string) error {
			calls_mu.Lock()
			defer calls_mu.Unlock()
			removed_dirs = append(removed_dirs, dir)
			return nil
		},
	)

	want := []string{
		"DeepLegendsQuickLoginHelper-S-1-5-21-100-200-300-1001",
		"DeepLegendsQuickLoginHelper-S-1-5-21-100-200-300-1002",
	}
	calls_mu.Lock()
	defer calls_mu.Unlock()
	if !reflect.DeepEqual(deleted_calls, want) {
		t.Fatalf("期望批量删除 %v，实际调用 %v", want, deleted_calls)
	}
	if !reflect.DeepEqual(deleted, want) {
		t.Fatalf("期望返回已删除列表 %v，实际 %v", want, deleted)
	}
	want_dir := `C:\Program Files\DeepLegends\QuickLoginHelper`
	if removed_dir != want_dir || len(removed_dirs) != 1 || removed_dirs[0] != want_dir {
		t.Fatalf("期望清理管理员副本目录 %q，实际 removed_dir=%q calls=%v", want_dir, removed_dir, removed_dirs)
	}
}
