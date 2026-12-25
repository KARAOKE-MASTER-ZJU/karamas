// KARAM@S 的 Android 能力，由 app/src-mygo/android 的 Go 代码调用。
package dev.mygo

import android.Manifest
import android.app.Activity
import android.app.Application
import android.content.Intent
import android.content.pm.PackageManager
import android.net.wifi.WifiManager
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.ResultReceiver
import android.os.SystemClock
import androidx.activity.ComponentActivity
import androidx.activity.OnBackPressedCallback
import org.json.JSONArray
import org.json.JSONObject

class KaramasPlugin : MyGoPlugin {
    private val context = PluginHost.context
    private val routing = NetworkRouting(context)
    private val playback = PlaybackPresentation()
    private val main = Handler(Looper.getMainLooper())
    private var multicastLock: WifiManager.MulticastLock? = null
    private var fullscreen: VideoFullscreenClient? = null

    // 等待权限或前台服务结果的调用。页面关闭后系统可能不再回复，由 activityEnded 结束。
    private val waiting = mutableSetOf<PluginReply>()

    private val backCallback = object : OnBackPressedCallback(false) {
        override fun handleOnBackPressed() = PluginHost.emit(ID, "back")
    }

    init {
        PluginHost.activity?.let(::activityStarted)
        (context as Application).registerActivityLifecycleCallbacks(object : Application.ActivityLifecycleCallbacks {
            override fun onActivityCreated(activity: Activity, state: Bundle?) {
                if (activity is MyGoActivity) activityStarted(activity)
            }

            override fun onActivityDestroyed(activity: Activity) {
                if (activity is MyGoActivity) activityEnded(activity)
            }

            override fun onActivityStarted(activity: Activity) {}
            override fun onActivityResumed(activity: Activity) {
                if (activity is MyGoActivity) takeBack(activity)
            }
            override fun onActivityPaused(activity: Activity) {}
            override fun onActivityStopped(activity: Activity) {}
            override fun onActivitySaveInstanceState(activity: Activity, state: Bundle) {}
        })
    }

    private fun activityStarted(activity: Activity) {
        routing.start()
        takeBack(activity)
    }

    // 最后注册的返回处理优先。MyGO 的处理在页面每次可见时重新注册，因此每次恢复到前台都要排到它后面。
    private fun takeBack(activity: Activity) {
        backCallback.remove()
        (activity as ComponentActivity).onBackPressedDispatcher.addCallback(backCallback)
    }

    private fun activityEnded(activity: Activity) {
        // 画面随页面移回应用，通知 Go 关闭控制界面。
        if (playback.close()) PluginHost.emit(ID, "playbackReturned")
        playback.endIdentify()
        fullscreen?.onHideCustomView()
        // 系统重建页面时保留会话，用户关闭页面时才结束。
        if (activity.isChangingConfigurations) return
        routing.stop()
        waiting.forEach { it.failure(pageClosed()) }
        waiting.clear()
        context.stopService(Intent(context, CastingService::class.java))
        PluginHost.emit(ID, "closed")
    }

    override fun call(method: String, args: JSONObject, reply: PluginReply) =
        answer(reply) { dispatch(method, args, reply) }

    // 操作中的错误作为调用结果返回。
    private fun answer(reply: PluginReply, operation: () -> Unit) {
        try {
            operation()
        } catch (error: PluginFailure) {
            reply.failure(error)
        } catch (error: Exception) {
            reply.failure(failure(error.message ?: error.toString()))
        }
    }

    private fun dispatch(method: String, args: JSONObject, reply: PluginReply) {
        when (method) {
            "ensureAccess" -> ensureAccess(reply)
            "acquireMulticast" -> reply.run { acquireMulticast(); success(null) }
            "releaseMulticast" -> reply.run { releaseMulticast(); success(null) }
            "cellularInternet" -> reply.success(routing.state())
            "setCellularInternet" -> setCellularInternet(args.getBoolean("enabled"), reply)
            "startCasting" -> startCasting(reply)
            "stopCasting" -> reply.run {
                context.stopService(Intent(context, CastingService::class.java))
                success(null)
            }
            "moveToBackground" -> reply.run { activity().moveTaskToBack(true); success(null) }
            "interceptBack" -> reply.run { backCallback.isEnabled = args.getBoolean("enabled"); success(null) }
            "versionCode" -> reply.success(versionCode(context))
            "installUpdate" -> reply.run {
                installUpdate(activity(), args.getString("path"), args.getLong("versionCode"))
                success(null)
            }
            "enableVideoFullscreen" -> reply.run {
                val web = document().web
                fullscreen = VideoFullscreenClient(checkNotNull(web.webChromeClient)).also { web.webChromeClient = it }
                success(null)
            }
            "displays" -> reply.success(JSONArray(playback.displays(activity()).map(playback::describe)))
            "identifyDisplays" -> playback.identify(activity(), args.getJSONArray("ids").strings()) { reply.success(null) }
            "coverPhone" -> reply.run { playback.cover(activity(), args.getString("output")); success(null) }
            "presentPlayback" -> args.getString("output").let { output ->
                playback.turnPhone(activity(), output) {
                    answer(reply) { playback.present(activity(), document(), output); reply.success(null) }
                }
            }
            "uncoverPhone" -> playback.uncover { reply.success(null) }
            "returnPlayback" -> reply.run { playback.close(); success(null) }
            else -> reply.failure(PluginFailure("NoMethod", method))
        }
    }

    private fun activity(): Activity = PluginHost.activity ?: throw pageClosed()

    // Android 17 起，访问局域网需要用户授权。
    private fun ensureAccess(reply: PluginReply) {
        if (Build.VERSION.SDK_INT < 37 || context.applicationInfo.targetSdkVersion < 37) {
            reply.success(routing.defaultNetwork())
            return
        }
        waiting += reply
        PluginHost.requestPermissions(arrayOf(LOCAL_NETWORK)) { granted ->
            waiting -= reply
            if (granted) reply.success(routing.defaultNetwork())
            else reply.failure(PluginFailure("LOCAL_NETWORK_DENIED", "请允许访问本地网络，才能搜索和连接投屏设备。"))
        }
    }

    // Android 的 Wi-Fi 默认可能丢弃组播包，只在搜索设备期间放行；同时进行的搜索各持有一次。
    private fun acquireMulticast() {
        val lock = multicastLock ?: context.getSystemService(WifiManager::class.java)
            .createMulticastLock("KARAMAS:SSDP").also { multicastLock = it }
        lock.acquire()
    }

    private fun releaseMulticast() {
        multicastLock?.let { if (it.isHeld) it.release() }
    }

    private fun setCellularInternet(enabled: Boolean, reply: PluginReply) {
        routing.setCellularInternet(enabled)
        // 移动数据通常一两秒内接通，等它接通后再返回，界面据此提示。
        val deadline = SystemClock.elapsedRealtime() + CELLULAR_WAIT_MS
        val check = object : Runnable {
            override fun run() {
                if (enabled && !routing.active && SystemClock.elapsedRealtime() < deadline) main.postDelayed(this, 200)
                else reply.success(routing.state())
            }
        }
        check.run()
    }

    private fun startCasting(reply: PluginReply) {
        val activity = activity()
        waiting += reply
        // 通知权限是可选的，只在用户没有拒绝过时询问；拒绝后照常启动前台服务。
        if (Build.VERSION.SDK_INT >= 33 &&
            activity.checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED &&
            !activity.shouldShowRequestPermissionRationale(Manifest.permission.POST_NOTIFICATIONS)
        ) {
            PluginHost.requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS)) { startService(reply) }
        } else {
            startService(reply)
        }
    }

    private fun startService(reply: PluginReply) {
        // 询问权限期间页面已关闭。
        if (reply !in waiting) return
        val receiver = object : ResultReceiver(main) {
            override fun onReceiveResult(code: Int, data: Bundle?) {
                waiting -= reply
                if (code == 0) reply.success(null)
                else reply.failure(failure(data?.getString("error") ?: "无法启动后台投屏服务"))
            }
        }
        try {
            context.startForegroundService(
                Intent(context, CastingService::class.java)
                    .putExtra(CastingService.EXTRA_RESULT, receiver),
            )
        } catch (error: Exception) {
            waiting -= reply
            reply.failure(failure("无法启动后台投屏服务：${error.message}"))
        }
    }

    companion object {
        const val ID = "karamas"
        private const val LOCAL_NETWORK = "android.permission.ACCESS_LOCAL_NETWORK"
        private const val CELLULAR_WAIT_MS = 8_000L
    }
}

internal fun failure(message: String) = PluginFailure("Karamas", message)

private fun pageClosed() = failure("页面已关闭，操作已取消，请重试。")

// 播放文档所在的窗口最先创建，一直保留到应用退出。
private fun document(): WebWindow =
    HostImpl.windows.values.filterIsInstance<WebWindow>().minByOrNull { it.id } ?: throw failure("主页面尚未加载。")

private fun JSONArray.strings() = List(length()) { getString(it) }
