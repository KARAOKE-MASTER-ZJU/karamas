use super::*;
use tokio::io::{AsyncReadExt, AsyncWriteExt};

async fn serve_description(body: String, status: u16) -> (String, tokio::task::JoinHandle<()>) {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!(
        "http://{}/description.xml?token=secret",
        listener.local_addr().unwrap()
    );
    let server = tokio::spawn(async move {
        let (mut stream, _) = listener.accept().await.unwrap();
        let mut request = [0; 4096];
        stream.read(&mut request).await.unwrap();
        let response = format!(
            "HTTP/1.1 {status} Test\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
            body.len()
        );
        stream.write_all(response.as_bytes()).await.unwrap();
    });
    (url, server)
}

async fn device(kind: &str) -> Device {
    let xml = format!(
        r#"<root><device>
<deviceType>urn:schemas-upnp-org:device:{kind}:1</deviceType>
<friendlyName>Test renderer</friendlyName><serviceList><service>
<serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
<serviceId>urn:upnp-org:serviceId:AVTransport</serviceId>
<SCPDURL>/service.xml</SCPDURL><controlURL>/control</controlURL>
<eventSubURL>/events</eventSubURL></service></serviceList></device></root>"#
    );
    let (url, server) = serve_description(xml, 200).await;
    let device = Device::from_url(url.parse().unwrap()).await.unwrap();
    server.await.unwrap();
    device
}

#[tokio::test]
async fn discovery_reports_duplicates_filters_and_errors_while_preserving_valid_devices() {
    let renderer = device("MediaRenderer").await;
    let server = device("MediaServer").await;
    let results = vec![
        Ok(renderer.clone()),
        Ok(renderer),
        Ok(server),
        Err(rupnp::Error::ParseError("fixture malformed description")),
    ];
    let results = results.into_iter().map(|result| (result, None));
    let devices =
        collect_discovery_results(futures::stream::iter(results), Instant::now(), |_| {}).await;
    assert_eq!(devices.len(), 1);
    assert_eq!(devices[0].friendly_name, "Test renderer");
}

// UDN 按可选属性读取：描述带 UDN 时能读到，不带时设备照常解析，只是不参与合并。
#[tokio::test]
async fn reads_udn_when_present_and_still_parses_without_it() {
    for (element, expected) in [
        ("<UDN>uuid:42e9cb30</UDN>", Some("uuid:42e9cb30")),
        ("", None),
    ] {
        let xml = format!(
            r#"<root><device>
<deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
<friendlyName>Test renderer</friendlyName>{element}
</device></root>"#
        );
        let (url, server) = serve_description(xml, 200).await;
        let device = DlnaController::new()
            .get_device_from_url(&url)
            .await
            .unwrap();
        server.await.unwrap();
        assert_eq!(device.udn(), expected);
        // 手动输入的设备没有经过搜索，不知道是从哪种网络发现的。
        assert_eq!(device.via, None);
    }
}

#[tokio::test]
async fn discovery_notifies_devices_before_location_stream_closes() {
    let xml = r#"<root><device>
<deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
<friendlyName>Streaming renderer</friendlyName>
</device></root>"#;
    let (url, server) = serve_description(xml.to_owned(), 200).await;
    let (sender, receiver) = tokio::sync::mpsc::unbounded_channel();
    sender.send((url.clone(), None)).unwrap();
    sender.send((url.clone(), None)).unwrap();
    let (updates, mut received) = tokio::sync::mpsc::unbounded_channel();
    let collection = collect_discovery_results(
        resolve_discovery_locations(tokio_stream::wrappers::UnboundedReceiverStream::new(
            receiver,
        )),
        Instant::now(),
        |device| {
            updates.send(device.location.clone()).unwrap();
        },
    );
    tokio::pin!(collection);
    tokio::select! {
        result = &mut collection => panic!("地址流关闭前提前结束：{result:?}"),
        update = received.recv() => assert_eq!(update.as_deref(), Some(url.as_str())),
        _ = tokio::time::sleep(Duration::from_secs(5)) => panic!("等待设备解析通知超时"),
    }
    server.await.unwrap();
    drop(sender);
    let devices = collection.await;
    assert_eq!(devices.len(), 1);
    assert!(received.try_recv().is_err());
}

#[tokio::test]
async fn direct_connection_times_out_when_device_does_not_reply() {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}/description.xml", listener.local_addr().unwrap());
    let server = tokio::spawn(async move {
        let (_stream, _) = listener.accept().await.unwrap();
        tokio::time::sleep(Duration::from_secs(10)).await;
    });
    let result = DlnaController::new().get_device_from_url(&url).await;
    server.abort();
    assert!(result.is_err());
}

#[test]
fn description_endpoint_keeps_host_port_path_but_removes_credentials() {
    assert_eq!(
        discovery_endpoint(
            "http://user:password@192.168.1.2:9958/description.xml?token=secret#fragment"
        ),
        "http://192.168.1.2:9958/description.xml"
    );
}
