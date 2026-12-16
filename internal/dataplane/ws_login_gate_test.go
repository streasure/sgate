package dataplane

import (
	"bytes"
	"encoding/binary"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/panjf2000/gnet/v2"
	"github.com/streasure/protocol/commonstruct"
	protoGw "github.com/streasure/protocol/gateway"
	"github.com/streasure/sgate/internal/config"
	"github.com/streasure/sgate/internal/security"
	"google.golang.org/protobuf/proto"
)

// wsAckMockConn 捕获 WS 登录回写帧：同步拒绝路径走 Write（SendSync），
// 异步 ack 走 AsyncWrite（sendFrameAsync）；回调即时触发模拟 gnet 写完成。
type wsAckMockConn struct {
	gnet.Conn
	mu      sync.Mutex
	written []byte
	closed  bool
}

func (c *wsAckMockConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.written = append(c.written, b...)
	return len(b), nil
}

func (c *wsAckMockConn) AsyncWrite(b []byte, cb gnet.AsyncCallback) error {
	_, _ = c.Write(b)
	if cb != nil {
		_ = cb(c, nil)
	}
	return nil
}

func (c *wsAckMockConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *wsAckMockConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234}
}

// writtenCopy 加锁拷贝已写入字节（异步 ack 由后台协程写入，读写需加锁防 -race）。
func (c *wsAckMockConn) writtenCopy() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.written...)
}

// isClosed 加锁读取关闭标记。
func (c *wsAckMockConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// wsLoginEnv WS LoginGate 测试环境：引擎 + 已注册的 WS 连接
// （isWebSocket=true，sendWebSocketLoginAck 才能按 WS 封帧回写）。
type wsLoginEnv struct {
	gw     *Engine
	mc     *wsAckMockConn
	ws     *WebSocketConnection
	connID string
}

func newWSLoginEnv(t *testing.T, cfg *config.Config) *wsLoginEnv {
	t.Helper()
	gw := newTestEngine(cfg)
	mc := &wsAckMockConn{}
	connID := gw.connectionManager.AddConnection(mc, "", true)
	ws := NewWebSocketConnection(mc)
	ws.SetConnectionID(connID)
	env := &wsLoginEnv{gw: gw, mc: mc, ws: ws, connID: connID}
	t.Cleanup(func() {
		gw.connectionManager.RemoveConnection(env.connID) // 否则 Close drain 等待
		gw.Close()
	})
	return env
}

// wsLoginFrame 构造 LoginGate 入站载荷（transport 剥掉 WS 头后交给
// HandleWSData 的 MessageFrame 字节）。
func wsLoginFrame(t *testing.T, req *protoGw.LoginGateReq) []byte {
	t.Helper()
	body, err := proto.Marshal(req)
	if err != nil {
		t.Fatalf("marshal LoginGateReq: %v", err)
	}
	frame, err := protoGw.MarshalClientMessage(&protoGw.StreamData{
		Cmd:   protoGw.CmdLoginGate,
		SeqId: 1,
		Data:  body,
	})
	if err != nil {
		t.Fatalf("marshal client message: %v", err)
	}
	return frame
}

// wsPayload 剥掉服务端写出的 WS binary 帧头（EncodeWSFrame 的逆），返回载荷。
func wsPayload(t *testing.T, b []byte) []byte {
	t.Helper()
	if len(b) < 2 {
		t.Fatalf("ws frame too short: len=%d", len(b))
	}
	if b[0] != 0x82 {
		t.Fatalf("opcode=%#x, want 0x82", b[0])
	}
	n := int(b[1] & 0x7f)
	off := 2
	switch n {
	case 126:
		if len(b) < 4 {
			t.Fatalf("ws 16-bit header too short: len=%d", len(b))
		}
		n = int(binary.BigEndian.Uint16(b[2:4]))
		off = 4
	case 127:
		if len(b) < 10 {
			t.Fatalf("ws 64-bit header too short: len=%d", len(b))
		}
		n = int(binary.BigEndian.Uint64(b[2:10]))
		off = 10
	}
	if off+n > len(b) {
		t.Fatalf("frame len=%d exceeds written=%d", n, len(b)-off)
	}
	return b[off : off+n]
}

// decodeWSAck 解出 LoginGateAck（WS 帧 → MessageFrame → ack 体）。
func decodeWSAck(t *testing.T, b []byte) *protoGw.LoginGateAck {
	t.Helper()
	msg, ok := protoGw.DecodeClientMessage(wsPayload(t, b))
	if !ok {
		t.Fatal("DecodeClientMessage failed")
	}
	if msg.Cmd != protoGw.CmdLoginGateAck || len(msg.Data) == 0 {
		t.Fatalf("cmd=%d dataLen=%d, want CmdLoginGateAck with body", msg.Cmd, len(msg.Data))
	}
	ack := &protoGw.LoginGateAck{}
	if err := proto.Unmarshal(msg.Data, ack); err != nil {
		t.Fatalf("unmarshal LoginGateAck: %v", err)
	}
	return ack
}

// decodeWSError 解出错误帧（WS 帧 → MessageFrame{CmdError} → ErrorResponse）。
func decodeWSError(t *testing.T, b []byte) *commonstruct.ErrorResponse {
	t.Helper()
	msg, ok := protoGw.DecodeClientMessage(wsPayload(t, b))
	if !ok {
		t.Fatal("DecodeClientMessage failed")
	}
	if msg.Cmd != protoGw.CmdError || len(msg.Data) == 0 {
		t.Fatalf("cmd=%d dataLen=%d, want CmdError with body", msg.Cmd, len(msg.Data))
	}
	resp := &commonstruct.ErrorResponse{}
	if err := proto.Unmarshal(msg.Data, resp); err != nil {
		t.Fatalf("unmarshal ErrorResponse: %v", err)
	}
	return resp
}

// TestHandleWSData_LoginGateRejectPaths WS LoginGate 捷径的同步拒绝路径：
// 过载 503 / 限流 429 / 请求非法 400 / 目标维护 503 / 登录槽满 429。
// 全部在事件循环内同步回 ack（SendSync），不断连、不进异步校验。
func TestHandleWSData_LoginGateRejectPaths(t *testing.T) {
	t.Run("过载 503", func(t *testing.T) {
		env := newWSLoginEnv(t, minimalConfig())
		env.gw.overloadProtector.overloadFlag.Store(1)

		if err := env.gw.HandleWSData(env.ws, wsLoginFrame(t,
			&protoGw.LoginGateReq{ServerId: "logic:zone:1", UserId: "u1"})); err != nil {
			t.Fatalf("HandleWSData: %v", err)
		}
		ack := decodeWSAck(t, env.mc.writtenCopy())
		if ack.Code != 503 || ack.Message != "server overload" {
			t.Fatalf("ack code=%d msg=%q, want 503 server overload", ack.Code, ack.Message)
		}
		if ack.SessionId != env.connID {
			t.Fatalf("ack session=%q, want %q", ack.SessionId, env.connID)
		}
		if got := env.gw.messagesDroppedOverload.Load(); got != 1 {
			t.Fatalf("messagesDroppedOverload=%d, want 1", got)
		}
		if env.mc.isClosed() {
			t.Fatal("reject must not close connection")
		}
	})

	t.Run("限流 429", func(t *testing.T) {
		env := newWSLoginEnv(t, minimalConfig())
		// 测试未起 SecurityComponent，直接注入限流器（与 TCP 路径同款）
		env.gw.res.RateLimiter = security.NewRateLimiter(1, time.Hour)
		env.gw.res.RateLimiter.SetDimensionConfig("ip", security.DimensionConfig{
			MaxTokens: 1, BurstTokens: 1, TokenRefresh: time.Hour,
		})
		if !env.gw.res.RateLimiter.Allow("ip", "127.0.0.1") {
			t.Fatal("setup: first ip allow should pass")
		}

		if err := env.gw.HandleWSData(env.ws, wsLoginFrame(t,
			&protoGw.LoginGateReq{ServerId: "logic:zone:1", UserId: "u1"})); err != nil {
			t.Fatalf("HandleWSData: %v", err)
		}
		ack := decodeWSAck(t, env.mc.writtenCopy())
		if ack.Code != 429 || ack.Message != "rate limited" {
			t.Fatalf("ack code=%d msg=%q, want 429 rate limited", ack.Code, ack.Message)
		}
		if got := env.gw.messagesDroppedRateLimit.Load(); got != 1 {
			t.Fatalf("messagesDroppedRateLimit=%d, want 1", got)
		}
	})

	t.Run("请求非法 400", func(t *testing.T) {
		env := newWSLoginEnv(t, minimalConfig())

		// ServerId 为空 = 非法 LoginGateReq
		if err := env.gw.HandleWSData(env.ws, wsLoginFrame(t,
			&protoGw.LoginGateReq{UserId: "u1"})); err != nil {
			t.Fatalf("HandleWSData: %v", err)
		}
		ack := decodeWSAck(t, env.mc.writtenCopy())
		if ack.Code != 400 || ack.Message != "invalid login gate request" {
			t.Fatalf("ack code=%d msg=%q, want 400 invalid login gate request", ack.Code, ack.Message)
		}
	})

	t.Run("目标维护 503", func(t *testing.T) {
		env := newWSLoginEnv(t, minimalConfig())
		env.gw.maintenance.enable("logic:zone:1", "", "upgrade")
		defer env.gw.maintenance.disable("logic:zone:1", "")

		if err := env.gw.HandleWSData(env.ws, wsLoginFrame(t,
			&protoGw.LoginGateReq{ServerId: "logic:zone:1", UserId: "u1"})); err != nil {
			t.Fatalf("HandleWSData: %v", err)
		}
		ack := decodeWSAck(t, env.mc.writtenCopy())
		if ack.Code != 503 || ack.Message != "server in maintenance" {
			t.Fatalf("ack code=%d msg=%q, want 503 server in maintenance", ack.Code, ack.Message)
		}
		if ack.ServerId != "logic:zone:1" {
			t.Fatalf("ack serverId=%q, want logic:zone:1", ack.ServerId)
		}
	})

	t.Run("登录槽满 429", func(t *testing.T) {
		env := newWSLoginEnv(t, minimalConfig())
		for i := cap(env.gw.loginSlots); i > 0; i-- {
			if !env.gw.acquireLoginSlot() {
				t.Fatalf("setup: slot %d already full", i)
			}
		}
		t.Cleanup(func() {
			for i := cap(env.gw.loginSlots); i > 0; i-- {
				env.gw.releaseLoginSlot()
			}
		})

		if err := env.gw.HandleWSData(env.ws, wsLoginFrame(t,
			&protoGw.LoginGateReq{ServerId: "logic:zone:1", UserId: "u1"})); err != nil {
			t.Fatalf("HandleWSData: %v", err)
		}
		ack := decodeWSAck(t, env.mc.writtenCopy())
		if ack.Code != 429 || ack.Message != "too many concurrent logins" {
			t.Fatalf("ack code=%d msg=%q, want 429 too many concurrent logins", ack.Code, ack.Message)
		}
	})
}

// TestFinishWSLoginGate_InvalidKey401 loginValidation 开启且无 loginserver 连接：
// 校验 fail-closed，ack 经 panicutil.Go 协程 + sendFrameAsync 异步回写 401。
func TestFinishWSLoginGate_InvalidKey401(t *testing.T) {
	cfg := minimalConfig()
	cfg.LoginValidation.Enabled = true
	env := newWSLoginEnv(t, cfg)

	if err := env.gw.HandleWSData(env.ws, wsLoginFrame(t,
		&protoGw.LoginGateReq{ServerId: "logic:zone:1", UserId: "u1", LoginKey: "bad-key"})); err != nil {
		t.Fatalf("HandleWSData: %v", err)
	}

	// ack 在后台协程内异步写入，轮询等待
	var written []byte
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if written = env.mc.writtenCopy(); len(written) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(written) == 0 {
		t.Fatal("async ack not written within 3s")
	}
	ack := decodeWSAck(t, written)
	if ack.Code != 401 || ack.Message != "invalid login key" {
		t.Fatalf("ack code=%d msg=%q, want 401 invalid login key", ack.Code, ack.Message)
	}
}

// TestTruncateEcho 坏帧回显截断到 maxEchoLen（防带宽放大 + 内容外泄）。
func TestTruncateEcho(t *testing.T) {
	if got := truncateEcho([]byte("hello")); got != "hello" {
		t.Fatalf("short payload = %q, want unchanged", got)
	}
	exact := bytes.Repeat([]byte{'a'}, maxEchoLen)
	if got := truncateEcho(exact); got != string(exact) {
		t.Fatalf("exact-boundary payload altered: len=%d", len(got))
	}
	long := bytes.Repeat([]byte{'b'}, maxEchoLen+100)
	got := truncateEcho(long)
	if len(got) != maxEchoLen || got != string(long[:maxEchoLen]) {
		t.Fatalf("long payload len=%d, want first %d bytes", len(got), maxEchoLen)
	}
}

// TestHandleWSData_BadFrameTruncatedEcho 坏帧逐条回错误帧：回显截断到
// maxEchoLen（不整段回传），wsDecodeFailures 计数同步累加（日志采样分母）。
func TestHandleWSData_BadFrameTruncatedEcho(t *testing.T) {
	env := newWSLoginEnv(t, minimalConfig())

	// 无效 wire type 的字段标签：解码必失败；载荷 301 字节 > maxEchoLen
	bad := append([]byte{0x0F}, bytes.Repeat([]byte{'x'}, 300)...)
	if err := env.gw.HandleWSData(env.ws, bad); err != nil {
		t.Fatalf("HandleWSData: %v", err)
	}
	if n := env.gw.wsDecodeFailures.Load(); n != 1 {
		t.Fatalf("wsDecodeFailures=%d, want 1", n)
	}
	resp := decodeWSError(t, env.mc.writtenCopy())
	if resp.GetError().GetMessage() != "Invalid message format" {
		t.Fatalf("message=%q, want Invalid message format", resp.GetError().GetMessage())
	}
	echo := resp.GetError().GetDetails()
	if len(echo) != maxEchoLen || echo != string(bad[:maxEchoLen]) {
		t.Fatalf("echo len=%d, want first %d bytes of bad frame", len(echo), maxEchoLen)
	}
	if env.mc.isClosed() {
		t.Fatal("bad frame must not close connection")
	}
}
