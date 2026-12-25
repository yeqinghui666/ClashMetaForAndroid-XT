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
| 新增 | `app/src/main/java/com/github/kr328/clash/xt/` | 应用内升级（本分支独有，整包新增） |
| 新增 | `app/src/main/res/xml/update_file_paths.xml` | 升级 APK 的 FileProvider 路径 |
| 修改 | `native/config/load.go` | 读配置里的 `xtunnel:` 块并启停隧道 |
| 修改 | `native/config/process.go` | 把本地 socks5 注入成普通节点 `XT` |
| 修改 | `MainActivity.kt` | 2 处插入 + 1 行 import |
| 修改 | `MainDesign.kt` | `Request` 枚举 +1 项、`showAbout` 内插入按钮回调 |
| 修改 | `design_about.xml` | 「关于」页插入一个检查更新按钮 |
| 修改 | `AndroidManifest.xml` | 安装权限 + FileProvider 声明 |

**mihomo submodule 一行未改**，这是能长期跟随上游的前提。

对照上游 `main` 的实际改动面（`git diff main --stat`）：20 个文件、+4006/-4，
其中约 3700 行是**全新文件**（`xtunnel/`、`xt/`、CI、脚本、本文档），
官方文件里只有 4 处插入、合计约 70 行。

## 配置方式

在配置（或覆写）里加一个顶层块，节点会自动出现，无需手写 `proxies`：

```yaml
xtunnel:
  server: wss://example.com:443/path   # 必填，ws:// 或 wss://
  token: xxxxx                         # 必填，走 websocket subprotocol
  ip: 1.2.3.4,5.6.7.8                  # 可选，固定解析结果（多 IP 会均分通道）
  via: cloudnproxy.baidu.com:443       # 可选，HTTPS CONNECT 中转（见下节）
  connections: 3                       # 每 IP 通道数，默认 1
  port: 30000                          # 本地 socks5 端口，默认 30000
  block: 443                           # 可选，UDP 黑名单端口，逗号分隔
  fallback: false                      # true = 不走 ECH（服务器不支持 ECH 时必须开）
  insecure: false                      # true = 跳过证书校验
  probe:                               # 可选，网关探测（见下节）
    - "192.168.168.9:7890"
    - "10.0.0.6:7890"

proxy-groups:
  - name: PROXY
    type: select
    proxies: [XT, DIRECT]
```

`XT` 是保留节点名；若配置里已有同名节点，则以用户的定义为准。

### 网关探测：隧道按需启停

隧道即使空闲也会**每通道每 2 秒**发一次 RTT 探测（`RTTProbeTimeout = 2s`），
`connections: 3` × 3 个 IP 就是 9 条通道，待机耗电主要来自这里。

`probe` 让隧道在有局域网网关可用时完全不跑：

```yaml
xtunnel:
  probe:
    - "192.168.168.9:7890"   # 本网络网关
    - "10.0.0.6:7890"        # 备用网关
```

行为：

| 网关状态 | 隧道 |
|---|---|
| 任一可达 | **不启动**，只挂一个 15 秒一次的 TCP 探测 |
| 全部不可达 | 启动隧道（出门场景） |
| 运行中网关恢复 | 自动挂起，回收连接池与 RTT 探测 |

配合 `fallback` 策略组用才完整：

```yaml
- name: 🏠 网关优先
  type: fallback
  url: https://www.gstatic.com/generate_204
  interval: 60
  timeout: 3000
  proxies: [GW_Home, GW_Alt, XT]
```

`fallback` 按顺序取第一个可用的：网关通了走网关，都不通才落到 `XT`。

三个实现细节：

- **探测是异步的**。`Start()` 跑在 CMFA 的配置加载路径上，同步探测会拖慢启动；
  所以 `Start()` 直接返回，由后台 goroutine 首次判定，`probeTimeout` 取 800ms。
- **隧道挂起时仍注入占位节点**。`patchXTunnel` 以前在 `!IsRunning()` 时直接返回，
  策略组里引用的 `XT` 就会 "proxy XT not found" 启动失败。现在改用
  `ConfiguredPort()`（未运行时返回配置端口），占位端口无人监听，`fallback` 探测自然跳过。
- **`Stop()` 必须一起停监控**，否则停掉服务后监控还会把隧道重新拉起来。

### 百度中转：`via`

和服务端 `X-Tunnel-CN-BaiDu` 里的 `baidu` 二进制是同一件事，但**不需要那个二进制**。
对端是一个 Squid HTTP 代理：**明文 HTTP** 连 `cloudnproxy.baidu.com:443`（端口 443 但不走 TLS），
发一条 `CONNECT <target> HTTP/1.1`，读到 `200` 之后是透明字节流。

请求必须带两个特征头，否则 Squid 直接 403 `ERR_ACCESS_DENIED`：

```
Host: sptest.baidu.com
X-T5-Auth: 482857715
```

UA 也要伪装成百度 App：`okhttp/3.11.0 Dalvik/2.1.0 (Linux; Build/RKQ1.200826.002) baiduboxapp/11.0.5.12 (Baidu; P1 11)`。
这三个值取自 baidu 二进制的字面量，见 `dialvia.go`。

```yaml
xtunnel:
  ip: 104.18.35.10,172.64.150.10,8.35.211.10   # 目标 IP（CF 边缘）
  via: cloudnproxy.baidu.com:443                # 留空 = 直连（默认）
```

- 只写域名时自动补 `:443`。
- `via` 只影响「客户端 → CF 边缘」这一跳，目标 IP 仍是 `ip` 里的那些。
- **失败自动回退直连**：实测百度中转约 22% 的连接会 503（3.1s 超时），
  回退后不会把偶发 503 变成隧道断线；回退日志每分钟最多打一条。
- `via` 主机的解析走 bootstrap DNS（`lookupServerHost`），不走 mihomo 的
  `respect-rules`，否则会和直连域名一样死锁。

和外部 `baidu` 二进制相比：省掉一个进程、8080 web 管理口（默认密码 123456）、
双进程守护，以及「只能写死 3 个 target」的限制 —— `ip` 列表刷新后自动生效。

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

## 应用内自动升级

官方 CMFA **没有**任何更新检查（配置有自动更新，那是 `update-interval` 的事，和 App 无关），
所以升级能力完全由本分支自带，代码在 `app/src/main/java/com/github/kr328/clash/xt/XtUpdater.kt`。

流程：查 `api.github.com/repos/<repo>/releases/latest` → 比版本 → 按 ABI 选包 →
下载到 `cacheDir/update.apk` → FileProvider 交给系统安装器。

几个设计点：

- **两条发现路径**。先打 GitHub API（能拿到 release 正文），失败再走
  `/releases/latest` 的 302 兜底 —— 未认证 API 只有 **60 次/小时/IP**，
  国内运营商 NAT 下很容易被别人用光，纯靠 API 会经常「检查更新失败」。
  兜底路径按 CI 产物命名约定拼地址，用 `Range: bytes=0-0` 探测存在性并取总大小。
- **节流 6 小时**。每次冷启动都查没意义，也会白白消耗 API 配额。手动检查不受节流限制。
- **「以后再说」记住版本**。点了之后该版本不再打扰，直到出现更新的版本。
- **版本比较**先按点分数字比主版本，再比 `-xt.N`。所以上游升到 `2.11.38` 后我们打
  `2.11.38-xt.1`，依然判定为「更新」。
- **ABI 选择**用 `-<abi>-` 包裹匹配，否则 `x86` 会误命中 `x86_64`；匹配不到退回
  `-universal-`。
- **静默检查只在有新版时弹窗**，无新版/网络失败都不打扰。
- **已下载的包会复用**（`cacheDir/update-<资产名>`），用户去授权回来再点一次不用重下 40+MB；
  下载完校验长度与 release 登记的一致，避免把截断的包丢给安装器。

坑：Android 的 `JSONObject.optString(key)` 在值为 JSON `null` 时返回**字符串 `"null"`**，
release 没填正文时弹窗里就会多一行 `null`。取可空字符串要用 `opt(key) as? String`。

### 真机验证记录（xt.10 → xt.14）

| 检查项 | 结果 |
|---|---|
| 手动检查（已最新） | Toast「已是最新版本（2.11.37-xt.10）」 |
| 发现新版本弹窗 | 标题/两行版本号正常，`null` 已修掉 |
| 下载进度 | 「正在下载更新」3% → 85% 递增 |
| 无安装权限 | 弹「需要安装权限」，可跳系统设置 |
| FileProvider → 安装器 | 系统安装器显示「2.11.37-xt.11 -> 2.11.37-xt.13」「安装来源：CMFA-XT」 |
| 覆盖安装 | xt.9 → xt.11 完整走通，`versionName` 已变 |

注意：MIUI/HyperOS 在系统安装器里还有「未经安全审核 / 未验证开发者」两次确认，
最后一步可能要求指纹或图案验证 —— 这属于 OEM 安全门，App 侧无法也不应绕过。

发布新版本时**必须**保证 release 资产文件名含 `-arm64-v8a-` / `-armeabi-v7a-` /
`-x86-` / `-x86_64-` 或 `-universal-`，否则 App 找不到包会提示「没有可用的安装包」。
现有 `archivesBaseName = cmfa-$versionName` + ABI splits 天然满足。

覆盖安装的前提：包名与签名在所有 xt 版本间固定。签名 secret 缺失时 CI 会退化为
debug 签名，那种包**装得上但无法覆盖**已装的 release 版。

## 改动放置原则

为了 `git rebase upstream/main` 尽量无痛，所有自定义代码按这个优先级放置：

| 优先级 | 做法 | 冲突风险 |
|---|---|---|
| 1 | **新增文件/整包**（`xtunnel/`、`xt/`、`update_file_paths.xml`） | 无 |
| 2 | **插入新行**，不改动既有行 | 低（最多行偏移） |
| 3 | 修改既有函数体内部，**不改签名、不改结构** | 中 |
| 4 | 重构既有布局 / 改公开函数签名 | 高，避免 |

具体到升级功能：

- 界面入口没有改 `showAbout` 的签名，而是复用 `Design.requests` 通道 —— 按钮点击后
  `trySend(Request.CheckUpdate)`，由 `MainActivity` 的 `select` 分支处理。这样官方
  后续改 `showAbout` 也不冲突。
- `design_about.xml` 只在原 `LinearLayout` 里**追加**一个 `Button`，外层结构一行没动。
- 所有自定义代码块用 `// CMFA-XT begin` / `// CMFA-XT end`（XML 用 `<!-- -->`）包住，
  冲突时一眼能定位。
- 协程由 `XtUpdater` 自己启动（`checkSilently(scope, activity)`），所以 `MainActivity`
  连 `kotlinx.coroutines.launch` 都不用 import，只多一行 `XtUpdater` 的 import。

## 同步上游

**默认是自动的**：`.github/workflows/sync-upstream.yaml` 每小时第 23 分钟（UTC）检查一次
上游，流程是

```
fetch upstream → 上游有新提交 / xt 没基于最新 main / 当前上游版本还没发 release？
  → 本地 main 快进到 upstream/main（先不推送）
  → xt rebase 到 main（失败则中止，什么都不推）
  → 推 main、强推 xt
  → 按「上游版本 + 迭代号」打 tag（如 v2.11.39-xt.28）
  → 推 tag
  → gh workflow run build-xt.yaml --ref <tag> -f release-tag=<tag>
```

上游无变化且当前版本已有 release 时直接跳过，不产生任何提交。

冲突时 rebase 立即中止、**不推送任何内容**（main 也不推），冲突文件写进该次 Actions
运行的 Summary 页；下一小时自动重试，无需人工触发。

### 判定与自愈（2026-12-25 修正）

旧版只看 `upstream/main != origin/main`，而且**先推 main 再 rebase**。2026-12-24 上游发
2.11.39 时正好撞上这个缺陷：main 快进成功，xt rebase 因 `go.mod` 冲突失败；之后每小时
检查都因为 main 已等于上游而跳过，xt 永远停在 2.11.38-xt.27。修复后：

- **need 判定**：`main 落后上游` / `xt 未基于最新 main` / `当前上游版本还没对应
  release`（最新 `v<UPVER>-xt.N` 不在 xt 顶端或没有 GitHub Release）三者任一成立就
  跑；`force=true` 仍然强制跑。
- **推送顺序**：main 只在 rebase 成功后推。失败时远端 main 不动，下一轮条件仍成立，
  自动重试。
- **构建失败自愈**：tag 已在 xt 顶端但没有 release（构建或 dispatch 失败）时，下一轮
  复用该 tag 重新 dispatch，不重复打新 tag。
- **失败通知**：仓库关闭了 Issues，原来的 `gh issue create` 步骤必然失败；改为写入
  run 的 Summary（`$GITHUB_STEP_SUMMARY`），job 保持失败以便在 Actions 列表看到。

历史冲突备忘：2.11.39 那次是 `core/src/main/golang/go.mod`（我们的 xtunnel 移植把
`metacubex/smux` 改成直接依赖、加了 `google/uuid` + `gorilla/websocket`，上游同时升了
`ssh` 到 0.1.1）。解法：保留上游版本，只把 smux 从 indirect 挪到直接 require，并保留
uuid/websocket 两行；`build.gradle.kts` 的版本号冲突一律取上游值。

### 让同步「永远不需要人工干预」的两条前提

1. **`build.gradle.kts` 的 versionName / versionCode 必须和上游一致**，不要写 `-xt.N`。
   CI 会按 tag 临时改写（`Resolve version` → `Write version`），提交值只影响本地
   `assemble` 的产物。上游每次发版都会改这两行，一旦我们写死就会 rebase 冲突 ——
   2026-12-12 的 2.11.38 同步就是被这一处挡住的。
2. **新功能尽量收敛到 `xt` 包内的新文件**（`xtunnel/*`、`.../clash/xt/*`）。上游对
   `NetworkObserveModule.kt`、`main.c`、`Bridge.kt`、`Clash.kt`、`tunnel.go` 这些文件
   偶有改动，插入点越多，冲突概率越高。目前这几处插入都很短（1~10 行），历次 rebase
   都自动合并成功。

### 检查频率与延迟

上游节奏是半个月到一个月一版，所以检查粒度不用很细；真正的瓶颈是 GitHub 对
`schedule` 的调度延迟 —— 实测 `0 2 * * *` 会被推迟到 UTC 14:00~17:00 才跑。改成
每小时 + 偏移分钟（`:23`）后，延迟主要由上游发版时刻决定，正常 1 小时内出包。

上游没变化时，一次运行只做 `fetch` + 两次 `rev-parse`，几十秒结束；公开仓库的
Actions 分钟数不计费。

需要人工处理时，本地跑脚本：

```bash
bash scripts/sync-upstream.sh
```

脚本做四件事：拉取 upstream、快进 main、把 xt rebase 到 main、同步 submodule。
冲突时脚本会停下来给出提示，改动面小，通常直接 `git rebase --continue` 即可。

### 两个必须知道的前提

1. **仓库默认分支必须是 `xt`**。`schedule` 和 `workflow_dispatch` 都只认默认分支上的
   工作流文件；默认分支是 `main` 的话，定时任务根本不会跑，`gh workflow run` 也会 404。
   而 `main` 必须保持上游的纯镜像（脚本用 `merge --ff-only`），不能往里加文件。
2. **用 GITHUB_TOKEN 推的 tag 不会触发 `push` 事件的工作流**（GitHub 防递归），
   所以同步流程里必须显式 `gh workflow run`，不能指望推 tag 自动开构建。

### versionCode 必须单调递增

公式按位拼接：`major(1位) minor(2位) patch(3位) rev(3位)`

```
2.11.37-xt.14 → 211037014
2.11.38-xt.1  → 211038001   ← 上游升版后仍然更大
```

早期用的是 `base*10+rev`，上游升版时会倒退（`2110384` → `2110381`），
Android 直接拒绝安装，等于自动升级在上游升级那一刻断掉。已修正。

分支约定：

- `main` —— 严格镜像 `upstream/main`，永远不提交
- `xt` —— 唯一有提交的分支（默认分支）
- 版本号不提交，构建时由 CI 临时改写（避免与官方 CI 的 version bump 冲突）

## 构建

完整出包走 GitHub Actions（官方需要 MetaCubeX 定制 Go 1.26 + NDK 29）。本机能做的是
CI 等价的类型检查，见上面「本地验证」。

1. 推送 tag：`git tag v2.11.37-xt.1 && git push origin v2.11.37-xt.1`
2. 或在 Actions 页面手动触发 `Build XT`，填入 tag

版本号规则：`major(1位) minor(2位) patch(3位) rev(3位)`，例如 `2.11.37-xt.14` →
`211037014`，`2.11.38-xt.1` → `211038001`。由 CI 从 tag 推导，见下面「versionCode 必须单调递增」。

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
