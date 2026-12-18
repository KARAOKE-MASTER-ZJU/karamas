//! 宿主报告的本机网络类型，设备列表据此标出本机地址在哪种网络上。
use serde::{Deserialize, Serialize};
use std::net::IpAddr;
use std::sync::{PoisonError, RwLock};

/// 系统明确给出的网络类型。手机自己开的 Wi-Fi 热点只有系统报告了共享网卡时才有类型。
#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum HostNetworkKind {
    Wifi,
    Ethernet,
    Hotspot,
    Cellular,
    Vpn,
}

/// 宿主报告的一个本机网络：类型和接口地址（`地址/前缀长度`）。
#[derive(Clone, Debug, Deserialize)]
pub struct HostNetwork {
    pub kind: HostNetworkKind,
    pub addresses: Vec<String>,
}

static HOST_NETWORKS: RwLock<Vec<(IpAddr, HostNetworkKind)>> = RwLock::new(Vec::new());
static HOTSPOT_INTERFACES: RwLock<Vec<String>> = RwLock::new(Vec::new());

/// 更新系统报告的 Wi-Fi 热点网卡名。地址在读取时按网卡名查，热点刚开启时可能还没分配。
pub fn set_hotspot_interfaces(names: &[String]) {
    let mut current = HOTSPOT_INTERFACES
        .write()
        .unwrap_or_else(PoisonError::into_inner);
    if *current != names {
        log::info!(target: "LAN", "Wi-Fi 热点网卡：{}", names.join("，"));
        *current = names.to_vec();
    }
}

/// 当前报告的 Wi-Fi 热点网卡名。
pub(crate) fn hotspot_interfaces() -> Vec<String> {
    HOTSPOT_INTERFACES
        .read()
        .unwrap_or_else(PoisonError::into_inner)
        .clone()
}

/// 更新本机网络类型。宿主在网络连接、断开、类型或地址变化时调用。
pub fn set_host_networks(networks: &[HostNetwork]) {
    let entries: Vec<_> = networks
        .iter()
        .flat_map(|network| {
            network.addresses.iter().filter_map(move |address| {
                super::parse_address(address).map(|(address, _)| (address, network.kind))
            })
        })
        .collect();
    let mut current = HOST_NETWORKS
        .write()
        .unwrap_or_else(PoisonError::into_inner);
    if *current != entries {
        let summary: Vec<_> = entries
            .iter()
            .map(|(address, kind)| format!("{address}={kind:?}"))
            .collect();
        log::info!(target: "LAN", "本机网络类型：{}", summary.join("，"));
        *current = entries;
    }
}

/// 当前报告的本机地址和网络类型。
pub(crate) fn host_networks() -> Vec<(IpAddr, HostNetworkKind)> {
    HOST_NETWORKS
        .read()
        .unwrap_or_else(PoisonError::into_inner)
        .clone()
}
