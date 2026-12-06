package xtunnel

import (
	stdlog "log"
	"strings"

	mlog "github.com/metacubex/mihomo/log"
)

// CMFA-XT: 把标准库 log 的输转接到 mihomo 日志。
//
// 背景：client.go 里大量 log.Printf（通道就绪 / 断开 / 连接失败）走的是 Go 标准
// 日志，在 Android App 进程里 fd 2 并不指向 logcat，也不会进 mihomo 的订阅通道，
// 结果就是「App 日志页看不到任何通道状态」——排查时无法区分「通道没建」和
// 「通道建了但没打日志」。
//
// 这里把 std log 的输出接到 mlog：
//   - 通道生命周期（就绪/断开/失败/认证失败）→ Info，日志页直接可见
//   - 每条连接的高频流水日志 → Debug，只有把 log-level 调成 debug 才显示，
//     避免正常浏览时把日志页刷屏
func init() {
	stdlog.SetFlags(0)
	stdlog.SetOutput(mlogWriter{})
}

type mlogWriter struct{}

func (mlogWriter) Write(p []byte) (int, error) {
	s := strings.TrimRight(string(p), "\r\n")
	if s == "" {
		return len(p), nil
	}

	if isLifecycleLog(s) {
		mlog.Infoln("%s", s)
	} else {
		mlog.Debugln("%s", s)
	}

	return len(p), nil
}

// isLifecycleLog 判断是否是通道状态变化这类「必须看见」的日志。
func isLifecycleLog(s string) bool {
	for _, kw := range []string{"就绪", "断开", "失败", "已停止", "认证失败"} {
		if strings.Contains(s, kw) {
			return true
		}
	}

	return false
}
