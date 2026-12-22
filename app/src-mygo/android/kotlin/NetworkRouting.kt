package dev.mygo

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.net.TetheringInterface
import android.net.TetheringManager
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.util.Log
import androidx.annotation.RequiresApi
import org.json.JSONArray
import org.json.JSONObject

/**
 * 把本机各网络的类型、地址和句柄报告给 Go。开启双网分流时申请移动数据并设为进程默认网络，
 * 发往投屏设备的连接仍由 Go 按地址绑定到所在局域网。所有回调都在主线程。
 */
internal class NetworkRouting(private val context: Context) {
    private class Entry(var kind: String?, var properties: LinkProperties?)

    private val manager = context.getSystemService(ConnectivityManager::class.java)
    private val preferences = context.getSharedPreferences("network_routing", Context.MODE_PRIVATE)
    private val main = Handler(Looper.getMainLooper())
    private val networks = linkedMapOf<Network, Entry>()
    private var hotspots = emptyList<String>()

    private var watcher: ConnectivityManager.NetworkCallback? = null
    // 类型写成 Any，旧系统上不加载 TetheringManager 相关的类。
    private var hotspotWatcher: Any? = null
    private var cellularRequest: ConnectivityManager.NetworkCallback? = null
    private var cellular: Network? = null

    val active get() = cellular != null
    private val enabled get() = preferences.getBoolean(KEY_CELLULAR, false)

    fun state(): JSONObject = JSONObject().put("enabled", enabled).put("active", active)

    fun start() {
        if (watcher != null) return
        watchNetworks()
        if (Build.VERSION.SDK_INT >= 36) watchHotspot()
        if (enabled) requestCellular()
    }

    fun stop() {
        watcher?.let(::unregister)
        watcher = null
        networks.clear()
        if (Build.VERSION.SDK_INT >= 36) stopWatchingHotspot()
        hotspots = emptyList()
        releaseCellular()
        report()
    }

    fun setCellularInternet(enabled: Boolean) {
        preferences.edit().putBoolean(KEY_CELLULAR, enabled).apply()
        if (enabled) requestCellular() else releaseCellular()
    }

    private fun requestCellular() {
        if (cellularRequest != null) return
        // 连着 WLAN 时，系统只在有请求的情况下保持移动数据在线。
        val request = NetworkRequest.Builder()
            .addTransportType(NetworkCapabilities.TRANSPORT_CELLULAR)
            .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .build()
        val callback = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) {
                if (cellularRequest !== this) return
                // 域名解析和网页走进程默认网络；Go 自己的连接按句柄绑定。
                if (manager.bindProcessToNetwork(network)) cellular = network
                else Log.w(TAG, "无法将联网请求切到移动数据")
                report()
            }

            override fun onLost(network: Network) {
                if (cellular == network) unbind()
            }
        }
        try {
            manager.requestNetwork(request, callback, main)
            cellularRequest = callback
        } catch (error: RuntimeException) {
            Log.w(TAG, "无法申请移动数据", error)
        }
    }

    private fun releaseCellular() {
        cellularRequest?.let(::unregister)
        cellularRequest = null
        unbind()
    }

    private fun unbind() {
        if (cellular == null) return
        manager.bindProcessToNetwork(null)
        cellular = null
        report()
    }

    private fun unregister(callback: ConnectivityManager.NetworkCallback) {
        runCatching { manager.unregisterNetworkCallback(callback) }
    }

    private fun watchNetworks() {
        // 不要求能上网，只连投屏设备的 WLAN 也要报告；默认条件会排除 VPN，这里一并去掉。
        val request = NetworkRequest.Builder()
            .removeCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .removeCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
            .build()
        val callback = object : ConnectivityManager.NetworkCallback() {
            private fun update(network: Network, change: Entry.() -> Unit) {
                if (watcher !== this) return
                networks.getOrPut(network) {
                    Entry(kind(manager.getNetworkCapabilities(network)), manager.getLinkProperties(network))
                }.change()
                report()
            }

            override fun onAvailable(network: Network) = update(network) {}

            // 信号强度等变化也会回调，类型不变时不报告。
            override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) {
                val kind = kind(capabilities)
                if (networks[network]?.kind != kind) update(network) { this.kind = kind }
            }

            override fun onLinkPropertiesChanged(network: Network, properties: LinkProperties) =
                update(network) { this.properties = properties }

            override fun onLost(network: Network) {
                if (watcher !== this) return
                networks.remove(network)
                report()
            }
        }
        try {
            // 注册后立即会收到现有网络，先记下回调再注册。
            watcher = callback
            manager.registerNetworkCallback(request, callback, main)
        } catch (error: RuntimeException) {
            watcher = null
            Log.w(TAG, "无法监听网络变化", error)
        }
    }

    /** 手机自己开的 Wi-Fi 热点不在网络列表里，Android 16 起系统会报告正在共享的网卡。 */
    @RequiresApi(36)
    private fun watchHotspot() {
        val manager = context.getSystemService(TetheringManager::class.java) ?: return
        val callback = object : TetheringManager.TetheringEventCallback {
            override fun onTetheredInterfacesChanged(interfaces: Set<TetheringInterface>) {
                if (hotspotWatcher !== this) return
                hotspots = interfaces.filter { it.type == TetheringManager.TETHERING_WIFI }.map { it.`interface` }
                report()
            }
        }
        try {
            hotspotWatcher = callback
            manager.registerTetheringEventCallback(context.mainExecutor, callback)
        } catch (error: RuntimeException) {
            hotspotWatcher = null
            Log.w(TAG, "无法监听 Wi-Fi 热点", error)
        }
    }

    @RequiresApi(36)
    private fun stopWatchingHotspot() {
        val callback = hotspotWatcher as? TetheringManager.TetheringEventCallback ?: return
        hotspotWatcher = null
        runCatching { context.getSystemService(TetheringManager::class.java)?.unregisterTetheringEventCallback(callback) }
    }

    /** 只取系统明确给出的类型；VPN 同时带着底层网络的类型，先判断。 */
    private fun kind(capabilities: NetworkCapabilities?): String? = when {
        capabilities == null -> null
        capabilities.hasTransport(NetworkCapabilities.TRANSPORT_VPN) -> "vpn"
        capabilities.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> "wifi"
        capabilities.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> "ethernet"
        capabilities.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> "cellular"
        else -> null
    }

    private fun report() {
        PluginHost.emit(
            KaramasPlugin.ID, "networks",
            JSONObject()
                .put("internet", cellular?.networkHandle ?: 0L)
                .put("hotspots", JSONArray(hotspots))
                .put("networks", JSONArray(networks.map { (network, entry) ->
                    JSONObject()
                        .put("handle", network.networkHandle)
                        .put("kind", entry.kind ?: "")
                        .put("addresses", addresses(entry.properties))
                })),
        )
    }

    private fun addresses(properties: LinkProperties?) = JSONArray(
        properties?.linkAddresses.orEmpty().mapNotNull { address ->
            address.address.hostAddress?.let { "${it.substringBefore('%')}/${address.prefixLength}" }
        },
    )

    /** 当前默认网络，写进日志供排查。 */
    fun defaultNetwork(): JSONObject {
        val network = manager.activeNetwork
        val properties = manager.getLinkProperties(network)
        return JSONObject()
            .put("kind", kind(manager.getNetworkCapabilities(network)) ?: "")
            .put("interface", properties?.interfaceName ?: "")
            .put("addresses", addresses(properties))
    }

    private companion object {
        const val TAG = "NetworkRouting"
        const val KEY_CELLULAR = "cellular_internet"
    }
}
