//! 记录 HTTP 请求、响应与耗时。
use crate::{CoreError, lan};
use bytes::Bytes;
use http::{
    Method,
    header::{ACCEPT, ACCEPT_ENCODING, CONTENT_LENGTH, HOST, HeaderMap, HeaderValue},
};
use http_body_util::Full;
use reqwest::Client;
use serde::Serialize;
use std::{
    collections::BTreeMap,
    sync::OnceLock,
    time::{Duration, Instant},
};
use url::Url;

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct TestResponse {
    pub time: i64,
    pub url: String,
    pub request: String,
    pub response_headers: String,
    pub response_url: Option<String>,
    pub status: Option<u16>,
    pub elapsed_ms: u64,
    pub fields: BTreeMap<String, String>,
    pub raw: String,
    pub error: Option<String>,
}

pub fn http_url(value: &str) -> Result<Url, CoreError> {
    let url = Url::parse(value)?;
    if !matches!(url.scheme(), "http" | "https")
        || url.host_str().is_none()
        || !url.username().is_empty()
        || url.password().is_some()
    {
        return Err("请输入有效的 HTTP 或 HTTPS 地址".into());
    }
    Ok(url)
}

fn client(lan: bool) -> &'static Client {
    static LAN: OnceLock<Client> = OnceLock::new();
    static WEB: OnceLock<Client> = OnceLock::new();
    (if lan { &LAN } else { &WEB }).get_or_init(|| {
        // 自动解压会移除响应头中的 Content-Encoding 和 Content-Length。
        let mut builder = Client::builder()
            .timeout(TIMEOUT)
            .no_gzip()
            .no_brotli()
            .no_deflate()
            .no_zstd();
        if lan {
            builder = builder.no_proxy();
        }
        builder.build().expect("创建诊断 HTTP 客户端失败")
    })
}

const TIMEOUT: Duration = Duration::from_secs(5);
const BODY_LIMIT: usize = 2 * 1024 * 1024;

pub(super) struct Exchange<'a> {
    pub method: Method,
    pub url: Url,
    pub headers: Vec<(&'static str, String)>,
    pub body: String,
    /// 发往投屏设备的请求，HTTP 地址经由局域网连接。
    pub lan: bool,
    /// 结果中显示的地址。
    pub label: &'a str,
    /// 耗时计入响应体读取。
    pub time_body: bool,
}

impl<'a> Exchange<'a> {
    pub fn get(url: Url, lan: bool, label: &'a str, time_body: bool) -> Self {
        Self {
            method: Method::GET,
            url,
            headers: Vec::new(),
            body: String::new(),
            lan,
            label,
            time_body,
        }
    }
}

pub(super) async fn exchange(request: Exchange<'_>) -> TestResponse {
    let started = Instant::now();
    let time_body = request.time_body;
    let mut result = TestResponse {
        time: chrono::Utc::now().timestamp_millis(),
        url: request.label.to_owned(),
        request: String::new(),
        response_headers: String::new(),
        response_url: None,
        status: None,
        elapsed_ms: 0,
        fields: BTreeMap::new(),
        raw: String::new(),
        error: None,
    };
    let mut bytes = Vec::new();
    let outcome = async {
        let mut headers = HeaderMap::new();
        for (name, value) in &request.headers {
            headers.append(*name, HeaderValue::from_str(value)?);
        }
        headers.insert(ACCEPT, HeaderValue::from_static("*/*"));
        headers.insert(ACCEPT_ENCODING, HeaderValue::from_static("identity"));
        if !request.body.is_empty() {
            headers.insert(CONTENT_LENGTH, request.body.len().into());
        }
        result.request = format!("{} {}\n", request.method, request.url);
        if !headers.contains_key(HOST) {
            result.request.push_str(&format!(
                "host: {}\n",
                &request.url[url::Position::BeforeHost..url::Position::AfterPort]
            ));
        }
        for (name, value) in &headers {
            result.request.push_str(&format!(
                "{name}: {}\n",
                String::from_utf8_lossy(value.as_bytes())
            ));
        }
        if !request.body.is_empty() {
            result.request.push('\n');
            result.request.push_str(&request.body);
        }
        if request.lan && request.url.scheme() == "http" {
            lan_exchange(request, headers, started, &mut result, &mut bytes).await
        } else {
            web_exchange(request, headers, started, &mut result, &mut bytes).await
        }
    }
    .await;
    if let Err(error) = outcome {
        result.error = Some(error.to_string());
    }
    result.raw = String::from_utf8_lossy(&bytes).into_owned();
    if time_body || result.status.is_none() {
        result.elapsed_ms = started.elapsed().as_millis() as u64;
    }
    result
}

fn record_head(
    result: &mut TestResponse,
    version: http::Version,
    status: http::StatusCode,
    headers: &HeaderMap,
) {
    result.status = Some(status.as_u16());
    result.response_headers = format!("{version:?} {status}\n");
    for (name, value) in headers {
        result.response_headers.push_str(&format!(
            "{name}: {}\n",
            String::from_utf8_lossy(value.as_bytes())
        ));
    }
}

/// 收下一段响应体，超过上限时停止读取。
fn accept_chunk(result: &mut TestResponse, bytes: &mut Vec<u8>, chunk: &[u8]) -> bool {
    if bytes.len() + chunk.len() > BODY_LIMIT {
        result.error = Some("响应超过 2 MiB".to_owned());
        return false;
    }
    bytes.extend_from_slice(chunk);
    true
}

async fn lan_exchange(
    request: Exchange<'_>,
    headers: HeaderMap,
    started: Instant,
    result: &mut TestResponse,
    bytes: &mut Vec<u8>,
) -> Result<(), CoreError> {
    let deadline = tokio::time::Instant::from_std(started) + TIMEOUT;
    let mut builder = http::Request::builder()
        .method(request.method)
        .uri(request.url.as_str());
    *builder.headers_mut().ok_or("请求地址无效")? = headers;
    let http_request = builder.body(Full::new(Bytes::from(request.body)))?;
    // 诊断要保留设备第一次响应或断开的结果。
    let response = lan::http::send(http_request, deadline, lan::http::Retry::Never).await?;
    record_head(
        result,
        response.version(),
        response.status(),
        response.headers(),
    );
    result.response_url = Some(request.url.to_string());
    result.elapsed_ms = started.elapsed().as_millis() as u64;
    let mut body = response.into_body();
    while let Some(chunk) = lan::http::chunk(&mut body, deadline).await? {
        if !accept_chunk(result, bytes, &chunk) {
            break;
        }
    }
    Ok(())
}

async fn web_exchange(
    request: Exchange<'_>,
    headers: HeaderMap,
    started: Instant,
    result: &mut TestResponse,
    bytes: &mut Vec<u8>,
) -> Result<(), CoreError> {
    let mut response = client(request.lan)
        .request(request.method, request.url)
        .headers(headers)
        .body(request.body)
        .send()
        .await
        .map_err(reqwest::Error::without_url)?;
    record_head(
        result,
        response.version(),
        response.status(),
        response.headers(),
    );
    result.response_url = Some(response.url().to_string());
    result.elapsed_ms = started.elapsed().as_millis() as u64;
    while let Some(chunk) = response
        .chunk()
        .await
        .map_err(reqwest::Error::without_url)?
    {
        if !accept_chunk(result, bytes, &chunk) {
            break;
        }
    }
    Ok(())
}

pub async fn latency(url: &str, lan: bool) -> Result<TestResponse, CoreError> {
    let url = http_url(url)?;
    let loopback = match url.host() {
        Some(url::Host::Ipv4(ip)) => ip.is_loopback(),
        Some(url::Host::Ipv6(ip)) => ip.is_loopback(),
        Some(url::Host::Domain(host)) => {
            host.trim_end_matches('.').eq_ignore_ascii_case("localhost")
        }
        None => false,
    };
    Ok(exchange(Exchange::get(
        url.clone(),
        lan || loopback,
        url.as_str(),
        false,
    ))
    .await)
}
