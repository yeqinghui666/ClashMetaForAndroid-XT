package com.github.kr328.clash.xt

import android.app.Activity
import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Build
import android.util.Log
import androidx.appcompat.app.AlertDialog
import com.github.kr328.clash.service.model.Profile
import com.github.kr328.clash.util.startClashService
import com.github.kr328.clash.util.stopClashService
import com.github.kr328.clash.util.withProfile
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Socket

/**
 * CMFA-XT 隧道服务器 IP 刷新。
 *
 * 配置里 `xtunnel.ip` 写死了 Cloudflare 的接入 IP，一旦 Cloudflare 换 IP，
 * 旧 IP 会返回 403 + error code 1034（客户端表现为 `websocket: bad handshake`）。
 * 官方 CMFA 没有内置编辑器，改这一行要走「导出 → 外部编辑 → 重新导入 → 保存」，
 * 手机上很麻烦。这里做成一次点击：解析域名 → 探测可用 IP → 回写配置 → 重启服务。
 *
 * 关键点：DNS 查询与端口探测都必须绑定到**物理网络**（WiFi / 移动数据）。
 * VPN 开启时全局 DNS 走 mihomo，境外域名会被 respect-rules 交给代理，
 * 而代理正是这条隧道 —— 直接查会拿到 fake-ip 或超时，测不出真实 IP。
 * `Network.getAllByName` / `Network.socketFactory` 天然绕开 VPN 网络。
 *
 * 全部代码放在 `com.github.kr328.clash.xt` 包内，官方文件只做「插入一行调用」，
 * 便于 rebase upstream。
 */
object XtIpRefresher {
    private const val TAG = "ClashMetaForAndroid"
    private const val PROBE_PORT = 443
    private const val PROBE_TIMEOUT_MS = 3000
    private const val MAX_IPS = 4

    /** 从配置里取 `xtunnel.server` 的域名。 */
    private val SERVER_RE = Regex("""(?m)^[ \t]*server:[ \t]*wss?://([^/:\s]+)""")

    fun refresh(scope: CoroutineScope, activity: Activity, running: Boolean) {
        scope.launch { doRefresh(activity, running) }
    }

    private suspend fun doRefresh(activity: Activity, running: Boolean) {
        val profile = try {
            withProfile { queryActive() }
        } catch (e: Exception) {
            Log.w(TAG, "[XT] 查询激活配置失败", e)
            null
        }

        if (profile == null) {
            dialog(activity, "刷新隧道 IP", "没有激活的配置，先在「配置」里选一个。")
            return
        }
        if (profile.type != Profile.Type.File) {
            dialog(
                activity, "刷新隧道 IP",
                "当前配置是 ${profile.type} 类型，内容由订阅源决定，本地改不了。"
            )
            return
        }
        if (profile.ageSecretKey != null) {
            dialog(activity, "刷新隧道 IP", "配置已加密，无法直接改写。")
            return
        }
        if (profile.pending) {
            dialog(
                activity, "刷新隧道 IP",
                "这个配置还有未保存的修改。请先回属性页保存，再来刷新 IP。"
            )
            return
        }

        val file = File(activity.filesDir, "imported/${profile.uuid}/config.yaml")
        if (!file.isFile) {
            dialog(activity, "刷新隧道 IP", "找不到配置文件：${file.absolutePath}")
            return
        }

        val outcome = withContext(Dispatchers.IO) {
            try {
                rewrite(activity.applicationContext, file)
            } catch (e: Exception) {
                Log.w(TAG, "[XT] 刷新 IP 失败", e)
                Outcome.Failed(e.message ?: e.javaClass.simpleName)
            }
        }

        if (outcome is Outcome.Failed) {
            dialog(
                activity, "刷新隧道 IP 失败",
                outcome.reason + "\n\n检查：手机是否联网、xtunnel.server 的域名是否能解析。"
            )
            return
        }

        val change = (outcome as Outcome.Done).change

        // IP 没变就别折腾：重启一次要断网一两秒，没必要
        if (change.unchanged) {
            Log.i(TAG, "[XT] 隧道 IP 已是最新：${change.newIp}")
            dialog(
                activity, "隧道 IP 已是最新",
                "域名   ${change.host}\n" +
                    "IP     ${change.newIp}\n\n" +
                    "解析结果和配置里写的一致，不用改。\n" +
                    "如果还是连不上，问题不在 IP 上 —— 看日志页里 websocket 或通道相关的行。"
            )
            return
        }

        Log.i(TAG, "[XT] 隧道 IP 已更新 ${change.oldIp} -> ${change.newIp}")

        var restarted = false
        var restartFailed = false
        if (running) {
            try {
                activity.stopClashService()
                delay(1200)
                val request = activity.startClashService()
                if (request != null) {
                    activity.startActivity(request)
                }
                restarted = true
            } catch (e: Exception) {
                Log.w(TAG, "[XT] 重启服务失败", e)
                restartFailed = true
            }
        }

        val message = buildString {
            append("域名   ").append(change.host).append('\n')
            append("旧 IP  ").append(change.oldIp.ifBlank { "(空)" }).append('\n')
            append("新 IP  ").append(change.newIp).append("\n\n")
            if (change.probed) {
                append("已通过 443 端口连通性探测。")
            } else {
                append("⚠ 候选 IP 都没探测通，已按 DNS 结果写入。\n")
                append("如果仍连不上，先确认当前网络本身是通的。")
            }
            append('\n')
            when {
                restartFailed -> append("\n⚠ 自动重启失败，请手动把开关关掉再打开。")
                restarted -> append("\n服务已重启，立即生效。")
                !running -> append("\n服务当前没运行，下次启动时生效。")
            }
        }

        dialog(activity, "隧道 IP 已刷新", message)
    }

    private sealed class Outcome {
        data class Done(val change: Change) : Outcome()
        data class Failed(val reason: String) : Outcome()
    }

    private data class Change(
        val host: String,
        val oldIp: String,
        val newIp: String,
        val probed: Boolean,
        val unchanged: Boolean,
    )

    private fun rewrite(context: Context, file: File): Outcome {
        val text = file.readText()
        val lines = text.split("\n")

        val range = xtunnelRange(lines)
            ?: return Outcome.Failed("配置里找不到 xtunnel 段，没法安全改写。")

        val host = SERVER_RE.find(text)?.groupValues?.get(1)
            ?: return Outcome.Failed("配置里没找到 xtunnel.server，或者不是 wss:// 形式。")

        val (candidates, network) = resolve(context, host)
        if (candidates.isEmpty()) {
            return Outcome.Failed("解析 $host 没有拿到任何 IPv4 地址。")
        }

        // 优先选 443 能连通的；全都不通就退回 DNS 原始顺序（可能是探测被中间设备干扰）
        val reachable = candidates.filter { probe(network, it) }
        val chosen = (if (reachable.isNotEmpty()) reachable else candidates).take(MAX_IPS)
        val newIp = chosen.joinToString(",")

        val oldIp = currentIp(lines, range)
        // 顺序不同但集合相同也算没变（DNS 每次返回的先后不一定一样）
        val unchanged = oldIp.isNotBlank() &&
            oldIp.split(",").map { it.trim() }.filter { it.isNotEmpty() }.toSet() ==
            newIp.split(",").map { it.trim() }.filter { it.isNotEmpty() }.toSet()

        if (unchanged) {
            return Outcome.Done(Change(host, oldIp, newIp, reachable.isNotEmpty(), true))
        }

        val updated = replaceIp(lines, range, newIp)
            ?: return Outcome.Failed("改写 xtunnel.ip 失败。")

        // 先写临时文件再改名，避免写一半掉电把配置弄坏
        val tmp = File(file.parentFile, "config.yaml.xttmp")
        tmp.writeText(updated)
        if (!tmp.renameTo(file)) {
            tmp.copyTo(file, overwrite = true)
            tmp.delete()
        }

        return Outcome.Done(Change(host, oldIp, newIp, reachable.isNotEmpty(), false))
    }

    /** 取出 xtunnel 段里当前写死的 ip，用于回显。 */
    private fun currentIp(lines: List<String>, range: Pair<Int, Int>): String {
        for (i in range.first + 1 until range.second) {
            val trimmed = lines[i].trimStart()
            if (trimmed.startsWith("ip:")) {
                return trimmed.removePrefix("ip:").trim()
            }
        }
        return ""
    }

    /** 定位 `xtunnel:` 段的 [起始行, 结束行)。 */
    private fun xtunnelRange(lines: List<String>): Pair<Int, Int>? {
        val start = lines.indexOfFirst { it.trimEnd() == "xtunnel:" }
        if (start < 0) return null

        var end = lines.size
        for (i in start + 1 until lines.size) {
            val line = lines[i]
            if (line.isBlank()) continue
            // 顶层 key：顶格且不是列表项
            if (!line[0].isWhitespace() && !line.startsWith("-")) {
                end = i
                break
            }
        }
        return start to end
    }

    /**
     * 改写 `xtunnel.ip`。
     *
     * 用逐行处理而不是正则 `\s*`：后者会把换行一起吃掉（之前踩过这个坑，
     * 导致整段配置结构被破坏）。
     */
    private fun replaceIp(
        source: List<String>,
        range: Pair<Int, Int>,
        newIp: String,
    ): String? {
        val lines = source.toMutableList()

        var indent = "  "
        var serverLine = -1
        var ipLine = -1

        for (i in range.first + 1 until range.second) {
            val line = lines[i]
            val trimmed = line.trimStart()
            if (trimmed.startsWith("server:")) {
                serverLine = i
                indent = line.takeWhile { it == ' ' || it == '\t' }
            }
            if (trimmed.startsWith("ip:")) {
                ipLine = i
            }
        }

        if (ipLine >= 0) {
            lines[ipLine] = indent + "ip: " + newIp
        } else {
            val at = if (serverLine >= 0) serverLine + 1 else range.first + 1
            lines.add(at, indent + "ip: " + newIp)
        }

        return lines.joinToString("\n")
    }

    /**
     * 在物理网络上解析域名。
     *
     * VPN 开启时 `InetAddress.getAllByName` 走的是 mihomo 的 DNS，
     * 境外域名按 respect-rules 交给代理（就是这条隧道），会死锁或拿到 fake-ip。
     * 所以这里挑一个带 INTERNET 且 NOT_VPN 的网络来查。
     */
    private fun resolve(context: Context, host: String): Pair<List<String>, Network?> {
        val cm = context.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager

        if (cm != null && Build.VERSION.SDK_INT >= Build.VERSION_CODES.LOLLIPOP) {
            val networks = try {
                cm.allNetworks.filter { network ->
                    val caps = cm.getNetworkCapabilities(network) ?: return@filter false
                    caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET) &&
                        caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
                }
            } catch (e: Exception) {
                Log.w(TAG, "[XT] 枚举网络失败", e)
                emptyList()
            }

            for (network in networks) {
                try {
                    val addrs = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.LOLLIPOP_MR1) {
                        network.getAllByName(host)
                    } else {
                        InetAddress.getAllByName(host)
                    }
                    val v4 = addrs.mapNotNull { it.hostAddress }.filterNot { it.contains(":") }
                    if (v4.isNotEmpty()) {
                        Log.i(TAG, "[XT] 解析 $host -> ${v4.joinToString(",")}")
                        return v4 to network
                    }
                } catch (e: Exception) {
                    Log.w(TAG, "[XT] 在物理网络上解析失败", e)
                }
            }
        }

        // 兜底：没有可用的物理网络（或没有权限）时退回系统解析
        return try {
            val v4 = InetAddress.getAllByName(host)
                .mapNotNull { it.hostAddress }
                .filterNot { it.contains(":") }
            v4 to null
        } catch (e: Exception) {
            Log.w(TAG, "[XT] 系统解析失败", e)
            emptyList<String>() to null
        }
    }

    /** 通过指定网络的 socketFactory 连一下 443，绕开 VPN。 */
    private fun probe(network: Network?, ip: String): Boolean {
        return try {
            val socket = network?.socketFactory?.createSocket() ?: Socket()
            socket.use {
                it.connect(InetSocketAddress(ip, PROBE_PORT), PROBE_TIMEOUT_MS)
            }
            true
        } catch (e: Exception) {
            false
        }
    }

    private fun dialog(activity: Activity, title: String, message: String) {
        activity.runOnUiThread {
            try {
                AlertDialog.Builder(activity)
                    .setTitle(title)
                    .setMessage(message)
                    .setPositiveButton(android.R.string.ok, null)
                    .show()
            } catch (e: Exception) {
                // Activity 已经销毁，忽略
                Log.w(TAG, "[XT] 弹窗失败", e)
            }
        }
    }
}
