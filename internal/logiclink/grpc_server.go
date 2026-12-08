package logiclink

import (
	"context"
	"crypto/subtle"
	"fmt"
	"time"

	protoGw "github.com/streasure/protocol/gateway"
	"github.com/streasure/util/tlog"
	"github.com/streasure/util/ugrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// GRPCServer gRPC 服务端，处理逻辑服的流式推送和 Kick RPC
type GRPCServer struct {
	protoGw.UnimplementedGatewayStreamServer
	protoGw.UnimplementedKickServiceServer
	gateway   GatewayInterface
	pool      *LogicClientPool // flip 模式：logic 主动拨入时的附着池
	kickToken string           // KickService 鉴权 token（空=拒绝全部 Kick RPC）
}

// NewGRPCServer 创建 gRPC 服务端实例
func NewGRPCServer(gateway GatewayInterface, pool *LogicClientPool, kickToken string) *GRPCServer {
	return &GRPCServer{
		gateway:   gateway,
		pool:      pool,
		kickToken: kickToken,
	}
}

// OnData 处理来自逻辑服的流式数据。
// logic 主动拨入（flip 模式）必须携带握手元数据；缺失即拒绝（旧版
// sgate 主动拨入的命令流已移除，唯一 dialer 恒附 metadata）。
func (s *GRPCServer) OnData(stream protoGw.GatewayStream_OnDataServer) error {
	meta, ok := protoGw.LogicStreamMetadataFromContext(stream.Context())
	if !ok {
		return status.Error(codes.InvalidArgument, "logic stream metadata required")
	}
	return s.handleLogicStream(meta, stream)
}

// handleLogicStream flip 模式接收循环：附着分片后由本 handler 驱动
// 消息路由，流结束即返回，由 gRPC 框架回收；返回前统一解绑分片。
func (s *GRPCServer) handleLogicStream(meta protoGw.LogicStreamMeta, stream protoGw.GatewayStream_OnDataServer) error {
	ctx := stream.Context()
	if s.pool == nil {
		return fmt.Errorf("logic stream rejected: pool not initialized")
	}
	client, shard, err := s.pool.Attach(meta, stream)
	if err != nil {
		tlog.Warn(ctx, "logic stream attach failed serviceID=%s shard=%d/%d error=%v",
			meta.LogicID, meta.ShardIdx, meta.ShardCount, err)
		return err
	}
	defer client.detachShard(shard, stream)

	tlog.Info(ctx, "logic stream attached serviceID=%s zone=%s shard=%d/%d",
		meta.LogicID, meta.Zone, meta.ShardIdx, meta.ShardCount)

	shard.receiveMessages(client, meta.ShardIdx)
	return nil
}

// KickAccounts 按登录账号批量踢本地连接（loginserver 单向 Kick 模型）
func (s *GRPCServer) KickAccounts(ctx context.Context, req *protoGw.KickAccountsRequest) (*protoGw.KickAccountsResponse, error) {
	if !kickTokenOK(ctx, s.kickToken) {
		return nil, errKickUnauthenticated
	}
	n := s.gateway.KickByAccounts(req.GetAccountIds(), req.GetReason())
	return &protoGw.KickAccountsResponse{KickedCount: int32(n)}, nil
}

// KickIP 按对端 IP 踢本地全部连接（反代场景的源 IP 由 loginserver 解析后下发）
func (s *GRPCServer) KickIP(ctx context.Context, req *protoGw.KickIPRequest) (*protoGw.KickIPResponse, error) {
	if !kickTokenOK(ctx, s.kickToken) {
		return nil, errKickUnauthenticated
	}
	n := s.gateway.KickByIP(req.GetIp(), req.GetReason())
	return &protoGw.KickIPResponse{KickedCount: int32(n)}, nil
}

// KickService 鉴权：x-internal-token metadata 常量时间比较；
// 未配置 token 时拒绝全部 Kick RPC（默认关闭）。
var errKickUnauthenticated = status.Error(codes.Unauthenticated, "token required")

func kickTokenOK(ctx context.Context, expected string) bool {
	if expected == "" {
		return false
	}
	md, _ := metadata.FromIncomingContext(ctx)
	got := md.Get("x-internal-token")
	return len(got) > 0 && subtle.ConstantTimeCompare([]byte(got[0]), []byte(expected)) == 1
}

// StartGRPCServer 启动 gRPC 服务器，监听指定端口。
// keepalive：logic 作为拨出侧以 30s 间隔发送 keepalive ping，
// 服务端 EnforcementPolicy 必须放宽到 10s 以内，否则会被 GOAWAY 断开；
// ServerParameters 让本侧也能主动探测拨出方失联。
func StartGRPCServer(gw GatewayInterface, pool *LogicClientPool, port string, maxMsgSize int, windowSize int, kickToken string) (*ugrpc.Server, error) {
	if maxMsgSize <= 0 {
		maxMsgSize = 4 * 1024 * 1024
	}
	if windowSize <= 0 {
		windowSize = 524288
	}
	tlog.Info(context.Background(), "creating gRPC server")
	server := ugrpc.NewServer(
		ugrpc.WithAddr(port),
		ugrpc.WithMaxRecvMsgSize(maxMsgSize),
		ugrpc.WithMaxSendMsgSize(maxMsgSize),
		ugrpc.WithWindowSize(windowSize),
		ugrpc.WithGracefulStopTimeout(5*time.Second),
		ugrpc.WithGrpcOptions(
			grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
				MinTime:             10 * time.Second,
				PermitWithoutStream: true,
			}),
			grpc.KeepaliveParams(keepalive.ServerParameters{
				Time:    30 * time.Second,
				Timeout: 10 * time.Second,
			}),
		),
	)
	tlog.Info(context.Background(), "registering gRPC services")
	grpcService := NewGRPCServer(gw, pool, kickToken)
	protoGw.RegisterGatewayStreamServer(server, grpcService)
	protoGw.RegisterKickServiceServer(server, grpcService)

	if err := server.Start(); err != nil {
		tlog.Error(context.Background(), "gRPC server failed to start error=%v port=%s", err, port)
		return nil, err
	}

	return server, nil
}
