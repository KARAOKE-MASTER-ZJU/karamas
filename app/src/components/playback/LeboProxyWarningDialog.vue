<script setup lang="ts">
import AppDialog from "@/components/base/AppDialog.vue";

defineProps<{ busy: boolean }>();
const emit = defineEmits<{ close: []; ignore: []; recastDirectly: [] }>();
</script>

<template>
  <AppDialog
    title="反向代理可能不兼容"
    close-label="关闭提示"
    @close="emit('close')"
  >
    <div class="lebo-warning-body">
      <p>
        当前设备可能是乐播等投屏 App
        在本机创建的转发端：它只转发控制指令，视频仍由电视自行拉取。
      </p>
      <p>
        开启反向代理时，电视可能无法访问本机代理地址而一直加载。可尝试关闭反向代理并直连重投；若当前播放正常，点击忽略即可。
      </p>
    </div>
    <div class="lebo-warning-actions">
      <button
        type="button"
        class="button secondary"
        :disabled="busy"
        @click="emit('ignore')"
      >
        忽略
      </button>
      <button
        type="button"
        class="button primary"
        :disabled="busy"
        :aria-busy="busy"
        @click="emit('recastDirectly')"
      >
        直连重投
      </button>
    </div>
  </AppDialog>
</template>

<style scoped>
.lebo-warning-body {
  display: grid;
  gap: 12px;
  font-size: 14px;
  line-height: 1.75;
}
.lebo-warning-body p {
  margin: 0;
}
.lebo-warning-actions {
  display: flex;
  justify-content: flex-end;
  gap: 12px;
  margin-top: 20px;
}
</style>
