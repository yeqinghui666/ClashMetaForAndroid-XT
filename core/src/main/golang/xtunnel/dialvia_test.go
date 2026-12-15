package xtunnel

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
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

// 起一个本地 TLS 监听，模拟百度中转：读 CONNECT 请求，按 status 回应，
// 成功后回写 payload，验证 connectViaTLS 返回的连接能原样读到后续数据。
func startFakeVia(t *testing.T, status, payload string) (addr string, cert tls.Certificate) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "via.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"via.test"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDer, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err = tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer}),
	)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		br := bufio.NewReader(conn)
		reqLine, err := br.ReadString('\n')
		if err != nil {
			return
		}
		if !strings.HasPrefix(reqLine, "CONNECT ") {
			_, _ = io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\n\r\n")
			return
		}
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if line == "\r\n" {
				break
			}
		}

		_, _ = io.WriteString(conn, "HTTP/1.1 "+status+"\r\n")
		_, _ = io.WriteString(conn, "Proxy-Agent: fake\r\n\r\n")
		if status == "200 Connection established" {
			_, _ = io.WriteString(conn, payload)
		}
	}()

	return ln.Addr().String(), cert
}

func dialFakeVia(t *testing.T, addr string, cert tls.Certificate, target string) (net.Conn, error) {
	t.Helper()

	raw, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tlsConn := tls.Client(raw, &tls.Config{
		ServerName:         "via.test",
		RootCAs:            certPoolFromCert(t, cert),
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: false,
	})
	if err := tlsConn.Handshake(); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}

	return connectViaTLS(tlsConn, target)
}

func certPoolFromCert(t *testing.T, cert tls.Certificate) *x509.CertPool {
	t.Helper()

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	return pool
}

func TestConnectViaTLS(t *testing.T) {
	addr, cert := startFakeVia(t, "200 Connection established", "hello-after-connect")
	conn, err := dialFakeVia(t, addr, cert, "1.2.3.4:443")
	if err != nil {
		t.Fatalf("connectViaTLS: %v", err)
	}
	defer conn.Close()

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

func TestConnectViaTLSRejected(t *testing.T) {
	addr, cert := startFakeVia(t, "503 Service Unavailable", "")
	_, err := dialFakeVia(t, addr, cert, "1.2.3.4:443")
	if err == nil {
		t.Fatal("503 应返回错误")
	}
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("错误信息应包含状态码: %v", err)
	}
}
