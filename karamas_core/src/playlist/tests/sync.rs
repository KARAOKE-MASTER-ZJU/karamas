use super::*;
use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader};
use tokio::net::{TcpListener, TcpStream};
use tokio_tungstenite::accept_async;

// HTTP 和 WS 共用房间地址。测试端可以独立决定何时完成握手或返回歌单。
struct Room {
    http: mpsc::UnboundedReceiver<TcpStream>,
    ws: mpsc::UnboundedReceiver<TcpStream>,
}

async fn room() -> (PlaylistManager, Room) {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    let (http_tx, http) = mpsc::unbounded_channel();
    let (ws_tx, ws) = mpsc::unbounded_channel();
    tokio::spawn(async move {
        loop {
            let (mut stream, _) = listener.accept().await.unwrap();
            let mut header = [0; 512];
            let n = stream.peek(&mut header).await.unwrap();
            if header[..n].starts_with(b"GET /api/ws?") {
                ws_tx.send(stream).unwrap();
            } else {
                let mut lines = BufReader::new(&mut stream).lines();
                let request = lines.next_line().await.unwrap().unwrap();
                assert!(request.starts_with("GET /api/songListInfo?"));
                while !lines.next_line().await.unwrap().unwrap().is_empty() {}
                http_tx.send(stream).unwrap();
            }
        }
    });
    (PlaylistManager::new(&url, "test".into()), Room { http, ws })
}

async fn receive<T>(rx: &mut mpsc::UnboundedReceiver<T>) -> T {
    time::timeout(Duration::from_secs(2), rx.recv())
        .await
        .unwrap()
        .unwrap()
}

impl Room {
    async fn reply(&mut self, status: u16, body: &str) {
        let mut stream = receive(&mut self.http).await;
        let response = format!(
            "HTTP/1.1 {status} Test\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
            body.len()
        );
        stream.write_all(response.as_bytes()).await.unwrap();
    }

    // 用不同的歌曲确认每次同步都已处理完，再推进下一次定时器。
    async fn play(&mut self, id: &str, played: &mut mpsc::UnboundedReceiver<String>) {
        let song =
            serde_json::json!({"changed":true,"hash":id,"list":{"singing":{"id":id,"url":id}}});
        self.reply(200, &song.to_string()).await;
        assert_eq!(receive(played).await, id);
    }
}

fn start(
    manager: &PlaylistManager,
) -> (tokio::task::JoinHandle<()>, mpsc::UnboundedReceiver<String>) {
    let (tx, rx) = mpsc::unbounded_channel();
    let handle = manager.start_ws_update(
        &tokio::runtime::Handle::current(),
        move |url| {
            tx.send(url).unwrap();
            Box::pin(async {})
        },
        None,
    );
    (handle, rx)
}

// 只跳过定时等待。真实回环 I/O 期间让时钟照常运行，避免空闲时自动跳到请求超时。
async fn advance(duration: Duration) {
    time::pause();
    time::advance(duration).await;
    time::resume();
}

#[tokio::test]
async fn stalled_handshake_does_not_delay_initial_or_offline_sync() {
    let (manager, mut room) = room().await;
    let (task, mut played) = start(&manager);
    let _held = receive(&mut room.ws).await;
    room.play("first", &mut played).await;
    advance(OFFLINE_SYNC_INTERVAL).await;
    room.play("second", &mut played).await;

    advance(WS_CONNECT_TIMEOUT - OFFLINE_SYNC_INTERVAL).await;
    room.play("third", &mut played).await;
    advance(WS_RECONNECT_DELAY).await;
    let mut retry = receive(&mut room.ws).await;
    task.abort();
    assert!(task.await.unwrap_err().is_cancelled());
    let mut tail = Vec::new();
    time::timeout(Duration::from_secs(2), retry.read_to_end(&mut tail))
        .await
        .unwrap()
        .unwrap();
    advance(OFFLINE_SYNC_INTERVAL).await;
    assert!(
        time::timeout(Duration::from_millis(100), room.http.recv())
            .await
            .is_err()
    );
}

#[tokio::test]
async fn disconnect_wakes_online_sync_and_starts_offline_polling() {
    let (manager, mut room) = room().await;
    let (task, mut played) = start(&manager);
    room.play("entry", &mut played).await;
    let ws = accept_async(receive(&mut room.ws).await).await.unwrap();
    room.play("online", &mut played).await;
    drop(ws);
    room.play("disconnected", &mut played).await;
    advance(OFFLINE_SYNC_INTERVAL).await;
    room.play("offline", &mut played).await;
    task.abort();
}

#[tokio::test]
async fn silent_socket_reconnects_even_if_the_http_sync_is_blocked() {
    let (manager, mut room) = room().await;
    let (task, mut played) = start(&manager);
    room.play("entry", &mut played).await;
    let mut ws = accept_async(receive(&mut room.ws).await).await.unwrap();
    room.play("online", &mut played).await;

    advance(WS_PING_INTERVAL).await;
    let ping = time::timeout(Duration::from_secs(2), ws.next())
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert!(matches!(ping, Message::Ping(_)));
    // 收到 Ping 后停用 WS 读写，避免服务端自动发出 Pong。直接等底层 TCP 关闭。
    advance(WS_PONG_TIMEOUT).await;
    let mut tail = Vec::new();
    time::timeout(Duration::from_secs(2), ws.get_mut().read_to_end(&mut tail))
        .await
        .unwrap()
        .unwrap();

    // 故意不回复 HTTP，WS 仍应独立重连。
    let _held_http = receive(&mut room.http).await;
    advance(WS_RECONNECT_DELAY).await;
    let _reconnected = accept_async(receive(&mut room.ws).await).await.unwrap();
    task.abort();
}

#[tokio::test]
async fn update_after_ping_keeps_the_session_alive_without_a_pong() {
    let (manager, mut room) = room().await;
    let (task, mut played) = start(&manager);
    room.play("entry", &mut played).await;
    let mut ws = accept_async(receive(&mut room.ws).await).await.unwrap();
    room.play("online", &mut played).await;

    advance(WS_PING_INTERVAL).await;
    // 看到客户端已发数据，但不让服务端的 WS 库读取 Ping。
    let mut byte = [0];
    let n = time::timeout(Duration::from_secs(2), ws.get_ref().peek(&mut byte))
        .await
        .unwrap()
        .unwrap();
    assert_eq!(n, 1);
    ws.send(Message::Text(r#"{"type":"UPDATE","hash":"new"}"#.into()))
        .await
        .unwrap();
    room.play("new", &mut played).await;
    advance(WS_PONG_TIMEOUT).await;
    // 超过原来的 Pong 等待期限后，连接仍能处理 Ping。
    ws.send(Message::Ping(b"alive".as_slice().into()))
        .await
        .unwrap();
    time::timeout(Duration::from_secs(2), async {
        while let Some(frame) = ws.next().await {
            if let Message::Pong(data) = frame.unwrap() {
                assert_eq!(data.as_ref(), b"alive");
                return;
            }
        }
        panic!("收到歌单更新后仍断开了连接");
    })
    .await
    .unwrap();
    task.abort();
}

#[tokio::test]
async fn manual_success_resets_the_periodic_failure_streak_and_clears_the_warning() {
    let (manager, mut room) = room().await;
    // 先发生两次临时错误。手动刷新成功后，下一次失败应当重新计数。
    for failures in [2, 3] {
        for count in 1..=failures {
            let (result, ()) = tokio::join!(
                manager.sync_playlist_from(|_| async {}, SyncTrigger::Periodic),
                room.reply(503, "")
            );
            assert!(result.is_err());
            assert_eq!(manager.get_sync_error().await.is_some(), count == 3);
        }
        let (result, ()) = tokio::join!(
            manager.refresh_playlist(|_| async {}),
            room.reply(200, r#"{"changed":false}"#)
        );
        result.unwrap();
        assert!(manager.get_sync_error().await.is_none());
    }
}

fn update(hash: &str, singing: Value, next: Value) -> Value {
    serde_json::json!({
        "type": "UPDATE", "hash": hash,
        "summary": {
            "singing": singing, "next": next,
            "queuedCount": if next.is_null() { 0 } else { 2 },
            "sungCount": 4
        }
    })
}

#[tokio::test]
async fn ws_summary_plays_without_http_and_pairs_the_next_song_with_its_hash() {
    use tokio_tungstenite::{accept_hdr_async, tungstenite::handshake::server::Request};

    let (manager, mut room) = room().await;
    let (task, mut played) = start(&manager);
    room.play("entry", &mut played).await;
    let mut ws = accept_hdr_async(
        receive(&mut room.ws).await,
        |request: &Request, response| {
            let query = request.uri().query().unwrap();
            assert!(query.split('&').any(|p| p == "features=summary"));
            Ok(response)
        },
    )
    .await
    .unwrap();
    room.play("online", &mut played).await;

    let msg = update(
        "H1",
        serde_json::json!({"id":"A","title":"当前歌曲","url":"BV-A","addedBy":"小明"}),
        serde_json::json!({"id":"B","title":"下一首","url":"bilibili://video/BV1LS4MzKE8y?page=1"}),
    );
    ws.send(Message::Text(msg.to_string().into()))
        .await
        .unwrap();
    assert_eq!(receive(&mut played).await, "BV-A");
    assert_eq!(manager.get_song_title().await.as_deref(), Some("当前歌曲"));
    assert_eq!(manager.get_song_added_by().await.as_deref(), Some("小明"));
    assert_eq!(manager.get_queued_count().await, 2);
    assert_eq!(manager.get_sung_count().await, 4);
    let (next, hash) = manager.take_next_song().unwrap();
    assert_eq!(next.url, "BV1LS4MzKE8y-page1");
    let request = manager.switch_request(true, &hash).build().unwrap();
    let body: Value = serde_json::from_slice(request.body().unwrap().as_bytes().unwrap()).unwrap();
    assert_eq!(body["idArrayHash"], msg["hash"]);
    assert!(room.http.try_recv().is_err());
    task.abort();
}

#[tokio::test]
async fn summary_interrupts_an_inflight_fetch_and_clears_the_sync_error() {
    let (manager, mut room) = room().await;
    let (task, mut played) = start(&manager);
    room.play("entry", &mut played).await;
    let mut ws = accept_async(receive(&mut room.ws).await).await.unwrap();
    // WS 连上后会再对齐歌单。保持这次 HTTP 请求挂起，观察通知能否独立切歌。
    let _blocked = receive(&mut room.http).await;
    manager.sync_error.lock().await.message = Some("上次同步失败".into());
    let msg = update("H1", serde_json::json!({"id":"A","url":"A"}), Value::Null);
    ws.send(Message::Text(msg.to_string().into()))
        .await
        .unwrap();
    assert_eq!(receive(&mut played).await, "A");
    assert!(manager.get_sync_error().await.is_none());
    assert_eq!(manager.current_hash().await, "H1");
    task.abort();
}

#[tokio::test]
async fn hash_only_or_invalid_update_falls_back_to_http() {
    let (manager, mut room) = room().await;
    let (task, mut played) = start(&manager);
    room.play("entry", &mut played).await;
    let mut ws = accept_async(receive(&mut room.ws).await).await.unwrap();
    room.play("online", &mut played).await;
    for (id, msg) in [
        (
            "legacy",
            serde_json::json!({"type":"UPDATE","hash":"legacy"}),
        ),
        (
            "missing",
            serde_json::json!({"type":"UPDATE","hash":"missing","summary":{"next":null,"queuedCount":0,"sungCount":0}}),
        ),
        (
            "invalid",
            update("invalid", serde_json::json!({"id":"A"}), Value::Null),
        ),
    ] {
        let previous = manager.current_hash().await;
        ws.send(Message::Text(msg.to_string().into()))
            .await
            .unwrap();
        room.play(id, &mut played).await;
        assert_ne!(previous, manager.current_hash().await);
    }
    task.abort();
}

#[tokio::test]
async fn latest_summary_can_restore_the_current_hash_or_clear_the_room() {
    let (manager, mut room) = room().await;
    let current = update(
        "H0",
        serde_json::json!({"id":"A","url":"A"}),
        serde_json::json!({"id":"B","url":"B"}),
    );
    let skipped = update("H1", serde_json::json!({"id":"B","url":"B"}), Value::Null);
    let empty = update("H2", Value::Null, Value::Null);
    let mut played = Vec::new();
    for batch in [vec![&current], vec![&skipped, &current], vec![&empty]] {
        for message in batch {
            manager.receive_update(message).await;
        }
        time::timeout(Duration::from_secs(2), async {
            manager.sync_wakeup.notified().await;
            manager
                .sync_playlist_from(
                    |url| {
                        played.push(url);
                        async {}
                    },
                    SyncTrigger::Wake,
                )
                .await
                .unwrap();
        })
        .await
        .unwrap();
        assert_eq!(played, ["A"]);
    }
    assert_eq!(manager.current_hash().await, "H2");
    assert!(manager.get_song_id().await.is_none());
    assert!(manager.get_song_playing().await.is_none());
    assert!(manager.take_next_song().is_none());
    assert_eq!(manager.get_queued_count().await, 0);
    assert!(room.http.try_recv().is_err());
}

#[tokio::test]
async fn summaries_do_not_postpone_http_or_restart_an_interrupted_poll() {
    let (manager, mut room) = room().await;
    let (task, mut played) = start(&manager);
    room.play("entry", &mut played).await;
    let mut ws = accept_async(receive(&mut room.ws).await).await.unwrap();
    room.play("online", &mut played).await;

    // 两次换歌都只走 WS。到上次 HTTP 同步的第 30 秒仍要发起保活。
    for (seconds, id) in [(12, "A"), (12, "B")] {
        advance(Duration::from_secs(seconds)).await;
        let msg = update(id, serde_json::json!({"id":id,"url":id}), Value::Null);
        ws.send(Message::Text(msg.to_string().into()))
            .await
            .unwrap();
        assert_eq!(receive(&mut played).await, id);
        assert!(room.http.try_recv().is_err());
    }
    advance(Duration::from_secs(6)).await;
    let mut poll = receive(&mut room.http).await;
    let msg = update("C", serde_json::json!({"id":"C","url":"C"}), Value::Null);
    ws.send(Message::Text(msg.to_string().into()))
        .await
        .unwrap();
    assert_eq!(receive(&mut played).await, "C");

    // 客户端应关闭尚未返回的旧请求，不能让它覆盖 C，也不立即重发。
    let mut tail = Vec::new();
    time::timeout(Duration::from_secs(2), poll.read_to_end(&mut tail))
        .await
        .unwrap()
        .unwrap();
    advance(Duration::from_secs(2)).await;
    assert!(
        time::timeout(Duration::from_millis(100), room.http.recv())
            .await
            .is_err()
    );
    assert_eq!(manager.current_hash().await, "C");
    assert!(manager.get_sync_error().await.is_none());
    task.abort();
}

#[tokio::test]
async fn switching_back_while_the_first_summary_is_being_applied_restores_the_original_song() {
    let (manager, mut room) = room().await;
    let original = update("H0", serde_json::json!({"id":"A","url":"A"}), Value::Null);
    let next = update("H1", serde_json::json!({"id":"B","url":"B"}), Value::Null);
    let sync = async || {
        time::timeout(Duration::from_secs(2), manager.sync_wakeup.notified())
            .await
            .unwrap();
        manager
            .sync_playlist_from(|_| async {}, SyncTrigger::Wake)
            .await
            .unwrap();
    };
    manager.receive_update(&original).await;
    sync().await;

    // 已取出 H1，但还在等待进度锁，房间此时又切回 H0。
    let gate = manager.progress_gate.lock().await;
    manager.receive_update(&next).await;
    let switching = sync();
    tokio::pin!(switching);
    assert!(futures_util::poll!(switching.as_mut()).is_pending());
    manager.receive_update(&original).await;
    drop(gate);
    switching.await;
    sync().await;

    assert_eq!(manager.current_hash().await, "H0");
    assert_eq!(manager.get_song_id().await.as_deref(), Some("A"));
    assert!(room.http.try_recv().is_err());
}

#[tokio::test]
async fn manual_refresh_replaces_a_stalled_poll_without_applying_or_reporting_it() {
    let (manager, mut room) = room().await;
    let background = manager.clone();
    let poll = tokio::spawn(async move {
        background
            .sync_playlist_from(
                |_| async { panic!("已取消的轮询触发了起播") },
                SyncTrigger::Periodic,
            )
            .await
    });
    let mut stalled = receive(&mut room.http).await;
    let (result, ()) = tokio::join!(
        manager.refresh_playlist(|_| async { panic!("失败的刷新触发了起播") }),
        async {
            room.reply(503, "").await;
            let mut tail = Vec::new();
            time::timeout(Duration::from_secs(2), stalled.read_to_end(&mut tail))
                .await
                .unwrap()
                .unwrap();
        }
    );
    assert!(poll.await.unwrap().is_ok());
    assert!(result.unwrap_err().contains("503"));
    assert!(manager.get_sync_error().await.is_none());
    assert_eq!(manager.sync_error.lock().await.periodic_failures, 0);
}

#[tokio::test]
async fn manual_refresh_does_not_wait_for_background_retries() {
    let (manager, mut room) = room().await;
    let (task, mut played) = start(&manager);
    let _held_ws = receive(&mut room.ws).await;
    // 先等客户端读完 503 并关闭连接，确保刷新发生在重试间隔内。
    let mut failed = receive(&mut room.http).await;
    failed
        .write_all(b"HTTP/1.1 503 Unavailable\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
        .await
        .unwrap();
    let mut tail = Vec::new();
    time::timeout(Duration::from_secs(2), failed.read_to_end(&mut tail))
        .await
        .unwrap()
        .unwrap();
    let refresh = manager.refresh_playlist(|url| async move {
        assert_eq!(url, "B");
    });
    let (result, ()) = tokio::join!(
        time::timeout(PLAYLIST_RETRY_INTERVAL / 2, refresh),
        room.reply(
            200,
            r#"{"changed":true,"hash":"H1","list":{"singing":{"id":"B","url":"B"}}}"#
        )
    );
    result.expect("手动刷新超时").unwrap();
    assert_eq!(manager.current_hash().await, "H1");
    assert!(played.try_recv().is_err());
    assert!(manager.get_sync_error().await.is_none());
    advance(PLAYLIST_RETRY_INTERVAL).await;
    assert!(
        time::timeout(Duration::from_millis(100), room.http.recv())
            .await
            .is_err()
    );
    task.abort();
}

#[tokio::test]
async fn manual_failure_returns_after_one_request_and_leaves_background_errors_alone() {
    let (manager, mut room) = room().await;
    manager.sync_error.lock().await.message = Some("后台同步失败".into());
    let refresh = manager.refresh_playlist(|_| async {});
    let (result, ()) = tokio::join!(
        time::timeout(Duration::from_secs(2), refresh),
        room.reply(503, "")
    );
    assert!(result.unwrap().unwrap_err().contains("503"));
    assert!(room.http.try_recv().is_err());
    assert_eq!(
        manager.get_sync_error().await.as_deref(),
        Some("后台同步失败")
    );
}

#[tokio::test]
async fn completed_and_cancelled_refreshes_do_not_interrupt_a_later_sync() {
    let (manager, mut room) = room().await;
    let (result, ()) = tokio::join!(
        manager.refresh_playlist(|_| async {}),
        room.reply(200, r#"{"changed":false}"#)
    );
    result.unwrap();
    {
        let _lock = manager.last_handled_song.lock().await;
        let refresh = manager.refresh_playlist(|_| async {});
        tokio::pin!(refresh);
        assert!(futures_util::poll!(refresh.as_mut()).is_pending());
    }
    let (result, ()) = tokio::join!(
        manager.sync_playlist_from(|_| async {}, SyncTrigger::Periodic),
        room.reply(
            200,
            r#"{"changed":true,"hash":"H1","list":{"singing":null}}"#
        )
    );
    result.unwrap();
    assert_eq!(manager.current_hash().await, "H1");
}
