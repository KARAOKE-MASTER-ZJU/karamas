use crate::{
    error::{CommandError, CommandResult},
    models::DlnaDeviceInfo,
};
use karamas_core::cast::{
    bilibili::{self, BilibiliDevice, BilibiliSession},
    dlna::HostAddresses,
};
use tauri::ipc::Channel;

/// 搜索局域网 DLNA 设备，保留空列表和搜索失败的区别。
#[tauri::command]
pub async fn discover_dlna_devices<R: tauri::Runtime>(
    app: tauri::AppHandle<R>,
    on_device: Channel<DlnaDeviceInfo>,
) -> CommandResult<Vec<DlnaDeviceInfo>> {
    crate::platform::ensure_network_access(&app).await?;
    #[cfg(target_os = "android")]
    let _multicast = crate::platform::android::acquire_ssdp_multicast(&app).await;

    let hosts = &HostAddresses::load();
    Ok(
        karamas_core::discover_devices_with_updates_core(move |device| {
            let _ = on_device.send(DlnaDeviceInfo::new(device, hosts));
        })
        .await?
        .iter()
        .map(|device| DlnaDeviceInfo::new(device, hosts))
        .collect(),
    )
}

/// 通过设备描述文件地址获取 DLNA 设备。
#[tauri::command]
pub async fn discover_dlna_device<R: tauri::Runtime>(
    app: tauri::AppHandle<R>,
    url: String,
) -> CommandResult<DlnaDeviceInfo> {
    super::session::http_url(&url)?;
    crate::platform::ensure_network_access(&app).await?;
    let device = karamas_core::discover_device_from_url_core(url).await?;
    Ok(DlnaDeviceInfo::new(&device, &HostAddresses::load()))
}

/// 使用调用方提供的会话查询 B站在线投屏设备。
#[tauri::command]
pub async fn list_bilibili_devices(session: BilibiliSession) -> CommandResult<Vec<BilibiliDevice>> {
    bilibili::list_devices(&session)
        .await
        .map_err(|e| CommandError::new("BILIBILI_ERROR", e))
}
