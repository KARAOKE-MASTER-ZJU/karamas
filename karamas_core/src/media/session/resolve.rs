//! 识别媒体来源、选择可用清晰度并准备 DASH、HLS 或直播媒体。
use super::{MediaSession, PlaybackMediaType, SessionMedia, cache_root, stopped};
use crate::{
    cast::{MediaFormat, Quality, format_order, select_media_quality},
    media::{
        cache::{RemoteSource, SongCache},
        hls::{HlsProxy, playlist::VodPlaylist, ts, ts_delay::TsDelay},
        mp4::dash,
        virtual_file::VirtualFile,
    },
    sources::{
        acfun,
        bilibili::{BilibiliMedia, get_bilibili_media_with_formats, parse_bilibili_video},
    },
};
use std::{io, sync::Arc, time::Duration};

impl MediaSession {
    pub(crate) async fn detect_live(&self, client: &reqwest::Client) -> io::Result<bool> {
        tokio::select! {
            biased;
            _ = self.cancelled() => Err(stopped()),
            result = self.live_source.get_or_try_init(|| crate::sources::live::resolve(client, &self.song)) => {
                result.map(|source| source.is_some())
            }
        }
    }

    /// 解析歌曲媒体源，按需准备可定位的 DASH 媒体。
    pub(super) async fn resolve(&self, client: &reqwest::Client) -> io::Result<SessionMedia> {
        if let Some(video) = acfun::parse_url(&self.song)? {
            return video.prepare_session(client, self).await;
        }
        if url::Url::parse(&self.song).is_ok_and(|url| matches!(url.scheme(), "http" | "https"))
            && !crate::sources::youtube::is_youtube_url(&self.song)
            && parse_bilibili_video(&self.song).is_err()
        {
            use crate::sources::http::Source;
            let media =
                match crate::sources::http::resolve(client, &self.song, self.quality).await? {
                    Source::Vod(vod) => return self.prepare_vod(client, vod).await,
                    Source::Native(url) => SessionMedia::Direct(url.into()),
                    Source::Mp4(url) => self.prepare_mp4(client, url.into()).await?,
                    Source::Flv { url, filesize } => SessionMedia::Flv { url, filesize },
                    Source::Live(source) => SessionMedia::Live(
                        crate::media::live::LiveMedia::prepare(
                            client,
                            source,
                            self.quality,
                            self.audio_delay_ms,
                        )
                        .await?,
                    ),
                };
            let format = if media.playback_type() == PlaybackMediaType::Hls {
                MediaFormat::Hls
            } else if matches!(media, SessionMedia::Direct(_))
                && crate::sources::http::original_format(&self.song) == Some(MediaFormat::Ts)
            {
                if !self.allows_format(MediaFormat::Ts) {
                    return Err(io::Error::other("单个 TS 文件需要使用 DLNA 媒体反向代理"));
                }
                MediaFormat::Ts
            } else {
                MediaFormat::Mp4
            };
            let quality = match &media {
                SessionMedia::Live(media) => media.quality(),
                _ => Quality::Original,
            };
            self.set_resolved_quality(quality, format);
            return Ok(media);
        }
        // 直播页先取源，再进入通用 HTTP 直链分支，避免把网页 HTML 当作 MP4 转发。
        if self.detect_live(client).await? {
            let source = self
                .live_source
                .get()
                .and_then(Option::as_ref)
                .unwrap()
                .clone();
            let media = crate::media::live::LiveMedia::prepare(
                client,
                source,
                self.quality,
                self.audio_delay_ms,
            )
            .await?;
            self.set_resolved_quality(media.quality(), MediaFormat::Hls);
            return Ok(SessionMedia::Live(media));
        }
        if crate::sources::youtube::is_youtube_url(&self.song) {
            let formats = || {
                format_order(self.format, &self.allowed_formats)
                    .filter(|f| matches!(f, MediaFormat::Dash | MediaFormat::Hls))
            };
            let (quality, _) = select_media_quality(
                (self.quality, self.format),
                formats().flat_map(|format| [Quality::P720, Quality::P1080].map(|q| (q, format))),
            )
            .ok_or_else(|| io::Error::other("YouTube 需要开启媒体反向代理或 HLS 播放"))?;
            let tracks =
                crate::sources::youtube::resolve(&self.song, quality.target_height()).await?;
            let mut error = io::Error::other("YouTube 没有可用的分轨格式");
            for format in formats() {
                match self
                    .prepare_dash(
                        client,
                        &tracks.video_url,
                        &tracks.audio_url,
                        tracks.hls_tracks.as_ref(),
                        format,
                    )
                    .await
                {
                    Ok(media) => {
                        self.set_resolved_quality(tracks.quality, format);
                        if tracks.duration_secs > 0 {
                            self.cache_duration(tracks.duration_secs).await;
                        }
                        return Ok(media);
                    }
                    Err(e) => error = e,
                }
            }
            return Err(error);
        }

        let (bvid, page) = parse_bilibili_video(&self.song).map_err(io::Error::other)?;
        let mut remaining: Vec<_> = format_order(self.format, &self.allowed_formats)
            .filter(|f| *f != MediaFormat::Ts)
            .collect();
        let mut error = io::Error::other("B 站没有可用的媒体格式");
        // 查询返回的实际格式可能已回退，准备失败后只尝试尚未用过的格式。
        while let Some(&preferred) = remaining.first() {
            let resolved = match get_bilibili_media_with_formats(
                &bvid,
                Some(page),
                self.quality.as_qn(),
                preferred,
                &remaining,
            )
            .await
            {
                Ok(resolved) => resolved,
                Err(message) => {
                    error = io::Error::other(message);
                    remaining.remove(0);
                    continue;
                }
            };
            let result = match resolved.media {
                BilibiliMedia::Direct { url } => self.prepare_mp4(client, url).await,
                BilibiliMedia::Dash {
                    video_url,
                    audio_url,
                    ..
                } => {
                    self.prepare_dash(
                        client,
                        &video_url,
                        &audio_url,
                        resolved.hls_tracks.as_ref(),
                        resolved.format,
                    )
                    .await
                }
            };
            match result {
                Ok(media) => {
                    self.set_resolved_quality(resolved.quality, resolved.format);
                    return Ok(media);
                }
                Err(e) => {
                    error = e;
                    remaining.retain(|f| *f != resolved.format && *f != preferred);
                }
            }
        }
        Err(error)
    }

    pub(crate) async fn prepare_vod(
        &self,
        client: &reqwest::Client,
        vod: VodPlaylist,
    ) -> io::Result<SessionMedia> {
        let mut error = io::Error::other("当前模式没有可用的点播格式，请开启 HLS 播放");
        for format in format_order(self.format, &self.allowed_formats) {
            let mut aligned = true;
            let result = match format {
                MediaFormat::Ts if !self.local && !self.hls_direct => {
                    match ts::prepare(client, &vod).await {
                        Some(prepared) => {
                            aligned = prepared.aligned;
                            cache_media(
                                client,
                                prepared.file,
                                prepared.sources,
                                Some(vod.referer.clone()),
                            )
                        }
                        None => Err(io::Error::other(
                            "无法拼接 TS，请在设置中开启「HLS 播放（实验性）」后重试",
                        )),
                    }
                }
                MediaFormat::Hls => HlsProxy::vod(&vod.url, &vod.text, vod.referer.clone())
                    .map(SessionMedia::VodHls),
                _ => continue,
            };
            match result {
                Ok(media) => {
                    if !self.hls_direct
                        && aligned
                        && let Some(first) = &vod.first_ts
                    {
                        let delay = match &media {
                            SessionMedia::Seekable { cache, .. } => {
                                TsDelay::from_cache(cache, self.audio_delay_ms).await
                            }
                            _ => {
                                TsDelay::from_hls(client, first, &vod.referer, self.audio_delay_ms)
                                    .await
                            }
                        };
                        // 识别失败不影响播放，也不向界面报告未生效的偏移。
                        match delay {
                            Ok(delay) => {
                                let _ = self.ts_delay.set(Arc::new(delay));
                            }
                            Err(error) => log::debug!("此视频不能调整 TS 声音偏移：{error}"),
                        }
                    }
                    self.cache_duration(vod.duration_secs).await;
                    self.set_resolved_quality(vod.quality, format);
                    return Ok(media);
                }
                Err(e) => error = e,
            }
        }
        Err(error)
    }

    /// 构建 DASH 媒体的 MP4 索引和歌曲缓存。
    async fn prepare_dash(
        &self,
        client: &reqwest::Client,
        video_url: &str,
        audio_url: &str,
        hls_tracks: Option<&(crate::media::hls::Track, crate::media::hls::Track)>,
        format: MediaFormat,
    ) -> io::Result<SessionMedia> {
        if format == MediaFormat::Hls {
            let (video, audio) =
                hls_tracks.ok_or_else(|| io::Error::other("媒体源缺少 HLS 所需的分段信息"))?;
            return Ok(SessionMedia::Hls(
                crate::media::hls::Playlists::prepare(
                    client,
                    video,
                    audio,
                    !self.hls_direct,
                    if self.hls_direct {
                        0
                    } else {
                        self.audio_delay_ms
                    },
                )
                .await?,
            ));
        }
        let prepared = tokio::time::timeout(
            Duration::from_secs(60),
            dash::prepare_with_audio_delay(client, video_url, audio_url, self.audio_delay_ms),
        )
        .await
        .map_err(|_| io::Error::new(io::ErrorKind::TimedOut, "MP4 preparation timeout"))??;
        cache_media(client, prepared.mp4, prepared.sources, None)
    }

    async fn prepare_mp4(&self, client: &reqwest::Client, url: String) -> io::Result<SessionMedia> {
        if self.audio_delay_ms == 0 || self.hls_direct {
            return Ok(SessionMedia::Mp4(url));
        }
        let prepared = tokio::time::timeout(
            Duration::from_secs(60),
            crate::media::mp4::indexed::prepare_progressive(client, &url, self.audio_delay_ms),
        )
        .await
        .map_err(|_| io::Error::new(io::ErrorKind::TimedOut, "MP4 偏移处理超时"))??;
        cache_media(client, prepared.mp4, prepared.sources, None)
    }
}

fn cache_media(
    client: &reqwest::Client,
    file: VirtualFile,
    sources: Vec<RemoteSource>,
    segment_referer: Option<String>,
) -> io::Result<SessionMedia> {
    let mut cache = SongCache::new(&cache_root()?, client.clone(), sources, 256 * 1024 * 1024)?;
    if let Some(referer) = segment_referer {
        cache = cache.with_segment_referer(referer);
    }
    Ok(SessionMedia::Seekable {
        file: Arc::new(file),
        cache: Arc::new(cache),
    })
}
