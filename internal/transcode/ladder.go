// Package transcode 负责把浏览器推上来的原始码流编码成多档码率的 HLS：
// 用外部 ffmpeg 做 ABR 阶梯转码，用 ffprobe 判断有没有音轨。
//
// 为什么必须用外部进程：Go 生态没有可用于生产的 H.264 编码器，
// 而 HLS 的每个码率档位都需要独立编码一份，只能用 ffmpeg。
package transcode

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Rendition 是一档输出码率。
type Rendition struct {
	Name         string `json:"name"`         // 例如 720p，同时作为单档目录名
	Width        int    `json:"width"`        // 输出宽度
	Height       int    `json:"height"`       // 输出高度
	VideoBitrate string `json:"videoBitrate"` // 例如 1800k
	MaxRate      string `json:"maxRate"`      // 例如 1980k
	BufSize      string `json:"bufSize"`      // 例如 3600k
	AudioBitrate string `json:"audioBitrate"` // 例如 96k
}

// DefaultLadder 是默认的三档阶梯，覆盖 720p/480p/360p。
func DefaultLadder() []Rendition {
	return []Rendition{
		{Name: "720p", Width: 1280, Height: 720, VideoBitrate: "1800k", MaxRate: "1980k", BufSize: "3600k", AudioBitrate: "96k"},
		{Name: "480p", Width: 854, Height: 480, VideoBitrate: "900k", MaxRate: "990k", BufSize: "1800k", AudioBitrate: "96k"},
		{Name: "360p", Width: 640, Height: 360, VideoBitrate: "450k", MaxRate: "495k", BufSize: "900k", AudioBitrate: "96k"},
	}
}

// Options 是一次转码任务的参数。
type Options struct {
	FFmpeg         string        // ffmpeg 可执行文件路径
	FFprobe        string        // ffprobe 可执行文件路径
	Ladder         []Rendition   // 码率阶梯，为空时用 DefaultLadder
	SegmentSeconds int           // 分片时长（秒）
	PlaylistSize   int           // 播放列表保留的分片数
	DeleteSlack    int           // 比 PlaylistSize 多保留的分片数，降低回源 404
	ProbeBytes     int64         // 推流开始时先缓冲多少字节用于探测音轨
	ProbeTimeout   time.Duration // 探测缓冲的最长等待时间
	StopTimeout    time.Duration // 关闭 stdin 后等待 ffmpeg 收尾的时间
}

// WithDefaults 返回补齐默认值的副本。
func (o Options) WithDefaults() Options {
	if o.FFmpeg == "" {
		o.FFmpeg = "ffmpeg"
	}
	if o.FFprobe == "" {
		o.FFprobe = "ffprobe"
	}
	if len(o.Ladder) == 0 {
		o.Ladder = DefaultLadder()
	}
	if o.SegmentSeconds <= 0 {
		o.SegmentSeconds = 2
	}
	if o.PlaylistSize <= 0 {
		o.PlaylistSize = 6
	}
	if o.DeleteSlack < 0 {
		o.DeleteSlack = 0
	}
	if o.DeleteSlack == 0 {
		o.DeleteSlack = 4
	}
	if o.ProbeBytes <= 0 {
		o.ProbeBytes = 128 << 10
	}
	if o.ProbeTimeout <= 0 {
		o.ProbeTimeout = 2500 * time.Millisecond
	}
	if o.StopTimeout <= 0 {
		o.StopTimeout = 12 * time.Second
	}
	return o
}

// Validate 校验阶梯配置是否可用于编码。
func (o Options) Validate() error {
	if len(o.Ladder) == 0 {
		return fmt.Errorf("transcode: 码率阶梯为空")
	}
	names := make(map[string]bool, len(o.Ladder))
	for _, r := range o.Ladder {
		if strings.TrimSpace(r.Name) == "" {
			return fmt.Errorf("transcode: 档位名称不能为空")
		}
		if names[r.Name] {
			return fmt.Errorf("transcode: 档位名称 %q 重复", r.Name)
		}
		names[r.Name] = true
		if r.Width <= 0 || r.Height <= 0 {
			return fmt.Errorf("transcode: 档位 %s 的分辨率不合法", r.Name)
		}
		if r.VideoBitrate == "" || r.MaxRate == "" || r.BufSize == "" {
			return fmt.Errorf("transcode: 档位 %s 缺少码率参数", r.Name)
		}
	}
	return nil
}

// BuildArgs 构造 ffmpeg 参数。hasAudio=false 时不映射音频，输出纯视频 HLS。
func (o Options) BuildArgs(outDir string, hasAudio bool) []string {
	n := len(o.Ladder)
	seg := strconv.Itoa(o.SegmentSeconds)

	args := []string{
		"-hide_banner", "-loglevel", "warning", "-nostdin",
		// 推流数据从标准输入来，时间戳由容器提供，补 genpts 更稳。
		"-fflags", "+genpts",
		"-i", "pipe:0",
	}

	// 一次解码、多次缩放：split 后每档独立 scale+pad，保证输出分辨率固定。
	var fc strings.Builder
	fmt.Fprintf(&fc, "[0:v]split=%d", n)
	for i := range o.Ladder {
		fmt.Fprintf(&fc, "[s%d]", i)
	}
	for i, r := range o.Ladder {
		fmt.Fprintf(&fc,
			";[s%d]scale=w=%d:h=%d:force_original_aspect_ratio=decrease,"+
				"pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1[v%d]",
			i, r.Width, r.Height, r.Width, r.Height, i)
	}
	if hasAudio {
		// 音频也拆成 N 路独立编码：ffmpeg 9.x 的 HLS muxer 不再允许
		// 同一条基本流出现在多个 variant 里（旧写法 v:0,a:0 v:1,a:0 会报
		// Same elementary stream found more than once）。
		fmt.Fprintf(&fc, ";[0:a]asplit=%d", n)
		for i := range o.Ladder {
			fmt.Fprintf(&fc, "[a%d]", i)
		}
	}
	args = append(args, "-filter_complex", fc.String())

	// 每档输出：编码参数带输出流选择器（:v:N），作用域明确是第 N 条视频输出流。
	// 不带选择器时旧版 ffmpeg 按“紧跟 -map”推断作用域，而 ffmpeg 9.x 会视为全局
	// 选项导致多档参数互相覆盖（Same elementary stream found more than once）。
	keyframe := fmt.Sprintf("expr:gte(t,n_forced*%s)", seg)
	for i, r := range o.Ladder {
		args = append(args,
			"-map", fmt.Sprintf("[v%d]", i),
			fmt.Sprintf("-c:v:%d", i), "libx264",
			fmt.Sprintf("-preset:v:%d", i), "veryfast",
			fmt.Sprintf("-profile:v:%d", i), "main",
			fmt.Sprintf("-pix_fmt:v:%d", i), "yuv420p",
			fmt.Sprintf("-b:v:%d", i), r.VideoBitrate,
			fmt.Sprintf("-maxrate:v:%d", i), r.MaxRate,
			fmt.Sprintf("-bufsize:v:%d", i), r.BufSize,
			// GOP 与分片时长对齐：强制每片开头都是关键帧，播放器才能独立起播。
			fmt.Sprintf("-sc_threshold:v:%d", i), "0",
			fmt.Sprintf("-force_key_frames:v:%d", i), keyframe,
			fmt.Sprintf("-g:v:%d", i), strconv.Itoa(30*o.SegmentSeconds),
		)
	}

	if hasAudio {
		// 每档一条独立音轨（asplit 出来的 [a i]），与视频一一对应。
		for i, r := range o.Ladder {
			args = append(args,
				"-map", fmt.Sprintf("[a%d]", i),
				fmt.Sprintf("-c:a:%d", i), "aac",
				fmt.Sprintf("-b:a:%d", i), r.AudioBitrate,
				fmt.Sprintf("-ac:a:%d", i), "2",
				fmt.Sprintf("-ar:a:%d", i), "48000",
			)
		}
	}

	// 多档 HLS：%v 会被 var_stream_map 中的 name 替换成档位目录。
	slack := o.DeleteSlack
	if slack <= 0 {
		slack = 4
	}
	args = append(args,
		"-f", "hls",
		"-hls_time", seg,
		"-hls_list_size", strconv.Itoa(o.PlaylistSize),
		"-hls_delete_threshold", strconv.Itoa(slack),
		"-hls_flags", "delete_segments+independent_segments+temp_file",
		"-hls_segment_type", "mpegts",
		"-hls_segment_filename", filepath.Join(outDir, "%v", "seg_%05d.ts"),
		"-master_pl_name", "master.m3u8",
		"-max_muxing_queue_size", "1024",
		"-var_stream_map", o.VarStreamMap(hasAudio),
		filepath.Join(outDir, "%v", "index.m3u8"),
	)
	return args
}

// VarStreamMap 描述输出流到档位目录的映射。
// 音视频按输出顺序编号：第 i 档对应 v:i 与 a:i（每档音轨独立编码）。
func (o Options) VarStreamMap(hasAudio bool) string {
	parts := make([]string, 0, len(o.Ladder))
	for i, r := range o.Ladder {
		if hasAudio {
			parts = append(parts, fmt.Sprintf("v:%d,a:%d,name:%s", i, i, r.Name))
		} else {
			parts = append(parts, fmt.Sprintf("v:%d,name:%s", i, r.Name))
		}
	}
	return strings.Join(parts, " ")
}

// PrepareOutputDir 清空并重建输出目录，为一次新的推流做准备。
func PrepareOutputDir(dir string, ladder []Rendition) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	for _, r := range ladder {
		if err := os.MkdirAll(filepath.Join(dir, r.Name), 0o755); err != nil {
			return err
		}
	}
	return nil
}
