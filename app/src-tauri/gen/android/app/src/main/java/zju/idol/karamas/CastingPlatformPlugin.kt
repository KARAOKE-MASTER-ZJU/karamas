package zju.idol.karamas

import android.app.Activity
import android.content.Intent
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.wifi.WifiManager
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.ResultReceiver
import android.os.SystemClock
import android.webkit.WebView
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import app.tauri.PermissionState
import app.tauri.annotation.Command
import app.tauri.annotation.InvokeArg
import app.tauri.annotation.Permission
import app.tauri.annotation.PermissionCallback
import app.tauri.annotation.TauriPlugin
import app.tauri.plugin.Invoke
import app.tauri.plugin.JSArray
import app.tauri.plugin.JSObject
import app.tauri.plugin.Plugin
import app.tauri.plugin.PluginManager
import org.json.JSONObject
import kotlin.concurrent.thread

@InvokeArg
class StartCastingArgs {
    var roomId: String = ""
}

@InvokeArg
class CellularInternetArgs {
    var enabled: Boolean = false
}

@TauriPlugin(
    permissions = [
        Permission(strings = ["android.permission.ACCESS_LOCAL_NETWORK"], alias = "localNetwork"),
        Permission(strings = ["android.permission.POST_NOTIFICATIONS"], alias = "notifications")
    ]
)
class CastingPlatformPlugin(private val activity: Activity) : Plugin(activity) {
    private val updater = AppUpdater(activity)
    private val routing = NetworkRouting.get(activity)
    private val playback: PlaybackPresentation
        get() = (PluginManager.activity as MainActivity).playbackPresentation

    @Command
    fun preparePlaybackOutput(invoke: Invoke) = playbackCommand(invoke) { args ->
        playback.prepare(args.output)
        invoke.resolve()
    }

    @Command
    fun attachPlaybackOutput(invoke: Invoke) = playbackCommand(invoke) { args ->
        playback.attachOutput(args.output)
        invoke.resolve()
    }

    @Command
    fun sendControllerMessage(invoke: Invoke) = playbackCommand(invoke) { args ->
        playback.send(args.token, args.message)
        invoke.resolve()
    }

    @Command
    fun identifyPlaybackDisplays(invoke: Invoke) = playbackCommand(invoke) { args ->
        playback.identify(args.displayIds) { invoke.resolve() }
    }

    private fun playbackCommand(invoke: Invoke, action: (PlaybackOutputArgs) -> Unit) {
        try { action(invoke.parseArgs(PlaybackOutputArgs::class.java)) }
        catch (error: Exception) { invoke.reject(error.message ?: "播放窗口操作失败。", "ANDROID_PRESENTATION") }
    }

    override fun load(webView: WebView) {
        routing.start(this)
    }

    @Command
    fun cellularInternet(invoke: Invoke) = invoke.resolve(cellularState())

    @Command
    fun setCellularInternet(invoke: Invoke) {
        val enabled = invoke.parseArgs(CellularInternetArgs::class.java).enabled
        routing.setCellularInternet(enabled)
        // 移动数据通常一两秒内接通，等它接通后再返回，界面据此提示。
        thread(name = "CellularInternet") {
            val deadline = SystemClock.elapsedRealtime() + CELLULAR_WAIT_MS
            while (enabled && !routing.state().active && SystemClock.elapsedRealtime() < deadline) {
                Thread.sleep(200)
            }
            invoke.resolve(cellularState())
        }
    }

    private fun cellularState(): JSObject {
        val state = routing.state()
        return JSObject().put("enabled", state.enabled).put("active", state.active)
    }

    @Command
    fun updateVersion(invoke: Invoke) = updater.version(invoke)

    @Command
    fun installUpdate(invoke: Invoke) = updater.install(invoke)

    @Command
    fun listPlaybackDisplays(invoke: Invoke) {
        try {
            val displays = playback.displays()
                .map { display ->
                    val mode = display.mode
                    JSObject().apply {
                        put("id", "screen:${display.displayId}")
                        put("name", display.name)
                        put("width", mode.physicalWidth)
                        put("height", mode.physicalHeight)
                        put("builtIn", JSONObject.NULL)
                    }
                }
            invoke.resolve(JSObject().put("displays", JSArray(displays)))
        } catch (error: Exception) {
            invoke.reject("无法读取屏幕列表：${error.message}", "DISPLAY_DISCOVERY")
        }
    }

    private data class PendingPermission(val alias: String, val invoke: Invoke)

    private val pendingPermissions = mutableListOf<PendingPermission>()
    private val startingServices = mutableSetOf<Invoke>()
    private var ssdpMulticastLock: WifiManager.MulticastLock? = null

    // Android 的 Wi-Fi 默认可能丢弃组播包。只在 DLNA 扫描期间放行。
    @Command
    @Synchronized
    fun acquireSsdpMulticast(invoke: Invoke) {
        try {
            val lock = ssdpMulticastLock ?: run {
                val wifi = activity.applicationContext.getSystemService(WifiManager::class.java)
                    ?: error("无法访问 Wi-Fi 服务")
                wifi.createMulticastLock("KARAMAS:SSDP")
            }
            lock.acquire()
            ssdpMulticastLock = lock
            invoke.resolve()
        } catch (error: Exception) {
            invoke.reject(error.message ?: "无法接收 Wi-Fi 组播")
        }
    }

    @Command
    @Synchronized
    fun releaseSsdpMulticast(invoke: Invoke) {
        val lock = ssdpMulticastLock
        if (lock != null && lock.isHeld) {
            lock.release()
            if (!lock.isHeld) ssdpMulticastLock = null
        }
        invoke.resolve()
    }

    private fun hasLocalNetworkAccess(): Boolean =
        Build.VERSION.SDK_INT < 37 || activity.applicationInfo.targetSdkVersion < 37 ||
            getPermissionState("localNetwork") == PermissionState.GRANTED

    @Command
    fun ensureAccess(invoke: Invoke) {
        if (hasLocalNetworkAccess()) resolveNetwork(invoke)
        else enqueuePermission("localNetwork", invoke)
    }

    @Command
    fun startCasting(invoke: Invoke) {
        val permission = getPermissionState("notifications")
        // 可选权限只在首次使用时询问，拒绝后继续投屏。
        if (Build.VERSION.SDK_INT >= 33 && permission == PermissionState.PROMPT) {
            enqueuePermission("notifications", invoke)
        } else {
            startService(invoke)
        }
    }

    // Tauri 只保存一个权限回调：同类申请合并，不同权限依次申请。
    private fun enqueuePermission(alias: String, invoke: Invoke) {
        pendingPermissions.add(PendingPermission(alias, invoke))
        if (pendingPermissions.size == 1) requestNextPermission()
    }

    private fun requestNextPermission() {
        val request = pendingPermissions.firstOrNull() ?: return
        try {
            requestPermissionForAlias(request.alias, request.invoke, "permissionResult")
        } catch (error: Exception) {
            takePermissionRequests(request.alias).forEach {
                it.invoke.reject("无法申请权限：${error.message}")
            }
            requestNextPermission()
        }
    }

    @PermissionCallback
    private fun permissionResult(@Suppress("UNUSED_PARAMETER") invoke: Invoke) {
        val alias = pendingPermissions.firstOrNull()?.alias ?: return
        takePermissionRequests(alias).forEach {
            if (alias == "notifications") {
                // Android 允许拒绝通知权限后启动前台服务。
                startService(it.invoke)
            } else if (hasLocalNetworkAccess()) {
                resolveNetwork(it.invoke)
            } else {
                it.invoke.reject("请允许访问本地网络，才能搜索和连接投屏设备。", "LOCAL_NETWORK_DENIED")
            }
        }
        requestNextPermission()
    }

    private fun takePermissionRequests(alias: String): List<PendingPermission> {
        val requests = pendingPermissions.filter { it.alias == alias }
        pendingPermissions.removeAll { it.alias == alias }
        return requests
    }

    private fun startService(invoke: Invoke) {
        try {
            val args = invoke.parseArgs(StartCastingArgs::class.java)
            val receiver = object : ResultReceiver(Handler(Looper.getMainLooper())) {
                override fun onReceiveResult(resultCode: Int, resultData: Bundle?) {
                    if (!startingServices.remove(invoke)) return
                    if (resultCode == 0) invoke.resolve()
                    else invoke.reject(resultData?.getString("error") ?: "无法启动后台投屏服务", "ANDROID_SERVICE")
                }
            }
            startingServices.add(invoke)
            val intent = Intent(activity, CastingService::class.java)
                .putExtra(CastingService.EXTRA_ROOM, args.roomId)
                .putExtra(CastingService.EXTRA_RESULT, receiver)
            ContextCompat.startForegroundService(activity, intent)
        } catch (error: Exception) {
            startingServices.remove(invoke)
            invoke.reject("无法启动后台投屏服务：${error.message}", "ANDROID_SERVICE")
        }
    }

    @Command
    fun stopCasting(invoke: Invoke) {
        activity.stopService(Intent(activity, CastingService::class.java))
        invoke.resolve()
    }

    @Command
    fun moveToBackground(invoke: Invoke) {
        activity.moveTaskToBack(true)
        invoke.resolve()
    }

    private fun resolveNetwork(invoke: Invoke) {
        val result = JSObject()
        try {
            val manager = activity.getSystemService(ConnectivityManager::class.java)
            val network = manager.activeNetwork
            val capabilities = manager.getNetworkCapabilities(network)
            val properties = manager.getLinkProperties(network)
            result.put("wifi", capabilities?.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) == true)
            result.put("vpn", capabilities?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true)
            result.put("interfaceName", properties?.interfaceName ?: JSONObject.NULL)
            result.put("addresses", JSArray(properties?.linkAddresses?.map { it.toString() } ?: emptyList<String>()))
            invoke.resolve(result)
        } catch (error: Exception) {
            invoke.reject("无法读取网络状态：${error.message}")
        }
    }

    @Synchronized
    override fun onDestroy(activity: AppCompatActivity) {
        routing.stop(this)
        ssdpMulticastLock?.let { lock ->
            while (lock.isHeld) lock.release()
        }
        ssdpMulticastLock = null
        val requests = pendingPermissions.map { it.invoke } + startingServices
        pendingPermissions.clear()
        startingServices.clear()
        requests.forEach {
            it.reject("页面已关闭，操作已取消，请重试。", "ANDROID_CANCELLED")
        }
    }

    private companion object {
        const val CELLULAR_WAIT_MS = 8_000L
    }
}
