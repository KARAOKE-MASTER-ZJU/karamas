import { acceptHMRUpdate, defineStore } from "pinia";
import { computed, ref, shallowRef, onScopeDispose, watch } from "vue";
import {
  connectCastingView,
  publishLocalReport,
} from "@/services/castingConnection";
import { isPlaybackController } from "@/services/playbackWindow";
import { castingApi, errorMessage, isTauri } from "@/services/casting";
import { useMediaQualities } from "@/composables/useMediaQualities";
import { useBilibiliStore } from "@/stores/bilibili";
import { usePreferencesStore } from "@/stores/preferences";
import type { ConnectionConfig, RoomEntryMode } from "@/types";
import type {
  CastDevice,
  PlaybackQuality,
  PlaybackState,
} from "@/types/casting";
import type { LocalCommand, LocalReport } from "@/types/localPlayer";

export const useCastingStore = defineStore("casting", () => {
  const preferences = usePreferencesStore();
  const localCommand = shallowRef<LocalCommand | null>(null);
  const controllerPlayback = shallowRef<Pick<
    LocalCommand,
    "sessionId" | "commandId"
  > | null>(null);
  const playbackIdentity = computed(() =>
    isPlaybackController ? controllerPlayback.value : localCommand.value,
  );
  let localReport: LocalReport | null = null;
  let localReportReceivedAt = 0;

  function syncLocalState() {
    const command = playbackIdentity.value;
    if (
      activeDevice.value?.kind !== "local" ||
      !command ||
      !localReport ||
      Date.now() - localReportReceivedAt >= 5000 ||
      localReport.sessionId !== command.sessionId ||
      localReport.commandId !== command.commandId
    )
      return;
    if (playback.value) {
      playback.value.isLive = localReport.live;
      playback.value.capabilities.seek = !localReport.live;
      playback.value.isPlaying =
        !localReport.paused && !localReport.ended && !localReport.error;
      playback.value.currentSecs =
        localReport.totalSecs > 0 ? Math.floor(localReport.currentSecs) : null;
      playback.value.totalSecs =
        localReport.totalSecs > 0 ? Math.floor(localReport.totalSecs) : null;
    }
  }

  // 原生控件和页面控件共用播放器回传，更新界面时不再次发送控制命令。
  function applyLocalReport(report: LocalReport) {
    const command = playbackIdentity.value;
    if (
      !command ||
      report.sessionId !== command.sessionId ||
      report.commandId !== command.commandId
    )
      return;
    localReport = report;
    localReportReceivedAt = Date.now();
    syncLocalState();
    if (!isPlaybackController) void publishLocalReport(report);
  }
  const dlnaProxyEnabled = ref(preferences.preferences.dlnaProxyEnabled);
  const dlnaHlsDirectEnabled = ref(
    preferences.preferences.dlnaHlsDirectEnabled,
  );
  const changingDlnaProxy = ref(false);
  const remoteControlEnabled = ref(
    preferences.preferences.remoteControlEnabled,
  );
  const changingRemoteControl = ref(false);
  const proxyDeviceOnly = ref(preferences.preferences.proxyDeviceOnly);
  const room = ref<ConnectionConfig | null>(null);
  const selectedDevice = ref<CastDevice | null>(null);
  const activeDevice = ref<CastDevice | null>(null);
  const playback = ref<PlaybackState | null>(null);
  // 乐播转发端只转发控制命令，电视取不到本机反代地址；忽略后本次运行内不再提示。
  const leboBridgeIgnored = ref(false);
  const leboBridgeWarning = computed(
    () =>
      activeDevice.value?.kind === "dlna" &&
      activeDevice.value.leboBridge &&
      dlnaProxyEnabled.value &&
      !leboBridgeIgnored.value,
  );
  function ignoreLeboBridge() {
    leboBridgeIgnored.value = true;
  }
  const {
    qualities: mediaQualities,
    loading: mediaQualitiesLoading,
    error: mediaQualitiesError,
    refresh: refreshMediaQualities,
  } = useMediaQualities(
    computed(() => {
      const kind = activeDevice.value?.kind;
      return (kind === "local" || kind === "dlna") && !playback.value?.isLive
        ? (playback.value?.songUrl ?? null)
        : null;
    }),
    () =>
      activeDevice.value?.kind === "dlna"
        ? [dlnaProxyEnabled.value, dlnaHlsDirectEnabled.value].join("/")
        : "",
  );
  const volume = computed(() => playback.value?.volume ?? null);
  const connecting = ref(false);
  const enteringRoom = ref(false);
  // 控制界面是否正在连接、断开或进入房间。
  const controllerBusy = ref(false);
  const controlling = ref(false);
  const recasting = ref(false);
  const refreshingPlaylist = ref(false);
  const applyingAudioDelay = ref(false);
  const connected = computed(
    () => activeDevice.value !== null || playback.value !== null,
  );
  const sessionBusy = computed(
    () =>
      connecting.value ||
      enteringRoom.value ||
      changingDlnaProxy.value ||
      changingRemoteControl.value,
  );
  const busy = computed(() => sessionBusy.value || controlling.value);
  // 切换网页遥控要等点歌台确认，等待期间仍可断开和退出房间。
  const disconnectDisabled = computed(
    () =>
      connecting.value ||
      enteringRoom.value ||
      changingDlnaProxy.value ||
      controlling.value,
  );
  const auth = useBilibiliStore();
  // 会话变化后丢弃尚未返回的旧状态，避免重连时界面回退。
  let revision = 0;
  let polling = false;
  let proxyInitialization: Promise<void> | undefined;

  // 启动恢复和首次连接共用同一个任务，确保加载媒体前已应用配置。
  function initializeDlnaProxy(): Promise<void> {
    if (!isTauri()) return Promise.resolve();
    proxyInitialization ??= Promise.all([
      castingApi.setDlnaDirect(!dlnaProxyEnabled.value),
      castingApi.setDlnaHlsDirect(dlnaHlsDirectEnabled.value),
      castingApi.setProxyDeviceOnly(proxyDeviceOnly.value),
    ])
      .then(() => undefined)
      .catch((error: unknown) => {
        proxyInitialization = undefined;
        throw error;
      });
    return proxyInitialization;
  }

  async function setDlnaProxyEnabled(enabled: boolean) {
    // 这些设置只改进程级代理配置，与投屏会话无关，只挡同一组设置的重复保存。
    if (changingDlnaProxy.value) return;
    changingDlnaProxy.value = true;
    ++revision;
    try {
      await initializeDlnaProxy();
      if (isTauri()) await castingApi.setDlnaDirect(!enabled);
      dlnaProxyEnabled.value = enabled;
      return preferences.saveDlnaProxyEnabled(enabled);
    } finally {
      changingDlnaProxy.value = false;
    }
  }

  async function setDlnaHlsDirectEnabled(enabled: boolean) {
    if (changingDlnaProxy.value) return;
    changingDlnaProxy.value = true;
    ++revision;
    try {
      await initializeDlnaProxy();
      if (isTauri()) await castingApi.setDlnaHlsDirect(enabled);
      dlnaHlsDirectEnabled.value = enabled;
      return preferences.saveDlnaHlsDirectEnabled(enabled);
    } finally {
      changingDlnaProxy.value = false;
    }
  }

  async function setProxyDeviceOnly(enabled: boolean) {
    if (changingDlnaProxy.value) return;
    changingDlnaProxy.value = true;
    try {
      await initializeDlnaProxy();
      if (isTauri()) await castingApi.setProxyDeviceOnly(enabled);
      proxyDeviceOnly.value = enabled;
      return preferences.saveProxyDeviceOnly(enabled);
    } finally {
      changingDlnaProxy.value = false;
    }
  }

  async function setRemoteControlEnabled(enabled: boolean) {
    if (sessionBusy.value) return;
    changingRemoteControl.value = true;
    try {
      if (isTauri()) await castingApi.setRemoteControlEnabled(enabled);
      remoteControlEnabled.value = enabled;
      return preferences.saveRemoteControlEnabled(enabled);
    } catch (error) {
      // 关闭失败只表示服务端尚未确认，本地已停止接收命令。
      if (!enabled) {
        remoteControlEnabled.value = false;
        preferences.saveRemoteControlEnabled(false);
      }
      throw error;
    } finally {
      changingRemoteControl.value = false;
    }
  }

  function requireSession(device: CastDevice) {
    const session = auth.session;
    if (
      device.kind === "bilibili" &&
      (!session ||
        (session.expires_at !== null &&
          session.expires_at <= Date.now() / 1000))
    )
      throw new Error("请先登录哔哩哔哩。");
    return session;
  }

  // 房间和设备分别确认，两项齐全后才启动投屏会话。
  async function startIfReady() {
    const config = room.value;
    const device = selectedDevice.value;
    if (!config || !device) return;
    connecting.value = true;
    localCommand.value = null;
    localReport = null;
    ++revision;
    playback.value = null;
    activeDevice.value = null;
    try {
      const session = requireSession(device);
      if (device.kind === "dlna") await initializeDlnaProxy();
      await castingApi.start(
        config,
        {
          appId: preferences.ensureAppId(),
          name: preferences.preferences.deviceName,
          enabled: remoteControlEnabled.value,
        },
        device.kind === "dlna"
          ? { kind: "dlna", location: device.location }
          : device.kind === "local"
            ? { kind: "local" }
            : {
                kind: "bilibili",
                deviceBuvid: device.buvid,
                senderBuvid: preferences.ensureBilibiliBuvid(),
                session: session!,
              },
        {
          ...preferences.preferences[
            device.kind === "bilibili" ? "bilibiliQuality" : "mediaQuality"
          ],
        },
      );
      activeDevice.value = device;
      syncLocalState();
    } catch (error) {
      await abortStart(error);
    } finally {
      connecting.value = false;
    }
  }
  async function abortStart(error: unknown): Promise<never> {
    localCommand.value = null;
    localReport = null;
    // 输入校验等前置失败也需要停止旧会话，避免仍播放旧房间。
    try {
      await castingApi.disconnect();
    } catch (cleanupError) {
      throw Object.assign(
        new Error(
          `启动投屏失败：${errorMessage(error)}；清理会话失败：${errorMessage(cleanupError)}`,
        ),
        { cause: cleanupError },
      );
    }
    throw Object.assign(new Error(`启动投屏失败：${errorMessage(error)}`), {
      cause: error,
    });
  }
  // 控制界面关闭后收不到它发起的连接或断开的结果，由播放文档接着等。
  async function takeOverConnection() {
    controllerBusy.value = false;
    // 房间确认后才会启动会话，中途关闭时原来的会话没有变化。
    enteringRoom.value = false;
    if (!connecting.value) return;
    ++revision;
    playback.value = null;
    activeDevice.value = null;
    try {
      // 启动失败会抛出错误，没有会话说明已经断开。
      if (await castingApi.castingResult())
        activeDevice.value = selectedDevice.value;
      else selectedDevice.value = null;
      syncLocalState();
    } catch (error) {
      await abortStart(error);
    } finally {
      connecting.value = false;
    }
  }
  async function connect(device: CastDevice) {
    if (busy.value) return;
    await connectionReady;
    requireSession(device);
    selectedDevice.value = device;
    await startIfReady();
  }
  async function enterRoom(config: ConnectionConfig, mode: RoomEntryMode) {
    if (busy.value) return;
    enteringRoom.value = true;
    try {
      await castingApi.enterRoom(config, mode);
      room.value = { ...config };
    } finally {
      enteringRoom.value = false;
    }
    await startIfReady();
  }
  async function disconnect() {
    if (disconnectDisabled.value) return;
    connecting.value = true;
    ++revision;
    try {
      if (connected.value) await castingApi.disconnect();
      localCommand.value = null;
      localReport = null;
      playback.value = null;
      activeDevice.value = null;
      selectedDevice.value = null;
    } finally {
      connecting.value = false;
    }
  }
  // 退出房间要同时结束投屏会话，否则后台仍在同步歌单和自动切歌。
  async function leaveRoom() {
    if (disconnectDisabled.value) return;
    await disconnect();
    room.value = null;
  }
  async function poll() {
    if (
      polling ||
      connecting.value ||
      controlling.value ||
      changingDlnaProxy.value
    )
      return;
    polling = true;
    const currentRevision = revision;
    try {
      const value = await castingApi.poll();
      if (currentRevision !== revision) return;
      playback.value = value;
      syncLocalState();
      if (!value) activeDevice.value = null;
    } finally {
      polling = false;
    }
  }
  async function control<T>(action: () => Promise<T>): Promise<T | undefined> {
    if (!connected.value || busy.value) return;
    controlling.value = true;
    // 先前开始的轮询不能覆盖刚完成的控制结果。
    ++revision;
    try {
      return await action();
    } finally {
      controlling.value = false;
    }
  }
  async function play() {
    await control(async () => {
      const playing = await castingApi.play();
      if (playback.value && activeDevice.value?.kind !== "local")
        playback.value.isPlaying = playing;
    });
  }
  async function pause() {
    await control(async () => {
      const playing = await castingApi.pause();
      if (playback.value && activeDevice.value?.kind !== "local")
        playback.value.isPlaying = playing;
    });
  }
  async function togglePause() {
    await control(async () => {
      const playing = await castingApi.togglePause();
      if (playback.value && activeDevice.value?.kind !== "local")
        playback.value.isPlaying = playing;
    });
  }
  async function stopCasting() {
    await control(async () => {
      await castingApi.stopCasting();
      if (playback.value && activeDevice.value?.kind !== "local") {
        playback.value.castStopped = true;
        playback.value.isPlaying = false;
        playback.value.currentSecs = null;
      }
    });
  }
  async function changeVolume(increase: boolean) {
    if (!connected.value || sessionBusy.value) return;
    ++revision;
    await castingApi.changeVolume(increase);
    await poll();
  }
  async function setVolume(value: number) {
    if (!connected.value || sessionBusy.value) return;
    if (!playback.value?.capabilities.absoluteVolume) return;
    const currentRevision = ++revision;
    const target = await castingApi.setVolume(
      Math.max(0, Math.min(100, value)),
    );
    if (currentRevision === revision && playback.value)
      playback.value.volume = target;
  }

  // 允许再次点击接管卡住的起播。先前的调用不能结束新一轮的加载状态。
  let recastSequence = 0;
  async function recast() {
    if (!connected.value || sessionBusy.value) return;
    const sequence = ++recastSequence;
    const currentRevision = ++revision;
    const device = activeDevice.value;
    recasting.value = true;
    try {
      const result = await castingApi.recast();
      if (sequence !== recastSequence || activeDevice.value !== device) return;
      if (
        result === "played" &&
        currentRevision === revision &&
        playback.value &&
        device?.kind !== "local"
      ) {
        playback.value.isPlaying = true;
        playback.value.castStopped = false;
      }
      return result;
    } catch (error) {
      if (sequence === recastSequence && activeDevice.value === device)
        throw error;
    } finally {
      if (sequence === recastSequence) recasting.value = false;
    }
  }
  async function refreshPlaylist() {
    if (!connected.value || sessionBusy.value || refreshingPlaylist.value)
      return;
    refreshingPlaylist.value = true;
    try {
      await castingApi.refreshPlaylist();
      if (connected.value && !sessionBusy.value) {
        ++revision;
        await poll().catch(() => undefined);
      }
    } finally {
      refreshingPlaylist.value = false;
    }
  }
  async function seek(seconds: number) {
    await control(async () => {
      const current = playback.value;
      const previous = current?.currentSecs ?? null;
      // 提交后立即接替拖动预览，避免等待设备响应时跳回旧位置。
      if (current) current.currentSecs = seconds;
      try {
        await castingApi.seek(seconds);
      } catch (error) {
        if (current && playback.value === current)
          current.currentSecs = previous;
        throw error;
      }
    });
  }
  async function setQuality(selection: PlaybackQuality) {
    await control(async () => {
      const quality = await castingApi.setQuality(selection);
      const saved = preferences.savePlaybackQuality(selection);
      if (playback.value) {
        playback.value.qualityQn = quality.qn;
        playback.value.qualityFormat = quality.format;
      }
      if (!saved)
        throw new Error("清晰度已切换，但偏好保存失败，请检查本地存储。");
    });
  }
  async function setAudioDelay(milliseconds: number) {
    await control(async () => {
      applyingAudioDelay.value = true;
      try {
        const value = await castingApi.setAudioDelay(milliseconds);
        if (playback.value) playback.value.audioDelayMs = value;
      } finally {
        applyingAudioDelay.value = false;
      }
    });
  }
  async function setDanmaku(enabled: boolean) {
    await control(async () => {
      const danmaku = await castingApi.setDanmaku(enabled);
      if (playback.value) playback.value.danmaku = danmaku;
    });
  }
  let connection: Awaited<ReturnType<typeof connectCastingView>> | undefined;
  let applyingConnection = false;
  let disposed = false;
  const connectionReady = isTauri()
    ? connectCastingView({
        read: () => ({
          room: room.value,
          selectedDevice: selectedDevice.value,
          activeDevice: activeDevice.value,
          connecting: connecting.value,
          enteringRoom: enteringRoom.value,
          localPlayback: playbackIdentity.value
            ? {
                sessionId: playbackIdentity.value.sessionId,
                commandId: playbackIdentity.value.commandId,
              }
            : null,
        }),
        apply: (view) => {
          applyingConnection = true;
          room.value = view.room;
          selectedDevice.value = view.selectedDevice;
          activeDevice.value = view.activeDevice;
          connecting.value = view.connecting;
          enteringRoom.value = view.enteringRoom;
          controllerBusy.value = view.connecting || view.enteringRoom;
          if (isPlaybackController)
            controllerPlayback.value = view.localPlayback;
          applyingConnection = false;
        },
        localCommand: (command) => {
          ++revision;
          localCommand.value = command;
        },
        localReport: applyLocalReport,
      }).then((value) => {
        if (disposed) value.dispose();
        else connection = value;
      })
    : Promise.resolve();
  watch(
    [
      room,
      selectedDevice,
      activeDevice,
      connecting,
      enteringRoom,
      localCommand,
    ],
    () => {
      if (!applyingConnection) void connection?.publish();
    },
    { deep: true, flush: "sync" },
  );
  watch(
    () => preferences.preferences.dlnaProxyEnabled,
    (value) => {
      dlnaProxyEnabled.value = value;
    },
  );
  watch(
    () => preferences.preferences.dlnaHlsDirectEnabled,
    (value) => {
      dlnaHlsDirectEnabled.value = value;
    },
  );
  watch(
    () => preferences.preferences.proxyDeviceOnly,
    (value) => {
      proxyDeviceOnly.value = value;
    },
  );
  watch(
    () => preferences.preferences.remoteControlEnabled,
    (value) => {
      remoteControlEnabled.value = value;
    },
  );
  onScopeDispose(() => {
    disposed = true;
    connection?.dispose();
  });
  return {
    connectionReady,
    applyLocalReport,
    localCommand,
    dlnaProxyEnabled,
    dlnaHlsDirectEnabled,
    proxyDeviceOnly,
    changingDlnaProxy,
    remoteControlEnabled,
    changingRemoteControl,
    setRemoteControlEnabled,
    initializeDlnaProxy,
    setDlnaProxyEnabled,
    setDlnaHlsDirectEnabled,
    setProxyDeviceOnly,
    room,
    selectedDevice,
    activeDevice,
    playback,
    leboBridgeWarning,
    ignoreLeboBridge,
    mediaQualities,
    mediaQualitiesLoading,
    mediaQualitiesError,
    refreshMediaQualities,
    volume,
    connecting,
    enteringRoom,
    controllerBusy,
    controlling,
    recasting,
    refreshingPlaylist,
    applyingAudioDelay,
    connected,
    sessionBusy,
    busy,
    disconnectDisabled,
    connect,
    takeOverConnection,
    enterRoom,
    leaveRoom,
    disconnect,
    poll,
    control,
    play,
    pause,
    togglePause,
    stopCasting,
    changeVolume,
    setVolume,
    recast,
    refreshPlaylist,
    seek,
    setQuality,
    setDanmaku,
    setAudioDelay,
  };
});
if (import.meta.hot)
  import.meta.hot.accept(acceptHMRUpdate(useCastingStore, import.meta.hot));
