package dnsgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matthewliu58/SkyCast/internal/config"
)

func testConfig() config.DNSConfig {
	return config.DNSConfig{
		Zone:           "skycast.test",
		TTL:            30,
		FallbackRegion: "bj",
		Regions: []config.Region{
			{Name: "bj", CIDRs: []string{"127.0.0.0/8", "10.1.0.0/16"}},
			{Name: "sh", CIDRs: []string{"10.2.0.0/16"}},
			{Name: "gd", CIDRs: []string{"10.3.0.0/16"}},
		},
		Nodes: []config.Node{
			{Name: "edge-bj-1", IP: "10.0.0.11", Region: "bj", Weight: 100},
			{Name: "edge-bj-2", IP: "10.0.0.12", Region: "bj", Weight: 50},
			{Name: "edge-sh-1", IP: "10.0.0.21", Region: "sh", Weight: 100},
			// gd 区域没有节点，不应生成对应的 view 与 zone。
		},
		Domains: []config.Domain{
			{Name: "cdn.skycast.test", TTL: 20},
			{Name: "live.skycast.test"},
		},
	}
}

func TestGenerateZonesPerRegion(t *testing.T) {
	res, err := Generate(testConfig())
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if _, ok := res.Zones["skycast.test.bj.zone"]; !ok {
		t.Fatalf("缺少北京 zone, 实际 %v", keys(res.Zones))
	}
	if _, ok := res.Zones["skycast.test.sh.zone"]; !ok {
		t.Fatalf("缺少上海 zone, 实际 %v", keys(res.Zones))
	}
	if _, ok := res.Zones["skycast.test.gd.zone"]; ok {
		t.Fatal("没有节点的区域不应生成 zone")
	}
	if _, ok := res.Zones["skycast.test.default.zone"]; !ok {
		t.Fatal("缺少兜底 zone")
	}

	bj := res.Zones["skycast.test.bj.zone"]
	if !strings.Contains(bj, "10.0.0.11") || !strings.Contains(bj, "10.0.0.12") {
		t.Fatalf("北京 zone 缺少本区域节点:\n%s", bj)
	}
	if strings.Contains(bj, "10.0.0.21") {
		t.Fatalf("北京 zone 不应包含上海节点:\n%s", bj)
	}
	if !strings.Contains(bj, "cdn\t20\tIN\tA\t10.0.0.11") {
		t.Fatalf("域名级 TTL 未生效:\n%s", bj)
	}
	if !strings.Contains(bj, "$TTL 30") {
		t.Fatalf("缺少默认 TTL:\n%s", bj)
	}
	if !strings.Contains(bj, "IN\tSOA") || !strings.Contains(bj, "IN\tNS") {
		t.Fatalf("zone 缺少 SOA/NS:\n%s", bj)
	}
}

func TestGenerateCorefileViews(t *testing.T) {
	res, err := Generate(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	cf := res.Corefile
	for _, want := range []string{
		"skycast.test:53 {",
		"view bj {",
		"incidr(client_ip(), '10.1.0.0/16')",
		"view sh {",
		"file zones/skycast.test.bj.zone",
		"view default {",
		"file zones/skycast.test.default.zone",
	} {
		if !strings.Contains(cf, want) {
			t.Fatalf("Corefile 缺少片段 %q:\n%s", want, cf)
		}
	}
	if strings.Contains(cf, "view gd {") {
		t.Fatal("没有节点的区域不应生成 view")
	}
	// view 块里只能有 expr：file 必须位于 server 块层级，否则 CoreDNS 解析失败。
	if strings.Contains(cf, "\t\tfile zones") {
		t.Fatalf("file 指令不应出现在 view 块内:\n%s", cf)
	}
	// health 会真实监听端口，只能声明一次。
	if n := strings.Count(cf, "health :8081"); n != 1 {
		t.Fatalf("health 应只声明一次，实际 %d 次:\n%s", n, cf)
	}
	// 每个区域一个 server 块：bj/sh/default 共 3 个。
	if n := strings.Count(cf, "skycast.test:53 {"); n != 3 {
		t.Fatalf("server 块数量应为 3，实际 %d:\n%s", n, cf)
	}
}

func TestWriteAndCleanupStaleZones(t *testing.T) {
	dir := t.TempDir()
	res, err := Generate(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := res.Write(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Corefile")); err != nil {
		t.Fatalf("Corefile 未生成: %v", err)
	}
	for name := range res.Zones {
		if _, err := os.Stat(filepath.Join(dir, "zones", name)); err != nil {
			t.Fatalf("zone %s 未生成: %v", name, err)
		}
	}

	// 再生成一次：本次只保留 bj 区域，旧的 sh zone 应被清理。
	cfg := testConfig()
	cfg.Regions = cfg.Regions[:1]
	cfg.Nodes = cfg.Nodes[:2]
	res2, err := Generate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := res2.Write(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "zones", "skycast.test.sh.zone")); !os.IsNotExist(err) {
		t.Fatalf("过期的 zone 文件应被清理, err=%v", err)
	}
}

func TestRecordLabel(t *testing.T) {
	cases := []struct{ name, zone, want string }{
		{"cdn.skycast.test", "skycast.test.", "cdn"},
		{"skycast.test", "skycast.test.", "@"},
		{"other.example.com", "skycast.test.", "other.example.com."},
	}
	for _, c := range cases {
		if got := recordLabel(c.name, c.zone); got != c.want {
			t.Fatalf("recordLabel(%q,%q) = %q, 期望 %q", c.name, c.zone, got, c.want)
		}
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
