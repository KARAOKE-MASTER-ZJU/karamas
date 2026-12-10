//! hyper 连接器：建立 TCP 连接前按目标地址选择局域网。
use hyper_util::rt::TokioIo;
use std::{
    future::Future,
    io,
    net::SocketAddr,
    pin::Pin,
    task::{Context, Poll},
};
use tokio::net::{TcpSocket, TcpStream};

/// 只支持 HTTP，与 rupnp 默认的连接器一致。
#[derive(Clone, Copy, Debug, Default)]
pub(crate) struct LanConnector;

impl tower_service::Service<http::Uri> for LanConnector {
    type Response = TokioIo<TcpStream>;
    type Error = io::Error;
    type Future = Pin<Box<dyn Future<Output = io::Result<Self::Response>> + Send>>;

    fn poll_ready(&mut self, _: &mut Context<'_>) -> Poll<io::Result<()>> {
        Poll::Ready(Ok(()))
    }

    fn call(&mut self, uri: http::Uri) -> Self::Future {
        Box::pin(async move {
            if uri.scheme_str() != Some("http") {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidInput,
                    format!("局域网连接只支持 HTTP：{uri}"),
                ));
            }
            let host = uri
                .host()
                .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidInput, "地址缺少主机"))?
                .trim_start_matches('[')
                .trim_end_matches(']');
            let port = uri.port_u16().unwrap_or(80);
            let mut last_error = None;
            for address in tokio::net::lookup_host((host, port)).await? {
                match connect(address).await {
                    Ok(stream) => return Ok(TokioIo::new(stream)),
                    Err(error) => last_error = Some(error),
                }
            }
            Err(last_error.unwrap_or_else(|| {
                io::Error::new(io::ErrorKind::NotFound, format!("无法解析地址：{host}"))
            }))
        })
    }
}

async fn connect(address: SocketAddr) -> io::Result<TcpStream> {
    let socket = if address.is_ipv4() {
        TcpSocket::new_v4()?
    } else {
        TcpSocket::new_v6()?
    };
    super::bind_socket(socket2::SockRef::from(&socket), address.ip());
    socket.set_nodelay(true)?;
    socket.connect(address).await
}
