package transcode

import (
	"bytes"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWithDefaults(t *testing.T) {
	o := Options{}.WithDefaults()
	if o.FFmpeg != "ffmpeg" || o.FFprobe != "ffprobe" {
		t.Fatalf("默认可执行文件不对: %+v", o)
	}
	if len(o.Ladder) != 3 {
		t.Fatalf("默认阶梯档位数 = %d, 期望 3", len(o.Ladder))
	}
	if o.SegmentSeconds != 2 || o.PlaylistSize != 6 {
		t.Fatalf("默认分片参数不对: %+v", o)
	}
	if o.ProbeTimeout <= 0 || o.StopTimeout <= 0 {
		t.Fatalf("默认探测/收尾超时未设置: %+v", o)
	}
}

func TestBuildArgsWithAudio(t *testing.T) {
	o := Options{SegmentSeconds: 2, PlaylistSize: 6, Ladder: DefaultLadder()}
	args := strings.Join(o.BuildArgs("/tmp/out", true), " ")

	for _, want := range []string{
		"-i pipe:0",
		"[0:v]split=3",
		"scale=w=1280:h=720",
		"scale=w=854:h=480",
		"scale=w=640:h=360",
		"-map [v0]",
		"-map [v1]",
		"-map [v2]",
		"-c:v:0 libx264",
		"-c:v:2 libx264",
		"-b:v:1 900k",
		"-force_key_frames:v:0 expr:gte(t,n_forced*2)",
		"[0:a]asplit=3[a0][a1][a2]",
		"-map [a0]",
		"-map [a2]",
		"-c:a:0 aac",
		"-hls_time 2",
		"-hls_list_size 6",
		"-master_pl_name master.m3u8",
		"-var_stream_map v:0,a:0,name:720p v:1,a:1,name:480p v:2,a:2,name:360p",
		"/tmp/out/%v/index.m3u8",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("参数缺少 %q:\n%s", want, args)
		}
	}
	if strings.Contains(args, "-ac 1") {
		t.Fatal("音频应保持双声道输出")
	}
}

func TestBuildArgsWithoutAudio(t *testing.T) {
	o := Options{Ladder: DefaultLadder()}
	args := strings.Join(o.BuildArgs("/tmp/out", false), " ")
	if strings.Contains(args, "0:a:0") || strings.Contains(args, "asplit") || strings.Contains(args, "a:0,name") {
		t.Fatalf("无音轨时不应映射音频:\n%s", args)
	}
	if !strings.Contains(args, "v:0,name:720p v:1,name:480p v:2,name:360p") {
		t.Fatalf("无音轨时 var_stream_map 不正确:\n%s", args)
	}
}

func TestValidateRejectsBadLadder(t *testing.T) {
	cases := []struct {
		name   string
		ladder []Rendition
	}{
		{"空名称", []Rendition{{Name: "", Width: 1, Height: 1, VideoBitrate: "1k", MaxRate: "1k", BufSize: "1k"}}},
		{"重复名称", []Rendition{
			{Name: "720p", Width: 1, Height: 1, VideoBitrate: "1k", MaxRate: "1k", BufSize: "1k"},
			{Name: "720p", Width: 1, Height: 1, VideoBitrate: "1k", MaxRate: "1k", BufSize: "1k"},
		}},
		{"缺码率", []Rendition{{Name: "720p", Width: 1280, Height: 720}}},
		{"分辨率非法", []Rendition{{Name: "720p", Width: 0, Height: 720, VideoBitrate: "1k", MaxRate: "1k", BufSize: "1k"}}},
	}
	for _, c := range cases {
		if err := (Options{Ladder: c.ladder}).Validate(); err == nil {
			t.Fatalf("%s 应校验失败", c.name)
		}
	}
	if err := (Options{Ladder: DefaultLadder()}).Validate(); err != nil {
		t.Fatalf("默认阶梯应校验通过: %v", err)
	}
}

func TestCollectWithTimeout(t *testing.T) {
	// 一个只吐 1000 字节然后阻塞的连接，验证超时能带回已收数据。
	r, w := net.Pipe()
	defer w.Close()
	go func() {
		_, _ = w.Write([]byte(strings.Repeat("x", 1000)))
		time.Sleep(2 * time.Second)
	}()
	data, err := Collect(r, 1<<20, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("Collect 不应该报错: %v", err)
	}
	if len(data) != 1000 {
		t.Fatalf("收集到 %d 字节，期望 1000", len(data))
	}
}

// deadlineReader 记录最后一次设置的读超时，并转发给底层连接。
type deadlineReader struct {
	r  io.Reader
	mu sync.Mutex
	at time.Time
}

func (d *deadlineReader) Read(p []byte) (int, error) { return d.r.Read(p) }

func (d *deadlineReader) SetReadDeadline(t time.Time) error {
	d.mu.Lock()
	d.at = t
	d.mu.Unlock()
	if setter, ok := d.r.(interface{ SetReadDeadline(time.Time) error }); ok {
		return setter.SetReadDeadline(t)
	}
	return nil
}

func (d *deadlineReader) deadline() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.at
}

func TestCollectClearsDeadline(t *testing.T) {
	// 读满样本是正常路径：返回后连接上不能残留 deadline，
	// 否则推流会在探测超时点（默认 2.5s）被误断。
	payload := bytes.Repeat([]byte("d"), 4096)
	d := &deadlineReader{r: bytes.NewReader(payload)}
	got, err := Collect(d, int64(len(payload)), time.Second)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(got) != len(payload) {
		t.Fatalf("收集到 %d 字节，期望 %d", len(got), len(payload))
	}
	if !d.deadline().IsZero() {
		t.Fatalf("读满样本后仍残留读超时 %v，后续推流会被误断", d.deadline())
	}
}

func TestCollectClearsDeadlineOnTimeout(t *testing.T) {
	r, w := net.Pipe()
	defer w.Close()
	d := &deadlineReader{r: r}
	got, err := Collect(d, 1<<20, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("超时但没读到数据时不应报错: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("不应收集到数据，实际 %d 字节", len(got))
	}
	if !d.deadline().IsZero() {
		t.Fatalf("超时路径也应清掉读超时，实际残留 %v", d.deadline())
	}
}
