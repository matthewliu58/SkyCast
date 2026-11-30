// Package httpdns 实现自研的 HTTP DNS 调度服务：
// 根据客户端 IP 归属地（Geo）、节点健康度与权重，返回就近边缘节点的 IP。
//
// 与 GeoDNS（CoreDNS）的区别：HTTP DNS 走 HTTP 请求，能绕过 LocalDNS 递归
// 解析带来的调度偏差，客户端 IP 也更准确，适合移动端接入。
package httpdns

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/matthewliu58/SkyCast/internal/config"
)

type geoNet struct {
	network *net.IPNet
	ones    int
	region  string
}

// GeoResolver 用最长前缀匹配把客户端 IP 映射到区域。
type GeoResolver struct {
	nets []geoNet
}

// NewGeoResolver 从配置构建区域表，CIDR 冲突时更具体（前缀更长）的优先。
func NewGeoResolver(regions []config.Region) (*GeoResolver, error) {
	g := &GeoResolver{}
	for _, r := range regions {
		for _, cidr := range r.CIDRs {
			_, network, err := net.ParseCIDR(strings.TrimSpace(cidr))
			if err != nil {
				return nil, fmt.Errorf("区域 %s 的网段 %q 不合法: %w", r.Name, cidr, err)
			}
			ones, _ := network.Mask.Size()
			g.nets = append(g.nets, geoNet{network: network, ones: ones, region: r.Name})
		}
	}
	// 前缀长的排前面，实现最长前缀匹配。
	sort.SliceStable(g.nets, func(i, j int) bool { return g.nets[i].ones > g.nets[j].ones })
	return g, nil
}

// Lookup 返回 IP 所属区域。
func (g *GeoResolver) Lookup(ip net.IP) (string, bool) {
	if g == nil || ip == nil {
		return "", false
	}
	for _, n := range g.nets {
		if n.network.Contains(ip) {
			return n.region, true
		}
	}
	return "", false
}

// LookupIP 解析字符串形式的 IP 后查询区域。
func (g *GeoResolver) LookupIP(raw string) (string, bool) {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil {
		return "", false
	}
	return g.Lookup(ip)
}

// Size 返回已加载的网段数量。
func (g *GeoResolver) Size() int {
	if g == nil {
		return 0
	}
	return len(g.nets)
}
