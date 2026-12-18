package dataplane

import (
	"sync"
	"time"

	"github.com/streasure/util/uhash"
)

// writeCoalescer 轻量 dirty-set 跟踪器。
// 实际的数据 buffer 下沉到 Connection 对象（per-Connection coalescing），
// 这里只跟踪哪些连接有未 flush 的数据，避免全量遍历连接池。
//
// addMulti: 调 conn.queueCoalesced（per-Connection 锁）
//   - 将 connID 加入 dirty-set（coalescer 级锁，仅 map+slice 操作）
//
// flush:    swap 出 dirty-set → 逐个调 conn.FlushCoalesced（IO 时完全无锁）
type writeCoalescer struct {
	mu        sync.Mutex
	dirty     []string            // 有未 flush 数据的连接 ID
	dirtySet  map[string]struct{} // 去重
	lastFlush time.Time
}

// coalescerBufPool 复用 coalescer 的 data buffer，避免每帧 append 分配导致 GC 风暴。
// buffer 初始容量 4KB，可动态扩展。归还时保留扩展后的容量（上限 1MB）以复用。
var coalescerBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4096)
		return &b
	},
}

const (
	coalesceFlushCount    = 50000                 // 累积 5 万条消息后 flush
	coalesceFlushInterval = 5 * time.Millisecond  // 5ms 超时 flush，限制推送延迟
	coalesceFlushBytes    = maxCoalescedBytes / 2 // 达半缓冲上限时排队立即刷新
	coalescerMaxBufCap    = 1 << 20               // 1MB：归还到池的 buffer 容量上限
)

func newWriteCoalescer() *writeCoalescer {
	return &writeCoalescer{
		dirty:     make([]string, 0, 64),
		dirtySet:  make(map[string]struct{}, 64),
		lastFlush: time.Now(),
	}
}

// addMulti 将一条消息追加到连接的 coalescing buffer，并将连接标记为 dirty。
// 返回是否接纳以及是否需要提前唤醒写协程。
func (wc *writeCoalescer) addMulti(connID string, payload []byte, conn *Connection) (bool, bool) {
	added, wake := conn.queueCoalesced(payload)
	if added {
		wc.markDirty(connID)
	}
	return added, wake
}

// markDirty 将连接标记为有未 flush 数据（幂等，dedup 走 dirtySet）。
func (wc *writeCoalescer) markDirty(connID string) {
	wc.mu.Lock()
	if _, exists := wc.dirtySet[connID]; !exists {
		wc.dirty = append(wc.dirty, connID)
		wc.dirtySet[connID] = struct{}{}
	}
	wc.mu.Unlock()
}

func (wc *writeCoalescer) shouldFlush(totalCount int) bool {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	return totalCount >= coalesceFlushCount || time.Since(wc.lastFlush) >= coalesceFlushInterval
}

// flush swap 出 dirty-set，然后逐个调 conn.FlushCoalesced（IO 无锁）。
func (wc *writeCoalescer) flush(cm *ConnectionManager) int64 {
	wc.mu.Lock()
	if len(wc.dirty) == 0 {
		wc.mu.Unlock()
		return 0
	}
	dirty := wc.dirty
	wc.dirty = make([]string, 0, cap(dirty))
	wc.dirtySet = make(map[string]struct{}, cap(dirty))
	wc.lastFlush = time.Now()
	wc.mu.Unlock()

	var pushed int64
	for _, connID := range dirty {
		conn := cm.GetConnection(connID)
		if conn == nil {
			continue
		}
		pushed += conn.FlushCoalesced()
		if conn.hasCoalesced() {
			wc.markDirty(connID)
		}
	}
	return pushed
}

// ShardedWriteCoalescer 将 dirty-set 按连接 ID 分片，
// 每个分片独立加锁，减少高频 addMulti 下的锁竞争。
type ShardedWriteCoalescer struct {
	shards  []*writeCoalescer
	shardN  uint32
	cm      *ConnectionManager
	stopCh  chan struct{}
	wg      sync.WaitGroup
	flushCh chan string
}

// NewShardedWriteCoalescer 创建分片写合并器并启动后台 flush 循环。
func NewShardedWriteCoalescer(cm *ConnectionManager, shardCount int) *ShardedWriteCoalescer {
	if shardCount <= 0 {
		shardCount = 16
	}
	sw := &ShardedWriteCoalescer{
		shards:  make([]*writeCoalescer, shardCount),
		shardN:  uint32(shardCount),
		cm:      cm,
		stopCh:  make(chan struct{}),
		flushCh: make(chan string, shardCount*64),
	}
	for i := range shardCount {
		sw.shards[i] = newWriteCoalescer()
	}
	publishValveShare(cm) // 首轮前先有份额（零值回退每连接上限，见 reserveWrite）
	sw.wg.Go(sw.flushLoop)
	return sw
}

// publishValveShare 按活跃连接数发布全局安全阀的单连接公平份额：
// share = 全局上限 / 活跃连接数（夹在每连接上限内）。阀触发时只约束
// 超过份额的连接，份额以下的健康连接不受慢连接囤积影响。
func publishValveShare(cm *ConnectionManager) {
	active := int64(cm.GetConnectionCount())
	if active < 1 {
		active = 1
	}
	share := maxGlobalPendingWrite / active
	if share > maxConnPendingWrite {
		share = maxConnPendingWrite
	}
	pendingValveShare.Store(share)
}

func (sw *ShardedWriteCoalescer) getShard(connID string) *writeCoalescer {
	return sw.shards[uhash.FNV1a32(connID)%sw.shardN]
}

// AddMulti 将消息追加到连接的 coalescing buffer，并将连接标记为 dirty。
func (sw *ShardedWriteCoalescer) AddMulti(connID string, payload []byte, conn *Connection) bool {
	added, wake := sw.getShard(connID).addMulti(connID, payload, conn)
	if wake {
		select {
		case sw.flushCh <- connID:
		default:
			// 通道满时由定时扫描处理，连接已经标脏。
		}
	}
	return added
}

// flushLoop 定时刷新所有分片的 dirty-set。
func (sw *ShardedWriteCoalescer) flushLoop() {
	ticker := time.NewTicker(coalesceFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case connID := <-sw.flushCh:
			if conn := sw.cm.GetConnection(connID); conn != nil {
				conn.flushCoalesced(true)
			}
		case <-sw.stopCh:
			for _, s := range sw.shards {
				s.flush(sw.cm)
			}
			return
		case <-ticker.C:
			publishValveShare(sw.cm) // 份额随活跃连接数变化刷新（每轮一次，O(1)）
			// 统计所有分片的总 dirty 数量，决定是否需要 flush
			totalDirty := 0
			for _, s := range sw.shards {
				s.mu.Lock()
				totalDirty += len(s.dirty)
				s.mu.Unlock()
			}
			if totalDirty > 0 {
				for _, s := range sw.shards {
					if s.shouldFlush(totalDirty) {
						s.flush(sw.cm)
					}
				}
			}
		}
	}
}

// Stop 停止 flush 循环并执行最终刷新。
func (sw *ShardedWriteCoalescer) Stop() {
	close(sw.stopCh)
	sw.wg.Wait()
}
