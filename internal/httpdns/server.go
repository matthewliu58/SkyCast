package httpdns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/matthewliu58/SkyCast/internal/config"
)

// Server 是 HTTP DNS 服务。
//
// 接口：
//
//	GET /d?dn=cdn.example.com&ip=1.2.3.4   DNSPod/腾讯云风格的简版应答
//	GET /resolve?name=cdn.example.com     调试用，返回调度详情
//	GET /nodes                            节点健康状态
//	GET /healthz                          健康检查
type Server struct {
	cfg     config.DNSConfig
	geo     *GeoResolver
	reg     *Registry
	log     *slog.Logger
	domains map[string]config.Domain
	httpSrv *http.Server
}

// apiError 表示可直接映射为 HTTP 响应的业务错误。
type apiError struct {
	status int
	code   string
	msg    string
}

func (e *apiError) Error() string { return e.code + ": " + e.msg }

// dnsAnswer 是单条调度结果。
type dnsAnswer struct {
	IP     string `json:"ip"`
	TTL    int    `json:"ttl"`
	Node   string `json:"node"`
	Region string `json:"region"`
}

type resolveResult struct {
	ClientIP      string
	Region        string
	RegionMatched bool
	Domain        config.Domain
	TTL           int
	Answers       []dnsAnswer
}

// New 构造 HTTP DNS 服务。
func New(cfg config.DNSConfig, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	geo, err := NewGeoResolver(cfg.Regions)
	if err != nil {
		return nil, err
	}
	domains := make(map[string]config.Domain, len(cfg.Domains))
	for _, d := range cfg.Domains {
		domains[normalizeName(d.Name)] = d
	}
	s := &Server{
		cfg:     cfg,
		geo:     geo,
		reg:     NewRegistry(cfg.Nodes, cfg.Health.UnhealthyAfter, cfg.Health.HealthyAfter, logger),
		log:     logger,
		domains: domains,
	}
	s.httpSrv = &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return s, nil
}

// Registry 暴露节点注册表，便于测试与外部健康检查。
func (s *Server) Registry() *Registry { return s.reg }

// StartHealth 启动节点健康探测。
func (s *Server) StartHealth(ctx context.Context) { s.reg.Start(ctx, s.cfg.Health) }

// Handler 返回 HTTP 路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/d", s.handleDNS)
	mux.HandleFunc("/resolve", s.handleResolve)
	mux.HandleFunc("/nodes", s.handleNodes)
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/", s.handleRoot)
	return mux
}

// ListenAndServe 启动服务。
func (s *Server) ListenAndServe() error {
	s.log.Info("HTTP DNS 启动",
		"listen", s.cfg.Listen, "zone", s.cfg.Zone,
		"nodes", len(s.cfg.Nodes), "regions", len(s.cfg.Regions), "cidrs", s.geo.Size(),
	)
	err := s.httpSrv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown 优雅退出。
func (s *Server) Shutdown(ctx context.Context) error { return s.httpSrv.Shutdown(ctx) }

// ---------------------------------------------------------------- 核心调度

func (s *Server) resolve(r *http.Request) (*resolveResult, *apiError) {
	q := r.URL.Query()
	name := firstNonEmpty(q.Get("dn"), q.Get("name"), q.Get("host"), q.Get("domain"))
	if name == "" {
		return nil, &apiError{http.StatusBadRequest, "MissingParameter", "缺少域名参数 dn"}
	}
	dom, ok := s.domains[normalizeName(name)]
	if !ok {
		return nil, &apiError{http.StatusNotFound, "DomainNotFound", fmt.Sprintf("域名 %s 未接入调度", name)}
	}

	clientIP := clientIP(r, q.Get("ip"))
	region, matched := s.geo.LookupIP(clientIP)
	if !matched || region == "" {
		region = s.cfg.FallbackRegion
	}

	// 域名限制了可落地区域时，校正到允许区域内的第一个。
	if len(dom.Regions) > 0 && !containsString(dom.Regions, region) {
		region = dom.Regions[0]
		matched = false
	}

	picked := s.reg.Pick(region, s.cfg.MaxAnswers)
	if len(picked) == 0 {
		return nil, &apiError{http.StatusServiceUnavailable, "NoHealthyNode", "没有可用边缘节点"}
	}

	ttl := s.pickTTL(q.Get("ttl"), dom.TTL)
	res := &resolveResult{
		ClientIP:      clientIP,
		Region:        region,
		RegionMatched: matched,
		Domain:        dom,
		TTL:           ttl,
		Answers:       make([]dnsAnswer, 0, len(picked)),
	}
	for _, n := range picked {
		res.Answers = append(res.Answers, dnsAnswer{IP: n.IP, TTL: ttl, Node: n.Name, Region: n.Region})
	}
	return res, nil
}

// pickTTL 优先级：请求参数 > 域名配置 > 全局默认，并夹到 [1, maxTTL]。
func (s *Server) pickTTL(query string, domainTTL int) int {
	ttl := s.cfg.TTL
	if domainTTL > 0 {
		ttl = domainTTL
	}
	if v, err := strconv.Atoi(strings.TrimSpace(query)); err == nil && v > 0 {
		ttl = v
	}
	if ttl < 1 {
		ttl = 1
	}
	if s.cfg.MaxTTL > 0 && ttl > s.cfg.MaxTTL {
		ttl = s.cfg.MaxTTL
	}
	return ttl
}

// ---------------------------------------------------------------- 处理器

func (s *Server) handleDNS(w http.ResponseWriter, r *http.Request) {
	res, aerr := s.resolve(r)
	if aerr != nil {
		s.writeAPIError(w, aerr)
		return
	}
	// 与 DNSPod HTTPDNS 的字段保持兼容，附加 node/region 便于排障。
	body := map[string]any{
		"dns":       res.Answers,
		"client_ip": res.ClientIP,
		"region":    res.Region,
		"ttl":       res.TTL,
		"zone":      s.cfg.Zone,
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, body)
}

func (s *Server) handleResolve(w http.ResponseWriter, r *http.Request) {
	res, aerr := s.resolve(r)
	if aerr != nil {
		s.writeAPIError(w, aerr)
		return
	}
	body := map[string]any{
		"domain":          res.Domain.Name,
		"client_ip":       res.ClientIP,
		"region":          res.Region,
		"region_matched":  res.RegionMatched,
		"ttl":             res.TTL,
		"strategy":        "geo + health + weighted",
		"answers":         res.Answers,
		"allowed_regions": res.Domain.Regions,
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, body)
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]any{
		"zone":     s.cfg.Zone,
		"cidrs":    s.geo.Size(),
		"nodes":    s.reg.Snapshot(),
		"strategy": "geo + health + weighted",
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"zone":   s.cfg.Zone,
		"nodes":  len(s.cfg.Nodes),
		"time":   time.Now().Format(time.RFC3339),
	})
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		s.writeAPIError(w, &apiError{http.StatusNotFound, "NotFound", "未知路径"})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, `SkyCast HTTP DNS（zone=%s）
接入: GET /d?dn=<域名>[&ip=<客户端IP>][&ttl=<秒>]
调试: GET /resolve?name=<域名>   节点: GET /nodes   健康: GET /healthz
`, s.cfg.Zone)
}

// ---------------------------------------------------------------- 工具

func (s *Server) writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(body)
}

func (s *Server) writeAPIError(w http.ResponseWriter, e *apiError) {
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, e.status, map[string]any{"code": e.code, "message": e.msg})
}

func normalizeName(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func containsString(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

// clientIP 取真实客户端 IP：显式参数 > X-Forwarded-For 首段 > TCP 对端。
func clientIP(r *http.Request, override string) string {
	if v := strings.TrimSpace(override); v != "" {
		return v
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}
