<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'

// 限流退避重试倒计时：按 nextRetryAt（Unix 秒）本地秒级刷新，不依赖后端轮询节奏
const props = defineProps<{
  nextRetryAt: number
  attempt: number
  total: number
  short?: boolean // 极简视图用短文案
}>()

const now = ref(Date.now())
let timer: number | undefined

function stopTimer() {
  if (timer !== undefined) {
    window.clearInterval(timer)
    timer = undefined
  }
}

// 仅在有排队重试时启动计时器，避免列表里每秒无谓渲染
watch(
  () => props.nextRetryAt,
  (v) => {
    stopTimer()
    if (!v) return
    now.value = Date.now()
    timer = window.setInterval(() => (now.value = Date.now()), 1000)
  },
  { immediate: true },
)

onBeforeUnmount(stopTimer)

const remain = computed(() => Math.max(0, Math.ceil((props.nextRetryAt * 1000 - now.value) / 1000)))
const clock = computed(() => {
  const m = Math.floor(remain.value / 60)
  const s = remain.value % 60
  return `${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`
})
const text = computed(() =>
  props.short
    ? `重试 ${clock.value}`
    : `${clock.value} 后自动重试（第 ${props.attempt}/${props.total} 次）`,
)
const tip = computed(
  () => `因 Cloudflare 限流延迟启动，将在 ${clock.value} 后进行第 ${props.attempt}/${props.total} 次自动重试`,
)
</script>

<template>
  <span class="retry" :title="tip">{{ text }}</span>
</template>

<style scoped>
.retry {
  color: var(--warn-text);
  font-size: 12px;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
  flex-shrink: 0;
}
</style>
