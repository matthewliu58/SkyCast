// Package controller 实现控制面调度服务：节点注册/心跳，
// 为 edge/relay 提供上游路径（IP:port 列表）。
//
// 与 HTTPDNS 的分工：HTTPDNS 面向客户端（决定去哪个 edge），
// controller 面向节点（决定 edge 的上游 relay、relay 的上游源站）。
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/matthewliu58/SkyCast/internal/logging"
)

// Config 是控制面配置。
type Config struct {
	Listen string `json:"listen"`
	// HeartbeatTTL 心跳超时（秒）：超过该时长未续约的节点视为不健康，
	// 不再出现在 /route 结果里。默认 30。
	HeartbeatTTL int `json:"heartbeatTTL"`
	// ProbeInterval 建议的探测/上报周期（秒），随 /tasks 下发。默认 10。
	ProbeInterval int       `json:"probeInterval"`
	Log           LogConfig `json:"log"`
}

// LogConfig 是日志落盘/入库参数。
type LogConfig struct {
	Level    string `json:"level"`
	Dir      string `json:"dir"`
	File     string `json:"file"`
	DBPath   string `json:"dbPath"`
	DBMaxAge int64  `json:"dbMaxAge"`
}

// LoadConfig 从 JSON 文件加载配置并补齐默认值。
func LoadConfig(r io.Reader) (Config, error) {
	var cfg Config
	if err := json.NewDecoder(r).Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("解析 controller 配置失败: %w", err)
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8060"
	}
	if cfg.HeartbeatTTL <= 0 {
		cfg.HeartbeatTTL = 30
	}
	if cfg.ProbeInterval <= 0 {
		cfg.ProbeInterval = 10
	}
	return cfg, nil
}

// nodeEntry 是一个已注册节点。
type nodeEntry struct {
	Role     string    `json:"role"`
	Node     string    `json:"node"`
	Addr     string    `json:"addr"` // IP:port
	LastSeen time.Time `json:"lastSeen"`
	Healthy  bool      `json:"healthy"`
	Metrics  *Metrics  `json:"metrics,omitempty"`
}

// Server 是控制面服务。
//
// 接口：
//
//	POST /register    {"role":"edge|relay|origin","node":"名","addr":"IP:port"} 注册并续约
//	POST /heartbeat   {"node":"名"} 心跳续约
//	POST /report      {"node":"名","metrics":{...},"probes":[...]} 指标与探测结果上报
//	POST /unregister  {"node":"名"} 优雅下线
//	GET  /route?role=edge[&node=名]  上游路径列表（带 node 时按最短路径代价排序）
//	GET  /tasks?node=名     下发探测任务（上游 + 同角色对等节点）
//	GET  /probes            最新探测矩阵
//	GET  /topology          拓扑图（健康顶点 + 带权有向边）
//	GET  /path?node=名      到最近健康源站的最短路径（Dijkstra）
//	GET  /nodes             全部节点及健康状态/指标
//	GET  /logs              本服务入库日志查询
//	GET  /healthz           健康检查
type Server struct {
	cfg     Config
	log     *slog.Logger
	logDB   *logging.Store
	httpSrv *http.Server

	mu    sync.Mutex
	nodes map[string]*nodeEntry
	// probes 最新探测结果：上报节点 -> 目标地址 -> 结果。
	probes map[string]map[string]ProbeResult
	rr     uint64 // 轮转计数：让不同请求拿到不同的首选上游
}

// New 构造控制面服务。
func New(cfg Config, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.HeartbeatTTL <= 0 {
		cfg.HeartbeatTTL = 30
	}
	if cfg.ProbeInterval <= 0 {
		cfg.ProbeInterval = 10
	}
	s := &Server{
		cfg:    cfg,
		log:    logger,
		nodes:  make(map[string]*nodeEntry),
		probes: make(map[string]map[string]ProbeResult),
	}
	s.httpSrv = &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return s, nil
}

// SetLogStore 接入日志库，启用 /logs 查询接口。
func (s *Server) SetLogStore(store *logging.Store) { s.logDB = store }

// Handler 返回 HTTP 路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/register", s.handleRegister)
	mux.HandleFunc("/heartbeat", s.handleHeartbeat)
	mux.HandleFunc("/report", s.handleReport)
	mux.HandleFunc("/unregister", s.handleUnregister)
	mux.HandleFunc("/route", s.handleRoute)
	mux.HandleFunc("/tasks", s.handleTasks)
	mux.HandleFunc("/probes", s.handleProbes)
	mux.HandleFunc("/topology", s.handleTopology)
	mux.HandleFunc("/path", s.handlePath)
	mux.HandleFunc("/nodes", s.handleNodes)
	mux.HandleFunc("/logs", s.handleLogs)
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/", s.handleRoot)
	return mux
}

// ListenAndServe 启动服务。
func (s *Server) ListenAndServe() error {
	s.log.Info("controller 启动", "listen", s.cfg.Listen, "heartbeatTTL", s.cfg.HeartbeatTTL)
	err := s.httpSrv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown 优雅退出。
func (s *Server) Shutdown(ctx context.Context) error { return s.httpSrv.Shutdown(ctx) }

// ---------------------------------------------------------------- 注册与心跳

type registerReq struct {
	Role string `json:"role"`
	Node string `json:"node"`
	Addr string `json:"addr"`
}

func validRole(role string) bool {
	return role == "edge" || role == "relay" || role == "origin"
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	trace := s.trace(r)
	if r.Method != http.MethodPost {
		s.writeError(w, trace, http.StatusMethodNotAllowed, "只支持 POST")
		return
	}
	var req registerReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		s.writeError(w, trace, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	req.Role = strings.ToLower(strings.TrimSpace(req.Role))
	req.Node = strings.TrimSpace(req.Node)
	req.Addr = strings.TrimSpace(req.Addr)
	if !validRole(req.Role) {
		s.writeError(w, trace, http.StatusBadRequest, "role 必须是 edge/relay/origin")
		return
	}
	if req.Node == "" {
		s.writeError(w, trace, http.StatusBadRequest, "缺少 node")
		return
	}
	if host, port, err := net.SplitHostPort(req.Addr); err != nil || host == "" || port == "" {
		s.writeError(w, trace, http.StatusBadRequest, "addr 必须是 IP:port 格式，例如 127.0.0.1:8090")
		return
	}

	s.mu.Lock()
	_, existed := s.nodes[req.Node]
	s.nodes[req.Node] = &nodeEntry{Role: req.Role, Node: req.Node, Addr: req.Addr, LastSeen: time.Now()}
	s.mu.Unlock()

	s.log.Info("节点注册", "trace", trace, "role", req.Role, "node", req.Node, "addr", req.Addr, "renew", existed)
	s.writeJSON(w, trace, http.StatusOK, map[string]any{"ok": true, "node": req.Node, "ttl": s.cfg.HeartbeatTTL})
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	trace := s.trace(r)
	if r.Method != http.MethodPost {
		s.writeError(w, trace, http.StatusMethodNotAllowed, "只支持 POST")
		return
	}
	var req struct {
		Node string `json:"node"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
		s.writeError(w, trace, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	s.mu.Lock()
	entry, ok := s.nodes[strings.TrimSpace(req.Node)]
	if ok {
		entry.LastSeen = time.Now()
	}
	s.mu.Unlock()
	if !ok {
		s.writeError(w, trace, http.StatusNotFound, "节点未注册，请先 POST /register")
		return
	}
	s.writeJSON(w, trace, http.StatusOK, map[string]any{"ok": true, "ttl": s.cfg.HeartbeatTTL})
}

func (s *Server) handleUnregister(w http.ResponseWriter, r *http.Request) {
	trace := s.trace(r)
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		s.writeError(w, trace, http.StatusMethodNotAllowed, "只支持 POST/DELETE")
		return
	}
	name := r.URL.Query().Get("node")
	if name == "" {
		var req struct {
			Node string `json:"node"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req)
		name = req.Node
	}
	name = strings.TrimSpace(name)
	s.mu.Lock()
	_, ok := s.nodes[name]
	delete(s.nodes, name)
	delete(s.probes, name)
	s.mu.Unlock()
	if !ok {
		s.writeError(w, trace, http.StatusNotFound, "节点不存在: "+name)
		return
	}
	s.log.Info("节点下线", "trace", trace, "node", name)
	s.writeJSON(w, trace, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------- 路径调度

// upstreamRole 返回某角色应当回源的上游角色。
func upstreamRole(role string) string {
	switch role {
	case "edge":
		return "relay"
	case "relay":
		return "origin"
	default:
		return ""
	}
}

// healthyLocked 返回指定角色的健康节点（调用方须持锁），按名字排序保证稳定。
func (s *Server) healthyLocked(role string, now time.Time) []*nodeEntry {
	ttl := time.Duration(s.cfg.HeartbeatTTL) * time.Second
	var out []*nodeEntry
	for _, n := range s.nodes {
		if n.Role == role && now.Sub(n.LastSeen) <= ttl {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Node < out[j].Node })
	return out
}

func (s *Server) handleRoute(w http.ResponseWriter, r *http.Request) {
	trace := s.trace(r)
	role := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("role")))
	if !validRole(role) {
		s.writeError(w, trace, http.StatusBadRequest, "role 必须是 edge/relay/origin")
		return
	}
	want := upstreamRole(role)
	now := time.Now()
	requester := strings.TrimSpace(r.URL.Query().Get("node"))

	s.mu.Lock()
	var upstreams []string
	algo := "round-robin"
	if want != "" {
		healthy := s.healthyLocked(want, now)
		// 带 node 参数：按“经由该上游到源站的全程最短代价”排序（拓扑调度）。
		if requester != "" && len(healthy) > 0 {
			if _, ok := s.nodes[requester]; ok {
				if sorted, a := s.routeByCostLocked(requester, healthy, now); len(sorted) > 0 {
					upstreams, algo = sorted, a
				}
			}
		}
		// 无 node 参数或拓扑不可用：退回轮转，让不同调用方拿到不同首选上游。
		if len(upstreams) == 0 && len(healthy) > 0 {
			s.rr++
			start := int(s.rr % uint64(len(healthy)))
			for i := 0; i < len(healthy); i++ {
				upstreams = append(upstreams, healthy[(start+i)%len(healthy)].Addr)
			}
		}
	}
	s.mu.Unlock()

	s.log.Info("路径调度", "trace", trace, "role", role, "requester", requester,
		"upstreamRole", want, "algo", algo, "count", len(upstreams))
	s.writeJSON(w, trace, http.StatusOK, map[string]any{
		"role": role, "upstreamRole": want, "upstreams": upstreams,
		"count": len(upstreams), "algo": algo, "ttl": s.cfg.HeartbeatTTL,
	})
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	trace := s.trace(r)
	now := time.Now()
	ttl := time.Duration(s.cfg.HeartbeatTTL) * time.Second
	s.mu.Lock()
	list := make([]nodeEntry, 0, len(s.nodes))
	for _, n := range s.nodes {
		cp := *n
		cp.Healthy = now.Sub(n.LastSeen) <= ttl
		list = append(list, cp)
	}
	s.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].Node < list[j].Node })
	s.writeJSON(w, trace, http.StatusOK, map[string]any{"count": len(list), "nodes": list})
}

// ---------------------------------------------------------------- 日志与辅助

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	trace := s.trace(r)
	if s.logDB == nil {
		s.writeError(w, trace, http.StatusNotFound, "未启用日志入库（配置 log.dbPath）")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	entries, err := s.logDB.Query(r.URL.Query().Get("trace"), limit)
	if err != nil {
		s.writeError(w, trace, http.StatusInternalServerError, "查询日志失败: "+err.Error())
		return
	}
	s.writeJSON(w, trace, http.StatusOK, map[string]any{
		"service": "controller", "count": len(entries), "logs": entries,
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, s.trace(r), http.StatusOK, map[string]any{"ok": true, "service": "controller"})
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		s.writeError(w, s.trace(r), http.StatusNotFound, "无此接口")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, "SkyCast controller（控制面）\n\n"+
		"POST /register    {\"role\":\"edge|relay|origin\",\"node\":\"名\",\"addr\":\"IP:port\"}\n"+
		"POST /heartbeat   {\"node\":\"名\"}\n"+
		"POST /report      {\"node\":\"名\",\"metrics\":{...},\"probes\":[...]}\n"+
		"POST /unregister  {\"node\":\"名\"}\n"+
		"GET  /route?role=edge|relay[&node=名]  上游路径列表（带 node 按最短路径排序）\n"+
		"GET  /tasks?node=名           探测任务下发\n"+
		"GET  /probes[?node=名]        最新探测矩阵\n"+
		"GET  /topology      拓扑图（顶点 + 带权边）\n"+
		"GET  /path?node=名  到最近源站的最短路径（Dijkstra）\n"+
		"GET  /nodes       节点注册表（含指标）\n"+
		"GET  /logs?trace=<链路ID>&limit=N\n"+
		"GET  /healthz\n")
}

// trace 取请求自带链路 ID，缺失时生成，并写入响应头。
func (s *Server) trace(r *http.Request) string {
	id := r.Header.Get(logging.HeaderRequestID)
	if id == "" {
		id = logging.NewID()
	}
	return id
}

func (s *Server) writeJSON(w http.ResponseWriter, trace string, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set(logging.HeaderRequestID, trace)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) writeError(w http.ResponseWriter, trace string, status int, msg string) {
	s.writeJSON(w, trace, status, map[string]any{"error": msg})
}
