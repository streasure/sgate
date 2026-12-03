package dataplane

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/panjf2000/gnet/v2"
	protoGw "github.com/streasure/protocol/gateway"
	"github.com/streasure/sgate/internal/config"
	"github.com/streasure/sgate/internal/obs"
	"github.com/streasure/util/tlog"
	"github.com/streasure/util/uhash"
)

// PipelineResult 携带通过共享消息管道处理客户端消息的结果。
// 调用方（TCP或WebSocket处理器）使用此结构决定如何发送错误响应以及返回哪个gnet.Action。
type PipelineResult struct {
	Action   gnet.Action
	Error    error
	ProtoMsg *protoGw.StreamData
}

// MessagePipeline 实现TCP和WebSocket共享的消息处理逻辑。
// 消除了过载检查、认证、安全链、过滤器链和转发到逻辑层等步骤的代码重复。
type MessagePipeline struct {
	gw *Engine
}

// NewMessagePipeline 创建绑定到指定网关的消息管道。
func NewMessagePipeline(gw *Engine) *MessagePipeline {
	return &MessagePipeline{gw: gw}
}

// 管道拒绝路径的哨兵错误：热路径上避免 fmt.Errorf 的每消息分配。
var (
	errPipelineMissingCmd = errors.New("missing cmd")
	errPipelineNoConn     = errors.New("unknown connection")
	errPipelineUnbound    = errors.New("connection not bound (login pending)")
	errPipelineUnauthed   = errors.New("connection not authenticated")
	errPipelineRateLimit  = errors.New("connection rate limit exceeded")
)

// loginBindGrace 新连接的登录绑定宽限期：绑定在后台协程完成
// （loginKey 校验为同步 HTTP），窗口内到达的非 preAuth 消息只丢弃不断连。
// 为包级变量便于测试覆盖。
var loginBindGrace = 5 * time.Second

// clientErrorText 把 pipeline 内部错误转换为可回显给客户端的错误文案。
// 已知哨兵错误（客户端据此自行处理，见 docs/client-guide.md「unknown connection」等）
// 原样回显；其余（转发失败、完整性校验细节等内部错误串）一律 generic——
// 内部拓扑/存储错误文案不外泄给客户端。
func clientErrorText(err error) string {
	switch {
	case errors.Is(err, errPipelineMissingCmd),
		errors.Is(err, errPipelineNoConn),
		errors.Is(err, errPipelineUnbound),
		errors.Is(err, errPipelineUnauthed),
		errors.Is(err, errPipelineRateLimit):
		return err.Error()
	}
	return "internal error"
}

// routeKeyCache 命令号到路由键字符串的驻留缓存（熔断/限流/降级按键读取）。
// 有界：写满 routeKeyCacheMax 后新 cmd 不再驻留（绕过缓存直用 strconv）——
// 已认证连接可用随机 cmd 无限灌缓存造成内存放大，正常业务 cmd 数远小于上限。
var routeKeyCache sync.Map
var routeKeyCacheCount atomic.Int64

// routeKeyCacheMax 驻留缓存条数上限。
const routeKeyCacheMax = 1 << 16

// routeKeyFor 返回 cmd 的驻留路由键：首次 strconv 分配一次，之后零分配。
// 缓存写满后退化为每次 strconv 分配（正确性不变，仅多一次小分配）。
func routeKeyFor(cmd int32) string {
	if v, ok := routeKeyCache.Load(cmd); ok {
		return v.(string)
	}
	key := strconv.Itoa(int(cmd))
	if routeKeyCacheCount.Load() >= routeKeyCacheMax {
		return key
	}
	actual, loaded := routeKeyCache.LoadOrStore(cmd, key)
	if !loaded {
		routeKeyCacheCount.Add(1)
	}
	return actual.(string)
}

// Process 运行通用消息处理管道：
//  1. 过载检查
//  2. 连接/认证状态检查
//  3. 安全链（黑名单、限流、WAF、熔断器）
//  4. 消息完整性检查（可选）
//  5. 过滤器链
//  6. 转发到逻辑客户端
//  7. 指标记录
//
// 参数：
//   - conn：原始gnet.Conn连接（TCP或WebSocket底层连接）
//   - data：原始帧负载（用于WAF检测）
//   - message：解码后的 StreamData 消息。
//   - connectionID：连接标识符
//
// 返回PipelineResult。成功时，Result.ProtoMsg包含要转发的消息；
// 失败时，Result.Error非空，调用方应使用协议特定的方法发送错误响应。
func (p *MessagePipeline) Process(conn gnet.Conn, data []byte, message *protoGw.StreamData, connectionID string) PipelineResult {
	g := p.gw
	protection := g.GetProtection()

	// 安全不变量：入站帧 UserKey 恒为空（DecodeClientMessage 先 Reset，只回填
	// Cmd/SeqId/Data），禁止在鉴权前按帧内 UserKey 改绑身份——身份改绑只走
	// 可信侧：登录（finishLoginGate/finishWSLoginGate）与 logic 应答（logiclink）。

	// 延迟测量：与 tracer 解耦，tracing 关闭时也计量。
	// 裸 QPC 粒度 100ns（time.Now 被 runtime 粗化至 ~1.2µs，会把亚微秒延迟截成 0），
	// 但 QPC 是 syscall（~1µs）：500K msg/s × 2 次/条会烧掉 ~1 核。
	// 每 8 条采样 1 条：QPC 开销 ~1.4% 单核，62K 样本/s 对百分位统计足够
	// （环形缓冲 10K，统计窗口 ~0.16s）。
	sampled := atomic.AddInt64(&g.latencySeq, 1)&15 == 0
	var pipelineStart int64
	if sampled {
		pipelineStart = obs.MonoNowNs()
	}

	// 阶段1：过载检查。过载丢弃静默（与黑名单/安全限流/登录宽限一致）：
	// 此时逐条回错误帧会占用正被挤爆的事件循环与写带宽，等于放大负载；
	// 可见性由 messagesDroppedOverload / overloadProtector 计数提供。
	// 登录路径例外：LoginGate 必须回 503 ack（见 login.go）。
	if g.overloadProtector.IsOverloaded() {
		g.overloadProtector.RecordDrop(1)
		g.messagesDroppedOverload.Add(1)
		return PipelineResult{Action: gnet.None}
	}

	cmd := message.Cmd
	if cmd == 0 {
		return PipelineResult{
			Action: gnet.None,
			Error:  errPipelineMissingCmd,
		}
	}

	// 阶段2：连接/认证状态检查
	connObj := g.connectionManager.GetConnection(connectionID)
	if connObj == nil {
		g.messagesDroppedAuth.Add(1)
		return PipelineResult{Action: gnet.Close, Error: errPipelineNoConn}
	}
	// preAuth 命令（如 LoginGate）在 serverID 绑定完成前也放行，否则 preAuthCommands 配置永远无效。
	// 未绑定时 connObj 仍可用于 rate 控制与转发（LoginGate 处理器内部完成绑定）。
	unbound := connObj.GetServerID() == ""
	if unbound && !g.isPreAuthCommand(cmd) {
		g.messagesDroppedAuth.Add(1)
		// 登录宽限期内（绑定在后台协程完成，含 loginKey HTTP 校验）：
		// 抢跑的非 preAuth 消息只丢弃不断连，避免「不等 ack 先发心跳」的客户端被误杀。
		if time.Since(time.UnixMilli(connObj.CreatedAt)) < loginBindGrace {
			return PipelineResult{Action: gnet.None}
		}
		return PipelineResult{
			Action: gnet.Close,
			Error:  errPipelineUnbound,
		}
	}
	if !unbound && !connObj.IsAuthenticated() && !g.isPreAuthCommand(cmd) {
		g.messagesDroppedAuth.Add(1)
		// 同上：serverID 已绑定但 userUUID 尚未更新的短暂窗口按宽限期处理。
		if time.Since(time.UnixMilli(connObj.CreatedAt)) < loginBindGrace {
			return PipelineResult{Action: gnet.None}
		}
		return PipelineResult{
			Action: gnet.Close,
			Error:  errPipelineUnauthed,
		}
	}

	// 阶段2.5：连接级流控
	if !connObj.CheckAndIncrementMsgRate(protection.MaxMessagesPerConn) {
		g.messagesDroppedRateLimit.Add(1)
		return PipelineResult{
			Action: gnet.None,
			Error:  errPipelineRateLimit,
		}
	}

	// 优先使用缓存的LogicClient（无锁），未命中则回退到连接池查找。
	// 未绑定（preAuth 阶段，如 LoginGate）时 logicClient 为 nil，
	// 由阶段6返回 ErrNotConnected 前需允许处理器本地处理——
	// 实际上 LoginGate 由 handler 直接处理、不进入转发，此分支仅对绑定后消息生效。
	var logicClient LogicClientProvider
	boundServerID := connObj.GetServerID()
	if boundServerID != "" {
		logicClient = connObj.GetCachedLogicClient()
		if logicClient == nil || !logicClient.IsConnected() {
			logicClient = g.GetLogicClient(boundServerID)
			if logicClient == nil {
				g.messagesDroppedNoLogicNotConnected.Add(1)
				return PipelineResult{Action: gnet.None}
			}
			connObj.SetCachedLogicClient(logicClient)
		}
	}

	// 快速路径：当没有启用安全组件或全部为nil，且过滤器链为空时，
	// 跳过已认证连接的安全/过滤器链检查。
	// 注意：JWT 等过滤器挂在 filterChain 上，链非空时绝不可走快速路径，
	// 否则会绕过 JWT 校验（曾出现仅启用 jwtAuth 时整链被跳过）。
	securityDisabled := g.whitelistBlacklist == nil &&
		g.rateLimiter == nil &&
		g.waf == nil &&
		g.circuitBreakerMgr == nil &&
		!protection.VerifyInbound &&
		(g.filterChain == nil || g.filterChain.Len() == 0)

	var remoteIP string
	var routeKey string
	var span *obs.TraceSpan
	var protoMsg *protoGw.StreamData
	filterOK := true

	if securityDisabled && g.tracer == nil && g.degradation == nil {
		// 超级快速路径：无安全检查、无追踪
		remoteIP = ""
		protoMsg = protoGw.GetStreamData()
		protoMsg.SessionId = connectionID
		protoMsg.UserKey = connObj.GetUserUUID()
		// 复用池化消息的 Data 缓冲容量（PutStreamData 保留容量），热路径零分配。
		protoMsg.Data = append(protoMsg.Data[:0], message.Data...)
		protoMsg.SeqId = message.SeqId
		protoMsg.Cmd = cmd
	} else {
		// 完整路径，包含安全链处理
		routeKey = routeKeyFor(cmd)
		remoteIP = connObj.RemoteHost()

		// 阶段3：安全链（黑名单 -> 限流 -> WAF -> 熔断器）
		if g.whitelistBlacklist != nil {
			if g.whitelistBlacklist.IsInBlacklist(remoteIP) {
				g.messagesDroppedBlacklist.Add(1)
				return PipelineResult{Action: gnet.None}
			}
			if !g.whitelistBlacklist.WhitelistEmpty() && !g.whitelistBlacklist.IsInWhitelist(remoteIP) {
				g.messagesDroppedBlacklist.Add(1)
				return PipelineResult{Action: gnet.None}
			}
		}
		if g.rateLimiter != nil {
			// 全局硬顶先判（兜底 overload 未运行时的总量控制），再 per-IP/per-route。
			if !g.rateLimiter.AllowGlobal() {
				g.messagesDroppedRateLimit.Add(1)
				return PipelineResult{Action: gnet.None}
			}
			if !g.rateLimiter.Allow("ip", remoteIP) {
				g.messagesDroppedRateLimit.Add(1)
				return PipelineResult{Action: gnet.None}
			}
			if !g.rateLimiter.Allow("route", routeKey) {
				g.messagesDroppedRateLimit.Add(1)
				return PipelineResult{Action: gnet.None}
			}
		}
		if g.waf != nil {
			if !g.waf.Inspect(data) {
				g.messagesDroppedWAF.Add(1)
				// blockAction=log 仅记录（已由 WAF 内部告警）并放行；drop 才断连
				if g.waf.ShouldBlock() {
					return PipelineResult{Action: gnet.Close}
				}
				return PipelineResult{Action: gnet.None}
			}
		}
		if g.circuitBreakerMgr != nil {
			if breaker := g.getOrCreateBreaker(routeKey); breaker != nil && !breaker.Allow() {
				g.messagesDroppedCircuit.Add(1)
				return PipelineResult{Action: gnet.None}
			}
		}

		// 阶段4：消息完整性检查（可选）
		if protection.VerifyInbound {
			if err := g.messageIntegrity.ProcessMessage(connectionID, message); err != nil {
				g.messagesDroppedIntegrity.Add(1)
				return PipelineResult{
					Action: gnet.None,
					Error:  fmt.Errorf("message integrity check failed: %w", err),
				}
			}
		}

		// 创建追踪Span用于延迟跟踪
		if g.tracer != nil {
			traceID := obs.GenerateTraceID()
			span = g.tracer.StartSpan(traceID, "forward", "")
			g.tracer.AddAttribute(span, "cmd", routeKey)
			g.tracer.AddAttribute(span, "connectionID", connectionID)
		}

		// 阶段5：过滤器链（JWT、金丝雀、镜像、OpenTelemetry、降级）
		// 复用阶段2的 connObj 与阶段3的 routeKey，避免重复查找/重复计算。
		protoMsg, filterOK = g.applyForwardFilters(conn, connObj, routeKey, message.Data, connectionID, cmd, message.SeqId)
		if !filterOK {
			if span != nil && g.tracer != nil {
				g.tracer.EndSpan(span)
			}
			return PipelineResult{Action: gnet.None}
		}
		if protoMsg == nil {
			protoMsg = protoGw.GetStreamData()
			protoMsg.SessionId = connectionID
			protoMsg.UserKey = connObj.GetUserUUID()
			protoMsg.ClientIp = remoteIP
			protoMsg.Data = append(protoMsg.Data[:0], message.Data...)
			protoMsg.SeqId = message.SeqId
			if cmd > 0 {
				protoMsg.Cmd = cmd
			}
		} else {
			if protoMsg.UserKey == "" {
				protoMsg.UserKey = connObj.GetUserUUID()
			}
			if protoMsg.ClientIp == "" {
				protoMsg.ClientIp = remoteIP
			}
			if cmd > 0 && protoMsg.Cmd == 0 {
				protoMsg.Cmd = cmd
			}
			if protoMsg.SeqId == 0 && message.SeqId != 0 {
				protoMsg.SeqId = message.SeqId
			}
		}
	}

	// 阶段5.5：切断 Data 别名。过滤器链可能让 protoMsg.Data 直接引用
	// message.Data（入站解码池化缓冲）：入站消息在处理结束后归还解码池，
	// 转发消息要到 gRPC 序列化后才归还，二者生命周期不同，必须复制。
	if len(protoMsg.Data) > 0 && len(message.Data) > 0 &&
		&protoMsg.Data[0] == &message.Data[0] {
		aliased := make([]byte, len(protoMsg.Data))
		copy(aliased, protoMsg.Data)
		protoMsg.Data = aliased
	}

	// 阶段6：转发到LogicClient（使用阶段2缓存的客户端）
	var sendErr error
	if logicClient == nil {
		sendErr = ErrNotConnected
	} else {
		sendErr = logicClient.SendMessage(protoMsg)
	}

	// 阶段7：指标记录
	if sendErr != nil {
		g.messagesFailed.Add(1)
		tlog.Warn(g.ctx, "client message forward failed sessionID=%s serverID=%s cmd=%d error=%v", connectionID, connObj.GetServerID(), cmd, sendErr)
		// 转发失败 ≠ 队列满：droppedFull 语义限定 overload 队列满（阶段1），
		// 此处失败由 messagesFailed / stats.failed 单独暴露，不再污染 droppedTotal。
		if g.circuitBreakerMgr != nil {
			if breaker := g.getOrCreateBreaker(routeKey); breaker != nil {
				breaker.RecordFailure()
			}
		}
		if g.degradation != nil {
			g.degradation.RecordResult(routeKey, true)
		}
	} else {
		g.messagesForwarded.Add(1)
		g.messagesProcessed.Add(1)
		if g.circuitBreakerMgr != nil {
			if breaker := g.getOrCreateBreaker(routeKey); breaker != nil {
				breaker.RecordSuccess()
			}
		}
		if g.degradation != nil {
			g.degradation.RecordResult(routeKey, false)
		}
	}

	if span != nil && g.tracer != nil {
		g.tracer.EndSpan(span)
	}

	// 记录管道延迟（不依赖 span/tracer），见 pipelineStart 采样注释。
	if sampled && g.latencyTracker != nil {
		g.latencyTracker.Record(time.Duration(obs.MonoNowNs() - pipelineStart))
	}

	// WebSocket 特定：响应字段注入（SeqId 回填；入站帧 UserKey 恒为空，不回填）
	if protoMsg != nil {
		if protoMsg.SeqId == 0 && message.SeqId != 0 {
			protoMsg.SeqId = message.SeqId
		}
	}

	if sendErr != nil {
		return PipelineResult{
			Action:   gnet.None,
			Error:    fmt.Errorf("forward to logic failed: %w", sendErr),
			ProtoMsg: protoMsg,
		}
	}

	return PipelineResult{Action: gnet.None, ProtoMsg: protoMsg}
}

// ===== 异步 worker pool（合并自 pipeline_worker.go）=====

// pipelineTaskData 是协议无关的 pipeline 任务数据（TCP/WebSocket 统一）。
type pipelineTaskData struct {
	conn         gnet.Conn
	data         []byte
	message      *protoGw.StreamData
	connectionID string
	// WebSocket 特定字段（TCP 时为 nil）
	wsConn *WebSocketConnection
	// UDP 特定字段（阶段 2 由 handleUDPDatagram 填充）
	isUDP         bool
	udpRemoteAddr net.Addr // 回程目标（关联的公网地址，sendUDPFrame 用）
}

// 池化：pipeline 任务结构与入站帧缓冲（热路径每消息一任务/一帧拷贝）。
var (
	pipelineTaskPool = sync.Pool{New: func() any { return &pipelineTaskData{} }}
	msgBufPool       = sync.Pool{New: func() any { b := make([]byte, 0, 512); return &b }}
)

// getMsgBuf 返回长度为 n 的入站帧缓冲；池中对象容量不足时退化为新分配。
func getMsgBuf(n int) []byte {
	if v := msgBufPool.Get(); v != nil {
		b := *(v.(*[]byte))
		if cap(b) >= n {
			return b[:n]
		}
	}
	return make([]byte, n)
}

// putMsgBuf 归还入站帧缓冲；超大缓冲（>1MB）不入池，交还 GC 一次性回收。
func putMsgBuf(b []byte) {
	if cap(b) == 0 || cap(b) > 1<<20 {
		return
	}
	v := b[:0]
	msgBufPool.Put(&v)
}

// pipelineWorker 是单个 worker goroutine，处理一个分片内的所有连接。
type pipelineWorker struct {
	taskCh chan *pipelineTaskData
}

// PipelineWorkerPool 是分片的异步 pipeline 工作池。
// 按 connectionID 哈希分片，保证同一连接的消息严格有序。
type PipelineWorkerPool struct {
	workers   []pipelineWorker
	shards    int
	gw        *Engine
	submitted atomic.Int64
	dropped   atomic.Int64
	wg        sync.WaitGroup
}

// NewPipelineWorkerPool 创建并启动异步 pipeline 工作池。
// shardCount 应为 2 的幂以优化哈希取模。
// cfg.WorkerQueueSize 为全池总任务数，启动时按分片数均分（每分片至少 1，
// 防止 queueSize < shards 时退化为无缓冲通道导致 Submit 全量丢弃）。
func NewPipelineWorkerPool(gw *Engine, cfg config.PipelineConfig) *PipelineWorkerPool {
	shards := cfg.WorkerShards
	if shards <= 0 {
		shards = runtime.GOMAXPROCS(0) * 4
	}
	queueSize := cfg.WorkerQueueSize
	if queueSize <= 0 {
		queueSize = config.DefaultPipelineWorkerQueueSize
	}

	p := &PipelineWorkerPool{
		workers: make([]pipelineWorker, shards),
		shards:  shards,
		gw:      gw,
	}

	perShard := max(queueSize/shards, 1)
	for i := range shards {
		p.workers[i].taskCh = make(chan *pipelineTaskData, perShard)
		p.wg.Go(func() { p.runWorker(i) })
	}

	tlog.Info(p.logContext(), "pipeline worker pool started shards=%d queueSize=%d perShard=%d", shards, queueSize, perShard)
	return p
}

// logContext 返回日志用 context：优先网关生命周期 ctx；
// gw 缺失（测试直建 pool）或 ctx 未初始化时回退 Background。
func (p *PipelineWorkerPool) logContext() context.Context {
	if p.gw != nil && p.gw.ctx != nil {
		return p.gw.ctx
	}
	return context.Background()
}

// runWorker 是单个 worker goroutine 的主循环。
func (p *PipelineWorkerPool) runWorker(shard int) {
	for task := range p.workers[shard].taskCh {
		p.processMessage(task)
	}
}

// processMessage 在 worker goroutine 中执行协议无关的 pipeline 处理（TCP/WebSocket 统一）。
func (p *PipelineWorkerPool) processMessage(task *pipelineTaskData) {
	defer func() {
		protoGw.PutClientMessage(task.message)
		putMsgBuf(task.data)
		pipelineTaskPool.Put(task)
	}()

	// 统一处理路径（ProcessForWS 已合并到 Process；入站 UserKey 恒为空，无映射更新）
	result := p.gw.pipeline.Process(task.conn, task.data, task.message, task.connectionID)

	if result.Error != nil {
		if result.ProtoMsg != nil {
			protoGw.PutStreamData(result.ProtoMsg)
		}
		// UDP 特殊路径：直接发送响应（无 connectionID 查找）
		if task.isUDP {
			_ = sendUDPFrame(task.conn, task.udpRemoteAddr, protoGw.NewErrorFrame("error", clientErrorText(result.Error), "", ""))
		} else {
			_ = p.gw.sendFrameAsync(task.connectionID, protoGw.NewErrorFrame("error", clientErrorText(result.Error), "", ""))
		}
	}
	applyAsyncResult(task.conn, task.wsConn, task.isUDP, task.udpRemoteAddr, result)
}

// applyAsyncResult 在 worker 中执行 pipeline 返回的 Action（如 Close）。
// gnet.Conn.Close 是并发安全的；不得在 worker 中使用非 Async 的 Write。
func applyAsyncResult(conn gnet.Conn, wsConn *WebSocketConnection, isUDP bool, udpRemoteAddr net.Addr, result PipelineResult) {
	if result.Action != gnet.Close {
		return
	}
	if wsConn != nil {
		wsConn.State.Store(int32(WSStateClosing))
	}
	// UDP 无连接，无需关闭
	if !isUDP {
		_ = conn.Close()
	}
}

// writeFrameAsync 从 worker goroutine 安全写 TCP 帧（gnet 要求跨协程用 AsyncWrite）。
// 必须与 writeFrame 一致：先写 4 字节大端长度前缀，否则客户端按前缀读长度会得到垃圾值。
func writeFrameAsync(conn gnet.Conn, data []byte) {
	if conn == nil {
		return
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(data)))
	buf := make([]byte, 4+len(data))
	copy(buf, header[:])
	copy(buf[4:], data)
	_ = conn.AsyncWrite(buf, AsyncWriteCallback)
}

// Submit 将 pipeline 任务提交到对应分片的 worker（TCP/WebSocket 统一）。
// 提交失败（队列满）时返回 false，调用方负责归还任务与其缓冲。
func (p *PipelineWorkerPool) Submit(task *pipelineTaskData) bool {
	p.submitted.Add(1)
	shard := p.getShard(task.connectionID)
	select {
	case p.workers[shard].taskCh <- task:
		return true
	default:
		p.dropped.Add(1)
		if p.gw != nil {
			p.gw.messagesDroppedFull.Add(1)
		}
		tlog.Warn(p.logContext(), "pipeline worker queue full, task dropped shard=%d connectionID=%s", shard, task.connectionID)
		return false
	}
}

// getShard 根据 connectionID 计算分片索引。
func (p *PipelineWorkerPool) getShard(connectionID string) uint32 {
	return uhash.FNV1a32(connectionID) % uint32(p.shards)
}

// Stats 返回工作池统计信息。
func (p *PipelineWorkerPool) Stats() (submitted, dropped int64, queueDepth int64) {
	submitted = p.submitted.Load()
	dropped = p.dropped.Load()
	var depth int64
	for i := range p.workers {
		depth += int64(len(p.workers[i].taskCh))
	}
	return submitted, dropped, depth
}

// Stop 停止工作池，等待所有 worker 退出。
func (p *PipelineWorkerPool) Stop() {
	for i := range p.workers {
		close(p.workers[i].taskCh)
	}
	p.wg.Wait()
}
