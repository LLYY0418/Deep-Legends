package main

import (
	"os"
	"path/filepath"
	"strings"
)

const (
	// 旧版国服快捷登录遗留文件名（与原 quick_login_store.go 及 quick_login_helper_session_path 一致）。
	legacy_login_config_file  = "quick-login-config.json"
	legacy_login_cred_file    = "quick-login-cred.dat"
	legacy_login_session_dir  = "LOLLootAssistant"
	legacy_login_session_file = "quick-login-helper-session.json"
	legacy_login_task_prefix  = "DeepLegendsQuickLoginHelper-"
)

// start_legacy_login_cleanup 在应用启动后于后台执行一次旧版登录残留清理，
// 任何异常均静默忽略，不影响主程序启动，下次启动会再次尝试。
func start_legacy_login_cleanup(store *localStore) {
	store_root := ""
	if store != nil {
		store_root = store.root
	}
	local_app_data := os.Getenv("LOCALAPPDATA")
	go func() {
		defer recoverPanic("legacy_login_cleanup")
		cleanup_legacy_login_files(store_root, local_app_data)
		cleanup_legacy_login_task()
	}()
}

// legacy_login_target_paths 返回需要清理的确切旧版文件路径列表。
func legacy_login_target_paths(store_root string, local_app_data string) []string {
	var paths []string
	if root := strings.TrimSpace(store_root); root != "" {
		paths = append(paths,
			filepath.Join(root, legacy_login_config_file),
			filepath.Join(root, legacy_login_cred_file),
		)
	}
	if base := strings.TrimSpace(local_app_data); base != "" {
		paths = append(paths, filepath.Join(base, legacy_login_session_dir, legacy_login_session_file))
	}
	return paths
}

// cleanup_legacy_login_files 静默删除旧版登录遗留的确切文件：
// 不读取文件内容、不记录任何内容日志、不触碰目录或旁边其他文件，不存在则跳过，失败静默忽略。
func cleanup_legacy_login_files(store_root string, local_app_data string) {
	for _, target_path := range legacy_login_target_paths(store_root, local_app_data) {
		info, err := os.Lstat(target_path)
		if err != nil {
			continue
		}
		if info.IsDir() {
			continue
		}
		_ = os.Remove(target_path)
	}
}

// cleanup_legacy_login_task_with 按当前用户 SID 检查并删除对应的旧版计划任务。
// 任务不存在时直接返回，不触发删除命令；任何错误均静默忽略。
func cleanup_legacy_login_task_with(
	get_sid func() (string, error),
	task_exists func(task_name string) bool,
	delete_task func(task_name string) error,
) {
	if get_sid == nil || task_exists == nil || delete_task == nil {
		return
	}
	sid, err := get_sid()
	sid = strings.TrimSpace(sid)
	if err != nil || sid == "" {
		return
	}
	task_name := legacy_login_task_prefix + sid
	if !task_exists(task_name) {
		return
	}
	_ = delete_task(task_name)
}
