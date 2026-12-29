<script setup lang="ts">
import { computed } from 'vue'
import qrcode from 'qrcode-generator'
import ModalShell from './ModalShell.vue'
import Icon from './Icon.vue'
import { useCopy } from '../composables/useCopy'

const props = defineProps<{ name: string; url: string }>()
const emit = defineEmits<{ close: [] }>()

// 二维码静区宽度（模块数），留白不足会导致扫码识别困难
const MARGIN = 4

const qr = computed<{ size: number; path: string } | null>(() => {
  if (!props.url) return null
  try {
    const code = qrcode(0, 'M')
    code.addData(props.url)
    code.make()
    const count = code.getModuleCount()
    const size = count + MARGIN * 2
    let path = ''
    for (let r = 0; r < count; r++) {
      for (let c = 0; c < count; c++) {
        if (code.isDark(r, c)) path += `M${c + MARGIN} ${r + MARGIN}h1v1h-1z`
      }
    }
    return { size, path }
  } catch {
    return null
  }
})

const { copied, copyTip, copy } = useCopy(() => props.url)

function download() {
  const data = qr.value
  if (!data) return
  const scale = 8
  const svg =
    `<svg xmlns="http://www.w3.org/2000/svg" width="${data.size * scale}" height="${data.size * scale}" viewBox="0 0 ${data.size} ${data.size}" shape-rendering="crispEdges">` +
    `<rect width="${data.size}" height="${data.size}" fill="#ffffff"/>` +
    `<path d="${data.path}" fill="#000000"/></svg>`
  const blob = new Blob([svg], { type: 'image/svg+xml' })
  const href = URL.createObjectURL(blob)
  const a = document.createElement('a')
  const safeName = (props.name || 'tunnel').replace(/[\\/:*?"<>|\s]+/g, '_')
  a.href = href
  a.download = `${safeName}-qrcode.svg`
  a.click()
  URL.revokeObjectURL(href)
}
</script>

<template>
  <ModalShell title="公网地址二维码" class="qr-modal" @close="emit('close')">
    <div class="qr-wrap">
      <div v-if="qr" class="qr-box">
        <svg :viewBox="`0 0 ${qr.size} ${qr.size}`" role="img" :aria-label="`${name} 公网地址二维码`">
          <rect :width="qr.size" :height="qr.size" fill="#ffffff" />
          <path :d="qr.path" fill="#000000" />
        </svg>
      </div>
      <div v-else class="qr-box qr-err">地址过长，无法生成二维码</div>
      <div class="qr-name">{{ name }}</div>
      <div class="qr-url">{{ url }}</div>
      <p class="qr-tip">使用手机扫描二维码即可打开公网地址</p>
      <div class="qr-ops">
        <button class="primary" @click="copy">
          <Icon :name="copied ? 'check' : 'copy'" />{{ copied ? '已复制' : '复制链接' }}
        </button>
        <button :disabled="!qr" @click="download">保存二维码</button>
      </div>
      <div v-if="copyTip && !copied" class="qr-copied">{{ copyTip }}</div>
    </div>
  </ModalShell>
</template>

<style scoped>
.qr-modal :deep(.box) {
  max-width: 420px;
}

.qr-wrap {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
  text-align: center;
}

.qr-box {
  width: 264px;
  max-width: 100%;
  aspect-ratio: 1;
  padding: 10px;
  background: #ffffff;
  border: 1px solid var(--border);
  border-radius: 10px;
}

.qr-box svg {
  display: block;
  width: 100%;
  height: 100%;
  shape-rendering: crispEdges;
}

.qr-err {
  display: flex;
  align-items: center;
  justify-content: center;
  color: #b00020;
  font-size: 13px;
  padding: 16px;
}

.qr-name {
  font-weight: 600;
  max-width: 100%;
  word-break: break-all;
}

.qr-url {
  font-size: 12px;
  color: var(--muted);
  word-break: break-all;
  user-select: all;
}

.qr-tip {
  margin: 0;
  font-size: 12px;
  color: var(--muted);
}

.qr-ops {
  display: flex;
  gap: 10px;
  flex-wrap: wrap;
  justify-content: center;
}

.qr-ops button {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
}

.qr-ops button svg {
  width: 14px;
  height: 14px;
  display: block;
}

.qr-copied {
  font-size: 12px;
  color: var(--ok-text);
}
</style>
