// Package ws 是一个只覆盖推流场景所需子集的 WebSocket（RFC 6455）实现：
// 服务端升级、客户端握手、二进制/文本消息、ping/pong、close 握手。
//
// 之所以自己实现而不引入第三方库：整个项目坚持零外部 Go 依赖，
// 而推流只需要「握手 + 收发二进制帧」这一小块协议。
package ws

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// 帧操作码。
const (
	OpContinuation byte = 0x0
	OpText         byte = 0x1
	OpBinary       byte = 0x2
	OpClose        byte = 0x8
	OpPing         byte = 0x9
	OpPong         byte = 0xA
)

const (
	acceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	// maxPayload 限制单条消息大小，避免恶意端撑爆内存。
	maxPayload = 8 << 20
)

var (
	// ErrClosed 表示对端已关闭连接。
	ErrClosed = errors.New("ws: 连接已关闭")
	// ErrNotUpgrade 表示这不是一个合法的 WebSocket 升级请求。
	ErrNotUpgrade = errors.New("ws: 不是合法的 WebSocket 升级请求")
)

// Conn 是一条 WebSocket 连接。
type Conn struct {
	conn   net.Conn
	br     *bufio.Reader
	bw     *bufio.Writer
	client bool // 客户端发出的帧必须加掩码

	wmu       sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

// IsUpgrade 判断 HTTP 请求是否是 WebSocket 升级请求。
func IsUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		headerContainsToken(r.Header.Get("Connection"), "upgrade")
}

func headerContainsToken(header, token string) bool {
	for _, part := range strings.Split(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

// Upgrade 在 HTTP handler 内完成服务端握手。
func Upgrade(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	if r.Method != http.MethodGet || !IsUpgrade(r) {
		return nil, ErrNotUpgrade
	}
	if v := r.Header.Get("Sec-WebSocket-Version"); v != "13" {
		return nil, fmt.Errorf("ws: 不支持的协议版本 %q，仅支持 13", v)
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		return nil, fmt.Errorf("ws: 缺少 Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, fmt.Errorf("ws: 当前 ResponseWriter 不支持 Hijack")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	// 握手完成后由我们接管连接，不再走 http.Server 的超时控制。
	_ = conn.SetDeadline(time.Time{})

	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + acceptKey(key) + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &Conn{conn: conn, br: rw.Reader, bw: rw.Writer}, nil
}

func acceptKey(key string) string {
	sum := sha1.Sum([]byte(key + acceptGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// Dial 建立客户端连接，支持 ws:// 与 wss://。
func Dial(ctx context.Context, rawURL string, header http.Header) (*Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return nil, fmt.Errorf("ws: 不支持的 scheme %q", u.Scheme)
	}
	host := u.Host
	if u.Port() == "" {
		if u.Scheme == "wss" {
			host = net.JoinHostPort(u.Hostname(), "443")
		} else {
			host = net.JoinHostPort(u.Hostname(), "80")
		}
	}

	var d net.Dialer
	raw, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "wss" {
		tlsConn := tls.Client(raw, &tls.Config{ServerName: u.Hostname()})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		raw = tlsConn
	}

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = raw.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)

	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\n", u.RequestURI())
	fmt.Fprintf(&b, "Host: %s\r\n", u.Host)
	b.WriteString("Upgrade: websocket\r\nConnection: Upgrade\r\n")
	fmt.Fprintf(&b, "Sec-WebSocket-Key: %s\r\n", key)
	b.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vs := range header {
		for _, v := range vs {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(raw, b.String()); err != nil {
		_ = raw.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(raw, 16<<10)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = raw.Close()
		return nil, fmt.Errorf("ws: 握手失败，状态码 %d", resp.StatusCode)
	}
	if got, want := resp.Header.Get("Sec-WebSocket-Accept"), acceptKey(key); got != want {
		_ = raw.Close()
		return nil, fmt.Errorf("ws: Sec-WebSocket-Accept 校验失败")
	}
	return &Conn{conn: raw, br: br, bw: bufio.NewWriterSize(raw, 16<<10), client: true}, nil
}

// SetReadDeadline 设置读超时；零值表示不超时。
func (c *Conn) SetReadDeadline(t time.Time) error { return c.conn.SetReadDeadline(t) }

// RemoteAddr 返回对端地址。
func (c *Conn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

// ReadMessage 读取一条完整消息（自动聚合分片、自动回复 ping）。
// 收到 close 帧时返回 ErrClosed。
func (c *Conn) ReadMessage() (byte, []byte, error) {
	var (
		op      byte
		payload []byte
		started bool
	)
	for {
		fin, frameOp, data, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch frameOp {
		case OpPing:
			if err := c.WriteMessage(OpPong, data); err != nil {
				return 0, nil, err
			}
			continue
		case OpPong:
			continue
		case OpClose:
			_ = c.WriteMessage(OpClose, nil)
			_ = c.Close()
			return 0, nil, ErrClosed
		case OpText, OpBinary:
			if started {
				return 0, nil, fmt.Errorf("ws: 收到嵌套的数据帧")
			}
			started = true
			op = frameOp
			payload = append(payload, data...)
		case OpContinuation:
			if !started {
				return 0, nil, fmt.Errorf("ws: 收到孤立的 continuation 帧")
			}
			payload = append(payload, data...)
		default:
			return 0, nil, fmt.Errorf("ws: 不支持的操作码 0x%x", frameOp)
		}
		if len(payload) > maxPayload {
			return 0, nil, fmt.Errorf("ws: 消息超过 %d 字节上限", maxPayload)
		}
		if fin {
			return op, payload, nil
		}
	}
}

func (c *Conn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var head [2]byte
	if _, err = io.ReadFull(c.br, head[:]); err != nil {
		return false, 0, nil, err
	}
	fin = head[0]&0x80 != 0
	if head[0]&0x70 != 0 {
		return false, 0, nil, fmt.Errorf("ws: 不支持 RSV 扩展位")
	}
	op = head[0] & 0x0F
	masked := head[1]&0x80 != 0
	length := int64(head[1] & 0x7F)

	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	if length < 0 || length > maxPayload {
		return false, 0, nil, fmt.Errorf("ws: 帧长度 %d 超出上限", length)
	}
	if op >= 0x8 && (length > 125 || !fin) {
		return false, 0, nil, fmt.Errorf("ws: 控制帧格式非法")
	}

	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(c.br, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, length)
	if length > 0 {
		if _, err = io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return fin, op, payload, nil
}

// WriteMessage 发送一条完整消息（不自动分片）。
func (c *Conn) WriteMessage(op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()

	if err := c.conn.SetWriteDeadline(time.Now().Add(15 * time.Second)); err != nil {
		return err
	}
	var head [14]byte // 2 字节基础头 + 8 字节长度 + 4 字节掩码
	head[0] = 0x80 | (op & 0x0F)
	n := 2
	switch {
	case len(payload) < 126:
		head[1] = byte(len(payload))
	case len(payload) <= 0xFFFF:
		head[1] = 126
		binary.BigEndian.PutUint16(head[2:4], uint16(len(payload)))
		n = 4
	default:
		head[1] = 127
		binary.BigEndian.PutUint64(head[2:10], uint64(len(payload)))
		n = 10
	}

	var maskKey [4]byte
	if c.client {
		head[1] |= 0x80
		if _, err := rand.Read(maskKey[:]); err != nil {
			return err
		}
		copy(head[n:n+4], maskKey[:])
		n += 4
	}

	if _, err := c.bw.Write(head[:n]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if c.client {
			masked := make([]byte, len(payload))
			for i, b := range payload {
				masked[i] = b ^ maskKey[i%4]
			}
			if _, err := c.bw.Write(masked); err != nil {
				return err
			}
		} else if _, err := c.bw.Write(payload); err != nil {
			return err
		}
	}
	return c.bw.Flush()
}

// Reader 把 WebSocket 消息流适配成 io.Reader，
// 方便把推流数据直接喂给按字节读取的消费者（例如转码进程）。
type Reader struct {
	conn *Conn
	buf  []byte
}

// NewReader 包装连接。文本帧（控制消息）会被跳过。
func NewReader(c *Conn) *Reader { return &Reader{conn: c} }

// Read 实现 io.Reader。
func (r *Reader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		op, data, err := r.conn.ReadMessage()
		if err != nil {
			return 0, err
		}
		if op != OpBinary {
			continue
		}
		r.buf = data
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// SetReadDeadline 透传到底层连接，让带超时的采集能够退出。
func (r *Reader) SetReadDeadline(t time.Time) error { return r.conn.SetReadDeadline(t) }

// Close 发送 close 帧并关闭底层连接。
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.WriteMessage(OpClose, nil)
		c.closeErr = c.conn.Close()
	})
	return c.closeErr
}
