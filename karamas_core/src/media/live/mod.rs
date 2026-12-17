//! 直播 HLS 代理和 DASH 分片解密。
mod dash;

use crate::{
    cast::Quality,
    media::hls::{HlsProxy, Resource},
    sources::live::{Resolved, Source},
};
use std::io;

pub struct LiveMedia {
    kind: Kind,
    quality: Quality,
}

enum Kind {
    Hls(HlsProxy),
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
                Kind::Hls(HlsProxy::live(client, url, referer).await?),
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
            quality: actual,
        })
    }

    pub(crate) fn supports_audio_delay(&self) -> bool {
        matches!(self.kind, Kind::Dash(_))
    }

    pub fn quality(&self) -> Quality {
        self.quality
    }

    pub(crate) async fn resource(
        &self,
        client: &reqwest::Client,
        name: &str,
    ) -> io::Result<Resource> {
        match &self.kind {
            Kind::Hls(media) => media.resource(client, name).await,
            Kind::Dash(media) => media.resource(client, name).await,
        }
    }
}
