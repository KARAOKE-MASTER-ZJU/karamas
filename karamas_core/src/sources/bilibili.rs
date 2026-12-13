use reqwest::Client;
use serde_json::Value;
use std::sync::OnceLock;

mod media_qualities;
mod playback_media;
pub use media_qualities::{BilibiliMediaQuality, get_bilibili_media_qualities};
pub(crate) use playback_media::HlsRefresh;
pub use playback_media::ResolvedBilibiliMedia;

/// 全局共享 B站 API 客户端：连接池复用 + 超时。
/// 请求超时由 `crate::config::API_TIMEOUT` 设置。
fn bili_api_client() -> &'static Client {
    static CLIENT: OnceLock<Client> = OnceLock::new();
    CLIENT.get_or_init(|| {
        Client::builder()
            // HTTP/2 超时只取消当前流，后续请求仍会复用失效的连接；HTTP/1.1 超时即丢弃连接。
            .http1_only()
            .timeout(crate::config::API_TIMEOUT)
            .pool_idle_timeout(crate::config::API_POOL_IDLE_TIMEOUT)
            .user_agent("Mozilla/5.0")
            .build()
            .expect("创建 B站 API 客户端失败")
    })
}

/// 列出请求失败的类型和完整错误链，区分超时、建连失败和断连。签名参数在地址里，先去掉地址。
fn request_error(error: reqwest::Error) -> String {
    let error = error.without_url();
    let mut causes = vec![error.to_string()];
    let mut source = std::error::Error::source(&error);
    while let Some(cause) = source {
        causes.push(cause.to_string());
        source = cause.source();
    }
    format!(
        "is_timeout={}，is_connect={}，错误链={}",
        error.is_timeout(),
        error.is_connect(),
        causes.join(" -> ")
    )
}

// 新算法 (2020-03+): https://socialsisteryi.github.io/bilibili-API-collect/docs/misc/bvid_desc.html
const BV_XOR_CODE: u64 = 23442827791579;
const BV_MASK_CODE: u64 = 2251799813685247;
const BV_BASE: u64 = 58;
const BV_ALPHABET: &str = "FcwAPNKTMug3GV5Lj7EJnHpWsx4tb8haYeviqBz6rkCy12mUSDQX9RdoZf";
// ENCODE_MAP = [8,7,0,5,1,3,2,4,6]; DECODE_MAP = reversed(ENCODE_MAP)
const BV_DECODE_MAP: [usize; 9] = [6, 4, 2, 3, 1, 5, 0, 7, 8];

/// 将 B站 BV号 转换为 AV号
pub fn bv_to_aid(bvid: &str) -> u64 {
    let s = bvid.strip_prefix("BV1").unwrap_or(bvid);
    let alpha: Vec<char> = BV_ALPHABET.chars().collect();
    let chars: Vec<char> = s.chars().collect();
    let mut tmp: u64 = 0;
    for i in 0..9 {
        let idx = alpha
            .iter()
            .position(|&a| a == chars[BV_DECODE_MAP[i]])
            .unwrap_or(0) as u64;
        tmp = tmp * BV_BASE + idx;
    }
    (tmp & BV_MASK_CODE) ^ BV_XOR_CODE
}

/// 读取视频默认封面，将 HTTP 图片地址升级为 HTTPS，供应用显示。
pub async fn get_bilibili_cover(video: &str) -> Result<String, String> {
    let (bvid, _) = parse_bilibili_video(video)?;
    let json: Value = bili_api_client()
        .get("https://api.bilibili.com/x/web-interface/view")
        .query(&[("bvid", bvid.as_str())])
        .header("Referer", "https://www.bilibili.com/")
        .send()
        .await
        .map_err(|e| format!("获取封面失败：{}", request_error(e)))?
        .error_for_status()
        .map_err(|e| format!("获取封面失败：{}", request_error(e)))?
        .json()
        .await
        .map_err(|e| format!("解析封面响应失败：{}", request_error(e)))?;
    if json["code"].as_i64() != Some(0) {
        return Err(format!(
            "获取封面失败：{} ({})",
            json["message"].as_str().unwrap_or("B站接口返回错误"),
            json["code"]
        ));
    }
    let pic = json["data"]["pic"]
        .as_str()
        .filter(|pic| !pic.trim().is_empty())
        .ok_or("B站未返回封面地址")?;
    let mut url = url::Url::parse(pic).map_err(|_| "无效的封面地址")?;
    match url.scheme() {
        "http" => url.set_scheme("https").map_err(|_| "无效的封面地址")?,
        "https" => {}
        _ => return Err("不支持的封面地址协议".into()),
    }
    Ok(url.into())
}

/// Public page metadata. `page_index` is zero-based; `page` is for display.
#[derive(Debug, Clone, serde::Serialize)]
#[serde(rename_all = "camelCase")]
pub struct BilibiliPart {
    pub page_index: u32,
    pub page: u32,
    pub cid: u64,
    pub part: String,
    pub duration_secs: u32,
}

/// 获取 B站视频的所有分 P 页数据。
pub async fn get_bilibili_parts(bvid: &str) -> Result<Vec<BilibiliPart>, String> {
    let json: Value = bili_api_client()
        .get("https://api.bilibili.com/x/player/pagelist")
        .query(&[("bvid", bvid)])
        .header("Referer", "https://www.bilibili.com/")
        .send()
        .await
        .map_err(|e| format!("获取分 P 信息失败：{}", request_error(e)))?
        .error_for_status()
        .map_err(|e| format!("获取分 P 信息失败：{}", request_error(e)))?
        .json()
        .await
        .map_err(|e| format!("解析分 P 信息失败：{}", request_error(e)))?;
    if json["code"].as_i64() != Some(0) {
        return Err(format!(
            "B站 API 错误: {} ({})",
            json["message"], json["code"]
        ));
    }
    let data = json["data"]
        .as_array()
        .filter(|data| !data.is_empty())
        .ok_or("该视频没有可用的分 P 数据")?;
    data.iter()
        .enumerate()
        .map(|(index, item)| {
            let page = item["page"]
                .as_u64()
                .and_then(|n| u32::try_from(n).ok())
                .filter(|&n| n == index as u32 + 1)
                .ok_or("无效的分 P 页码")?;
            Ok(BilibiliPart {
                page_index: page - 1,
                page,
                cid: item["cid"]
                    .as_u64()
                    .filter(|&n| n > 0)
                    .ok_or("无效的 CID")?,
                part: item["part"]
                    .as_str()
                    .filter(|s| !s.is_empty())
                    .map(str::to_owned)
                    .unwrap_or_else(|| format!("P{page}")),
                duration_secs: item["duration"]
                    .as_u64()
                    .and_then(|n| u32::try_from(n).ok())
                    .ok_or("无效的分 P 时长")?,
            })
        })
        .collect()
}

/// 获取 B站视频的指定分 P 页的 CID 和时长。
pub async fn get_page_info(bv_id: &str, page: u32) -> Result<(u64, u32), String> {
    let parts = get_bilibili_parts(bv_id).await?;
    let part = parts
        .get(page as usize)
        .ok_or_else(|| format!("分 P 超出范围: {page}"))?;
    Ok((part.cid, part.duration_secs))
}

/// 当前视频分 P 支持的清晰度。
#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize)]
pub struct BilibiliQuality {
    pub qn: u32,
    pub label: String,
}

/// 通过播放接口读取清晰度列表，不下载媒体内容。
pub async fn get_bilibili_qualities(video: &str) -> Result<Vec<BilibiliQuality>, String> {
    let (bvid, page) = parse_bilibili_video(video)?;
    let (cid, _) = get_page_info(&bvid, page).await?;
    let json = bili_api_client()
        .get("https://api.bilibili.com/x/player/playurl")
        .query(&[
            ("bvid", bvid.as_str()),
            ("cid", &cid.to_string()),
            ("qn", "80"),
            ("fnval", "4048"),
            ("fourk", "1"),
        ])
        .header("Referer", format!("https://www.bilibili.com/video/{bvid}"))
        .send()
        .await
        .map_err(|e| format!("获取清晰度失败：{}", request_error(e)))?
        .error_for_status()
        .map_err(|e| format!("获取清晰度失败：{}", request_error(e)))?
        .json::<Value>()
        .await
        .map_err(|e| format!("解析清晰度响应失败：{}", request_error(e)))?;
    parse_bilibili_qualities(&json)
}

fn parse_bilibili_qualities(json: &Value) -> Result<Vec<BilibiliQuality>, String> {
    if json["code"].as_i64() != Some(0) {
        return Err(format!(
            "获取清晰度失败：{} ({})",
            json["message"].as_str().unwrap_or("B站接口返回错误"),
            json["code"]
        ));
    }
    let data = &json["data"];
    let accepted = data["accept_quality"]
        .as_array()
        .ok_or("B站未返回清晰度列表")?;
    let mut qualities = Vec::<BilibiliQuality>::new();
    for (index, value) in accepted.iter().enumerate() {
        let Some(quality) = value
            .as_u64()
            .and_then(|qn| u32::try_from(qn).ok())
            // 仅展示现有投屏控制支持的档位，避免选中后被 set_quality 拒绝。
            .and_then(crate::cast::Quality::from_qn)
        else {
            continue;
        };
        let qn = quality.as_qn();
        if qualities.iter().any(|option| option.qn == qn) {
            continue;
        }
        let format = data["support_formats"].as_array().and_then(|formats| {
            formats
                .iter()
                .find(|item| item["quality"].as_u64() == Some(qn as u64))
        });
        let label = format
            .and_then(|format| {
                ["new_description", "description", "display_desc"]
                    .into_iter()
                    .find_map(|key| {
                        format[key]
                            .as_str()
                            .filter(|label| !label.trim().is_empty())
                    })
            })
            .or_else(|| {
                data["accept_description"][index]
                    .as_str()
                    .filter(|label| !label.trim().is_empty())
            })
            .unwrap_or_else(|| quality.label());
        qualities.push(BilibiliQuality {
            qn,
            label: label.to_owned(),
        });
    }
    if qualities.is_empty() {
        return Err("该分 P 没有可用的投屏清晰度".into());
    }
    Ok(qualities)
}

/// 解析 B站视频输入，支持 BV号、BV URL、bilibili://video/URL、以及带分 P 的格式。
pub fn parse_bilibili_video(input: &str) -> Result<(String, u32), String> {
    let (bvid, page) = if input.starts_with("bilibili://")
        || input.starts_with("https://")
        || input.starts_with("http://")
    {
        let url = url::Url::parse(input).map_err(|_| "无效的视频 URL")?;
        let app = url.scheme() == "bilibili";
        if app {
            if url.host_str() != Some("video") {
                return Err("仅支持普通 BV 视频".into());
            }
        } else if !matches!(
            url.host_str(),
            Some("www.bilibili.com" | "bilibili.com" | "m.bilibili.com")
        ) {
            return Err("仅支持普通 BV 视频".into());
        }
        let path = url.path().trim_matches('/');
        let bvid = if app {
            path
        } else {
            path.strip_prefix("video/").ok_or("仅支持普通 BV 视频")?
        };
        let pairs: Vec<_> = url.query_pairs().collect();
        let page = if app {
            pairs.iter().find(|(k, _)| k == "page")
        } else {
            None
        };
        let index = if let Some((_, value)) = page {
            value.parse::<u32>().map_err(|_| "无效的分 P 索引")?
        } else if let Some((_, value)) = pairs.iter().find(|(k, _)| k == "p") {
            value
                .parse::<u32>()
                .ok()
                .and_then(|n| n.checked_sub(1))
                .ok_or("无效的分 P 页码")?
        } else {
            0
        };
        (bvid.to_owned(), index)
    } else {
        let (bvid, page) = input.split_once("-page").unwrap_or((input, "0"));
        (
            bvid.to_owned(),
            page.parse::<u32>().map_err(|_| "无效的分 P 索引")?,
        )
    };
    if bvid.len() != 12
        || !bvid.starts_with("BV")
        || !bvid.bytes().skip(2).all(|c| c.is_ascii_alphanumeric())
    {
        return Err("仅支持普通 BV 视频".into());
    }
    Ok((bvid, page))
}

/// 获取 B站视频的指定分 P 页的时长。
pub async fn get_page_duration(bv_id: &str, page: u32) -> Result<u32, String> {
    get_page_info(bv_id, page).await.map(|(_, d)| d)
}

/// 获取BiliBili视频直链
///
/// # Arguments
/// * `bv_id` - 视频BV号（例如："BV1AP411x7YW"）
/// * `page` - 分P页码，默认为0
///
/// # Returns
/// * `Result<String, String>` - 返回直链URL或错误信息
pub async fn get_bilibili_direct_link(bv_id: &str, page: Option<u32>) -> Result<String, String> {
    match get_bilibili_media_with_format(bv_id, page, 64, crate::cast::MediaFormat::Mp4, false)
        .await?
        .media
    {
        BilibiliMedia::Direct { url } => Ok(url),
        BilibiliMedia::Dash { .. } => Err("720P 接口意外返回 DASH".to_string()),
    }
}

/// B站媒体地址，区分音画 MP4 和独立的 DASH 视频、音频轨。
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum BilibiliMedia {
    Direct {
        url: String,
    },
    Dash {
        video_url: String,
        audio_url: String,
        width: u32,
        height: u32,
    },
}

/// 根据保存的清晰度和取源方式 从当前分 P 的可用点中取源。
pub async fn get_bilibili_media_with_format(
    bv_id: &str,
    page: Option<u32>,
    qn: u32,
    format: crate::cast::MediaFormat,
    allow_mix: bool,
) -> Result<ResolvedBilibiliMedia, String> {
    let formats: &[crate::cast::MediaFormat] = if allow_mix {
        &[
            crate::cast::MediaFormat::Mp4,
            crate::cast::MediaFormat::Dash,
        ]
    } else {
        &[crate::cast::MediaFormat::Mp4]
    };
    get_bilibili_media_with_formats(bv_id, page, qn, format, formats).await
}

/// 按当前播放端允许的模式选档，HLS 与 DASH 分别参与回退。
pub(crate) async fn get_bilibili_media_with_formats(
    bv_id: &str,
    page: Option<u32>,
    qn: u32,
    format: crate::cast::MediaFormat,
    formats: &[crate::cast::MediaFormat],
) -> Result<ResolvedBilibiliMedia, String> {
    let started = std::time::Instant::now();
    let (cid, _) = get_page_info(bv_id, page.unwrap_or(0)).await?;
    let cid_ms = started.elapsed().as_millis();
    let playurl_started = std::time::Instant::now();
    let result = playback_media::resolve(bv_id, &cid.to_string(), qn, format, formats).await;
    log::info!(target: "DLNA1080", "B站媒体解析完成: bvid={}, 目标=({}, {:?}), cid_ms={}, playurl_ms={}, success={}", bv_id, qn, format, cid_ms, playurl_started.elapsed().as_millis(), result.is_ok());
    result
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    #[ignore = "public Bilibili network fixture; run manually before release"]
    async fn test_anonymous_1080_dash() {
        let media = get_bilibili_media_with_format(
            "BV1dqj16aECG",
            Some(0),
            80,
            crate::cast::MediaFormat::Dash,
            true,
        )
        .await
        .expect("目标视频应提供匿名 1080P DASH");
        match media.media {
            BilibiliMedia::Dash {
                width,
                height,
                video_url,
                audio_url,
            } => {
                assert_eq!((width, height), (1920, 1080));
                assert!(video_url.starts_with("https://"));
                assert!(audio_url.starts_with("https://"));
            }
            BilibiliMedia::Direct { .. } => panic!("1080P 不应退回单文件 720P"),
        }
    }
}
