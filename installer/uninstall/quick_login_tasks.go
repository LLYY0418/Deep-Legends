package main

import (
	"encoding/csv"
	"io"
	"strings"
)

const quick_login_helper_task_prefix = "DeepLegendsQuickLoginHelper-"
const quick_login_helper_program_files_subdir = `DeepLegends\QuickLoginHelper`

// quick_login_helper_admin_dir 返回 %ProgramFiles%\DeepLegends\QuickLoginHelper 路径。
func quick_login_helper_admin_dir(program_files string) string {
	base := strings.TrimSpace(strings.Trim(program_files, `"`))
	if base == "" {
		return ""
	}
	base = strings.ReplaceAll(base, "/", `\`)
	return strings.TrimRight(base, `\`) + `\` + quick_login_helper_program_files_subdir
}

// filter_quick_login_helper_tasks 从 `schtasks /Query /FO CSV /NH` 输出中筛选所有以
// DeepLegendsQuickLoginHelper- 开头的任务名（兼容带前导反斜杠的根路径任务名），去重保序返回。
func filter_quick_login_helper_tasks(csv_output string) []string {
	reader := csv.NewReader(strings.NewReader(csv_output))
	reader.FieldsPerRecord = -1
	seen := make(map[string]bool)
	var matched []string
	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil || len(record) == 0 {
			continue
		}
		raw_name := strings.TrimSpace(record[0])
		if raw_name == "" {
			continue
		}
		trimmed := strings.TrimPrefix(raw_name, `\`)
		if !strings.HasPrefix(trimmed, quick_login_helper_task_prefix) {
			continue
		}
		// 仅允许根目录下的直接任务，不触碰子文件夹。
		if strings.Contains(trimmed, `\`) {
			continue
		}
		if seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		matched = append(matched, trimmed)
	}
	return matched
}

// cleanup_quick_login_helper_tasks_with 批量查询并删除所有 DeepLegendsQuickLoginHelper-* 计划任务。
func cleanup_quick_login_helper_tasks_with(query_csv func() (string, error), delete_task func(task_name string) error) []string {
	if query_csv == nil || delete_task == nil {
		return nil
	}
	csv_text, err := query_csv()
	if err != nil || strings.TrimSpace(csv_text) == "" {
		return nil
	}
	names := filter_quick_login_helper_tasks(csv_text)
	deleted := make([]string, 0, len(names))
	for _, name := range names {
		if delete_task(name) == nil {
			deleted = append(deleted, name)
		}
	}
	return deleted
}

// cleanup_quick_login_helper_tasks_and_dir 批量删除所有 DeepLegendsQuickLoginHelper-* 计划任务，
// 并清理管理员副本目录 %ProgramFiles%\DeepLegends\QuickLoginHelper。
func cleanup_quick_login_helper_tasks_and_dir(
	query_csv func() (string, error),
	delete_task func(task_name string) error,
	program_files string,
	remove_all func(string) error,
) ([]string, string) {
	deleted := cleanup_quick_login_helper_tasks_with(query_csv, delete_task)
	removed_dir := ""
	if target_dir := quick_login_helper_admin_dir(program_files); target_dir != "" && remove_all != nil {
		if remove_all(target_dir) == nil {
			removed_dir = target_dir
		}
	}
	return deleted, removed_dir
}
