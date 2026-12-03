package dataplane

import (
	"errors"
	"fmt"
	"testing"
)

// TestClientErrorText 内部错误串（转发失败/完整性校验细节）不回显客户端；
// 已知哨兵错误（client-guide.md 文档化的 unknown connection 等）原样回显。
func TestClientErrorText(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{errPipelineNoConn, "unknown connection"},
		{errPipelineUnbound, "connection not bound (login pending)"},
		{errPipelineRateLimit, "connection rate limit exceeded"},
	}
	for _, tc := range cases {
		if got := clientErrorText(tc.err); got != tc.want {
			t.Errorf("clientErrorText(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}

	// 非哨兵错误（内部包装的存储/转发错误串）一律 generic
	internal := fmt.Errorf("forward to logic failed: %w", errors.New("connection refused by 10.0.0.5:50051"))
	if got := clientErrorText(internal); got != "internal error" {
		t.Errorf("clientErrorText(internal) = %q, want %q", got, "internal error")
	}
}
