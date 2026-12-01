// Package config 负责加载 SkyCast 各组件的 JSON 配置，并做默认值与合法性校验。
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

// Duration 让 JSON 既能写 "10s" 这样的字符串，也能写秒数。
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	if len(b) > 1 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		v, err := time.ParseDuration(strings.TrimSpace(s))
		if err != nil {
			return fmt.Errorf("时长 %q 不合法: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}
	var secs float64
	if err := json.Unmarshal(b, &secs); err != nil {
		return err
	}
	*d = Duration(time.Duration(secs * float64(time.Second)))
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// Std 返回标准库时长。
func (d Duration) Std() time.Duration { return time.Duration(d) }

// LogConfig 描述日志系统：落盘文件 + SQLite 入库。
// 链路 ID（X-Request-ID）由入口节点生成并逐层透传，无需配置。
type LogConfig struct {
	// Level 日志级别：debug / info / warn / error。
	Level string `json:"level"`
	// Dir 落盘目录。
	Dir string `json:"dir"`
	// File 日志文件名（相对 Dir），为空时不落盘。
	File string `json:"file"`
	// MaxBytes 单文件大小上限，超出后轮转。
	MaxBytes int64 `json:"maxBytes"`
	// Backups 轮转保留的旧文件个数。
	Backups int `json:"backups"`
	// DBPath SQLite 库文件路径，为空时不入库。
	DBPath string `json:"dbPath"`
	// DBMaxAge 入库日志保留时长（秒），超期清理，0 表示不清理。
	DBMaxAge int64 `json:"dbMaxAge"`
}

// CacheConfig 描述点播 / 直播两块本地磁盘缓存的容量与淘汰策略。
type CacheConfig struct {
	// Dir 点播缓存目录，存放对象数据与元数据。
	Dir string `json:"dir"`
	// MaxBytes 点播缓存容量上限，超出后按 Policy 淘汰。
	MaxBytes int64 `json:"maxBytes"`
	// Policy 淘汰策略：lru（默认）或 lfu。
	Policy string `json:"policy"`
	// SweepEvery 过期对象清理间隔。
	SweepEvery Duration `json:"sweepEvery"`
	// LiveDir 直播分片缓存目录。
	LiveDir string `json:"liveDir"`
	// LiveMaxBytes 直播分片缓存容量上限。
	LiveMaxBytes int64 `json:"liveMaxBytes"`
}

// LiveConfig 直播相关参数。
type LiveConfig struct {
	// SegmentTTL 直播分片在边缘的存活时间，超时后视为未命中重新回源。
	SegmentTTL Duration `json:"segmentTTL"`
	// DirectFromOrigin 为 true 时分片不落盘、每次请求直连源站拉流，
	// 同时关闭预取。适合“直播完全不缓存”的场景；默认 false 走短 TTL 分片缓存。
	DirectFromOrigin bool `json:"directFromOrigin"`
	// Prefetch 返回播放列表后预取的最新分片数量，0 表示关闭。
	Prefetch int `json:"prefetch"`
	// MaxPlaylistBytes 播放列表体积上限，超过则判定为异常并拒绝。
	MaxPlaylistBytes int64 `json:"maxPlaylistBytes"`
}

// EdgeConfig 是边缘 access 节点与 relay 中间层节点的完整配置。
// 两种角色共用同一套缓存/回源实现，区别只在上游指向与默认值：
// edge 的上游可以是源站或 relay，relay 的上游是源站且必须缓存直播分片。
type EdgeConfig struct {
	// Role 节点角色：edge（默认，边缘接入）或 relay（中间层中继）。
	Role string `json:"role"`
	// Listen 边缘 HTTP 服务监听地址。
	Listen string `json:"listen"`
	// Node 节点名，用于日志与状态上报。
	Node string `json:"node"`
	// Controller 控制面地址（如 http://127.0.0.1:8060）；非空时启动自动注册/心跳/探测上报。
	Controller string `json:"controller"`
	// Origin 单个源站地址（兼容写法）。
	Origin string `json:"origin"`
	// Origins 源站地址列表，按顺序做故障转移。
	Origins []string `json:"origins"`
	// OriginTimeout 单次回源超时。
	OriginTimeout Duration `json:"originTimeout"`
	// FillWait 同一对象并发回源时，跟随者等待首个请求填充的最长时间。
	FillWait Duration `json:"fillWait"`
	// Cache 本地磁盘缓存配置。
	Cache CacheConfig `json:"cache"`
	// Live 直播配置。
	Live LiveConfig `json:"live"`
	// LogLevel 日志级别（兼容旧配置，等价于 log.level）。
	LogLevel string `json:"logLevel"`
	// Log 日志系统配置：落盘 + 入库。
	Log LogConfig `json:"log"`
}

// IsRelay 是否为 relay 中间层节点。
func (c EdgeConfig) IsRelay() bool { return c.Role == "relay" }

// OriginList 返回规范化后的源站列表（Origin 与 Origins 合并去重）。
func (c EdgeConfig) OriginList() []string {
	seen := make(map[string]bool)
	var out []string
	for _, o := range append([]string{c.Origin}, c.Origins...) {
		o = strings.TrimRight(strings.TrimSpace(o), "/")
		if o == "" || seen[o] {
			continue
		}
		seen[o] = true
		out = append(out, o)
	}
	return out
}

// LoadEdge 读取并校验边缘节点配置。
func LoadEdge(path string) (EdgeConfig, error) {
	var cfg EdgeConfig
	if err := readJSON(path, &cfg); err != nil {
		return cfg, err
	}
	cfg.applyEdgeDefaults()
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c *EdgeConfig) applyEdgeDefaults() {
	c.Role = strings.ToLower(strings.TrimSpace(c.Role))
	if c.Role == "" {
		c.Role = "edge"
	}
	if c.Listen == "" {
		if c.IsRelay() {
			c.Listen = ":8090"
		} else {
			c.Listen = ":8080"
		}
	}
	if c.Node == "" {
		if c.IsRelay() {
			c.Node = "relay-1"
		} else {
			c.Node = "edge-1"
		}
	}
	if c.OriginTimeout.Std() <= 0 {
		c.OriginTimeout = Duration(10 * time.Second)
	}
	if c.FillWait.Std() <= 0 {
		c.FillWait = Duration(20 * time.Second)
	}
	if c.Cache.Dir == "" {
		if c.IsRelay() {
			c.Cache.Dir = "./data/relay/vod"
		} else {
			c.Cache.Dir = "./data/vod"
		}
	}
	if c.Cache.MaxBytes <= 0 {
		c.Cache.MaxBytes = 512 << 20
	}
	if c.Cache.Policy == "" {
		c.Cache.Policy = "lru"
	}
	if c.Cache.SweepEvery.Std() <= 0 {
		c.Cache.SweepEvery = Duration(30 * time.Second)
	}
	if c.Cache.LiveDir == "" {
		if c.IsRelay() {
			c.Cache.LiveDir = "./data/relay/live"
		} else {
			c.Cache.LiveDir = "./data/live"
		}
	}
	if c.Cache.LiveMaxBytes <= 0 {
		c.Cache.LiveMaxBytes = 128 << 20
	}
	if c.Live.SegmentTTL.Std() <= 0 {
		c.Live.SegmentTTL = Duration(30 * time.Second)
	}
	if c.Live.MaxPlaylistBytes <= 0 {
		c.Live.MaxPlaylistBytes = 4 << 20
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	c.applyLogDefaults("edge")
}

// applyLogDefaults 补齐日志默认值：按服务名分目录落盘与入库，
// log.level 为空时回退到旧的 logLevel 字段，保持向后兼容。
func (c *EdgeConfig) applyLogDefaults(service string) {
	if c.IsRelay() {
		service = "relay"
	}
	if c.Log.Level == "" {
		c.Log.Level = c.LogLevel
	}
	if c.Log.Dir == "" {
		c.Log.Dir = "./logs"
	}
	if c.Log.File == "" {
		c.Log.File = service + ".log"
	}
	if c.Log.DBPath == "" {
		c.Log.DBPath = "./logs/" + service + ".db"
	}
	if c.Log.DBMaxAge == 0 {
		c.Log.DBMaxAge = 7 * 24 * 3600
	}
}

func (c EdgeConfig) validate() error {
	switch c.Role {
	case "edge", "relay":
	default:
		return fmt.Errorf("role=%q 不支持，可选 edge 或 relay", c.Role)
	}
	if c.IsRelay() && c.Live.DirectFromOrigin {
		return fmt.Errorf("relay 角色不支持 live.directFromOrigin：中间层必须缓存分片以屏蔽源站")
	}
	if len(c.OriginList()) == 0 {
		return fmt.Errorf("配置缺少源站地址：请设置 origin 或 origins")
	}
	for _, o := range c.OriginList() {
		u, err := url.Parse(o)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("源站地址 %q 不合法，需要形如 http://host:port", o)
		}
	}
	switch strings.ToLower(c.Cache.Policy) {
	case "lru", "lfu":
	default:
		return fmt.Errorf("cache.policy=%q 不支持，可选 lru 或 lfu", c.Cache.Policy)
	}
	if c.Cache.LiveMaxBytes <= 0 {
		return fmt.Errorf("cache.liveMaxBytes 必须大于 0")
	}
	if c.Live.Prefetch < 0 {
		return fmt.Errorf("live.prefetch 不能为负数")
	}
	return nil
}

// Region 是 GeoDNS 的一个地理区域，用 CIDR 集合描述归属。
type Region struct {
	Name string `json:"name"`
	// CIDRs 属于该区域的客户端网段。
	CIDRs []string `json:"cidrs"`
}

// Node 是一个边缘节点（DNS 视角）。
type Node struct {
	Name string `json:"name"`
	IP   string `json:"ip"`
	// Region 节点所属区域，需与 Region.Name 对应。
	Region string `json:"region"`
	// ISP 运营商标签，仅用于展示与运营策略。
	ISP string `json:"isp"`
	// Weight 调度权重，越大被选中的概率越高。
	Weight int `json:"weight"`
	// HealthURL 健康探测地址，为空表示不做探测（始终视为健康）。
	HealthURL string `json:"healthUrl"`
}

// Domain 是允许被调度的业务域名。
type Domain struct {
	Name string `json:"name"`
	// Regions 该域名允许落地的区域，为空表示不限。
	Regions []string `json:"regions"`
	// TTL 该域名的解析结果缓存时间（秒），0 表示使用全局默认。
	TTL int `json:"ttl"`
}

// HealthConfig 节点健康探测参数。
type HealthConfig struct {
	Interval Duration `json:"interval"`
	Timeout  Duration `json:"timeout"`
	// UnhealthyAfter 连续失败多少次判定为不健康。
	UnhealthyAfter int `json:"unhealthyAfter"`
	// HealthyAfter 连续成功多少次恢复为健康。
	HealthyAfter int `json:"healthyAfter"`
}

// DNSConfig 是 HTTP DNS / GeoDNS 共用的调度配置。
type DNSConfig struct {
	Listen string `json:"listen"`
	// Zone 调度域名后缀，如 skycast.example.com。
	Zone string `json:"zone"`
	// TTL 默认解析 TTL（秒）。
	TTL int `json:"ttl"`
	// MaxTTL TTL 上限（秒）。
	MaxTTL int `json:"maxTTL"`
	// MaxAnswers 单次返回的最大 IP 数。
	MaxAnswers int `json:"maxAnswers"`
	// FallbackRegion 无法识别客户端归属时使用的区域。
	FallbackRegion string       `json:"fallbackRegion"`
	Regions        []Region     `json:"regions"`
	Nodes          []Node       `json:"nodes"`
	Domains        []Domain     `json:"domains"`
	Health         HealthConfig `json:"health"`
}

// LoadDNS 读取并校验调度配置。
func LoadDNS(path string) (DNSConfig, error) {
	var cfg DNSConfig
	if err := readJSON(path, &cfg); err != nil {
		return cfg, err
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8053"
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 30
	}
	if cfg.MaxTTL <= 0 {
		cfg.MaxTTL = 60
	}
	if cfg.MaxTTL < cfg.TTL {
		cfg.MaxTTL = cfg.TTL
	}
	if cfg.MaxAnswers <= 0 {
		cfg.MaxAnswers = 2
	}
	if cfg.Health.Interval.Std() <= 0 {
		cfg.Health.Interval = Duration(10 * time.Second)
	}
	if cfg.Health.Timeout.Std() <= 0 {
		cfg.Health.Timeout = Duration(2 * time.Second)
	}
	if cfg.Health.UnhealthyAfter <= 0 {
		cfg.Health.UnhealthyAfter = 3
	}
	if cfg.Health.HealthyAfter <= 0 {
		cfg.Health.HealthyAfter = 1
	}
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c DNSConfig) validate() error {
	if len(c.Nodes) == 0 {
		return fmt.Errorf("配置缺少 nodes：至少需要一个边缘节点")
	}
	if len(c.Domains) == 0 {
		return fmt.Errorf("配置缺少 domains：至少需要一个业务域名")
	}
	regions := make(map[string]bool, len(c.Regions))
	for _, r := range c.Regions {
		if r.Name == "" {
			return fmt.Errorf("regions 中存在空名称")
		}
		regions[r.Name] = true
	}
	names := make(map[string]bool, len(c.Nodes))
	for _, n := range c.Nodes {
		if n.Name == "" || n.IP == "" {
			return fmt.Errorf("node 缺少 name 或 ip")
		}
		if names[n.Name] {
			return fmt.Errorf("node 名称重复: %s", n.Name)
		}
		names[n.Name] = true
		if n.Region != "" && !regions[n.Region] {
			return fmt.Errorf("node %s 的区域 %q 未在 regions 中定义", n.Name, n.Region)
		}
		if n.Weight <= 0 {
			return fmt.Errorf("node %s 的 weight 必须大于 0", n.Name)
		}
	}
	for _, d := range c.Domains {
		if d.Name == "" {
			return fmt.Errorf("domains 中存在空域名")
		}
		for _, r := range d.Regions {
			if !regions[r] {
				return fmt.Errorf("域名 %s 引用了未定义的区域 %q", d.Name, r)
			}
		}
	}
	if c.FallbackRegion != "" && !regions[c.FallbackRegion] {
		return fmt.Errorf("fallbackRegion %q 未在 regions 中定义", c.FallbackRegion)
	}
	return nil
}

func readJSON(path string, dst any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取配置 %s 失败: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	// 严格模式：拼错的字段名会直接报错，避免配置静默失效。
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("解析配置 %s 失败: %w", path, err)
	}
	return nil
}
