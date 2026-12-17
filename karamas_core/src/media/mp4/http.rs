//! 虚拟文件的 HTTP 响应，Range 偏移量相对于完整输出文件。
use crate::{
    media::cache::{BLOCK_BYTES, SongCache},
    media::hls::ts_delay::{self, TsDelay},
    media::virtual_file::{MPEG_TS, ReadPart, VirtualFile},
};
use actix_web::{HttpRequest, HttpResponse, http::Method};
use futures_util::StreamExt;
use std::{ops::Range, sync::Arc, time::Instant};

#[derive(Debug, PartialEq, Eq)]
pub(crate) enum RequestedRange {
    Full,
    Partial(Range<u64>),
    Unsatisfiable,
}

/// 解析 HTTP Range 请求，确定响应的字节范围。
pub(crate) fn resolve_range(value: &str, length: u64) -> RequestedRange {
    let Some(value) = value.strip_prefix("bytes=") else {
        return RequestedRange::Full;
    };
    // A server may ignore unsupported multipart ranges; never return a wrong
    // single-range 206 for a multi-range request.
    if value.contains(',') {
        return RequestedRange::Full;
    }
    let Some((start, end)) = value.split_once('-') else {
        return RequestedRange::Full;
    };
    let number = |s: &str| {
        if !s.is_empty() && s.bytes().all(|b| b.is_ascii_digit()) {
            s.parse::<u64>().ok()
        } else {
            None
        }
    };
    if start.is_empty() {
        let Some(suffix) = number(end) else {
            return RequestedRange::Full;
        };
        if suffix == 0 || length == 0 {
            return RequestedRange::Unsatisfiable;
        }
        return RequestedRange::Partial(length.saturating_sub(suffix)..length);
    }
    let Some(start) = number(start) else {
        return RequestedRange::Full;
    };
    let end = if end.is_empty() {
        length.saturating_sub(1)
    } else {
        let Some(end) = number(end) else {
            return RequestedRange::Full;
        };
        if end < start {
            return RequestedRange::Full;
        }
        end
    };
    if start >= length {
        return RequestedRange::Unsatisfiable;
    }
    RequestedRange::Partial(start..end.min(length - 1) + 1)
}

/// `generation` identifies one immutable media representation, including quality.
/// The session owner must reject URLs for obsolete generations before calling us.
pub fn serve(
    req: &HttpRequest,
    file: Arc<VirtualFile>,
    cache: Arc<SongCache>,
    generation: u64,
) -> HttpResponse {
    serve_with_delay(req, file, cache, generation, None)
}

pub(crate) fn serve_with_delay(
    req: &HttpRequest,
    file: Arc<VirtualFile>,
    cache: Arc<SongCache>,
    generation: u64,
    delay: Option<Arc<TsDelay>>,
) -> HttpResponse {
    if req.method() != Method::GET && req.method() != Method::HEAD {
        return HttpResponse::MethodNotAllowed()
            .insert_header(("Allow", "GET, HEAD"))
            .finish();
    }
    let etag = format!("\"ktv-{generation}\"");
    let h = |name: &str| req.headers().get(name).and_then(|v| v.to_str().ok());
    if h("If-None-Match").is_some_and(|v| {
        v.split(',')
            .map(str::trim)
            .any(|tag| tag == etag || tag == "*" || tag.strip_prefix("W/") == Some(etag.as_str()))
    }) {
        return HttpResponse::NotModified()
            .insert_header(("ETag", etag))
            .finish();
    }
    let requested = if req.method() == Method::GET && h("If-Range").is_none_or(|v| v == etag) {
        h("Range").map_or(RequestedRange::Full, |v| resolve_range(v, file.len))
    } else {
        RequestedRange::Full
    };
    let mut response;
    let range = match requested {
        RequestedRange::Unsatisfiable => {
            return HttpResponse::RangeNotSatisfiable()
                .insert_header(("Content-Range", format!("bytes */{}", file.len)))
                .insert_header(("Accept-Ranges", "bytes"))
                .insert_header(("ETag", etag))
                .finish();
        }
        RequestedRange::Full => {
            response = HttpResponse::Ok();
            0..file.len
        }
        RequestedRange::Partial(range) => {
            response = HttpResponse::PartialContent();
            response.insert_header((
                "Content-Range",
                format!("bytes {}-{}/{}", range.start, range.end - 1, file.len),
            ));
            range
        }
    };
    response
        .insert_header(("Content-Type", file.mime))
        .insert_header(("Content-Length", (range.end - range.start).to_string()))
        .insert_header(("Accept-Ranges", "bytes"))
        .insert_header(("ETag", etag))
        .insert_header(("transferMode.dlna.org", "Streaming"))
        .insert_header(("contentFeatures.dlna.org", "DLNA.ORG_OP=01;DLNA.ORG_CI=0"));
    if req.method() == Method::HEAD {
        // 让 actix 在 HEAD 和 GET 上都保留完整的 Content-Length。
        return response.body(actix_web::body::SizedStream::new(
            file.len,
            futures_util::stream::empty::<Result<bytes::Bytes, std::io::Error>>(),
        ));
    }
    let parts = match file.read_plan(range.clone()) {
        Ok(parts) => parts,
        Err(e) => {
            log::error!(target: "DLNA1080", "虚拟文件字节映射失败: {}", e);
            return HttpResponse::InternalServerError().finish();
        }
    };
    log::debug!(target: "DLNA1080", "虚拟文件范围请求: generation={}, start={}, end={}", generation, range.start, range.end);
    // Poll ahead across interleaved video/audio samples, while preserving exact
    // output order. The source cache deduplicates identical block requests and
    // bounds network concurrency. Dropping this stream cancels its read-ahead.
    let read_limit = if delay.is_some() {
        ts_delay::READ_BYTES
    } else {
        BLOCK_BYTES
    };
    let parts = parts.into_iter().flat_map(move |part| {
        let mut part = Some(part);
        std::iter::from_fn(move || match part.take()? {
            ReadPart::Header(r) => Some(ReadPart::Header(r)),
            ReadPart::Source { source, range } => {
                let end = range.end.min(range.start.saturating_add(read_limit));
                if end < range.end {
                    part = Some(ReadPart::Source {
                        source,
                        range: end..range.end,
                    });
                }
                Some(ReadPart::Source {
                    source,
                    range: range.start..end,
                })
            }
        })
    });
    let started = Instant::now();
    let (stream_id, mut epoch) = cache.stream_epoch();
    let mut emitted = 0u64;
    let mut reported = false;
    let range_start = range.start;
    // TS 的一项可能是整片，探测头尾时无需像交织的 MP4 采样那样同时预读几十项。
    let read_ahead = if file.mime == MPEG_TS { 2 } else { 32 };
    let stream = futures_util::stream::iter(parts)
        .map(move |part| {
            let cache = cache.clone();
            let file = file.clone();
            let delay = delay.clone();
            async move {
                match part {
                    ReadPart::Header(range) => Ok(file.prefix.slice(range)),
                    ReadPart::Source { source, range } => match delay {
                        Some(delay) => delay.read(&cache,source,range).await,
                        None => cache.read(source, range).await,
                    },
                }
            }
        })
        .buffered(read_ahead)
        .inspect(move |result| {
            if let Ok(bytes) = result {
                if emitted == 0 {
                    log::debug!(target: "DLNA1080", "虚拟文件首字节: generation={}, start={}, ready_ms={}", generation, range_start, started.elapsed().as_millis());
                }
                emitted += bytes.len() as u64;
                if !reported && emitted >= 128 * 1024 {
                    reported = true;
                    log::debug!(target: "DLNA1080", "虚拟文件首128KiB: generation={}, start={}, ready_ms={}", generation, range_start, started.elapsed().as_millis());
                }
            }
        })
        .take_until(async move {
            loop {
                if *epoch.borrow_and_update() >= stream_id { break; }
                if epoch.changed().await.is_err() { break; }
            }
        });
    response.body(actix_web::body::SizedStream::new(
        range.end - range.start,
        stream,
    ))
}

#[cfg(test)]
mod tests;
