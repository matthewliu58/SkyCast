package main

import "testing"

func TestParseMaster(t *testing.T) {
	body := []byte("#EXTM3U\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=1280x720\n720p.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360\n360p.m3u8\n")
	rends := parseMaster(body, "http://127.0.0.1:8081/live/app/demo/master.m3u8")
	if len(rends) != 2 {
		t.Fatalf("清晰度数量 = %d, 期望 2", len(rends))
	}
	if rends[0].name != "720p" || rends[0].bandwidth != 2500000 {
		t.Fatalf("首个清晰度解析错误: %+v", rends[0])
	}
	want := "http://127.0.0.1:8081/live/app/demo/360p.m3u8"
	if rends[1].url != want {
		t.Fatalf("相对地址解析 = %q, 期望 %q", rends[1].url, want)
	}

	// 源站实际产物是 <档位>/index.m3u8，清晰度名应取目录名。
	body = []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=600000\n360p/index.m3u8\n")
	rends = parseMaster(body, "http://127.0.0.1:8081/live/app/demo/master.m3u8")
	if len(rends) != 1 || rends[0].name != "360p" {
		t.Fatalf("index.m3u8 应取目录名作清晰度名: %+v", rends)
	}
}

func TestPickRendition(t *testing.T) {
	rends := []rendition{
		{name: "720p", bandwidth: 2500000, url: "http://x/720p.m3u8"},
		{name: "360p", bandwidth: 800000, url: "http://x/360p.m3u8"},
	}
	if got := pickRendition(rends, ""); got.name != "360p" {
		t.Fatalf("默认应选最低码率, got %q", got.name)
	}
	if got := pickRendition(rends, "720P"); got.name != "720p" {
		t.Fatalf("按名称选择应大小写不敏感, got %q", got.name)
	}
	if got := pickRendition(rends, "1080p"); got.name != "360p" {
		t.Fatalf("未匹配时应回退最低码率, got %q", got.name)
	}
}

func TestParseMedia(t *testing.T) {
	body := []byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:10\n" +
		"#EXTINF:2.0,\nseg-10.ts\n#EXTINF:2.0,\nseg-11.ts\n")
	seq, segs, ended := parseMedia(body, "http://127.0.0.1:8081/live/app/demo/360p.m3u8")
	if seq != 10 || len(segs) != 2 || ended {
		t.Fatalf("seq=%d segs=%d ended=%v", seq, len(segs), ended)
	}
	if segs[1] != "http://127.0.0.1:8081/live/app/demo/seg-11.ts" {
		t.Fatalf("分片地址解析错误: %q", segs[1])
	}

	_, _, ended = parseMedia([]byte("#EXTM3U\n#EXT-X-ENDLIST\n"), "http://x/p.m3u8")
	if !ended {
		t.Fatal("应识别 EXT-X-ENDLIST")
	}
}

func TestPickActiveStream(t *testing.T) {
	body := []byte(`{"streams":[
		{"id":"app/old","stream":"app/old","active":false},
		{"id":"app/live-1a2b3c4d","stream":"app/live-1a2b3c4d","active":true}
	],"count":2}`)
	id, err := pickActiveStream(body)
	if err != nil || id != "app/live-1a2b3c4d" {
		t.Fatalf("id=%q err=%v", id, err)
	}

	if _, err := pickActiveStream([]byte(`{"streams":[],"count":0}`)); err == nil {
		t.Fatal("无活跃流时应报错")
	}
}
