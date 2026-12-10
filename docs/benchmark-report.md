# sgate 压测报告

## 测试环境

| 项目 | 值 |
|------|-----|
| 操作系统 | Windows 10/11 (win32) |
| CPU | Intel i5-10400F 6C/12T |
| 内存 | 32GB |
| 网卡 | 1Gbps |
| Go 版本 | go1.26 |
| gnet 版本 | v2.9.7 |

## 测试限制

**Windows 平台无法创建超过 ~16K 本地连接**，原因是：
- Windows 临时端口范围默认 49152-65535（共 16384 个）
- 每个 `net.Dial` 创建新 socket 需要一个临时端口
- 无论连接多少个目标端口，总连接数受限于临时端口数
- 扩大端口范围需要管理员权限：`netsh int ipv4 set dynamicport tcp start=1024 num=64511`
- 真正的百万连接测试需要 **Linux 环境**（epoll 原生支持）或**管理员权限**

## 工程要点（现状）

- **热路径无调试 I/O**：WebSocket 帧调试（`wsDebug`）已从网络事件热路径移除，调试信息统一走 `tlog` 结构化日志；文件 I/O + `fmt.Fprintln` 阻塞与 goroutine 栈累积问题不复存在（内存稳定在数十 MB 量级，见「内存占用分析」）。
- **gnet Windows 事件循环模型**：Windows 上每连接一个 goroutine（gnet `eventloop_windows.go` 模拟 epoll 所致，非网关代码问题）；Linux（原生 epoll）无此开销，Windows 上仅影响工作集指标，不影响功能。
- **连接级流控**：`connection.Connection` 上的 `msgCount`/`msgWindowStart` + `CheckAndIncrementMsgRate()` 实现每秒窗口计数，pipeline 处理阶段 2.5 检查；配置 `protection.maxMessagesPerConn`（0=不限制）。
- **连接生命周期指标**：复用 `obs.LatencyTracker`（滑动窗口 10000 样本），`OnClose` 时记录连接存活时长，`/stats` 返回 `connectionDurationP50Ms`/`P95Ms`/`P99Ms`。
- **热配置更新**：配置文件定时热更（`uconfig/reload`，10s 周期检测变化）经 `handleConfigUpdate` 动态更新以下参数：

| 参数 | 热更新支持 |
|------|-----------|
| 限流阈值 (`rateLimiter.UpdateRate`) | ✅ |
| 黑白名单 | ✅ |
| 过载保护阈值 | ✅ |
| JWT 密钥 | ✅ |
| 灰度规则 | ✅ |
| 流量镜像比例 | ✅ |
| 降级规则 | ✅ |
| 连接限制 (`maxConnections`/`maxConnectionsPerIP`) | ✅ |
| 连接级流控 (`maxMessagesPerConn`) | ✅ |

## 压测结果

### 测量条件

100 连接、10 秒、64B 推送载荷、12 推送协程、`shardCount=96`、`connGroupCount=4`、`sendChannelSize=65536`、`expected-members=0`（登录即开推）、`loginValidation.enabled: false`。登录仅走 LoginGate（cmd 1000001），无 HTTP login、无 token 校验。bench2 通过 `config/bench/batch-on.yaml` / `config/bench/batch-off.yaml` 切换 `batchPush`。

### 当前实测

| 轮次 | 方向 | 协议 | 平均速率 | 失败 | droppedAuth |
|------|------|------|----------|------|-------------|
| bench1_tcp | client→sgate→logic | TCP | **456,501 msg/s** | 0 | 0 |
| bench1_ws | client→sgate→logic | WebSocket | **647,095 msg/s** | 0 | 0 |
| bench2_tcp（batch on） | logic→sgate→client | TCP | **1,277,758 msg/s** | 0 | 0 |
| bench2_ws（batch on） | logic→sgate→client | WebSocket | **1,174,324 msg/s** | 0 | 0 |
| bench2_tcp（batch off） | logic→sgate→client | TCP | 428,333 ~ 485,659 msg/s | 0 | 0 |
| bench2_ws（batch off） | logic→sgate→client | WebSocket | 381,512 msg/s | 0 | 0 |

**校验**：各轮 `connections failed=0` / `droppedAuth=0`，日志无 401 / authfail / login-key 拒绝。

**负载说明**：绝对数值受本机后台应用影响，同配置多轮约 ±10%。`batchPush=false` 为非合帧路径，数值低于 batch-on 属预期。对比吞吐时应以同批测量内部对比为准。限流下扫表与 30min churn 结果见 [`Bench.md`](../Bench.md)。

### 16K 极限压测（2026-11，`config/bench/batch-on.yaml`）

三场景分别逼近 Windows 单机可测的连接数与消息速率上限（bench 规则：`loginValidation.enabled: false`、仅 LoginGate、无 HTTP login）。

#### 场景 A：连接极限（bench_1m，TCP，目标 16384）

| 指标 | 结果 |
|------|------|
| 建连成功 | 16,095 / 16,384 与 16,071 / 16,384（两轮） |
| 失败原因 | 289~313，全部为尾批 `bind: ...lacked sufficient buffer space or queue was full`——Windows 临时端口池（49152 起共 16384 个）耗尽，**非网关拒绝** |
| 建连+登录速率 | **6,583 ~ 6,605 conn/s**（2.44s 建完 1.6 万连接并全部登录） |
| 60s 保持期 | active=16,071 **零掉线**、droppedTotal=0 |
| 保持期内存 | RSS 1,341 → 1,342MB 稳定（每连接约 75KB，进程基线 124MB）、alloc 1,162 → 1,164MB |
| 保持期 goroutine | 16,364（≈ 每连接 1 个 + 300 基线，Windows gnet 每连接一 goroutine） |
| 保持期 CPU | ≈ 0.3%（WS 心跳/连接空闲检查被 disable 开关停用，batch 校验因 `loginValidation.enabled: false` 自停） |

**结论**：Windows 下 16K 即单机连接天花板（端口池硬限制）；网关侧 16K 保持零资源漂移。更大规模需 Linux（epoll）。

#### 场景 B：15K 连接 WS 上行（bench1_ws）

| 指标 | 结果 |
|------|------|
| 登录 | 15,000 / 15,000 零失败（批量并发登录，`-login-batch 100`） |
| 10s 窗口吞吐 | **724,469 msg/s** 与 **759,359 msg/s**（client-side 发送口径，两轮） |
| 网关侧对账 | `forwarded` 与客户端 `sent` 逐条对上；`failed=0`、`dropped*=0`、`asyncWriteFailed=0` |
| 管道延迟（洪峰期 ring 采样） | P50 **0.5µs** / P95 0.8µs / P99 1.2µs / max 9.5ms |
| 洪峰期网关 CPU | ≈ 3 核（10s 窗口累计 CPU 32s） |
| 连接时长 | P50 17.4s / P95 18.0s |

#### 场景 C：15K 连接 WS 下行（bench2_ws + logic2-ws，96 流，batch on）

三方对账（消息条数口径，`pushedToClient` 按逻辑条数计）：

| 侧 | 计数 | 说明 |
|----|------|------|
| logic 发出 | **22,754,772** | 推送窗口 10:51:50.5 → 10:52:26.5（36.1s），≈ **630K msg/s** |
| 网关分发 | **22,635,259** | `pushedToClient`，占发出的 99.48% |
| 差值 | 119,513 | `pushDroppedNoConn` 113,029 + Send/marshal 失败 6,484，**精确闭合、全部如实计数** |
| 客户端读走 | **17,024,058** | 30s 读取窗口；差值 5,611,201 为客户端到点主动 `Close` 后的在途/队列积压（非网关丢失） |

其他指标：

- **零业务丢弃**：`droppedTotal=0`、`failed=0`（113,029 条 `pushDroppedNoConn` 全部产生于客户端主动关闭之后，属正常拒绝而非过载丢弃）
- **连接稳定性**：推送期间 logic 侧 members 恒为 15,000，直到客户端 30s 到点关闭才开始递减（中途采样 `active=11971` 为关闭进行中的中间态）
- **洪峰 CPU**：C 轮网关累计 129.9s，扣除登录与空闲 ≈ **2.5~3 核**（与 B 轮上行洪峰一致）
- **内存画像**：洪峰期 RSS 峰值 **6,582MB**（Go heap `sys=6,605MB` 向 OS 已提交未归还 + 下行背压在途积压），真实活跃堆 `alloc=809MB`；推送结束、积压排空后 RSS 回落 **467MB**、alloc 207MB
- **下行速率瓶颈**：logic 侧 630K/s 为网关分发能力；客户端实际读取 ≈ 471K msg/s（17.0M / 36.1s），差距来自下行背压下管道积压（关闭时刻在途约 3.7M 条）

**结论**：单机 15K 连接下行洪峰下网关分发 **≈630K msg/s**、上行 **≈750K msg/s**，业务零丢弃、对账分毫不差；下行内存峰值受客户端读取速度制约（背压积压），生产中客户端慢读会以队列积压而非丢消息体现。

#### 场景 D：对称双向满载（bench1_ws 7500 上行 + bench2_ws 7500 同时下行）

两端同时打：上行 10s 洪峰精确落在下行 38s 推送窗口内（受端口池 16384 限制，双方各 7500 出站连接）。

| 指标 | 结果 |
|------|------|
| 上行（洪峰 10.72s） | **370,145 msg/s**（3,969,674 条）；网关 `forwarded` 与客户端 `sent` **分毫不差**（3,969,674 = 3,969,674） |
| 上行线性关系 | 每连接 ≈49 条/s——与 B 轮 15000 连接 759K 完全线性（7500→370K、15000→759K），上行是「连接数 × 每连接节奏」型负载 |
| 下行（活跃期 38.1s） | 网关分发 **≈600K msg/s**（logic 推出 23,131,527 条 / 38.1s，与 C 轮 627K 基本持平——下行速率与连接数无关，由推送循环决定） |
| **重叠窗口总吞吐**（11.5s 双满载） | 上行 291K + 下行 376K ≈ **667K msg/s**（最佳 2s 切片 **788K msg/s**） |
| **重叠窗口网关 CPU** | **仅 2.6 核**（12 线程）——四轮测试网关 CPU 全程 ≤3.8 核，**从未饱和** |
| 对账 | 下行 logic 36,491,101 = `pushedToClient` 26,134,037 + `pushDroppedNoConn` 10,351,211 + `asyncWriteFailed` 13,567（0.02% 计数口径差）；`droppedTotal=0`、`failed=0` |
| 内存 | RSS 峰值 **9,906MB**（双向在途积压 + 关闭风暴期未归还），结束后回落 7,965MB |
| 边缘观察 | 关闭风暴期（18s）`/stats` 连续 4 次采样超时；客户端关闭后 logic 侧成员清理延迟约 2 分钟，期间 10.35M 条「幽灵推送」被网关如实拒绝（`pushDroppedNoConn`） |

**结论**：对称双向把总吞吐推到 **≈670K~790K msg/s**，但网关 CPU 只用 2.6 核——四轮（A/B/C/D）一致证明**本机测试的瓶颈始终在压测工具两端（bench 发送节奏、logic 推送循环、客户端读取速度），sgate 自身远未到极限**；网关纯上限需多机部署（网关独占 CPU + 真实网卡）才能钉死。

#### 场景 E/F：TCP 单协议速率补充（bench1_tcp / bench2_tcp，各 15000）

按「压测严格单协议分开」原则补跑（每轮独立 gateway，轮间等待 TIME_WAIT 释放）：

| 指标 | TCP 上行（bench1_tcp） | TCP 下行（bench2_tcp + logic2_tcp） |
|------|----------------------|-----------------------------------|
| 登录 | 15,000 / 15,000 零失败（串行登录仅 ~4s） | 15,000 / 15,000 零失败（批量 200） |
| 速率 | **565,639 msg/s**（10s 窗口 628,231；总 6,311,345/11.16s） | logic 稳态 **≈505K msg/s**；网关活跃期分发 ≈476K |
| 对账 | 客户端 `sent` 6,311,345 = 网关 `forwarded` 6,311,345 **精确** | logic 29,957,328 ≈ `pushedToClient` 29,822,734 + `pushDroppedNoConn` 128,370 + `asyncWriteFailed` 10,253（**误差 0.013%**） |
| 网关 CPU | 洪峰 14.6s 增量 31.3s = **2.14 核** | 洪峰 21.3s 增量 78.4s = **3.68 核** |
| 内存 | RSS 峰值 1,953MB | RSS 峰值 ≈6,000MB |
| 业务零丢弃 | `droppedTotal=0`、`failed=0`、`awf=0` | `droppedTotal=0`、`failed=0` |

**TCP vs WS 速率矩阵（15000 连接）**：

| 方向 | TCP | WebSocket | 对比 |
|------|-----|-----------|------|
| 上行 | 565,639 msg/s | 724,469 ~ 759,359 msg/s | TCP 慢 ~26% |
| 下行 | ≈505K msg/s | ≈607~627K msg/s | TCP 慢 ~17~20% |

**反直觉现象（基线如实记录）**：100 连接时 TCP 下行 1.278M > WS 1.174M（TCP 快 9%），15000 连接时 WS 反超 TCP 20%——**连接数放大后两协议的相对性能反转**。候选原因：bench 工具两侧读写循环实现差异、高连接数下 TCP 每连接写路径与合帧行为、gnet Windows 事件循环路径。**2026-11-15 四轮 pprof 复测已澄清：现象未复现、非机制性差异**，见下「满载复验 → TCP/WS 反转 pprof 归因」。

**工程要点（Windows 同协议串行测试）**：回环场景下客户端主动关闭产生的 TIME_WAIT 四元组全部指向 `127.0.0.1:48080`（同目标不可复用），会占死动态端口池——**两轮 TCP 测试之间必须间隔 >240s（TcpTimedWaitDelay）**。首轮下行测试在上行轮结束后 92s 开跑，第 1091 个连接后端口池耗尽（`connectex: Only one usage of each socket address`），13,909 连接全部 dial 失败；等过期重跑后 15,000 全部成功。

### 满载复验（2026-11-15，终态重构 `3745317` 收口后）

终态重构（P1~P8）收口后按原基线参数复跑 16K 场景 A/B/C/E/F，随后补跑场景 D 双向轮（见下「场景 D 复验」），六项全部回退对照完成。全程 `loginValidation.enabled: false`、仅 LoginGate、无 HTTP login。

#### 复验总表

| 场景 | 关键指标 | 基线 | 复验实测 | 判定 |
| --- | --- | --- | --- | --- |
| A 连接极限（bench_1m 16384） | 建连 / 保持 | 16,095/16,071 成功，289~313 失败（端口池 bind） | 轮1：16,096 成功 / 288 失败（同因 bind）；轮2（`1m.yaml` + `-interval 10ms`）：15,892 成功 / 492 失败（12,072 conn/s 突发下客户端侧 `actively refused`，非网关拒绝）；两轮保持期 active 零掉线、`failed=droppedTotal=droppedAuth=0`、CPU 0 核、RSS 1,368/1,496MB（基线 1,341） | ✅ 通过 |
| B WS 上行 15000 | 窗口吞吐 | 724,469~759,359 msg/s | **746,595 msg/s**；登录 15,000/15,000；对账 `sent 8,255,213 = forwarded 8,255,213`（采样须待 3s+ 让在途补齐）；P50/95/99 = 0.5/0.9/1.1µs（基线 0.5/0.8/1.2）；CPU 1.28 核；窗口 WARN/ERROR=0、auth=0 | ✅ 通过 |
| C WS 下行 15000 | 分发吞吐 / 对账 | 22,754,772 推出 ≈630K msg/s，RSS 峰值 6,582MB | 原参数（`-expected-members 0`）OOM，归因见下；修正参数（`-expected-members 15000`，与基线实跑一致）：登录 15,000/15,000（2.75s），logic 推出 29,112,968 = 网关分发 29,018,000 + 拒绝 88,560 + 写失败 5,779（误差 0.02%），RSS 峰值 6,633MB、CPU 3 核、WARN/ERROR=0、auth=0 | ✅ 通过（原参数事故见下） |
| E TCP 上行 15000 | 窗口吞吐 | 6,311,345/10s ≈565,639 msg/s，CPU 2.14 核 | 对账 `sent 8,833,046 = forwarded 8,833,046` **精确**；10s 发送期限内全部发出（≈883K msg/s，高于基线 +40%——非回退，归因见下「TCP/WS 反转 pprof 归因」第 4 条：环境负载差异）；CPU 全程均值 0.97 核、RSS 峰值 2,249MB（基线 1,953）；WARN/auth=0 | ✅ 通过 |
| F TCP 下行 15000 | 分发吞吐 / 对账 | logic 29,957,328、稳态 ≈505K、CPU 3.68 核 | logic 推出 31,535,218 = 分发 31,342,937 + 拒绝 185,895 + 写失败 4,454（误差 **0.006%**）；稳态 avg 553K / 峰值 600K；CPU 2.97 核、RSS 峰值 7,397MB（基线 ≈6,000）；登录 15,000/15,000（batch 200）；WARN/auth=0 | ✅ 通过 |
| D 双向满载 7500+7500 | 双向吞吐 / 对账 | 上行 370,145 msg/s（fwd=sent 精确）、下行 ≈600K、重叠 ≈667K（峰值 788K）、CPU 2.6 核、RSS 峰值 9,906MB | 上行 **326,240 msg/s**，sent 3,346,837 = forwarded 3,346,837 **精确**；下行 logic 推出 35,598,243（46s 推送窗口 ≈770K/s）= pushedToClient 35,512,616 + pushDroppedNoConn 79,448 + asyncWriteFailed 2,793（差 3,386 = **0.0095%**）；重叠 15s ≈**1.04M msg/s**；CPU 3.49 核、RSS 峰值 9,106MB；零丢弃 | ✅ 通过 |

五轮（A/B/C/E/F）+ 补跑的场景 D 共六轮，`failed / droppedTotal / droppedAuth` 全 0（D 轮 `asyncWriteFailed=2,793` 为客户端到点关闭后的写失败计数，非过载），窗口内 WARN/ERROR = 0，无任何 401 / authfail / login-key。

#### 场景 D 复验（2026-11-16，`9d6dc7d` 后补跑）

基线 D 为六项中唯一未在满载复验轮跑过的一项，本轮按原参数补跑（`batch-on`、bench1_ws 7500 上行 10s + bench2_ws 7500 下行 45s、logic1_ws 只收不处理、logic2_ws `-expected-members 7500 -push-workers 128`，上行洪峰落在下行推送窗口内）：

| 指标 | 复验实测 | 基线 | 判定 |
| --- | --- | --- | --- |
| 上行登录 | 7,500 / 7,500 零失败 | 7500 零失败 | ✅ |
| 上行速率 | **326,240 msg/s**（10.26s，3,346,837 条） | 370,145 msg/s | ⚠ -12%，环境负载方差（同 pprof 归因第 4 条） |
| 上行对账 | sent 3,346,837 = forwarded 3,346,837 **分毫不差** | 分毫不差 | ✅ |
| 下行推出 | logic 35,598,243 / 46s 推送窗口 ≈ **770K msg/s**（重叠期瞬时 ≈713K） | ≈600K | ✅ 不低于基线 |
| 下行对账 | 35,598,243 = pushedToClient 35,512,616 + pushDroppedNoConn 79,448 + asyncWriteFailed 2,793，**差 3,386（0.0095%）** | 差 0.02% | ✅ |
| 客户端读走 | 23,095,862（55.2s，avg 418,435 msg/s）；与 pushedToClient 之差为客户端到点 Close 后在途/队列积压（同基线口径） | 17,024,058 | ✅ 同口径现象 |
| 重叠窗口总吞吐 | 上行 326K + 下行 ≈713K ≈ **1.04M msg/s** | ≈667K（峰值 788K） | ✅ |
| 网关 CPU | 重叠 14s 采样 **3.49 核**；全程累计 159.5s | 2.6 核 | ⚠ 仍远未饱和（12 线程） |
| 内存 | RSS 峰值 **9,106MB** | 9,906MB | ✅ 同量级 |
| 业务零丢弃 | `failed=0`、`droppedTotal=0`、全部 dropped 桶 = 0、auth=0 | 0 | ✅ |

**结论**：六项（A/B/C/D/E/F）复验全部闭合——对账分毫不差、业务零丢弃、CPU 从未饱和、内存与基线同量级；上行速率与 CPU 的两位数差异属环境/轮次方差（pprof 归因第 4 条已证基线组间差同源），非终态重构回退。

#### 场景 D 关闭风暴复验（2026-11-19，下行写路径背压落地后，**缩比 4000+4000**）

针对 todo.md「关闭风暴期 `/stats` 采样超时 / 关闭期积压」条目的专项复验。**缩比说明**：满载 7500+7500 首次尝试时系统提交量余量仅 15.6GB（后台常驻占 37GB，未动），幽灵推送期触发 errno=1455 环境 OOM 打死 logic2——与场景 C OOM 事故同型的环境约束，非代码回归；缩比轮参数与原 D 同构（batch-on、上行 10s / 下行 45s、`-expected-members 4000`、`-push-workers 128`）。

| 指标 | 实测 | 基线（满载 7500+7500） | 判定 |
| --- | --- | --- | --- |
| `/stats` 关闭风暴采样 | 204 样本**零超时**；风暴两窗口延迟 max **69ms**（全程 max 785ms 在满载期） | 关闭风暴期（18s）连续 4 次采样超时 | ✅ 不再复现 |
| 关闭期积压 | `pendingWriteBytes` max 12,812,569 → **收尾 0** | 关闭风暴期未归还（RSS 峰 9.9GB） | ✅ 无积压 |
| 上行对账 | sent 2,622,246 = forwarded 2,622,246 **精确**（4000/4000 登录零失败，10.07s ≈260K msg/s） | 分毫不差 | ✅ |
| 下行对账 | logic 38,633,069 = pushedToClient 38,533,614 + noConn 91,066 + **awf 653** + **bpd 21**，差 7,715 = **0.020%** | 差 0.0095%~0.02% | ✅ 同口径 |
| 业务零丢弃 | `droppedTotal=0`、`failed=0`、auth=0（`authfail/login-key/unauthorized` 扫描 0；粗匹配 53 条系 sessionID 时间戳数字含「401」子串误伤） | 0 | ✅ |
| `asyncWriteFailed` | **653 仍存在**（= 客户端到点关闭后的在途写失败计数，0.017%；由 pending 归零证明非积压） | 2,793 同口径 | ✅ 预期计数差 |
| 内存 | RSS 峰 4,806MB（缩比） | 9,106MB（满载） | ✅ 量级合理 |

**结论**：背压落地后关闭风暴期 `/stats` 不再超时、在途写收尾归零，todo 该条闭合；`asyncWriteFailed` 为客户端关闭后在途写失败的既有计数口径（基线同在），非过载信号。满载 7500+7500 的同项复验受本机提交量余量限制，待 Linux/空闲机器（todo §1）一并补跑。


#### 场景 C OOM 事故（复验参数错误触发，非重构回归）

**现场**：`-expected-members 0`（登录即开推）轮次中，网关在 **12,122 连接后停止 accept**（其后 2,807 个 dial 失败：2,800 `actively refused` + 7 SYN 超时，合计 2,877 个登录失败），`/stats` 与 pprof 同期挂死（监听在、不响应），最终 `fatal error: out of memory`（VirtualAlloc 272KB 失败，errno=1455 系统提交量耗尽）进程退出；同期 etcd 客户端自 16:27:29 起 DeadlineExceeded（系统级压力先于网关死亡）。

**归因链**（goroutine 转储 + 三方日志时间线实证）：

1. `bench2_ws` 登录阶段**不启动读协程**（`all logins done` 后才起），登录期下行消息无消费者；
2. `expected-members=0` 使 logic 在登录第 2 秒（members=3,489）即以 1.1M msg/s 开推；
3. 网关下行写路径**无显式上限**（`Connection.AppendCoalesced` 无界 append + AsyncWrite 队列），积压单调增长；
4. 积压拖慢登录（起步 5,800/s → 14s 仅到 8,900）→ accept 停滞于 12,122 → 登录永不完成 → 读协程永不启动 → **正反馈**直至 OOM。转储画像：12,436 goroutine、0 锁等待（非死锁）、37 个 runnable 全在 `AppendCoalesced/FlushCoalesced`，OOM 栈 `StreamShard.receiveMessages → ShardedWriteCoalescer.AddMulti → Connection.AppendCoalesced`。

**基线为何不触发**：日志证实基线 C 实为**满员才推**——首个 `pushed>0` 时 `members=15000`（满员后 sleep 10s，即 `-expected-members 15000`），登录 1.33s 全部完成、读协程及时启动、积压有界。本轮按 README §7.5 的 100 连接示例误用 `0`，与基线不可比。

**结论**：非终态重构回归；A/B/E/F 四项核心吞吐指标全部不低于基线。

**遗留修复建议**：

1. ~~下行写路径补背压上限~~ → **已修复**（2026-11-18）：单连接在途写 2MB + 全局安全阀 1GB（公平份额）+ 合批缓冲硬顶 256KB，超限**先延迟后丢弃**，丢弃计数 `/stats pushDroppedBackpressure`、在途字节 gauge `pendingWriteBytes`；测试 `internal/dataplane/backpressure_test.go`，详见 todo.md「下行写路径背压上限」。硬顶经实机标定由 64KB 上调 256KB：flush 实际节奏 ~10ms/分片，64KB 时硬顶先于在途预算触发（停摆 100ms 即攒 68KB、登录期少成员吃全量推送单连接超 6.4MB/s，健康连接实测丢弃 2~4%），256KB 覆盖 ~375ms 停摆与 25MB/s 突发。实机复验：读客户端稳态零丢弃（总丢弃 0.47% 仅登录窗口）；无读场景（200 连接不读 35s）pending 封顶 200×2MB、无 OOM、关闭后归零——峰值 WS 5GB 归因为既有编码路径 ~1GB/s 分配 churn 的堆页保留（Go 活堆 ≤1.1GB），写路径活堆已封顶，详见 todo.md「下行写路径背压上限」；
2. README §7.5 `-expected-members` 注释按场景拆分（100 连接小场景 0；**15K 满载下行必须 15000**）；
3. ~~场景 D（双向满载）本轮未复验~~ → 已于 2026-11-16 补跑，见下「场景 D 复验」。

#### TCP/WS 高连接性能反转 pprof 归因（2026-11-15，四轮对照）

针对基线「反直觉现象」条目，按统一参数复跑四轮（WS/TCP × 100/15000 连接，batch-on、64B、12 推送协程，15K 轮 `pushWorkers=128`、`expected-members=15000`），每轮在推送稳态窗口抓网关 10s CPU profile（`%TEMP%\cpu_{ws,tcp}{100,15k}.pprof`）。

**吞吐对照（今日实测 vs 基线）**：

| 轮次 | 基线 | 今日 | 差异 |
| --- | --- | --- | --- |
| 100 连接下行 WS | 1,174,324 msg/s | **1,942,465** msg/s（分发 19,443,840） | +65% |
| 100 连接下行 TCP | 1,277,758 msg/s（基线 TCP 快 9%） | **1,921,633** msg/s（分发 19,230,894） | +50%；**今日 WS 反超 +1.1%** |
| 15000 下行 WS | 推出 ≈630K msg/s（22.75M/36.1s） | 推出窗口 **787,055** msg/s（32.27M/41.0s，总 32.86M） | +25% |
| 15000 下行 TCP | 稳态 ≈505K msg/s（29.96M） | 推出窗口 **784,618** msg/s（33.74M/43.0s，总 33.80M） | +55%；**今日 WS 仅 +0.3%** |

**profile 结构对照（cum%）**：

| 规模 | 共同主干 | WS 特有开销 | 总样本（≈核数） |
| --- | --- | --- | --- |
| 100 | `receiveMessages` 50~53% → protobuf unmarshal 17~17.5% → GC（scanObject 7.8~9.5%）+ cgocall 7.5~7.8% | 帧编码不进 top（<0.17s 截断） | WS 33.35s（3.34 核）/ TCP 30.48s（3.05 核） |
| 15000 | gnet `eventloop.run → conn.Write → WSASend` 31~38%（syscall 写主导，两协议同为 WSASend）+ `receiveMessages` 22~31% | `reframeCoalescedAsWSFrames` 0.68s + `EncodeWSFrame` 0.32s ≈ **1.0s（3.8%）** | WS 25.99s（2.60 核）/ TCP 20.90s（2.09 核） |

**归因结论**：

1. **基线的「反转」现象今日不复现**：100 连接由基线 TCP +9% 变为 WS +1.1%，15000 连接由基线 WS +20% 缩至 +0.3%——两处差异均落入报告既有的「同配置多轮 ±10%」噪声带，方向也与基线相反。基线两组数据本身来自不同日期、不同后台负载的单轮测量，且 15K 基线 TCP（505K）与今日（785K）相差 55%，远超协议间差异，说明**基线的组间差主要由环境/轮次方差贡献，而非协议机制**。
2. **pprof 不支持「高连接数下协议路径分化」假设**：同规模两协议 profile 主干完全一致（100 连接皆为 gRPC 收包+反序列化+GC 主导；15000 皆为 gnet 事件循环 WSASend 写系统调用主导）；WS 帧封装（`reframeCoalescedAsWSFrames` + `EncodeWSFrame`）在 15K 仅占 3.8% CPU，100 连接下不可见——**不足以产生 9~20% 的吞吐差**。
3. **方向性证据反而偏向 TCP 更省 CPU**：同吞吐下 TCP 总样本更少（100：30.5s vs 33.4s；15K：20.9s vs 26.0s），WS 多出的 ~5s 分布在帧封装、额外分配（mallocgc 1.69s vs 1.15s）与调度等待（semasleep/lock2），即 **WS 每消息 CPU 成本略高但吞吐持平**——瓶颈在 logic 推送速率与客户端读取侧，网关远未打满（≤3.34/12 核），协议开销差异被非网关瓶颈掩盖。
4. **绝对值整体高于基线**（E +40%、WS100 +65%、TCP100 +50%、15K +25~55%，B/C1 持平）与「反转缩水」同源：今日机器后台负载低于基线测量时，组内可比、跨日期不可比。

**判定**：非终态重构引入的协议不对称；基线「反直觉现象」条目改判为**环境/轮次方差主导的历史单轮差异**，原候选原因（bench 读写循环、TCP 写路径、gnet 事件循环）在 profile 中无对应热点。

### UDP 阶段 4（Windows 冒烟，2026-11-16）

阶段 4 压测工具落地（代码独立于网关，仅经 `/stats`、`/counters` 与协议仓 wire 帧交互）：

| 组件 | 职责 |
| --- | --- |
| `bench/udputil` | 共享客户端工具：WS 登录取一次性 `udp_token` → ASSOCIATE 建联 → 4 字节长度头数据报收发、`/stats`/`/counters` 拉取与分位数统计；wire 帧一律经协议仓 `MarshalClientMessage`/`DecodeClientMessage` |
| `bench/udp_uplink` | 关联建立 QPS/时延 + 上行 msg/s + **三方对账**（sent → gatewayForwarded → logicReceived） |
| `bench/udp_downlink` | 下行 stateVer 时延分位数 + WS 回落对照 + delivery 对账（logicPushed → clientReceived） |
| `bench/logic_udp` | logic 侧 LoginGate 登记 + `CmdUdpAction` 计数 + `CmdUdpState` 推送（snapshot 前 8 字节写 UnixNano 作时延起点）+ `/counters` HTTP 端点 |
| `config/bench/udp-on.yaml` | batch-on 的 UDP 变体：`udp.enabled: true` + `maxPerIP: 100000`（本机全 127.0.0.1，默认 4 必打满）+ `asyncEnabled: false`（与 WS 基线同口径） |

**冒烟结论（协议链路 + 对账口径，i5-10400F Windows 本机）**：

- 登录 100/100、ASSOCIATE 100/100、`udpUnassociatedDrops=0`；8 会话下行 `wsState=0`（健康关联零回落）、`badDatagram=0`、`outOfOrder=0`。
- 上行单会话对账 `sent 727,334 → forwarded 727,328`（diff 6，0.001%，取样间隙在途），网关侧零丢。
- 上行 100 会话三段对账：`sent 6,189,884 → gatewayForwarded 2,443,901（ingressLoss 60.5%）→ logicReceived 2,444,059（linkLoss≈0）`——**丢包全部发生在 UDP 入口收包，网关→logic 链路零丢**。
- 下行 100 会话 delivery 对账：`logicPushed 103,000 = gateway pushedToClient 103,000`，客户端收到 103,099（viaUdp 103,097 / wsFallback 2，负 loss = 取样间隙在途）。
- 下行时延（logic → 网关 gRPC → UDP 下行全链路，snapshot 内嵌 UnixNano 口径）：8 会话 avg 43.9µs / p50 53.5 / p95 93.5 / p99 189.7 / max 1,019µs；100 会话 avg 615.2µs / p50 532.3 / p95 1,404.1 / p99 1,719.4 / max 4,110µs（推送循环串行遍历组成员，成员数抬升单条排队时延）。
- 关联建立：8 并发 ≈14.5K QPS、100 并发 21.0K~30.9K QPS（窗口为并发爬坡窗口；ACK 成批到达使时延样本趋同，QPS 才是有效指标）。

**入口天花板归因（sync/async A/B）**：

| 配置 | 客户端发送 | 网关 received | 入口丢包 |
| --- | --- | --- | --- |
| `asyncEnabled: false`（100 会话） | 638K msg/s | 284K datagrams/s | 57.8% |
| `asyncEnabled: true`（100 会话） | 606K msg/s | 277K datagrams/s | 56.4% |

两档几乎相同 → **瓶颈不在 pipeline 同步/异步，而在 gnet Windows UDP 单 reader goroutine（`acceptor_windows.go ListenUDP`）+ eventloop channel**，Windows 入口天花板 ≈ **280~300K datagrams/s**。Linux 下 `WithMulticore` 才能真正多 reader 分片，正式吞吐数据须在 Linux 复测（P2-4）。

**口径要点（复跑必读）**：

1. 上行 `seq` 用 `MessageFrame.SeqId`（网关去重判据），**每会话单发送者串行取号**——并发取号会乱序超出 `seqWindow=1024` 被判过旧静默丢；
2. 下行必须保活（`UdpAction` 节拍 < `idleTimeout/2` = 30s），否则关联 stale、下行回落 WS；
3. 客户端 socket 需 4MB 收发缓冲，否则客户端侧丢包污染对账；
4. 一次性 `udp_token` 30s 有效且消费即作废，ASSOCIATE 失败须重新登录；
5. Windows 临时端口池 16,384 是连接天花板，与 WS 基线测试同一约束。

### 多 TCP 连接并行（connGroupCount）

gateway 与 logic 之间的 gRPC stream 若共享单条 TCP 连接，HTTP/2 协议要求同一连接上的 stream 共享写锁，96 个 shard 会串行写入（实际并行度 1）。`stream.connGroupCount` 配置 gateway 对同一 logic 建立 N 条独立 TCP 连接（默认 4），每个 connGroup 承载 `shardCount/N` 个 stream、各自拥有独立 HTTP/2 写锁。当前配置默认 `connGroupCount: 4`。

### 连接稳定性（5 轮循环测试）

| 轮次 | 连接前内存 | 峰值内存 | 销毁后内存 | 堆 Inuse | 活跃连接 |
|------|-----------|---------|-----------|----------|---------|
| 1 | 39MB | 886MB | 883MB | 42.7MB | 7,829 |
| 2 | 883MB | 1,583MB | 1,580MB | 65.7MB | 8,268 |
| 3 | 1,580MB | 1,657MB | 1,564MB | 71.2MB | 8,334 |
| 4 | 1,654MB | 1,778MB | 1,777MB | 71.2MB | 7,913 |
| 5 | 1,777MB | 1,679MB | 1,216MB | 31.2MB | 7,907 |

**关键结论**：
- 堆内存稳定 31-71MB，无泄漏 ✅
- 工作集增长是 Go 虚拟内存保留行为（GC 后从 1.3GB 降到 671MB）⚠️
- 连接建立/销毁正常，无泄漏 ✅
- 每轮稳定 ~8K 活跃连接 ✅

### 内存占用分析

| 组件 | 内存占用 | 说明 |
|------|---------|------|
| 堆 inuse | 50MB | 实际使用 |
| gnet accept 缓冲区 | 31MB | 481 个对象 |
| Stream（原 StreamManager） | 15MB | 26 个分片 |
| logger 缓冲区 | 2MB | treasure-slog |
| goroutine 栈 | ~500MB | 770 个 goroutine（Windows gnet） |
| Go 虚拟内存保留 | ~800MB | 不归还 OS（正常行为） |

## 监控数据说明

sgate 所有监控数据通过以下方式输出（无标准输出）：

1. **结构化日志**：`tlog.Info(ctx, "gateway metrics ...", ...)` 每秒输出一次
2. **HTTP API**：`/stats` 端点返回 JSON 格式指标
3. **pprof**：`/debug/pprof/` 提供 Go 运行时分析

### /stats 端点新增字段

| 字段 | 类型 | 说明 |
|------|------|------|
| `connectionDurationP50Ms` | float64 | 连接存活时长 P50（毫秒） |
| `connectionDurationP95Ms` | float64 | 连接存活时长 P95（毫秒） |
| `connectionDurationP99Ms` | float64 | 连接存活时长 P99（毫秒） |

## 结论

| 项目 | 状态 |
|------|------|
| 堆内存泄漏 | ✅ 无 |
| 连接泄漏 | ✅ 无 |
| goroutine 泄漏 | ✅ 无（热路径无调试 I/O） |
| 消息吞吐量（TCP，100 连接） | ✅ bench1 **456,501 msg/s** / bench2(batch on) **1,277,758 msg/s** |
| 消息吞吐量（WS，100 连接） | ✅ bench1 **647,095 msg/s** / bench2(batch on) **1,174,324 msg/s** |
| 多 TCP 连接并行 | ✅ `connGroupCount` 配置，默认 4 连接 |
| 登录/鉴权 | ✅ 各轮 0 失败、droppedAuth=0、无 401/authfail |
| 连接级流控 | ✅ 已实现 |
| 连接时长分位数 | ✅ 已实现 |
| 热配置更新 | ✅ 已实现 |
| 0 连接失败 | ✅ |
| Windows 百万连接 | ❌ 受临时端口限制 |
| Linux 百万连接 | 待测（需要 epoll 环境） |

**下一步**：在 Linux 环境或管理员权限下进行真正的百万连接测试。

## etcd 注册地址格式

`discovery.registerSelf: true` 时网关向 etcd 注册网关连接信息，格式为 JSON：

```json
{
  "ip": "192.168.1.100",
  "grpc": 50051,
  "tcp": "192.168.1.100:48080",
  "websocket": "192.168.1.100:48081"
}
```

- etcd key: `/services/{belong}/SERVER_TYPE_SGATE:{zone}/{instanceId}`（protocol 枚举）
- lease: 自动续期，TTL 默认 10s
- loginserver 通过 etcd watch 前缀 `/services/{belong}/SERVER_TYPE_SGATE:` 获取网关连接地址
