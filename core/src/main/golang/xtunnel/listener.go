package xtunnel

import (
	"net"
	"sync"
	"time"

	"github.com/metacubex/mihomo/log"
)

const handshakeTimeout = 10 * time.Second

var (
	ln   net.Listener
	lnMu sync.Mutex
	done chan struct{}
)

// listen 在 addr 上启动 socks5 监听。
func listen(addr string) error {
	lnMu.Lock()
	defer lnMu.Unlock()

	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	ln = l
	done = make(chan struct{})

	log.Infoln("[XT] socks5 listening on %s", addr)

	go acceptLoop(l, done)

	return nil
}

func closeListener() {
	lnMu.Lock()
	defer lnMu.Unlock()

	if ln == nil {
		return
	}

	close(done)
	_ = ln.Close()

	ln = nil
	done = nil

	log.Infoln("[XT] socks5 listener closed")
}

func acceptLoop(l net.Listener, done chan struct{}) {
	for {
		conn, err := l.Accept()
		if err != nil {
			select {
			case <-done:
				return
			default:
				log.Warnln("[XT] accept: %s", err.Error())
				return
			}
		}

		go handleConn(conn)
	}
}

// handleConn 目前只做占位：读一次并关闭。
// 后续替换为 SOCKS5 握手 + 隧道拨号。
func handleConn(conn net.Conn) {
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))

	buf := make([]byte, 512)
	if _, err := conn.Read(buf); err != nil {
		return
	}

	// SOCKS5 版本不匹配时按规范直接断开
	if buf[0] != 0x05 {
		return
	}

	// 尚未接入隧道后端，回一个「命令不支持」
	_, _ = conn.Write([]byte{0x05, 0x07, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
}
