package xtunnel

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	mlog "github.com/metacubex/mihomo/log"
)

// CMFA-XT: 百度中转（可选）。
//
// 参考 X-Tunnel-CN-BaiDu 的 baidu 二进制。它本质上是个 Squid 前置的 HTTP 代理：
// 明文 HTTP 连 cloudnproxy.baidu.com:443（注意端口是 443 但不走 TLS），
// 发一条 CONNECT 请求，读到 200 之后是透明字节流。
//
// 请求必须带两个特征头，否则 Squid 返回 403 ERR_ACCESS_DENIED：
//
//	Host: sptest.baidu.com
//	X-T5-Auth: 482857715
//
// User-Agent 也要伪装成百度 App（baiduboxapp/11.0.5.12）。
// 请求模板直接取自 baidu 二进制的字面量，见 X-Tunnel-CN-BaiDu。
//
// 配置：xtunnel.via: cloudnproxy.baidu.com:443（留空 = 直连，行为不变）
// 拨号失败自动回退直连：实测百度中转约 22% 的连接会 503。
const (
	viaUserAgent   = "okhttp/3.11.0 Dalvik/2.1.0 (Linux; Build/RKQ1.200826.002) baiduboxapp/11.0.5.12 (Baidu; P1 11)"
	viaAuth        = "482857715"
	viaHostHeader  = "sptest.baidu.com"
	viaDialTimeout = 5 * time.Second
)

// viaConn 把 CONNECT 响应之后仍留在 bufio 里的字节接回连接。
// 少了这层，websocket 握手会丢首包。
type viaConn struct {
	net.Conn
	br *bufio.Reader
}

func (c *viaConn) Read(p []byte) (int, error) { return c.br.Read(p) }

// dialVia 通过 HTTP 代理建立到 target 的隧道。via / target 均为 host:port。
func dialVia(via, target string) (net.Conn, error) {
	return dialViaDialer(via, target, dialOut)
}

// dialViaDialer 允许注入底层拨号器（测试用）；生产固定走 dialOut。
func dialViaDialer(via, target string, dial func(network, addr string) (net.Conn, error)) (net.Conn, error) {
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
		conn, err := dialViaIP(ip, viaPort, target, dial)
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

func dialViaIP(ip, port, target string, dial func(network, addr string) (net.Conn, error)) (net.Conn, error) {
	raw, err := dial("tcp", net.JoinHostPort(ip, port))
	if err != nil {
		return nil, err
	}

	// 明文 HTTP（对端是 Squid，不是 TLS）；握手阶段的 deadline 防止卡死。
	if err := raw.SetDeadline(time.Now().Add(viaDialTimeout)); err != nil {
		_ = raw.Close()

		return nil, err
	}

	return connectViaHTTP(raw, target)
}

// connectViaHTTP 在已建立的连接上发 CONNECT 并读完响应头。
func connectViaHTTP(conn net.Conn, target string) (net.Conn, error) {
	if _, err := fmt.Fprintf(conn,
		"CONNECT %s HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"X-T5-Auth: %s\r\n"+
			"User-Agent: %s\r\n"+
			"Proxy-Connection: keep-alive\r\n"+
			"Connection: keep-alive\r\n\r\n",
		target, viaHostHeader, viaAuth, viaUserAgent,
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
