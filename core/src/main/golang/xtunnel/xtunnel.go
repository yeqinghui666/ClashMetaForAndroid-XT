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
type Config struct {
	Server      string `yaml:"server" json:"server"`
	Token       string `yaml:"token" json:"token"`
	IPs         string `yaml:"ip" json:"ip"`
	Connections int    `yaml:"connections" json:"connections"`
	Port        int    `yaml:"port" json:"port"`
	Block       string `yaml:"block" json:"block"`
	Fallback    bool   `yaml:"fallback" json:"fallback"`
	Insecure    bool   `yaml:"insecure" json:"insecure"`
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
)

// Normalize 补默认值并做基本校验。
func (c *Config) Normalize() error {
	c.Server = strings.TrimSpace(c.Server)
	c.Token = strings.TrimSpace(c.Token)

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

	return nil
}

// Start 按配置启动隧道并监听本地 socks5。
// 重复调用且配置未变时直接返回，配置变化则重启。
func Start(c Config) error {
	if err := c.Normalize(); err != nil {
		return err
	}

	mu.Lock()
	defer mu.Unlock()

	if inst != nil && inst.cfg == c {
		return nil
	}
	if inst != nil {
		stopLocked()
	}

	// 全局参数（client.go 依赖这些包级变量）
	token = c.Token
	ips = c.IPs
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
