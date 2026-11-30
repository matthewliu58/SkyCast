package ws

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// echoServer 把收到的消息原样回写，用于验证握手与帧编解码。
func echoServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			t.Errorf("升级失败: %v", err)
			return
		}
		defer conn.Close()
		for {
			op, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if op == OpText || op == OpBinary {
				if err := conn.WriteMessage(op, data); err != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func wsURL(t *testing.T, srv *httptest.Server, path string) string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return "ws://" + u.Host + path
}

func TestDialEchoWithLengthVariants(t *testing.T) {
	srv := echoServer(t)
	conn, err := Dial(context.Background(), wsURL(t, srv, "/push"), nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	cases := [][]byte{
		[]byte("hi"),                      // 7 位长度
		bytes.Repeat([]byte("m"), 300),    // 16 位长度
		bytes.Repeat([]byte("l"), 70_000), // 64 位长度
		{},                                // 空消息
	}
	for i, payload := range cases {
		if err := conn.WriteMessage(OpBinary, payload); err != nil {
			t.Fatalf("第 %d 条写入失败: %v", i, err)
		}
		op, got, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("第 %d 条读取失败: %v", i, err)
		}
		if op != OpBinary {
			t.Fatalf("第 %d 条 opcode = %d", i, op)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("第 %d 条内容不一致: 收到 %d 字节，期望 %d", i, len(got), len(payload))
		}
	}
}

func TestRejectNonUpgrade(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := Upgrade(w, r); err == nil {
			t.Error("普通 HTTP 请求不应升级成功")
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/push")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("状态码 = %d", resp.StatusCode)
	}
}

// rawClient 手工完成握手，便于构造任意（包括分片、ping）的帧。
func rawClient(t *testing.T, srv *httptest.Server, path string) (net.Conn, *bufio.Reader) {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\n"+
		"Connection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, u.Host, key)
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("读取握手响应失败: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("握手状态码 = %d", resp.StatusCode)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, br
}

func writeClientFrame(t *testing.T, w io.Writer, fin bool, op byte, payload []byte) {
	t.Helper()
	head := make([]byte, 0, 14)
	b0 := op & 0x0F
	if fin {
		b0 |= 0x80
	}
	head = append(head, b0)
	switch {
	case len(payload) < 126:
		head = append(head, byte(len(payload))|0x80)
	case len(payload) <= 0xFFFF:
		head = append(head, 126|0x80, byte(len(payload)>>8), byte(len(payload)))
	default:
		head = append(head, 127|0x80)
		l := uint64(len(payload))
		for i := 7; i >= 0; i-- {
			head = append(head, byte(l>>(8*i)))
		}
	}
	mask := [4]byte{0x01, 0x02, 0x03, 0x04}
	head = append(head, mask[:]...)
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	if _, err := w.Write(append(head, masked...)); err != nil {
		t.Fatalf("写帧失败: %v", err)
	}
}

func readServerFrame(t *testing.T, r *bufio.Reader) (byte, []byte) {
	t.Helper()
	head := make([]byte, 2)
	if _, err := io.ReadFull(r, head); err != nil {
		t.Fatalf("读帧头失败: %v", err)
	}
	op := head[0] & 0x0F
	length := int(head[1] & 0x7F)
	if length == 126 {
		ext := make([]byte, 2)
		if _, err := io.ReadFull(r, ext); err != nil {
			t.Fatal(err)
		}
		length = int(ext[0])<<8 | int(ext[1])
	} else if length == 127 {
		ext := make([]byte, 8)
		if _, err := io.ReadFull(r, ext); err != nil {
			t.Fatal(err)
		}
		length = int(ext[4])<<24 | int(ext[5])<<16 | int(ext[6])<<8 | int(ext[7])
	}
	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			t.Fatal(err)
		}
	}
	return op, payload
}

func TestFragmentedMessageAndPing(t *testing.T) {
	received := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		op, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		received <- fmt.Sprintf("%d:%s", op, data)
	}))
	defer srv.Close()

	conn, br := rawClient(t, srv, "/push")
	// 先发一个 ping，服务端应自动回 pong。
	writeClientFrame(t, conn, true, OpPing, []byte("p"))
	op, payload := readServerFrame(t, br)
	if op != OpPong || string(payload) != "p" {
		t.Fatalf("期望收到 pong 回显，实际 op=%d payload=%q", op, payload)
	}
	// 再发一条分片文本消息：hello 拆成 he + llo。
	writeClientFrame(t, conn, false, OpText, []byte("he"))
	writeClientFrame(t, conn, true, OpContinuation, []byte("llo"))

	select {
	case got := <-received:
		if got != fmt.Sprintf("%d:hello", OpText) {
			t.Fatalf("服务端收到的消息 = %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("超时未收到聚合消息")
	}
}

func TestReaderHonoursDeadline(t *testing.T) {
	// 服务端只握手不发送数据，Reader 应在超时后返回。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()

	conn, err := Dial(context.Background(), wsURL(t, srv, "/push"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	reader := NewReader(conn)
	buf := make([]byte, 1024)
	if err := reader.SetReadDeadline(time.Now().Add(80 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	n, err := reader.Read(buf)
	if n != 0 {
		t.Fatalf("不应读到数据，实际 %d 字节", n)
	}
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("期望超时错误，实际 %v", err)
	}
}
