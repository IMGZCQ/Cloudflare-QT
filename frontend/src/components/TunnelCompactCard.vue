<script setup lang="ts">
import { computed } from 'vue'
import type { TunnelItem } from '../api'
import { useCopy } from '../composables/useCopy'
import { useConfirm } from '../composables/useConfirm'
import Icon from './Icon.vue'
import TunnelBadge from './TunnelBadge.vue'
import RetryCountdown from './RetryCountdown.vue'

const props = defineProps<{ item: TunnelItem; busy: boolean }>()
const emit = defineEmits<{
  start: []
  stop: []
  pause: []
  resume: []
  qrcode: []
}>()

const isNamed = computed(() => props.item.type === 'named')
const isSrvus = computed(() => props.item.type === 'srvus')

const running = computed(
  () =>
    props.item.state === 'running' ||
    props.item.state === 'starting' ||
    props.item.state === 'paused' ||
    props.item.state === 'reconnecting',
)

const { copied, copyTip: _copyTip, urlRef, copy } = useCopy(() => props.item.url)
void _copyTip
void urlRef

const { confirming, doConfirm } = useConfirm(
  () => `[data-compact-id="${props.item.id}"]`,
  () => emit('stop'),
)

function onCardClick() {
  if (props.item.url) copy()
}
</script>

<template>
  <div
    class="compact"
    :class="['state-' + item.state, { clickable: !!item.url }]"
    :data-compact-id="item.id"
    :title="item.state === 'reconnecting' ? '连接已断开，正在自动重连（点击复制公网地址）' : item.url ? '点击复制公网地址' : ''"
    @pointerdown.self="confirming = ''"
    @click="onCardClick"
  >
    <div class="head">
      <TunnelBadge :id="item.id" :state="item.state" :version="item.faviconMtime" :dot-size="12" :icon-size="22" />
      <strong v-if="copied" class="name copied-text">已复制地址</strong>
      <strong v-else class="name" :title="item.name">{{ item.name }}</strong>
      <RetryCountdown
        v-if="item.nextRetryAt"
        short
        :next-retry-at="item.nextRetryAt"
        :attempt="item.retryAttempt"
        :total="item.retryMax"
      />
      <span v-if="item.state === 'reconnecting'" class="reconnect" :title="item.lastError">重连中</span>
      <span v-if="item.state === 'starting' || item.state === 'reconnecting'" class="spinner"></span>
    </div>

    <div v-if="confirming" class="confirm">
      <button :disabled="busy" title="取消" aria-label="取消" @click.stop="confirming = ''"><Icon name="check" /></button>
      <button
        class="confirm-danger"
        :disabled="busy"
        title="确认停止"
        aria-label="确认停止"
        @click.stop="doConfirm"
      ><Icon name="stop" /></button>
    </div>

    <div v-else class="ops">
      <button
        v-if="item.url"
        title="公网地址二维码"
        aria-label="二维码"
        @click.stop="emit('qrcode')"
      ><Icon name="qr" /></button>

      <button
        v-if="item.state === 'stopped' || item.state === 'error'"
        class="primary"
        :disabled="busy"
        :title="isNamed ? '启动命名隧道' : isSrvus ? '启动 SRV.US隧道（公网地址保持不变）' : '启动隧道（会分配新的公网地址）'"
        aria-label="启动"
        @click.stop="emit('start')"
      ><Icon name="play" /></button>
      <button
        v-else-if="item.state === 'running' && !isNamed"
        :disabled="busy"
        title="暂停后公网地址保持不变，可随时恢复"
        aria-label="暂停"
        @click.stop="emit('pause')"
      ><Icon name="pause" /></button>
      <button
        v-else-if="item.state === 'paused'"
        class="primary"
        :disabled="busy"
        title="恢复后继续使用原公网地址"
        aria-label="恢复"
        @click.stop="emit('resume')"
      ><Icon name="resume" /></button>
      <button
        v-else-if="item.state !== 'running'"
        disabled
        :aria-label="item.state === 'reconnecting' ? '重连中' : '启动中'"
      ><Icon name="play" /></button>

      <button
        v-if="running"
        :disabled="busy"
        :title="isNamed ? '停止命名隧道' : isSrvus ? '停止后隧道下线，再次启动公网地址保持不变' : '停止后公网地址失效，再次启动会分配新的公网地址'"
        aria-label="停止"
        @click.stop="confirming = 'stop'"
      ><Icon name="stop" /></button>
    </div>
  </div>
</template>

<style scoped>
.compact {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 8px 10px;
  background: var(--panel);
  border: 1px solid var(--border);
  border-left: 5px solid var(--muted);
  border-radius: 8px;
  min-width: 0;
  box-shadow: var(--shadow-sm);
  transition: box-shadow 0.15s ease;
}

.compact:hover {
  box-shadow: var(--shadow);
}

.compact.state-running {
  border-left-color: var(--ok);
}

.compact.state-starting {
  border-left-color: var(--accent);
}

.compact.state-paused {
  border-left-color: var(--warn);
}

.compact.state-reconnecting {
  border-left-color: var(--warn);
}

.reconnect {
  color: var(--warn-text);
  font-size: 11px;
  white-space: nowrap;
  flex-shrink: 0;
}

.compact.state-reconnecting .spinner {
  border-color: var(--warn);
  border-top-color: transparent;
}

.compact.state-error {
  border-left-color: var(--err);
}

.head {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
  flex: 1 1 auto;
}

.name {
  font-size: 13px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.compact.clickable {
  cursor: pointer;
}

.copied-text {
  color: var(--ok);
}

.spinner {
  display: inline-block;
  width: 10px;
  height: 10px;
  border: 2px solid var(--ok);
  border-top-color: transparent;
  border-radius: 50%;
  animation: spin 0.8s linear infinite;
  flex-shrink: 0;
}

@keyframes spin {
  to {
    transform: rotate(360deg);
  }
}

.ops,
.confirm {
  display: flex;
  gap: 6px;
  flex-shrink: 0;
}

.ops button,
.confirm button {
  padding: 3px 7px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
}

.ops button svg,
.confirm button svg {
  width: 14px;
  height: 14px;
  display: block;
}

.ops button.copied {
  background: var(--ok);
  border-color: var(--ok);
  color: var(--on-ok);
}
</style>
