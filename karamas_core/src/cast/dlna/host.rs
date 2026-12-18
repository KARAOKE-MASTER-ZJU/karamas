//! 识别描述地址在本机上的 DLNA 设备，包括乐播等投屏 App 在本机开启的转发端。
//!
//! 转发端只把控制命令转给电视，电视自己来取流，访问不到本机的反向代理地址。

use crate::lan::HostNetworkKind;
use std::net::IpAddr;

/// 乐播 SDK 的 DLNA 接收端固定监听的端口。
const LEBO_BRIDGE_PORT: u16 = 38521;

/// 设备在本机上的情况，设备列表据此标注本机条目，并合并同一程序的多个地址。
pub struct HostPlacement {
    pub on_this_host: bool,
    pub lebo_bridge: bool,
    /// 本机地址所在网络的类型；不在本机或系统没给出类型时为 None。
    pub network: Option<HostNetworkKind>,
    /// 合并键：在本机且有 UDN 时是 UDN。别的机器上的设备可能撞 UDN，不合并。
    pub group: Option<String>,
    /// 组内推荐顺序，小的优先。
    pub rank: u8,
}

/// 本机网卡地址和网络类型的快照。一次搜索共用一份，不为每台设备重新枚举网卡。
pub struct HostAddresses {
    addresses: Vec<IpAddr>,
    networks: Vec<(IpAddr, HostNetworkKind)>,
}

impl HostAddresses {
    /// 枚举本机网卡地址；失败时视为没有本机地址，只影响标记，不影响搜索。
    pub fn load() -> Self {
        let interfaces: Vec<(String, IpAddr)> = match getifaddrs::getifaddrs() {
            Ok(interfaces) => interfaces
                .into_iter()
                .filter_map(|interface| Some((interface.name, interface.address.ip_addr()?)))
                .collect(),
            Err(error) => {
                log::warn!(target: "DLNA_DISCOVERY", "枚举网卡失败，无法识别本机设备：错误={}", error);
                Vec::new()
            }
        };
        let mut networks = crate::lan::host_networks();
        networks.extend(hotspot_networks(
            &interfaces,
            &crate::lan::hotspot_interfaces(),
        ));
        Self::new(interfaces.into_iter().map(|(_, address)| address), networks)
    }

    fn new(
        addresses: impl IntoIterator<Item = IpAddr>,
        networks: Vec<(IpAddr, HostNetworkKind)>,
    ) -> Self {
        Self {
            addresses: addresses.into_iter().map(|ip| ip.to_canonical()).collect(),
            networks,
        }
    }

    /// 按描述地址和 UDN 判断设备在本机上的情况。
    pub fn place(&self, location: &str, udn: Option<&str>) -> HostPlacement {
        let on_this_host = self.hosts(location);
        let network = self.network(location);
        HostPlacement {
            on_this_host,
            lebo_bridge: self.hosts_lebo_bridge(location),
            network,
            group: udn.filter(|_| on_this_host).map(str::to_owned),
            rank: rank(network),
        }
    }

    /// 描述地址的主机是本机网卡地址或回环地址。
    fn hosts(&self, location: &str) -> bool {
        location_address(location).is_some_and(|(address, _)| self.contains(address))
    }

    /// 本机地址上的 38521 端口，视为乐播转发端。
    fn hosts_lebo_bridge(&self, location: &str) -> bool {
        let Some((address, port)) = location_address(location) else {
            return false;
        };
        let matched = port == Some(LEBO_BRIDGE_PORT) && self.contains(address);
        if matched {
            log::info!(target: "DLNA_DISCOVERY", "识别为本机乐播转发端：地址={}:{}", address, LEBO_BRIDGE_PORT);
        }
        matched
    }

    fn network(&self, location: &str) -> Option<HostNetworkKind> {
        self.network_of(location_address(location)?.0)
    }

    /// 本机地址所在网络的类型，例如搜索时收到设备回应的那张网卡；系统没给类型时为 None。
    pub fn network_of(&self, address: IpAddr) -> Option<HostNetworkKind> {
        let address = address.to_canonical();
        self.networks
            .iter()
            .find(|(network_address, _)| *network_address == address)
            .map(|(_, kind)| *kind)
    }

    fn contains(&self, address: IpAddr) -> bool {
        address.is_loopback() || self.addresses.contains(&address)
    }
}

/// 系统报告的热点网卡上的地址。只按系统给的网卡名对应，不按名字猜。
fn hotspot_networks(
    interfaces: &[(String, IpAddr)],
    names: &[String],
) -> Vec<(IpAddr, HostNetworkKind)> {
    interfaces
        .iter()
        .filter(|(name, _)| names.contains(name))
        .map(|(_, address)| (address.to_canonical(), HostNetworkKind::Hotspot))
        .collect()
}

/// 电视能连上来的局域网优先，WLAN 在热点之前；移动数据和 VPN 上的地址电视多半够不着。
fn rank(network: Option<HostNetworkKind>) -> u8 {
    match network {
        Some(HostNetworkKind::Wifi | HostNetworkKind::Ethernet) => 0,
        Some(HostNetworkKind::Hotspot) => 1,
        None => 2,
        Some(HostNetworkKind::Cellular) => 3,
        Some(HostNetworkKind::Vpn) => 4,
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
        let hosts = HostAddresses::new(["10.135.149.198".parse().unwrap()], Vec::new());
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
            let placement = hosts.place(location, None);
            assert_eq!(placement.on_this_host, on_this_host, "{location}");
            assert_eq!(placement.lebo_bridge, lebo_bridge, "{location}");
        }
    }

    // 只有本机上带 UDN 的条目参与合并；组内 Wi-Fi、有线优先，其次没有类型（如手机热点），
    // 再次移动数据，VPN 最后。
    #[test]
    fn groups_only_host_entries_and_ranks_by_network() {
        let address = |ip: &str| ip.parse::<IpAddr>().unwrap();
        let hosts = HostAddresses::new(
            [
                "192.168.1.34",
                "10.135.149.198",
                "10.252.176.209",
                "172.19.0.1",
                "192.168.2.5",
                "192.168.43.1",
            ]
            .map(address),
            vec![
                (address("192.168.43.1"), HostNetworkKind::Hotspot),
                (address("192.168.1.34"), HostNetworkKind::Wifi),
                (address("192.168.2.5"), HostNetworkKind::Ethernet),
                (address("10.252.176.209"), HostNetworkKind::Cellular),
                (address("172.19.0.1"), HostNetworkKind::Vpn),
            ],
        );
        let udn = Some("uuid:42e9cb30");
        let cases = [
            ("http://192.168.1.34:38521/", Some(HostNetworkKind::Wifi), 0),
            (
                "http://192.168.2.5:38521/",
                Some(HostNetworkKind::Ethernet),
                0,
            ),
            (
                "http://192.168.43.1:38521/",
                Some(HostNetworkKind::Hotspot),
                1,
            ),
            ("http://10.135.149.198:38521/", None, 2),
            (
                "http://10.252.176.209:38521/",
                Some(HostNetworkKind::Cellular),
                3,
            ),
            ("http://172.19.0.1:38521/", Some(HostNetworkKind::Vpn), 4),
        ];
        for (location, network, rank) in cases {
            let placement = hosts.place(location, udn);
            assert_eq!(placement.network, network, "{location}");
            assert_eq!(placement.rank, rank, "{location}");
            assert_eq!(placement.group.as_deref(), udn, "{location}");
            assert_eq!(hosts.place(location, None).group, None, "{location}");
        }
        assert_eq!(hosts.place("http://192.168.1.80:49152/", udn).group, None);
        // 别的机器上的设备按收到回应的本机网卡查类型，不按设备地址的网段推算。
        assert_eq!(
            hosts.network_of(address("192.168.43.1")),
            Some(HostNetworkKind::Hotspot)
        );
        assert_eq!(
            hosts.network_of(address("10.252.176.209")),
            Some(HostNetworkKind::Cellular)
        );
        assert_eq!(hosts.network_of(address("10.135.149.198")), None);
        assert_eq!(hosts.network_of(address("10.252.1.1")), None);
    }

    // 热点类型只给系统报告的共享网卡上的地址，其他网卡即使名字像热点也不标。
    #[test]
    fn hotspot_type_follows_reported_interface_names() {
        let address = |ip: &str| ip.parse::<IpAddr>().unwrap();
        let interfaces = [
            ("ap0", "10.135.149.198"),
            ("wlan1", "192.168.43.1"),
            ("ccmni4", "10.252.176.209"),
        ]
        .map(|(name, ip)| (name.to_owned(), address(ip)));
        assert_eq!(
            hotspot_networks(&interfaces, &["ap0".to_owned()]),
            [(address("10.135.149.198"), HostNetworkKind::Hotspot)]
        );
        assert!(hotspot_networks(&interfaces, &[]).is_empty());
    }
}
