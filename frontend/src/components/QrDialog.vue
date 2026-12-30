<script setup lang="ts">
import { computed, ref } from 'vue'
import qrcode from 'qrcode-generator'
import ModalShell from './ModalShell.vue'
import Icon from './Icon.vue'
import { useCopy } from '../composables/useCopy'
import appIconUrl from '../assets/app-icon.png'

const props = defineProps<{ name: string; url: string }>()
const emit = defineEmits<{ close: [] }>()

// 二维码静区宽度（模块数），留白不足会导致扫码识别困难
const MARGIN = 4
// 中央图标占二维码边长比例；配合 H 级纠错（约 30% 容错）保证可扫描
const LOGO_RATIO = 0.2

interface QrData {
  size: number
  path: string
  modules: [number, number][]
  logoSize: number
  logoBox: number
  logoX: number
  logoY: number
}

const qr = computed<QrData | null>(() => {
  if (!props.url) return null
  try {
    const code = qrcode(0, 'H')
    code.addData(props.url)
    code.make()
    const count = code.getModuleCount()
    const size = count + MARGIN * 2
    let path = ''
    const modules: [number, number][] = []
    for (let r = 0; r < count; r++) {
      for (let c = 0; c < count; c++) {
        if (code.isDark(r, c)) {
          path += `M${c + MARGIN} ${r + MARGIN}h1v1h-1z`
          modules.push([r, c])
        }
      }
    }
    const logoSize = Math.max(3, Math.round(size * LOGO_RATIO))
    const logoBox = logoSize + Math.max(2, Math.round(logoSize * 0.24))
    const logoX = (size - logoBox) / 2
    const logoY = (size - logoBox) / 2
    return { size, path, modules, logoSize, logoBox, logoX, logoY }
  } catch {
    return null
  }
})

const { copied, copyTip, copy } = useCopy(() => props.url)
const saving = ref(false)
const saveError = ref('')

function loadIcon(): Promise<HTMLImageElement | null> {
  return new Promise((resolve) => {
    const img = new Image()
    img.onload = () => resolve(img)
    img.onerror = () => resolve(null)
    img.src = appIconUrl
  })
}

async function download() {
  const data = qr.value
  if (!data || saving.value) return
  saving.value = true
  saveError.value = ''
  try {
    const scale = Math.max(8, Math.ceil(1024 / data.size))
    const px = data.size * scale
    const canvas = document.createElement('canvas')
    canvas.width = px
    canvas.height = px
    const ctx = canvas.getContext('2d')
    if (!ctx) {
      saveError.value = '当前浏览器不支持导出 PNG'
      return
    }
    ctx.imageSmoothingEnabled = false
    ctx.fillStyle = '#ffffff'
    ctx.fillRect(0, 0, px, px)
    ctx.fillStyle = '#000000'
    for (const [r, c] of data.modules) {
      ctx.fillRect((c + MARGIN) * scale, (r + MARGIN) * scale, scale, scale)
    }
    // 中央留白并叠加项目图标；图标加载失败时保留完整二维码
    const img = await loadIcon()
    if (img) {
      const boxPx = Math.round(data.logoBox * scale)
      const iconPx = Math.round(data.logoSize * scale)
      const bx = Math.round((px - boxPx) / 2)
      const by = Math.round((px - boxPx) / 2)
      ctx.fillStyle = '#ffffff'
      ctx.fillRect(bx, by, boxPx, boxPx)
      ctx.imageSmoothingEnabled = true
      ctx.drawImage(img, Math.round((px - iconPx) / 2), Math.round((px - iconPx) / 2), iconPx, iconPx)
    }
    const blob = await new Promise<Blob | null>((resolve) => canvas.toBlob(resolve, 'image/png'))
    if (!blob) {
      saveError.value = '生成 PNG 失败，请重试'
      return
    }
    const href = URL.createObjectURL(blob)
    const a = document.createElement('a')
    const safeName = (props.name || 'tunnel').replace(/[\\/:*?"<>|\s]+/g, '_')
    a.href = href
    a.download = `${safeName}-qrcode.png`
    a.click()
    window.setTimeout(() => URL.revokeObjectURL(href), 1000)
  } catch {
    saveError.value = '生成 PNG 失败，请重试'
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <ModalShell title="公网地址二维码" class="qr-modal" @close="emit('close')">
    <div class="qr-wrap">
      <div v-if="qr" class="qr-box">
        <svg :viewBox="`0 0 ${qr.size} ${qr.size}`" role="img" :aria-label="`${name} 公网地址二维码`">
          <rect :width="qr.size" :height="qr.size" fill="#ffffff" />
          <path :d="qr.path" fill="#000000" />
          <rect
            :x="qr.logoX"
            :y="qr.logoY"
            :width="qr.logoBox"
            :height="qr.logoBox"
            :rx="qr.logoBox * 0.16"
            fill="#ffffff"
          />
          <image
            :href="appIconUrl"
            :x="qr.logoX + (qr.logoBox - qr.logoSize) / 2"
            :y="qr.logoY + (qr.logoBox - qr.logoSize) / 2"
            :width="qr.logoSize"
            :height="qr.logoSize"
            preserveAspectRatio="xMidYMid meet"
          />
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
        <button :disabled="!qr || saving" @click="download">{{ saving ? '生成中…' : '保存 PNG' }}</button>
      </div>
      <div v-if="saveError" class="qr-error">{{ saveError }}</div>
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

.qr-box svg rect[rx] {
  shape-rendering: geometricPrecision;
}

.qr-box svg image {
  shape-rendering: auto;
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

.qr-error {
  font-size: 12px;
  color: var(--err-text);
}
</style>
