package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func r325Fixture(t *testing.T, name string, out any) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "r325", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func newR325ARAMKitProvider(t *testing.T, extraFiles map[string][]byte) (*championProvider, map[string]int, *sync.Mutex) {
	t.Helper()
	p := newChampionProvider()
	var versions aramkitVersions
	r325Fixture(t, "versions", &versions)
	v, err := selectARAMKitVersion(versions)
	if err != nil {
		t.Fatal(err)
	}

	files := map[string][]byte{
		"/data/versions.json": r325Fixture(t, "versions", nil),
		"/" + v.ResourcePath + "/zh-CN/resources/augments.json":                   r325Fixture(t, "augment-resources", nil),
		"/" + v.DataPath + "/stats/all/champion-details/145.json":                 r325Fixture(t, "champion-145", nil),
		"/" + v.DataPath + "/stats/all/champion-details/145-single-augments.json": r325Fixture(t, "champion-145-single-augments", nil),
		"/" + v.DataPath + "/stats/all/champion-details/86.json":                  r325Fixture(t, "champion-86", nil),
		"/" + v.DataPath + "/stats/all/champion-details/86-single-augments.json":  r325Fixture(t, "champion-86-single-augments", nil),
		"/" + v.DataPath + "/stats/all/fun-stats.json":                            r325Fixture(t, "fun-stats", nil),
		"/" + v.DataPath + "/stats/all/champion-rankings.json":                    r325Fixture(t, "champion-rankings", nil),
	}
	// R326 T22：流派装备图标按同版 items 资源解析，helper 默认提供完整装备资源夹具（含 126697 等六位模式专用 ID），extraFiles 可覆盖。
	itemResources, itemErr := os.ReadFile(filepath.Join("testdata", "r307", "item-resources.json"))
	if itemErr != nil {
		t.Fatal(itemErr)
	}
	files["/"+v.ResourcePath+"/zh-CN/resources/items.json"] = itemResources
	for k, val := range extraFiles {
		files[k] = val
	}

	calls := map[string]int{}
	var mu sync.Mutex
	p.client = &http.Client{Transport: r307Transport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != aramkitDataCN {
			t.Fatalf("unexpected ARAMKit host: %s", req.URL.Host)
		}
		b, ok := files[req.URL.Path]
		if !ok {
			return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
		mu.Lock()
		calls[req.URL.Path]++
		mu.Unlock()
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(b))),
		}, nil
	})}
	p.aramkitClient().dir = t.TempDir()
	return p, calls, &mu
}

func TestR325ARAMKitSingleAugmentsOnDemandAndDiskCache(t *testing.T) {
	p, calls, mu := newR325ARAMKitProvider(t, nil)
	c := p.aramkitClient()
	v, err := c.current(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// 1. 按需只拉卡莎(145)单个英雄的 single-augments。
	builds, err := p.loadARAMKitSingleAugments(context.Background(), v, 145)
	if err != nil {
		t.Fatal(err)
	}
	bee, ok := builds[3086]
	if !ok || bee.SampleCount != 603290 || len(bee.Archetypes) == 0 {
		t.Fatalf("unexpected 3086 build: ok=%v build=%+v", ok, bee)
	}
	if bee.Archetypes[0].Key != "ap" || bee.Archetypes[0].WinRate != 0.588 {
		t.Fatalf("unexpected top archetype: %+v", bee.Archetypes[0])
	}

	saPath := "/" + v.DataPath + "/stats/all/champion-details/145-single-augments.json"
	mu.Lock()
	if calls[saPath] != 1 {
		t.Fatalf("expected 1 network fetch for 145-single-augments, got %d", calls[saPath])
	}
	for reqPath := range calls {
		if strings.HasSuffix(reqPath, "-single-augments.json") && reqPath != saPath {
			t.Fatalf("unexpected batch prefetch request: %s", reqPath)
		}
	}
	mu.Unlock()

	// 校验原始大字节未常驻 c.memory，同时已落盘到按 dataPath 组织的磁盘缓存。
	diskFile := filepath.Join(c.dir, filepath.FromSlash(strings.TrimPrefix(saPath, "/")))
	if _, err := os.Stat(diskFile); err != nil {
		t.Fatalf("expected disk cache at %s: %v", diskFile, err)
	}
	c.mu.Lock()
	if _, leaked := c.memory[strings.TrimPrefix(saPath, "/")]; leaked {
		c.mu.Unlock()
		t.Fatal("raw single-augments bytes should not be retained in c.memory")
	}
	c.mu.Unlock()

	// 2. 再次查询命中内存精简缓存，不再请求网络。
	if _, err := p.loadARAMKitSingleAugments(context.Background(), v, 145); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if calls[saPath] != 1 {
		t.Fatalf("memory cache hit should not fetch network, got %d", calls[saPath])
	}
	mu.Unlock()

	// 3. 模拟重启清空内存缓存，验证命中磁盘缓存仍不再请求网络。
	c.mu.Lock()
	c.singleAugments = map[string]map[int]aramkitSingleAugmentBuild{}
	c.memory = map[string][]byte{}
	c.mu.Unlock()

	buildsFromDisk, err := p.loadARAMKitSingleAugments(context.Background(), v, 145)
	if err != nil {
		t.Fatal(err)
	}
	if buildsFromDisk[3086].SampleCount != 603290 {
		t.Fatalf("disk cache returned corrupted data: %+v", buildsFromDisk[3086])
	}
	mu.Lock()
	if calls[saPath] != 1 {
		t.Fatalf("disk cache hit should not fetch network, got %d", calls[saPath])
	}
	mu.Unlock()
}

func TestR325ARAMKitFunStatsDuos(t *testing.T) {
	p, calls, mu := newR325ARAMKitProvider(t, nil)

	duos, patch, err := p.loadARAMKitDuoSynergies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if patch != "26.23" {
		t.Fatalf("patch=%q want 26.23", patch)
	}
	if len(duos) != 10 {
		t.Fatalf("expected 10 best duos, got %d", len(duos))
	}
	if duos[0].ChampionA != 201 || duos[0].ChampionB != 804 || duos[0].Delta != 0.043 {
		t.Fatalf("unexpected top duo: %+v", duos[0])
	}

	// 二次调用命中缓存不重复拉取。
	if _, _, err := p.loadARAMKitDuoSynergies(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	funStatsCalls := 0
	for k, n := range calls {
		if strings.HasSuffix(k, "/fun-stats.json") {
			funStatsCalls += n
		}
	}
	if funStatsCalls != 1 {
		t.Fatalf("expected 1 fun-stats fetch, got %d", funStatsCalls)
	}
}
