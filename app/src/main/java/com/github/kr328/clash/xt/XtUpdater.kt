package com.github.kr328.clash.xt

import android.app.Activity
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.provider.Settings
import android.widget.Toast
import androidx.appcompat.app.AlertDialog
import androidx.core.content.FileProvider
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withContext
import org.json.JSONObject
import java.io.File
import java.net.HttpURLConnection
import java.net.URL
import kotlin.coroutines.resume
import com.github.kr328.clash.design.R as DesignR

/**
 * CMFA-XT 应用内升级。
 *
 * 官方 CMFA 没有任何更新检查逻辑，这里是定制分支独有的能力，全部代码都放在
 * `com.github.kr328.clash.xt` 包内，官方文件只做「插入一行调用」，便于 rebase upstream。
 *
 * 能覆盖安装的前提：包名（com.github.metacubex.clash.xt）与签名在所有 xt 版本间固定。
 * 版本号沿用 `2.11.37-xt.9` 形式：前半段跟随上游，`-xt.N` 是本分支迭代号。
 */
object XtUpdater {
    private const val REPO = "yeqinghui666/ClashMetaForAndroid-XT"
    private const val LATEST_API = "https://api.github.com/repos/$REPO/releases/latest"
    private const val USER_AGENT = "CMFA-XT-Updater"

    /** 自动检查节流，避免每次冷启动都打 GitHub API（未认证限 60 次/小时/IP）。 */
    private const val AUTO_CHECK_INTERVAL_MS = 6 * 60 * 60 * 1000L
    private const val PREF = "cmfa_xt_update"
    private const val KEY_LAST_CHECK = "last_check_at"
    private const val KEY_SKIPPED = "skipped_version"

    private data class Asset(val name: String, val url: String, val size: Long)

    private data class Release(val version: String, val notes: String, val asset: Asset?)

    // ==================== 对外入口 ====================
    //
    // 协程由本对象自己启动，调用方不需要 import kotlinx.coroutines.launch，
    // 官方文件里只留一行调用，减少 rebase 冲突面。

    /** 启动时静默检查：有新版本才弹窗；用户点过「以后再说」的版本不再打扰。 */
    fun checkSilently(scope: CoroutineScope, activity: Activity) {
        scope.launch { doCheckSilently(activity) }
    }

    /** 手动检查：无论有没有新版都给反馈。 */
    fun checkManually(scope: CoroutineScope, activity: Activity) {
        scope.launch { doCheckManually(activity) }
    }

    private suspend fun doCheckSilently(activity: Activity) {
        if (!shouldAutoCheck(activity)) return

        markChecked(activity)

        val release = fetchLatest() ?: return
        if (!isNewer(release.version, currentVersion(activity))) return
        if (skippedVersion(activity) == release.version) return

        promptInstall(activity, release)
    }

    private suspend fun doCheckManually(activity: Activity) {
        markChecked(activity)

        val release = fetchLatest()
        if (release == null) {
            toast(activity, DesignR.string.update_check_failed)
            return
        }

        val current = currentVersion(activity)
        if (!isNewer(release.version, current)) {
            toast(activity, activity.getString(DesignR.string.update_up_to_date, current))
            return
        }

        promptInstall(activity, release)
    }

    // ==================== 版本 ====================

    fun currentVersion(context: Context): String =
        try {
            context.packageManager.getPackageInfo(context.packageName, 0).versionName ?: ""
        } catch (e: Exception) {
            ""
        }

    /**
     * 支持 `2.11.37-xt.9`：先按点分数字比主版本，再比 -xt.N 的迭代号。
     * 上游升级到 2.11.38 后我们打 2.11.38-xt.1，比较结果依然是「更新」。
     */
    fun isNewer(remote: String, local: String): Boolean {
        val (remoteBase, remoteRev) = parseVersion(remote)
        val (localBase, localRev) = parseVersion(local)

        for (i in 0 until maxOf(remoteBase.size, localBase.size)) {
            val r = remoteBase.getOrElse(i) { 0 }
            val l = localBase.getOrElse(i) { 0 }
            if (r != l) return r > l
        }

        return remoteRev > localRev
    }

    private fun parseVersion(version: String): Pair<List<Int>, Int> {
        val parts = version.substringBefore('+').split("-xt.")
        val base = parts[0].split('.').mapNotNull { it.trim().toIntOrNull() }
        val rev = parts.getOrNull(1)?.trim()?.toIntOrNull() ?: 0

        return base to rev
    }

    // ==================== 查询 GitHub ====================

    /**
     * 先走 API（能拿到 release 正文），失败再走 302 兜底。
     *
     * 未认证的 GitHub API 只有 60 次/小时/IP，国内运营商 NAT 下很容易被别人用光，
     * 所以必须有一条不依赖 API 的路。
     */
    private suspend fun fetchLatest(): Release? = fetchViaApi() ?: fetchViaRedirect()

    private suspend fun fetchViaApi(): Release? = withContext(Dispatchers.IO) {
        var conn: HttpURLConnection? = null

        try {
            conn = (URL(LATEST_API).openConnection() as HttpURLConnection).apply {
                connectTimeout = 10_000
                readTimeout = 15_000
                setRequestProperty("Accept", "application/vnd.github+json")
                setRequestProperty("User-Agent", USER_AGENT)
            }

            if (conn.responseCode != HttpURLConnection.HTTP_OK) return@withContext null

            val json = JSONObject(conn.inputStream.bufferedReader().use { it.readText() })
            val version = json.optString("tag_name").removePrefix("v").trim()
            if (version.isEmpty()) return@withContext null

            Release(
                version = version,
                // 注意：Android 的 optString 对 JSON null 会返回字符串 "null"，
                // release 没填正文时弹窗里就会出现一个 "null"，这里必须走 opt + as?
                notes = (json.opt("body") as? String)?.trim() ?: "",
                asset = pickAsset(json),
            )
        } catch (e: Exception) {
            null
        } finally {
            conn?.disconnect()
        }
    }

    /** 按设备首选 ABI 挑 APK，匹配不到退回 universal。 */
    private fun pickAsset(json: JSONObject): Asset? {
        val assets = json.optJSONArray("assets") ?: return null
        val abi = Build.SUPPORTED_ABIS.firstOrNull() ?: "arm64-v8a"

        var exact: Asset? = null
        var universal: Asset? = null

        for (i in 0 until assets.length()) {
            val a = assets.optJSONObject(i) ?: continue
            val name = a.optString("name")
            if (!name.endsWith(".apk")) continue

            val asset = Asset(name, a.optString("browser_download_url"), a.optLong("size"))

            // 用 -abi- 包住比较，否则 "x86" 会误命中 "x86_64"
            when {
                name.contains("-$abi-") -> exact = asset
                name.contains("-universal-") -> universal = asset
            }
        }

        return exact ?: universal
    }

    /**
     * 不依赖 API 的兜底：`/releases/latest` 是普通 302，重定向目标里带着 tag，
     * 再按 CI 的产物命名约定拼出下载地址（`archivesBaseName = cmfa-$versionName` + ABI splits）。
     */
    private suspend fun fetchViaRedirect(): Release? = withContext(Dispatchers.IO) {
        var conn: HttpURLConnection? = null

        try {
            conn = (URL("https://github.com/$REPO/releases/latest").openConnection() as HttpURLConnection).apply {
                connectTimeout = 10_000
                readTimeout = 15_000
                instanceFollowRedirects = false
                setRequestProperty("User-Agent", USER_AGENT)
            }

            if (conn.responseCode !in 300..399) return@withContext null

            val tag = (conn.getHeaderField("Location") ?: return@withContext null)
                .substringAfterLast("/tag/", "")

            if (tag.isEmpty()) return@withContext null

            val version = tag.removePrefix("v").trim()
            val abi = Build.SUPPORTED_ABIS.firstOrNull() ?: "arm64-v8a"

            // 先精确 ABI，再 universal
            for (suffix in listOf(abi, "universal")) {
                val name = "cmfa-$version-meta-$suffix-release.apk"
                val url = "https://github.com/$REPO/releases/download/$tag/$name"
                val size = probeSize(url)

                // -1 = 存在但拿不到大小（下载时用连接自带的 contentLength）
                if (size != 0L) {
                    return@withContext Release(version, "", Asset(name, url, maxOf(size, 0L)))
                }
            }

            null
        } catch (e: Exception) {
            null
        } finally {
            conn?.disconnect()
        }
    }

    /**
     * 用 `Range: bytes=0-0` 探一下这个地址存不存在，顺便拿到总大小。
     * 不用 HEAD —— 部分实现不会跟着 302 走。
     *
     * @return 总字节数；-1 表示存在但读不到大小；0 表示不存在
     */
    private fun probeSize(url: String): Long {
        var conn: HttpURLConnection? = null

        return try {
            conn = (URL(url).openConnection() as HttpURLConnection).apply {
                connectTimeout = 10_000
                readTimeout = 15_000
                setRequestProperty("User-Agent", USER_AGENT)
                setRequestProperty("Range", "bytes=0-0")
            }

            if (conn.responseCode !in 200..299) return 0L

            // Content-Range: bytes 0-0/47983841
            conn.getHeaderField("Content-Range")?.substringAfterLast('/')?.toLongOrNull() ?: -1L
        } catch (e: Exception) {
            0L
        } finally {
            conn?.disconnect()
        }
    }
    // ==================== 交互 ====================

    private suspend fun promptInstall(activity: Activity, release: Release) {
        val asset = release.asset
        if (asset == null) {
            toast(activity, DesignR.string.update_no_asset)
            return
        }

        val current = currentVersion(activity)
        val notes = release.notes.take(600)

        val message = buildString {
            append(activity.getString(DesignR.string.update_found_message, current, release.version))
            if (notes.isNotEmpty()) {
                append("\n\n")
                append(notes)
            }
        }

        val confirmed = withContext(Dispatchers.Main) {
            askInstall(activity, message, release.version)
        }

        if (confirmed) {
            downloadAndInstall(activity, asset)
        }
    }

    /** 弹「下载并安装 / 以后再说」，挂起直到对话框关闭，返回是否点了安装。 */
    private suspend fun askInstall(
        activity: Activity,
        message: String,
        version: String,
    ): Boolean = suspendCancellableCoroutine { cont ->
        var accepted = false

        val dialog = AlertDialog.Builder(activity)
            .setTitle(DesignR.string.update_found_title)
            .setMessage(message)
            .setPositiveButton(DesignR.string.update_install) { _, _ -> accepted = true }
            .setNegativeButton(DesignR.string.update_later) { _, _ ->
                prefs(activity).edit().putString(KEY_SKIPPED, version).apply()
            }
            .create()

        dialog.setOnDismissListener {
            if (cont.isActive) cont.resume(accepted)
        }

        dialog.show()
    }

    private suspend fun downloadAndInstall(activity: Activity, asset: Asset) {
        val progress = withContext(Dispatchers.Main) {
            AlertDialog.Builder(activity)
                .setTitle(DesignR.string.update_downloading_title)
                .setMessage(activity.getString(DesignR.string.update_downloading, 0))
                .setCancelable(false)
                .create()
                .also { it.show() }
        }

        val file = withContext(Dispatchers.IO) {
            download(activity, asset) { percent ->
                activity.runOnUiThread {
                    progress.setMessage(
                        if (percent < 0) {
                            activity.getString(DesignR.string.update_downloading_unknown)
                        } else {
                            activity.getString(DesignR.string.update_downloading, percent)
                        }
                    )
                }
            }
        }

        withContext(Dispatchers.Main) {
            runCatching { progress.dismiss() }
        }

        if (file == null) {
            toast(activity, DesignR.string.update_download_failed)
            return
        }

        if (!canInstall(activity)) {
            withContext(Dispatchers.Main) {
                AlertDialog.Builder(activity)
                    .setTitle(DesignR.string.update_permission_title)
                    .setMessage(DesignR.string.update_permission_message)
                    .setPositiveButton(DesignR.string.update_go_settings) { _, _ ->
                        openInstallPermissionSettings(activity)
                    }
                    .setNegativeButton(DesignR.string.cancel, null)
                    .show()
            }
            return
        }

        if (!install(activity, file)) {
            toast(activity, DesignR.string.update_install_failed)
        }
    }

    private fun download(
        context: Context,
        asset: Asset,
        onProgress: (Int) -> Unit,
    ): File? {
        var conn: HttpURLConnection? = null

        try {
            // 文件名带资产名：既避免跨版本误用旧包，也避免用户授权安装后重来一次时重下 40+MB
            val target = File(context.cacheDir, "update-${asset.name}")

            if (target.exists()) {
                if (asset.size > 0 && target.length() == asset.size) return target
                target.delete()
            }

            // 顺手清掉历史版本留下的包，cacheDir 里不留垃圾
            context.cacheDir
                .listFiles { f -> f.name.startsWith("update") && f.name.endsWith(".apk") }
                ?.forEach { if (it != target) it.delete() }

            conn = (URL(asset.url).openConnection() as HttpURLConnection).apply {
                connectTimeout = 15_000
                readTimeout = 30_000
                setRequestProperty("User-Agent", USER_AGENT)
            }

            if (conn.responseCode != HttpURLConnection.HTTP_OK) return null

            val total = if (asset.size > 0) asset.size else conn.contentLength.toLong()

            conn.inputStream.use { input ->
                target.outputStream().use { output ->
                    val buf = ByteArray(64 * 1024)
                    var written = 0L
                    var lastPercent = -1

                    while (true) {
                        val n = input.read(buf)
                        if (n < 0) break

                        output.write(buf, 0, n)
                        written += n

                        if (total > 0) {
                            val percent = (written * 100 / total).toInt()
                            if (percent != lastPercent) {
                                lastPercent = percent
                                onProgress(percent)
                            }
                        } else {
                            onProgress(-1)
                        }
                    }

                    output.flush()
                }
            }

            // 太小或是被截断（长度对不上 release 里登记的大小）都当作失败，
            // 否则会把坏包丢给系统安装器
            if (target.length() < 1024 || (asset.size > 0 && target.length() != asset.size)) {
                target.delete()
                return null
            }

            return target
        } catch (e: Exception) {
            return null
        } finally {
            conn?.disconnect()
        }
    }

    // ==================== 安装 ====================

    private fun canInstall(context: Context): Boolean =
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            context.packageManager.canRequestPackageInstalls()
        } else {
            true
        }

    private fun openInstallPermissionSettings(context: Context) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            // 部分 ROM（实测 MIUI/HyperOS）会忽略 data 里的 package:，直接落到应用列表页，
            // 所以同时带上 EXTRA_PACKAGE_NAME，能识别的一方就会精确跳到本应用。
            runCatching {
                context.startActivity(
                    Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES)
                        .setData(Uri.parse("package:${context.packageName}"))
                        .putExtra(Intent.EXTRA_PACKAGE_NAME, context.packageName)
                        .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                )
            }.onFailure {
                // 再退一步：至少能进到本应用的详情页
                runCatching {
                    context.startActivity(
                        Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS)
                            .setData(Uri.parse("package:${context.packageName}"))
                            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                    )
                }
            }
        }
    }

    private fun install(context: Context, apk: File): Boolean =
        try {
            val uri = FileProvider.getUriForFile(
                context,
                "${context.packageName}.fileprovider",
                apk,
            )

            context.startActivity(
                Intent(Intent.ACTION_VIEW).apply {
                    setDataAndType(uri, "application/vnd.android.package-archive")
                    addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
                    addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                }
            )

            true
        } catch (e: Exception) {
            false
        }

    // ==================== 节流 / 忽略 ====================

    private fun shouldAutoCheck(context: Context): Boolean {
        val last = prefs(context).getLong(KEY_LAST_CHECK, 0L)

        return System.currentTimeMillis() - last > AUTO_CHECK_INTERVAL_MS
    }

    private fun markChecked(context: Context) {
        prefs(context).edit().putLong(KEY_LAST_CHECK, System.currentTimeMillis()).apply()
    }

    private fun skippedVersion(context: Context): String? =
        prefs(context).getString(KEY_SKIPPED, null)

    private fun prefs(context: Context) =
        context.getSharedPreferences(PREF, Context.MODE_PRIVATE)

    private fun toast(activity: Activity, resId: Int) {
        activity.runOnUiThread {
            Toast.makeText(activity, resId, Toast.LENGTH_SHORT).show()
        }
    }

    private fun toast(activity: Activity, text: CharSequence) {
        activity.runOnUiThread {
            Toast.makeText(activity, text, Toast.LENGTH_SHORT).show()
        }
    }
}
