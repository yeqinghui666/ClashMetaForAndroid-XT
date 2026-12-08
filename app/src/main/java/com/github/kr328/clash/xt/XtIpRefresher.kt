package com.github.kr328.clash.xt

import android.app.Activity
import android.text.InputType
import android.util.Log
import android.widget.EditText
import android.widget.LinearLayout
import androidx.appcompat.app.AlertDialog
import com.github.kr328.clash.service.model.Profile
import com.github.kr328.clash.util.startClashService
import com.github.kr328.clash.util.stopClashService
import com.github.kr328.clash.util.withProfile
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withContext
import java.io.File
import kotlin.coroutines.resume

/**
 * CMFA-XT 手动更换隧道服务器 IP。
 *
 * 配置里 `xtunnel.ip` 写死了 Cloudflare 的接入地址，Cloudflare 换 IP 后旧地址会返回
 * 403 + error code 1034（客户端表现为 `websocket: bad handshake`）。
 * 官方 CMFA 没有内置编辑器，手机上改这一行要走「浏览文件 → 导入 → 保存」，
 * 很容易漏掉最后一步。这里提供一个输入框，填完直接写回配置并重启服务。
 *
 * 只做「读当前值 → 让用户改 → 写回 → 重启」，不自动解析域名：
 * 换哪个 IP 由人决定（比如从别的机器上 ping 出来、或者服务端告诉你）。
 * 输入框留空表示交给 xtunnel 内置的 bootstrap DNS 自动解析。
 *
 * 全部代码放在 `com.github.kr328.clash.xt` 包内，官方文件只做「插入一行调用」，
 * 便于 rebase upstream。
 */
object XtIpRefresher {
    private const val TAG = "ClashMetaForAndroid"

    fun edit(scope: CoroutineScope, activity: Activity, running: Boolean) {
        scope.launch { doEdit(activity, running) }
    }

    private suspend fun doEdit(activity: Activity, running: Boolean) {
        val profile = try {
            withProfile { queryActive() }
        } catch (e: Exception) {
            Log.w(TAG, "[XT] 查询激活配置失败", e)
            null
        }

        if (profile == null) {
            dialog(activity, "更换隧道 IP", "没有激活的配置，先在「配置」里选一个。")
            return
        }
        if (profile.type != Profile.Type.File) {
            dialog(
                activity, "更换隧道 IP",
                "当前配置是 ${profile.type} 类型，内容由订阅源决定，本地改不了。"
            )
            return
        }
        if (profile.ageSecretKey != null) {
            dialog(activity, "更换隧道 IP", "配置已加密，无法直接改写。")
            return
        }
        if (profile.pending) {
            dialog(
                activity, "更换隧道 IP",
                "这个配置还有未保存的修改。请先回属性页保存，再来改 IP。"
            )
            return
        }

        val file = File(activity.filesDir, "imported/${profile.uuid}/config.yaml")
        if (!file.isFile) {
            dialog(activity, "更换隧道 IP", "找不到配置文件：${file.absolutePath}")
            return
        }

        val lines = try {
            withContext(Dispatchers.IO) { file.readLines() }
        } catch (e: Exception) {
            dialog(activity, "更换隧道 IP", "读取配置失败：${e.message}")
            return
        }

        val range = xtunnelRange(lines)
        if (range == null) {
            dialog(activity, "更换隧道 IP", "配置里找不到 xtunnel 段，没法改写。")
            return
        }

        val current = currentIp(lines, range)

        val input = askIp(activity, current) ?: return

        val normalized = normalize(input)
        if (normalized == null) {
            dialog(
                activity, "格式不对",
                "要填 IPv4 地址，多个用英文逗号分隔，比如：\n" +
                    "172.67.214.232,104.21.91.92\n\n" +
                    "留空表示交给内置 DNS 自动解析。"
            )
            return
        }

        val updated = replaceIp(lines, range, normalized)
        if (updated == null) {
            dialog(activity, "更换隧道 IP", "改写 xtunnel.ip 失败。")
            return
        }

        try {
            withContext(Dispatchers.IO) {
                // 先写临时文件再改名，避免写一半掉电把配置弄坏
                val tmp = File(file.parentFile, "config.yaml.xttmp")
                tmp.writeText(updated)
                if (!tmp.renameTo(file)) {
                    tmp.copyTo(file, overwrite = true)
                    tmp.delete()
                }
            }
        } catch (e: Exception) {
            Log.w(TAG, "[XT] 写配置失败", e)
            dialog(activity, "更换隧道 IP", "写配置失败：${e.message}")
            return
        }

        Log.i(TAG, "[XT] 隧道 IP 已改为 ${normalized.ifBlank { "(自动解析)" }}（原 ${current.ifBlank { "空" }}）")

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
            append("原 IP  ").append(current.ifBlank { "(空)" }).append('\n')
            append("新 IP  ").append(normalized.ifBlank { "(留空，自动解析)" }).append("\n\n")
            when {
                restartFailed -> append("⚠ 自动重启失败，请手动把开关关掉再打开。")
                restarted -> append("服务已重启，立即生效。")
                !running -> append("服务当前没运行，下次启动时生效。")
            }
        }

        dialog(activity, "已更换", message)
    }

    /** 弹输入框，返回用户填的内容；取消返回 null。 */
    private suspend fun askIp(activity: Activity, current: String): String? =
        suspendCancellableCoroutine { cont ->
            activity.runOnUiThread {
                try {
                    val input = EditText(activity).apply {
                        inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_URI
                        setText(current)
                        setSelection(text.length)
                        hint = "留空 = 自动解析"
                    }

                    val padding = (16 * activity.resources.displayMetrics.density).toInt()
                    val container = LinearLayout(activity).apply {
                        orientation = LinearLayout.VERTICAL
                        setPadding(padding, padding / 2, padding, 0)
                        addView(input)
                    }

                    AlertDialog.Builder(activity)
                        .setTitle("更换隧道 IP")
                        .setMessage("填 Cloudflare 接入 IP，多个用英文逗号分隔。留空则交给内置 DNS 自动解析。")
                        .setView(container)
                        .setPositiveButton("保存") { _, _ ->
                            if (cont.isActive) cont.resume(input.text?.toString().orEmpty())
                        }
                        .setNegativeButton("取消") { _, _ ->
                            if (cont.isActive) cont.resume(null)
                        }
                        .setOnCancelListener {
                            if (cont.isActive) cont.resume(null)
                        }
                        .show()
                } catch (e: Exception) {
                    Log.w(TAG, "[XT] 弹输入框失败", e)
                    if (cont.isActive) cont.resume(null)
                }
            }
        }

    /**
     * 归一化输入：允许空（自动解析），否则必须是逗号分隔的 IPv4。
     * 返回 null 表示格式非法。
     */
    private fun normalize(raw: String): String? {
        val text = raw.trim()
        if (text.isEmpty()) return ""

        val parts = text.split(",", " ", "\n", "\t")
            .map { it.trim() }
            .filter { it.isNotEmpty() }

        if (parts.isEmpty()) return ""

        for (part in parts) {
            val segments = part.split(".")
            if (segments.size != 4) return null
            for (segment in segments) {
                val value = segment.toIntOrNull() ?: return null
                if (value < 0 || value > 255) return null
            }
        }

        return parts.joinToString(",")
    }

    /** 取出 xtunnel 段里当前写死的 ip。 */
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
     * 改写 `xtunnel.ip`。newIp 为空表示删掉这一行，交给内置 DNS 解析。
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

        if (newIp.isEmpty()) {
            if (ipLine >= 0) lines.removeAt(ipLine)
        } else if (ipLine >= 0) {
            lines[ipLine] = indent + "ip: " + newIp
        } else {
            val at = if (serverLine >= 0) serverLine + 1 else range.first + 1
            lines.add(at, indent + "ip: " + newIp)
        }

        return lines.joinToString("\n")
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
                Log.w(TAG, "[XT] 弹窗失败", e)
            }
        }
    }
}
