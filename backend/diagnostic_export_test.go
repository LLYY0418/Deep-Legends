package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// chunked_reader 限制每次 Read 返回的最大字节数，用于测试跨块保持行首状态。
type chunked_reader struct {
	data  []byte
	limit int
	err   error
}

func (r *chunked_reader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		return 0, io.EOF
	}
	n := len(p)
	if n > r.limit {
		n = r.limit
	}
	if n > len(r.data) {
		n = len(r.data)
	}
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

// failing_short_writer 模拟写入固定字节后发生短写或返回错误，用于验证错误传播。
type failing_short_writer struct {
	allow_bytes int
	short_write bool
	err         error
	written     int
}

func (w *failing_short_writer) Write(p []byte) (int, error) {
	if w.allow_bytes > 0 {
		if len(p) <= w.allow_bytes {
			w.allow_bytes -= len(p)
			w.written += len(p)
			return len(p), nil
		}
		n := w.allow_bytes
		w.allow_bytes = 0
		w.written += n
		if w.short_write {
			return n, nil
		}
		return n, w.err
	}
	if w.short_write {
		return 0, nil
	}
	return 0, w.err
}

func TestDiagnosticExportLeadingNULSanitizeStreamAndKeepSourceIntact(t *testing.T) {
	root := t.TempDir()
	logs_dir := filepath.Join(root, "logs")
	if err := os.MkdirAll(logs_dir, 0o700); err != nil {
		t.Fatal(err)
	}
	log_path := filepath.Join(logs_dir, "diagnostics.jsonl")

	// 合成数据：正常行、332 个行首 NUL + JSON（含 CRLF）、行中含 NUL 的非前导行、无末尾换行的末行。
	nul_prefix := bytes.Repeat([]byte{0}, 332)
	line_normal := []byte("{\"event\":\"before\",\"ok\":true}\n")
	line_nul_crlf := append(append([]byte{}, nul_prefix...), []byte("{\"event\":\"lp_history_load\",\"count\":3}\r\n")...)
	line_mid_nul := []byte("{\"event\":\"mid_nul\",\"raw\":\"a\x00b\"}\n")
	line_no_trailing_nl := append(bytes.Repeat([]byte{0}, 5), []byte("{\"event\":\"tail_no_nl\"}")...)

	var raw_file bytes.Buffer
	raw_file.Write(line_normal)
	raw_file.Write(line_nul_crlf)
	raw_file.Write(line_mid_nul)
	raw_file.Write(line_no_trailing_nl)
	original_bytes := append([]byte(nil), raw_file.Bytes()...)

	if err := os.WriteFile(log_path, original_bytes, 0o600); err != nil {
		t.Fatal(err)
	}

	store := trackTestStore(t, &localStore{root: root})
	snapshot, err := store.snapshotDiagnosticExport()
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.close()

	// 末行缺少换行符，snapshot.size 应为原文件长度 + 1。
	expected_size := int64(len(original_bytes) + 1)
	if snapshot.size != expected_size {
		t.Fatalf("snapshot.size = %d, want %d", snapshot.size, expected_size)
	}

	var out bytes.Buffer
	written, err := snapshot.writeTo(&out)
	if err != nil {
		t.Fatalf("writeTo err = %v", err)
	}
	if written != expected_size || int64(out.Len()) != expected_size {
		t.Fatalf("written=%d out.Len=%d want=%d", written, out.Len(), expected_size)
	}

	// 验证逐行输出：行首 NUL 等长替换为空格，CRLF 保留，行中 NUL 不篡改，末行补 \n。
	var want bytes.Buffer
	want.Write(line_normal)
	want.Write(bytes.Repeat([]byte{' '}, 332))
	want.WriteString("{\"event\":\"lp_history_load\",\"count\":3}\r\n")
	want.Write(line_mid_nul)
	want.Write(bytes.Repeat([]byte{' '}, 5))
	want.WriteString("{\"event\":\"tail_no_nl\"}\n")
	if !bytes.Equal(out.Bytes(), want.Bytes()) {
		t.Fatalf("exported output mismatch:\ngot  = %q\nwant = %q", out.Bytes(), want.Bytes())
	}

	// 验证第 2 行（原 332 个行首 NUL）与末行均可被标准 JSON 解析。
	lines := bytes.Split(bytes.TrimSuffix(out.Bytes(), []byte{'\n'}), []byte{'\n'})
	if len(lines) != 4 {
		t.Fatalf("line count = %d, want 4", len(lines))
	}
	var parsed_lp map[string]any
	if err := json.Unmarshal(lines[1], &parsed_lp); err != nil || parsed_lp["event"] != "lp_history_load" {
		t.Fatalf("failed to parse sanitized lp_history_load line: %q err=%v", lines[1], err)
	}
	var parsed_tail map[string]any
	if err := json.Unmarshal(lines[3], &parsed_tail); err != nil || parsed_tail["event"] != "tail_no_nl" {
		t.Fatalf("failed to parse sanitized tail line: %q err=%v", lines[3], err)
	}

	// 验证原文件逐字节未被修改。
	after_bytes, err := os.ReadFile(log_path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after_bytes, original_bytes) {
		t.Fatal("source diagnostic log file was modified during export")
	}

	// 验证 HTTP 导出路径的 Content-Length 与实际输出字节数一致。
	a := &app{storage: store}
	recorder := httptest.NewRecorder()
	a.handleDiagnosticLog(recorder, httptest.NewRequest(http.MethodGet, "/api/diagnostics/log", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if got_len := recorder.Header().Get("Content-Length"); got_len != fmt.Sprint(recorder.Body.Len()) {
		t.Fatalf("Content-Length = %q, body len = %d", got_len, recorder.Body.Len())
	}
}

func TestDiagnosticExportLeadingNULReaderCrossChunkAndErrorPropagation(t *testing.T) {
	// 覆盖跨块 332 个行首 NUL、纯无 NUL 块快速路径、前导空格后紧跟 NUL 不篡改、CRLF 保留与纯 NUL 行。
	input := bytes.Join([][]byte{
		[]byte("{\"event\":\"plain_fast_path_1\"}"),
		append(bytes.Repeat([]byte{0}, 332), []byte("{\"event\":\"lp_history_load\"}\r")...),
		[]byte(" \x00{\"event\":\"space_before_nul\"}"),
		[]byte("{\"event\":\"inner_nul\",\"v\":\"x\x00y\"}\r"),
		bytes.Repeat([]byte{0}, 10),
		[]byte("{\"event\":\"plain_fast_path_2\"}"),
	}, []byte{'\n'})

	want := bytes.Join([][]byte{
		[]byte("{\"event\":\"plain_fast_path_1\"}"),
		append(bytes.Repeat([]byte{' '}, 332), []byte("{\"event\":\"lp_history_load\"}\r")...),
		[]byte(" \x00{\"event\":\"space_before_nul\"}"),
		[]byte("{\"event\":\"inner_nul\",\"v\":\"x\x00y\"}\r"),
		bytes.Repeat([]byte{' '}, 10),
		[]byte("{\"event\":\"plain_fast_path_2\"}"),
	}, []byte{'\n'})

	for _, chunk_size := range []int{1, 7, 13, 64, 256, 4096} {
		reader := new_leading_nul_reader(&chunked_reader{data: input, limit: chunk_size})
		got, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("chunk_size=%d err=%v", chunk_size, err)
		}
		if len(got) != len(input) || !bytes.Equal(got, want) {
			t.Fatalf("chunk_size=%d mismatch: len=%d want_len=%d", chunk_size, len(got), len(want))
		}
	}

	// 验证底层读错误原样传播。
	boom := errors.New("synthetic read error")
	reader := new_leading_nul_reader(&chunked_reader{data: []byte("\x00\x00abc"), limit: 2, err: boom})
	got, err := io.ReadAll(reader)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if string(got) != "  abc" {
		t.Fatalf("partial read = %q, want %q", got, "  abc")
	}
}

func TestDiagnosticExportWriteToShortWriteAndNewlineFailure(t *testing.T) {
	root := t.TempDir()
	logs_dir := filepath.Join(root, "logs")
	if err := os.MkdirAll(logs_dir, 0o700); err != nil {
		t.Fatal(err)
	}
	log_path := filepath.Join(logs_dir, "diagnostics.jsonl")
	raw := append(bytes.Repeat([]byte{0}, 16), []byte("{\"event\":\"short_write_case\"}")...)
	if err := os.WriteFile(log_path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	store := trackTestStore(t, &localStore{root: root})
	snapshot, err := store.snapshotDiagnosticExport()
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.close()

	// 正文阶段发生短写，应返回 io.ErrShortWrite。
	short_body := &failing_short_writer{allow_bytes: 10, short_write: true}
	written, err := snapshot.writeTo(short_body)
	if !errors.Is(err, io.ErrShortWrite) || written != 10 {
		t.Fatalf("short body write: written=%d err=%v, want 10 and ErrShortWrite", written, err)
	}

	// 补末换行阶段发生短写，应返回 io.ErrShortWrite。
	snapshot2, err := store.snapshotDiagnosticExport()
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot2.close()
	short_nl := &failing_short_writer{allow_bytes: len(raw), short_write: true}
	written, err = snapshot2.writeTo(short_nl)
	if !errors.Is(err, io.ErrShortWrite) || written != int64(len(raw)) {
		t.Fatalf("short newline write: written=%d err=%v, want %d and ErrShortWrite", written, err, len(raw))
	}

	// 补末换行阶段发生写入错误，应原样传播错误。
	snapshot3, err := store.snapshotDiagnosticExport()
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot3.close()
	write_err := errors.New("synthetic newline write error")
	err_nl := &failing_short_writer{allow_bytes: len(raw), err: write_err}
	written, err = snapshot3.writeTo(err_nl)
	if !errors.Is(err, write_err) || written != int64(len(raw)) {
		t.Fatalf("newline error write: written=%d err=%v, want %d and %v", written, err, len(raw), write_err)
	}

	// 再次核对原文件未被修改。
	after, err := os.ReadFile(log_path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, raw) || strings.Contains(string(after), "  ") {
		t.Fatal("source file changed after failed export attempts")
	}
}
