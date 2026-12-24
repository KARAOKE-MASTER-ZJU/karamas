<script setup lang="ts">
import { computed, ref, useId } from "vue";
import {
  Cast,
  ChevronDown,
  EthernetPort,
  Monitor,
  Radio,
  RotateCw,
  Shield,
  Signal,
  Tv,
  Wifi,
} from "@lucide/vue";
import type { CastDevice, HostNetworkKind } from "@/types/casting";

const props = defineProps<{
  device: CastDevice;
  // 本机上同一程序的其他地址，按推荐顺序排列。
  alternatives: CastDevice[];
  recommended: CastDevice;
  showViaNetwork: boolean;
  status: "waiting" | "connecting" | "connected" | "disconnected" | null;
  disabled: boolean;
  // 主按钮单独判断：已选中时点它是断开，不是连接。
  selectDisabled: boolean;
}>();
const emit = defineEmits<{
  select: [device: CastDevice];
  retry: [device: CastDevice];
}>();
const statusLabels = {
  waiting: "待加入房间",
  connecting: "连接中…",
  connected: "已连接",
  disconnected: "未连接",
};
const networkLabels: Record<HostNetworkKind, string> = {
  wifi: "WLAN",
  ethernet: "有线",
  hotspot: "热点",
  cellular: "移动数据",
  vpn: "VPN",
};
const networkIcons = {
  wifi: Wifi,
  ethernet: EthernetPort,
  hotspot: Radio,
  cellular: Signal,
  vpn: Shield,
};
// 非本机设备是经由本机哪种网络发现的，和本机条目的“本机 · 网络”含义不同。
const viaNetwork = computed(() => {
  const device = props.device;
  if (!props.showViaNetwork || device.kind !== "dlna" || device.onThisHost)
    return null;
  return device.viaNetwork;
});
const expanded = ref(false);
const sublistId = useId();
const hostTag = computed(() => {
  const device = props.device;
  if (device.kind !== "dlna" || !device.onThisHost) return null;
  return device.hostNetwork
    ? `本机 · ${networkLabels[device.hostNetwork]}`
    : "本机";
});
// 同组有已知类型时，没有类型的地址标“其他网络”，子项才对得齐。
const anyNetwork = computed(() =>
  [props.device, ...props.alternatives].some(
    (device) => device.kind === "dlna" && device.hostNetwork,
  ),
);
function networkTag(device: CastDevice) {
  if (device.kind !== "dlna") return null;
  if (device.hostNetwork) return networkLabels[device.hostNetwork];
  return anyNetwork.value ? "其他网络" : null;
}
function address(device: CastDevice) {
  return device.kind === "dlna" ? device.location : "";
}
</script>

<template>
  <li class="device-item" :class="{ active: status === 'connected' }">
    <div class="device-row">
      <component
        :is="
          device.kind === 'dlna' ? Cast : device.kind === 'local' ? Monitor : Tv
        "
        :size="20"
      />
      <div class="device-info">
        <div class="device-heading">
          <h3>{{ device.name }}</h3>
          <div v-if="hostTag || viaNetwork || status" class="device-tags">
            <span
              v-if="hostTag"
              class="host-tag"
              title="该设备位于本机（非局域网中的其他设备）"
              >{{ hostTag }}</span
            >
            <span
              v-if="viaNetwork"
              class="via-network-tag"
              :title="`经由本机「${networkLabels[viaNetwork]}」网络发现`"
            >
              <component
                :is="networkIcons[viaNetwork]"
                :size="12"
                aria-hidden="true"
              />{{ networkLabels[viaNetwork] }}</span
            >
            <span v-if="status" class="connection-status" role="status">{{
              statusLabels[status]
            }}</span>
          </div>
        </div>
        <p>
          {{
            device.kind === "dlna"
              ? device.location
              : device.kind === "local"
                ? "在本机播放视频和声音"
                : [device.brand, device.model].filter(Boolean).join(" · ")
          }}
        </p>
        <button
          v-if="alternatives.length"
          type="button"
          class="expand-trigger"
          :aria-expanded="expanded"
          :aria-controls="sublistId"
          @click="expanded = !expanded"
        >
          <span>其他 {{ alternatives.length }} 个地址</span>
          <ChevronDown :size="14" aria-hidden="true" />
        </button>
      </div>
      <button
        v-if="status === 'disconnected'"
        class="icon-button"
        aria-label="重试连接"
        :disabled="disabled"
        @click="emit('retry', device)"
      >
        <RotateCw :size="18" aria-hidden="true" />
      </button>
      <button
        class="button secondary"
        :disabled="selectDisabled"
        @click="emit('select', device)"
      >
        {{
          status === "connected"
            ? device.kind === "local"
              ? "关闭"
              : "断开"
            : status
              ? "取消"
              : device.kind === "local"
                ? "开启"
                : "连接"
        }}
      </button>
    </div>
    <ul
      v-if="alternatives.length"
      v-show="expanded"
      :id="sublistId"
      class="address-sublist"
      :aria-label="`${device.name} 的其他可用地址`"
    >
      <li
        v-for="alternative in alternatives"
        :key="address(alternative)"
        class="address-subrow"
      >
        <div class="address-subinfo">
          <div
            v-if="networkTag(alternative) || alternative === recommended"
            class="device-tags"
          >
            <span v-if="networkTag(alternative)" class="host-tag">{{
              networkTag(alternative)
            }}</span>
            <span v-if="alternative === recommended" class="recommended-tag"
              >推荐</span
            >
          </div>
          <p>{{ address(alternative) }}</p>
        </div>
        <button
          class="button secondary sub-button"
          :disabled="disabled"
          @click="emit('select', alternative)"
        >
          连接
        </button>
      </li>
    </ul>
  </li>
</template>

<style scoped>
.device-item {
  padding: 16px 0;
  border-bottom: 1px solid var(--line);
}
.device-item:last-child {
  border-bottom: 0;
}
.device-row {
  display: flex;
  align-items: center;
  gap: 14px;
}
.device-row > svg {
  color: var(--muted);
}
.device-item.active > .device-row > svg {
  color: var(--accent);
}
.device-heading {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px 8px;
}
.device-heading h3 {
  min-width: 0;
  max-width: 100%;
}
.device-tags {
  display: inline-flex;
  align-items: center;
  flex-wrap: wrap;
  flex-shrink: 0;
  gap: 6px;
  max-width: 100%;
}
.host-tag {
  flex-shrink: 0;
  padding: 1px 6px;
  border-radius: 4px;
  background: var(--hover);
  color: var(--muted);
  font-size: 12px;
  line-height: 18px;
}
.via-network-tag {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  flex-shrink: 0;
  padding: 1px 6px;
  border-radius: 4px;
  background: var(--subtle);
  color: var(--muted);
  font-size: 12px;
  line-height: 18px;
}
.recommended-tag {
  flex-shrink: 0;
  padding: 0 5px;
  border: 1px solid var(--input-line);
  border-radius: 4px;
  background: var(--surface);
  color: var(--muted);
  font-size: 12px;
  line-height: 18px;
}
.connection-status {
  flex-shrink: 0;
  padding: 1px 6px;
  border-radius: 4px;
  background: var(--accent-soft);
  color: var(--accent);
  font-size: 12px;
  line-height: 18px;
}
.device-info {
  flex: 1;
  min-width: 0;
}
.device-info h3,
.device-info p {
  overflow-wrap: anywhere;
}
.device-info p {
  margin-top: 4px;
  font-size: 12px;
  line-height: 1.6;
  color: var(--muted);
}
.expand-trigger {
  position: relative;
  display: inline-flex;
  align-items: center;
  gap: 3px;
  margin: 4px 0 0 -6px;
  padding: 2px 6px;
  border: 0;
  border-radius: 5px;
  background: transparent;
  color: var(--accent);
  font-size: 12px;
  font-weight: 500;
  line-height: 20px;
}
.expand-trigger:hover {
  background: var(--hover);
}
.expand-trigger > svg {
  transition: transform 0.15s ease;
}
.expand-trigger[aria-expanded="true"] > svg {
  transform: rotate(180deg);
}
@media (pointer: coarse) {
  .expand-trigger::after {
    content: "";
    position: absolute;
    inset: -4px -2px;
  }
}
.address-sublist {
  list-style: none;
  margin: 10px 0 0;
  padding: 0 0 0 12px;
  border-left: 2px solid var(--line);
}
.address-subrow {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 0;
  border-bottom: 1px solid var(--line);
}
.address-subrow:first-child {
  padding-top: 4px;
}
.address-subrow:last-child {
  padding-bottom: 2px;
  border-bottom: 0;
}
.address-subinfo {
  flex: 1;
  min-width: 0;
}
.address-subinfo .device-tags {
  margin-bottom: 4px;
}
.address-subinfo p {
  font-size: 12px;
  line-height: 1.55;
  color: var(--muted);
  overflow-wrap: anywhere;
}
.sub-button {
  height: 34px;
  padding: 0 12px;
  font-size: 13px;
}
@media (min-width: 641px) {
  .address-sublist {
    margin-left: 34px;
  }
}
@media (prefers-reduced-motion: reduce) {
  .expand-trigger > svg {
    transition: none;
  }
}
</style>
