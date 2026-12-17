<script setup lang="ts">
import { RotateCcw, Square, TriangleAlert } from "@lucide/vue";
import { computed, ref, toRef, watch } from "vue";
import { storeToRefs } from "pinia";
import LocalPlayer from "@/components/playback/LocalPlayer.vue";
import PlaybackSessionHeader from "@/components/playback/PlaybackSessionHeader.vue";
import NowPlaying from "@/components/playback/NowPlaying.vue";
import PlaybackProgress from "@/components/playback/PlaybackProgress.vue";
import PlaybackTransport from "@/components/playback/PlaybackTransport.vue";
import AudioDelayControl from "@/components/playback/AudioDelayControl.vue";
import VolumeControl from "@/components/playback/VolumeControl.vue";
import PlaybackOptions from "@/components/playback/PlaybackOptions.vue";
import PlaybackOutputControl from "@/components/playback/PlaybackOutputControl.vue";
import BilibiliPartsControl from "@/components/playback/BilibiliPartsControl.vue";
import LeboProxyWarningDialog from "@/components/playback/LeboProxyWarningDialog.vue";
import { useCastingStore } from "@/stores/casting";
import { usePlaybackOutputStore } from "@/stores/playbackOutput";
import { usePlaybackControls } from "@/composables/usePlaybackControls";
import { useVideoLayout } from "@/composables/useVideoLayout";
import {
  isPlaybackController,
  setPlaybackOutput,
  focusPlaybackOutput,
} from "@/services/playbackWindow";
import { openSongRoom } from "@/services/songRoom";

const props = defineProps<{
  active: boolean;
  viewport: HTMLElement | null;
  content: HTMLElement | null;
  videoOnly: boolean;
}>();
const casting = useCastingStore();
const playbackOutput = usePlaybackOutputStore();
const { playback, volume, activeDevice, recasting, refreshingPlaylist, room } =
  storeToRefs(casting);
const controls = usePlaybackControls();
const videoContainer = ref<HTMLElement | null>(null);
const playbackBusy = computed(
  () => casting.sessionBusy || playbackOutput.state.switching,
);
const showAudioDelay = computed(
  () =>
    activeDevice.value?.kind === "local" ||
    (activeDevice.value?.kind === "dlna" && casting.dlnaProxyEnabled),
);
const playbackStatus = computed(() => {
  if (!playback.value?.songId) return "";
  if (playback.value.castStopped) return "已停止";
  if (playback.value.isLive) return "直播中";
  return playback.value.isPlaying ? "播放中" : "暂停中";
});
const stopDisabled = computed(
  () =>
    !casting.connected ||
    !playback.value?.songId ||
    playback.value.castStopped ||
    casting.busy ||
    playbackBusy.value,
);
const leboWarningOpen = ref(false);
// 忽略、关闭反代或断开后提示不再成立，弹层随之关闭。
watch(
  () => casting.leboBridgeWarning,
  (warning) => {
    if (!warning) leboWarningOpen.value = false;
  },
);
function handlePlay() {
  if (playback.value?.castStopped) void controls.recast();
  else void controls.play();
}
function handlePlaybackOutputChange(outputId: string) {
  void controls.run(async () => {
    await setPlaybackOutput(outputId);
  });
}
useVideoLayout(
  videoContainer,
  toRef(props, "viewport"),
  toRef(props, "content"),
  toRef(props, "active"),
);
</script>

<template>
  <div class="playback-page" :class="{ 'video-only': videoOnly }">
    <PlaybackSessionHeader
      v-if="!videoOnly"
      :active-device="activeDevice"
      :selected-device="casting.selectedDevice"
      :connecting="casting.connecting"
      :connected="casting.connected"
      :room="room"
      :refresh-disabled="!room || !casting.connected || playbackBusy"
      :refreshing-playlist="refreshingPlaylist"
      @open-room="controls.run(() => openSongRoom($event))"
      @refresh-playlist="controls.refreshPlaylist()"
    />

    <section
      class="content-section player-section"
      aria-labelledby="playing-title"
    >
      <div v-if="!videoOnly" class="playing-header">
        <div class="playing-title">
          <h2 id="playing-title">正在播放</h2>
          <button
            v-if="casting.leboBridgeWarning"
            type="button"
            class="icon-button lebo-warning-button"
            aria-label="反向代理兼容提示"
            aria-haspopup="dialog"
            @click="leboWarningOpen = true"
          >
            <TriangleAlert :size="16" aria-hidden="true" />
          </button>
        </div>
        <PlaybackOutputControl
          v-if="activeDevice?.kind === 'local'"
          :selected="playbackOutput.state.target"
          :disabled="casting.busy || playbackBusy"
          @change="handlePlaybackOutputChange"
        />
        <div v-else class="playing-actions">
          <button
            type="button"
            class="button text-button header-action-text stop-action"
            :disabled="stopDisabled"
            @click="controls.stopCasting()"
          >
            <Square :size="13" aria-hidden="true" />
            <span>停止投屏</span>
          </button>
          <button
            type="button"
            class="button text-button header-action-text"
            :disabled="!casting.connected || playbackBusy || !playback?.songId"
            :aria-busy="recasting"
            @click="controls.recast()"
          >
            <RotateCcw
              :size="14"
              :class="{ spinning: recasting }"
              aria-hidden="true"
            />
            <span>重新投屏</span>
          </button>
        </div>
      </div>
      <div ref="videoContainer" class="video-container">
        <LocalPlayer
          v-if="!isPlaybackController"
          :active="active || videoOnly"
          :standalone="videoOnly"
        />
        <div v-else class="output-message">
          <span>{{
            playbackOutput.state.target.kind === "screen"
              ? "正在投屏到显示器"
              : "正在独立窗口中播放"
          }}</span>
          <button
            class="button secondary"
            @click="controls.run(focusPlaybackOutput)"
          >
            显示播放窗口
          </button>
        </div>
      </div>
      <template v-if="!videoOnly">
        <NowPlaying
          :local="activeDevice?.kind === 'local'"
          :title="playback?.title ?? null"
          :added-by="playback?.addedBy ?? null"
          :song-id="playback?.songId ?? null"
          :song-url="playback?.songUrl ?? null"
          :queued-count="playback?.queuedCount ?? null"
          :sung-count="playback?.sungCount ?? null"
          :disabled="!casting.connected || playbackBusy"
          :recasting="recasting"
          @recast="controls.recast"
        />
        <BilibiliPartsControl
          v-if="playback?.songId"
          :key="playback.songId"
          :song-id="playback.songId"
          :song-url="playback.songUrl"
          :disabled="playbackBusy"
        />
        <PlaybackProgress
          :key="playback?.songId ?? undefined"
          :current-secs="playback?.currentSecs ?? null"
          :total-secs="playback?.totalSecs ?? null"
          :live="playback?.isLive ?? false"
          :status="playbackStatus"
          :disabled="!playback?.capabilities.seek || playbackBusy"
          @seek="controls.seek"
        />
        <PlaybackTransport
          :disabled="!casting.connected || playbackBusy"
          :is-playing="playback?.isPlaying ?? false"
          :has-song="!!playback?.songId"
          :queued-count="playback?.queuedCount ?? 0"
          :sung-count="playback?.sungCount ?? 0"
          @previous="controls.previousSong"
          @next="controls.nextSong"
          @play="handlePlay"
          @pause="controls.pause"
        />
        <VolumeControl
          :volume="volume"
          :disabled="!casting.connected || playbackBusy"
          :absolute="!!playback?.capabilities.absoluteVolume"
          @change="controls.changeVolume"
          @set-volume="controls.setVolume"
        />
        <div
          v-if="activeDevice && (showAudioDelay || !playback?.isLive)"
          class="playback-settings"
        >
          <AudioDelayControl
            v-if="showAudioDelay"
            :key="playback?.songUrl ?? activeDevice.kind"
            :value="playback?.audioDelayMs ?? null"
            :disabled="casting.busy || playbackBusy"
            :pending="casting.applyingAudioDelay"
            @set-delay="controls.setAudioDelay"
          />
          <PlaybackOptions
            v-if="!playback?.isLive"
            :mode="activeDevice.kind"
            :song-id="playback?.songId ?? null"
            :song-url="playback?.songUrl ?? null"
            :quality-qn="playback?.qualityQn ?? null"
            :quality-format="playback?.qualityFormat ?? null"
            :media-qualities="casting.mediaQualities"
            :media-qualities-loading="casting.mediaQualitiesLoading"
            :media-qualities-error="casting.mediaQualitiesError"
            :danmaku="playback?.danmaku ?? null"
            :disabled="!casting.connected || playbackBusy"
            @quality="controls.setQuality"
            @refresh-media-qualities="casting.refreshMediaQualities"
            @danmaku="controls.setDanmaku"
          />
        </div>
      </template>
    </section>
    <LeboProxyWarningDialog
      v-if="leboWarningOpen"
      :busy="casting.changingDlnaProxy"
      @close="leboWarningOpen = false"
      @ignore="casting.ignoreLeboBridge()"
      @recast-directly="controls.recastDirectly()"
    />
  </div>
</template>

<style scoped>
.playback-settings {
  margin-top: 24px;
  border-top: 1px solid var(--line);
}
.playback-page.video-only .player-section {
  margin: 0;
  padding: 0;
}
.output-message {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 12px;
  padding: 20px;
  margin-bottom: 16px;
  background: var(--subtle);
  border-radius: 8px;
  color: var(--muted);
}
.video-container {
  display: flow-root;
}
.playback-page .player-section {
  padding: 0 0 16px;
  border-bottom: 0;
}
.playing-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 12px;
}
.playing-title {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  min-width: 0;
}
.playing-title > h2 {
  flex-shrink: 0;
  margin: 0;
}
.lebo-warning-button {
  position: relative;
  width: 28px;
  height: 28px;
  padding: 0;
  color: var(--warning);
}
.lebo-warning-button:hover:not(:disabled) {
  color: var(--warning);
}
@media (pointer: coarse) {
  .lebo-warning-button::after {
    content: "";
    position: absolute;
    inset: -6px;
  }
}
.playing-actions {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  flex-shrink: 0;
}
.header-action-text {
  font-size: 13px;
  gap: 5px;
  min-height: 32px;
  padding: 4px 8px;
}
.header-action-text.stop-action {
  color: var(--muted);
}
.header-action-text.stop-action:hover:not(:disabled) {
  color: var(--error);
  background: var(--hover);
}
.spinning {
  animation: spin 1s linear infinite;
}
@keyframes spin {
  to {
    transform: rotate(-360deg);
  }
}
@media (prefers-reduced-motion: reduce) {
  .spinning {
    animation: none;
  }
}
@media (max-width: 640px) {
  .playing-header {
    margin-bottom: 18px;
  }
}
</style>
