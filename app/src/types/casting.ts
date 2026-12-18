import type { LogEntry } from "@/types";

// 嵌套会话沿用 Rust 的字段名，仅通过原生接口保存。
export interface BilibiliSession {
  access_token: string;
  mid: number;
  expires_at: number | null;
}
export interface DlnaDevice {
  name: string;
  location: string;
  // 描述地址是本机网卡地址（含回环），不是局域网里的另一台机器。
  onThisHost: boolean;
  // 本机乐播等投屏 App 的转发端，电视访问不到本机反向代理。
  leboBridge: boolean;
  // 本机地址所在网络的类型；不在本机或系统没给出类型时为 null。
  hostNetwork: HostNetworkKind | null;
  // 合并键：在本机且有 UDN 时是 UDN，否则为 null，不参与合并。
  hostGroup: string | null;
  // 组内推荐顺序，小的优先。
  hostRank: number;
  // 搜索时从本机哪种网络收到它的回应；手动输入、公告发现或系统没给类型时为 null。
  viaNetwork: HostNetworkKind | null;
}
export type HostNetworkKind =
  "wifi" | "ethernet" | "hotspot" | "cellular" | "vpn";
export interface BilibiliDevice {
  name: string;
  brand: string;
  model: string;
  buvid: string;
}
export type CastDevice =
  | (DlnaDevice & { kind: "dlna" })
  | (BilibiliDevice & { kind: "bilibili" })
  | { kind: "local"; name: string };
// Android 双网分流状态；active 表示移动数据已接通。
export interface CellularInternet {
  enabled: boolean;
  active: boolean;
}
export const mediaFormats = ["mp4", "dash", "ts", "hls"] as const;
export type MediaFormat = (typeof mediaFormats)[number];
export interface PlaybackQuality {
  qn: number;
  format: MediaFormat | null;
}
export interface PlaybackState {
  songId: string | null;
  songUrl: string | null;
  title: string | null;
  addedBy: string | null;
  playlistSyncError: string | null;
  currentSecs: number | null;
  totalSecs: number | null;
  isPlaying: boolean;
  castStopped: boolean;
  volume: number | null;
  isLive: boolean;
  queuedCount: number;
  sungCount: number;
  qualityQn: number | null;
  qualityFormat: MediaFormat | null;
  danmaku: boolean | null;
  audioDelayMs: number | null;
  // 开着反代投出去后，设备迟迟没有从本机取媒体。
  mediaUnfetched: boolean;
  capabilities: {
    absoluteVolume: boolean;
    seek: boolean;
    hardwareProgress: boolean;
  };
}
export interface LogSnapshot {
  entries: LogEntry[];
  total: number;
  retained: number;
}

export type RecastResult = "played" | "noCurrentSong" | "superseded";
export interface BilibiliPart {
  pageIndex: number;
  page: number;
  cid: number;
  part: string;
  durationSecs: number;
}
export interface BilibiliQuality {
  qn: number;
  label: string;
}
export interface MediaQuality {
  qn: number;
  label: string;
  formats: MediaFormat[];
}
export interface CurrentBilibiliParts {
  songId: string;
  songUrl: string;
  bvid: string;
  currentPageIndex: number;
  parts: BilibiliPart[];
}
