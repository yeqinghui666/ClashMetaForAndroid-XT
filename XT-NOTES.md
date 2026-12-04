# CMFA-XT

CMFA 的定制分支，把 X-Tunnel 客户端内嵌进 mihomo 进程，用**一个 App** 同时提供
细粒度分流、X-Tunnel 出口和 Tailscale 出口（Android 只有一个 VPN 槽位）。

## 与原版的差异

全部改动收敛在 2 个文件的少量行数 + 3 个新增路径，目的是让 `git rebase upstream/main`
几乎不产生冲突。

| 类型 | 路径 | 说明 |
|---|---|---|
| 新增 | `core/src/main/golang/xtunnel/` | 内嵌隧道客户端，监听本地 socks5 |
| 新增 | `.github/workflows/build-xt.yaml` | 独立构建流程 |
| 新增 | `scripts/sync-upstream.sh` | 一键同步官方更新 |
| 修改 | `native/config/load.go` | 读配置里的 `xtunnel:` 块并启停隧道 |
| 修改 | `native/config/process.go` | 把本地 socks5 注入成普通节点 `XT` |

**mihomo submodule 一行未改**，这是能长期跟随上游的前提。

## 配置方式

在配置（或覆写）里加一个顶层块，节点会自动出现，无需手写 `proxies`：

```yaml
xtunnel:
  server: wss://example.com:443/path   # 必填，ws:// 或 wss://
  token: xxxxx                         # 必填，走 websocket subprotocol
  ip: 1.2.3.4,5.6.7.8                  # 可选，固定解析结果（多 IP 会均分通道）
  connections: 3                       # 每 IP 通道数，默认 1
  port: 30000                          # 本地 socks5 端口，默认 30000
  block: 443                           # 可选，UDP 黑名单端口，逗号分隔
  fallback: false                      # true = 不走 ECH（服务器不支持 ECH 时必须开）
  insecure: false                      # true = 跳过证书校验

proxy-groups:
  - name: PROXY
    type: select
    proxies: [XT, DIRECT]
```

`XT` 是保留节点名；若配置里已有同名节点，则以用户的定义为准。

### 移植时改掉的几处（原版是独立 App，直接搬会出问题）

1. **出站必须走 mihomo 的 dialer**（最容易踩、且症状最迷惑）。
   CMFA 把 `VpnService.protect` 挂在 `dialer.DefaultSocketHook` 上，**只有经
   `component/dialer` 建立的 socket 才会被 protect 而绕过 TUN**。原版 X-Tunnel 是
   独立的 VpnService 应用、自己调 protect；直接搬进来用裸 `net.Dial`，隧道自己的
   wss 出站会被 TUN 抓回去再交给本代理，形成「XT 拨 XT」的死循环 —— 表现为
   `socks5 listening` / `injected proxy` 都正常，但**一条通道都建不起来**，
   logcat 里刷屏 `[TCP] --> <服务器IP>:443 match Match using PROXY[XT]`。

   所以 `client.go` 里所有出站统一走 `dialOut()`，并且 websocket 的 `NetDial`
   **必须无条件接管**（只在配置了 `ip` 时才接管是不够的，否则 gorilla 内部的
   `net.Dialer` 依然不受保护）。DoH 查询的 `http.Client` 也要换成带 protect 的 Transport。

2. **`prepareECH()` 原本是死循环**（DNS 不通就每 2s 无限重试）。原版在 `main()` 里阻塞
   无所谓，但 `Start()` 现在跑在 CMFA 的配置加载路径上，会**永久卡住配置加载**。
   已拆成 `prepareECHOnce()` + `prepareECHWithin(d)`，`Start()` 里改为后台 30s 上限预取，
   失败只记日志 —— 拨号阶段 `buildUnifiedTLSConfig` 失败本来就会自己 `refreshECH` 重试。

3. **`ECHPool` 没有关闭机制**。原版靠进程退出收尾，嵌入后切换配置会留下一直重连的
   goroutine（耗电 + 泄漏）。已加 `stopCh` / `Close()`，`xtunnel.Stop()` 会一并回收，
   `dialAndServe` 里的 `time.Sleep` 也换成可打断的 `sleepOrStop`。

4. 证书池统一用 mihomo 的 `ca.GetCertPool()`（Android 上 `x509.SystemCertPool()`
   返回空池，会导致所有 wss 握手失败），4 处 `log.Fatalf` 改成记日志后返回。

## 本地验证

官方构建要 MetaCubeX 定制 Go + NDK 29，但**本机可以做 CI 等价的类型检查**：

```bash
cd core/src/main/golang
export CC="$LOCALAPPDATA/Android/Sdk/ndk/27.0.12077973/toolchains/llvm/prebuilt/windows-x86_64/bin/aarch64-linux-android21-clang.cmd"
export CXX="${CC%.cmd}++.cmd"
GOOS=android GOARCH=arm64 CGO_ENABLED=1 go build -tags cmfa ./native/... ./xtunnel/
```

`-tags cmfa` 不能省：mihomo 的 `dns/patch_android.go` 是 `android && cmfa` 标签，
缺了会报 `undefined: dns.UpdateSystemDNS`。

纯逻辑部分（配置解析、默认值、端口/IP 拆分）有单测，可直接跑：

```bash
go test ./xtunnel/
```

### 端到端自检（不依赖手机）

`xtunnel/cmd/xtprobe` 会读 X-Tunnel 的 `config.ini`，在本机直接跑内嵌客户端，
再经本地 socks5 访问一个目标。手机出问题时可先用它判断是不是隧道本身不通：

```bash
go run ./xtunnel/cmd/xtprobe \
  -ini /path/to/config.ini -section Server0 -target www.baidu.com:80
```

正常输出会看到若干 `通道 N 就绪 (smux)`，最后是 `HTTP/1.1 200 OK`。

## 同步上游

```bash
bash scripts/sync-upstream.sh
```

脚本做四件事：拉取 upstream、快进 main、把 xt rebase 到 main、同步 submodule。
冲突时脚本会停下来给出提示，改动面小，通常直接 `git rebase --continue` 即可。

分支约定：

- `main` —— 严格镜像 `upstream/main`，永远不提交
- `xt` —— 唯一有提交的分支
- 版本号不提交，构建时由 CI 临时改写（避免与官方 CI 的 version bump 冲突）

## 构建

完整出包走 GitHub Actions（官方需要 MetaCubeX 定制 Go 1.26 + NDK 29）。本机能做的是
CI 等价的类型检查，见上面「本地验证」。

1. 推送 tag：`git tag v2.11.37-xt.1 && git push origin v2.11.37-xt.1`
2. 或在 Actions 页面手动触发 `Build XT`，填入 tag

版本号规则：`官方 versionCode × 10 + 迭代号`，例如 `2.11.37` → `211037`，`-xt.1` → `2110371`。

签名需要四个 secret（缺失时自动退化为 debug 签名，无法覆盖安装）：

- `XT_KEYSTORE_BASE64` —— keystore 文件的 base64
- `XT_STORE_PASSWORD`
- `XT_KEY_ALIAS`
- `XT_KEY_PASSWORD`

## 包名

`local.properties`（不入库）：

```properties
custom.application.id=com.github.metacubex.clash.xt
remove.suffix=true
```

改包名不需要动任何代码，官方构建脚本本来就支持 `custom.application.id` 覆盖。
不同包名意味着可与官方版共存，出问题能随时退回。
