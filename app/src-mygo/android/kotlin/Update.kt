package dev.mygo

import android.app.Activity
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.provider.Settings
import androidx.core.content.FileProvider
import androidx.core.content.pm.PackageInfoCompat
import java.io.File

internal fun versionCode(context: Context): Long =
    PackageInfoCompat.getLongVersionCode(context.packageManager.getPackageInfo(context.packageName, 0))

/** 唤起系统安装器；检查和下载由 Go 处理。 */
internal fun installUpdate(activity: Activity, path: String, version: Long) {
    val manager = activity.packageManager
    val info = manager.getPackageArchiveInfo(path, 0) ?: throw failure("无法读取安装包，请重新下载")
    if (info.packageName != activity.packageName || PackageInfoCompat.getLongVersionCode(info) != version ||
        version < versionCode(activity)
    ) throw failure("安装包版本不匹配，请重新检查更新")
    if (!manager.canRequestPackageInstalls()) {
        activity.startActivity(Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:${activity.packageName}")))
        throw failure("请允许安装此来源的应用，返回后再次点击安装。")
    }
    val uri = FileProvider.getUriForFile(activity, "${activity.packageName}.mygo.files", File(path))
    activity.startActivity(
        Intent(Intent.ACTION_VIEW)
            .setDataAndType(uri, "application/vnd.android.package-archive")
            .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION),
    )
}
