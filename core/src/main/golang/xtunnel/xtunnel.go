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
	"strings"
	"sync"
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
func Start(cfg Config) error {
	if err := cfg.Normalize(); err != nil {
		return err
	}

	mu.Lock()
	defer mu.Unlock()

	if inst != nil && inst.cfg == cfg {
		return nil
	}
	if inst != nil {
		stopLocked()
	}

	addr := net.JoinHostPort("127.0.0.1", fmt.Sprintf("%d", cfg.Port))
	if err := listen(addr); err != nil {
		return fmt.Errorf("xtunnel: 监听 %s 失败: %w", addr, err)
	}

	inst = &instance{cfg: cfg, addr: addr}

	return nil
}

// Stop 停止隧道并释放端口。
func Stop() {
	mu.Lock()
	defer mu.Unlock()

	stopLocked()
}

func stopLocked() {
	if inst == nil {
		return
	}
	closeListener()
	inst = nil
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
