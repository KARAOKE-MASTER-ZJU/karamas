<!-- 设置页面 -->

<script setup lang="ts">
import { ChevronRight, ChevronDown, ScanQrCode } from "@lucide/vue";
import { RouterLink } from "vue-router";
import { storeToRefs } from "pinia";
import { usePreferencesStore } from "@/stores/preferences";
import { useOperationNotice } from "@/composables/useOperationNotice";
import { useBilibiliStore } from "@/stores/bilibili";
import { useCastingStore } from "@/stores/casting";
import { castingApi, errorMessage } from "@/services/casting";
import { onMounted, ref } from "vue";
import SettingSwitch from "@/components/base/SettingSwitch.vue";
import DeviceNameDialog from "@/components/DeviceNameDialog.vue";
import type { LogLevel, Theme } from "@/types";
import type { CellularInternet } from "@/types/casting";
import { useLogsStore } from "@/stores/logs";
import { logLevelLabels } from "@/utils/logs";
import { useUpdaterStore } from "@/stores/updater";
const updater = useUpdaterStore();
const store = usePreferencesStore();
const auth = useBilibiliStore();
const casting = useCastingStore();
const loggingOut = ref(false);
const logs = useLogsStore();
const changingLogLevel = ref(false);
const showDeviceName = ref(false);
const defaultDeviceName = ref("");
// 只在 Android 上有值
const cellularInternet = ref<CellularInternet | null>(null);
const changingCellularInternet = ref(false);
const { preferences } = storeToRefs(store);
const { notify } = useOperationNotice();
const themes: { value: Theme; label: string }[] = [
  { value: "system", label: "跟随系统" },
  { value: "light", label: "浅色" },
  { value: "dark", label: "深色" },
];

function updateTheme(theme: Theme) {
  if (!store.saveTheme(theme))
    notify("无法保存主题设置，请检查本机存储是否可用。", "error");
}
async function updateLogLevel(level: LogLevel) {
  changingLogLevel.value = true;
  try {
    if (!(await logs.setRecordingLevel(level)))
      notify("日志记录级别已生效，但无法保存本机配置。", "warning");
  } catch (error) {
    notify(errorMessage(error), "error");
  } finally {
    changingLogLevel.value = false;
  }
}
async function updateDlnaProxy() {
  try {
    if (
      (await casting.setDlnaProxyEnabled(!casting.dlnaProxyEnabled)) === false
    )
      notify("反向代理设置已生效，但无法保存本机配置。", "warning");
  } catch (error) {
    notify(`设置反向代理失败：${errorMessage(error)}`, "error");
  }
}
async function updateDlnaHlsDirect() {
  try {
    if (
      (await casting.setDlnaHlsDirectEnabled(!casting.dlnaHlsDirectEnabled)) ===
      false
    )
      notify("HLS 播放设置已生效，但无法保存本机配置。", "warning");
  } catch (error) {
    notify(`设置 HLS 播放失败：${errorMessage(error)}`, "error");
  }
}
async function updateCellularInternet() {
  if (!cellularInternet.value || changingCellularInternet.value) return;
  const enabled = !cellularInternet.value.enabled;
  changingCellularInternet.value = true;
  try {
    cellularInternet.value = await castingApi.setCellularInternet(enabled);
    if (enabled && !cellularInternet.value.active)
      notify("移动数据未接通，当前仍使用 WLAN。", "warning");
  } catch (error) {
    notify(`设置双网分流失败：${errorMessage(error)}`, "error");
  } finally {
    changingCellularInternet.value = false;
  }
}
onMounted(async () => {
  try {
    defaultDeviceName.value = await castingApi.defaultDeviceName();
  } catch {
    defaultDeviceName.value = "";
  }
});
onMounted(async () => {
  try {
    cellularInternet.value = await castingApi.cellularInternet();
  } catch {
    cellularInternet.value = null;
  }
});
async function updateRemoteControl(enabled: boolean) {
  try {
    if ((await casting.setRemoteControlEnabled(enabled)) === false)
      notify("网页遥控设置已生效，但无法保存本机配置。", "warning");
  } catch (error) {
    notify(
      enabled
        ? `开启网页遥控失败：${errorMessage(error)}`
        : `已关闭网页遥控，但通知房间失败：${errorMessage(error)}`,
      "error",
    );
  }
}
async function updateProxyDeviceOnly() {
  try {
    if ((await casting.setProxyDeviceOnly(!casting.proxyDeviceOnly)) === false)
      notify("代理访问限制已生效，但无法保存本机配置。", "warning");
  } catch (error) {
    notify(`设置代理访问限制失败：${errorMessage(error)}`, "error");
  }
}
async function logout() {
  loggingOut.value = true;
  try {
    if (casting.selectedDevice?.kind === "bilibili") await casting.disconnect();
    await auth.logout();
  } catch (error) {
    notify(errorMessage(error), "error");
  } finally {
    loggingOut.value = false;
  }
}
</script>

<template>
  <div class="settings-page">
    <section class="content-section" aria-labelledby="general-title">
      <h2 id="general-title">通用</h2>
      <div class="settings-row">
        <label for="theme">外观</label>
        <div class="select-control settings-select">
          <select
            id="theme"
            :value="preferences.theme"
            @change="
              updateTheme(($event.target as HTMLSelectElement).value as Theme)
            "
          >
            <option
              v-for="option in themes"
              :key="option.value"
              :value="option.value"
            >
              {{ option.label }}
            </option>
          </select>
          <ChevronDown :size="16" aria-hidden="true" />
        </div>
      </div>
      <div class="settings-row">
        <label for="recording-level">日志记录级别</label>
        <div class="select-control settings-select">
          <select
            id="recording-level"
            :value="logs.recordingLevel"
            :disabled="changingLogLevel"
            @change="
              updateLogLevel(
                ($event.target as HTMLSelectElement).value as LogLevel,
              )
            "
          >
            <option
              v-for="(label, level) in logLevelLabels"
              :key="level"
              :value="level"
            >
              {{ label }}
            </option>
          </select>
          <ChevronDown :size="16" aria-hidden="true" />
        </div>
      </div>
      <button type="button" class="settings-row" @click="showDeviceName = true">
        <span>设备名称</span>
        <span class="settings-value">
          {{ preferences.deviceName || defaultDeviceName }}
          <ChevronRight :size="18" />
        </span>
      </button>
      <RouterLink class="settings-row" :to="{ name: 'logs' }">
        <span>运行日志</span><ChevronRight :size="18" />
      </RouterLink>
      <RouterLink class="settings-row" :to="{ name: 'diagnostics' }">
        <span>诊断测试</span><ChevronRight :size="18" aria-hidden="true" />
      </RouterLink>
    </section>
    <section class="content-section" aria-labelledby="dlna-title">
      <h2 id="dlna-title">DLNA 投屏</h2>
      <SettingSwitch
        label="反向代理"
        description="开启后由本机代理媒体；关闭后设备直接访问媒体源。下次切歌或点击“重新投屏”生效。"
        :checked="casting.dlnaProxyEnabled"
        :busy="casting.changingDlnaProxy"
        @change="updateDlnaProxy"
      />
      <SettingSwitch
        v-if="cellularInternet"
        label="双网分流"
        description="联网请求使用移动数据，投屏通信使用 WLAN。"
        :checked="cellularInternet.enabled"
        :busy="changingCellularInternet"
        :disabled="changingCellularInternet"
        @change="updateCellularInternet"
      />
      <SettingSwitch
        label="HLS 播放（实验性）"
        description="允许 DLNA 选择 HLS。开启反向代理后，TS 拼接失败时也可改用 HLS。部分设备不支持播放或定位。"
        :checked="casting.dlnaHlsDirectEnabled"
        :busy="casting.changingDlnaProxy"
        @change="updateDlnaHlsDirect"
      />
    </section>
    <section class="content-section" aria-labelledby="security-title">
      <h2 id="security-title">安全</h2>
      <SettingSwitch
        label="仅限连接设备访问代理"
        description="仅允许当前连接设备的 IP 访问媒体代理，修改后立即生效。如果设备无法播放，可关闭此项后重试。"
        :checked="casting.proxyDeviceOnly"
        :busy="casting.changingDlnaProxy"
        @change="updateProxyDeviceOnly"
      />
      <SettingSwitch
        label="网页遥控"
        description="允许同一房间的网页调节音量、进度、清晰度、声音偏移、弹幕和播放状态。修改后立即生效。"
        :checked="casting.remoteControlEnabled"
        :busy="casting.changingRemoteControl"
        :disabled="casting.changingRemoteControl || casting.sessionBusy"
        @change="updateRemoteControl"
      />
    </section>
    <DeviceNameDialog
      v-if="showDeviceName"
      :default-name="defaultDeviceName"
      @close="showDeviceName = false"
    />
    <section class="content-section" aria-labelledby="account-title">
      <h2 id="account-title">账号</h2>
      <div class="settings-row">
        <span
          >哔哩哔哩<span v-if="auth.session" class="muted-text">
            · UID {{ auth.session.mid }}</span
          ></span
        >
        <button
          v-if="auth.session"
          class="button text-button"
          :disabled="casting.busy || loggingOut || auth.loggingIn"
          @click="logout"
        >
          退出登录
        </button>
        <button
          v-else
          class="button text-button"
          :disabled="auth.loggingIn"
          @click="auth.login"
        >
          <ScanQrCode :size="18" aria-hidden="true" />
          <span>扫码登录</span>
        </button>
      </div>
    </section>
    <section class="content-section" aria-labelledby="about-title">
      <h2 id="about-title">关于</h2>
      <div class="about-row">
        <img src="/app-icon.svg" alt="" width="44" height="44" />
        <div class="about-info">
          <strong>KARAM@S</strong>
          <p>版本 {{ updater.currentVersion }}</p>
        </div>
        <button
          v-if="updater.supported"
          class="button text-button about-update"
          :disabled="updater.status === 'checking'"
          @click="
            updater.update || updater.busy
              ? (updater.showDialog = true)
              : updater.check()
          "
        >
          {{
            updater.status === "checking"
              ? "检查中…"
              : updater.update
                ? `新版本 ${updater.update.version}`
                : "检查更新"
          }}
        </button>
      </div>
      <RouterLink class="settings-row" :to="{ name: 'license' }">
        <span>项目许可证</span><ChevronRight :size="18" aria-hidden="true" />
      </RouterLink>
      <RouterLink class="settings-row" :to="{ name: 'third-party' }">
        <span>开源软件声明</span><ChevronRight :size="18" aria-hidden="true" />
      </RouterLink>
    </section>
  </div>
</template>

<style scoped>
.settings-page .content-section > h2 {
  margin-bottom: 8px;
  color: var(--muted);
  font-size: 13px;
  font-weight: 500;
}
.settings-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 20px;
  min-height: 62px;
  padding: 12px 0;
  font-size: 14px;
  background: none;
  border: 0;
  width: 100%;
  text-align: left;
  color: inherit;
  text-decoration: none;
}
.settings-select {
  width: 140px;
}
.settings-value {
  display: flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  color: var(--muted);
  overflow-wrap: anywhere;
  justify-content: flex-end;
}
.about-row {
  display: flex;
  align-items: center;
  gap: 14px;
  padding: 14px 0;
  font-size: 14px;
}
.about-row > img {
  flex-shrink: 0;
}
.about-info {
  flex: 1;
  min-width: 0;
}
.about-update {
  flex-shrink: 1;
  height: auto;
  min-height: var(--control-height);
  white-space: normal;
  overflow-wrap: anywhere;
  text-align: right;
}
.about-row strong {
  font-weight: 500;
}
.about-row p {
  font-size: 13px;
  color: var(--muted);
  margin-top: 6px;
}
.settings-row[href]:hover {
  color: var(--accent);
}
</style>
