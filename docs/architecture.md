# sgate 架构设计

本文档描述 sgate 网关的包结构、分层设计、生命周期管理和核心数据流。

---

## 1. 分层架构

```text
┌─────────────────────────────────────────────────────────┐
│                    cmd/gateway/main.go                   │
│         唯一组装点：Container + FilterChain + Version     │
└────────────────────────┬────────────────────────────────┘
                         │
┌────────────────────────▼────────────────────────────────┐
│              internal/control (控制面壳)                  │
│  Controller 嵌入 Engine · transport/gRPC/TLS 装配        │
│  StartServices · closeBody 关闭相位编排                   │
└──────┬───────────────────────────────┬──────────────────┘
       │ 嵌入/装配                      │ 持具体类型并注入消费方接口
┌──────▼───────────────┐   ┌───────────▼──────────────────┐
│ internal/dataplane   │   │ internal/transport            │
│ (数据面 Engine)       │◄──│ (传输面)                       │
│ 登录/管道/安全链/统计   │RT │ gnet 事件 · 帧编解码 · 状态机   │
│ ConnectionManager    │   │ 关闭握手 · PROXY protocol      │
└──────▲───────────────┘   └──────────────────────────────┘
       │ 消费方接口（LogicClientProvider/LogicLinkPool）
┌──────┴───────────────┐
│ internal/logiclink   │
│ (逻辑链路面)           │
│ LogicClient · Pool · │
│ Stream · GRPCServer  │
└──────────────────────┘
```

**依赖方向（严格单向，包边界 = 平面边界）：**

```text
transport ──→ dataplane ◄── logiclink
                  ▲
                  │ 嵌入 + 持具体类型
              control（壳）
                  ▲
              cmd/gateway（组合根）

公共依赖：各平面 → protocol 仓 gateway（帧编解码、命令码，wire 唯一权威）
          各平面 → config / component / obs / policy / security / ...
```

禁止：`dataplane` 引用 `transport` 或 `logiclink`（只持消费方接口视图）；`transport` 直接触碰业务；任何平面反向引用 `control`。

消费方定义接口：`transport.Runtime`（transport 定义、dataplane.Engine 实现）、`dataplane.LogicClientProvider`/`LogicLinkPool`（dataplane 定义、logiclink 实现）、`logiclink.GatewayInterface`（logiclink 定义、control 实现）。

---

## 2. 核心包职责

### 2.1 internal/control（控制面生命周期壳）

`Controller` 嵌入 `*dataplane.Engine`，自身只负责组合装配：

| 职责 | 文件 | 关键类型/方法 |
| --- | --- | --- |
| 生命周期 | controller.go | `New(cfg, configPath, res)`、`Init/Start/Destroy`、`StartServices` |
| 关闭编排 | controller.go | `closeBody`：BeginClose→ctxCancel→MarkForwardClosed→StopEngines→排空→逻辑链路→安全组件→gRPC→数据面→统计 |
| transport 装配 | controller.go | `transport.NewServer(ctx, gw)` 注入本实例为 `Runtime`；`RequestClose` 关闭握手 |
| 逻辑链路注入 | controller.go | Start 期 `SetLogicLink/SetLogicPool` 把 `*logiclink.LogicClient(Pool)` 注入 Engine 的消费方接口视图 |
| 版本 | version.go | `Version`、`BuildInfo`（ldflags `-X .../internal/control.BuildVersion`） |

**编译期断言**：`var _ transport.Runtime = (*Controller)(nil)`、`var _ logiclink.GatewayInterface = (*Controller)(nil)`（实现漂移即编译失败）。

### 2.2 internal/dataplane（数据面）

`Engine` 承载全部业务状态，可独立构造（测试/嵌入场景，收尾走 `Close`）：

| 职责 | 文件 | 关键类型/方法 |
| --- | --- | --- |
| 基座 | engine.go | `NewEngine(ctx, cfg, configPath, res, version)`、`StartBusiness`、关闭相位（BeginClose/DrainConnections/Shutdown*）、`SetShutdownHook/SetLogicLink/SetLogicPool` |
| 帧分派 | handlers.go | `HandleTCPFrame/HandleWSFrame`、`isLogicConnected`、`GetLogicClient` |
| 登录 | login.go | `handleLoginGate`、`InitLoginService`（loginserver 发现+服务客户端，网关自持）、session 绑定 |
| 登出/管理端 | admin.go | `handleLogoutGate`（JWT Revoke+通知逻辑服+`SendThenClose` 可靠投递 ack 后断连）、`POST /admin/ratelimit`（Bearer，`admin.token` 空=关闭） |
| 维护模式 | maintenance.go | `handleAdminMaintenance`：按 serverId/zone 置维护，阻断新登录并踢出在线玩家（路由在 admin.go 注册） |
| 踢人执行器 | kick.go | `kickConn`/`pushKickNotify`：loginserver 单向下发 KickAccounts/KickIP 的本地执行端（sgate 无封禁存储）；KickAccounts 按账号索引踢**全部**在线连接（同账号多逻辑服连接不漏踢） |
| 登录周期校验 | batch_validate.go | BatchValidate 周期安全网（`loginValidation.batchInterval`，P2） |
| WebSocket | websocket.go / wsconn.go / ws_frame.go | WS 会话对象、帧编码（握手在 transport 平面） |
| 消息管道 | pipeline.go | 认证→安全→过滤→转发 |
| 过滤器 | filter.go | FilterContext 池、`g.filterChain.RunByPhase` 分阶段执行（链由 `res.FC` 注入） |
| 监控 | monitor.go | `/stats`、配置热更新 |
| 过载保护 | overload.go | `OverloadProtector`、CPU 阈值、`dropOnOverload` 拦截 |
| 完整性 | integrity.go | `MessageIntegrity`（时间戳、按 connectionID 分 16 片去重，防全局锁串行化热路径） |
| 连接管理 | connection.go / manager.go / sharded_map.go / coalescer.go | Connection、ConnectionManager、分片 Map、写合并器、session ID 生成 |
| 传输回调 | transport_runtime.go | `transport.Runtime` 实现（准入/注册/帧回调/关闭钩子） |
| 消费方接口 | iface.go | `LogicClientProvider`、`LogicLink`、`LogicLinkPool`、`UDPDownlink` |
| UDP 关联 | udp_*.go | assoc/uplink/send/reject/handlers |

### 2.3 internal/transport（传输面）

| 类型/职责 | 文件 | 说明 |
| --- | --- | --- |
| `Server` | server.go | gnet EventHandler、engine 容器、端口→传输类型表、关闭握手（`RequestClose`/CAS 防互锁） |
| `Runtime` | runtime.go | 传输面定义、数据面实现的消费方接口（准入/注册/帧分派/关闭） |
| TCP 切帧 | tcp.go | 4 字节长度前缀 |
| WS 握手/帧 | websocket.go / ws_handler.go | 握手升级、半包累积 16KB 上限、close/ping/pong 状态机、masked 帧校验 |
| 连接上下文 | conn_context.go | 协议身份解析 |
| PROXY protocol | proxy_protocol.go | 反代源地址还原 |

### 2.4 internal/logiclink（逻辑链路面）

| 类型 | 文件 | 职责 |
| --- | --- | --- |
| `LogicClient` | client.go | 单逻辑服连接：流分片、发送、断线缓存 |
| `LogicClientPool` | pool.go | 多逻辑服管理：接入、负载均衡、地址缓存、`ZoneOf` |
| `Stream` / `StreamShard` | stream.go | gRPC 流分片：按 session 分片降低锁竞争，StreamBatch 合帧 |
| `LogicConnectionState` 等 | state.go | 连接状态机、`Err*` 错误定义 |
| `GRPCServer` | grpc_server.go | 逻辑服 flip 流入口、Gateway/Kick unary RPC |
| `GatewayInterface` | iface.go | logiclink 对网关的能力依赖（消费方定义接口） |

**连接模型选型**（发现侧接入统一走 util 的 `ugrpc.Source` 插件契约，胶水在 `util/udiscovery`）：

| 场景 | 选择 | 说明 |
| --- | --- | --- |
| 逻辑服连接（分片、按 serverID 路由、会话粘性） | `LogicClientPool`（logiclink 自有） | flip 模式：logic 主动拨入，地址来自握手元数据，非 etcd 拨号 |
| 无状态服务、单连接多实例负载均衡（如 loginserver 校验） | `ugrpc.ServiceClient`（`udiscovery.DialEtcdService`） | resolver 热切换地址，round_robin；`dataplane/login.go InitLoginService` 即此形态 |
| etcd 拨号、每实例一条连接、按 instanceID 路由 | `ugrpc.Pool.Attach(source)` | 同一 `Source()` 可多路消费（sgate 现未使用，供扩展） |

### 2.5 帧编解码（internal/routes 已消亡，下沉 protocol 仓）

- protocol 仓 `gateway/frame.go`：`ExtractMessageFrame`、`IsUDPCmd` 号段判定、`DecodeClientMessage`/`PutClientMessage`、`MarshalClientMessage`/`MarshalClientError`、`NewErrorResponse`/`NewErrorFrame`（命令码常量在 protocol 仓 `gateway/cmds.go`）；下行 `StreamData` 对象池在 `gateway/streampool.go`

帧编解码被 transport、dataplane、logiclink 各平面共同依赖，统一收在 wire 契约唯一权威的 protocol 仓，业务仓不再自持帧格式实现。

### 2.6 其他支撑包

| 包 | 职责 |
| --- | --- |
| `component` | 组件容器、扁平生命周期、资源容器（`resources.go` 的 `*Resources`，组合根注入） |
| `config` | 配置结构、默认值、`Load` 解析校验（无包级全局态，由调用方持有） |
| `policy` | 过滤器链 FilterChain、SPI 工厂注册（`RegisterFilter`） |
| `admin` | 管理端 HTTP 面：Bearer 鉴权、`/admin/*` 端点注册（业务经 `admin.Backend` 回调） |
| `security` | 限流、熔断、WAF、JWT、黑白名单 |
| `traffic` | 灰度、镜像、降级、WASM |
| `cluster` | etcd 自注册（registerSelf）、配置中心、告警 webhook |
| `obs` | 追踪、pprof、健康检查、延迟分位数 |

### 2.7 logic SDK（独立仓 github.com/streasure/logic，网关不依赖）

logic SDK 是提供给逻辑服进程嵌入的 SDK，**已独立为模块 `github.com/streasure/logic`**（自 sgate `internal/logic` 迁出；sgate 的 bench 以 `go.mod` `replace => ../logic` 引用）。`internal/dataplane`、`internal/logiclink` 均不 import 它（不参与上述分层依赖）。它封装：gRPC 服务端（注册 `GatewayStream` 服务）、etcd 注册（键 `{belong}/SERVER_TYPE_LOGICSERVER:{zone}`）、`Dialer` flip 拨入（logic 主动连网关，地址来自 etcd 发现或 `gateways` 静态配置），对外提供 `logic.NewService(...)` / `svc.Server()`。本仓由 bench 模拟逻辑服（`bench/logic1_*`、`bench/logic2_*` 等）消费；网关侧与之对接的是 `internal/logiclink` 的 `GRPCServer` flip 流入口。**logicserver 服务实现在 logic 仓 `cmd/logicserver`**（SDK + 服务同仓，骨架方案见 [logicserver-design.md](logicserver-design.md)）；sgate 不依赖它，跨仓只经 etcd 发现 + gRPC flip 流对接。详见 [README §十](../README.md#十逻辑层-api)。

---

## 3. 生命周期与组件模型

### 3.1 组件扁平创建

```go
// cmd/gateway/main.go — 唯一组装点
cfg, err := config.Load(*confFiles)           // 配置显式传参
res := comp.NewResources()                     // 资源容器（含过滤器链 FC）
container := component.NewContainer()
container.Add(comp.NewSecurityComponent(cfg, res))      // Order 100
container.Add(comp.NewObservabilityComponent(cfg, res)) // Order 200
container.Add(comp.NewTrafficComponent(cfg, res))       // Order 300
container.Add(comp.NewClusterComponent(cfg, res))       // Order 400
container.Add(control.New(cfg, *confFiles, res))      // Order 1000
container.Serve()
```

**Order 约定：**

| Order | 组件 | 说明 |
| --- | --- | --- |
| 100 | Security | 安全链先就绪 |
| 200 | Obs | 日志/追踪/指标 |
| 300 | Traffic | 流量治理 |
| 400 | Cluster | etcd 自注册、配置中心、告警 webhook（登录发现由 dataplane 自持，不在此组件） |
| 1000 | Control | 生命周期壳最后启动（装配 transport/gRPC/逻辑链路） |

### 3.2 构造器显式收参

组件构造函数显式接收 `*config.Config` 与 `*component.Resources`（组合根在 `config.Load`、`NewResources` 后传入），不读任何包级全局配置与全局资源：

```go
func New(cfg *config.Config, configPath string, res *component.Resources) *Controller { ... } // control
func NewEngine(ctx context.Context, cfg *config.Config, ...) *Engine { ... }                  // dataplane
func NewSecurityComponent(cfg *config.Config, res *Resources) *SecurityComponent { ... }
func NewLogicClient(gateway GatewayInterface) *LogicClient { ... }  // 仅消费方接口
```

### 3.3 资源容器注入

组合根用 `component.NewResources()` 创建一个 `*component.Resources`（`resources.go`，内含过滤器链 `FC` 与 13 项资源字段）并注入全部组件构造器与 `control.New`；组件在 Init 阶段按 Order 写入，Engine（Order 1000 的壳嵌入）在自己的 Init 读取——无包级全局量、无导出 getter：

```go
// 组合根创建并注入（cmd/gateway/main.go）
res := comp.NewResources()

// 组件写入（security_component.go Init 末尾）
c.res.WhitelistBlacklist = c.whitelistBlacklist
c.res.FC.AddFilter(c.jwtAuth)

// Engine 读取（dataplane/engine.go Init）
g.rateLimiter = res.RateLimiter
```

例外：loginserver 发现不经资源容器——`control.Start` 调 `Engine.InitLoginService` 经 `udiscovery.Dial` 自持
（`dataplane/login.go`），`closeBody` 对称关闭。

### 3.4 过滤器链（随资源容器注入）

```go
// main.go：链随 NewResources 创建（快照 SPI 注册表），按配置加载过滤器
res := comp.NewResources()
for _, fi := range cfg.FilterChain.Filters {
    res.FC.LoadByName(fi.Name, fi.Config)
}

// 组件注册内置过滤器（Init 内，经注入的容器）
c.res.FC.AddFilter(myFilter)
```

`types.InitFilterChain`/`types.GetFilterChain` 已删除；仅保留 init 期 `policy.RegisterFilter`（SPI 工厂注册表，`NewFilterChain` 构造时快照）。

---

## 4. 核心数据流

### 4.1 上行：客户端 → 逻辑服

```text
1. gnet OnTraffic (transport/server.go)
2. TCP: 长度前缀切帧 / WS: 帧解析 (transport/tcp.go · ws_handler.go)
3. decode MessageFrame (protoGw.ExtractMessageFrame，protocol 仓)
4. MessagePipeline (dataplane/pipeline.go)
   ├─ 过载检查 (dataplane/overload)
   ├─ 认证/会话 (dataplane/login)
   ├─ 安全链 (security: 限流/WAF/JWT)
   ├─ 过滤器链 (policy.FilterChain)
   └─ 连接级流控 (Connection.CheckAndIncrementMsgRate)
5. LogicClientProvider.SendMessage (dataplane 消费方接口)
6. StreamShard 按 session 分片入队 (logiclink/stream)
7. gRPC stream.Send → Logic
```

### 4.2 下行：逻辑服 → 客户端

```text
1. GRPCServer.OnData (logiclink/grpc_server)
2. 查找连接: connectionManager.Get(sessionID)
3. 编码: protoGw.MarshalClientMessage / EncodeWSFrame
4. 可选批量: ShardedWriteCoalescer 合并写 (dataplane/coalescer)
5. gnet 异步写回客户端
```

每一步都可能丢（gRPC 流断、无连接、异步写失败），但**每一步的"成功"都不等于客户端收到**。因此丢不起的消息走端到端确认（§4.5）；其余消息依赖"下一帧覆盖"自愈。

### 4.5 可靠推送：端到端 ACK（logic ↔ 客户端）

**为什么 ACK 必须建在端到端**：投递好比寄挂号信——每段传送带（TCP、gRPC）只保证"把包裹交到下一段手里"，任何一段说"我送出去了"都不等于收件人签收。逐跳各建一层 ACK（网关停一层、gRPC 停一层）修不掉任何真实缺口，只是每层各造一套窗口/定时器/重传状态。唯一能证明送达的只有收件人回签收单，所以 ACK 建在 logic ↔ 客户端，**网关保持纯管道、零新状态**。

```text
PushReliable(sessionID, cmd, data)          ← logic 业务侧（opt-in）
  → 按会话单调分配 SeqId 写入 StreamData.SeqId   （复用既有字段，wire 零改动）
  → 入该会话未确认窗口（默认 64，满则返回 ErrReliableWindowFull 背压）
  → 现有下行链路原样转发（MarshalClientMessage / PushBatch 透传 SeqId）

客户端 → CmdMsgAck(1100013) MsgAck{seq_ids}  ← 普通上行走现有 pipeline（网关零改动）
  → logic builtinCommand 批量移出窗口（重复/迟到 ACK 幂等）

超时未收 ACK → janitor 扫描重传（指数退避 300ms~5s × 5 次，扫描式非每消息 timer）
  → 达上限放弃 + giveUps 计数告警

会话 Offline / 断流 → 清窗（droppedOffline 计数）
  → 会话内 at-least-once；跨会话不续传，重连后走登录全量/增量同步拉取
```

**观测**：logic `PushMetrics`（`acked`/`retransmits`/`giveUps`/`droppedOffline`）与网关 `/stats` 的 `asyncWriteFailed`（gnet 异步写完成回调计数，原 `NoopAsyncCallback` 吞错无感知）互补，覆盖丢包点表的全部环节。配置 `reliability.*`（行为进 yaml，号段与 seq 语义进代码）。详见 [README §10.1](../README.md#101-可靠推送端到端-ack)。

### 4.3 登录流程

```text
Client → CmdLoginGate(1000001) LoginGateReq（LoginGate 走捷径，不经 pipeline）
  → 过载检查 → IP 限流 → 请求解析
  → 并发登录槽 (loginSlots，满则 429)
  → worker 协程 finishLoginGate（避免阻塞 event loop）
      ├─ loginValidation.enabled=true 时经 loginserver ValidateLoginToken（失败 401，fail-closed）
      │    （loginserver 地址经 etcd 发现：InitLoginService 单连接 + round_robin 热切换）
      ├─ 绑定 userUUID = {serverId}:{userId}、踢旧连接
      ├─ Client ← CmdLoginGateAck(1000002)（code=0 成功）
      └─ 原始 LoginGate StreamData 带 SessionId/UserKey 异步转发 logic
         （logic 直接读取原始 LoginGateReq，无 CmdLogicLoginReq/Ack 转换）
```

### 4.4 WS+UDP 关联通道（已支持）

**一个会话、两个通道**：WS 是会话与指令面（丢不起的消息），UDP 是状态同步面（高频可丢状态），关联生命周期挂在 WS 会话上。`udp.enabled: false`（默认）时所有下行回落 WS，零行为变化。完整设计与决策记录见 [udp-ws-design.md](udp-ws-design.md)。

**为什么不能让 UDP 单独建会话**：

- gnet UDP **不触发 `OnOpen`**（源码层面每个数据报新建 conn 对象），`ConnectionManager` 中不存在、也无法存在对应连接
- 曾把 `"udp_"+remoteAddr` 当 connectionID 投进 pipeline，必然 `unknown connection`——一次必然失败的完整往返（连 LoginGate 都过不去），且全仓无 UDP 测试
- 现在关闭态在源 IP 限速 + 帧校验 + 解码之后**明确拒绝**：回一帧 `udp transport not supported`（垃圾包静默丢，控制回包放大），计数 `droppedUnsupported` 计入 `/stats` 的 `droppedTotal`；不建连接、不投 pipeline（回归：`internal/dataplane/udp_reject_test.go`）

**工作方式**（开启态）：

```text
1. WS/TCP 建连 → LoginGate 登录成功 → LoginGateAck 下发一次性 udpToken
2. 客户端自建 UDP socket（本地临时端口）→ 向网关固定 UDP 端口发 ASSOCIATE{udpToken, nonce}
   （NAT 映射只能由客户端先发包建立：服务器无法主动开 UDP；客户端监听固定端口需端口映射，不可行）
3. 网关验 token（一次性消费，防重放）→ 建关联表 connID ↔ (公网IP:port, lastSeen, seq 窗口)
   → 回 ASSOCIATE_OK → conn.SetUDPDownlink(gw) 注入下行通道
4. 上行：UDP 包按源地址反查真实 connID → seq 滑动窗口去重 → 以真实 connID 投现有
   worker pool，复用 pipeline 全链路（鉴权/限流/过滤器/转发不变，帧体与 TCP/WS 逐字节一致）
5. 下行：logiclink 各调用点只换 SendByCmd —— Connection.SendByCmd 是全系统唯一分流点
   （号段内 && 有关联 && 新鲜 → sendUDPFrame，否则回落 WS，降级不丢）；
   UDP 消息不进 PushBatch、不走 coalescer（一包一消息，逐条发）
6. WS 断开 / UDP 空闲超时（janitor，默认 60s）→ 删除关联；NAT 保活靠客户端 15s 周期发包
```

**依赖方向**：`dataplane` 定义 `UDPDownlink` 接口（consumer-defined，同 `LogicClientProvider` 模式），`*dataplane.Engine` 实现并在 ASSOCIATE 成功时注入——`transport → dataplane ← logiclink` 单向依赖不变；号段判断收敛在 `protoGw.IsUDPCmd`（protocol 仓纯函数，热路径一次区间比较）。

**安全与工程要点**：token 一次性消费防重放、per-IP/总量双上限防关联表耗尽、未关联数据报静默丢弃（反放大：回包 ≤ 来包，垃圾包零回包）、seq 去重窗口、MTU ≤ 1400B 避免 IP 分片、下行新鲜度条件（`now-lastSeen ≤ idleTimeout/2` 才走 UDP，stale 黑洞窗口砍半且不发起注定投向死地址的 SendTo）。**存活判据只看 WS**：UDP 丢包不断线，弱网玩家不被误踢。

**测试**：`udp_reject_test.go`（关闭态拒绝）、`udp_assoc_test.go`（token 一次性/过期/撤销、关联生命周期、per-IP 与总量上限、空闲清扫、幂等替换）、`udp_uplink_test.go`（pipeline 转发/会话隔离/seq 去重/MTU/埋点）、`udp_send_test.go`（下行分流/新鲜度/回落/-race）、`logiclink/stream_udp_redirect_test.go`（批量绕过/广播分流/coalescer 绕过）、`dataplane/send_by_cmd_test.go`（唯一分流点）。

### 4.6 自描述 session ID（跨网关定位）

**问题**：session ID 原为 `conn_{UnixNano}_{counter}`，各网关本地生成——`counter` 每台进程各自从 1 起，两台网关在相同时钟读数下会发重号（虚拟化环境时钟粒度粗时并不罕见），logic 的 `sessions` 内存表会把消息送到错误网关（静默数据错乱）；且外部服务拿到 ID 无法定位所在网关。

**方案**（roadmap P3-1，不建 etcd session 表）：把网关身份直接编进 ID——

```text
格式：conn_{serverID}_{UnixNano}_{counter}
      ↑ config serverID（与 etcd 注册 instanceID 同一标识）

生成：connection.GenerateConnectionID（唯一入口，addConnection 调用）
      NewEngine 构造时 dataplane.SetSessionGatewayID(cfg.ServerID) 注入一次
定位：消费方按「解析规则」取出 serverID
      → 现有 etcd 服务发现 {belong}/SERVER_TYPE_SGATE:{zone}/{serverId} 取地址
```

**原理**：路由信息不放外部登记表，而是"信封上直接写收件部门"——表会过期、要心跳续租、崩溃后残留要等租约超时清理，且 etcd 定位是低频服务注册、扛不住百万级会话随连接频繁增删的写放大；写在 ID 里随会话同生共死，天然一致、零维护。

**解析规则**：从右取两段纯数字（`counter`、`UnixNano`），其余部分即 `serverID`——`serverID` 含下划线或以数字结尾均可正确还原。

**兼容**：`serverID` 为空（测试/工具进程）时 `SetSessionGatewayID` 存空串，生成退化为旧格式 `conn_{UnixNano}_{counter}`，零破坏。

**解析函数暂缺（历史包袱清理）**：原 `ParseSessionGateway`/`isASCIIDigits` 六仓零生产消费方（消费方盘点见下），已随清理删除；生成侧 `formatSessionID` 保留。待 P3-2 出现真实跨 zone 消费方时按上述规则实现。

**为什么不建 etcd 表（决策记录）**：消费方盘点——logic 推送靠 flip 模式内存 `sessions` 表（单 zone 已解决）、loginserver 踢人靠 Redis 三键索引 `sess:conn:{sgateId}:{connId}`（已有），etcd 建表无真实消费方；"网关重启需客户端重连"是 TCP 连接本性，属 P3-3 滚动升级，本项不解决也不声称解决。跨 zone 映射存储延后到 P3-2 有真实消费方再定（届时本格式与解析仍可复用）。

**测试**：`dataplane/session_id_test.go`（跨网关不重号、进程内 1000 条唯一、未设置退化旧格式）。

---

## 5. 并发与性能设计

### 5.1 gRPC 流分片

- 网关默认 `shardCount = 96`（`config.DefaultStreamShardCount`）；logic 侧拨入默认 `NumCPU × 8`（12C 机器同为 96）
- 按 `sessionID` 哈希选择 shard，同连接消息有序
- 每 shard 独立 send channel + 发送协程，降低锁竞争

### 5.2 多 TCP 连接组（connGroupCount）

- gateway→logic 建立 N 条独立 TCP 连接（默认 4）
- 每条连接承载 `shardCount/N` 个 stream
- HTTP/2 同连接 stream 共享写锁 → 多连接实现真正并行写
- 实测吞吐提升 76-77%

### 5.3 分片写合并（ShardedWriteCoalescer）

- 推送路径（logic→client）按连接分片
- 短时间内多条推送合并为一次系统调用
- `batchPush=true` 时配合 `PushBatch` 命令进一步合并

### 5.4 分片连接存储

- `ConnectionManager` 使用分片 Map（非单把锁 sync.Map）
- 热路径读（按 sessionID 查连接）几乎无锁

---

## 6. 接口设计

### 6.1 消费方定义接口（依赖倒置）

| 接口 | 定义位置 | 实现方 | 消费方 |
| --- | --- | --- | --- |
| `Runtime` | transport/runtime.go | `*dataplane.Engine`（壳经嵌入提升同一实现） | transport Server（准入/注册/帧分派/关闭握手） |
| `LogicClientProvider` | dataplane/iface.go | `*logiclink.LogicClient` | pipeline、Connection 缓存 |
| `LogicLinkPool` | dataplane/iface.go | `*logiclink.LogicClientPool` | Engine（control Start 期注入） |
| `GatewayInterface` | logiclink/iface.go | `*control.Controller` | LogicClient、GRPCServer、Pools |
| `Backend` | admin/ | `*dataplane.Engine` | 管理端维护/限流回调 |

**好处**：dataplane 不 import transport/logiclink，control 之外无反向依赖，避免循环依赖；测试时可 mock。

### 6.2 编译期断言

```go
// transport/runtime.go
var _ Runtime = (*dataplane.Engine)(nil)
// control/controller.go
var _ transport.Runtime = (*Controller)(nil)
var _ logiclink.GatewayInterface = (*Controller)(nil)
```

---

## 7. 配置与热更新

- **冷启动**：`config.Load()` 返回 `*config.Config` → 组合根显式传入各组件构造器与 `control.New(cfg, configPath, res)`（无包级全局态，无 `config.Set`；`res` 为 `component.NewResources()` 创建的资源容器）
- **热更新**：触发三路——①配置文件定时重载：`uconfig/reload` 组件（util 统一机制，周期写死 10s，调 `config.Load` 与启动同源整份重拉，内容 `DeepEqual` 未变跳过、加载失败保留旧配置下轮重试）→ `tryEnqueueConfig`；②配置中心 watch（etcd 覆盖合并）；③admin 接口——统一投递 `handleConfigUpdate` 队列校验后存入 `Engine` 自持的 `atomic.Pointer` 并应用差异
- **支持热更的参数**：限流阈值、黑名单、过载保护、JWT、灰度、镜像、降级、连接限制、连接级流控
- **不可热切的开关**：`security/rateLimit/waf/jwtAuth/circuitBreaker` 的 `enabled`（组件与过滤器仅启动时创建，热切会静默 fail-open/fail-stale）——`handleConfigUpdate` 检测到开关变化整单拒绝并告警，要求重启生效；非法配置（含帧缓冲交叉校验 `maxFrameBufSize ≥ maxFrameSize+4`）同样整体拒绝、保留当前配置

---

## 8. 扩展点

| 扩展 | 方式 |
| --- | --- |
| 新过滤器 | 实现 `types.Filter`，在配置 `filterChain.filters` 中加载 |
| 新组件 | 实现 `Name/Order/Init/Start/Destroy`，在 main `container.Add` |
| 新推送策略 | 替换/包装 `ShardedWriteCoalescer` 或调整 `batchPush` |
| 新路由 | protocol 仓添加命令码 + dataplane pipeline/handler 注册处理函数 |

---

## 9. 相关文档

- [README.md](../README.md) — 快速开始、配置详解、压测指南
- [client-guide.md](client-guide.md) — 客户端接入手册（帧格式、登录时序、ACK、UDP 关联）
- [logic-guide.md](logic-guide.md) — 逻辑服接入手册（SDK 嵌入、推送 API、可靠推送）
- [benchmark-report.md](benchmark-report.md) — 压测数据与瓶颈分析
- [roadmap.md](roadmap.md) — 待办与已修复列表
- [AGENTS.md](../AGENTS.md) — AI 工程规范（日志等）
