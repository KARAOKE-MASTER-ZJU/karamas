import { useCastingStore } from "@/stores/casting";
import { castingApi, errorMessage } from "@/services/casting";
import { useOperationNotice } from "@/composables/useOperationNotice";
import type { PlaybackQuality } from "@/types/casting";

export function usePlaybackControls() {
  const casting = useCastingStore();
  const { notify } = useOperationNotice();
  async function run(action: () => Promise<unknown>) {
    try {
      await action();
    } catch (error) {
      notify(errorMessage(error), "error");
    }
  }
  async function recast() {
    await run(async () => {
      const result = await casting.recast();
      if (result === "noCurrentSong")
        notify(
          casting.activeDevice?.kind === "local"
            ? "当前没有可重新播放的歌曲"
            : "当前没有可重新投屏的歌曲",
          "warning",
        );
    });
  }
  // 当前这首已按反代地址发出，关掉反代后要重新投屏才会改用直连。
  async function recastDirectly() {
    try {
      if ((await casting.setDlnaProxyEnabled(false)) === false)
        notify("反向代理设置已生效，但无法保存本机配置。", "warning");
    } catch (error) {
      notify(`设置反向代理失败：${errorMessage(error)}`, "error");
      return;
    }
    if (casting.dlnaProxyEnabled) return;
    if (casting.playback?.songId) await recast();
    else notify("已关闭反向代理");
  }
  return {
    run,
    recast,
    recastDirectly,
    stopCasting: () => run(casting.stopCasting),
    refreshPlaylist: () => run(casting.refreshPlaylist),
    previousSong: () => run(() => casting.control(castingApi.previousSong)),
    nextSong: () => run(() => casting.control(castingApi.nextSong)),
    play: () => run(casting.play),
    pause: () => run(casting.pause),
    togglePause: () => run(casting.togglePause),
    seek: (seconds: number) => run(() => casting.seek(seconds)),
    changeVolume: (increase: boolean) =>
      run(() => casting.changeVolume(increase)),
    setVolume: (volume: number) => run(() => casting.setVolume(volume)),
    setQuality: (selection: PlaybackQuality) =>
      run(() => casting.setQuality(selection)),
    setAudioDelay: (milliseconds: number) =>
      run(() => casting.setAudioDelay(milliseconds)),
    setDanmaku: (enabled: boolean) => run(() => casting.setDanmaku(enabled)),
  };
}
