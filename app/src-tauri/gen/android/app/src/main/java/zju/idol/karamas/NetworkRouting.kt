package zju.idol.karamas

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.net.TetheringInterface
import android.net.TetheringManager
import android.os.Build
import androidx.annotation.RequiresApi
import android.util.Log
import org.json.JSONArray
import org.json.JSONObject

/**
 * 开启双网分流时，把进程默认网络切到移动数据。WLAN 和以太网报告给 Rust，
 * 发往投屏设备的连接据此走设备所在的局域网。另外报告本机各网络的类型，
 * 设备列表据此标出本机地址在哪种网络上。
 */
internal class NetworkRouting private constructor(private val context: Context) {
    data class State(val enabled: Boolean, val active: Boolean)

    private val manager = context.getSystemService(ConnectivityManager::class.java)
    private val preferences = context.getSharedPreferences("network_routing", Context.MODE_PRIVATE)
    private val lanNetworks = linkedMapOf<Network, LinkProperties?>()
    private var cellularCallback: ConnectivityManager.NetworkCallback? = null
    private var cellular: Network? = null
    // 页面重建时，旧插件可能晚于新插件销毁，只让最后启动的插件停止。
    private var owner: Any? = null

    private external fun updateNetworks(state: String)

    private var lanCallback: ConnectivityManager.NetworkCallback? = null

    private class HostNetwork(var kind: String?, var properties: LinkProperties?)
    private val hostNetworks = linkedMapOf<Network, HostNetwork>()
    private var hostCallback: ConnectivityManager.NetworkCallback? = null

    private external fun updateHostNetworks(networks: String)

    // 类型写成 Any，旧系统上不加载 TetheringManager 相关的类。
    private var tetheringCallback: Any? = null

    private external fun updateHotspotInterfaces(interfaces: String)

    @Synchronized
    fun start(owner: Any) {
        val started = this.owner != null
        this.owner = owner
        if (started) return
        val callback = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) {
                synchronized(this@NetworkRouting) {
                    if (lanCallback !== this) return
                    lanNetworks[network] = manager.getLinkProperties(network)
                    report()
                }
            }

            override fun onLinkPropertiesChanged(network: Network, properties: LinkProperties) {
                synchronized(this@NetworkRouting) {
                    if (lanCallback !== this) return
                    lanNetworks[network] = properties
                    report()
                }
            }

            override fun onLost(network: Network) {
                synchronized(this@NetworkRouting) {
                    if (lanCallback !== this) return
                    lanNetworks.remove(network)
                    report()
                }
            }
        }
        // 不要求能上网，只连投屏设备的 WLAN 也要报告。
        val request = NetworkRequest.Builder()
            .removeCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .addTransportType(NetworkCapabilities.TRANSPORT_WIFI)
            .addTransportType(NetworkCapabilities.TRANSPORT_ETHERNET)
            .build()
        try {
            manager.registerNetworkCallback(request, callback)
            lanCallback = callback
        } catch (error: RuntimeException) {
            Log.w(TAG, "无法监听局域网变化", error)
        }
        watchHostNetworks()
        if (Build.VERSION.SDK_INT >= 36) watchHotspot()
        if (enabled()) requestCellular()
    }

    @Synchronized
    fun stop(owner: Any) {
        if (this.owner !== owner) return
        this.owner = null
        lanCallback?.let { runCatching { manager.unregisterNetworkCallback(it) } }
        lanCallback = null
        releaseCellular()
        lanNetworks.clear()
        report()
        hostCallback?.let { runCatching { manager.unregisterNetworkCallback(it) } }
        hostCallback = null
        hostNetworks.clear()
        reportHostNetworks()
        if (Build.VERSION.SDK_INT >= 36) stopWatchingHotspot()
    }

    @Synchronized
    fun state() = State(enabled(), cellular != null)

    @Synchronized
    fun setCellularInternet(enabled: Boolean) {
        preferences.edit().putBoolean(KEY_CELLULAR, enabled).apply()
        if (enabled) requestCellular() else releaseCellular()
    }

    private fun enabled() = preferences.getBoolean(KEY_CELLULAR, false)

    private fun requestCellular() {
        if (cellularCallback != null) return
        val callback = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) {
                synchronized(this@NetworkRouting) {
                    if (cellularCallback !== this) return
                    if (manager.bindProcessToNetwork(network)) {
                        cellular = network
                    } else {
                        Log.w(TAG, "无法将联网请求切到移动数据")
                    }
                    report()
                }
            }

            override fun onLost(network: Network) {
                synchronized(this@NetworkRouting) {
                    if (cellular != network) return
                    manager.bindProcessToNetwork(null)
                    cellular = null
                    report()
                }
            }
        }
        // 连着 WLAN 时，系统只在有请求的情况下保持移动数据在线。
        val request = NetworkRequest.Builder()
            .addTransportType(NetworkCapabilities.TRANSPORT_CELLULAR)
            .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .build()
        try {
            manager.requestNetwork(request, callback)
            cellularCallback = callback
        } catch (error: RuntimeException) {
            Log.w(TAG, "无法申请移动数据", error)
        }
    }

    private fun releaseCellular() {
        val callback = cellularCallback ?: return
        cellularCallback = null
        runCatching { manager.unregisterNetworkCallback(callback) }
        if (cellular != null) {
            manager.bindProcessToNetwork(null)
            cellular = null
            report()
        }
    }

    /** 本机各网络的类型和地址，设备列表据此标出本机地址在哪种网络上。 */
    private fun watchHostNetworks() {
        val callback = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) {
                synchronized(this@NetworkRouting) {
                    if (hostCallback !== this) return
                    hostNetworks[network] = HostNetwork(
                        kind(manager.getNetworkCapabilities(network)),
                        manager.getLinkProperties(network),
                    )
                    reportHostNetworks()
                }
            }

            override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) {
                synchronized(this@NetworkRouting) {
                    if (hostCallback !== this) return
                    val entry = hostNetworks.getOrPut(network) {
                        HostNetwork(null, manager.getLinkProperties(network))
                    }
                    // 信号强度等变化也会回调，类型不变时不报告。
                    val kind = kind(capabilities)
                    if (entry.kind == kind) return
                    entry.kind = kind
                    reportHostNetworks()
                }
            }

            override fun onLinkPropertiesChanged(network: Network, properties: LinkProperties) {
                synchronized(this@NetworkRouting) {
                    if (hostCallback !== this) return
                    hostNetworks.getOrPut(network) {
                        HostNetwork(kind(manager.getNetworkCapabilities(network)), null)
                    }.properties = properties
                    reportHostNetworks()
                }
            }

            override fun onLost(network: Network) {
                synchronized(this@NetworkRouting) {
                    if (hostCallback !== this) return
                    hostNetworks.remove(network)
                    reportHostNetworks()
                }
            }
        }
        // 默认请求会排除 VPN，移动数据和 VPN 也要报告。
        val request = NetworkRequest.Builder()
            .removeCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .removeCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
            .build()
        try {
            manager.registerNetworkCallback(request, callback)
            hostCallback = callback
        } catch (error: RuntimeException) {
            Log.w(TAG, "无法监听本机网络类型", error)
        }
    }

    /** 手机自己开的 Wi-Fi 热点不在网络列表里，Android 16 起系统会报告正在共享的网卡。 */
    @RequiresApi(36)
    private fun watchHotspot() {
        val manager = context.getSystemService(TetheringManager::class.java) ?: return
        val callback = object : TetheringManager.TetheringEventCallback {
            override fun onTetheredInterfacesChanged(interfaces: Set<TetheringInterface>) {
                synchronized(this@NetworkRouting) {
                    if (tetheringCallback !== this) return
                    val names = JSONArray()
                    interfaces
                        .filter { it.type == TetheringManager.TETHERING_WIFI }
                        .forEach { names.put(it.`interface`) }
                    reportHotspot(names)
                }
            }
        }
        try {
            manager.registerTetheringEventCallback(context.mainExecutor, callback)
            tetheringCallback = callback
        } catch (error: RuntimeException) {
            Log.w(TAG, "无法监听 Wi-Fi 热点", error)
        }
    }

    @RequiresApi(36)
    private fun stopWatchingHotspot() {
        val callback = tetheringCallback as? TetheringManager.TetheringEventCallback ?: return
        tetheringCallback = null
        context.getSystemService(TetheringManager::class.java)?.let { manager ->
            runCatching { manager.unregisterTetheringEventCallback(callback) }
        }
        reportHotspot(JSONArray())
    }

    private fun reportHotspot(names: JSONArray) {
        try {
            updateHotspotInterfaces(names.toString())
        } catch (error: Throwable) {
            Log.w(TAG, "无法更新 Wi-Fi 热点网卡", error)
        }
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

    private fun reportHostNetworks() {
        val networks = JSONArray()
        for (entry in hostNetworks.values) {
            val kind = entry.kind ?: continue
            networks.put(JSONObject().put("kind", kind).put("addresses", addresses(entry.properties)))
        }
        try {
            updateHostNetworks(networks.toString())
        } catch (error: Throwable) {
            Log.w(TAG, "无法更新本机网络类型", error)
        }
    }

    private fun addresses(properties: LinkProperties?): JSONArray {
        val addresses = JSONArray()
        properties?.linkAddresses?.forEach { address ->
            val host = address.address.hostAddress ?: return@forEach
            addresses.put("${host.substringBefore('%')}/${address.prefixLength}")
        }
        return addresses
    }

    private fun report() {
        val networks = JSONArray()
        for ((network, properties) in lanNetworks) {
            networks.put(JSONObject().put("handle", network.networkHandle).put("addresses", addresses(properties)))
        }
        val state = JSONObject()
            .put("cellularInternet", cellular != null)
            .put("lanNetworks", networks)
        try {
            updateNetworks(state.toString())
        } catch (error: Throwable) {
            Log.w(TAG, "无法更新网络状态", error)
        }
    }

    companion object {
        private const val TAG = "NetworkRouting"
        private const val KEY_CELLULAR = "cellular_internet"

        @Volatile
        private var shared: NetworkRouting? = null

        fun get(context: Context): NetworkRouting =
            shared ?: synchronized(this) {
                shared ?: NetworkRouting(context.applicationContext).also { shared = it }
            }
    }
}
