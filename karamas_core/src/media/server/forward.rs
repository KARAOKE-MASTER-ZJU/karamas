//! 连接设备在本机时（乐播等转发端），放行它背后实际来取流的设备。
//!
//! 转发端只转发控制命令，来取流的是电视，来源不会等于连接设备。
use std::net::{IpAddr, Ipv4Addr};
use std::sync::{Mutex, PoisonError};

pub struct ForwardPeer {
    address: Ipv4Addr,
    prefix: u8,
    peer: Mutex<Option<Ipv4Addr>>,
}

impl ForwardPeer {
    /// 连接设备是本机网卡地址时，按那张网卡的网段启用；回环地址发给电视也用不上，不启用。
    pub(crate) fn for_device(device: IpAddr) -> Option<Self> {
        let IpAddr::V4(device) = device.to_canonical() else {
            return None;
        };
        if device.is_loopback() {
            return None;
        }
        let interfaces = match getifaddrs::getifaddrs() {
            Ok(interfaces) => interfaces,
            Err(error) => {
                log::warn!(target: "DLNA1080", "枚举网卡失败，不放行本机转发端背后的设备：错误={}", error);
                return None;
            }
        };
        let netmask = interfaces
            .into_iter()
            .find_map(|interface| match interface.address {
                getifaddrs::Address::V4(network) if network.address == device => {
                    Some(network.netmask)
                }
                _ => None,
            })?;
        let Some(netmask) = netmask else {
            log::warn!(target: "DLNA1080", "本机网卡缺少子网掩码，不放行本机转发端背后的设备：地址={}", device);
            return None;
        };
        let forward = Self::new(device, u32::from(netmask).leading_ones() as u8);
        log::info!(target: "DLNA1080", "连接设备在本机，放行同网段第一个带正确地址来取流的设备：网段={}/{}", forward.address, forward.prefix);
        Some(forward)
    }

    pub(crate) fn new(address: Ipv4Addr, prefix: u8) -> Self {
        Self {
            address,
            prefix,
            peer: Mutex::new(None),
        }
    }

    /// 调用方已确认请求带着本次连接的令牌。同网段的第一个来源记为取流设备，之后只放行它。
    pub(crate) fn admits(&self, peer: IpAddr) -> bool {
        let IpAddr::V4(peer) = peer.to_canonical() else {
            return false;
        };
        if !same_network(self.address, peer, self.prefix) {
            return false;
        }
        let mut admitted = self.peer.lock().unwrap_or_else(PoisonError::into_inner);
        match *admitted {
            Some(admitted) => admitted == peer,
            None => {
                *admitted = Some(peer);
                log::info!(target: "DLNA1080", "记下本机转发端背后的取流设备：来源={}，网段={}/{}", peer, self.address, self.prefix);
                true
            }
        }
    }
}

fn same_network(a: Ipv4Addr, b: Ipv4Addr, prefix: u8) -> bool {
    let mask = u32::MAX.checked_shl(32 - u32::from(prefix)).unwrap_or(0);
    u32::from(a) & mask == u32::from(b) & mask
}
