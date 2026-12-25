package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR340_clean_downloads_preserves_part_and_meta_with_exact_keep 验证存在 setup.exe.part 与 setup.exe.part.meta 时，
// cleanDownloads("setup.exe") 完整保留两者并清理其他旧版本残留（包括旧版 .part.meta）。
func TestR340_clean_downloads_preserves_part_and_meta_with_exact_keep(t *testing.T) {
	dir := t.TempDir()
	u := &updateManager{directory: dir}

	part_content := []byte("partial-installer-bytes")
	meta_content := []byte(`{"assetName":"setup.exe","completedChunks":[true,false]}`)

	files := map[string][]byte{
		"setup.exe.part":      part_content,
		"setup.exe.part.meta": meta_content,
		"old.exe":             []byte("old-setup"),
		"old.exe.part":        []byte("old-part"),
		"old.exe.part.meta":   []byte("old-meta"),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatalf("写入测试文件 %s 失败: %v", name, err)
		}
	}

	if err := u.cleanDownloads("setup.exe"); err != nil {
		t.Fatalf("cleanDownloads 失败: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取下载目录失败: %v", err)
	}
	got_names := make([]string, 0, len(entries))
	for _, entry := range entries {
		got_names = append(got_names, entry.Name())
	}
	sort.Strings(got_names)
	want_names := []string{"setup.exe.part", "setup.exe.part.meta"}
	if len(got_names) != len(want_names) || got_names[0] != want_names[0] || got_names[1] != want_names[1] {
		t.Fatalf("保留文件列表不符: got=%v want=%v", got_names, want_names)
	}

	got_meta, err := os.ReadFile(filepath.Join(dir, "setup.exe.part.meta"))
	if err != nil {
		t.Fatalf("读取保留的 .part.meta 失败: %v", err)
	}
	if !bytes.Equal(got_meta, meta_content) {
		t.Fatalf(".part.meta 内容被修改: got=%q want=%q", got_meta, meta_content)
	}
}

// TestR340_clean_downloads_removes_orphan_part_meta_and_full_cleanup 验证：
// 1) 无同名 .part 的孤立 setup.exe.part.meta 会被照常清理（无论是否存在成品 setup.exe）；
// 2) cleanDownloads("") 与升级后全清理 cleanDownloadsNonBlocking(true, "") 会彻底清空 .part 与 .part.meta。
func TestR340_clean_downloads_removes_orphan_part_meta_and_full_cleanup(t *testing.T) {
	t.Run("orphan_meta_without_part", func(t *testing.T) {
		dir := t.TempDir()
		u := &updateManager{directory: dir}
		for _, name := range []string{"setup.exe.part.meta", "old.exe.part.meta"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("orphan"), 0o600); err != nil {
				t.Fatalf("写入孤立元数据失败: %v", err)
			}
		}

		if err := u.cleanDownloads("setup.exe"); err != nil {
			t.Fatalf("cleanDownloads 失败: %v", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("读取下载目录失败: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("孤立 .part.meta 未被清理，残留=%d", len(entries))
		}
	})

	t.Run("orphan_meta_with_finished_setup_only", func(t *testing.T) {
		dir := t.TempDir()
		u := &updateManager{directory: dir}
		if err := os.WriteFile(filepath.Join(dir, "setup.exe"), []byte("ready-installer"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "setup.exe.part.meta"), []byte("stale-meta"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := u.cleanDownloads("setup.exe"); err != nil {
			t.Fatalf("cleanDownloads 失败: %v", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("读取下载目录失败: %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != "setup.exe" {
			t.Fatalf("仅有成品安装包时应删掉孤立 .part.meta，实际残留=%d", len(entries))
		}
	})

	t.Run("empty_keep_clears_all", func(t *testing.T) {
		dir := t.TempDir()
		u := &updateManager{directory: dir}
		for _, name := range []string{"setup.exe", "setup.exe.part", "setup.exe.part.meta", "old.exe"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		if err := u.cleanDownloads(""); err != nil {
			t.Fatalf("cleanDownloads(\"\") 失败: %v", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("读取下载目录失败: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("全清理后仍有残留文件: count=%d", len(entries))
		}
	})

	t.Run("upgraded_clear_all_non_blocking", func(t *testing.T) {
		dir := t.TempDir()
		u := &updateManager{directory: dir}
		for _, name := range []string{"setup.exe.part", "setup.exe.part.meta"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		u.cleanDownloadsNonBlocking(true, "setup.exe")
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("读取下载目录失败: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("升级后全清理未删除 .part 与 .part.meta，残留=%d", len(entries))
		}
	})
}

// TestR340_restart_check_preserves_part_meta_and_resumes_chunks 模拟下载中途关闭并重启应用：
//  1. 首个 updateManager 下载完成 4/6 分片后断连退出，保留 .part 与 .part.meta；
//  2. 重启后的新 updateManager 执行 Check(true) 触发 cleanDownloadsNonBlocking(false, keep)，
//     验证其完整保留 .part 与 .part.meta 同时清理旧版残留；
//  3. 重启后继续 Download() 仅补拉剩余 2 个分片（已完成 4 个分片 0 重复请求），最终校验通过并清理临时文件。
func TestR340_restart_check_preserves_part_meta_and_resumes_chunks(t *testing.T) {
	data := r339TestBytes(12 << 20) // 12 MiB = 6 个 2 MiB 分片
	manifest := updateTestManifest(data)
	manifest_bytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("编码更新清单失败: %v", err)
	}
	asset := manifest.Asset

	root := t.TempDir()
	updates_dir := filepath.Join(root, "updates")
	if err := os.MkdirAll(updates_dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store := trackTestStore(t, &localStore{root: root})
	part_path := filepath.Join(updates_dir, asset.Name+".part")
	meta_path := updatePartMetaPath(part_path)

	// 阶段一：应用关闭前下载完成 4 个分片后遇到断网中断。
	var first_round_chunks atomic.Int32
	u1 := newUpdateManagerWithTrust("0.11.2", store, nil, testUpdateTrust())
	t.Cleanup(u1.Close)
	u1.sourceDefaults = []string{}
	u1.status.Portable = false
	u1.status.InstallTargetBlocked = false
	u1.freeBytes = func(string) (int64, error) { return 1 << 40, nil }
	u1.manifest = &manifest
	u1.client = &http.Client{Transport: r278Transport(func(r *http.Request) (*http.Response, error) {
		start, end, ok := r339ParseRange(r.Header.Get("Range"), asset.Size)
		if !ok {
			return nil, errors.New("connection closed before restart")
		}
		length := end - start + 1
		is_probe := start == 0 && length <= updateRaceProbeBytes
		if !is_probe && first_round_chunks.Add(1) > 4 {
			return nil, errors.New("simulated disconnect before app exit")
		}
		header := http.Header{"Content-Range": []string{fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size)}}
		return &http.Response{
			StatusCode:    http.StatusPartialContent,
			Header:        header,
			ContentLength: length,
			Body:          io.NopCloser(bytes.NewReader(data[start : end+1])),
		}, nil
	})}

	ctx1, cancel1 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel1()
	if err := u1.downloadAssetQuick(ctx1, asset, []string{"https://fast.test/"}); err == nil {
		t.Fatal("阶段一预期断连失败，实际却成功")
	}

	raw_meta_before, err := os.ReadFile(meta_path)
	if err != nil {
		t.Fatalf("阶段一结束后缺少 .part.meta: %v", err)
	}
	var saved_meta updatePartMeta
	if err := json.Unmarshal(raw_meta_before, &saved_meta); err != nil {
		t.Fatalf("解析阶段一 .part.meta 失败: %v", err)
	}
	done_before_restart := map[int]bool{}
	for idx, done := range saved_meta.CompletedChunks {
		if done {
			done_before_restart[idx] = true
		}
	}
	if len(done_before_restart) != 4 {
		t.Fatalf("期望阶段一持久化 4 个已完成分片，实际=%d: %v", len(done_before_restart), saved_meta.CompletedChunks)
	}

	// 放入旧版本残留文件，验证重启后 Check() 的清理逻辑只删旧残留、保留当前版本的 .part 与 .part.meta。
	stale_exe := filepath.Join(updates_dir, "Deep-Legends-Setup-0.11.1.exe")
	stale_meta := filepath.Join(updates_dir, "Deep-Legends-Setup-0.11.1.exe.part.meta")
	for _, stale_path := range []string{stale_exe, stale_meta} {
		if err := os.WriteFile(stale_path, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 阶段二：模拟重启新建 updateManager，先 Check() 再 Download() 跨重启续传。
	var req_mu sync.Mutex
	second_round_chunks := map[int]int{}

	u2 := newUpdateManagerWithTrust("0.11.2", store, nil, testUpdateTrust())
	t.Cleanup(u2.Close)
	u2.sourceDefaults = []string{}
	u2.mirrors = []string{"https://fast.test/"}
	u2.quickDownloads = true
	u2.autoPredownload = false
	u2.status.Portable = false
	u2.status.InstallTargetBlocked = false
	u2.installDetection = updateInstallDetection{Result: "installed", HasUninstaller: true}
	u2.freeBytes = func(string) (int64, error) { return 1 << 40, nil }
	u2.client = &http.Client{Transport: r278Transport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/latest.json") {
			return updateResponse(http.StatusOK, manifest_bytes), nil
		}
		start, end, ok := r339ParseRange(r.Header.Get("Range"), asset.Size)
		if !ok {
			return r278RangeResponse(r, data)
		}
		length := end - start + 1
		is_probe := start == 0 && length <= updateRaceProbeBytes
		if !is_probe {
			chunk_idx := int(start / updateChunkBytes)
			req_mu.Lock()
			second_round_chunks[chunk_idx]++
			req_mu.Unlock()
		}
		header := http.Header{"Content-Range": []string{fmt.Sprintf("bytes %d-%d/%d", start, end, asset.Size)}}
		return &http.Response{
			StatusCode:    http.StatusPartialContent,
			Header:        header,
			ContentLength: length,
			Body:          io.NopCloser(bytes.NewReader(data[start : end+1])),
		}, nil
	})}

	if !u2.Check(true) {
		t.Fatal("重启后 Check(true) 未启动")
	}
	waitUpdateCheck(t, u2)

	if status := u2.Status(); status.State != "available" || status.Latest != manifest.Version {
		t.Fatalf("重启后检查状态异常: %+v", status)
	}
	if _, err := os.Stat(part_path); err != nil {
		t.Fatalf("重启 Check 清理误删了 .part: %v", err)
	}
	raw_meta_after_check, err := os.ReadFile(meta_path)
	if err != nil {
		t.Fatalf("重启 Check 清理误删了 .part.meta: %v", err)
	}
	if !bytes.Equal(raw_meta_after_check, raw_meta_before) {
		t.Fatalf("重启 Check 后 .part.meta 内容被改动")
	}
	for _, stale_path := range []string{stale_exe, stale_meta} {
		if _, err := os.Stat(stale_path); !os.IsNotExist(err) {
			t.Fatalf("重启 Check 未清理旧残留 %s: err=%v", stale_path, err)
		}
	}

	if err := u2.Download(); err != nil {
		t.Fatalf("重启后发起续传失败: %v", err)
	}
	waitUpdateDownload(t, u2)

	if status := u2.Status(); status.State != "ready" {
		t.Fatalf("跨重启续传未完成: status=%+v", status)
	}

	req_mu.Lock()
	for idx := range done_before_restart {
		if count := second_round_chunks[idx]; count > 0 {
			req_mu.Unlock()
			t.Fatalf("重启前已完成分片 %d 在续传时被重复请求 %d 次", idx, count)
		}
	}
	resumed_chunk_count := len(second_round_chunks)
	req_mu.Unlock()
	if resumed_chunk_count != 2 {
		t.Fatalf("跨重启续传应仅补拉剩余 2 个分片，实际请求分片数=%d", resumed_chunk_count)
	}

	final_path := filepath.Join(updates_dir, asset.Name)
	if err := verifyUpdateFile(context.Background(), final_path, asset); err != nil {
		t.Fatalf("跨重启续传后 SHA-256 校验失败: %v", err)
	}
	if _, err := os.Stat(part_path); !os.IsNotExist(err) {
		t.Fatalf("续传完成后残留 .part 文件")
	}
	if _, err := os.Stat(meta_path); !os.IsNotExist(err) {
		t.Fatalf("续传完成后残留 .part.meta 文件")
	}
}
