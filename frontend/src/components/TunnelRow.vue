<script setup lang="ts">
import { computed } from 'vue'
import type { TunnelItem } from '../api'
import { useCopy } from '../composables/useCopy'
import { useConfirm } from '../composables/useConfirm'
import { formatLocalTarget, maskUrl } from '../utils'
import Icon from './Icon.vue'
import TunnelBadge from './TunnelBadge.vue'
import RetryCountdown from './RetryCountdown.vue'

const props = defineProps<{ item: TunnelItem; busy: boolean }>()
const emit = defineEmits<{ start: []; stop: []; pause: []; resume: []; edit: []; remove: []; logs: []; qrcode: [] }>()

const stateText: Record<TunnelItem['state'], string> = {
  stopped: '已停止',
  starting: '启动中',
  running: '运行中',
  paused: '已暂停',
  reconnecting: '重连中',
  error: '异常',
}

const running = computed(
  () =>
    props.item.state === 'running' ||
    props.item.state === 'starting' ||
    props.item.state === 'paused' ||
    props.item.state === 'reconnecting',
)
const isNamed = computed(() => props.item.type === 'named')
const isSrvus = computed(() => props.item.type === 'srvus')
// 命名隧道没有本地目标地址，仅展示 PID
const localUrl = computed(() =>
  isNamed.value
    ? ''
    : formatLocalTarget(props.item.scheme, props.item.host, props.item.port, props.item.path || ''),
)
const targetText = computed(() => {
  const parts: string[] = []
  if (localUrl.value) parts.push(localUrl.value)
  if (props.item.pid) parts.push(`PID ${props.item.pid}`)
  return parts.join(' · ')
})

const { copyTip, urlRef, copy } = useCopy(() => props.item.url)
void urlRef // 消除 ts-plugin 对模板 ref 属性的"未读取"误报

const { confirming, doConfirm } = useConfirm(
  () => `[data-row-id="${props.item.id}"]`,
  (kind) => {
    if (kind === 'stop') emit('stop')
    else if (kind === 'remove') emit('remove')
  },
)
</script>

<template>
  <div class="row" :class="'state-' + item.state" :data-row-id="item.id" @pointerdown.self="confirming = ''">
    <div class="info">
      <div class="title">
        <TunnelBadge :id="item.id" :state="item.state" :version="item.faviconMtime" :dot-size="16" :icon-size="28" />
        <strong>{{ item.name }}</strong>
        <span class="state">{{ stateText[item.state] }}<span v-if="item.state === 'starting' || item.state === 'reconnecting'" class="spinner"></span></span>
        <span v-if="targetText" class="target">
          <a v-if="localUrl" :href="localUrl" target="_blank" rel="noreferrer">{{ localUrl }}</a>
          <template v-if="localUrl && item.pid"> · </template>
          <template v-if="item.pid">PID {{ item.pid }}</template>
        </span>
      </div>
      <div v-if="item.url" class="url" :class="{ stale: item.state === 'reconnecting' }">
        <a ref="urlRef" :href="item.url" target="_blank" rel="noreferrer">{{ maskUrl(item.url) }}</a>
        <button class="mini" title="复制" aria-label="复制" @click="copy"><Icon name="copy" /></button>
        <button class="mini" title="公网地址二维码" aria-label="二维码" @click="emit('qrcode')"><Icon name="qr" /></button>
        <span v-if="copyTip" class="tip">{{ copyTip }}</span>
      </div>
      <div v-else-if="item.lastError" class="err">{{ item.lastError }}</div>
      <div v-if="item.state === 'reconnecting'" class="reconnect">
        {{ item.lastError || '连接已断开，正在自动重连…' }}
      </div>
      <div v-if="item.nextRetryAt" class="retry-line">
        <RetryCountdown :next-retry-at="item.nextRetryAt" :attempt="item.retryAttempt" :total="item.retryMax" />
      </div>
    </div>
    <div v-if="confirming" class="ops confirm">
      <button :disabled="busy" @click="confirming = ''">取消</button>
      <button
        class="confirm-danger"
        :disabled="busy"
        @click="doConfirm"
      >
        {{ confirming === 'remove' ? '确认删除' : '确认停止' }}
      </button>
    </div>
    <div v-else class="ops">
      <button
        v-if="!running"
        class="primary"
        :disabled="busy"
        :title="isNamed ? '启动命名隧道' : isSrvus ? '启动 SRV.US隧道（公网地址保持不变）' : item.state === 'paused' ? '重新启动会断开当前连接并分配新的公网地址' : '启动隧道（会分配新的公网地址）'"
        aria-label="启动"
        @click="emit('start')"
      ><Icon name="play" /></button>
      <button
        v-if="item.state === 'running' && !isNamed"
        :disabled="busy"
        title="暂停后公网地址保持不变，访客将看到维护页面，可随时恢复"
        aria-label="暂停"
        @click="emit('pause')"
      ><Icon name="pause" /></button>
      <button
        v-if="item.state === 'paused'"
        class="primary"
        :disabled="busy"
        title="恢复后继续使用原公网地址，访客请求将正常转发到本地服务"
        aria-label="恢复"
        @click="emit('resume')"
      ><Icon name="resume" /></button>
      <button
        v-if="running"
        :disabled="busy"
        :title="isNamed ? '停止命名隧道' : isSrvus ? '停止后隧道下线，再次启动公网地址保持不变' : '停止后公网地址失效，再次启动会分配新的公网地址'"
        aria-label="停止"
        @click="confirming = 'stop'"
      ><Icon name="stop" /></button>
      <button :disabled="busy" title="编辑" aria-label="编辑" @click="emit('edit')"><Icon name="edit" /></button>
      <button :disabled="busy" title="日志" aria-label="日志" @click="emit('logs')"><Icon name="logs" /></button>
      <button class="danger" :disabled="busy" title="删除" aria-label="删除" @click="confirming = 'remove'"><Icon name="trash" /></button>
    </div>
  </div>
</template>

<style scoped>
.row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 16px;
  padding: 14px 16px;
  background: var(--panel);
  border: 1px solid var(--border);
  border-left: 5px solid var(--muted);
  border-radius: 8px;
  box-shadow: var(--shadow-sm);
  transition: box-shadow 0.15s ease;
}

.row:hover {
  box-shadow: var(--shadow);
}

.row.state-running {
  border-left-color: var(--ok);
}

.row.state-starting {
  border-left-color: var(--accent);
}

.row.state-paused {
  border-left-color: var(--warn);
}

.row.state-reconnecting {
  border-left-color: var(--warn);
}

.row.state-reconnecting .spinner {
  border-color: var(--warn);
  border-top-color: transparent;
}

.row.state-error {
  border-left-color: var(--err);
}

.info {
  flex: 1 1 auto;
  min-width: 0;
}

.title {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.state {
  color: var(--muted);
  font-size: 12px;
}

.spinner {
  display: inline-block;
  width: 12px;
  height: 12px;
  border: 2px solid var(--ok);
  border-top-color: transparent;
  border-radius: 50%;
  animation: spin 0.8s linear infinite;
  vertical-align: middle;
  margin-left: 4px;
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}

.target {
  color: var(--muted);
  font-size: 12px;
  white-space: nowrap;
}

.target a,
.target a:visited {
  color: inherit;
  text-decoration: none;
}

.target a:hover {
  text-decoration: underline;
}

.url {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  margin-top: 6px;
}

.url a {
  color: var(--accent);
  font-size: 13px;
  word-break: break-all;
}

.url.stale a {
  color: var(--muted);
}

.reconnect {
  margin-top: 6px;
  color: var(--warn-text);
  font-size: 12px;
  word-break: break-all;
}

.state .spinner {
  border-color: var(--warn);
  border-top-color: transparent;
}

.err {
  margin-top: 6px;
  color: var(--err-text);
  font-size: 12px;
}

.retry-line {
  margin-top: 4px;
}

.mini {
  padding: 2px 8px;
  font-size: 12px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
}

.tip {
  font-size: 12px;
  color: var(--ok-text);
  white-space: nowrap;
}

.ops {
  display: flex;
  gap: 8px;
  flex-shrink: 0;
}

.ops button {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 6px 8px;
}

.confirm {
  align-items: center;
  flex-shrink: 1;
  min-width: 0;
}

.confirm-text {
  color: var(--warn-text);
  font-size: 12px;
  text-align: right;
}
</style>
