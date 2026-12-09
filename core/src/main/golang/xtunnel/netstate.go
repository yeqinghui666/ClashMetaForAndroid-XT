package xtunnel

import (
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// CMFA-XT: 网络状态闸门。
//
// 背景：probeLoop 只按「网关是否可达」启停隧道。飞行模式或 Doze 下网关必然
// 不可达，会被误判成「出门了」，于是拉起隧道、反复拨号失败，形成空转。
//
// 这里维护两个由 native 层（ConnectivityManager / PowerManager）推送的状态，
// probeLoop 与通道重连都先过 canDial()，不可拨号时直接暂停。

var (
	netKnown     atomic.Bool // native 层是否推送过状态
	netAvailable atomic.Bool // 存在可用（INTERNET）网络
	deviceIdle   atomic.Bool // 设备处于 Doze 深度空闲
)

// SetNetState 由 native 层调用，推送当前网络状态。
//
//	available: ConnectivityManager 认为存在可用网络（非 VPN、带 INTERNET 能力）
//	idle:      PowerManager.isDeviceIdleMode()，即进入 Doze
func SetNetState(available, idle bool) {
	netAvailable.Store(available)
	deviceIdle.Store(idle)
	netKnown.Store(true)
}

// canDial 判断当前是否适合发起探测与拨号。
//
// 无网络（含飞行模式）或 Doze 时返回 false，调用方应暂停而不是重试。
func canDial() bool {
	if deviceIdle.Load() {
		return false
	}
	if netKnown.Load() {
		return netAvailable.Load()
	}

	// native 层尚未推送时，退回接口探测，避免启动初期误判
	return hasUsableNetwork()
}

// idleReason 给日志用，区分「没网」和「Doze」。
func idleReason() string {
	if deviceIdle.Load() {
		return "设备深度空闲 (Doze)"
	}

	return "无可用网络"
}

var (
	netCacheMu  sync.Mutex
	netCacheAt  time.Time
	netCacheVal bool
)

const netCacheTTL = 3 * time.Second

// hasUsableNetwork 枚举接口，判断是否存在可拨号的物理网络。
// 排除 loopback、VPN 自身（tun/utun/clash）与 link-local 地址。
func hasUsableNetwork() bool {
	netCacheMu.Lock()
	defer netCacheMu.Unlock()

	if !netCacheAt.IsZero() && time.Since(netCacheAt) < netCacheTTL {
		return netCacheVal
	}

	netCacheVal = detectUsableNetwork()
	netCacheAt = time.Now()

	return netCacheVal
}

func detectUsableNetwork() bool {
	ifaces, err := net.Interfaces()
	if err != nil {
		// 枚举失败时不要阻断，交给拨号阶段报错
		return true
	}

	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		if isTunnelInterface(ifi.Name) {
			continue
		}

		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}

		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}

			ip := ipnet.IP
			if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() {
				continue
			}

			return true
		}
	}

	return false
}

func isTunnelInterface(name string) bool {
	switch {
	case strings.HasPrefix(name, "tun"), strings.HasPrefix(name, "utun"):
		return true
	case strings.HasPrefix(name, "clash"), strings.HasPrefix(name, "xtun"):
		return true
	}

	return false
}
