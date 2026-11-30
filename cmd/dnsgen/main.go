// Command dnsgen 依据统一的调度配置生成 CoreDNS GeoDNS 部署文件。
//
// 用法：
//
//	go run ./cmd/dnsgen -config config/dns.json -out deploy/coredns
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/matthewliu58/SkyCast/internal/config"
	"github.com/matthewliu58/SkyCast/internal/dnsgen"
)

func main() {
	var (
		cfgPath = flag.String("config", "config/dns.json", "调度配置文件路径")
		out     = flag.String("out", "deploy/coredns", "输出目录（生成 Corefile 与 zones/）")
		print   = flag.Bool("print", false, "仅打印 Corefile，不写文件")
	)
	flag.Parse()

	cfg, err := config.LoadDNS(*cfgPath)
	if err != nil {
		fatal(err)
	}
	res, err := dnsgen.Generate(cfg)
	if err != nil {
		fatal(err)
	}
	if *print {
		fmt.Print(res.Corefile)
		return
	}
	if err := res.Write(*out); err != nil {
		fatal(err)
	}
	fmt.Printf("已生成 CoreDNS 配置: %s/Corefile, zones=%d\n", *out, len(res.Zones))
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "dnsgen: %v\n", err)
	os.Exit(1)
}
