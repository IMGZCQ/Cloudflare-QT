<script setup lang="ts">
import { computed, reactive, watch } from 'vue'
import type { TunnelItem, TunnelPayload, TunnelType } from '../api'
import { formatLocalTarget } from '../utils'

const props = defineProps<{ editing: TunnelItem | null }>()
const emit = defineEmits<{
  submit: [TunnelPayload]
  cancel: []
  'request-reset': []
}>()

const form = reactive({
  name: '',
  type: 'srvus' as TunnelType,
  token: '',
  target: 'http://127.0.0.1:5666',
  edgeIpVersion: '4',
  autoStart: false,
})

const isNamed = computed(() => form.type === 'named')
const isSrvus = computed(() => form.type === 'srvus')
// 列表接口只返回脱敏占位，编辑已有命名隧道时 Token 输入框留空即表示保持原 Token 不变
const hasSavedToken = computed(() => props.editing?.type === 'named' && !!props.editing?.token)
// 命名隧道的连接方式与配置强绑定，创建后不可更改；快捷隧道与 SRV.US 隧道允许互转
const typeLocked = computed(() => props.editing?.type === 'named')
const typeOptions = computed<{ value: TunnelType; label: string }[]>(() => {
  if (props.editing?.type === 'named') return [{ value: 'named', label: '命名隧道' }]
  if (props.editing) {
    return [
      { value: 'quick', label: '快捷隧道' },
      { value: 'srvus', label: 'SRV.US隧道' },
    ]
  }
  return [
    { value: 'quick', label: '快捷隧道' },
    { value: 'named', label: '命名隧道' },
    { value: 'srvus', label: 'SRV.US隧道' },
  ]
})

watch(
  () => props.editing,
  (item) => {
    form.name = item?.name ?? ''
    form.type = item?.type ?? 'srvus'
    // 命名隧道 Token 不回显（接口只给脱敏占位），留空提交由后端沿用旧 Token
    form.token = ''
    form.target = item
      ? formatLocalTarget(item.scheme, item.host, item.port, item.path)
      : 'http://127.0.0.1:5666'
    form.edgeIpVersion = item?.edgeIpVersion || '4'
    form.autoStart = item?.autoStart ?? true
  },
  { immediate: true },
)

function submit() {
  emit('submit', {
    name: form.name,
    type: form.type,
    token: form.type === 'named' ? form.token : '',
    target: form.type === 'named' ? '' : form.target,
    edgeIpVersion: form.edgeIpVersion,
    autoStart: form.autoStart,
  } as TunnelPayload)
}

// 兼容用户整段粘贴安装/运行命令：从 "cloudflared.exe service install <token>" 中提取 Token
function extractToken(raw: string): string {
  const s = raw.trim()
  if (!s) return ''
  const fields = s.split(/\s+/)
  for (let i = fields.length - 1; i >= 0; i--) {
    const f = fields[i].replace(/^["']+|["']+$/g, '')
    if (f.startsWith('eyJ') && f.length > 20) return f
  }
  return fields[fields.length - 1].replace(/^["']+|["']+$/g, '')
}

function onTokenPaste(e: ClipboardEvent) {
  const text = e.clipboardData?.getData('text') ?? ''
  const extracted = extractToken(text)
  // 仅当粘贴的是整条命令（提取结果与原文本不同）时接管，避免影响正常粘贴
  if (extracted && extracted !== text.trim()) {
    e.preventDefault()
    form.token = extracted
  }
}
</script>

<template>
  <form class="card" @submit.prevent="submit">
    <h2>{{ props.editing ? '编辑隧道' : '新增隧道' }}</h2>
    <div class="grid" :class="{ 'grid-srvus': isSrvus, 'grid-named': isNamed }">
      <label>
        <span>隧道名称</span>
        <input v-model="form.name" placeholder="（选填）" />
      </label>
      <label>
        <span>隧道类型</span>
        <select
          v-model="form.type"
          :disabled="typeLocked"
          :title="typeLocked ? '命名隧道创建后不可更改类型' : props.editing ? '快捷隧道与 SRV.US隧道可互转' : ''"
        >
          <option v-for="opt in typeOptions" :key="opt.value" :value="opt.value">{{ opt.label }}</option>
        </select>
      </label>
      <label v-if="!isSrvus">
        <span>隧道连接方式</span>
        <select v-model="form.edgeIpVersion">
          <option value="auto">自动</option>
          <option value="4">IPv4</option>
          <option value="6">IPv6</option>
        </select>
      </label>
      <label v-if="!isNamed">
        <span>输入地址（协议://地址:端口/路径 等）</span>
        <input v-model="form.target" placeholder="http://127.0.0.1:8080" required />
      </label>
      <label v-else>
        <span>Token</span>
        <input
          v-model="form.token"
          :placeholder="hasSavedToken ? '已配置 Token，留空保持不变' : '粘贴命名隧道 Token，或直接粘贴 cloudflared 安装命令'"
          :required="!hasSavedToken"
          @paste="onTokenPaste"
          @blur="form.token = extractToken(form.token)"
        />
      </label>
      <button
        v-if="isSrvus"
        type="button"
        class="danger reset-domain"
        title="重新生成 SRV.US 密钥，重置所有 SRV.US 隧道的域名"
        @click="emit('request-reset')"
      >重置SRV.US域名</button>
    </div>
    <p v-if="isSrvus" class="hint">
      本地地址中的路径会保存并在申请隧道后拼接到公网地址末尾（如 /@admin）；申请时只使用协议、地址与端口。公网域名由 SSH 密钥与隧道序号固定，重启后保持不变。
    </p>
    <label class="check">
      <input v-model="form.autoStart" type="checkbox" />
      <span>立即启动 并 自动启动</span>
    </label>
    <div class="actions">
      <button type="button" @click="emit('cancel')">取消</button>
      <button type="submit" class="primary">{{ props.editing ? '保存' : '创建' }}</button>
    </div>
  </form>
</template>

<style scoped>
.card {
  margin-top: 16px;
  padding: 16px;
  background: var(--panel);
  border: 1px solid var(--border);
  border-left: 5px solid var(--blue);
  border-radius: 8px;
  box-shadow: var(--shadow-sm);
}

h2 {
  margin: 0 0 14px;
  font-size: 15px;
}

label {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

label + label {
  margin-top: 12px;
}

.grid {
  display: grid;
  grid-template-columns: minmax(150px, 1fr) auto auto minmax(220px, 2.2fr);
  gap: 12px;
  margin-top: 0;
  align-items: end;
}

/* SRV.US：名称 / 类型 / 地址（占满剩余空间）/ 重置域名按钮 */
.grid.grid-srvus {
  grid-template-columns: minmax(150px, 1fr) auto minmax(220px, 2.2fr) auto;
}

/* 命名隧道：名称 / 类型 / Token（占满剩余空间） */
.grid.grid-named {
  grid-template-columns: minmax(150px, 1fr) auto minmax(220px, 2.2fr);
}

.grid label {
  min-width: 0;
}

.grid label + label {
  margin-top: 0;
}

.grid select {
  min-width: 92px;
}

.grid select:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}

.reset-domain {
  align-self: end;
  justify-self: end;
  white-space: nowrap;
}

@media (max-width: 720px) {
  .grid,
  .grid.grid-srvus,
  .grid.grid-named {
    grid-template-columns: 1fr;
  }
}

label span {
  color: var(--muted);
  font-size: 12px;
}

.hint {
  margin: 10px 0 0;
  color: var(--muted);
  font-size: 12px;
  line-height: 1.5;
}

.check {
  flex-direction: row;
  align-items: center;
  gap: 8px;
  margin-top: 14px;
}

.check input {
  width: auto;
}

.check span {
  font-size: 13px;
}

.actions {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  margin-top: 16px;
}
</style>
