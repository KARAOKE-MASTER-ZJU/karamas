//! 发往投屏设备的 HTTP 请求，连接经由 [`LanConnector`] 选择局域网。
use super::{LanConnector, connector::ConnectionState};
use bytes::Bytes;
use http_body_util::{BodyExt, Full};
use hyper_util::{
    client::legacy::{Client, Error as ClientError},
    rt::{TokioExecutor, TokioTimer},
};
use std::{
    error::Error as _,
    fmt, io,
    sync::{Arc, OnceLock},
    time::Duration,
};
use tokio::time::{Instant, timeout_at};

pub(crate) type Request = http::Request<Full<Bytes>>;
pub(crate) type Response = http::Response<hyper::body::Incoming>;

/// 复用连接，避免轮询时每次新建 TCP 连接拖垮设备的 UPnP 服务。
fn client() -> &'static Client<LanConnector, Full<Bytes>> {
    static CLIENT: OnceLock<Client<LanConnector, Full<Bytes>>> = OnceLock::new();
    CLIENT.get_or_init(|| {
        Client::builder(TokioExecutor::new())
            .pool_idle_timeout(Duration::from_secs(30))
            .pool_timer(TokioTimer::new())
            .build(LanConnector)
    })
}

#[derive(Debug)]
pub(crate) enum Error {
    Timeout,
    Request(ClientError),
    Body(hyper::Error),
}

impl Error {
    pub(crate) fn is_timeout(&self) -> bool {
        matches!(self, Self::Timeout)
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let error: &dyn std::error::Error = match self {
            Self::Timeout => return f.write_str("等待响应超时"),
            Self::Request(error) => error,
            Self::Body(error) => error,
        };
        // hyper 的错误只写类别，具体原因在 source 链中。
        write!(f, "{error}")?;
        let mut source = error.source();
        while let Some(error) = source {
            write!(f, "：{error}")?;
            source = error.source();
        }
        Ok(())
    }
}

impl std::error::Error for Error {}

fn disconnected(error: &hyper::Error) -> bool {
    use io::ErrorKind::{BrokenPipe, ConnectionAborted, ConnectionReset, UnexpectedEof};

    error.is_incomplete_message()
        || error
            .source()
            .and_then(|cause| cause.downcast_ref::<io::Error>())
            .is_some_and(|cause| {
                matches!(
                    cause.kind(),
                    BrokenPipe | ConnectionAborted | ConnectionReset | UnexpectedEof
                )
            })
}

fn stale_connection(error: &ClientError) -> bool {
    let Some(connection) = error.connect_info() else {
        return false;
    };
    let mut extensions = http::Extensions::new();
    connection.get_extras(&mut extensions);
    extensions
        .get::<Arc<ConnectionState>>()
        .is_some_and(|state| state.waiting_on_reuse())
        && error
            .source()
            .and_then(|cause| cause.downcast_ref::<hyper::Error>())
            .is_some_and(disconnected)
}

#[derive(Clone, Copy, Debug)]
pub(crate) enum Retry {
    OnStaleConnection,
    Never,
}

/// 只有重复发送不改变结果的请求才能使用 [`Retry::OnStaleConnection`]。
/// 复用连接在首个响应字节到达前断开时，在原期限内用新连接重发一次。
pub(crate) async fn send(
    request: Request,
    deadline: Instant,
    retry: Retry,
) -> Result<Response, Error> {
    timeout_at(deadline, send_request(request, retry))
        .await
        .map_err(|_| Error::Timeout)?
        .map_err(Error::Request)
}

async fn send_request(request: Request, retry: Retry) -> Result<Response, ClientError> {
    let retry_request = match retry {
        Retry::OnStaleConnection => Some(request.clone()),
        Retry::Never => None,
    };
    match (client().request(request).await, retry_request) {
        (Ok(response), _) => {
            if let Some(state) = response.extensions().get::<Arc<ConnectionState>>() {
                state.received_headers();
            }
            Ok(response)
        }
        (Err(error), Some(request)) if stale_connection(&error) => {
            log::warn!(
                "[LAN] 复用连接在收到响应前断开，使用新连接重发，设备={}",
                request.uri().host().unwrap_or_default()
            );
            Client::builder(TokioExecutor::new())
                .pool_max_idle_per_host(0)
                .build(LanConnector)
                .request(request)
                .await
        }
        (Err(error), _) => Err(error),
    }
}

/// 在期限内读取下一段响应体，读完时返回 `None`。
pub(crate) async fn chunk(
    body: &mut hyper::body::Incoming,
    deadline: Instant,
) -> Result<Option<Bytes>, Error> {
    loop {
        let frame = match timeout_at(deadline, body.frame()).await {
            Ok(Some(frame)) => frame.map_err(Error::Body)?,
            Ok(None) => return Ok(None),
            Err(_) => return Err(Error::Timeout),
        };
        if let Ok(data) = frame.into_data() {
            return Ok(Some(data));
        }
    }
}

/// 在期限内读取完整响应体。
pub(crate) async fn body(response: Response, deadline: Instant) -> Result<Bytes, Error> {
    let mut body = response.into_body();
    let mut bytes = Vec::new();
    while let Some(data) = chunk(&mut body, deadline).await? {
        bytes.extend_from_slice(&data);
    }
    Ok(bytes.into())
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::{
        io::{AsyncReadExt, AsyncWriteExt},
        net::{TcpListener, TcpStream},
    };

    async fn receive(stream: &mut TcpStream, body: &[u8]) {
        let mut request = Vec::new();
        while !request.ends_with(body) {
            assert_ne!(stream.read_buf(&mut request).await.unwrap(), 0);
        }
        assert!(request.starts_with(b"POST /control HTTP/1.1\r\n"));
    }

    async fn play_when_reused_connection_closes(retry: Retry) -> Result<Response, Error> {
        const OK: &[u8] = b"HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n";
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}/control", listener.local_addr().unwrap());
        let device = async {
            let (mut stream, _) = listener.accept().await.unwrap();
            receive(&mut stream, b"<Stop/>").await;
            stream.write_all(OK).await.unwrap();

            // 等指令到达再断开，避免客户端在发送前就发现连接已关闭。
            receive(&mut stream, b"<Play/>").await;
            drop(stream);

            let (mut fresh, _) = listener.accept().await.unwrap();
            receive(&mut fresh, b"<Play/>").await;
            fresh.write_all(OK).await.unwrap();
        };
        let deadline = Instant::now() + Duration::from_secs(2);
        let post = |action: &'static str, policy| {
            let request = http::Request::post(&url)
                .body(Full::new(Bytes::from_static(action.as_bytes())))
                .unwrap();
            send(request, deadline, policy)
        };
        let client = async {
            post("<Stop/>", Retry::OnStaleConnection).await.unwrap();
            post("<Play/>", retry).await
        };
        tokio::pin!(client);
        tokio::select! {
            result = &mut client => result,
            () = device => client.await,
        }
    }

    #[tokio::test]
    async fn caller_policy_controls_retry_on_a_stale_connection() {
        let result = play_when_reused_connection_closes(Retry::OnStaleConnection).await;
        assert!(result.unwrap().status().is_success());

        let result = play_when_reused_connection_closes(Retry::Never).await;
        assert!(matches!(result, Err(Error::Request(_))), "{result:?}");
    }
}
