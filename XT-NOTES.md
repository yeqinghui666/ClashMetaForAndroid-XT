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
  server: wss://example.com:443/path
  token: xxxxx
  connections: 1
  port: 30000

proxy-groups:
  - name: PROXY
    type: select
    proxies: [XT, DIRECT]
```

`XT` 是保留节点名；若配置里已有同名节点，则以用户的定义为准。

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

本地编不了：官方需要 MetaCubeX 定制 Go 1.26 + NDK 29，且 Android cgo 交叉编译在
Windows 上不现实。构建统一走 GitHub Actions：

1. 推送 tag：`git tag v2.11.37-xt.1 && git push origin v2.11.37-xt.1`
2. 或在 Actions 页面手动触发 `Build XT`，填入 tag

版本号规则：`官方 versionCode × 10 + 迭代号`，例如 `2.11.37` → `211037`，`-xt.1` → `2110371`。

签名需要三个 secret（缺失时自动退化为 debug 签名，无法覆盖安装）：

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
