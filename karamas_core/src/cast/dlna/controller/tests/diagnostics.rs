use super::super::{AV_TRANSPORT, DlnaController, xml_escape};
use super::*;
use rupnp::Device;
use tokio::io::{AsyncReadExt, AsyncWriteExt};

#[tokio::test]
async fn transport_uri_distinguishes_direct_and_proxy_urls() {
    let original = "https://cdn.example/video.mp4?token=a%2Bb&expires=42";
    for direct in [true, false] {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}/", listener.local_addr().unwrap());
        let server = tokio::spawn(async move {
            let mut soap = String::new();
            for _ in 0..2 {
                let (mut stream, _) = listener.accept().await.unwrap();
                let mut request = Vec::new();
                loop {
                    let mut chunk = [0; 4096];
                    let n = stream.read(&mut chunk).await.unwrap();
                    assert!(n > 0);
                    request.extend_from_slice(&chunk[..n]);
                    if let Some(end) = request.windows(4).position(|w| w == b"\r\n\r\n") {
                        let headers = String::from_utf8_lossy(&request[..end]);
                        let length = headers
                            .lines()
                            .find_map(|line| {
                                line.to_ascii_lowercase()
                                    .strip_prefix("content-length:")
                                    .and_then(|s| s.trim().parse::<usize>().ok())
                            })
                            .unwrap_or(0);
                        if request.len() >= end + 4 + length {
                            break;
                        }
                    }
                }
                let request = String::from_utf8(request).unwrap();
                let body = if request.starts_with("GET ") {
                    r#"<root><device><deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType><friendlyName>Test renderer</friendlyName><serviceList><service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><serviceId>urn:upnp-org:serviceId:AVTransport</serviceId><SCPDURL>/service.xml</SCPDURL><controlURL>/control</controlURL><eventSubURL>/events</eventSubURL></service></serviceList></device></root>"#
                } else {
                    soap = request;
                    r#"<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:SetAVTransportURIResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/></s:Body></s:Envelope>"#
                };
                stream
                    .write_all(http_response(200, body).as_bytes())
                    .await
                    .unwrap();
            }
            soap
        });
        let controller = DlnaController::new();
        let device = controller.get_device_from_url(&base).await.unwrap();
        if direct {
            controller
                .set_avtransport_url(&device, original, "")
                .await
                .unwrap();
        } else {
            controller
                .set_avtransport_uri(&device, original, "", "127.0.0.1".parse().unwrap(), 8080)
                .await
                .unwrap();
        }
        let soap = tokio::time::timeout(Duration::from_secs(5), server)
            .await
            .unwrap()
            .unwrap();
        let expected = if direct {
            original.to_owned()
        } else {
            format!("http://127.0.0.1:8080/{original}")
        };
        assert!(
            soap.contains(&format!(
                "<CurrentURI>{}</CurrentURI>",
                xml_escape(&expected)
            )),
            "{soap}"
        );
    }
}

const FAULT: &str = r#"<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
<s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring>
<detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0">
<errorCode>718</errorCode><errorDescription>Not valid InstanceID</errorDescription>
</UPnPError></detail></s:Fault></s:Body></s:Envelope>"#;

async fn serve_once(response: String) -> (String, tokio::task::JoinHandle<()>) {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}/control", listener.local_addr().unwrap());
    let server = tokio::spawn(async move {
        let (mut stream, _) = listener.accept().await.unwrap();
        let mut request = [0; 4096];
        stream.read(&mut request).await.unwrap();
        stream.write_all(response.as_bytes()).await.unwrap();
    });
    (url, server)
}

fn http_response(status: u16, body: &str) -> String {
    format!(
        "HTTP/1.1 {status} Test\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
        body.len()
    )
}

#[tokio::test]
async fn soap_http_errors_preserve_fault_details_and_endpoint() {
    for (body, expected) in [
        (FAULT.to_owned(), "SOAP错误=718 Not valid InstanceID"),
        (
            FAULT.replace("Not valid InstanceID", "Invalid &amp; unsupported"),
            "SOAP错误=718 Invalid & unsupported",
        ),
        (String::new(), "响应体为空"),
    ] {
        let (url, server) = serve_once(http_response(500, &body)).await;
        let error = send_soap_shared(
            &url,
            "GetPositionInfo",
            "<InstanceID>999</InstanceID>",
            Duration::from_secs(1),
            true,
        )
        .await
        .unwrap_err()
        .to_string();
        server.await.unwrap();
        assert!(
            error.contains("GetPositionInfo失败：步骤=设备响应"),
            "{error}"
        );
        assert!(error.contains(&url), "{error}");
        assert!(error.contains("HTTP=500"), "{error}");
        assert!(error.contains(expected), "{error}");
    }
}

#[tokio::test]
async fn soap_errors_distinguish_sending_from_reading_response() {
    for (response, stage) in [
        (String::new(), "发送SOAP请求"),
        (
            "HTTP/1.1 200 OK\r\nContent-Length: 100\r\nConnection: close\r\n\r\n<".to_owned(),
            "读取SOAP响应",
        ),
    ] {
        let (url, server) = serve_once(response).await;
        let error = send_soap_shared(&url, "Play", "", Duration::from_secs(1), true)
            .await
            .unwrap_err()
            .to_string();
        server.await.unwrap();
        assert!(error.contains("Play失败"), "{error}");
        assert!(error.contains(&format!("步骤={stage}")), "{error}");
        assert!(error.contains(&url), "{error}");
        assert_eq!(
            error.contains("HTTP=200"),
            stage == "读取SOAP响应",
            "{error}"
        );
    }
}

const DESCRIPTOR: &str = r#"<root><device>
<deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
<friendlyName>Diagnostics renderer</friendlyName><serviceList><service>
<serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
<serviceId>urn:upnp-org:serviceId:AVTransport</serviceId>
<SCPDURL>/service.xml</SCPDURL><controlURL>/actual/control</controlURL>
<eventSubURL>/events</eventSubURL></service></serviceList></device></root>"#;

#[tokio::test]
async fn fallback_preserves_primary_fault_in_final_error() {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let base_url = format!("http://{}/", listener.local_addr().unwrap());
    let server = tokio::spawn(async move {
        loop {
            let (mut stream, _) = listener.accept().await.unwrap();
            let mut bytes = [0; 8192];
            let size = stream.read(&mut bytes).await.unwrap();
            let line = String::from_utf8_lossy(&bytes[..size])
                .lines()
                .next()
                .unwrap()
                .to_owned();
            let response = if line.starts_with("GET ") {
                http_response(200, DESCRIPTOR)
            } else if line.starts_with("POST /actual/control ") {
                http_response(500, FAULT)
            } else {
                http_response(500, "")
            };
            stream.write_all(response.as_bytes()).await.unwrap();
        }
    });
    let uri: Uri = base_url.parse().unwrap();
    let device = Device::from_url(uri.clone()).await.unwrap();
    let service = device
        .services()
        .iter()
        .find(|s| *s.service_type() == AV_TRANSPORT)
        .unwrap();
    let error = avtransport_action_compat(
        service,
        &uri,
        "GetPositionInfo",
        "<InstanceID>999</InstanceID>",
        true,
    )
    .await
    .unwrap_err()
    .to_string();
    server.abort();
    assert!(error.contains("所有控制端点均失败"), "{error}");
    assert!(
        error.contains(&format!("端点={}actual/control", base_url)),
        "{error}"
    );
    assert!(
        error.contains("HTTP=500，SOAP错误=718 Not valid InstanceID"),
        "{error}"
    );
    assert!(!error.contains("响应体为空"), "{error}");
}

enum PrimaryReply {
    Disconnect,
    StalledBody,
    Http(String),
}

// 设备描述与控制请求共用同一监听地址，记录实际收到的控制路径。
async fn try_play(
    primary: PrimaryReply,
) -> (Result<HashMap<String, String>, rupnp::Error>, Vec<String>) {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let uri: Uri = format!("http://{}/", listener.local_addr().unwrap())
        .parse()
        .unwrap();
    let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
    let server = tokio::spawn(async move {
        let mut stalled = Vec::new();
        loop {
            let (mut stream, _) = listener.accept().await.unwrap();
            let mut bytes = [0; 8192];
            let size = stream.read(&mut bytes).await.unwrap();
            let request = String::from_utf8_lossy(&bytes[..size]);
            if request.starts_with("GET ") {
                stream
                    .write_all(http_response(200, DESCRIPTOR).as_bytes())
                    .await
                    .unwrap();
                continue;
            }
            let path = request.split_whitespace().nth(1).unwrap();
            tx.send(path.to_owned()).unwrap();
            if path == "/actual/control" {
                match &primary {
                    PrimaryReply::Disconnect => continue,
                    PrimaryReply::StalledBody => {
                        stream
                            .write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 20\r\n\r\n")
                            .await
                            .unwrap();
                        stalled.push(stream);
                    }
                    PrimaryReply::Http(response) => {
                        stream.write_all(response.as_bytes()).await.unwrap()
                    }
                }
            } else {
                let ok = r#"<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:PlayResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/></s:Body></s:Envelope>"#;
                stream
                    .write_all(http_response(200, ok).as_bytes())
                    .await
                    .unwrap();
            }
        }
    });
    let device = Device::from_url(uri.clone()).await.unwrap();
    let service = device
        .services()
        .iter()
        .find(|s| *s.service_type() == AV_TRANSPORT)
        .unwrap();
    let result = avtransport_action_compat(service, &uri, "Play", "", false).await;
    server.abort();
    let mut paths = Vec::new();
    while let Ok(path) = rx.try_recv() {
        paths.push(path);
    }
    (result, paths)
}

#[tokio::test]
async fn transport_failure_stops_trying_other_paths() {
    for response in [PrimaryReply::Disconnect, PrimaryReply::StalledBody] {
        let (result, paths) = try_play(response).await;
        assert!(result.is_err());
        assert_eq!(paths, ["/actual/control"]);
    }
}

#[tokio::test]
async fn wrong_endpoint_or_invalid_soap_still_uses_a_working_alternative() {
    for response in [http_response(404, ""), http_response(200, "not XML")] {
        let (result, paths) = try_play(PrimaryReply::Http(response)).await;
        result.unwrap();
        assert_eq!(paths.first().unwrap(), "/actual/control");
        assert!(paths.iter().any(|path| path != "/actual/control"));
    }
}
