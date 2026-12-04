package dataplane

import (
	"context"
	"errors"
	"sort"
	"testing"

	protoLogin "github.com/streasure/protocol/loginserver"
	"google.golang.org/grpc"
)

// batchRecordClient 记录每次批量校验的批次大小，全部返回 valid。
type batchRecordClient struct {
	protoLogin.LoginServiceClient
	sizes []int
}

func (c *batchRecordClient) BatchValidateLoginTokens(
	_ context.Context,
	in *protoLogin.BatchValidateLoginTokensReq,
	_ ...grpc.CallOption,
) (*protoLogin.BatchValidateLoginTokensAck, error) {
	c.sizes = append(c.sizes, len(in.Items))
	valids := make([]bool, len(in.Items))
	for i := range valids {
		valids[i] = true
	}
	return &protoLogin.BatchValidateLoginTokensAck{Valid: valids}, nil
}

// TestRunBatchValidateSweepMultiBatch 攒满 batchSize 即 flush：5 会话 / 批 2
// → 三批 [2,2,1]（尾批不足 size 也校验），全 valid 不踢人。
func TestRunBatchValidateSweepMultiBatch(t *testing.T) {
	cfg := minimalConfig()
	cfg.LoginValidation.BatchSize = 2
	gw := newTestEngine(cfg)
	defer gw.Close()

	mock := &batchRecordClient{}
	gw.loginServerClient = mock

	var ids []string
	var mcks []*kickMockConn
	for i := 0; i < 5; i++ {
		mc := &kickMockConn{}
		id := gw.connectionManager.AddConnection(mc, "", false)
		gw.connectionManager.SetConnectionServerID(id, "s1")
		gw.connectionManager.SetConnectionAccountID(id, "acct-batch")
		gw.connectionManager.SetConnectionLoginKey(id, "tok-batch")
		ids = append(ids, id)
		mcks = append(mcks, mc)
	}
	defer func() { // 否则 gw.Close() drain 等待
		for _, id := range ids {
			gw.connectionManager.RemoveConnection(id)
		}
	}()

	gw.runBatchValidateSweep()

	if len(mock.sizes) != 3 {
		t.Fatalf("batch count=%d want 3 (sizes %v)", len(mock.sizes), mock.sizes)
	}
	sizes := append([]int(nil), mock.sizes...)
	sort.Ints(sizes)
	if sizes[0] != 1 || sizes[1] != 2 || sizes[2] != 2 {
		t.Fatalf("batch sizes=%v, want [1 2 2]", sizes)
	}
	for i, mc := range mcks {
		if mc.isClosed() {
			t.Fatalf("conn %d kicked despite valid ack", i)
		}
	}
}

// shortAckClient 返回长度不足的 ack（模拟 loginserver 返回畸形响应）。
type shortAckClient struct {
	protoLogin.LoginServiceClient
}

func (c *shortAckClient) BatchValidateLoginTokens(
	context.Context, *protoLogin.BatchValidateLoginTokensReq, ...grpc.CallOption,
) (*protoLogin.BatchValidateLoginTokensAck, error) {
	return &protoLogin.BatchValidateLoginTokensAck{Valid: []bool{true}}, nil
}

// errBatchClient 模拟批量校验 RPC 失败。
type errBatchClient struct {
	protoLogin.LoginServiceClient
}

func (c *errBatchClient) BatchValidateLoginTokens(
	context.Context, *protoLogin.BatchValidateLoginTokensReq, ...grpc.CallOption,
) (*protoLogin.BatchValidateLoginTokensAck, error) {
	return nil, errors.New("grpc unavailable")
}

// TestValidateBatchFailClosed ack 长度不匹配 / RPC 失败一律 fail-closed：
// checked=0、rpcFailed=len(batch)、连接不被踢（下轮再确认，不误踢）。
func TestValidateBatchFailClosed(t *testing.T) {
	cases := []struct {
		name   string
		client protoLogin.LoginServiceClient
	}{
		{"ack 长度不匹配", &shortAckClient{}},
		{"RPC 失败", &errBatchClient{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gw := newTestEngine(minimalConfig())
			defer gw.Close()

			var mcks []*kickMockConn
			items := make([]batchSweepItem, 2)
			for i := range items {
				mc := &kickMockConn{}
				id := gw.connectionManager.AddConnection(mc, "", false)
				defer gw.connectionManager.RemoveConnection(id)
				gw.connectionManager.SetConnectionServerID(id, "s1")
				gw.connectionManager.SetConnectionAccountID(id, "acct")
				gw.connectionManager.SetConnectionLoginKey(id, "tok")
				items[i] = batchSweepItem{
					accountID: "acct",
					loginKey:  "tok",
					conn:      gw.connectionManager.GetConnection(id),
				}
				mcks = append(mcks, mc)
			}

			checked, kicked, rpcFailed := gw.validateBatch(tc.client, items)
			if checked != 0 || kicked != 0 || rpcFailed != 2 {
				t.Fatalf("checked=%d kicked=%d rpcFailed=%d, want 0/0/2", checked, kicked, rpcFailed)
			}
			for i, mc := range mcks {
				if mc.isClosed() {
					t.Fatalf("conn %d must not be kicked on fail-closed", i)
				}
			}
		})
	}
}
