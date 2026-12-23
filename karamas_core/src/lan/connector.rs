//! hyper 连接器：建立 TCP 连接前按目标地址选择局域网。
use hyper_util::{
    client::legacy::connect::{Connected, Connection},
    rt::TokioIo,
};
use std::{
    future::Future,
    io,
    net::SocketAddr,
    pin::Pin,
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    task::{Context, Poll},
};
use tokio::{
    io::{AsyncRead, AsyncWrite, ReadBuf},
    net::{TcpSocket, TcpStream},
};

/// 只支持 HTTP，与 rupnp 默认的连接器一致。
#[derive(Clone, Copy, Debug, Default)]
pub(crate) struct LanConnector;

impl tower_service::Service<http::Uri> for LanConnector {
    type Response = TokioIo<LanStream>;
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
                    Ok(stream) => {
                        return Ok(TokioIo::new(LanStream {
                            stream,
                            state: Arc::default(),
                        }));
                    }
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

/// HTTP/1 同一连接上的请求串行发送。只有上一次收到完整响应头，下一次
/// 写入才算复用。读到本次响应的第一个字节就不能再重发。
#[derive(Default, Debug)]
pub(super) struct ConnectionState {
    reusable: AtomicBool,
    waiting_on_reuse: AtomicBool,
}

impl ConnectionState {
    pub(super) fn received_headers(&self) {
        self.reusable.store(true, Ordering::Relaxed);
    }

    fn begin_write(&self) {
        if self.reusable.swap(false, Ordering::Relaxed) {
            self.waiting_on_reuse.store(true, Ordering::Relaxed);
        }
    }

    pub(super) fn waiting_on_reuse(&self) -> bool {
        self.waiting_on_reuse.load(Ordering::Relaxed)
    }
}

pub(crate) struct LanStream {
    stream: TcpStream,
    state: Arc<ConnectionState>,
}

impl Connection for LanStream {
    fn connected(&self) -> Connected {
        self.stream.connected().extra(self.state.clone())
    }
}

impl AsyncRead for LanStream {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        let before = buf.filled().len();
        let result = Pin::new(&mut self.stream).poll_read(cx, buf);
        if buf.filled().len() > before {
            self.state.waiting_on_reuse.store(false, Ordering::Relaxed);
        }
        result
    }
}

impl AsyncWrite for LanStream {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        self.state.begin_write();
        Pin::new(&mut self.stream).poll_write(cx, buf)
    }

    fn is_write_vectored(&self) -> bool {
        self.stream.is_write_vectored()
    }

    fn poll_write_vectored(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        bufs: &[io::IoSlice<'_>],
    ) -> Poll<io::Result<usize>> {
        self.state.begin_write();
        Pin::new(&mut self.stream).poll_write_vectored(cx, bufs)
    }

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_flush(cx)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_shutdown(cx)
    }
}
