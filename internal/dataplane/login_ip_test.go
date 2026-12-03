package dataplane

import (
	"testing"

	"github.com/streasure/sgate/internal/config"
)

// TestClientIPFor_PrefersRewrittenHost 验证 LoginGate/限流取的是连接对象上
// 经 PROXY 协议 / 反代 XFF 改写后的 IP（RemoteHost），而非原始 socket 对端。
// 回归：曾用 netutil.AddrHost(c.RemoteAddr())，反代部署下 IP 黑名单按代理 IP
// 比对（被封 IP 可绕过）、sess:ip 索引写错键（按 IP 踢人打不中）。
func TestClientIPFor_PrefersRewrittenHost(t *testing.T) {
	g := newTestEngine(&config.Config{
		HttpPort: 8081, Belong: "default", ServerID: "gw", ServerType: "Gateway", Zone: "default",
		Transports: []config.Transport{{Port: 48080}},
		GRPC:       config.GRPCConfig{Port: 50051},
		Cluster:    config.ClusterConfig{NodeID: "node"},
	})

	connID := g.connectionManager.AddConnection(mockConn{}, "", false)
	// 模拟反代握手改写：原始对端为代理 IP，改写后为真实客户端 IP
	if !g.connectionManager.UpdateConnectionIP(connID, "203.0.113.7") {
		t.Fatal("UpdateConnectionIP should report a change")
	}

	got := g.clientIPFor(connID, nil)
	if got != "203.0.113.7" {
		t.Fatalf("clientIPFor = %q, want rewritten host 203.0.113.7", got)
	}
}

// TestClientIPFor_UnknownConnectionFallsBack 连接对象缺失时回退原始对端地址；
// fallback 为 nil（无 socket 可取）时返回空串而非 "unknown"（保持既有空 IP 语义）。
func TestClientIPFor_UnknownConnectionFallsBack(t *testing.T) {
	g := newTestEngine(&config.Config{
		HttpPort: 8081, Belong: "default", ServerID: "gw", ServerType: "Gateway", Zone: "default",
		Transports: []config.Transport{{Port: 48080}},
		GRPC:       config.GRPCConfig{Port: 50051},
		Cluster:    config.ClusterConfig{NodeID: "node"},
	})

	if got := g.clientIPFor("no-such-conn", nil); got != "" {
		t.Fatalf("clientIPFor(missing, nil) = %q, want empty", got)
	}
}
