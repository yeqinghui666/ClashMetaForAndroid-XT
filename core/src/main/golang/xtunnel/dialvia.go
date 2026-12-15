package xtunnel

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	mlog "github.com/metacubex/mihomo/log"
)

// CMFA-XT: 百度中转（可选）。
//
// 参考 X-Tunnel-CN-BaiDu：中转就是标准 HTTPS 代理，无认证、无私有协议 ——
// TLS 连 cloudnproxy.baidu.com:443，发一条 `CONNECT <target> HTTP/1.1`，
// 读到 200 之后就是透明字节流。所以不需要塞一个 baidu 二进制进来。
//
// 配置：xtunnel.via: cloudnproxy.baidu.com:443（留空 = 直连，行为不变）
// 拨号失败自动回退直连：实测百度中转约 22% 的连接会 503。
const (
	viaUserAgent   = "okhttp/3.11.0 Dalvik/2.1.0 (Linux; Build/QQ3A.200805.001)"
	viaDialTimeout = 5 * time.Second
)

// viaConn 把 CONNECT 响应之后仍留在 bufio 里的字节接回连接。
// 少了这层，websocket 握手会丢首包。
type viaConn struct {
	net.Conn
	br *bufio.Reader
}

func (c *viaConn) Read(p []byte) (int, error) { return c.br.Read(p) }

// dialVia 通过 HTTPS 代理建立到 target 的隧道。via / target 均为 host:port。
func dialVia(via, target string) (net.Conn, error) {
	return dialViaTLS(via, target, nil)
}

// dialViaTLS 的 base 仅供测试注入（跳过自签证书校验）；生产传 nil。
func dialViaTLS(via, target string, base *tls.Config) (net.Conn, error) {
	viaHost, viaPort, err := net.SplitHostPort(via)
	if err != nil {
		return nil, fmt.Errorf("via 需为 host:port: %q", via)
	}

	// 必须自己解析：直接交给 mihomo dialer 会走 respect-rules 的代理 DNS → 死锁，
	// 原因见 dnsbootstrap.go。
	ips, err := lookupServerHost(viaHost)
	if err != nil || len(ips) == 0 {
		if net.ParseIP(viaHost) != nil {
			ips = []string{viaHost}
		} else {
			return nil, fmt.Errorf("解析 via 主机 %s 失败: %w", viaHost, err)
		}
	}

	var lastErr error
	for _, ip := range ips {
		conn, err := dialViaIP(ip, viaPort, viaHost, target, base)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}

	invalidateServerHost(viaHost)

	return nil, lastErr
}

// dialViaAddr 处理 ip 留空的情况：address 里的 host 可能是域名，
// 先按 bootstrap DNS 解析成 IP，再逐个经中转尝试。
func dialViaAddr(via, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if net.ParseIP(host) != nil {
		return dialVia(via, address)
	}

	ips, err := lookupServerHost(host)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("解析 %s 失败: %w", host, err)
	}

	var lastErr error
	for _, ip := range ips {
		conn, err := dialVia(via, net.JoinHostPort(ip, port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}

	return nil, lastErr
}

func dialViaIP(ip, port, serverName, target string, base *tls.Config) (net.Conn, error) {
	raw, err := dialOut("tcp", net.JoinHostPort(ip, port))
	if err != nil {
		return nil, err
	}

	tlsCfg := &tls.Config{
		ServerName: serverName,
		MinVersion: tls.VersionTLS12,
	}
	if base != nil {
		tlsCfg = base.Clone()
		tlsCfg.ServerName = serverName
	}

	tlsConn := tls.Client(raw, tlsCfg)

	if err := tlsConn.SetDeadline(time.Now().Add(viaDialTimeout)); err != nil {
		_ = raw.Close()

		return nil, err
	}
	if err := tlsConn.Handshake(); err != nil {
		_ = raw.Close()

		return nil, err
	}

	return connectViaTLS(tlsConn, target)
}

// connectViaTLS 在已握手的 TLS 连接上发 CONNECT 并读完响应头。
func connectViaTLS(conn *tls.Conn, target string) (net.Conn, error) {
	if _, err := fmt.Fprintf(conn,
		"CONNECT %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: %s\r\nProxy-Connection: keep-alive\r\n\r\n",
		target, target, viaUserAgent,
	); err != nil {
		_ = conn.Close()

		return nil, err
	}

	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()

		return nil, err
	}

	// 吃掉剩余响应头，直到空行
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()

			return nil, err
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}

	if !isConnectOK(status) {
		_ = conn.Close()

		return nil, fmt.Errorf("via CONNECT 被拒: %s", strings.TrimSpace(status))
	}

	// 握手阶段的 deadline 必须清掉，否则后续长连接会在 5 秒后全部读超时。
	_ = conn.SetDeadline(time.Time{})

	return &viaConn{Conn: conn, br: br}, nil
}

func isConnectOK(statusLine string) bool {
	fields := strings.Fields(statusLine)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return false
	}

	return fields[1] == "200"
}

var (
	viaWarnMu   sync.Mutex
	viaWarnLast time.Time
)

// warnViaFailure 限制日志频率：百度中转 22% 会 503，每个通道重连都打会刷屏。
func warnViaFailure(target string, err error) {
	viaWarnMu.Lock()
	defer viaWarnMu.Unlock()

	if time.Since(viaWarnLast) < time.Minute {
		return
	}
	viaWarnLast = time.Now()

	mlog.Warnln("[XT] 百度中转失败，回退直连 %s: %s", target, err.Error())
}
