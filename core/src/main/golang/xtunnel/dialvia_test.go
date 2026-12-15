package xtunnel

import (
	"bufio"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestIsConnectOK(t *testing.T) {
	good := []string{
		"HTTP/1.1 200 Connection established\r\n",
		"HTTP/1.0 200 OK\r\n",
	}
	for _, s := range good {
		if !isConnectOK(s) {
			t.Errorf("应判定为成功: %q", s)
		}
	}

	bad := []string{
		"HTTP/1.1 503 Service Unavailable\r\n",
		"HTTP/1.1 403 Forbidden\r\n",
		"garbage\r\n",
		"",
	}
	for _, s := range bad {
		if isConnectOK(s) {
			t.Errorf("应判定为失败: %q", s)
		}
	}
}

func TestNormalizeVia(t *testing.T) {
	c := Config{Server: "wss://a.com/ws", Token: "t", Via: "  cloudnproxy.baidu.com  "}
	if err := c.Normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if c.Via != "cloudnproxy.baidu.com:443" {
		t.Errorf("via 补端口失败: %q", c.Via)
	}

	d := Config{Server: "wss://a.com/ws", Token: "t", Via: "cloudnproxy.baidu.com:8443"}
	if err := d.Normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if d.Via != "cloudnproxy.baidu.com:8443" {
		t.Errorf("已有端口不应被改写: %q", d.Via)
	}

	e := Config{Server: "wss://a.com/ws", Token: "t"}
	if err := e.Normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if e.Via != "" {
		t.Errorf("未配置 via 应保持为空: %q", e.Via)
	}
}

func TestSameConfigVia(t *testing.T) {
	a := Config{Server: "wss://a.com/ws", Token: "t", Port: 30000}
	b := a
	b.Via = "cloudnproxy.baidu.com:443"
	if sameConfig(a, b) {
		t.Error("via 不同应判定不等")
	}
}

// 起一个本地 TCP 监听，模拟百度 Squid 中转：读 CONNECT 请求，校验特征头，
// 按 status 回应，成功后回写 payload。
func startFakeVia(t *testing.T, status, payload string) (addr string, gotReq chan string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	gotReq = make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		br := bufio.NewReader(conn)
		var sb strings.Builder
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			sb.WriteString(line)
			if line == "\r\n" {
				break
			}
		}
		gotReq <- sb.String()

		if !strings.HasPrefix(sb.String(), "CONNECT ") {
			_, _ = io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\n\r\n")
			return
		}

		_, _ = io.WriteString(conn, "HTTP/1.1 "+status+"\r\n\r\n")
		if status == "200 Connection established" {
			_, _ = io.WriteString(conn, payload)
		}
	}()

	return ln.Addr().String(), gotReq
}

func TestConnectViaHTTP(t *testing.T) {
	addr, gotReq := startFakeVia(t, "200 Connection established", "hello-after-connect")

	raw, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	conn, err := connectViaHTTP(raw, "1.2.3.4:443")
	if err != nil {
		t.Fatalf("connectViaHTTP: %v", err)
	}
	defer conn.Close()

	req := <-gotReq
	for _, want := range []string{
		"CONNECT 1.2.3.4:443 HTTP/1.1",
		"Host: sptest.baidu.com",
		"X-T5-Auth: 482857715",
		"baiduboxapp/",
	} {
		if !strings.Contains(req, want) {
			t.Errorf("请求缺少 %q:\n%s", want, req)
		}
	}

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 32)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("读取隧道数据失败: %v", err)
	}
	if got := string(buf[:n]); got != "hello-after-connect" {
		t.Errorf("隧道数据 = %q", got)
	}
}

func TestConnectViaHTTPRejected(t *testing.T) {
	addr, _ := startFakeVia(t, "503 Service Unavailable", "")

	raw, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	_, err = connectViaHTTP(raw, "1.2.3.4:443")
	if err == nil {
		t.Fatal("503 应返回错误")
	}
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("错误信息应包含状态码: %v", err)
	}
}
