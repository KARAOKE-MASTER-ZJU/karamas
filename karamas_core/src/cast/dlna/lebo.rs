//! 识别乐播等投屏 App 在本机开启的 DLNA 转发端。
//!
//! 转发端只把控制命令转给电视，电视自己来取流，访问不到本机的反向代理地址。

use std::net::IpAddr;

/// 乐播 SDK 的 DLNA 接收端固定监听的端口。
const LEBO_BRIDGE_PORT: u16 = 38521;

/// 设备描述地址是本机网卡地址上的 38521 端口时，视为乐播转发端。
pub fn is_lebo_bridge(location: &str) -> bool {
    let Ok(url) = url::Url::parse(location) else {
        return false;
    };
    if url.port_or_known_default() != Some(LEBO_BRIDGE_PORT) {
        return false;
    }
    let address = match url.host() {
        Some(url::Host::Ipv4(address)) => IpAddr::V4(address),
        Some(url::Host::Ipv6(address)) => IpAddr::V6(address),
        _ => return false,
    };
    let matched = is_local_address(address.to_canonical());
    if matched {
        log::info!(target: "DLNA_DISCOVERY", "识别为本机乐播转发端：地址={}:{}", address, LEBO_BRIDGE_PORT);
    }
    matched
}

fn is_local_address(address: IpAddr) -> bool {
    if address.is_loopback() {
        return true;
    }
    match getifaddrs::getifaddrs() {
        Ok(interfaces) => interfaces.into_iter().any(|interface| {
            interface.address.ip_addr().map(|ip| ip.to_canonical()) == Some(address)
        }),
        Err(error) => {
            log::warn!(target: "DLNA_DISCOVERY", "枚举网卡失败，无法识别乐播转发端：错误={}", error);
            false
        }
    }
}
