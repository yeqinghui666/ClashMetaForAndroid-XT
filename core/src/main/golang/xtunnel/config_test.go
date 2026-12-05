package xtunnel

import (
	"testing"

	"github.com/metacubex/mihomo/common/yaml"
)

// 配置层从整份 mihomo 配置里只取 xtunnel: 块，这里锁住解析行为。
func TestUnmarshalXTunnelBlock(t *testing.T) {
	raw := []byte(`
mixed-port: 7890
xtunnel:
  server: wss://xt.example.com:443/ws
  token: abc123
  ip: 1.2.3.4, 5.6.7.8
  connections: 4
  port: 30001
  block: 443,8443
  fallback: true
  insecure: true
`)

	var wrapper struct {
		XTunnel *Config `yaml:"xtunnel"`
	}
	if err := yaml.Unmarshal(raw, &wrapper); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if wrapper.XTunnel == nil {
		t.Fatal("xtunnel 块未被识别")
	}

	c := *wrapper.XTunnel
	if c.Server != "wss://xt.example.com:443/ws" {
		t.Errorf("server = %q", c.Server)
	}
	if c.Token != "abc123" {
		t.Errorf("token = %q", c.Token)
	}
	if c.IPs != "1.2.3.4, 5.6.7.8" {
		t.Errorf("ip = %q", c.IPs)
	}
	if c.Connections != 4 || c.Port != 30001 {
		t.Errorf("connections/port = %d/%d", c.Connections, c.Port)
	}
	if c.Block != "443,8443" {
		t.Errorf("block = %q", c.Block)
	}
	if !c.Fallback || !c.Insecure {
		t.Errorf("fallback/insecure = %v/%v", c.Fallback, c.Insecure)
	}

	// 没有 xtunnel: 块时必须保持 nil，配置层据此调用 Stop()
	var empty struct {
		XTunnel *Config `yaml:"xtunnel"`
	}
	if err := yaml.Unmarshal([]byte("mixed-port: 7890\n"), &empty); err != nil {
		t.Fatalf("unmarshal empty: %v", err)
	}
	if empty.XTunnel != nil {
		t.Fatal("缺少 xtunnel 块时不应创建 Config")
	}
}

// CMFA-XT: probe 是网关探测地址列表，值形如 host:port，
// 必须解析成字符串而不是被当成 map（冒号是 YAML 的敏感字符）。
func TestUnmarshalProbe(t *testing.T) {
	raw := []byte(`
xtunnel:
  server: wss://xt.example.com:443/ws
  token: abc123
  probe:
  - "192.168.168.9:7890"   # 本网络网关
  - "10.0.0.6:7890"        # 备用网关
`)

	var wrapper struct {
		XTunnel *Config `yaml:"xtunnel"`
	}
	if err := yaml.Unmarshal(raw, &wrapper); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if wrapper.XTunnel == nil {
		t.Fatal("xtunnel 块未被识别")
	}

	got := wrapper.XTunnel.Probe
	want := []string{"192.168.168.9:7890", "10.0.0.6:7890"}
	if len(got) != len(want) {
		t.Fatalf("probe = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("probe[%d] = %q，期望 %q", i, got[i], want[i])
		}
	}
}

// CMFA-XT: Config 含 slice 不能直接用 ==，sameConfig 要能识别出 probe 差异，
// 否则改了 probe 地址不会触发重启。
func TestSameConfig(t *testing.T) {
	a := Config{Server: "wss://a.com/ws", Token: "t", Port: 30000,
		Probe: []string{"192.168.168.9:7890"}}
	b := a
	b.Probe = []string{"192.168.168.9:7890"}

	if !sameConfig(a, b) {
		t.Error("内容相同应判定相等")
	}

	c := a
	c.Probe = []string{"10.0.0.6:7890"}
	if sameConfig(a, c) {
		t.Error("probe 不同应判定不等")
	}

	d := a
	d.Probe = []string{"192.168.168.9:7890", "10.0.0.6:7890"}
	if sameConfig(a, d) {
		t.Error("probe 长度不同应判定不等")
	}

	e := a
	e.Port = 30001
	if sameConfig(a, e) {
		t.Error("port 不同应判定不等")
	}
}

func TestNormalize(t *testing.T) {
	c := Config{Server: "  wss://a.com/ws  ", Token: " t "}
	if err := c.Normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if c.Server != "wss://a.com/ws" || c.Token != "t" {
		t.Errorf("trim 失败: %q / %q", c.Server, c.Token)
	}
	if c.Port != defaultPort {
		t.Errorf("默认 port = %d，期望 %d", c.Port, defaultPort)
	}
	if c.Connections != defaultConnections {
		t.Errorf("默认 connections = %d，期望 %d", c.Connections, defaultConnections)
	}

	bad := []Config{
		{Token: "t"},
		{Server: "https://a.com", Token: "t"},
		{Server: "wss://a.com", Port: 70000},
		{Server: "wss://a.com"},
	}
	for i, cfg := range bad {
		if err := cfg.Normalize(); err == nil {
			t.Errorf("case %d 应当报错但通过了: %+v", i, cfg)
		}
	}
}

func TestParseHelpers(t *testing.T) {
	ports := parsePortSet(" 443, 8443 ,, 0, 70000, abc, 80 ")
	want := map[int]struct{}{443: {}, 8443: {}, 80: {}}
	if len(ports) != len(want) {
		t.Fatalf("ports = %v", ports)
	}
	for p := range want {
		if _, ok := ports[p]; !ok {
			t.Errorf("缺少端口 %d", p)
		}
	}
	if parsePortSet("") != nil {
		t.Error("空字符串应返回 nil")
	}

	ips := splitNonEmpty(" 1.2.3.4 , ,5.6.7.8 ")
	if len(ips) != 2 || ips[0] != "1.2.3.4" || ips[1] != "5.6.7.8" {
		t.Errorf("ips = %v", ips)
	}
	if splitNonEmpty("   ") != nil {
		t.Error("空白应返回 nil")
	}
}
