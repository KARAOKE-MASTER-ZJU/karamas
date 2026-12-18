use jni::EnvUnowned;
use jni::errors::ThrowRuntimeExAndDefault;
use jni::jni_mangle;
use jni::objects::{JObject, JString};
use serde::Deserialize;
use std::sync::atomic::{AtomicU8, Ordering};

/// 上次记录的联网线路：0 未记录，1 系统默认网络，2 移动数据。
static INTERNET: AtomicU8 = AtomicU8::new(0);

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct NetworkState {
    cellular_internet: bool,
    lan_networks: Vec<karamas_core::LanNetwork>,
}

/// `NetworkRouting.kt` 在网络变化时报告联网线路和可用的局域网。
#[jni_mangle("zju.idol.karamas.NetworkRouting")]
pub fn update_networks<'caller>(
    mut unowned_env: EnvUnowned<'caller>,
    _routing: JObject<'caller>,
    state: JString<'caller>,
) {
    unowned_env
        .with_env(|env| -> jni::errors::Result<()> {
            let state = state.try_to_string(env)?;
            match serde_json::from_str::<NetworkState>(&state) {
                Ok(state) => {
                    let internet = if state.cellular_internet { 2 } else { 1 };
                    if INTERNET.swap(internet, Ordering::Relaxed) != internet {
                        log::info!(
                            target: "ANDROID_NETWORK",
                            "联网请求走{}",
                            if state.cellular_internet { "移动数据" } else { "系统默认网络" }
                        );
                    }
                    karamas_core::set_lan_networks(&state.lan_networks);
                }
                Err(error) => {
                    log::warn!(target: "ANDROID_NETWORK", "无法解析网络状态：{error}，内容={state}")
                }
            }
            Ok(())
        })
        .resolve::<ThrowRuntimeExAndDefault>();
}

/// `NetworkRouting.kt` 在本机网络或其类型变化时报告各网络的类型和地址。
#[jni_mangle("zju.idol.karamas.NetworkRouting")]
pub fn update_host_networks<'caller>(
    mut unowned_env: EnvUnowned<'caller>,
    _routing: JObject<'caller>,
    networks: JString<'caller>,
) {
    unowned_env
        .with_env(|env| -> jni::errors::Result<()> {
            let networks = networks.try_to_string(env)?;
            match serde_json::from_str::<Vec<karamas_core::HostNetwork>>(&networks) {
                Ok(networks) => karamas_core::set_host_networks(&networks),
                Err(error) => {
                    log::warn!(target: "ANDROID_NETWORK", "无法解析本机网络类型：{error}，内容={networks}")
                }
            }
            Ok(())
        })
        .resolve::<ThrowRuntimeExAndDefault>();
}

/// `NetworkRouting.kt` 在 Android 16 起报告正在共享的 Wi-Fi 热点网卡名。
#[jni_mangle("zju.idol.karamas.NetworkRouting")]
pub fn update_hotspot_interfaces<'caller>(
    mut unowned_env: EnvUnowned<'caller>,
    _routing: JObject<'caller>,
    interfaces: JString<'caller>,
) {
    unowned_env
        .with_env(|env| -> jni::errors::Result<()> {
            let interfaces = interfaces.try_to_string(env)?;
            match serde_json::from_str::<Vec<String>>(&interfaces) {
                Ok(names) => karamas_core::set_hotspot_interfaces(&names),
                Err(error) => {
                    log::warn!(target: "ANDROID_NETWORK", "无法解析热点网卡：{error}，内容={interfaces}")
                }
            }
            Ok(())
        })
        .resolve::<ThrowRuntimeExAndDefault>();
}
