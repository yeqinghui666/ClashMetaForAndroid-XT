package config

import (
	"os"
	P "path"
	"runtime"
	"strings"

	"cfa/native/app"
	"cfa/xtunnel"

	"github.com/metacubex/mihomo/common/yaml"
	"github.com/metacubex/mihomo/config"
	"github.com/metacubex/mihomo/hub"
	"github.com/metacubex/mihomo/log"
)

func logDns(cfg *config.RawConfig) {
	bytes, err := yaml.Marshal(&cfg.DNS)
	if err != nil {
		log.Warnln("Marshal dns: %s", err.Error())

		return
	}

	log.Infoln("dns:")

	for _, line := range strings.Split(string(bytes), "\n") {
		log.Infoln("  %s", line)
	}
}

// applyXTunnel 读取配置里的 xtunnel: 块并启停内嵌隧道。
// mihomo 的 yaml 解析未开启严格字段校验，未知顶层字段会被忽略，
// 因此这里可以安全地多解析一遍而不影响原始配置。
func applyXTunnel(configData []byte) {
	var wrapper struct {
		XTunnel *xtunnel.Config `yaml:"xtunnel"`
	}

	if err := yaml.Unmarshal(configData, &wrapper); err != nil {
		log.Warnln("[XT] parse xtunnel block: %s", err.Error())
		return
	}

	if wrapper.XTunnel == nil {
		xtunnel.Stop()
		return
	}

	if err := xtunnel.Start(*wrapper.XTunnel); err != nil {
		log.Errorln("[XT] start failed: %s", err.Error())
		return
	}

	// CMFA-XT: 配了 probe 且网关可达时隧道是挂起的，此时 LocalAddr 为空。
	// 日志要区分这两种情况，否则排查时会误以为隧道已经跑起来了。
	if addr := xtunnel.LocalAddr(); addr != "" {
		log.Infoln("[XT] started, socks5 at %s", addr)
	} else {
		log.Infoln("[XT] 网关可达，隧道挂起（按需启动）")
	}
}

func UnmarshalAndPatch(profilePath string) (*config.RawConfig, error) {
	configPath := P.Join(profilePath, "config.yaml")

	configData, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}

	applyXTunnel(configData)

	rawConfig, err := config.UnmarshalRawConfig(configData)
	if err != nil {
		return nil, err
	}

	if err := process(rawConfig, profilePath); err != nil {
		return nil, err
	}

	return rawConfig, nil
}

func Parse(rawConfig *config.RawConfig) (*config.Config, error) {
	cfg, err := config.ParseRawConfig(rawConfig)
	if err != nil {
		return nil, err
	}

	return cfg, nil
}

func Load(path string) error {
	rawCfg, err := UnmarshalAndPatch(path)
	if err != nil {
		log.Errorln("Load %s: %s", path, err.Error())

		return err
	}

	logDns(rawCfg)

	cfg, err := Parse(rawCfg)
	if err != nil {
		log.Errorln("Load %s: %s", path, err.Error())

		return err
	}

	// like hub.Parse()
	hub.ApplyConfig(cfg)

	app.ApplySubtitlePattern(rawCfg.ClashForAndroid.UiSubtitlePattern)

	runtime.GC()

	return nil
}

func LoadDefault() {
	cfg, err := config.Parse([]byte{})
	if err != nil {
		panic(err.Error())
	}

	hub.ApplyConfig(cfg)
}
