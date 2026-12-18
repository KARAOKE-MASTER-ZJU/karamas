//! 发往投屏设备的局域网连接。
//!
//! Android 开启双网分流时，进程的默认网络会切到移动数据。发往设备的连接按目标地址
//! 绑定到所在的局域网；目标不在已知局域网时交给系统路由，例如手机热点下的设备。

mod connector;
mod host_networks;
pub(crate) mod http;

pub(crate) use connector::LanConnector;
pub use host_networks::{HostNetwork, HostNetworkKind, set_host_networks, set_hotspot_interfaces};
pub(crate) use host_networks::{host_networks, hotspot_interfaces};

use serde::Deserialize;
use socket2::SockRef;
use std::net::IpAddr;
use std::sync::{PoisonError, RwLock};

/// 宿主报告的局域网：系统网络句柄和接口地址（`地址/前缀长度`）。
#[derive(Clone, Debug, Deserialize)]
pub struct LanNetwork {
    pub handle: u64,
    pub addresses: Vec<String>,
}

#[derive(Debug, PartialEq, Eq)]
struct Route {
    handle: u64,
    address: IpAddr,
    prefix: u8,
}

static ROUTES: RwLock<Vec<Route>> = RwLock::new(Vec::new());

/// 更新可用的局域网。宿主在网络连接、断开或地址变化时调用。
pub fn set_lan_networks(networks: &[LanNetwork]) {
    let summary = networks
        .iter()
        .map(|network| format!("{}（{}）", network.handle, network.addresses.join("，")))
        .collect::<Vec<_>>();
    log::info!(target: "LAN", "局域网：{}", summary.join("；"));
    let routes = routes(networks);
    *ROUTES.write().unwrap_or_else(PoisonError::into_inner) = routes;
    #[cfg(target_os = "android")]
    android::reset_warning();
}

fn routes(networks: &[LanNetwork]) -> Vec<Route> {
    networks
        .iter()
        .flat_map(|network| {
            network.addresses.iter().filter_map(move |address| {
                let route = parse_address(address).map(|(address, prefix)| Route {
                    handle: network.handle,
                    address,
                    prefix,
                });
                if route.is_none() {
                    log::warn!(target: "LAN", "忽略无法识别的网络地址：{address}");
                }
                route
            })
        })
        .collect()
}

fn parse_address(value: &str) -> Option<(IpAddr, u8)> {
    let (address, prefix) = value.split_once('/')?;
    // IPv6 链路本地地址可能带有 `%接口名`。
    let address = address.split('%').next()?.parse::<IpAddr>().ok()?;
    let prefix = prefix.parse::<u8>().ok()?;
    let max = if address.is_ipv4() { 32 } else { 128 };
    (prefix <= max).then_some((address.to_canonical(), prefix))
}

#[cfg(any(target_os = "android", test))]
fn same_prefix(a: &[u8], b: &[u8], prefix: u8) -> bool {
    let bytes = usize::from(prefix / 8);
    let bits = prefix % 8;
    a[..bytes] == b[..bytes] && (bits == 0 || (a[bytes] ^ b[bytes]) >> (8 - bits) == 0)
}

#[cfg(any(target_os = "android", test))]
fn contains(route: &Route, target: IpAddr) -> bool {
    match (route.address, target) {
        (IpAddr::V4(a), IpAddr::V4(b)) => same_prefix(&a.octets(), &b.octets(), route.prefix),
        (IpAddr::V6(a), IpAddr::V6(b)) => same_prefix(&a.octets(), &b.octets(), route.prefix),
        _ => false,
    }
}

/// 目标地址所在局域网的网络句柄；不在已知局域网时返回 0，表示由系统选择。
#[cfg(target_os = "android")]
fn network_for(target: IpAddr) -> u64 {
    pick(
        &ROUTES.read().unwrap_or_else(PoisonError::into_inner),
        target,
    )
}

#[cfg(any(target_os = "android", test))]
fn pick(routes: &[Route], target: IpAddr) -> u64 {
    let target = target.to_canonical();
    routes
        .iter()
        .filter(|route| contains(route, target))
        .max_by_key(|route| route.prefix)
        .map_or(0, |route| route.handle)
}

/// 在连接或发送前，让 socket 走目标地址所在的局域网。
pub(crate) fn bind_socket(socket: SockRef<'_>, target: IpAddr) {
    #[cfg(target_os = "android")]
    android::bind(socket, target);
    #[cfg(not(target_os = "android"))]
    let _ = (socket, target);
}

#[cfg(target_os = "android")]
mod android {
    use socket2::SockRef;
    use std::net::IpAddr;
    use std::os::fd::AsRawFd;
    use std::sync::atomic::{AtomicBool, Ordering};

    #[link(name = "android")]
    unsafe extern "C" {
        /// NDK `android/multinetwork.h`，API 23 起提供；句柄 0 表示不指定网络。
        fn android_setsocknetwork(network: u64, fd: std::ffi::c_int) -> std::ffi::c_int;
    }

    static WARNED: AtomicBool = AtomicBool::new(false);

    pub(super) fn reset_warning() {
        WARNED.store(false, Ordering::Relaxed);
    }

    pub(super) fn bind(socket: SockRef<'_>, target: IpAddr) {
        let handle = super::network_for(target);
        // SAFETY: fd 在调用期间由 socket 持有，函数只读取句柄并设置 socket 选项。
        if unsafe { android_setsocknetwork(handle, socket.as_raw_fd()) } == 0 {
            log::debug!(target: "LAN", "连接 {target} 使用网络 {handle}");
            return;
        }
        // 绑定失败时保留系统默认路由，例如受 VPN 限制无法指定网络。
        let error = std::io::Error::last_os_error();
        if WARNED.swap(true, Ordering::Relaxed) {
            log::debug!(target: "LAN", "无法为 {target} 指定网络 {handle}：{error}");
        } else {
            log::warn!(target: "LAN", "无法为 {target} 指定网络 {handle}，改由系统选择：{error}");
        }
    }
}

/// 读取投屏设备时使用局域网连接。UDN 作为可选属性读取，缺失的设备照常可用。
pub(crate) async fn device_from_url(url: ::http::Uri) -> Result<rupnp::Device, rupnp::Error> {
    rupnp::Device::from_url_with_connector(url, &["UDN"], LanConnector).await
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn devices_use_the_network_that_contains_them() {
        let routes = routes(&[
            LanNetwork {
                handle: 7,
                addresses: vec!["192.168.1.23/24".into(), "fe80::1%wlan0/64".into()],
            },
            LanNetwork {
                handle: 9,
                addresses: vec!["10.0.0.2/8".into(), "10.8.0.2/16".into(), "bad".into()],
            },
        ]);
        let pick = |target: &str| pick(&routes, target.parse().unwrap());
        assert_eq!(pick("192.168.1.200"), 7);
        assert_eq!(pick("::ffff:192.168.1.200"), 7);
        assert_eq!(pick("192.168.2.1"), 0);
        assert_eq!(pick("10.8.3.4"), 9);
        assert_eq!(pick("fe80::abcd"), 7);
        assert_eq!(pick("8.8.8.8"), 0);
    }
}
