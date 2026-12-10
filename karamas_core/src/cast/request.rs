/// Retry control requests only on timeout, before receiving response headers.
/// Media preparation and response body reads stay outside this loop.
///
/// 重试控制请求仅在超时的情况下进行重试，直到接收到响应头为止
/// 媒体准备和响应体读取不在此循环内
pub(crate) async fn retry_cast_request<T, E, F, Fut>(context: &str, mut send: F) -> Result<T, E>
where
    E: RequestError,
    F: FnMut() -> Fut,
    Fut: std::future::Future<Output = Result<T, E>>,
{
    for attempt in 0..=2 {
        match send().await {
            Err(error) if attempt < 2 && error.is_timeout() => {
                log::warn!(
                    "{}：请求超时，1 秒后重发（{}/2），错误={}",
                    context,
                    attempt + 1,
                    error
                );
                tokio::time::sleep(std::time::Duration::from_secs(1)).await;
            }
            result => return result,
        }
    }
    unreachable!("the third attempt always returns")
}

/// 能识别超时的请求错误。
pub(crate) trait RequestError: std::fmt::Display {
    fn is_timeout(&self) -> bool;
}

impl RequestError for reqwest::Error {
    fn is_timeout(&self) -> bool {
        reqwest::Error::is_timeout(self)
    }
}

impl RequestError for crate::lan::http::Error {
    fn is_timeout(&self) -> bool {
        crate::lan::http::Error::is_timeout(self)
    }
}

#[cfg(test)]
mod tests;
