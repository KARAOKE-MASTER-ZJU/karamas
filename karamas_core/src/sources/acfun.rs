//! A 站视频页和当前分 P 的 HLS 点播源。
use super::{
    DirectMedia, MediaQuality,
    http::{self, fetch, invalid},
};
use crate::{
    cast::{MediaFormat, Quality},
    media::{
        hls::playlist::{MAX_PLAYLIST_BYTES, VodPlaylist},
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
    playlist: VodPlaylist,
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

struct Representation {
    quality: Quality,
    label: String,
    urls: Vec<Url>,
}

fn representation(item: &Value) -> Option<Representation> {
    let name = item["qualityType"].as_str()?;
    let quality = quality(name)?;
    let label = item["qualityLabel"]
        .as_str()
        .filter(|s| !s.trim().is_empty())
        .unwrap_or(name)
        .to_owned();
    let urls: Vec<_> = std::iter::once(&item["url"])
        .chain(item["backupUrl"].as_array().into_iter().flatten())
        .filter_map(|value| Url::parse(value.as_str()?).ok())
        .filter(|url| {
            matches!(url.scheme(), "http" | "https")
                && url.username().is_empty()
                && url.password().is_none()
        })
        .collect();
    (!urls.is_empty()).then_some(Representation {
        quality,
        label,
        urls,
    })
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
    fn parse_page(&self, html: &str) -> io::Result<(u32, Vec<Representation>)> {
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
        let items: Vec<_> = playback["adaptationSet"][0]["representation"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(representation)
            .collect();
        if items.is_empty() {
            return Err(invalid("A 站视频没有可用的 HLS 地址"));
        }
        Ok((duration_secs, items))
    }

    async fn representations(
        &self,
        client: &reqwest::Client,
    ) -> io::Result<(u32, Vec<Representation>)> {
        let (_, body) = fetch(client, &self.url, REFERER, 4 * 1024 * 1024).await?;
        let html = std::str::from_utf8(&body).map_err(|_| invalid("A 站页面不是 UTF-8"))?;
        self.parse_page(html)
    }

    pub(super) async fn qualities(
        &self,
        client: &reqwest::Client,
    ) -> io::Result<Vec<MediaQuality>> {
        let (_, items) = self.representations(client).await?;
        Ok(items
            .into_iter()
            .map(|item| MediaQuality::vod(item.quality.as_qn(), item.label, true))
            .collect())
    }

    fn choose(items: Vec<Representation>, preferred: Quality) -> io::Result<Representation> {
        items
            .into_iter()
            .min_by_key(|item| {
                (
                    item.quality.as_qn().abs_diff(preferred.as_qn()),
                    item.quality.as_qn(),
                )
            })
            .ok_or_else(|| invalid("A 站视频没有可用的 HLS 地址"))
    }

    pub(crate) async fn prepare_session(
        &self,
        client: &reqwest::Client,
        session: &MediaSession,
    ) -> io::Result<SessionMedia> {
        let source = self.resolve(client, session.quality).await?;
        session.prepare_vod(client, source.playlist).await
    }

    pub(crate) async fn resolve_direct(
        &self,
        client: &reqwest::Client,
        preferred: Quality,
    ) -> io::Result<DirectMedia> {
        let source = self.resolve(client, preferred).await?;
        Ok(DirectMedia {
            url: source.playlist.url.into(),
            quality: source.playlist.quality,
            format: MediaFormat::Hls,
            duration_secs: Some(source.duration_secs),
            live: false,
        })
    }

    async fn resolve(&self, client: &reqwest::Client, preferred: Quality) -> io::Result<Resolved> {
        let (duration_secs, items) = self.representations(client).await?;
        let Representation { quality, urls, .. } = Self::choose(items, preferred)?;
        let mut last_error = invalid("A 站视频没有可用的 HLS 地址");
        for url in urls {
            match fetch(client, &url, REFERER, MAX_PLAYLIST_BYTES).await {
                Ok((url, body)) => {
                    match http::resolve_hls(client, url, &body, REFERER.into(), quality).await {
                        Ok(http::Source::Vod(playlist)) => {
                            return Ok(Resolved {
                                playlist,
                                duration_secs,
                            });
                        }
                        Ok(_) => last_error = invalid("A 站没有返回完整的 HLS 点播清单"),
                        Err(error) => last_error = error,
                    }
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
            {"qualityType":"540p", "qualityLabel":"540P 清晰", "url":"https://cdn.example/main.m3u8?pkey=a%2Bb+c&safety_id=4",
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
        let (seconds, items) = video.parse_page(&html).unwrap();
        let Representation {
            quality,
            label,
            urls,
        } = Video::choose(items, Quality::P480).unwrap();
        assert_eq!(label, "540P 清晰");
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
            Video::choose(video.parse_page(&html).unwrap().1, Quality::P720P60)
                .unwrap()
                .quality,
            Quality::P1080
        );
        let wrong_part = parse_url("https://www.acfun.cn/v/ac123_1")
            .unwrap()
            .unwrap();
        assert!(wrong_part.parse_page(&html).is_err());
    }
}
