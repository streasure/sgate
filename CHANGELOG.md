# Changelog

sgate 网关的版本记录。依赖当前一律本地 `replace`，不做 `replace => require`
切换；首个基线 tag 前的早期历史见 git log。

## [Unreleased]

### Changed

- sgate 组件直接发布到共享 `Resources`，Engine 校验后直接取用，删除重复资源字段；
  管理端在 stats mux 注册时装配。同步消息管道改为 Engine 方法，异步工作池不再持有 Engine 字段。
- 适配 util `uconfig/reload` 新 API：`New(load, onSwap)` 直参化（原
  `Config` 结构体删除）且构造纯化——首载挪到 `Start()`（失败即 Start 失败，
  `startConfigReload` 的 err 分支从构造期移到 Start，语义等价：文件改坏
  仍不起热更循环）
- 配置文件热更切换到 util 统一机制 `uconfig/reload`：删除自有
  `configWatcher`（mtime 轮询 + 手写 ticker/stopChan 循环），改为定时
  （周期由 util 写死 10s，无配置项）经 `config.Load`（与启动同源）整份重拉，内容 `DeepEqual` 未变跳过、
  加载失败保留旧配置下轮重试（原实现 mtime 记录后失败不重试）；变化仍走
  `tryEnqueueConfig → handleConfigUpdate` 既有 apply 管线（校验、安全开关
  拒绝、分级生效均不变），路径回退口径随迁 `resolveConfigPath`，热更循环
  随 `BeginClose` 停止。触发从「stat mtime」换为「定时 + DeepEqual」：文件
  未变不 apply 等价，内容变了但 mtime 未变的场景反而兜得住；配置中心
  watch 与 admin 接口两条触发型不变
- tlog 配置清理：删除 `config/log/bench.yaml` 的 `stacktrace` 段——
  treasure-slog 已移除该开关，error 及以上日志恒定附加调用堆栈
  （行为写死，不再可配）

### Removed

- 废弃 gRPC `service Gateway` 的 8 个 handler——**协议破坏性变更**（配 protocol
  `2817605`）：`CloseSession`/`KickSession`/`SendToClient`/`Broadcast`/
  `BroadcastAll`/`JoinGroup`/`LeaveGroup`/`GetGroupInfo`。logic 侧早已改走
  `GatewayStream.OnData` flip 通道，这 8 条 RPC 六仓零调用方；网关只保留
  `GatewayStream` + `KickService`（loginserver 踢人）。apidiff 无基线 tag
  （sgate 未打 tag），但按破坏性变更流程记账
- 连接分组子系统：`dataplane/group.go`、`ConnectionManager` 的
  `AddUserToGroup`/`RemoveUserFromGroup`/`CreateGroup`/`DeleteGroup`/
  `GetGroupMemberCount`/`GetGroupSessions` 及 `serverUserConnections` 索引——
  唯一消费方是上面已删的 `JoinGroup`/`LeaveGroup`/`GetGroupInfo` RPC，逻辑侧
  分组是 logic SDK 自己的 `Server.JoinGroup`（不经过网关），不受影响
- `ConnectionManager.SendToUser`（零调用）、`ParseSessionGateway`/`isASCIIDigits`
  （session ID 解析端零消费方，生成侧 `formatSessionID` 保留）；对应墓碑测试
  同轮删除，`session_id_test` 只留生成语义（跨网关不重号 / 进程内唯一 / 未设置
  退化旧格式）
- 19 个零调用导出方法（跨仓扫描、逐个核实调用点后删除）：`Config.PortAddress`、
  `Connection.IsBound`/`SendMulti`、`obs.Tracer.AddEvent`/`GetTrace`/`CleanupTrace`/
  `GetStats`（连带只写不读的 `TraceSpan.Events`/`TraceEvent`）、security 的
  `CircuitBreaker.GetState`/`GetStateString`、`CircuitBreakerManager.GetTrippedCount`/
  `ListBreakers`（连带只写不读的 `trippedCount`）、`RateLimiter.GetTokens`/
  `SetMaxTokens`/`SetTokenRefresh`/`Clear`、`WhitelistBlacklist.RemoveFromWhitelist`/
  `RemoveFromBlacklist`/`GetWhitelist`/`GetBlacklist`（`Add*`/`Replace*`/`IsIn*`/
  `WhitelistEmpty` 在用，保留）
- `GatewayInterface.GetGatewayID`/`GetServerID` 接口项 + `Engine.GetGatewayID`、
  `gatewayID` 字段、`gatewayInstanceID`——sgate 从未在拨入流上发 `MetaGatewayID`
  （logic `handleStream` 靠 streamID 兜底），该身份生成侧恒无消费方；
  `Engine.GetServerID` 在 `login.go` 有调用，保留；3 个测试 fake 同步摘除

### Added

- 有界化三件套：`routeKeyCache` 上限 65536（`ede9040`）、熔断器 `maxBreakers`
  上限防随机 cmd 换层泄漏（`d04a16d`）、BatchValidate items 携带 `client_ip`
  补 IP 黑名单周期兜底（`d30623d`）
- 下行写路径有界背压：先延迟后丢弃 + 每连接/全局两级上限，合批缓冲硬顶标定
  （`0b7d481`/`28d3f24`）
- UDP 阶段 4 压测工具三件套 + udp-on 配置（`9d6dc7d`）
- `scripts/e2e_login.ps1` 四进程登录链路冒烟（`17cfe4c`）；依赖方向检查
  `scripts/check-deps.sh`（`740643d`）
- e2e 增 MySQL/Redis 存储前置（`4dcb499`）：logic 档案持久化后自动建库建表
  （logic 仓 `sql/`）+ TRUNCATE `user_profile` + FLUSHDB(db 2)，保证
  `created=true`/`accounts=1` 空档案断言
- 契约测试钉住 `DefaultPreAuthCommands == protocol.CmdLoginGate`（`5de0c04`）

### Changed

- logic SDK 发版治理回填：tag v0.1.0 + apidiff 门禁（`93a8060`）
- `trustedProxies` 与 `KickByIP` 收敛为精确 IP，移除 CIDR（`9a6314c`）
- 分组契约补 `JoinGroup` 单会话 256 组上限说明（`661f386`，配合 logic `fb07839`）
- 切维护踢人一次性语义成文：失败不补踢，与封禁周期兜底区分（`967c07c`）
- logic 存储层落地同步：设计案 §5.5 存储行「再建」改已落地（`d1b992d`）、
  `docs/logic-guide.md` 字段清单移除 `dispatchWorkers`（`927bf6b`，配合 logic
  `907f1e3` SDK 破坏性变更）

### Fixed

- 删除鉴权前 UserKey 改绑死代码，固化安全不变量（`034922e`）
- `client_logincheck` 容忍登录窗口异步下行并断言 LoginAck 快照（`a67c550`）
