//! 发往投屏设备的 HTTP 请求，连接经由 [`LanConnector`] 选择局域网。
use super::LanConnector;
use bytes::Bytes;
use http_body_util::{BodyExt, Full};
use hyper_util::{
    client::legacy::Client,
    rt::{TokioExecutor, TokioTimer},
};
use std::{fmt, sync::OnceLock, time::Duration};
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
    Request(hyper_util::client::legacy::Error),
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

/// 发送请求，在期限内等到响应头。
pub(crate) async fn send(request: Request, deadline: Instant) -> Result<Response, Error> {
    match timeout_at(deadline, client().request(request)).await {
        Ok(response) => response.map_err(Error::Request),
        Err(_) => Err(Error::Timeout),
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
