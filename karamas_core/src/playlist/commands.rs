use super::PlaylistManager;
use serde_json::json;

#[derive(Debug)]
pub(crate) enum SwitchSongError {
    Retryable(String),
    Rejected(String),
}

impl std::fmt::Display for SwitchSongError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Retryable(message) | Self::Rejected(message) => f.write_str(message),
        }
    }
}

impl PlaylistManager {
    /// Read song and hash from one authoritative room response, without consuming
    /// the sync loop's hash or suppressing its playback callback.
    pub(crate) async fn current_song_snapshot(
        &self,
    ) -> Result<crate::playlist::parts::CurrentSongSnapshot, crate::playlist::parts::PartError>
    {
        use crate::playlist::parts::{CurrentSongSnapshot, PartError};
        let json: serde_json::Value = self
            .client
            .get(format!(
                "{}/api/songListInfo",
                self.url.trim_end_matches('/')
            ))
            .query(&[("roomId", self.room_id.as_str())])
            .send()
            .await
            .map_err(|e| PartError::new("ROOM_ERROR", e.to_string()))?
            .error_for_status()
            .map_err(|e| PartError::new("ROOM_ERROR", e.to_string()))?
            .json()
            .await
            .map_err(|e| PartError::new("ROOM_ERROR", e.to_string()))?;
        let song = &json["list"]["singing"];
        if json["changed"].as_bool() != Some(true) || !json["list"].is_object() {
            return Err(PartError::new("ROOM_ERROR", "无效的房间响应"));
        }
        if song.is_null() {
            return Err(PartError::new("NO_CURRENT_SONG", "当前没有歌曲"));
        }
        let field = |value: &serde_json::Value| {
            value
                .as_str()
                .map(str::to_owned)
                .ok_or_else(|| PartError::new("ROOM_ERROR", "房间歌曲字段不完整"))
        };
        Ok(CurrentSongSnapshot {
            song_id: field(&song["id"])?,
            song_url: field(&song["url"])?,
            song_title: field(&song["title"])?,
            room_hash: field(&json["hash"])?,
        })
    }

    /// 提交当前歌曲的分 P 修改，返回是否已提交。
    pub(crate) async fn edit_current_part(
        &self,
        song: &crate::playlist::parts::CurrentSongSnapshot,
        target_url: &str,
        unchanged: bool,
    ) -> Result<bool, crate::playlist::parts::PartError> {
        use crate::playlist::parts::PartError;
        if unchanged {
            return Ok(false);
        }
        let send = |path: &str, body: serde_json::Value| {
            self.client
                .post(format!("{}/api/{path}", self.url.trim_end_matches('/')))
                .query(&[("roomId", &self.room_id)])
                .json(&body)
                .send()
        };
        let connection_error = |e: reqwest::Error| {
            PartError::new(
                "RESULT_UNKNOWN",
                format!("修改分 P 时连接异常，请刷新确认是否生效：{e}"),
            )
        };
        // editSong 按歌曲 ID 修改，切歌期间提交也只改这首歌。
        let mut response = send(
            "editSong",
            json!({"songId": song.song_id, "patch": {"url": target_url}}),
        )
        .await
        .map_err(connection_error)?;
        // TODO(legacy-song-edit) 已弃用：点歌台 v0.8.0 及更早版本没有 /api/editSong。
        // 不再兼容这些版本后，删除此回退和 CurrentSongSnapshot 的 song_title、room_hash。
        if response.status() == reqwest::StatusCode::NOT_FOUND {
            response = send(
                "editCurrentSong",
                json!({"idArrayHash": song.room_hash, "song": {
                    "id": song.song_id, "title": song.song_title, "url": target_url,
                }}),
            )
            .await
            .map_err(connection_error)?;
        }
        let status = response.status();
        if !status.is_success() {
            return Err(PartError::new(
                if status.is_server_error() {
                    "RESULT_UNKNOWN"
                } else {
                    "ROOM_ERROR"
                },
                format!("修改分 P 请求失败：HTTP {status}，请刷新确认"),
            ));
        }
        let json: serde_json::Value = response.json().await.map_err(|e| {
            PartError::new(
                "RESULT_UNKNOWN",
                format!("读取分 P 修改结果失败，请刷新确认是否生效：{e}"),
            )
        })?;
        if json["success"].as_bool() == Some(true) {
            Ok(true)
        } else if json["success"].as_bool() == Some(false) {
            Err(PartError::new(
                if json["code"] == "REJECT" {
                    "STALE_CONTEXT"
                } else {
                    "ROOM_ERROR"
                },
                json["msg"].as_str().unwrap_or(if json["code"] == "REJECT" {
                    "歌单已变化，请重试"
                } else {
                    "修改被拒绝，请重试"
                }),
            ))
        } else {
            Err(PartError::new(
                "RESULT_UNKNOWN",
                "房间返回异常，请刷新确认分 P 是否生效",
            ))
        }
    }

    /// 请求点歌台切换到下一首。
    pub async fn next_song(&mut self) -> Result<(), String> {
        self.switch_song(true).await
    }

    /// 请求点歌台切换到上一首。
    pub async fn prev_song(&mut self) -> Result<(), String> {
        self.switch_song(false).await
    }

    /// 使用当前歌单 hash 请求切歌。
    pub async fn switch_song(&mut self, next: bool) -> Result<(), String> {
        let hash = self.current_hash().await;
        self.switch_song_with_hash(next, &hash)
            .await
            .map_err(|e| e.to_string())
    }

    /// 读取最近同步的歌单 hash。
    pub(crate) async fn current_hash(&self) -> String {
        self.hash
            .lock()
            .await
            .clone()
            .unwrap_or_else(|| "EMPTY_LIST_HASH".into())
    }

    /// 使用指定歌单 hash 请求切歌。
    pub(crate) async fn switch_song_with_hash(
        &self,
        next: bool,
        hash: &str,
    ) -> Result<(), SwitchSongError> {
        Self::send_switch_request(self.switch_request(next, hash)).await
    }

    /// 构建携带歌单 hash 的切歌请求。
    /// 重试时克隆同一请求，沿用同一个 request-id，点歌台据此忽略重复切歌。
    pub(crate) fn switch_request(&self, next: bool, hash: &str) -> reqwest::RequestBuilder {
        let url = format!(
            "{}/api/{}Song?roomId={}",
            self.url,
            if next { "next" } else { "prev" },
            self.room_id
        );
        self.client
            .post(url)
            .header("request-id", uuid::Uuid::new_v4().to_string())
            .json(&json!({"idArrayHash": hash}))
    }

    /// 发送切歌请求，区分可重试错误和请求拒绝。
    pub(crate) async fn send_switch_request(
        request: reqwest::RequestBuilder,
    ) -> Result<(), SwitchSongError> {
        let resp = request
            .send()
            .await
            .map_err(|e| SwitchSongError::Retryable(format!("发送请求失败: {}", e)))?;
        let status = resp.status();
        if status.is_server_error() || status.as_u16() == 408 || status.as_u16() == 429 {
            return Err(SwitchSongError::Retryable(format!(
                "请求失败: HTTP {}",
                status
            )));
        }
        if !status.is_success() {
            return Err(SwitchSongError::Rejected(format!(
                "请求失败: HTTP {}",
                status
            )));
        }
        let resp_json: serde_json::Value = resp
            .json()
            .await
            .map_err(|e| SwitchSongError::Retryable(format!("解析JSON失败: {}", e)))?;

        // 重复请求时，新版点歌台重放首次结果，以 success 为准；首次仍在处理时稍后再试。
        // 旧版点歌台只回 duplicated，无法区分首次是否生效，按未确认处理。
        if resp_json["pending"].as_bool() == Some(true) {
            return Err(SwitchSongError::Retryable("点歌台仍在处理同一请求".into()));
        }
        if !resp_json["success"].as_bool().unwrap_or(false) {
            return Err(SwitchSongError::Rejected(format!(
                "请求失败: {}",
                resp_json
            )));
        }

        Ok(())
    }
}
