// Package xtunnel 把 X-Tunnel 客户端内嵌进 CMFA。
//
// 设计要点：
//   - 只做「进程内本地 socks5」，TUN、分流、DNS 全部交给 mihomo
//   - 不注册 mihomo 的 outbound adapter，因此 mihomo submodule 一行都不用改
//   - 由 native/config 层在加载配置时调用 Start，把本地 socks5 注入成普通节点
package xtunnel

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	mlog "github.com/metacubex/mihomo/log"
)

// Config 对应配置里的 xtunnel: 块。
//
//	xtunnel:
//	  server: wss://example.com:443/path
//	  token: xxxxx
//	  ip: 1.2.3.4,5.6.7.8
//	  connections: 1
//	  port: 30000
//	  block: 443
//	  probe: ["192.168.168.9:7890", "10.0.0.6:7890"]
//
// CMFA-XT: Probe 是「网关探测」地址列表。任一可达时不启动隧道（省电），
// 全部不可达时才拉起；运行中也会周期复查，网关恢复即自动挂起。
type Config struct {
	Server      string   `yaml:"server" json:"server"`
	Token       string   `yaml:"token" json:"token"`
	IPs         string   `yaml:"ip" json:"ip"`
	Via         string   `yaml:"via" json:"via"` // CMFA-XT: 可选 HTTPS CONNECT 中转，如 cloudnproxy.baidu.com:443
	Connections int      `yaml:"connections" json:"connections"`
	Port        int      `yaml:"port" json:"port"`
	Block       string   `yaml:"block" json:"block"`
	Fallback    bool     `yaml:"fallback" json:"fallback"`
	Insecure    bool     `yaml:"insecure" json:"insecure"`
	Probe       []string `yaml:"probe" json:"probe"`
}

// ProxyName 是注入到 mihomo 配置里的节点名。
const ProxyName = "XT"

const (
	defaultPort        = 30000
	defaultConnections = 1
)

type instance struct {
	cfg  Config
	addr string
	ln   net.Listener
	done chan struct{}
}

var (
	mu   sync.Mutex
	inst *instance

	// CMFA-XT: 网关探测状态
	lastCfg   *Config       // 最近一次生效的配置，供监控按需重启
	probeStop chan struct{} // 非 nil 表示探测监控在运行
)

// CMFA-XT: 探测节奏。15 秒一次 TCP 握手，开销可忽略；
// 超时给 800ms，两个地址最坏 1.6 秒，且只在后台 goroutine 里跑，不阻塞配置加载。
const (
	probeInterval = 15 * time.Second
	probeTimeout  = 800 * time.Millisecond
)

// CMFA-XT: 连续多少次不可达才拉起隧道。3 次 = 45 秒，用来过滤 WiFi 切换、
// 电梯、地铁等瞬时抖动，避免一次失联就重建整条隧道。
const probeFailThreshold = 3

// Normalize 补默认值并做基本校验。
func (c *Config) Normalize() error {
	c.Server = strings.TrimSpace(c.Server)
	c.Token = strings.TrimSpace(c.Token)
	c.Via = strings.TrimSpace(c.Via)

	if c.Server == "" {
		return fmt.Errorf("xtunnel: server 不能为空")
	}
	if !strings.HasPrefix(c.Server, "wss://") && !strings.HasPrefix(c.Server, "ws://") {
		return fmt.Errorf("xtunnel: server 必须以 ws:// 或 wss:// 开头，当前为 %q", c.Server)
	}
	if c.Token == "" {
		return fmt.Errorf("xtunnel: token 不能为空")
	}
	if c.Port == 0 {
		c.Port = defaultPort
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("xtunnel: port 非法: %d", c.Port)
	}
	if c.Connections <= 0 {
		c.Connections = defaultConnections
	}

	// CMFA-XT: via 允许只写域名，缺省端口补 443（百度中转走 TLS）。
	if c.Via != "" {
		if _, _, err := net.SplitHostPort(c.Via); err != nil {
			c.Via = net.JoinHostPort(c.Via, "443")
		}
	}

	return nil
}

// Start 按配置启动隧道并监听本地 socks5。
// 重复调用且配置未变时直接返回，配置变化则重启。
//
// CMFA-XT: 配置了 probe 时，任一网关可达就不启动隧道，只挂一个后台监控；
// 监控发现网关全部断开才拉起隧道，网关恢复后再次挂起。这样在家庭/办公
// 网络下隧道完全不跑，省掉每通道每 2 秒一次的 RTT 探测开销。
func Start(c Config) error {
	if err := c.Normalize(); err != nil {
		return err
	}

	mu.Lock()
	defer mu.Unlock()

	if inst != nil && sameConfig(inst.cfg, c) {
		return nil
	}
	if lastCfg != nil && sameConfig(*lastCfg, c) && probeStop != nil {
		return nil
	}

	// 配置变化：先回收旧的隧道与监控
	stopLocked()
	stopProbeLocked()

	cfg := c
	lastCfg = &cfg

	// 有 probe 就交给后台判断，绝不阻塞配置加载路径
	if len(cfg.Probe) > 0 {
		startProbeLocked()
		mlog.Infoln("[XT] 已启用网关探测，隧道按需启动")
		return nil
	}

	return startLocked(cfg)
}

// startLocked 是 Start 的主体，调用方必须已持有 mu。
func startLocked(c Config) error {
	// 全局参数（client.go 依赖这些包级变量）
	token = c.Token
	ips = c.IPs
	viaAddr = c.Via
	ipStrategy = parseIPStrategy(ips)
	connectionNum = c.Connections
	fallback = c.Fallback
	insecure = c.Insecure
	udpBlockPorts = parsePortSet(c.Block)

	// wss 需要先取 ECH 公钥。这里放到后台做，绝不能阻塞配置加载：
	// 配置加载跑在 CMFA 的主加载路径上，DNS 不通时同步等待会卡死整个 App。
	// 没取到也没关系，拨号阶段 buildUnifiedTLSConfig 失败会自动 refreshECH 重试。
	if strings.HasPrefix(c.Server, "wss://") && !fallback {
		go func() {
			if err := prepareECHWithin(30 * time.Second); err != nil {
				mlog.Warnln("[XT] 预取 ECH 失败（拨号时会重试）: %s", err.Error())
				return
			}
			mlog.Infoln("[XT] ECH config 就绪")
		}()
	}

	clientID = uuid.NewString()
	mlog.Infoln("[XT] client id: %s", clientID)

	pool := NewECHPool(c.Server, c.Connections, splitNonEmpty(c.IPs), clientID)
	pool.Start()

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(c.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		// 端口占用时把刚拉起的连接池一并回收，避免半启动状态泄漏
		pool.Close()

		return fmt.Errorf("xtunnel: 监听 %s 失败: %w", addr, err)
	}

	done := make(chan struct{})
	inst = &instance{cfg: c, addr: addr, ln: ln, done: done}
	echPool = pool

	go acceptLoop(ln, done, &ProxyConfig{Host: addr})

	mlog.Infoln("[XT] socks5 listening on %s", addr)

	return nil
}

// Stop 停止监听并释放端口。
func Stop() {
	mu.Lock()
	defer mu.Unlock()

	stopLocked()
	// CMFA-XT: 监控必须一起停，否则停掉服务后它还会把隧道重新拉起来
	stopProbeLocked()
	lastCfg = nil
}

func stopLocked() {
	if inst == nil {
		return
	}

	close(inst.done)
	_ = inst.ln.Close()
	inst = nil

	// 关键：关闭连接池，否则所有通道 goroutine 会一直重连，
	// 切换配置后表现为持续耗电 + goroutine 泄漏。
	if echPool != nil {
		echPool.Close()
		echPool = nil
	}

	mlog.Infoln("[XT] stopped")
}

// ==================== CMFA-XT: 网关探测与按需启停 ====================

// stopProbeLocked 停掉探测监控，调用方必须已持有 mu。
func stopProbeLocked() {
	if probeStop != nil {
		close(probeStop)
		probeStop = nil
	}
}

// startProbeLocked 启动探测监控，调用方必须已持有 mu。
func startProbeLocked() {
	if probeStop != nil {
		return
	}

	stop := make(chan struct{})
	probeStop = stop

	go probeLoop(stop)
}

// probeLoop 周期检查网关可达性，据此启停隧道。
//
// 判定规则（按顺序）：
//  1. canDial() 为假（飞行模式 / 无网络 / Doze）→ 挂起隧道，不探测、不拨号
//  2. 任一网关可达 + 隧道在跑            → 挂起隧道（省电）
//  3. 全部网关连续 probeFailThreshold 次不可达 + 隧道停着 → 拉起隧道（出门场景）
//
// 第一次判定立即执行，不等 ticker，避免刚启动时长时间没有出口。
//
// CMFA-XT: 网络 I/O 一律在锁外执行，避免 1.6 秒的探测阻塞 Start/Stop。
func probeLoop(stop <-chan struct{}) {
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()

	failStreak := 0
	paused := false

	for {
		mu.Lock()
		cfg := lastCfg
		if cfg == nil {
			mu.Unlock()
			return
		}
		probe := append([]string(nil), cfg.Probe...)
		mu.Unlock()

		// 闸门：无网络或 Doze 时整条链路都不该动
		if !canDial() {
			mu.Lock()
			if inst != nil {
				stopLocked()
			}
			mu.Unlock()

			if !paused {
				mlog.Infoln("[XT] %s，暂停探测与拨号", idleReason())
				paused = true
			}
			failStreak = 0

			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			continue
		}

		if paused {
			mlog.Infoln("[XT] 网络恢复，重新评估网关")
			paused = false
		}

		reachable := anyReachable(probe, probeTimeout)

		mu.Lock()
		running := inst != nil

		switch {
		case reachable:
			failStreak = 0
			if running {
				stopLocked()
				mlog.Infoln("[XT] 网关可达，隧道已挂起（省电）")
			}
		case !running:
			failStreak++
			if failStreak >= probeFailThreshold {
				if err := startLocked(*cfg); err != nil {
					mlog.Errorln("[XT] 网关不可达但隧道启动失败: %s", err.Error())
				} else {
					mlog.Infoln("[XT] 网关连续 %d 次不可达，隧道已启动", failStreak)
				}
			}
		}
		mu.Unlock()

		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}

// anyReachable 只要有一个地址 TCP 能连上就返回 true。
func anyReachable(addrs []string, timeout time.Duration) bool {
	for _, addr := range addrs {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}

		conn, err := net.DialTimeout("tcp", addr, timeout)
		if err != nil {
			continue
		}

		_ = conn.Close()

		return true
	}

	return false
}

// sameConfig 比较两份配置是否等价。
// Config 含 slice 字段不能直接用 ==，这里只比实际会生效的字段。
func sameConfig(a, b Config) bool {
	if a.Server != b.Server || a.Token != b.Token || a.IPs != b.IPs ||
		a.Via != b.Via ||
		a.Connections != b.Connections || a.Port != b.Port || a.Block != b.Block ||
		a.Fallback != b.Fallback || a.Insecure != b.Insecure ||
		len(a.Probe) != len(b.Probe) {
		return false
	}

	for i := range a.Probe {
		if a.Probe[i] != b.Probe[i] {
			return false
		}
	}

	return true
}

// ConfiguredPort 返回配置里的 socks5 端口。
// 与 LocalPort 的区别：隧道未启动（网关可达被挂起）时也能拿到端口，
// 让配置层仍能注入占位节点，避免策略组引用 XT 时报 "proxy XT not found"。
func ConfiguredPort() int {
	mu.Lock()
	defer mu.Unlock()

	if inst != nil {
		return inst.cfg.Port
	}
	if lastCfg != nil {
		return lastCfg.Port
	}

	return 0
}

// IsRunning 供配置层判断是否需要注入节点。
func IsRunning() bool {
	mu.Lock()
	defer mu.Unlock()

	return inst != nil
}

// LocalAddr 返回本地 socks5 监听地址，形如 127.0.0.1:30000。
func LocalAddr() string {
	mu.Lock()
	defer mu.Unlock()

	if inst == nil {
		return ""
	}

	return inst.addr
}

// LocalPort 返回本地 socks5 端口，未启动时返回 0。
func LocalPort() int {
	mu.Lock()
	defer mu.Unlock()

	if inst == nil {
		return 0
	}

	return inst.cfg.Port
}

func acceptLoop(l net.Listener, done <-chan struct{}, cfgp *ProxyConfig) {
	for {
		c, err := l.Accept()
		if err != nil {
			select {
			case <-done:
				return
			default:
				mlog.Warnln("[XT] accept: %s", err.Error())
				return
			}
		}

		go handleSOCKS5(c, cfgp)
	}
}

// parsePortSet 解析 "443,8443" 形式的端口列表。
func parsePortSet(s string) map[int]struct{} {
	if strings.TrimSpace(s) == "" {
		return nil
	}

	out := make(map[int]struct{})
	for _, part := range strings.Split(s, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		var port int
		if _, err := fmt.Sscanf(p, "%d", &port); err != nil {
			continue
		}
		if port > 0 && port < 65536 {
			out[port] = struct{}{}
		}
	}

	return out
}

// splitNonEmpty 拆分逗号分隔的 IP 列表，去掉空白项。
func splitNonEmpty(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}

	var out []string
	for _, part := range strings.Split(s, ",") {
		p := strings.TrimSpace(part)
		if p != "" {
			out = append(out, p)
		}
	}

	return out
}
