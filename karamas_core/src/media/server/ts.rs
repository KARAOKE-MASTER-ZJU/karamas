//! 点播 HLS 按分片转发 TS。即使请求从分片中间开始，也先核对分片头部的轨道。
use super::hls::cors;
use crate::media::{
    hls::ts_delay::{PACKET, PROBE_BYTES, TsDelay},
    mp4::http::{RequestedRange, resolve_range},
    session::MediaSession,
    virtual_file::MPEG_TS,
};
use actix_web::{HttpRequest, HttpResponse, body::SizedStream, error::ErrorBadGateway};
use bytes::BytesMut;
use futures_util::StreamExt;
use std::{io, sync::Arc};

fn upstream_error(error: reqwest::Error) -> io::Error {
    io::Error::other(error.without_url())
}

pub(super) async fn serve(
    req: &HttpRequest,
    session: Arc<MediaSession>,
    mut upstream: reqwest::Response,
    delay: Arc<TsDelay>,
) -> Result<HttpResponse, actix_web::Error> {
    let total = upstream.content_length();
    let requested = match (total, req.headers().get("Range")) {
        (Some(len), Some(range)) if !req.headers().contains_key("If-Range") => {
            resolve_range(range.to_str().unwrap_or_default(), len)
        }
        _ => RequestedRange::Full,
    };
    let (mut response, range) = match requested {
        RequestedRange::Unsatisfiable => {
            return Ok(cors(&mut HttpResponse::RangeNotSatisfiable())
                .insert_header(("Content-Range", format!("bytes */{}", total.unwrap())))
                .finish());
        }
        RequestedRange::Partial(range) => {
            let mut response = HttpResponse::PartialContent();
            response.insert_header((
                "Content-Range",
                format!("bytes {}-{}/{}", range.start, range.end - 1, total.unwrap()),
            ));
            (response, range)
        }
        RequestedRange::Full => (HttpResponse::Ok(), 0..total.unwrap_or(u64::MAX)),
    };
    cors(&mut response)
        .insert_header(("Content-Type", MPEG_TS))
        .insert_header(("Cache-Control", "no-store"));
    let mut prefix = BytesMut::new();
    while prefix.len() < PROBE_BYTES {
        let bytes = tokio::select! {
            _ = session.cancelled() => return Ok(cors(&mut HttpResponse::Gone()).finish()),
            chunk = upstream.chunk() => chunk.map_err(upstream_error).map_err(ErrorBadGateway)?,
        };
        let Some(chunk) = bytes else {
            break;
        };
        prefix.extend_from_slice(&chunk);
    }
    delay.check_prefix(&prefix).map_err(ErrorBadGateway)?;

    let length = range.end - range.start;
    let stream = futures_util::stream::try_unfold(
        (upstream, prefix, 0u64),
        move |(mut upstream, mut buf, mut offset)| {
            let delay = delay.clone();
            let range = range.clone();
            async move {
                while offset < range.end {
                    // HTTP 数据块和 TS 包边界无关。留在缓冲区的半包与下一块一起处理。
                    let size = buf.len() / PACKET as usize * PACKET as usize;
                    let bytes = if size > 0 {
                        let mut packets = buf.split_to(size);
                        delay.rewrite(&mut packets)?;
                        packets.freeze()
                    } else if let Some(chunk) = upstream.chunk().await.map_err(upstream_error)? {
                        buf.extend_from_slice(&chunk);
                        continue;
                    } else if !buf.is_empty() {
                        buf.split().freeze()
                    } else {
                        break;
                    };
                    let end = offset + bytes.len() as u64;
                    if end > range.start {
                        let from = range.start.saturating_sub(offset) as usize;
                        let to = (range.end.min(end) - offset) as usize;
                        return Ok(Some((bytes.slice(from..to), (upstream, buf, end))));
                    }
                    offset = end;
                }
                Ok::<_, io::Error>(None)
            }
        },
    )
    .take_until(async move { session.cancelled().await });
    if total.is_some() {
        response.insert_header(("Accept-Ranges", "bytes"));
        return Ok(response.body(SizedStream::new(length, stream)));
    }
    Ok(response.streaming(stream))
}
