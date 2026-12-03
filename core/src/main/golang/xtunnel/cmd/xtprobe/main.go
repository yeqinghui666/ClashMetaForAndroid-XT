// xtprobe 是开发期的端到端自检工具：读 X-Tunnel 的 config.ini，直接在本机
// 跑内嵌客户端，然后经本地 socks5 访问一个目标，确认隧道真的通了。
//
// 用途：把「协议/服务端问题」和「Android 构建/打包问题」分开。手机上出问题时
// 先在 PC 上跑一遍这个，能立刻判断是不是隧道本身不通。
//
//	go run ./xtunnel/cmd/xtprobe -ini /path/to/config.ini -section Server0 -target www.baidu.com:80
package main

import (
	"bufio"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"cfa/xtunnel"
)

func main() {
	iniPath := flag.String("ini", "", "config.ini 路径（读取其中的 [ServerN] 段）")
	section := flag.String("section", "Server0", "要使用的段名")
	target := flag.String("target", "www.baidu.com:80", "经隧道访问的目标 host:port")
	wait := flag.Duration("wait", 45*time.Second, "等待隧道就绪的最长时间")
	flag.Parse()

	if *iniPath == "" {
		fmt.Fprintln(os.Stderr, "必须指定 -ini")
		os.Exit(2)
	}

	kv, err := readINISection(*iniPath, *section)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取配置失败: %v\n", err)
		os.Exit(1)
	}

	cfg := xtunnel.Config{
		Server:      kv["server"],
		Token:       kv["token"],
		IPs:         kv["ip"],
		Connections: atoiDefault(kv["connections"], 1),
		Port:        30000,
		Block:       kv["block"],
		Fallback:    kv["fallback"] == "1" || kv["fallback"] == "true",
		Insecure:    kv["insecure"] == "1" || kv["insecure"] == "true",
	}

	fmt.Printf("server   = %s\n", cfg.Server)
	fmt.Printf("token    = %s\n", mask(cfg.Token))
	fmt.Printf("ip       = %s\n", cfg.IPs)
	fmt.Printf("conns    = %d  fallback=%v  insecure=%v  block=%s\n",
		cfg.Connections, cfg.Fallback, cfg.Insecure, cfg.Block)

	if err := xtunnel.Start(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}
	defer xtunnel.Stop()

	addr := xtunnel.LocalAddr()
	fmt.Printf("socks5   = %s\n", addr)

	// 通道是异步建的，这里反复重试直到成功或超时
	deadline := time.Now().Add(*wait)
	for attempt := 1; time.Now().Before(deadline); attempt++ {
		line, err := probe(addr, *target)
		if err == nil {
			fmt.Printf("\n[成功] 第 %d 次尝试，经隧道访问 %s 返回:\n  %s\n", attempt, *target, line)
			return
		}

		fmt.Printf("[第 %d 次] %v\n", attempt, err)
		time.Sleep(3 * time.Second)
	}

	fmt.Fprintln(os.Stderr, "\n[失败] 等待超时，隧道未就绪")
	os.Exit(1)
}

// probe 走 socks5 CONNECT 到目标，发一个 HTTP 请求，返回状态行。
func probe(proxyAddr, target string) (string, error) {
	conn, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
	if err != nil {
		return "", fmt.Errorf("连本地 socks5 失败: %w", err)
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))

	// 握手：无认证
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return "", err
	}

	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return "", err
	}
	if resp[0] != 0x05 || resp[1] != 0x00 {
		return "", fmt.Errorf("socks5 握手被拒: %v", resp)
	}

	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return "", err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", err
	}

	req := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		req = append(req, 0x01)
		req = append(req, ip.To4()...)
	} else {
		if len(host) > 255 {
			return "", fmt.Errorf("域名过长")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = binary.BigEndian.AppendUint16(req, uint16(port))

	if _, err := conn.Write(req); err != nil {
		return "", err
	}

	// 应答：VER REP RSV ATYP + BND.ADDR + BND.PORT
	var head [4]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return "", fmt.Errorf("读 CONNECT 应答失败: %w", err)
	}
	if head[1] != 0x00 {
		return "", fmt.Errorf("CONNECT 被拒，REP=0x%02x", head[1])
	}

	switch head[3] {
	case 0x01:
		_, err = io.ReadFull(conn, make([]byte, 4+2))
	case 0x03:
		var l [1]byte
		if _, err = io.ReadFull(conn, l[:]); err == nil {
			_, err = io.ReadFull(conn, make([]byte, int(l[0])+2))
		}
	case 0x04:
		_, err = io.ReadFull(conn, make([]byte, 16+2))
	default:
		return "", fmt.Errorf("未知 ATYP=0x%02x", head[3])
	}
	if err != nil {
		return "", err
	}

	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", host); err != nil {
		return "", err
	}

	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("读响应失败: %w", err)
	}

	return strings.TrimSpace(line), nil
}

// readINISection 极简 INI 解析：只取指定段内的 key=value。
func readINISection(path, want string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	out := map[string]string{}
	cur := ""
	found := false

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	for sc.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff"))
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			cur = strings.TrimSpace(line[1 : len(line)-1])
			if strings.EqualFold(cur, want) {
				found = true
			}
			continue
		}
		if !strings.EqualFold(cur, want) {
			continue
		}

		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}

	if err := sc.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("找不到段 [%s]", want)
	}
	if out["server"] == "" || out["token"] == "" {
		return nil, fmt.Errorf("段 [%s] 缺少 server 或 token", want)
	}

	return out, nil
}

func atoiDefault(s string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && n > 0 {
		return n
	}

	return def
}

// mask 只显示长度，避免把 token 打进日志。
func mask(s string) string {
	if s == "" {
		return "<empty>"
	}

	return fmt.Sprintf("<%d chars>", len(s))
}
