package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 这些测试保证仓库自带的示例配置始终可用（字段拼写、取值合法性）。

func TestLoadRepositoryEdgeConfig(t *testing.T) {
	cfg, err := LoadEdge(filepath.Join("..", "..", "config", "edge.json"))
	if err != nil {
		t.Fatalf("加载 config/edge.json 失败: %v", err)
	}
	if cfg.Listen != ":8080" {
		t.Fatalf("listen = %q", cfg.Listen)
	}
	if got := cfg.OriginList(); len(got) != 1 || got[0] != "http://127.0.0.1:9000" {
		t.Fatalf("源站列表 = %v", got)
	}
	if cfg.Cache.Policy != "lru" || cfg.Cache.MaxBytes != 268435456 {
		t.Fatalf("缓存配置 = %+v", cfg.Cache)
	}
	if cfg.OriginTimeout.Std() != 10*time.Second {
		t.Fatalf("originTimeout = %v", cfg.OriginTimeout.Std())
	}
	if cfg.Live.Prefetch != 3 {
		t.Fatalf("live.prefetch = %d", cfg.Live.Prefetch)
	}
}

func TestLoadRepositoryDNSConfig(t *testing.T) {
	cfg, err := LoadDNS(filepath.Join("..", "..", "config", "dns.json"))
	if err != nil {
		t.Fatalf("加载 config/dns.json 失败: %v", err)
	}
	if cfg.Zone != "skycast.test" {
		t.Fatalf("zone = %q", cfg.Zone)
	}
	if len(cfg.Nodes) != 5 || len(cfg.Regions) != 3 || len(cfg.Domains) != 2 {
		t.Fatalf("配置规模不符: nodes=%d regions=%d domains=%d", len(cfg.Nodes), len(cfg.Regions), len(cfg.Domains))
	}
	if cfg.MaxAnswers != 2 || cfg.MaxTTL != 60 {
		t.Fatalf("调度参数 = maxAnswers %d maxTTL %d", cfg.MaxAnswers, cfg.MaxTTL)
	}
}

func TestEdgeDefaultsAndValidation(t *testing.T) {
	var cfg EdgeConfig
	cfg.Origin = "http://origin.local:9000/"
	cfg.applyEdgeDefaults()
	if err := cfg.validate(); err != nil {
		t.Fatalf("默认值应通过校验: %v", err)
	}
	if cfg.Cache.Dir == "" || cfg.Cache.Policy != "lru" || cfg.Listen != ":8080" {
		t.Fatalf("默认值未生效: %+v", cfg)
	}

	bad := EdgeConfig{}
	bad.applyEdgeDefaults()
	if err := bad.validate(); err == nil {
		t.Fatal("缺少源站时应报错")
	}

	badPolicy := EdgeConfig{Origin: "http://o:9000", Cache: CacheConfig{Policy: "random"}}
	badPolicy.applyEdgeDefaults()
	if err := badPolicy.validate(); err == nil {
		t.Fatal("非法策略应报错")
	}
}

func TestLoadRepositoryRelayConfig(t *testing.T) {
	cfg, err := LoadEdge(filepath.Join("..", "..", "config", "relay.json"))
	if err != nil {
		t.Fatalf("加载 config/relay.json 失败: %v", err)
	}
	if !cfg.IsRelay() || cfg.Listen != ":8090" {
		t.Fatalf("relay 配置不符: role=%q listen=%q", cfg.Role, cfg.Listen)
	}
	if cfg.Live.DirectFromOrigin {
		t.Fatal("relay 不应开启直播直连模式")
	}

	edgeCfg, err := LoadEdge(filepath.Join("..", "..", "config", "edge-relay.json"))
	if err != nil {
		t.Fatalf("加载 config/edge-relay.json 失败: %v", err)
	}
	if got := edgeCfg.OriginList(); len(got) != 1 || got[0] != "http://127.0.0.1:8090" {
		t.Fatalf("edge-relay 上游应指向 relay: %v", got)
	}
}

func TestRelayRoleDefaultsAndValidation(t *testing.T) {
	var cfg EdgeConfig
	cfg.Role = "relay"
	cfg.Origin = "http://origin.local:9000"
	cfg.applyEdgeDefaults()
	if err := cfg.validate(); err != nil {
		t.Fatalf("relay 默认值应通过校验: %v", err)
	}
	if cfg.Node != "relay-1" || cfg.Listen != ":8090" {
		t.Fatalf("relay 默认值未生效: node=%q listen=%q", cfg.Node, cfg.Listen)
	}
	if cfg.Cache.Dir != "./data/relay/vod" || cfg.Cache.LiveDir != "./data/relay/live" {
		t.Fatalf("relay 缓存目录应与边缘隔离: %+v", cfg.Cache)
	}

	badRole := EdgeConfig{Role: "middle", Origin: "http://o:9000"}
	badRole.applyEdgeDefaults()
	if err := badRole.validate(); err == nil {
		t.Fatal("非法 role 应报错")
	}

	direct := EdgeConfig{Role: "relay", Origin: "http://o:9000"}
	direct.Live.DirectFromOrigin = true
	direct.applyEdgeDefaults()
	if err := direct.validate(); err == nil {
		t.Fatal("relay + directFromOrigin 应报错")
	}
}

func TestDNSValidation(t *testing.T) {
	cfg := DNSConfig{
		Zone:    "skycast.test",
		Regions: []Region{{Name: "bj"}},
		Nodes:   []Node{{Name: "n1", IP: "10.0.0.1", Region: "unknown", Weight: 1}},
		Domains: []Domain{{Name: "cdn.skycast.test"}},
	}
	if err := cfg.validate(); err == nil {
		t.Fatal("节点引用未定义区域应报错")
	}

	dup := DNSConfig{
		Regions: []Region{{Name: "bj"}},
		Nodes: []Node{
			{Name: "n1", IP: "10.0.0.1", Region: "bj", Weight: 1},
			{Name: "n1", IP: "10.0.0.2", Region: "bj", Weight: 1},
		},
		Domains: []Domain{{Name: "cdn.skycast.test"}},
	}
	if err := dup.validate(); err == nil {
		t.Fatal("重复节点名应报错")
	}
}

func TestDurationParse(t *testing.T) {
	var d Duration
	if err := d.UnmarshalJSON([]byte(`"250ms"`)); err != nil {
		t.Fatal(err)
	}
	if d.Std() != 250*time.Millisecond {
		t.Fatalf("解析结果 = %v", d.Std())
	}
	if err := d.UnmarshalJSON([]byte(`3`)); err != nil {
		t.Fatal(err)
	}
	if d.Std() != 3*time.Second {
		t.Fatalf("秒数应被解析为 3s, 实际 %v", d.Std())
	}
	if err := d.UnmarshalJSON([]byte(`"abc"`)); err == nil {
		t.Fatal("非法时长应报错")
	}
}

func TestUnknownFieldRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(path, []byte(`{"origin":"http://o:9000","unknownField":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEdge(path); err == nil {
		t.Fatal("未知字段应被拒绝，避免配置静默失效")
	}
}
