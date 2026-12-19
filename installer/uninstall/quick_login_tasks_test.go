package main

import (
	"reflect"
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

	var deleted_calls []string
	deleted := cleanup_quick_login_helper_tasks_with(
		func() (string, error) { return csv_output, nil },
		func(task_name string) error {
			deleted_calls = append(deleted_calls, task_name)
			return nil
		},
	)

	want := []string{
		"DeepLegendsQuickLoginHelper-S-1-5-21-100-200-300-1001",
		"DeepLegendsQuickLoginHelper-S-1-5-21-100-200-300-1002",
	}
	if !reflect.DeepEqual(deleted_calls, want) {
		t.Fatalf("期望批量删除 %v，实际调用 %v", want, deleted_calls)
	}
	if !reflect.DeepEqual(deleted, want) {
		t.Fatalf("期望返回已删除列表 %v，实际 %v", want, deleted)
	}
}
