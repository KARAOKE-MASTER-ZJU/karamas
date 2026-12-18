//! 接收局域网设备主动发送的 SSDP 上线公告。
use super::{DiscoveryInterface, description_location};
use socket2::{Domain, Protocol, Socket, Type};
use std::collections::BTreeSet;
use std::io;
use std::net::{Ipv4Addr, SocketAddrV4};
use std::time::Duration;
use tokio::net::UdpSocket;
use tokio::time::{Instant, sleep_until};

// 接收端可能每隔 20 秒才发送一批公告。主动搜索仍按原来的窗口结束。
const ANNOUNCEMENT_WINDOW: Duration = Duration::from_secs(25);

fn open_listener(interfaces: &[DiscoveryInterface], group: SocketAddrV4) -> io::Result<UdpSocket> {
    let socket = Socket::new(Domain::IPV4, Type::DGRAM, Some(Protocol::UDP))?;
    socket.set_reuse_address(true)?;
    // macOS 上其他投屏应用也可能在监听 1900，允许共享组播端口。
    #[cfg(target_os = "macos")]
    socket.set_reuse_port(true)?;
    socket.bind(&SocketAddrV4::new(Ipv4Addr::UNSPECIFIED, group.port()).into())?;

    let mut joined = false;
    let mut attempted = BTreeSet::new();
    let mut first_error = None;
    for interface in interfaces {
        if !attempted.insert(interface.address) {
            continue;
        }
        match socket.join_multicast_v4(group.ip(), &interface.address) {
            Ok(()) => joined = true,
            Err(error) => {
                log::warn!(target: "DLNA_SSDP", "无法监听组播公告：接口={}，IPv4={}，错误={}", interface.name, interface.address, error);
                first_error.get_or_insert(error);
            }
        }
    }
    if !joined {
        return Err(first_error.unwrap_or_else(|| {
            io::Error::new(
                io::ErrorKind::AddrNotAvailable,
                "没有可监听 SSDP 公告的网卡",
            )
        }));
    }
    socket.set_nonblocking(true)?;
    UdpSocket::from_std(socket.into())
}

/// 只把投屏设备的上线公告当成候选。离线公告和其他 UPnP 设备不触发描述请求。
pub(super) fn parse_announcement(bytes: &[u8]) -> Option<&str> {
    let mut lines = std::str::from_utf8(bytes).ok()?.lines();
    let mut request = lines.next()?.split_ascii_whitespace();
    if request.next()? != "NOTIFY"
        || request.next()? != "*"
        || request.next()? != "HTTP/1.1"
        || request.next().is_some()
    {
        return None;
    }

    let (mut location, mut nt, mut nts) = (None, None, None);
    for line in lines.take_while(|line| !line.trim().is_empty()) {
        let (key, value) = line.split_once(':')?;
        let key = key.trim();
        let field = if key.eq_ignore_ascii_case("LOCATION") {
            &mut location
        } else if key.eq_ignore_ascii_case("NT") {
            &mut nt
        } else if key.eq_ignore_ascii_case("NTS") {
            &mut nts
        } else {
            continue;
        };
        if field.replace(value.trim()).is_some() {
            return None;
        }
    }

    if !nts?.eq_ignore_ascii_case("ssdp:alive") {
        return None;
    }
    let (kind, version) = nt?.rsplit_once(':')?;
    if !matches!(
        kind,
        "urn:schemas-upnp-org:device:MediaRenderer" | "urn:schemas-upnp-org:service:AVTransport"
    ) || !version.parse::<u32>().is_ok_and(|version| version > 0)
    {
        return None;
    }
    description_location(location).ok()
}

/// 单个 socket 监听所有已加入的网卡，发现地址后交给主动搜索共用的去重入口。
pub(super) async fn listen(
    interfaces: &[DiscoveryInterface],
    group: SocketAddrV4,
    on_location: &(impl Fn(&str, Option<Ipv4Addr>) + Sync),
) -> io::Result<()> {
    let socket = open_listener(interfaces, group)?;
    let deadline = Instant::now() + ANNOUNCEMENT_WINDOW;
    let mut buffer = vec![0; 65535];
    let mut locations = BTreeSet::new();
    log::info!(target: "DLNA_SSDP", "开始监听 SSDP 公告：组播={}，窗口={}秒", group, ANNOUNCEMENT_WINDOW.as_secs());
    loop {
        tokio::select! {
            biased;
            _ = sleep_until(deadline) => break,
            packet = socket.recv_from(&mut buffer) => {
                let (size, source) = packet?;
                if let Some(location) = parse_announcement(&buffer[..size])
                    && locations.insert(location.to_owned())
                {
                    log::info!(target: "DLNA_SSDP", "收到 SSDP 上线公告：来源={}，描述地址={}", source, super::discovery_endpoint(location));
                    // 一个 socket 监听所有网卡，分不出是哪张网卡收到的。
                    on_location(location, None);
                }
            }
        }
    }
    log::info!(target: "DLNA_SSDP", "SSDP 公告监听结束：描述地址={}", locations.len());
    Ok(())
}
