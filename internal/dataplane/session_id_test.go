package dataplane

import (
	"strings"
	"testing"
)

// withGatewayID 在 fn 执行期间设置网关身份，结束后恢复原值（包级 atomic.Value）。
func withGatewayID(t *testing.T, id string) {
	t.Helper()
	prev := currentSessionGatewayID()
	SetSessionGatewayID(id)
	t.Cleanup(func() { SetSessionGatewayID(prev) })
}

// TestGenerateConnectionID_EmbedsGatewayIdentity 验证 ID 段嵌入网关身份，
// 且不同 serverID 生成的 ID 必不相同（跨网关重号修复，roadmap P3-1）。
func TestGenerateConnectionID_EmbedsGatewayIdentity(t *testing.T) {
	withGatewayID(t, "gateway-a")
	a := GenerateConnectionID()

	withGatewayID(t, "gateway-b")
	b := GenerateConnectionID()

	if !strings.HasPrefix(a, "conn_gateway-a_") {
		t.Fatalf("a=%q want prefix conn_gateway-a_", a)
	}
	if !strings.HasPrefix(b, "conn_gateway-b_") {
		t.Fatalf("b=%q want prefix conn_gateway-b_", b)
	}
	if a == b {
		t.Fatalf("IDs from different gateways collided: %q", a)
	}
}

// TestGenerateConnectionID_UniqueInProcess 验证进程内序号段不重号。
func TestGenerateConnectionID_UniqueInProcess(t *testing.T) {
	withGatewayID(t, "gw-1")
	const n = 1000
	seen := make(map[string]struct{}, n)
	for range n {
		id := GenerateConnectionID()
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate ID %q", id)
		}
		seen[id] = struct{}{}
	}
}

// TestGenerateConnectionID_NoGatewayFallback 验证未设置网关身份时退化为
// conn_{ts}_{counter} 旧格式（测试/工具进程零破坏兼容，决策点 4）。
func TestGenerateConnectionID_NoGatewayFallback(t *testing.T) {
	withGatewayID(t, "")
	id := GenerateConnectionID()
	if !strings.HasPrefix(id, "conn_") {
		t.Fatalf("id=%q want conn_ prefix", id)
	}
	// 退化格式 = conn_{ts}_{counter}：去掉前缀后恰好一个下划线分隔两段
	if got := strings.TrimPrefix(id, "conn_"); strings.Count(got, "_") != 1 {
		t.Fatalf("legacy id %q want exactly one underscore (ts_counter)", id)
	}
}
