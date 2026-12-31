package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
)

type official_index_row struct {
	Title string `json:"sTitle"`
	URL   string `json:"sRedirectURL"`
}

func build_official_index_json(rows []official_index_row) []byte {
	payload := map[string]any{
		"status": 0,
		"data": map[string]any{
			"result": rows,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return raw
}

// 验证官方索引请求常量使用单次 num=48，前 16 条均为无关/云顶公告且第 17 条为国服版本公告时能正确解析，
// 同时验证无有效行、纯 JSON 正文含括号、JSONP 壳及非白名单来源的处理。
func TestOfficialPatchIndexParamsOffsetParenthesesAndWhitelist(t *testing.T) {
	parsed, err := url.Parse(officialPatchIndex)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if parsed.Scheme != "https" || parsed.Host != "apps.game.qq.com" || query.Get("num") != "48" || query.Get("page") != "1" || query.Get("target") != "24" || query.Get("source") != "web_pc" || query.Get("r0") != "jsonp" {
		t.Fatalf("官方索引请求参数不符: %s", officialPatchIndex)
	}

	// 构造前 16 条均为云顶/无关公告（且标题内含括号），第 17 条为 26.24，第 37 条为 26.23 的纯 JSON 响应。
	rows := make([]official_index_row, 0, 48)
	for i := 1; i <= 16; i++ {
		rows = append(rows, official_index_row{
			Title: fmt.Sprintf("云顶之弈(S13赛季)第%d条更新说明(测试)", i),
			URL:   fmt.Sprintf("https://lol.qq.com/gicp/news/410/%d.html", 37100000+i),
		})
	}
	rows = append(rows, official_index_row{
		Title: "26.24版本更新公告",
		URL:   "https://lol.qq.com/gicp/news/410/37104441.html",
	})
	for i := 18; i <= 36; i++ {
		rows = append(rows, official_index_row{
			Title: fmt.Sprintf("金铲铲与活动公告(%d)", i),
			URL:   fmt.Sprintf("https://lol.qq.com/gicp/news/410/%d.html", 37100000+i),
		})
	}
	rows = append(rows, official_index_row{
		Title: "26.23版本更新公告",
		URL:   "https://lol.qq.com/gicp/news/410/37102797.html",
	})

	pureJSON := build_official_index_json(rows)
	version, targetURL, err := readOfficialPatchURL(pureJSON)
	if err != nil || version != "26.24" || targetURL != "https://lol.qq.com/gicp/news/410/37104441.html" {
		t.Fatalf("纯 JSON（正文含括号、第 17 条命中）解析失败: version=%q url=%q err=%v", version, targetURL, err)
	}

	// JSONP 包装（含分号与正文括号）保持兼容。
	jsonp := append(append([]byte("  jQuery123_456("), pureJSON...), []byte("); \n")...)
	version, targetURL, err = readOfficialPatchURL(jsonp)
	if err != nil || version != "26.24" || targetURL != "https://lol.qq.com/gicp/news/410/37104441.html" {
		t.Fatalf("JSONP 包装解析失败: version=%q url=%q err=%v", version, targetURL, err)
	}

	// 无有效行（全部为云顶/无关公告或空列表）返回错误。
	if _, _, err := readOfficialPatchURL(build_official_index_json(rows[:16])); err == nil {
		t.Fatal("仅含无关公告的索引不应返回成功")
	}
	if _, _, err := readOfficialPatchURL(build_official_index_json(nil)); err == nil {
		t.Fatal("空索引不应返回成功")
	}

	// 非法壳/脚本片段即使包含括号也不应被解包或通过。
	for _, bad := range [][]byte{
		[]byte(`<html><body>alert(1)</body></html>`),
		[]byte(`callback(alert(1))`),
		append(append([]byte(`callback(`), pureJSON...), []byte(`);evil()`)...),
	} {
		if _, _, err := readOfficialPatchURL(bad); err == nil {
			t.Fatalf("非法脚本或损坏响应被错误接受: %s", string(bad))
		}
	}

	// 白名单校验：高版本但非白名单来源被忽略，仅接受合规 https://lol.qq.com/gicp/news/410/*.html。
	whitelistRows := []official_index_row{
		{Title: "99.99版本更新公告", URL: "https://evil.example/gicp/news/410/99999999.html"},
		{Title: "99.98版本更新公告", URL: "http://lol.qq.com/gicp/news/410/99999998.html"},
		{Title: "99.97版本更新公告", URL: "https://lol.qq.com/gicp/news/410/99999997.html?x=1"},
		{Title: "99.96版本更新公告", URL: "https://lol.qq.com.evil.example/gicp/news/410/99999996.html"},
		{Title: "26.24版本更新公告", URL: "https://lol.qq.com/gicp/news/410/37104441.html"},
	}
	version, targetURL, err = readOfficialPatchURL(build_official_index_json(whitelistRows))
	if err != nil || version != "26.24" || targetURL != "https://lol.qq.com/gicp/news/410/37104441.html" {
		t.Fatalf("白名单过滤失败: version=%q url=%q err=%v", version, targetURL, err)
	}
	if _, _, err := readOfficialPatchURL(build_official_index_json(whitelistRows[:4])); err == nil {
		t.Fatal("仅有非白名单来源时不应返回成功")
	}
}

// 验证单次索引拉取对当前版本（不重复拉正文）与未来版本（离线样本正常解析）的行为。
func TestFetchLatestOfficialPatchNotesCurrentAndFutureVersion(t *testing.T) {
	rows := make([]official_index_row, 0, 17)
	for i := 1; i <= 16; i++ {
		rows = append(rows, official_index_row{
			Title: fmt.Sprintf("云顶之弈(版本%d)公告", i),
			URL:   fmt.Sprintf("https://lol.qq.com/gicp/news/410/%d.html", 37100000+i),
		})
	}
	rows = append(rows, official_index_row{
		Title: "26.24版本更新公告",
		URL:   "https://lol.qq.com/gicp/news/410/37104441.html",
	})

	// 1) 当前已是 26.24：仅请求 1 次索引（num=48），不拉取正文，返回 nil。
	var currentCalls atomic.Int32
	currentClient := &http.Client{Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		currentCalls.Add(1)
		if r.URL.String() != officialPatchIndex {
			t.Fatalf("unexpected URL for current version check: %s", r.URL.String())
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Request:    r,
			Body:       io.NopCloser(bytes.NewReader(build_official_index_json(rows))),
		}, nil
	})}
	docs, err := fetchLatestOfficialPatchNotes(context.Background(), currentClient, "26.24")
	if err != nil || docs != nil || currentCalls.Load() != 1 {
		t.Fatalf("当前版本检查异常: docs=%v err=%v calls=%d", docs, err, currentCalls.Load())
	}

	// 2) 未来版本（模拟 27.01 发布后索引出现）：先请求 1 次索引再拉取正文，正确解析版本文档。
	futureURL := "https://lol.qq.com/gicp/news/410/37990001.html"
	futureRows := append(append([]official_index_row(nil), rows...), official_index_row{
		Title: "27.01版本更新公告",
		URL:   futureURL,
	})
	futureArticle := []byte(`<h1 class="art-tit">27.01版本更新公告</h1><span class="art-time" data="2027-01-06"></span><div id="article"><h3>海克斯大乱斗</h3><p>国服27.01离线测试样本</p><h4>平衡性调整</h4><ul><li>示例条目</li></ul></div>`)
	var futureCalls atomic.Int32
	futureClient := &http.Client{Transport: gameplayRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		futureCalls.Add(1)
		switch r.URL.String() {
		case officialPatchIndex:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Request:    r,
				Body:       io.NopCloser(bytes.NewReader(build_official_index_json(futureRows))),
			}, nil
		case futureURL:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Request:    r,
				Body:       io.NopCloser(bytes.NewReader(futureArticle)),
			}, nil
		default:
			t.Fatalf("unexpected URL for future version check: %s", r.URL.String())
			return nil, nil
		}
	})}
	docs, err = fetchLatestOfficialPatchNotes(context.Background(), futureClient, "26.24")
	if err != nil || len(docs) != 1 || docs[0].Version != "27.01" || docs[0].PublishedAt != "2027-01-06" || futureCalls.Load() != 2 {
		t.Fatalf("未来版本解析异常: docs=%+v err=%v calls=%d", docs, err, futureCalls.Load())
	}
}
