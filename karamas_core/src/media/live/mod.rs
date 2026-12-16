//! 直播与点播的 HLS 资源代理、直播 DASH 分片解密。
mod dash;
mod hls;

use crate::{
    cast::Quality,
    sources::live::{Resolved, Source},
};
use std::io;
use url::Url;

pub(crate) enum Resource {
    Playlist(String),
    File(std::sync::Arc<tempfile::NamedTempFile>),
    Remote(Url),
}

pub struct LiveMedia {
    kind: Kind,
    referer: String,
    quality: Quality,
}

enum Kind {
    Hls(hls::Hls),
    Dash(Box<dash::Dash>),
}

impl LiveMedia {
    pub(crate) async fn prepare(
        client: &reqwest::Client,
        resolved: Resolved,
        quality: Quality,
        audio_delay_ms: i32,
    ) -> io::Result<Self> {
        let Resolved { source, referer } = resolved;
        let (kind, actual) = match source {
            Source::Hls(url) => (
                Kind::Hls(hls::Hls::new(client, url, &referer).await?),
                quality,
            ),
            Source::Dash { manifest, keys } => {
                let media =
                    dash::Dash::new(client, manifest, &referer, keys, quality, audio_delay_ms)
                        .await?;
                let actual = media.quality();
                (Kind::Dash(Box::new(media)), actual)
            }
        };
        Ok(Self {
            kind,
            referer,
            quality: actual,
        })
    }

    pub(crate) fn vod_hls(
        url: &Url,
        playlist: &str,
        referer: &str,
        quality: Quality,
    ) -> io::Result<Self> {
        Ok(Self {
            kind: Kind::Hls(hls::Hls::vod(url, playlist)?),
            referer: referer.to_owned(),
            quality,
        })
    }

    pub(crate) fn supports_audio_delay(&self) -> bool {
        matches!(self.kind, Kind::Dash(_))
    }

    pub fn quality(&self) -> Quality {
        self.quality
    }

    pub(crate) fn referer(&self) -> &str {
        &self.referer
    }

    pub(crate) async fn resource(
        &self,
        client: &reqwest::Client,
        name: &str,
    ) -> io::Result<Resource> {
        match &self.kind {
            Kind::Hls(media) => media.resource(client, name, &self.referer).await,
            Kind::Dash(media) => media.resource(client, name).await,
        }
    }
}
