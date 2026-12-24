import type { LocalReport } from "@/types/localPlayer";
import type { PlaybackDisplay } from "@/types/playbackOutput";
import { Channel, invoke, isTauri, listen } from "@/services/platform";
import type { ConnectionConfig, LogLevel, RoomEntryMode } from "@/types";
import type {
  DeviceInfo,
  ServiceInfo,
  TestResponse,
  PlaybackTest,
  FunctionCheck,
} from "@/types/diagnostics";
import type {
  BilibiliDevice,
  BilibiliSession,
  CellularInternet,
  DlnaDevice,
  LogSnapshot,
  PlaybackState,
  RecastResult,
  CurrentBilibiliParts,
  BilibiliQuality,
  MediaQuality,
  PlaybackQuality,
} from "@/types/casting";

// 所有原生调用集中在此，页面不直接拼接 IPC 命令和参数。
function call<T>(command: string, args?: Record<string, unknown>): Promise<T> {
  if (!isTauri())
    return Promise.reject(new Error("请在 Tauri 应用中使用此功能。"));
  return invoke<T>(command, args);
}
export function errorMessage(error: unknown): string {
  if (typeof error === "string") return error;
  if (
    error &&
    typeof error === "object" &&
    "message" in error &&
    typeof error.message === "string"
  )
    return error.message;
  return "操作失败，请查看运行日志。";
}
export const castingApi = {
  diagnosticDevice: (location: string) =>
    call<DeviceInfo>("diagnostic_device", { location }),
  diagnosticService: (location: string, serviceId: string) =>
    call<ServiceInfo>("diagnostic_service", { location, serviceId }),
  diagnosticQuery: (
    location: string,
    serviceId: string,
    action: string,
    args: Record<string, string>,
  ) =>
    call<TestResponse>("diagnostic_query", {
      location,
      serviceId,
      action,
      args,
    }),
  diagnosticPlayback: (location: string, test: PlaybackTest) =>
    call<TestResponse[]>("diagnostic_playback", { location, test }),
  diagnosticFunctions: async (
    location: string,
    songUrl: string,
    onCheck: (check: FunctionCheck) => void,
  ) => {
    const channel = new Channel<FunctionCheck>();
    channel.onmessage = onCheck;
    try {
      await call<void>("diagnostic_functions", {
        location,
        songUrl,
        onCheck: channel,
      });
    } finally {
      channel.dispose();
    }
  },
  diagnosticLatency: (url: string, lan: boolean) =>
    call<TestResponse>("diagnostic_latency", { url, lan }),
  listPlaybackDisplays: () => call<PlaybackDisplay[]>("list_playback_displays"),
  moveToBackground: () => call<void>("move_to_background"),
  setDlnaDirect: (enabled: boolean) =>
    call<void>("set_dlna_direct", { enabled }),
  setDlnaHlsDirect: (enabled: boolean) =>
    call<void>("set_dlna_hls_direct", { enabled }),
  setProxyDeviceOnly: (enabled: boolean) =>
    call<void>("set_proxy_device_only", { enabled }),
  cellularInternet: () =>
    call<CellularInternet | null>("get_cellular_internet"),
  setCellularInternet: (enabled: boolean) =>
    call<CellularInternet>("set_cellular_internet", { enabled }),
  setLogLevel: (level: LogLevel) => call<void>("set_log_level", { level }),
  writeLog: (message: string, level: LogLevel) =>
    call<void>("write_log", { message, level }),
  reportStartupStage: (stage: "script" | "output" | "mounted", at: number) =>
    call<void>("report_startup_stage", { stage, at }),
  getLogs: (level: LogLevel, query: string, limit?: number) =>
    call<LogSnapshot>("get_logs", { level, query, limit: limit ?? null }),
  clearLogs: () => call<void>("clear_logs"),
  canShareLogs: () => call<boolean>("can_share_logs"),
  exportLogs: (action: "save" | "share", position?: { x: number; y: number }) =>
    call<boolean>("export_logs", { action, position: position ?? null }),
  enterRoom: (room: ConnectionConfig, mode: RoomEntryMode) =>
    call<void>("enter_room", { ...room, mode }),
  discoverDlnaDevices: async (onDevice: (device: DlnaDevice) => void) => {
    if (!isTauri()) throw new Error("请在 Tauri 应用中使用此功能。");
    const channel = new Channel<DlnaDevice>();
    channel.onmessage = onDevice;
    try {
      return await call<DlnaDevice[]>("discover_dlna_devices", {
        onDevice: channel,
      });
    } finally {
      // 完整列表返回后，忽略通道中可能迟到的消息。
      channel.dispose();
    }
  },
  discoverDlnaDevice: (url: string) =>
    call<DlnaDevice>("discover_dlna_device", { url }),
  listBilibiliDevices: (session: BilibiliSession) =>
    call<BilibiliDevice[]>("list_bilibili_devices", { session }),
  start: async (
    room: ConnectionConfig,
    client: { appId: string; name: string; enabled: boolean },
    target:
      | { kind: "local" }
      | { kind: "dlna"; location: string }
      | {
          kind: "bilibili";
          session: BilibiliSession;
          deviceBuvid: string;
          senderBuvid: string;
        },
    initialQuality: PlaybackQuality,
  ) => {
    await call<void>("start_casting", {
      ...room,
      appId: client.appId,
      remoteName: client.name,
      remoteControl: client.enabled,
      target,
      initialQuality,
    });
  },
  setRemoteControlEnabled: (enabled: boolean) =>
    call<void>("set_remote_control_enabled", { enabled }),
  defaultDeviceName: () => call<string>("default_device_name"),
  reportLocalPlayback: (report: LocalReport) =>
    call<boolean>("report_local_playback", { report }),
  disconnect: async () => {
    await call<void>("disconnect_casting");
  },
  castingResult: () => call<boolean>("casting_result"),
  poll: () => call<PlaybackState | null>("poll_playback"),
  refreshPlaylist: () => call<void>("refresh_playlist"),
  play: () => call<boolean>("play"),
  pause: () => call<boolean>("pause"),
  togglePause: () => call<boolean>("toggle_pause"),
  nextSong: () => call<void>("next_song"),
  previousSong: () => call<void>("previous_song"),
  recast: () => call<RecastResult>("recast_current_song"),
  stopCasting: () => call<void>("stop_casting"),
  setQuality: (selection: PlaybackQuality) =>
    call<PlaybackQuality>("set_quality", { ...selection }),
  getBilibiliQualities: (songUrl: string) =>
    call<BilibiliQuality[]>("get_bilibili_qualities", { songUrl }),
  getMediaQualities: (songUrl: string) =>
    call<MediaQuality[]>("get_media_qualities", { songUrl }),
  getBilibiliCover: (songUrl: string) =>
    call<string>("get_bilibili_cover", { songUrl }),
  setDanmaku: (enabled: boolean) => call<boolean>("set_danmaku", { enabled }),
  getBilibiliParts: () =>
    call<CurrentBilibiliParts>("get_current_bilibili_parts"),
  selectBilibiliPart: (songId: string, pageIndex: number) =>
    call<boolean>("select_current_bilibili_part", { songId, pageIndex }),
  seek: (seconds: number) => call<void>("seek", { seconds }),
  getVolume: () => call<number>("get_volume"),
  setAudioDelay: (milliseconds: number) =>
    call<number>("set_audio_delay", { milliseconds }),
  setVolume: (volume: number) => call<number>("set_volume", { volume }),
  changeVolume: (increase: boolean) =>
    call<void>("change_volume", { step: 5, increase }),
  loadSession: () => call<BilibiliSession | null>("load_bilibili_session"),
  saveSession: (session: BilibiliSession) =>
    call<void>("save_bilibili_session", { session }),
  clearSession: () => call<void>("clear_bilibili_session"),
  login: (senderBuvid: string, onQr: (url: string) => void) => {
    if (!isTauri())
      return Promise.reject(new Error("请在 Tauri 应用中使用此功能。"));
    const channel = new Channel<string>();
    channel.onmessage = onQr;
    return call<BilibiliSession>("login_bilibili", {
      onQr: channel,
      senderBuvid,
    }).finally(() => channel.dispose());
  },
  cancelLogin: () => call<void>("cancel_bilibili_login"),
  listenLogs: (callback: () => void) =>
    listen<void>("casting://logs-changed", callback),
};
export { isTauri };
