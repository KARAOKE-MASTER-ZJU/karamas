//! 识别描述地址在本机上的 DLNA 设备，包括乐播等投屏 App 在本机开启的转发端。
//!
//! 转发端只把控制命令转给电视，电视自己来取流，访问不到本机的反向代理地址。

use std::net::IpAddr;

/// 乐播 SDK 的 DLNA 接收端固定监听的端口。
const LEBO_BRIDGE_PORT: u16 = 38521;

/// 本机网卡地址的快照。一次搜索共用一份，不为每台设备重新枚举网卡。
pub struct HostAddresses(Vec<IpAddr>);

impl HostAddresses {
    /// 枚举本机网卡地址；失败时视为没有本机地址，只影响标记，不影响搜索。
    pub fn load() -> Self {
        match getifaddrs::getifaddrs() {
            Ok(interfaces) => Self::new(
                interfaces
                    .into_iter()
                    .filter_map(|interface| interface.address.ip_addr()),
            ),
            Err(error) => {
                log::warn!(target: "DLNA_DISCOVERY", "枚举网卡失败，无法识别本机设备：错误={}", error);
                Self(Vec::new())
            }
        }
    }

    fn new(addresses: impl IntoIterator<Item = IpAddr>) -> Self {
        Self(addresses.into_iter().map(|ip| ip.to_canonical()).collect())
    }

    /// 描述地址的主机是本机网卡地址或回环地址。
    pub fn hosts(&self, location: &str) -> bool {
        location_address(location).is_some_and(|(address, _)| self.contains(address))
    }

    /// 本机地址上的 38521 端口，视为乐播转发端。
    pub fn hosts_lebo_bridge(&self, location: &str) -> bool {
        let Some((address, port)) = location_address(location) else {
            return false;
        };
        let matched = port == Some(LEBO_BRIDGE_PORT) && self.contains(address);
        if matched {
            log::info!(target: "DLNA_DISCOVERY", "识别为本机乐播转发端：地址={}:{}", address, LEBO_BRIDGE_PORT);
        }
        matched
    }

    fn contains(&self, address: IpAddr) -> bool {
        address.is_loopback() || self.0.contains(&address)
    }
}

/// 只认 IP 形式的主机；SSDP 返回的描述地址都是 IP。
fn location_address(location: &str) -> Option<(IpAddr, Option<u16>)> {
    let url = url::Url::parse(location).ok()?;
    let address = match url.host()? {
        url::Host::Ipv4(address) => IpAddr::V4(address),
        url::Host::Ipv6(address) => IpAddr::V6(address),
        url::Host::Domain(_) => return None,
    };
    Some((address.to_canonical(), url.port_or_known_default()))
}

#[cfg(test)]
mod tests {
    use super::*;

    // 本机标签只看主机是不是本机地址；乐播转发端还要求端口是 38521。
    #[test]
    fn marks_this_host_and_lebo_bridge_by_address_and_port() {
        let hosts = HostAddresses::new(["10.135.149.198".parse().unwrap()]);
        let cases = [
            ("http://10.135.149.198:38521/description.xml", true, true),
            ("http://10.135.149.198:2002/", true, false),
            ("http://127.0.0.1:38521/description.xml", true, true),
            ("http://[::ffff:10.135.149.198]:38521/", true, true),
            ("http://10.135.149.18:38521/description.xml", false, false),
            ("http://localhost:38521/", false, false),
            ("not a url", false, false),
        ];
        for (location, on_this_host, lebo_bridge) in cases {
            assert_eq!(hosts.hosts(location), on_this_host, "{location}");
            assert_eq!(hosts.hosts_lebo_bridge(location), lebo_bridge, "{location}");
        }
    }
}
