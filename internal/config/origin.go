package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/matthewliu58/SkyCast/internal/transcode"
)

// OriginConfig 是推流源站（ingest + 转码 + HLS 分发）的配置。
type OriginConfig struct {
	// Listen HTTP 监听地址，同时承载推流 WebSocket、HLS 分发与网页。
	Listen string `json:"listen"`
	// MediaDir HLS 输出根目录，形如 <mediaDir>/<app>/<stream>/720p/index.m3u8。
	MediaDir string `json:"mediaDir"`
	// WebDir 内置网页客户端目录（推流页 / 播放页）。
	WebDir string `json:"webDir"`
	// Controller 控制面地址（如 http://127.0.0.1:8060）；非空时启动自动注册/心跳/探测上报。
	Controller string `json:"controller"`
	// App 推流地址省略 app 时使用的默认应用名。
	App string `json:"app"`
	// FFmpeg / FFprobe 可执行文件路径。
	FFmpeg  string `json:"ffmpeg"`
	FFprobe string `json:"ffprobe"`
	// SegmentSeconds HLS 分片时长（秒）。
	SegmentSeconds int `json:"segmentSeconds"`
	// PlaylistSize 播放列表保留的分片数。
	PlaylistSize int `json:"playlistSize"`
	// MaxStreams 允许同时推流的路数上限。
	MaxStreams int `json:"maxStreams"`
	// ProbeTimeout 推流开始时缓冲音轨探测样本的最长等待时间。
	ProbeTimeout Duration `json:"probeTimeout"`
	// Ladder 多码率阶梯，为空时使用 transcode.DefaultLadder()。
	Ladder []transcode.Rendition `json:"ladder"`
	// LogLevel 日志级别（兼容旧配置，等价于 log.level）。
	LogLevel string `json:"logLevel"`
	// Log 日志系统配置：落盘 + 入库。
	Log LogConfig `json:"log"`
}

// LoadOrigin 读取并校验源站配置。
func LoadOrigin(path string) (OriginConfig, error) {
	var cfg OriginConfig
	if err := readJSON(path, &cfg); err != nil {
		return cfg, err
	}
	cfg.applyOriginDefaults()
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c *OriginConfig) applyOriginDefaults() {
	if c.Listen == "" {
		c.Listen = ":9100"
	}
	if c.MediaDir == "" {
		c.MediaDir = "./data/origin"
	}
	if c.WebDir == "" {
		c.WebDir = "./web"
	}
	if c.App == "" {
		c.App = "app"
	}
	if c.FFmpeg == "" {
		c.FFmpeg = "ffmpeg"
	}
	if c.FFprobe == "" {
		c.FFprobe = "ffprobe"
	}
	if c.SegmentSeconds <= 0 {
		c.SegmentSeconds = 2
	}
	if c.PlaylistSize <= 0 {
		c.PlaylistSize = 6
	}
	if c.MaxStreams <= 0 {
		c.MaxStreams = 8
	}
	if c.ProbeTimeout.Std() <= 0 {
		c.ProbeTimeout = Duration(2500 * time.Millisecond)
	}
	if len(c.Ladder) == 0 {
		c.Ladder = transcode.DefaultLadder()
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	if c.Log.Level == "" {
		c.Log.Level = c.LogLevel
	}
	if c.Log.Dir == "" {
		c.Log.Dir = "./logs"
	}
	if c.Log.File == "" {
		c.Log.File = "origin.log"
	}
	if c.Log.DBPath == "" {
		c.Log.DBPath = "./logs/origin.db"
	}
	if c.Log.DBMaxAge == 0 {
		c.Log.DBMaxAge = 7 * 24 * 3600
	}
}

func (c OriginConfig) validate() error {
	if strings.TrimSpace(c.Listen) == "" {
		return fmt.Errorf("origin.listen 不能为空")
	}
	if c.SegmentSeconds < 1 || c.SegmentSeconds > 10 {
		return fmt.Errorf("origin.segmentSeconds 需在 1~10 之间，当前 %d", c.SegmentSeconds)
	}
	if c.PlaylistSize < 3 {
		return fmt.Errorf("origin.playlistSize 至少为 3，当前 %d", c.PlaylistSize)
	}
	if c.MaxStreams <= 0 {
		return fmt.Errorf("origin.maxStreams 必须大于 0")
	}
	if err := (transcode.Options{Ladder: c.Ladder}).Validate(); err != nil {
		return err
	}
	return nil
}

// TranscodeOptions 把源站配置转换成转码参数。
func (c OriginConfig) TranscodeOptions() transcode.Options {
	return transcode.Options{
		FFmpeg:         c.FFmpeg,
		FFprobe:        c.FFprobe,
		Ladder:         c.Ladder,
		SegmentSeconds: c.SegmentSeconds,
		PlaylistSize:   c.PlaylistSize,
		ProbeTimeout:   c.ProbeTimeout.Std(),
	}
}
