use super::{SharedState, proxy_handler};
use crate::{error::CoreError, media::session};
use actix_web::{App, HttpServer, web};
use log::{info, warn};
use std::{
    net::{IpAddr, Ipv4Addr, SocketAddrV4, TcpListener},
    sync::{Arc, RwLock},
};
use tokio::sync::{Mutex, Notify};

/// 反向代理的默认端口；避开 8080 这类常被其他服务占用的端口，被占用时由内核分配。
const PROXY_PORT: u16 = 5726;

static MEDIA_SERVER_SHUTDOWN: RwLock<Option<Arc<Notify>>> = RwLock::new(None);

type ServerState = (
    std::net::IpAddr,
    u16,
    Arc<Mutex<std::collections::HashMap<String, u32>>>,
    web::Data<SharedState>,
);

pub(crate) struct DiagnosticServer {
    pub ip: std::net::IpAddr,
    pub port: u16,
    pub state: web::Data<SharedState>,
    shutdown: Arc<Notify>,
}

impl Drop for DiagnosticServer {
    fn drop(&mut self) {
        self.state.media_sessions.clear();
        self.shutdown.notify_one();
    }
}

pub(crate) fn start_diagnostic(
    target: &str,
    handle: tokio::runtime::Handle,
) -> Result<DiagnosticServer, CoreError> {
    let ((ip, port, _, state), shutdown) = spawn_with_binding(Some(target), handle, true)?;
    Ok(DiagnosticServer {
        ip,
        port,
        state,
        shutdown,
    })
}

/// 优先选择与目标设备最接近的本机 IPv4 地址。
fn get_best_local_ip(target_device_ip: &str) -> String {
    let interfaces = local_ip_address::list_afinet_netifas().unwrap_or_default();
    let target_u32 = target_device_ip.parse::<Ipv4Addr>().map(u32::from).ok();
    if let Some(target) = target_u32 {
        let best = interfaces
            .iter()
            .filter_map(|(name, ip)| {
                if let std::net::IpAddr::V4(v4) = ip {
                    let m_bits = (target ^ u32::from(*v4)).leading_zeros();
                    Some((m_bits, ip.to_string(), name))
                } else {
                    None
                }
            })
            .max_by_key(|(bits, _, _)| *bits);
        if let Some((_, ip_str, _)) = best {
            return ip_str;
        }
    }
    local_ip_address::local_ip()
        .map(|ip| ip.to_string())
        .unwrap_or_else(|_| "127.0.0.1".to_string())
}

/// 启动本地媒体代理，返回监听地址和共享状态。
pub(crate) fn start(
    target_device_ip: &str,
    handle: tokio::runtime::Handle,
) -> Result<
    (
        std::net::IpAddr,
        u16,
        Arc<Mutex<std::collections::HashMap<String, u32>>>,
        web::Data<SharedState>,
    ),
    CoreError,
> {
    start_with_binding(Some(target_device_ip), handle)
}

/// 本机播放只监听回环地址，端口由系统分配。
pub(crate) fn start_local(
    handle: tokio::runtime::Handle,
) -> Result<
    (
        std::net::IpAddr,
        u16,
        Arc<Mutex<std::collections::HashMap<String, u32>>>,
        web::Data<SharedState>,
    ),
    CoreError,
> {
    start_with_binding(None, handle)
}

fn start_with_binding(
    target_device_ip: Option<&str>,
    handle: tokio::runtime::Handle,
) -> Result<ServerState, CoreError> {
    {
        let mut guard = MEDIA_SERVER_SHUTDOWN.write().map_err(|_| "Lock error")?;
        if let Some(previous) = guard.take() {
            previous.notify_one();
        }
    }
    let (state, shutdown) = spawn_with_binding(target_device_ip, handle, false)?;
    *MEDIA_SERVER_SHUTDOWN.write().map_err(|_| "Lock error")? = Some(shutdown);
    Ok(state)
}

/// 创建监听 socket；向局域网设备提供代理时先绑定到设备所在局域网，
/// 避免 Android 进程绑定移动数据后把入站连接回包路由到移动网络。
fn bind_listener(addr: SocketAddrV4, lan_target: Option<IpAddr>) -> std::io::Result<TcpListener> {
    let socket = socket2::Socket::new(
        socket2::Domain::IPV4,
        socket2::Type::STREAM,
        Some(socket2::Protocol::TCP),
    )?;
    #[cfg(not(windows))]
    socket.set_reuse_address(true)?;
    if let Some(target) = lan_target {
        crate::lan::bind_socket(socket2::SockRef::from(&socket), target);
    }
    socket.bind(&addr.into())?;
    socket.listen(128)?;
    Ok(socket.into())
}

fn spawn_with_binding(
    target_device_ip: Option<&str>,
    handle: tokio::runtime::Handle,
    diagnostic: bool,
) -> Result<(ServerState, Arc<Notify>), CoreError> {
    let proxy_device_ip = target_device_ip.unwrap_or("127.0.0.1").parse()?;
    let media_sessions = Arc::new(session::MediaSessions::default());
    let cache = media_sessions.duration_cache.clone();
    let shared_state = web::Data::new(SharedState {
        proxy_device_ip,
        duration_cache: cache.clone(),
        media_sessions,
        forward: target_device_ip
            .and_then(|_| super::forward::ForwardPeer::for_device(proxy_device_ip)),
    });
    let lan_target = target_device_ip.map(|_| proxy_device_ip);
    let primary_addr = if diagnostic {
        SocketAddrV4::new(Ipv4Addr::UNSPECIFIED, 0)
    } else if target_device_ip.is_some() {
        SocketAddrV4::new(Ipv4Addr::UNSPECIFIED, PROXY_PORT)
    } else {
        SocketAddrV4::new(Ipv4Addr::LOCALHOST, 0)
    };
    // 优先使用默认端口，被占用时回退到内核分配
    let (listener, port) = match bind_listener(primary_addr, lan_target) {
        Ok(l) => {
            info!("媒体服务器监听地址: {}", l.local_addr()?);
            let port = l.local_addr()?.port();
            (l, port)
        }
        Err(error) if target_device_ip.is_none() => return Err(error.into()),
        Err(_) => {
            warn!("端口 {} 被占用，由内核分配可用端口", PROXY_PORT);
            let l = bind_listener(SocketAddrV4::new(Ipv4Addr::UNSPECIFIED, 0), lan_target)?;
            let p = l.local_addr()?.port();
            warn!("媒体服务器改用端口 {}", p);
            (l, p)
        }
    };

    let local_ip_addr: std::net::IpAddr = target_device_ip
        .map(get_best_local_ip)
        .unwrap_or_else(|| "127.0.0.1".into())
        .parse()?;
    // 媒体代理只限制连接超时，避免截断长视频的流式响应。
    let proxy_client = crate::media::upstream::client()?;
    let shared_state_clone = shared_state.clone();
    let app_factory = move || {
        App::new()
            .app_data(web::Data::new(proxy_client.clone()))
            .app_data(shared_state_clone.clone())
            .service(proxy_handler)
    };
    let server = HttpServer::new(app_factory)
        .disable_signals()
        .keep_alive(std::time::Duration::from_secs(30))
        .workers(1)
        .listen(listener)?
        .run();

    let shutdown = Arc::new(Notify::new());
    let shutdown_clone = shutdown.clone();

    let media_sessions = shared_state.media_sessions.clone();
    handle.spawn(async move {
        info!("正在启动媒体服务器...");
        let server_handle = server.handle();
        tokio::pin!(server);
        tokio::select! {
            _ = &mut server => {},
            _ = shutdown_clone.notified() => {
                info!("媒体服务器收到关闭信号，正在停止...");
                media_sessions.clear();
                drop(server_handle.stop(false));
                let _ = server.await;
            },
        }
    });

    Ok(((local_ip_addr, port, cache, shared_state), shutdown))
}

/// 通知当前媒体代理停止。
pub(crate) fn stop() {
    if let Ok(mut guard) = MEDIA_SERVER_SHUTDOWN.write() {
        if let Some(notify) = guard.take() {
            notify.notify_one();
        }
    }
}
