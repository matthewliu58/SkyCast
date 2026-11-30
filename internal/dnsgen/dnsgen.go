// Package dnsgen 把统一的调度配置渲染成 CoreDNS GeoDNS 部署文件：
// 一份 Corefile（view 插件按客户端 IP 选择区域）+ 若干区域 zone 文件。
//
// 这样 HTTP DNS 与 GeoDNS 共用同一份 config/dns.json，避免两套配置漂移。
package dnsgen

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/matthewliu58/SkyCast/internal/config"
)

// Result 是生成结果：Corefile 内容 + 文件名到 zone 内容的映射。
type Result struct {
	Corefile string
	Zones    map[string]string
}

// Generate 渲染 CoreDNS 配置。
func Generate(cfg config.DNSConfig) (Result, error) {
	if strings.TrimSpace(cfg.Zone) == "" {
		return Result{}, fmt.Errorf("dnsgen: 缺少 zone 配置")
	}
	zone := strings.TrimSuffix(cfg.Zone, ".") + "."
	serial := time.Now().Format("20060102") + "01"
	res := Result{Zones: make(map[string]string)}

	for _, region := range cfg.Regions {
		nodes := nodesInRegion(cfg.Nodes, region.Name)
		if len(nodes) == 0 {
			continue
		}
		res.Zones[zoneFileName(cfg.Zone, region.Name)] = renderZone(cfg, zone, serial, region.Name, nodes)
	}

	fallback := nodesInRegion(cfg.Nodes, cfg.FallbackRegion)
	if len(fallback) == 0 {
		fallback = cfg.Nodes
	}
	res.Zones[zoneFileName(cfg.Zone, "default")] = renderZone(cfg, zone, serial, "default", fallback)
	res.Corefile = renderCorefile(cfg, zone)
	return res, nil
}

// Write 把生成结果写入目录：<dir>/Corefile 与 <dir>/zones/*.zone。
// 多余的旧 zone 文件会被清理，保证目录内容与配置一致。
func (r Result) Write(dir string) error {
	zoneDir := filepath.Join(dir, "zones")
	if err := os.MkdirAll(zoneDir, 0o755); err != nil {
		return err
	}
	keep := make(map[string]bool, len(r.Zones))
	for name, content := range r.Zones {
		keep[name] = true
		if err := os.WriteFile(filepath.Join(zoneDir, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "Corefile"), []byte(r.Corefile), 0o644); err != nil {
		return err
	}
	entries, err := os.ReadDir(zoneDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".zone") || keep[e.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(zoneDir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func zoneFileName(zone, region string) string {
	return fmt.Sprintf("%s.%s.zone", strings.TrimSuffix(zone, "."), sanitize(region))
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "region"
	}
	return b.String()
}

func nodesInRegion(nodes []config.Node, region string) []config.Node {
	if region == "" {
		return nodes
	}
	out := make([]config.Node, 0, len(nodes))
	for _, n := range nodes {
		if n.Region == region {
			out = append(out, n)
		}
	}
	return out
}

// renderZone 生成一个区域的 zone 文件。
func renderZone(cfg config.DNSConfig, zone, serial, region string, nodes []config.Node) string {
	var b strings.Builder
	fmt.Fprintf(&b, "; 由 SkyCast dnsgen 生成，请勿手工修改\n")
	fmt.Fprintf(&b, "; zone=%s region=%s nodes=%d\n\n", zone, region, len(nodes))
	fmt.Fprintf(&b, "$TTL %d\n", cfg.TTL)
	fmt.Fprintf(&b, "@\tIN\tSOA\tns1.%s admin.%s (\n", zone, zone)
	fmt.Fprintf(&b, "\t\t\t%s\t; serial\n", serial)
	fmt.Fprintf(&b, "\t\t\t3600\t; refresh\n")
	fmt.Fprintf(&b, "\t\t\t600\t; retry\n")
	fmt.Fprintf(&b, "\t\t\t86400\t; expire\n")
	fmt.Fprintf(&b, "\t\t\t%d\t; minimum\n", cfg.TTL)
	fmt.Fprintf(&b, "\t\t\t)\n")
	fmt.Fprintf(&b, "@\tIN\tNS\tns1.%s\n", zone)
	fmt.Fprintf(&b, "ns1\tIN\tA\t127.0.0.1\n\n")

	for _, d := range cfg.Domains {
		ttl := cfg.TTL
		if d.TTL > 0 {
			ttl = d.TTL
		}
		label := recordLabel(d.Name, zone)
		for _, n := range nodes {
			fmt.Fprintf(&b, "%s\t%d\tIN\tA\t%s\n", label, ttl, n.IP)
		}
	}
	return b.String()
}

// recordLabel 把完整域名转成 zone 内的相对标签。
func recordLabel(name, zone string) string {
	fqdn := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
	zoneBare := strings.TrimSuffix(zone, ".")
	if fqdn == zoneBare {
		return "@"
	}
	if strings.HasSuffix(fqdn, "."+zoneBare) {
		return strings.TrimSuffix(fqdn, "."+zoneBare)
	}
	return fqdn + "."
}

// viewBlock 描述一个按客户端网段分流出去的 server 块。
type viewBlock struct {
	name  string   // view 名称，也会写进指标
	exprs []string // 命中条件；为空表示无条件（兜底）
	zone  string   // 该区域独占的 zone 文件
}

// renderCorefile 生成带 view 的 Corefile。
//
// CoreDNS 的 view 插件只能承载 expr，其余指令必须留在 server 块层级，
// 因此每个区域对应一个同 zone 的独立 server 块，靠 view 表达式互斥。
func renderCorefile(cfg config.DNSConfig, zone string) string {
	var b strings.Builder
	b.WriteString("# 由 SkyCast dnsgen 生成，请勿手工修改\n")
	b.WriteString("# 生成: go run ./cmd/dnsgen -config config/dns.json -out deploy/coredns\n")
	b.WriteString("# 运行: coredns -conf deploy/coredns/Corefile\n")
	b.WriteString("#\n")
	b.WriteString("# GeoDNS 实现要点：\n")
	b.WriteString("#   1. view 插件按客户端 IP 的 CIDR 归属选择区域；\n")
	b.WriteString("#   2. 每个区域的 zone 只包含该区域边缘节点的 A 记录；\n")
	b.WriteString("#   3. 每个区域是一个独立 server 块，表达式互斥；default 无条件兜底。\n")
	b.WriteString("#\n")
	b.WriteString("# 需要精确到城市/运营商时，可改用 geoip 插件 + Geolite2 库，把 expr 换成：\n")
	b.WriteString("#   geoip { database /etc/coredns/GeoLite2-City.mmdb }\n")
	b.WriteString("#   view bj { expr metadata('geoip/country/iso_code') == 'CN' && metadata('geoip/city/name') == 'Beijing' }\n\n")

	regions := make([]config.Region, 0, len(cfg.Regions))
	for _, r := range cfg.Regions {
		if len(r.CIDRs) == 0 || len(nodesInRegion(cfg.Nodes, r.Name)) == 0 {
			continue
		}
		regions = append(regions, r)
	}
	sort.SliceStable(regions, func(i, j int) bool { return regions[i].Name < regions[j].Name })

	blocks := make([]viewBlock, 0, len(regions)+1)
	for _, r := range regions {
		exprs := make([]string, 0, len(r.CIDRs))
		for _, cidr := range r.CIDRs {
			exprs = append(exprs, fmt.Sprintf("incidr(client_ip(), '%s')", strings.TrimSpace(cidr)))
		}
		blocks = append(blocks, viewBlock{
			name:  r.Name,
			exprs: exprs,
			zone:  zoneFileName(cfg.Zone, r.Name),
		})
	}
	blocks = append(blocks, viewBlock{
		name: "default",
		zone: zoneFileName(cfg.Zone, "default"),
	})

	for i, blk := range blocks {
		fmt.Fprintf(&b, "%s:53 {\n", strings.TrimSuffix(zone, "."))
		b.WriteString("\tbind 0.0.0.0\n")
		b.WriteString("\terrors\n")
		b.WriteString("\tlog\n")
		b.WriteString("\tcache 30\n")
		b.WriteString("\treload 30s\n")
		if i == 0 {
			// health 会在同一地址上真实监听，重复声明会争抢端口，因此只在首个块出现。
			b.WriteString("\n\t# 运维端点只需声明一次\n")
			b.WriteString("\thealth :8081\n")
			b.WriteString("\tready :8181\n")
			b.WriteString("\tprometheus :9153\n")
		}

		fmt.Fprintf(&b, "\n\t# 区域 %s\n", blk.name)
		fmt.Fprintf(&b, "\tview %s {\n", sanitize(blk.name))
		if len(blk.exprs) == 0 {
			b.WriteString("\t\texpr true\n")
		} else {
			fmt.Fprintf(&b, "\t\texpr %s\n", strings.Join(blk.exprs, " || "))
		}
		b.WriteString("\t}\n")
		fmt.Fprintf(&b, "\tfile zones/%s\n", blk.zone)
		b.WriteString("}\n\n")
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}
