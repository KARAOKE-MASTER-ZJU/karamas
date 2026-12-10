pub mod bilibili;
pub mod devices;
pub mod diagnostics;
pub mod logging;
pub mod playback;
pub mod playback_output;
pub mod room;
pub mod session;
pub mod updater;

/// 注册应用实际提供的 IPC 命令。
pub fn handler<R: tauri::Runtime>() -> impl Fn(tauri::ipc::Invoke<R>) -> bool + Send + Sync + 'static
{
    tauri::generate_handler![
        crate::platform::move_to_background,
        crate::platform::get_cellular_internet,
        crate::platform::set_cellular_internet,
        crate::platform::displays::list_playback_displays,
        playback_output::identify_playback_displays,
        playback_output::get_playback_output_capabilities,
        playback_output::get_playback_output,
        playback_output::send_android_controller_message,
        playback_output::android_playback_returned,
        playback_output::set_playback_output,
        playback_output::focus_playback_output,
        playback_output::playback_output_ready,
        playback_output::playback_controller_ready,
        updater::update_supported,
        updater::check_update,
        updater::download_update,
        updater::cancel_update_download,
        updater::install_update,
        logging::set_log_level,
        logging::write_log,
        logging::get_logs,
        logging::clear_logs,
        logging::export_logs,
        logging::can_share_logs,
        room::enter_room,
        devices::discover_dlna_devices,
        devices::discover_dlna_device,
        devices::list_bilibili_devices,
        diagnostics::diagnostic_device,
        diagnostics::diagnostic_service,
        diagnostics::diagnostic_query,
        diagnostics::diagnostic_playback,
        diagnostics::diagnostic_functions,
        diagnostics::diagnostic_latency,
        session::start_casting,
        session::default_device_name,
        session::set_remote_control_enabled,
        session::disconnect_casting,
        session::get_dlna_direct,
        session::set_dlna_direct,
        session::set_dlna_hls_direct,
        session::set_proxy_device_only,
        playback::poll_playback,
        playback::refresh_playlist,
        playback::report_local_playback,
        playback::play,
        playback::pause,
        playback::toggle_pause,
        playback::next_song,
        playback::previous_song,
        playback::recast_current_song,
        playback::seek,
        playback::get_volume,
        playback::set_volume,
        playback::set_audio_delay,
        playback::change_volume,
        playback::set_danmaku,
        playback::set_quality,
        playback::get_bilibili_qualities,
        playback::get_bilibili_media_qualities,
        playback::get_bilibili_cover,
        playback::get_current_bilibili_parts,
        playback::select_current_bilibili_part,
        bilibili::login_bilibili,
        bilibili::cancel_bilibili_login,
        bilibili::load_bilibili_session,
        bilibili::save_bilibili_session,
        bilibili::clear_bilibili_session,
    ]
}
