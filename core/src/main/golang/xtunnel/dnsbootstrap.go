package xtunnel

import (
	"context"
	"net"
	"strings"
	"sync"
	"time"

	mdialer "github.com/metacubex/mihomo/component/dialer"
	mlog "github.com/metacubex/mihomo/log"
)

// CMFA-XT: 隧道自己的服务器域名必须用「直连 + 明文 DNS」解析。
//
// 为什么不能直接用 mihomo 的 dialer 默认解析器（ProxyServerHostResolver）：
// 它走 mihomo 自己的 DNS，而配置里 dns.respect-rules 会把境外域名交给代理去解析，
// 那个代理正是本隧道 → 隧道等 DNS、DNS 等隧道，死锁。
// 症状就是通道建好又断、之后一直 "dns resolve failed: context deadline exceeded"。
//
// 所以这里用一个独立的解析路径：socket 经过 mihomo dialer（拿到 VpnService.protect，
// 绕过 TUN），但 DNS 服务器写成裸 IP，不依赖任何解析，直接问运营商/公共 DNS。
// 这样既打破了循环，又能拿到「当前网络下合适的」Cloudflare 边缘 IP ——
// 比在配置里写死 IP 更可靠（写死的 IP 换网络后可能落到被 CF 限制的边缘，
// 表现为 403 + error code 1034 / websocket: bad handshake）。

const (
	resolveTimeout = 4 * time.Second
	resolveTTL     = 5 * time.Minute
)

// 裸 IP 的 bootstrap DNS，按顺序尝试。前两个在国内可达性好。
var bootstrapDNS = []string{
	"223.5.5.5:53",
	"119.29.29.29:53",
	"1.1.1.1:53",
}

type dnsCacheEntry struct {
	ips     []string
	expires time.Time
}

var (
	dnsCacheMu sync.Mutex
	dnsCache   = make(map[string]dnsCacheEntry)
)

// lookupServerHost 解析隧道服务器域名，带进程内缓存。
func lookupServerHost(host string) ([]string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, nil
	}
	if net.ParseIP(host) != nil {
		return []string{host}, nil
	}

	dnsCacheMu.Lock()
	if e, ok := dnsCache[host]; ok && time.Now().Before(e.expires) {
		ips := e.ips
		dnsCacheMu.Unlock()

		return ips, nil
	}
	dnsCacheMu.Unlock()

	ips, err := bootstrapLookup(host)
	if err != nil {
		return nil, err
	}

	dnsCacheMu.Lock()
	dnsCache[host] = dnsCacheEntry{ips: ips, expires: time.Now().Add(resolveTTL)}
	dnsCacheMu.Unlock()

	mlog.Infoln("[XT] 解析 %s -> %s", host, strings.Join(ips, ","))

	return ips, nil
}

// invalidateServerHost 在拨号全部失败后清掉缓存，下次强制重新解析
// （IP 可能已被 Cloudflare 轮换或当前网络已不可达）。
func invalidateServerHost(host string) {
	dnsCacheMu.Lock()
	delete(dnsCache, strings.TrimSpace(host))
	dnsCacheMu.Unlock()
}

// bootstrapLookup 依次问 bootstrapDNS，拿到第一个成功的答案。
func bootstrapLookup(host string) ([]string, error) {
	var lastErr error

	for _, server := range bootstrapDNS {
		srv := server

		r := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				// 走 mihomo dialer：socket 被 protect，不会落回 TUN。
				return mdialer.DialContext(ctx, "udp", srv)
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), resolveTimeout)
		addrs, err := r.LookupHost(ctx, host)
		cancel()

		if err == nil && len(addrs) > 0 {
			return orderIPs(addrs), nil
		}
		if err != nil {
			lastErr = err
		}
	}

	if lastErr == nil {
		lastErr = &net.DNSError{Err: "no bootstrap dns answered", Name: host, IsTimeout: true}
	}

	return nil, lastErr
}

// orderIPs 把 IPv4 排前面。国内网络下 IPv6 到境外边缘的可达性不如 IPv4 稳定，
// 先试 v4，失败再试 v6。
func orderIPs(addrs []string) []string {
	v4 := make([]string, 0, len(addrs))
	v6 := make([]string, 0, len(addrs))

	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			v4 = append(v4, a)
		} else {
			v6 = append(v6, a)
		}
	}

	return append(v4, v6...)
}

// dialServerAddr 是隧道出站拨号的统一入口：
// address 里的 host 是 IP 就直接拨，是域名就先自己解析再按序拨。
func dialServerAddr(network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return dialOut(network, address)
	}

	if net.ParseIP(host) != nil {
		return dialOut(network, address)
	}

	ips, err := lookupServerHost(host)
	if err != nil {
		// 解析不出来时退回系统解析路径，至少不额外制造失败。
		return dialOut(network, address)
	}

	var lastErr error
	for _, ip := range ips {
		conn, err := dialOut(network, net.JoinHostPort(ip, port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}

	invalidateServerHost(host)

	return nil, lastErr
}
