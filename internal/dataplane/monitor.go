package dataplane

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"sync"
	"time"

	json "github.com/bytedance/sonic"
	"github.com/streasure/sgate/internal/admin"
	"github.com/streasure/sgate/internal/config"
	"github.com/streasure/sgate/internal/obs"
	"github.com/streasure/util/panicutil"
	"github.com/streasure/util/tlog"
	"github.com/streasure/util/uhttp"
	"gopkg.in/yaml.v3"
)

// ===== 监控 / 健康检查 / 配置热更新（合并自 stats.go, health.go, config_watcher.go）=====

type rateSample struct {
	timestamp time.Time
	count     int64
}

type messageRateTracker struct {
	mu      sync.Mutex
	samples []rateSample
	window  time.Duration
}

func newMessageRateTracker(window time.Duration) *messageRateTracker {
	return &messageRateTracker{
		samples: make([]rateSample, 0, 64),
		window:  window,
	}
}

func (r *messageRateTracker) record(now time.Time, currentCount int64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.samples = append(r.samples, rateSample{timestamp: now, count: currentCount})

	cutoff := now.Add(-r.window)
	startIdx := 0
	for i, s := range r.samples {
		if s.timestamp.After(cutoff) {
			startIdx = i
			break
		}
	}
	r.samples = r.samples[startIdx:]
}

func (r *messageRateTracker) rate() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.samples) < 2 {
		return 0
	}
	first := r.samples[0]
	last := r.samples[len(r.samples)-1]
	duration := last.timestamp.Sub(first.timestamp).Seconds()
	if duration <= 0 {
		return 0
	}
	return float64(last.count-first.count) / duration
}

type statsPayload struct {
	Received              int64 `json:"received"`
	Forwarded             int64 `json:"forwarded"`
	MessagesFailed        int64 `json:"failed"`
	DroppedOverload       int64 `json:"droppedOverload"`
	DroppedFull           int64 `json:"droppedFull"`
	DroppedNoLogicNotConn int64 `json:"droppedNoLogicNotConnected"`
	DroppedBlacklist      int64 `json:"droppedBlacklist"`
	DroppedRateLimit      int64 `json:"droppedRateLimit"`
	DroppedWAF            int64 `json:"droppedWAF"`
	DroppedCircuit        int64 `json:"droppedCircuit"`
	DroppedIntegrity      int64 `json:"droppedIntegrity"`
	DroppedFilterChain    int64 `json:"droppedFilterChain"`
	DroppedAuth           int64 `json:"droppedAuth"`
	DroppedUnsupported    int64 `json:"droppedUnsupported"` // UDP 等传输层不承载的业务消息
	DroppedTotal          int64 `json:"droppedTotal"`
	PushedToClient        int64 `json:"pushedToClient"`
	PushDroppedNoConn     int64 `json:"pushDroppedNoConn"`
	// 下行写背压（有界化，benchmark-report 场景 C 遗留修复 1）：
	// backpressure 拒绝/丢弃的下行帧数（直发拒绝 + 合批缓冲丢新，batch 合帧按帧计）；
	// pendingWriteBytes 为全局在途写 gauge（安全阀读数，健康态远低于 1GB 上限）。
	PushDroppedBackpressure int64 `json:"pushDroppedBackpressure"`
	PendingWriteBytes       int64 `json:"pendingWriteBytes"`
	// 异步写客户端失败（gnet 完成回调收到 err）：端到端 ACK 观测的一环，
	// 与 logic 侧 giveUps/droppedOffline 互补，覆盖"网关异步写失败"丢包点。
	AsyncWriteFailed  int64   `json:"asyncWriteFailed"`
	Overloaded        bool    `json:"overloaded"`
	CPUPercent        float64 `json:"cpuPercent"`
	MemPercent        float64 `json:"memPercent"`
	OverloadDropped   int64   `json:"overloadDropped"`
	ActiveConnections int64   `json:"activeConnections"`
	WAFBlocked        int64   `json:"wafBlocked"`
	// 管道延迟：float 微秒（P50 常 <1µs，整数微秒会截断成 0）
	LatencyP50Us float64 `json:"latencyP50Us"`
	LatencyP95Us float64 `json:"latencyP95Us"`
	LatencyP99Us float64 `json:"latencyP99Us"`
	LatencyMaxUs float64 `json:"latencyMaxUs"`
	LatencyCount int     `json:"latencyCount"`
	// P1: 连接生命周期指标
	AvgConnectionDurationMs float64 `json:"avgConnectionDurationMs"`     // 平均连接存活时长（毫秒）
	ConnectionDurationP50Ms float64 `json:"connectionDurationP50Ms"`     // 连接存活时长 P50（毫秒）
	ConnectionDurationP95Ms float64 `json:"connectionDurationP95Ms"`     // 连接存活时长 P95（毫秒）
	ConnectionDurationP99Ms float64 `json:"connectionDurationP99Ms"`     // 连接存活时长 P99（毫秒）
	IPConnectionCount       int     `json:"ipConnectionCount,omitempty"` // 当前 IP 连接数（调试用）
	// 流量镜像：forwarded=入队，dropped=队列满丢弃，failed=目标不可达/退避未投递
	MirrorForwarded int64 `json:"mirrorForwarded"`
	MirrorDropped   int64 `json:"mirrorDropped"`
	MirrorFailed    int64 `json:"mirrorFailed"`
	// WS+UDP 关联通道埋点（docs/udp-ws-design.md §8.4）：
	// SweptWSSurviving = 关联被空闲淘汰时 WS 会话仍存活（stale 关联缺口签名，
	// 方案 B 触发条件 = 该值 / 会话数超阈值）；UnassociatedDrops = 未关联源地址丢包。
	UDPSweptWSSurviving  int64 `json:"udpSweptWsSurviving"`
	UDPUnassociatedDrops int64 `json:"udpUnassociatedDrops"`
}

func (g *Engine) StartStatsServer(addr string) {
	if addr == "" {
		addr = ":9091"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/stats", func(w http.ResponseWriter, r *http.Request) {
		cpuPct, memPct, overloaded, dropped := g.overloadProtector.Stats()
		dropOverload := g.messagesDroppedOverload.Load()
		dropFull := g.messagesDroppedFull.Load()
		dropNoLogicNotConn := g.messagesDroppedNoLogicNotConnected.Load()
		dropBlacklist := g.messagesDroppedBlacklist.Load()
		dropRateLimit := g.messagesDroppedRateLimit.Load()
		dropWAF := g.messagesDroppedWAF.Load()
		dropCircuit := g.messagesDroppedCircuit.Load()
		dropIntegrity := g.messagesDroppedIntegrity.Load()
		dropFilterChain := g.messagesDroppedFilterChain.Load()
		dropAuth := g.messagesDroppedAuth.Load()
		dropUnsupported := g.messagesDroppedUnsupported.Load()
		stats := statsPayload{
			Received:                g.messagesReceived.Load(),
			Forwarded:               g.messagesForwarded.Load(),
			MessagesFailed:          g.messagesFailed.Load(),
			DroppedOverload:         dropOverload,
			DroppedFull:             dropFull,
			DroppedNoLogicNotConn:   dropNoLogicNotConn,
			DroppedBlacklist:        dropBlacklist,
			DroppedRateLimit:        dropRateLimit,
			DroppedWAF:              dropWAF,
			DroppedCircuit:          dropCircuit,
			DroppedIntegrity:        dropIntegrity,
			DroppedFilterChain:      dropFilterChain,
			DroppedAuth:             dropAuth,
			DroppedUnsupported:      dropUnsupported,
			DroppedTotal:            dropOverload + dropFull + dropNoLogicNotConn + dropBlacklist + dropRateLimit + dropWAF + dropCircuit + dropIntegrity + dropFilterChain + dropAuth + dropUnsupported,
			PushedToClient:          g.messagesPushedToClient.Load(),
			PushDroppedNoConn:       g.messagesPushDroppedNoConn.Load(),
			PushDroppedBackpressure: BackpressureDrops(),
			PendingWriteBytes:       PendingWriteTotal(),
			AsyncWriteFailed:        AsyncWriteFailures(),
			Overloaded:              overloaded,
			CPUPercent:              cpuPct,
			MemPercent:              memPct,
			OverloadDropped:         dropped,
			ActiveConnections:       g.connectionsActive.Load(),
			UDPSweptWSSurviving:     g.udpAssocSweptWSSurviving.Load(),
			UDPUnassociatedDrops:    g.udpAssocUnassociatedDrops.Load(),
		}
		if g.res.WAF != nil {
			stats.WAFBlocked = g.res.WAF.GetBlockedCount()
		}
		if g.res.TrafficMirror != nil {
			stats.MirrorForwarded, stats.MirrorDropped = g.res.TrafficMirror.Stats()
			stats.MirrorFailed = g.res.TrafficMirror.SendFailed()
		}
		if g.res.LatencyTracker != nil {
			latStats := g.res.LatencyTracker.GetStats()
			stats.LatencyP50Us = float64(latStats.P50.Nanoseconds()) / 1000.0
			stats.LatencyP95Us = float64(latStats.P95.Nanoseconds()) / 1000.0
			stats.LatencyP99Us = float64(latStats.P99.Nanoseconds()) / 1000.0
			stats.LatencyMaxUs = float64(latStats.Max.Nanoseconds()) / 1000.0
			stats.LatencyCount = latStats.Cnt
		}
		// P1: 连接生命周期指标
		if count := g.connectionDurationCount.Load(); count > 0 {
			stats.AvgConnectionDurationMs = float64(g.connectionDurationSum.Load()) / float64(count)
		}
		if g.connectionDurationTracker != nil {
			connDurStats := g.connectionDurationTracker.GetStats()
			stats.ConnectionDurationP50Ms = connDurStats.P50.Seconds() * 1000
			stats.ConnectionDurationP95Ms = connDurStats.P95.Seconds() * 1000
			stats.ConnectionDurationP99Ms = connDurStats.P99.Seconds() * 1000
		}
		w.Header().Set("Content-Type", "application/json")
		data, err := json.Marshal(stats)
		if err != nil {
			http.Error(w, "failed to encode stats", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(data)
	})
	mux.HandleFunc("/health", g.ServeHealthHTTP)
	mux.HandleFunc("/ready", g.ServeHealthHTTP)
	mux.HandleFunc("/live", g.ServeHealthHTTP)
	admin.New(g).Register(mux)
	srv := &http.Server{Addr: addr, Handler: mux}
	g.statsServer = srv
	panicutil.Go(g.ctx, "dataplane.statsServer", func() {
		tlog.Info(g.ctx, "starting stats server addr=%s", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			tlog.Error(g.ctx, "stats server failed error=%v", err)
		}
	})
}

func (g *Engine) StopStatsServer() {
	if g.statsServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		g.statsServer.Shutdown(ctx)
	}
}

var (
	startTime = time.Now()
)

func (g *Engine) HealthCheck() *obs.HealthStatus {
	status := &obs.HealthStatus{
		Status:    "healthy",
		Timestamp: time.Now(),
		Version:   g.buildVersion,
		Uptime:    time.Since(startTime),
		Checks:    make(map[string]obs.Check),
	}

	checks := []struct {
		name string
		fn   func() obs.Check
	}{
		{"gateway", g.checkGateway},
		{"overload_protector", g.checkOverloadProtector},
		{"logic_server", g.checkWorkerPool},
	}

	for _, check := range checks {
		status.Checks[check.name] = check.fn()
	}

	for _, check := range status.Checks {
		if check.Status == "fail" {
			status.Status = "unhealthy"
			break
		}
		if check.Status == "warn" && status.Status == "healthy" {
			status.Status = "degraded"
		}
	}

	status.Metrics = g.collectMetrics()

	return status
}

func (g *Engine) ReadinessCheck() *obs.ReadinessStatus {
	status := &obs.ReadinessStatus{
		Ready:     true,
		Timestamp: time.Now(),
	}

	if time.Since(startTime) < 5*time.Second {
		status.Ready = false
		status.Reason = "Service is still initializing"
		return status
	}

	if !g.isLogicConnected() {
		status.Ready = false
		status.Reason = "Logic server not connected"
		return status
	}

	return status
}

func (g *Engine) LivenessCheck() *obs.LivenessStatus {
	return &obs.LivenessStatus{
		Alive:     true,
		Timestamp: time.Now(),
	}
}

func (g *Engine) checkGateway() obs.Check {
	if g.connectionManager == nil {
		return obs.Check{Status: "fail", Message: "connection manager not initialized"}
	}
	if g.overloadProtector == nil {
		return obs.Check{Status: "fail", Message: "overload protector not initialized"}
	}
	if g.overloadProtector.IsOverloaded() {
		return obs.Check{Status: "warn", Message: "gateway overloaded"}
	}
	return obs.Check{
		Status:  "pass",
		Message: "Gateway is running",
	}
}

func (g *Engine) checkOverloadProtector() obs.Check {
	if g.overloadProtector == nil {
		return obs.Check{Status: "fail", Message: "overload protector not initialized"}
	}
	cpuPct, memPct, overloaded, dropped := g.overloadProtector.Stats()
	msg := fmt.Sprintf("overload protector active (cpu=%.1f%%, mem=%.1f%%, overloaded=%v, dropped=%d)", cpuPct, memPct, overloaded, dropped)
	status := "pass"
	if overloaded {
		status = "warn"
	}
	return obs.Check{Status: status, Message: msg}
}

func (g *Engine) checkWorkerPool() obs.Check {
	if !g.isLogicConnected() {
		return obs.Check{
			Status:  "fail",
			Message: "Logic server not connected",
		}
	}
	return obs.Check{
		Status:  "pass",
		Message: "Logic server connected",
	}
}

func (g *Engine) collectMetrics() obs.HealthMetrics {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	return obs.HealthMetrics{
		Connections:    g.connectionManager.GetConnectionCount(),
		Goroutines:     runtime.NumGoroutine(),
		MemoryAlloc:    m.Alloc / 1024 / 1024,
		MemorySys:      m.Sys / 1024 / 1024,
		GCCount:        m.NumGC,
		MessagesPerSec: g.msgRate.rate(),
	}
}

func (g *Engine) ServeHealthHTTP(w http.ResponseWriter, r *http.Request) {
	var response any
	var statusCode int

	switch r.URL.Path {
	case "/health":
		response = g.HealthCheck()
		statusCode = http.StatusOK
		if resp, ok := response.(*obs.HealthStatus); ok && resp.Status == "unhealthy" {
			statusCode = http.StatusServiceUnavailable
		}
	case "/ready":
		response = g.ReadinessCheck()
		statusCode = http.StatusOK
		if resp, ok := response.(*obs.ReadinessStatus); ok && !resp.Ready {
			statusCode = http.StatusServiceUnavailable
		}
	case "/live":
		response = g.LivenessCheck()
		statusCode = http.StatusOK
	default:
		http.NotFound(w, r)
		return
	}

	uhttp.WriteJSON(w, statusCode, response)
}

// startConfigCenterWatcher 启动配置中心监听并桥接到现有 handleConfigUpdate
func (g *Engine) startConfigCenterWatcher() {
	if g.res.ConfigCenter == nil {
		return
	}
	ch, err := g.res.ConfigCenter.Watch(g.ctx)
	if err != nil {
		tlog.Error(g.ctx, "config center watch failed error=%v", err)
		return
	}
	panicutil.GoLoop(g.ctx, "dataplane.configCenterWatcher", func() {
		for yamlBytes := range ch {
			if len(yamlBytes) == 0 {
				continue
			}
			// 深拷贝现役配置：直接 *currentCfg 只是浅拷贝，map/slice 字段
			// 与现役配置共享，yaml.Unmarshal 会写入共享 map 造成并发写崩溃。
			// 配置中心更新低频，这里用 marshal→unmarshal 往返做深拷贝。
			currentCfg := g.cfg.Load()
			base, err := yaml.Marshal(currentCfg)
			if err != nil {
				tlog.Warn(g.ctx, "config center snapshot marshal failed error=%v", err)
				continue
			}
			newCfg := config.Config{}
			if err := yaml.Unmarshal(base, &newCfg); err != nil {
				tlog.Warn(g.ctx, "config center snapshot parse failed error=%v", err)
				continue
			}
			if err := yaml.Unmarshal(yamlBytes, &newCfg); err != nil {
				tlog.Warn(g.ctx, "config center content parse failed error=%v", err)
				continue
			}
			select {
			case g.configUpdateChan <- &newCfg:
			case <-g.stopChan:
				return
			}
			tlog.Info(g.ctx, "config updated from config center type=%s",
				g.res.ConfigCenter.Type())
		}
	})
}
