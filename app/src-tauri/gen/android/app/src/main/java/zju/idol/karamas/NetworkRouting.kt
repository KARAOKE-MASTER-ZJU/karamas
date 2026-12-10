package zju.idol.karamas

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.util.Log
import org.json.JSONArray
import org.json.JSONObject

/**
 * 开启双网分流时，把进程默认网络切到移动数据。WLAN 和以太网报告给 Rust，
 * 发往投屏设备的连接据此走设备所在的局域网。
 */
internal class NetworkRouting private constructor(context: Context) {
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

    private fun report() {
        val networks = JSONArray()
        for ((network, properties) in lanNetworks) {
            val addresses = JSONArray()
            properties?.linkAddresses?.forEach { address ->
                val host = address.address.hostAddress ?: return@forEach
                addresses.put("${host.substringBefore('%')}/${address.prefixLength}")
            }
            networks.put(JSONObject().put("handle", network.networkHandle).put("addresses", addresses))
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
