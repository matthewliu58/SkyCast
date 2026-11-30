package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Session 是一次推流对应的 ffmpeg 转码进程。
type Session struct {
	key      string
	outDir   string
	hasAudio bool
	opts     Options

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *ringBuffer
	done   chan struct{}

	mu      sync.Mutex
	bytes   int64
	started time.Time
	closed  bool
	waitErr error
}

// StartSession 启动一次转码：先清空输出目录，再拉起 ffmpeg。
func (o Options) StartSession(key, outDir string, hasAudio bool) (*Session, error) {
	opts := o.WithDefaults()
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if err := PrepareOutputDir(outDir, opts.Ladder); err != nil {
		return nil, fmt.Errorf("准备输出目录失败: %w", err)
	}

	cmd := exec.Command(opts.FFmpeg, opts.BuildArgs(outDir, hasAudio)...)
	cmd.Dir = outDir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stderr := &ringBuffer{max: 8 << 10}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 ffmpeg 失败（是否已安装？先跑 scripts/bootstrap.sh）: %w", err)
	}

	s := &Session{
		key:      key,
		outDir:   outDir,
		hasAudio: hasAudio,
		opts:     opts,
		cmd:      cmd,
		stdin:    stdin,
		stderr:   stderr,
		done:     make(chan struct{}),
		started:  time.Now(),
	}
	go func() {
		s.waitErr = cmd.Wait()
		close(s.done)
	}()
	return s, nil
}

// Key 返回推流标识。
func (s *Session) Key() string { return s.key }

// OutDir 返回 HLS 输出目录。
func (s *Session) OutDir() string { return s.outDir }

// HasAudio 表示本次转码是否包含音轨。
func (s *Session) HasAudio() bool { return s.hasAudio }

// Write 把原始码流写进 ffmpeg 的标准输入。
func (s *Session) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	n, err := s.stdin.Write(p)
	s.bytes += int64(n)
	return n, err
}

// Stop 关闭输入让 ffmpeg 写完播放列表尾帧，超时则强制结束。
func (s *Session) Stop() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		_ = s.stdin.Close()
	}
	s.mu.Unlock()

	select {
	case <-s.done:
	case <-time.After(s.opts.StopTimeout):
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		<-s.done
		return fmt.Errorf("ffmpeg 收尾超时，已强制结束")
	}
	if s.waitErr != nil {
		return fmt.Errorf("ffmpeg 退出异常: %v: %s", s.waitErr, s.stderr.String())
	}
	return nil
}

// Done 在 ffmpeg 退出后关闭。
func (s *Session) Done() <-chan struct{} { return s.done }

// Stats 返回已写入字节数、运行时长与音轨情况。
func (s *Session) Stats() (bytes int64, elapsed time.Duration, hasAudio bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bytes, time.Since(s.started), s.hasAudio
}

// Stderr 返回 ffmpeg 最近的错误输出。
func (s *Session) Stderr() string { return s.stderr.String() }

// ---------------------------------------------------------------- 音轨探测

// Collect 从 r 读取最多 maxBytes 的数据作为探测样本。
// 读满、超时或对端结束都会返回已收集的数据；一个字节都没读到才返回错误。
func Collect(r io.Reader, maxBytes int64, timeout time.Duration) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 128 << 10
	}
	deadline := time.Now().Add(timeout)
	type deadliner interface{ SetReadDeadline(time.Time) error }
	dl, canDeadline := r.(deadliner)

	buf := make([]byte, 0, maxBytes)
	chunk := make([]byte, 32<<10)
	if canDeadline {
		// 探测用的 deadline 必须在本函数返回时清掉：
		// 读满样本是正常路径，若把 deadline 留在连接上，后续推流会在超时点被误断。
		defer func() { _ = dl.SetReadDeadline(time.Time{}) }()
	}
	for int64(len(buf)) < maxBytes {
		if canDeadline {
			if err := dl.SetReadDeadline(deadline); err != nil {
				break
			}
		}
		want := int64(len(chunk))
		if remain := maxBytes - int64(len(buf)); remain < want {
			want = remain
		}
		n, err := r.Read(chunk[:want])
		if n > 0 {
			buf = append(buf, chunk[:n]...)
		}
		if err != nil {
			if isTimeout(err) {
				break
			}
			if len(buf) > 0 {
				break
			}
			return nil, err
		}
	}
	return buf, nil
}

func isTimeout(err error) bool {
	var ne interface{ Timeout() bool }
	return errors.As(err, &ne) && ne.Timeout()
}

// Probe 用 ffprobe 判断样本里是否含有音轨。
// 样本通常是浏览器推上来的 WebM / fMP4 头部，足以解析出轨道列表。
func (o Options) Probe(ctx context.Context, sample []byte) (hasAudio bool, err error) {
	if len(sample) == 0 {
		return false, fmt.Errorf("transcode: 探测样本为空")
	}
	tmp, err := os.CreateTemp("", "skycast-probe-*")
	if err != nil {
		return false, err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(sample); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}

	ffprobe := o.FFprobe
	if ffprobe == "" {
		ffprobe = "ffprobe"
	}
	cmd := exec.CommandContext(ctx, ffprobe,
		"-v", "error",
		"-show_entries", "stream=codec_type",
		"-of", "csv=p=0",
		name,
	)
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("ffprobe 执行失败: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		switch strings.TrimSpace(line) {
		case "audio":
			return true, nil
		case "video":
			// 视频轨是必需的，这里只需要确认音轨是否出现。
		}
	}
	return false, nil
}

// ---------------------------------------------------------------- 错误缓冲

type ringBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.max {
		r.buf = r.buf[len(r.buf)-r.max:]
	}
	return len(p), nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.TrimSpace(string(r.buf))
}
