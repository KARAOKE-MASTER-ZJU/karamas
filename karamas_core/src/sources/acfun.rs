//! A 站视频页和当前分 P 的 HLS 点播源。
use super::{
    DirectMedia,
    live::{fetch, invalid},
};
use crate::{
    cast::{MediaFormat, Quality},
    media::{
        live::LiveMedia,
        session::{MediaSession, SessionMedia},
    },
};
use serde_json::Value;
use std::io;
use url::Url;

const REFERER: &str = "https://www.acfun.cn/";

pub(crate) struct Video {
    url: Url,
    part: usize,
}

struct Resolved {
    url: Url,
    playlist: String,
    quality: Quality,
    duration_secs: u32,
}

// 已识别的 A 站网页即使格式有误，也不能交给 DLNA 当作媒体直链。
pub(crate) fn parse_url(input: &str) -> io::Result<Option<Video>> {
    let Ok(url) = Url::parse(input) else {
        return Ok(None);
    };
    if !matches!(url.host_str(), Some("www.acfun.cn" | "acfun.cn")) {
        return Ok(None);
    }
    let bad_url = || invalid("请使用 A 站视频链接，例如 https://www.acfun.cn/v/ac4621380");
    if !matches!(url.scheme(), "http" | "https")
        || !url.username().is_empty()
        || url.password().is_some()
        || url.port().is_some()
    {
        return Err(bad_url());
    }
    let path = url.path().trim_end_matches('/');
    let video = path.strip_prefix("/v/ac").ok_or_else(bad_url)?;
    let (id, part) = video.split_once('_').unwrap_or((video, "1"));
    if !id.bytes().all(|c| c.is_ascii_digit()) || !part.bytes().all(|c| c.is_ascii_digit()) {
        return Err(bad_url());
    }
    let part = part.parse::<usize>().map_err(|_| bad_url())?;
    if part == 0 || id.parse::<u64>().unwrap_or(0) == 0 {
        return Err(bad_url());
    }
    Ok(Some(Video {
        url: Url::parse(&format!("https://www.acfun.cn{path}")).map_err(|_| bad_url())?,
        part,
    }))
}

fn quality(label: &str) -> Option<Quality> {
    Some(match label {
        "1080p60" => Quality::P1080P60,
        "1080p+" => Quality::P1080H,
        "1080p" => Quality::P1080,
        "720p60" => Quality::P720P60,
        "720p" => Quality::P720,
        "540p" => Quality::P480,
        "360p" => Quality::P360,
        _ => return None,
    })
}

fn representation(item: &Value) -> Option<(Quality, Vec<Url>)> {
    let quality = quality(item["qualityType"].as_str()?)?;
    let urls: Vec<_> = std::iter::once(&item["url"])
        .chain(item["backupUrl"].as_array().into_iter().flatten())
        .filter_map(|value| Url::parse(value.as_str()?).ok())
        .filter(|url| {
            matches!(url.scheme(), "http" | "https")
                && url.username().is_empty()
                && url.password().is_none()
        })
        .collect();
    (!urls.is_empty()).then_some((quality, urls))
}

fn video_info(html: &str) -> io::Result<Value> {
    // 只读赋值后的第一个 JSON 对象，由解析器处理嵌套括号、引号和转义。
    html.match_indices("window.videoInfo")
        .find_map(|(offset, name)| {
            let json = html[offset + name.len()..]
                .trim_start()
                .strip_prefix('=')?
                .trim_start();
            if !json.starts_with('{') {
                return None;
            }
            serde_json::Deserializer::from_str(json)
                .into_iter::<Value>()
                .next()?
                .ok()
        })
        .ok_or_else(|| invalid("A 站页面缺少有效的视频信息"))
}

impl Video {
    fn parse_page(&self, html: &str, preferred: Quality) -> io::Result<(u32, Quality, Vec<Url>)> {
        let info = video_info(html)?;
        let current = &info["currentVideoInfo"];
        let part = &info["videoList"][self.part - 1];
        if let Some(parts) = info["videoList"].as_array()
            && (self.part > parts.len()
                || part["id"]
                    .as_str()
                    .zip(current["id"].as_u64())
                    .is_some_and(|(id, current)| id.parse::<u64>() != Ok(current)))
        {
            return Err(invalid("A 站视频没有返回指定的分 P"));
        }
        // 顶层 durationMillis 是整个合集的时长。
        let duration_secs = current["durationMillis"]
            .as_u64()
            .or_else(|| part["durationMillis"].as_u64())
            .filter(|ms| *ms > 0)
            .and_then(|ms| u32::try_from((ms / 1000).max(1)).ok())
            .ok_or_else(|| invalid("A 站视频缺少当前分 P 的时长"))?;
        let playback: Value = serde_json::from_str(
            current["ksPlayJson"]
                .as_str()
                .ok_or_else(|| invalid("A 站视频缺少播放信息"))?,
        )
        .map_err(|_| invalid("A 站视频播放信息无效"))?;
        let (quality, urls) = playback["adaptationSet"][0]["representation"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(representation)
            .min_by_key(|(quality, _)| {
                (quality.as_qn().abs_diff(preferred.as_qn()), quality.as_qn())
            })
            .ok_or_else(|| invalid("A 站视频没有可用的 HLS 地址"))?;
        Ok((duration_secs, quality, urls))
    }

    pub(crate) async fn prepare_session(
        &self,
        client: &reqwest::Client,
        session: &MediaSession,
    ) -> io::Result<SessionMedia> {
        if !session.allows_format(MediaFormat::Hls) {
            return Err(io::Error::other(
                "请在设置中开启「HLS 播放（实验性）」后再投屏 A 站视频",
            ));
        }
        let source = self.resolve(client, session.quality).await?;
        let media = LiveMedia::vod_hls(&source.url, &source.playlist, REFERER, source.quality)?;
        session.cache_duration(source.duration_secs).await;
        session.set_resolved_quality(source.quality, MediaFormat::Hls);
        Ok(SessionMedia::VodHls(media))
    }

    pub(crate) async fn resolve_direct(
        &self,
        client: &reqwest::Client,
        preferred: Quality,
    ) -> io::Result<DirectMedia> {
        let source = self.resolve(client, preferred).await?;
        Ok(DirectMedia {
            url: source.url.into(),
            quality: source.quality,
            format: MediaFormat::Hls,
            duration_secs: Some(source.duration_secs),
        })
    }

    async fn resolve(&self, client: &reqwest::Client, preferred: Quality) -> io::Result<Resolved> {
        let (_, body) = fetch(client, &self.url, REFERER, 4 * 1024 * 1024).await?;
        let html = std::str::from_utf8(&body).map_err(|_| invalid("A 站页面不是 UTF-8"))?;
        let (duration_secs, quality, urls) = self.parse_page(html, preferred)?;
        let mut last_error = invalid("A 站视频没有可用的 HLS 地址");
        for url in urls {
            match fetch(client, &url, REFERER, 2 * 1024 * 1024).await {
                Ok((url, body)) => {
                    let playlist = std::str::from_utf8(&body)
                        .unwrap_or_default()
                        .trim_start_matches('\u{feff}');
                    if playlist.starts_with("#EXTM3U")
                        && playlist.contains("#EXTINF:")
                        && playlist.contains("#EXT-X-ENDLIST")
                    {
                        return Ok(Resolved {
                            url,
                            playlist: playlist.to_owned(),
                            quality,
                            duration_secs,
                        });
                    }
                    last_error = invalid("A 站没有返回完整的 HLS 点播清单");
                }
                Err(error) => last_error = error,
            }
        }
        Err(last_error)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn video_links_keep_the_part_and_reject_non_video_pages() {
        let single = parse_url("https://www.acfun.cn/v/ac4621380")
            .unwrap()
            .unwrap();
        assert_eq!(single.part, 1);
        let video = parse_url("http://acfun.cn/v/ac35558093_10/?from=share#time")
            .unwrap()
            .unwrap();
        assert_eq!(video.url.as_str(), "https://www.acfun.cn/v/ac35558093_10");
        assert_eq!(video.part, 10);
        assert!(parse_url("https://www.acfun.cn/v/ac35558093_0").is_err());
        assert!(parse_url("https://www.acfun.cn/v/ac35558093_10/more").is_err());
        assert!(
            parse_url("https://www.acfun.cn.example/v/ac4621380")
                .unwrap()
                .is_none()
        );
    }

    #[test]
    fn current_part_uses_its_own_duration_and_signed_urls_in_priority_order() {
        let video = parse_url("https://www.acfun.cn/v/ac123_2")
            .unwrap()
            .unwrap();
        let play = serde_json::json!({"adaptationSet":[{"representation":[
            {"qualityType":"1080p", "height":1920, "url":"https://cdn.example/high.m3u8"},
            {"qualityType":"540p", "url":"https://cdn.example/main.m3u8?pkey=a%2Bb+c&safety_id=4",
             "backupUrl":["file:///invalid", "https://backup.example/low.m3u8?pkey=b%3D"]},
            {"qualityType":"360p", "url":"https://cdn.example/low.m3u8"}
        ]}]});
        let info = serde_json::json!({
            "title": "转义引号 \" 和括号 } {",
            "durationMillis": 15782295,
            "videoList": [{"id":"28353673"}, {"id":"28353704"}],
            "currentVideoInfo": {"id":28353704,"durationMillis":34067,"ksPlayJson":play.to_string()}
        });
        let html =
            format!("<script>window.pageInfo = window.videoInfo = {info}; other({{}});</script>");
        let (seconds, quality, urls) = video.parse_page(&html, Quality::P480).unwrap();
        assert_eq!(seconds, 34);
        assert_eq!(quality, Quality::P480);
        assert_eq!(
            urls.iter().map(Url::as_str).collect::<Vec<_>>(),
            [
                "https://cdn.example/main.m3u8?pkey=a%2Bb+c&safety_id=4",
                "https://backup.example/low.m3u8?pkey=b%3D"
            ]
        );
        assert_eq!(
            video.parse_page(&html, Quality::P720P60).unwrap().1,
            Quality::P1080
        );
        let wrong_part = parse_url("https://www.acfun.cn/v/ac123_1")
            .unwrap()
            .unwrap();
        assert!(wrong_part.parse_page(&html, Quality::P480).is_err());
    }
}
