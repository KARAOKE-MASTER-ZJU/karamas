<script setup lang="ts">
import { computed, toRef, useId } from "vue";
import { ChevronDown, RefreshCw } from "@lucide/vue";
import SettingSwitch from "@/components/base/SettingSwitch.vue";
import type { CastMode } from "@/types";
import { useBilibiliQualities } from "@/composables/useBilibiliQualities";
import {
  mediaFormats,
  type MediaQuality,
  type MediaFormat,
  type PlaybackQuality,
} from "@/types/casting";
const props = defineProps<{
  mode: CastMode;
  songId: string | null;
  songUrl: string | null;
  qualityQn: number | null;
  qualityFormat: MediaFormat | null;
  mediaQualities: MediaQuality[];
  mediaQualitiesLoading: boolean;
  mediaQualitiesError: string;
  danmaku: boolean | null;
  disabled: boolean;
}>();
const emit = defineEmits<{
  quality: [selection: PlaybackQuality];
  refreshMediaQualities: [];
  danmaku: [enabled: boolean];
}>();
const qualityId = useId();
const {
  qualities,
  loading: bilibiliLoading,
  error: bilibiliError,
  refresh: refreshBilibili,
} = useBilibiliQualities(
  toRef(props, "mode"),
  toRef(props, "songId"),
  toRef(props, "songUrl"),
);
interface QualityOption extends PlaybackQuality {
  id: string;
  label: string;
}
const options = computed<QualityOption[]>(() => {
  if (props.mode === "bilibili")
    return qualities.value.map((quality) => ({
      ...quality,
      format: null,
      id: `bilibili:${quality.qn}`,
    }));
  return props.mediaQualities.flatMap(({ qn, label, formats }) =>
    formats.map((format) => ({
      qn,
      format,
      id: `${format}:${qn}`,
      label: `[${format.toUpperCase()}] ${label.replace(/\s+/g, "")}`,
    })),
  );
});
const optionGroups = computed(() => {
  const groups = new Map<MediaFormat, QualityOption[]>();
  for (const option of options.value) {
    if (!option.format) continue;
    const group = groups.get(option.format) ?? [];
    group.push(option);
    groups.set(option.format, group);
  }
  return mediaFormats.flatMap((format) => {
    const entries = groups.get(format);
    return entries
      ? [{ format, label: format.toUpperCase(), options: entries }]
      : [];
  });
});
const loading = computed(() =>
  props.mode === "bilibili"
    ? bilibiliLoading.value
    : props.mediaQualitiesLoading,
);
const error = computed(() =>
  props.mode === "bilibili" ? bilibiliError.value : props.mediaQualitiesError,
);
const selectedQuality = computed(
  () =>
    options.value.find(
      ({ qn, format }) =>
        qn === props.qualityQn && format === props.qualityFormat,
    )?.id ?? "",
);
const placeholder = computed(() => {
  if (loading.value) return "正在加载…";
  if (error.value) return "加载失败";
  if (!options.value.length) return "暂无清晰度";
  return props.qualityQn === null ? "—" : "请选择清晰度";
});
function setQuality(event: Event) {
  const select = event.currentTarget as HTMLSelectElement;
  const option = options.value.find(({ id }) => id === select.value);
  // 等起播确认再改变选中项。回退到原格式时，实际值不会触发重新渲染。
  select.value = selectedQuality.value;
  if (option) emit("quality", { qn: option.qn, format: option.format });
}
function refresh() {
  if (props.mode === "bilibili") void refreshBilibili();
  else emit("refreshMediaQualities");
}
</script>

<template>
  <div class="playback-options">
    <div class="option-row">
      <label :for="qualityId">{{
        mode === "bilibili" ? "清晰度" : "清晰度与格式"
      }}</label>
      <div class="select-control quality-select">
        <select
          :id="qualityId"
          :value="selectedQuality"
          :disabled="
            disabled || qualityQn === null || loading || !options.length
          "
          @change="setQuality"
        >
          <option v-if="selectedQuality === ''" value="" disabled>
            {{ placeholder }}
          </option>
          <template v-if="mode === 'bilibili'">
            <option
              v-for="option in options"
              :key="option.id"
              :value="option.id"
            >
              {{ option.label }}
            </option>
          </template>
          <template v-else>
            <optgroup
              v-for="group in optionGroups"
              :key="group.format"
              :label="group.label"
            >
              <option
                v-for="option in group.options"
                :key="option.id"
                :value="option.id"
              >
                {{ option.label }}
              </option>
            </optgroup>
          </template>
        </select>
        <ChevronDown :size="16" aria-hidden="true" />
      </div>
    </div>
    <div v-if="error" class="quality-error">
      <p class="field-error" role="alert">{{ error }}</p>
      <button
        type="button"
        class="button text-button"
        :disabled="disabled || loading"
        @click="refresh"
      >
        <RefreshCw :size="14" aria-hidden="true" />重试
      </button>
    </div>
    <SettingSwitch
      v-if="mode === 'bilibili'"
      label="弹幕"
      compact
      :checked="danmaku ?? false"
      :disabled="disabled || danmaku === null"
      @change="emit('danmaku', $event)"
    />
  </div>
</template>

<style scoped>
.option-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding-top: 16px;
  font-size: 14px;
}
.quality-select {
  width: 220px;
}
.quality-error {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 8px;
}
.quality-error p {
  flex: 1;
  margin: 0;
}
</style>
