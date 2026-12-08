package dataplane

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/panjf2000/gnet/v2"
	"github.com/streasure/util/netutil"
	"github.com/streasure/util/panicutil"
	"github.com/streasure/util/tlog"
)

type ConnectionManager struct {
	ctx             context.Context
	connections     *shardedMap[*Connection] // 分片 map，按 connectionID 索引
	userConnections *shardedMap[string]      // 分片 map，按 userUUID → connectionID
	// accountConnections 按登录账号 accountId → 连接集合（KickAccounts 用）。
	// 同账号可同时登录不同逻辑服（多连接在线）：存单连接会互相覆盖，
	// 封禁时只踢中最新一条、漏踢其余。写仅登录/断连，读仅 Kick，互斥锁足够。
	accountMu          sync.Mutex
	accountConnections map[string]map[string]struct{}
	count              atomic.Int32
	stopCh             chan struct{}
	checkDone          chan struct{}
	checkStarted       atomic.Bool // StartConnectionChecker 是否已启动

	ipConnections map[string]int32 // IP → 当前连接数
	ipMu          sync.RWMutex

	maxConnections      atomic.Int32 // 网关最大总连接数，0=不限制
	maxConnectionsPerIP atomic.Int32 // 单 IP 最大连接数，0=不限制

	// onRemoveClose 管理器主动移除连接（空闲超时/关闭全部）前的回调，
	// 供上层发送离线通知等收尾；nil 表示无回调。幂等性由回调方保证。
	onRemoveClose func(*Connection)

	totalConnections   atomic.Int64
	activeConnections  atomic.Int64
	closedConnections  atomic.Int64
	connectionTimeouts atomic.Int64
}

var connectionIDCounter atomic.Uint64

// sessionGatewayID 会话 ID 中嵌入的网关身份（config serverID，与 etcd 注册
// instanceID 同一标识）。NewEngine 构造时 SetSessionGatewayID 设置一次，
// 之后本进程生成的所有 ID 均带该段——自描述 session ID（roadmap P3-1）。
var sessionGatewayID atomic.Value // string；零值 Load 返回 nil

// SetSessionGatewayID 设置会话 ID 嵌入的网关身份（网关构造时调用一次）。
func SetSessionGatewayID(id string) { sessionGatewayID.Store(id) }

// currentSessionGatewayID 返回当前嵌入的网关身份（未设置返回 ""）。
func currentSessionGatewayID() string {
	v, _ := sessionGatewayID.Load().(string)
	return v
}

// GenerateConnectionID 生成唯一的连接标识符。
// 格式为 conn_{gatewayID}_{UnixNano}_{counter}（gatewayID 见 SetSessionGatewayID；
// 未设置时退化为旧格式 conn_{UnixNano}_{counter}，测试/工具进程兼容）。
// counter 为进程内自增：跨网关的唯一性由 gatewayID 段保证——没有该段时，
// 两台网关在相同时钟读数下会发重号，logic 的 sessions 表会把消息送到错误网关。
func GenerateConnectionID() string {
	return formatSessionID(currentSessionGatewayID(), time.Now().UnixNano(), connectionIDCounter.Add(1))
}

// formatSessionID 拼装会话 ID：conn_[{gatewayID}_]{ts}_{counter}。
// gatewayID 段保证跨网关不重号（生成侧唯一消费方；解析见消费方仓）。
func formatSessionID(gatewayID string, ts int64, counter uint64) string {
	var b strings.Builder
	b.Grow(len(gatewayID) + 48)
	b.WriteString("conn_")
	if gatewayID != "" {
		b.WriteString(gatewayID)
		b.WriteByte('_')
	}
	b.WriteString(strconv.FormatInt(ts, 10))
	b.WriteByte('_')
	b.WriteString(strconv.FormatUint(counter, 10))
	return b.String()
}

// NewConnectionManager 创建新的连接管理器实例。
func NewConnectionManager(maxConn, maxConnPerIP int) *ConnectionManager {
	cm := &ConnectionManager{
		ctx:                context.Background(),
		connections:        newShardedMap[*Connection](),
		userConnections:    newShardedMap[string](),
		accountConnections: make(map[string]map[string]struct{}),
		ipConnections:      make(map[string]int32),
		stopCh:             make(chan struct{}),
		checkDone:          make(chan struct{}),
	}
	cm.maxConnections.Store(int32(maxConn))
	cm.maxConnectionsPerIP.Store(int32(maxConnPerIP))
	return cm
}

// UpdateLimits 运行时更新连接限制参数（热配置）。
func (cm *ConnectionManager) UpdateLimits(maxConn, maxConnPerIP int) {
	if maxConn >= 0 {
		cm.maxConnections.Store(int32(maxConn))
	}
	if maxConnPerIP >= 0 {
		cm.maxConnectionsPerIP.Store(int32(maxConnPerIP))
	}
	tlog.Info(cm.ctx, "connection manager limits updated maxConnections=%d maxConnectionsPerIP=%d",
		cm.maxConnections.Load(),
		cm.maxConnectionsPerIP.Load())
}

// CanAccept 检查是否允许接受新连接（总连接数 + 单 IP 连接数）。
func (cm *ConnectionManager) CanAccept(remoteIP string) bool {
	if max := int(cm.maxConnections.Load()); max > 0 && int(cm.count.Load()) >= max {
		return false
	}
	if maxPerIP := int(cm.maxConnectionsPerIP.Load()); maxPerIP > 0 && remoteIP != "" {
		cm.ipMu.RLock()
		ipCount := cm.ipConnections[remoteIP]
		cm.ipMu.RUnlock()
		if ipCount >= int32(maxPerIP) {
			return false
		}
	}
	return true
}

// MaxConnections 返回网关最大总连接数（0=不限制）。
func (cm *ConnectionManager) MaxConnections() int { return int(cm.maxConnections.Load()) }

// MaxConnectionsPerIP 返回单 IP 最大连接数（0=不限制）。
func (cm *ConnectionManager) MaxConnectionsPerIP() int { return int(cm.maxConnectionsPerIP.Load()) }

// incrementIP 增加指定 IP 的连接计数。
func (cm *ConnectionManager) incrementIP(remoteIP string) {
	if remoteIP == "" {
		return
	}
	cm.ipMu.Lock()
	cm.ipConnections[remoteIP]++
	cm.ipMu.Unlock()
}

// decrementIP 减少指定 IP 的连接计数，计数归零时删除条目。
func (cm *ConnectionManager) decrementIP(remoteIP string) {
	if remoteIP == "" {
		return
	}
	cm.ipMu.Lock()
	if n := cm.ipConnections[remoteIP]; n <= 1 {
		delete(cm.ipConnections, remoteIP)
	} else {
		cm.ipConnections[remoteIP] = n - 1
	}
	cm.ipMu.Unlock()
}

// GetIPConnectionCount 获取指定 IP 的当前连接数。
func (cm *ConnectionManager) GetIPConnectionCount(remoteIP string) int {
	cm.ipMu.RLock()
	defer cm.ipMu.RUnlock()
	return int(cm.ipConnections[remoteIP])
}

// AddConnection 添加新连接（TCP/WebSocket/UDP），生成唯一ID并建立映射关系。
// isWebSocket 标识协议类型（建连时绑定，后续只读）：true=WebSocket, false=TCP/UDP。
func (cm *ConnectionManager) AddConnection(conn gnet.Conn, userUUID string, isWebSocket bool) string {
	return cm.addConnection(conn, userUUID, isWebSocket)
}

// addConnection 内部实现：建连时绑定协议标识（isWebSocket），协议身份从此只读。
func (cm *ConnectionManager) addConnection(conn gnet.Conn, userUUID string, isWebSocket bool) string {
	connectionID := GenerateConnectionID()
	remoteAddr := ""
	if conn.RemoteAddr() != nil {
		remoteAddr = conn.RemoteAddr().String()
	}
	c := newConnection(connectionID, conn, userUUID, remoteAddr, isWebSocket)
	cm.connections.Store(connectionID, c)
	cm.userConnections.Store(userUUID, connectionID)
	cm.count.Add(1)
	cm.totalConnections.Add(1)
	cm.activeConnections.Add(1)
	// 追踪 IP 连接数
	remoteIP := netutil.Host(remoteAddr)
	cm.incrementIP(remoteIP)
	return connectionID
}

// UpdateConnectionIP 更换连接的对端 IP 并重键 per-IP 计数（反代 WS 握手解析
// XFF 后调用：decrement 代理 IP、increment 真实客户端 IP、覆盖 RemoteHost 缓存）。
// 连接不存在时 no-op。返回是否发生了实际变更。
func (cm *ConnectionManager) UpdateConnectionIP(connectionID, newIP string) bool {
	conn, ok := cm.connections.Load(connectionID)
	if !ok || newIP == "" {
		return false
	}
	oldIP := conn.RemoteHost()
	if oldIP == newIP {
		return false
	}
	cm.decrementIP(oldIP)
	cm.incrementIP(newIP)
	conn.SetRemoteHost(newIP)
	return true
}

// GetConnection 根据连接ID获取连接对象。
func (cm *ConnectionManager) GetConnection(connectionID string) *Connection {
	v, ok := cm.connections.Load(connectionID)
	if !ok {
		return nil
	}
	return v
}

// GetUserConnection 根据用户UUID获取关联的连接ID。
func (cm *ConnectionManager) GetUserConnection(userUUID string) (string, bool) {
	return cm.userConnections.Load(userUUID)
}

// RemoveConnection 移除连接并清理所有关联的映射关系。
// 幂等：connections 用 compare-and-delete，仅首个调用者执行计数/映射清理，避免并发双减。
func (cm *ConnectionManager) RemoveConnection(connectionID string) {
	conn, ok := cm.connections.Load(connectionID)
	if !ok {
		return
	}
	if !cm.connections.DeleteIf(connectionID, conn) {
		return // 已被并发调用移除
	}
	cm.userConnections.DeleteIf(conn.GetUserUUID(), connectionID)
	if accountID := conn.GetAccountID(); accountID != "" {
		cm.removeAccountConnection(accountID, connectionID)
	}
	// 追踪 IP 连接数
	remoteIP := netutil.Host(conn.GetRemoteAddr())
	cm.decrementIP(remoteIP)
	cm.count.Add(-1)
	cm.activeConnections.Add(-1)
	cm.closedConnections.Add(1)
}

// SetConnectionServerID 设置连接关联的服务器ID。
func (cm *ConnectionManager) SetConnectionServerID(connectionID, serverID string) {
	if conn := cm.GetConnection(connectionID); conn != nil {
		conn.SetServerID(serverID)
	}
}

// SetConnectionAccountID 登录成功后写入账号索引（accountId → 连接集合）。
// 同账号多连接（不同逻辑服同时在线）全部保留，封禁 KickAccounts 不漏踢。
func (cm *ConnectionManager) SetConnectionAccountID(connectionID, accountID string) {
	if accountID == "" {
		return
	}
	if conn := cm.GetConnection(connectionID); conn != nil {
		conn.SetAccountID(accountID)
		cm.accountMu.Lock()
		set := cm.accountConnections[accountID]
		if set == nil {
			set = make(map[string]struct{}, 1)
			cm.accountConnections[accountID] = set
		}
		set[connectionID] = struct{}{}
		cm.accountMu.Unlock()
	}
}

// removeAccountConnection 从账号索引移除一条连接；集合空时删除键。
func (cm *ConnectionManager) removeAccountConnection(accountID, connectionID string) {
	cm.accountMu.Lock()
	defer cm.accountMu.Unlock()
	set := cm.accountConnections[accountID]
	if set == nil {
		return
	}
	delete(set, connectionID)
	if len(set) == 0 {
		delete(cm.accountConnections, accountID)
	}
}

// SetConnectionLoginKey 登录成功后留存 loginKey（周期 BatchValidate 安全网用，无反向索引）。
func (cm *ConnectionManager) SetConnectionLoginKey(connectionID, loginKey string) {
	if loginKey == "" {
		return
	}
	if conn := cm.GetConnection(connectionID); conn != nil {
		conn.SetLoginKey(loginKey)
	}
}

// GetAccountConnections 根据登录账号返回全部关联连接ID（KickAccounts 本地索引）。
func (cm *ConnectionManager) GetAccountConnections(accountID string) []string {
	cm.accountMu.Lock()
	defer cm.accountMu.Unlock()
	set := cm.accountConnections[accountID]
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	return out
}

// UpdateConnectionUserUUID 更新连接关联的用户UUID，同步更新所有映射。
// 旧映射使用 compare-and-delete：仅当仍指向本连接时才删除。
func (cm *ConnectionManager) UpdateConnectionUserUUID(connectionID, userUUID string) {
	if conn := cm.GetConnection(connectionID); conn != nil {
		oldUUID := conn.GetUserUUID()
		conn.SetUserUUID(userUUID)
		cm.userConnections.DeleteIf(oldUUID, connectionID)
		cm.userConnections.Store(userUUID, connectionID)
	}
}

func (cm *ConnectionManager) GetConnectionCount() int {
	return int(cm.count.Load())
}

// StartConnectionChecker 启动空闲连接检查器，定期关闭超时的空闲连接。
func (cm *ConnectionManager) StartConnectionChecker(connIdleTimeout, connCheckInterval time.Duration) {
	if !cm.checkStarted.CompareAndSwap(false, true) {
		return // 已启动
	}
	panicutil.GoLoop(cm.ctx, "dataplane.checker", func() {
		ticker := time.NewTicker(connCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-cm.stopCh:
				// 仅正常退出路径关闭：GoLoop panic 重启不得二次 close
				close(cm.checkDone)
				return
			case <-ticker.C:
				cm.checkIdleConnections(connIdleTimeout)
			}
		}
	})
}

// SetOnRemoveClose 设置管理器主动移除连接前的回调（须在启动检查器/关闭前调用）。
func (cm *ConnectionManager) SetOnRemoveClose(fn func(*Connection)) {
	cm.onRemoveClose = fn
}

// checkIdleConnections 检查并关闭超时的空闲连接。
func (cm *ConnectionManager) checkIdleConnections(timeout time.Duration) {
	now := time.Now().UnixMilli()
	cm.connections.Range(func(key string, conn *Connection) bool {
		lastActive := conn.LastActive.Load()
		if now-lastActive > timeout.Milliseconds() {
			tlog.Debug(cm.ctx, "closing idle connection connectionID=%s", conn.ID())
			// 先回调（如离线通知）再关 socket/移除：OnClose 触发时 conn 可能已
			// 不在 map，跳过回调会造成离线通知丢失
			if cm.onRemoveClose != nil {
				cm.onRemoveClose(conn)
			}
			if conn.Conn != nil {
				conn.Conn.Close()
			}
			cm.RemoveConnection(conn.ID())
			cm.connectionTimeouts.Add(1)
		}
		return true
	})
}

// StopConnectionChecker 停止空闲连接检查器。
// 未调用 StartConnectionChecker 时不会阻塞（checkDone 未关闭）。
func (cm *ConnectionManager) StopConnectionChecker() {
	if !cm.checkStarted.Load() {
		return
	}
	select {
	case <-cm.stopCh:
	default:
		close(cm.stopCh)
	}
	<-cm.checkDone
}

// CloseAllConnections 关闭所有连接并清理资源。
func (cm *ConnectionManager) CloseAllConnections() {
	cm.connections.Range(func(key string, conn *Connection) bool {
		if cm.onRemoveClose != nil {
			cm.onRemoveClose(conn)
		}
		if conn.Conn != nil {
			conn.Conn.Close()
		}
		cm.RemoveConnection(conn.ID())
		return true
	})
}

// ForEach 遍历所有连接。回调返回 false 时终止遍历。
func (cm *ConnectionManager) ForEach(fn func(conn *Connection) bool) {
	cm.connections.Range(func(_ string, conn *Connection) bool {
		return fn(conn)
	})
}
