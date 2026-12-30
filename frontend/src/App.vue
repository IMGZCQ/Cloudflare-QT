<script setup lang="ts">
import { computed, defineAsyncComponent, onMounted, onUnmounted, ref, watch } from 'vue'
import { api, type BinaryStatus, type TunnelItem, type TunnelPayload } from './api'
import { appVersion } from './appInfo'
import TunnelForm from './components/TunnelForm.vue'
import TunnelRow from './components/TunnelRow.vue'
import TunnelCard from './components/TunnelCard.vue'
import TunnelCompactCard from './components/TunnelCompactCard.vue'
import LogPanel from './components/LogPanel.vue'
import ModalShell from './components/ModalShell.vue'
import Icon from './components/Icon.vue'

// 非首屏弹窗按需加载：二维码生成库与关于信息只在打开时请求
const QrDialog = defineAsyncComponent(() => import('./components/QrDialog.vue'))
const AboutDialog = defineAsyncComponent(() => import('./components/AboutDialog.vue'))

const items = ref<TunnelItem[]>([])
const binary = ref<BinaryStatus | null>(null)
const message = ref('')
const messageKind = ref<'ok' | 'err' | 'hint'>('ok')
const busy = ref<Record<string, boolean>>({})
const formOpen = ref(false)
const editing = ref<TunnelItem | null>(null)
const logId = ref('')
const aboutOpen = ref(false)
const resetOpen = ref(false)
const resetting = ref(false)

// 顶栏副标题：先显示默认文案，后端拉取公告成功后替换
const DEFAULT_SUBTITLE = '快速把本地服务暴露到公网，小白的福音，开发者的调试利器'
const subtitle = ref(DEFAULT_SUBTITLE)
async function loadAnnouncement() {
  try {
    const res = await api.announcement()
    const text = res.text?.trim()
    if (text) subtitle.value = text
  } catch {
    // 拉取失败或超时保持默认文案
  }
}

// 内核更新弹窗状态
const updateOpen = ref(false)
const latestVersion = ref('')
const updateChecking = ref(false)

// 视图模式：list（列表） / card（卡片） / compact（极简），持久化到 localStorage
type ViewMode = 'list' | 'card' | 'compact'
const VIEW_KEY = 'cfqt.viewMode'
const VIEW_MODES: ViewMode[] = ['list', 'card', 'compact']
const storedView = localStorage.getItem(VIEW_KEY) as ViewMode | null
const viewMode = ref<ViewMode>(storedView && VIEW_MODES.includes(storedView) ? storedView : 'list')
watch(viewMode, (v) => localStorage.setItem(VIEW_KEY, v))

function cycleView() {
  const idx = VIEW_MODES.indexOf(viewMode.value)
  viewMode.value = VIEW_MODES[(idx + 1) % VIEW_MODES.length]
}

// 主题：dark（深色，默认） / light（浅色），同步到 <html data-theme> 并持久化
type Theme = 'dark' | 'light'
const THEME_KEY = 'cfqt.theme'
const theme = ref<Theme>(
  (localStorage.getItem(THEME_KEY) as Theme | null) === 'light' ? 'light' : 'dark',
)
function applyTheme(v: Theme) {
  if (v === 'light') document.documentElement.dataset.theme = 'light'
  else delete document.documentElement.dataset.theme
}
applyTheme(theme.value)
watch(theme, (v) => {
  applyTheme(v)
  localStorage.setItem(THEME_KEY, v)
})

let pollTimer: number | undefined
let polling = false
let etag = ''

// 轮询分级：过渡态（启动中/重连中/即将到期的自动重试/操作进行中）3 秒，稳定态 15 秒；
// 页面隐藏时完全暂停定时器，切回前台立即刷新一次并重新按当前状态安排下一次轮询
const FAST_POLL_MS = 3000
const SLOW_POLL_MS = 15000

// 首次/唯一隧道提示：创建成功且当前仅此一条时给出初始化提示，10 秒后消失

function notify(text: string, kind: 'ok' | 'err' | 'hint' = 'ok', duration = 5000) {
  message.value = text
  messageKind.value = kind
  if (text) {
    window.setTimeout(() => {
      if (message.value === text) message.value = ''
    }, duration)
  }
}

function notifyFirstTunnel() {
  notify('首次建立隧道需要初始化，请稍后或尝试刷新…', 'hint', 15000)
}

async function refresh() {
  try {
    const result = await api.list(etag)
    if (result.notModified) return // 数据无变化，跳过重渲染
    etag = result.etag
    items.value = result.items ?? []
    binary.value = result.binary
  } catch (e) {
    notify((e as Error).message, 'err')
  }
}

function hasTransientState(): boolean {
  if (Object.values(busy.value).some(Boolean)) return true
  const now = Date.now() / 1000
  return items.value.some(
    (i) =>
      i.state === 'starting' ||
      i.state === 'reconnecting' ||
      (i.nextRetryAt > 0 && i.nextRetryAt - now <= 10),
  )
}

function schedulePoll() {
  if (pollTimer !== undefined) {
    window.clearTimeout(pollTimer)
    pollTimer = undefined
  }
  if (!polling || document.hidden) return
  const delay = hasTransientState() ? FAST_POLL_MS : SLOW_POLL_MS
  pollTimer = window.setTimeout(async () => {
    pollTimer = undefined
    await refresh()
    schedulePoll()
  }, delay)
}

function startPolling() {
  polling = true
  schedulePoll()
}

function stopPolling() {
  polling = false
  if (pollTimer !== undefined) {
    window.clearTimeout(pollTimer)
    pollTimer = undefined
  }
}

function onVisibilityChange() {
  if (document.hidden) {
    // 页面隐藏：清掉定时器，避免后台无意义轮询
    if (pollTimer !== undefined) {
      window.clearTimeout(pollTimer)
      pollTimer = undefined
    }
    return
  }
  // 页面重新可见：立即刷新一次，再按最新状态重新安排轮询
  refresh().finally(schedulePoll)
}

// 统一处理返回结构：后端在“配置已保存但启动失败”时会同时返回 item 和 error
function applyResult(res: { item?: TunnelItem; error?: string }) {
  if (res.item) {
    const idx = items.value.findIndex((i) => i.id === res.item!.id)
    if (idx >= 0) items.value[idx] = res.item
    else items.value.push(res.item)
  }
  if (res.error) notify(res.error, 'err')
}

async function withBusy(id: string, fn: () => Promise<void>) {
  busy.value = { ...busy.value, [id]: true }
  try {
    await fn()
  } catch (e) {
    notify((e as Error).message, 'err')
  } finally {
    busy.value = { ...busy.value, [id]: false }
    // 操作完成后立即按最新状态重新安排轮询（例如刚启动进入过渡态时切回高频）
    schedulePoll()
  }
}

function openCreate() {
  editing.value = null
  formOpen.value = true
}

function openEdit(item: TunnelItem) {
  editing.value = item
  formOpen.value = true
}

function closeForm() {
  formOpen.value = false
  editing.value = null
}

async function submitForm(payload: TunnelPayload) {
  const id = editing.value?.id
  // 记录创建前是否为空列表：用于判断这是当前唯一一条隧道
  const wasEmpty = !id && items.value.length === 0
  await withBusy(id ?? 'new', async () => {
    // 后端保存后立刻返回（需要重启时在后台进行），这里直接关表单，条目以“启动中”呈现
    const res = id ? await api.update(id, payload) : await api.create(payload)
    formOpen.value = false
    editing.value = null
    applyResult(res)
    if (!res.error) {
      if (wasEmpty) {
        notifyFirstTunnel()
      } else {
        notify(id ? '已保存' : '已新增隧道')
      }
    }
    await refresh()
  })
}

async function start(item: TunnelItem) {
  await withBusy(item.id, async () => {
    applyResult(await api.start(item.id))
  })
}

async function stop(item: TunnelItem) {
  await withBusy(item.id, async () => {
    applyResult(await api.stop(item.id))
    notify('已停止')
  })
}

async function pause(item: TunnelItem) {
  await withBusy(item.id, async () => {
    applyResult(await api.pause(item.id))
    notify('已暂停')
  })
}

async function resume(item: TunnelItem) {
  await withBusy(item.id, async () => {
    applyResult(await api.resume(item.id))
    notify('已恢复')
  })
}

async function remove(item: TunnelItem) {
  await withBusy(item.id, async () => {
    await api.remove(item.id)
    items.value = items.value.filter((i) => i.id !== item.id)
    if (logId.value === item.id) logId.value = ''
    if (qrId.value === item.id) qrId.value = ''
    notify('已删除')
  })
}

// 公网地址二维码弹窗：按 id 关联实时条目，隧道地址变化时二维码同步刷新
const qrId = ref('')
const qrItem = computed<TunnelItem | null>(
  () => items.value.find((i) => i.id === qrId.value) ?? null,
)

const logItem = computed<TunnelItem | null>(
  () => items.value.find((i) => i.id === logId.value) ?? null,
)

// 内核更新中：禁用所有隧道操作，避免启动旧内核占用文件导致更新失败
const updating = computed(() => !!busy.value['binary'])

// 内核版本号：后端给出的是 `cloudflared --version` 原始输出
// （形如 "cloudflared version 2026.12.1 (built 2026-12-16-19:39 UTC)"），
// 仅用于顶栏展示，这里只取其中的数字版本号
const binaryVersion = computed(() => {
  const raw = binary.value?.version?.trim() ?? ''
  const matched = raw.match(/version\s+(\S+)/)
  return matched ? matched[1] : ''
})

// 卡片模式下 LogPanel 头部被 ModalShell 隐藏，通过 ref 拿它的创建于/复制状态放到弹窗头部
type LogPanelExpose = {
  copied: boolean
  copyTip: string
  copy: () => void
  hasLogs: boolean
  createdAtText: string
}
const logPanelRef = ref<LogPanelExpose | null>(null)

const logTitle = computed(() => (logItem.value ? `${logItem.value.name}` : '日志'))

async function download() {
  await withBusy('binary', async () => {
    binary.value = await api.downloadBinary()
    notify('cloudflared 已就绪')
  })
}

// 打开内核更新确认弹窗：先拉取最新版本号
async function openUpdate() {
  if (updateChecking.value) return
  updateChecking.value = true
  try {
    const res = await api.latestVersion()
    latestVersion.value = res.latest
    updateOpen.value = true
  } catch (e) {
    notify((e as Error).message || '获取最新版本失败', 'err')
  } finally {
    updateChecking.value = false
  }
}

// 确认更新内核
async function confirmUpdate() {
  updateOpen.value = false
  await withBusy('binary', async () => {
    // 更新期间二进制状态条会显示 "正在更新 Cloudflared 内核…" 及下载进度
    const res = await api.updateBinary()
    binary.value = res.binary
    if (res.updated) {
      notify('内核更新完成，隧道已重启')
    } else {
      notify('当前已是最新版本，无需更新')
    }
    await refresh()
  })
}

// 确认重置 SRV.US 域名：后端轮换 SSH 密钥并重启正在使用 SRV.US 的隧道
function cancelResetDomains() {
  if (!resetting.value) resetOpen.value = false
}

async function confirmResetDomains() {
  if (resetting.value) return
  resetting.value = true
  try {
    const res = await api.resetSrvusDomains()
    resetOpen.value = false
    if (res.failed > 0) {
      notify(
        `已重置 SRV.US 密钥，${res.restarted} 条隧道正在重启；${res.failed} 条隧道停止失败仍使用旧域名，请手动停止后重试`,
        'err',
        8000,
      )
    } else {
      notify(
        res.restarted > 0
          ? `已重置 SRV.US 密钥，${res.restarted} 条隧道正在重启并获取新域名`
          : '已重置 SRV.US 密钥，后续启动的隧道将使用新域名',
        'ok',
        8000,
      )
    }
    await refresh()
  } catch (e) {
    resetOpen.value = false
    notify((e as Error).message, 'err')
  } finally {
    resetting.value = false
  }
}

onMounted(() => {
  startPolling()
  refresh().finally(schedulePoll)
  loadAnnouncement()
  document.addEventListener('visibilitychange', onVisibilityChange)
})

onUnmounted(() => {
  stopPolling()
  document.removeEventListener('visibilitychange', onVisibilityChange)
})
</script>

<template>
  <div class="page">
    <header>
      <div>
        <h1>
          Cloudflare快捷隧道
          <span v-if="appVersion" class="ver">v{{ appVersion }}</span>
        </h1>
        <p class="sub" :title="subtitle">{{ subtitle }}</p>
      </div>
      <div class="ops">
        <button
          class="view-toggle"
          :title="viewMode === 'list' ? '切换到卡片视图' : viewMode === 'card' ? '切换到极简视图' : '切换到列表视图'"
          :aria-label="viewMode === 'list' ? '当前为列表视图，点击切换到卡片视图' : viewMode === 'card' ? '当前为卡片视图，点击切换到极简视图' : '当前为极简视图，点击切换到列表视图'"
          @click="cycleView"
        >
          <Icon :name="viewMode === 'list' ? 'view-list' : viewMode === 'card' ? 'view-grid' : 'view-compact'" />
        </button>
        <button
          class="view-toggle"
          :title="theme === 'dark' ? '切换到浅色模式' : '切换到深色模式'"
          :aria-label="theme === 'dark' ? '当前为深色模式，点击切换到浅色模式' : '当前为浅色模式，点击切换到深色模式'"
          @click="theme = theme === 'dark' ? 'light' : 'dark'"
        >
          <Icon :name="theme === 'dark' ? 'sun' : 'moon'" />
        </button>
        <button @click="aboutOpen = true">关于</button>
        <button class="primary" :disabled="busy['new'] || updating" @click="openCreate">新增隧道</button>
      </div>
    </header>

    <div v-if="message || binary" class="binary" :class="{ warn: !message && binary && !binary.ready, err: message && messageKind === 'err', hint: (message && messageKind === 'hint') || updating }">
      <span v-if="message && !updating">{{ message }}</span>
      <template v-else-if="binary">
        <span v-if="updating">
          正在更新 Cloudflared 内核…<template v-if="binary.downloading"> · {{ binary.message || '下载中' }} · {{ binary.progress }}%</template>
        </span>
        <span v-else-if="binary.ready">
          <button
            class="update-kernel"
            :disabled="busy['binary'] || updateChecking"
            @click="openUpdate"
          >更新内核</button>
          cloudflared 就绪<template v-if="binaryVersion"> · version {{ binaryVersion }}</template> （快捷隧道疑似政策收紧，若多次失败建议使用命名隧道）
        </span>
        <span v-else-if="binary.downloading">
          {{ binary.message || '正在下载 Cloudflared' }} · {{ binary.progress }}%
        </span>
        <span v-else>未找到 Cloudflared：{{ binary.message || binary.path }}</span>
        <button v-if="!binary.ready && !updating" :disabled="binary.downloading || busy['binary']" @click="download">
          立即下载
        </button>
      </template>
    </div>

    <TunnelForm
      v-if="formOpen && !editing"
      :editing="null"
      @submit="submitForm"
      @cancel="closeForm"
      @request-reset="resetOpen = true"
    />

    <div v-if="!items.length && !formOpen" class="empty">还没有隧道，点击“新增隧道”创建。</div>

    <!-- 列表视图：行内展开编辑表单和日志 -->
    <div v-else-if="items.length && viewMode === 'list'" class="list">
      <template v-for="item in items" :key="item.id">
        <TunnelForm
          v-if="editing && editing.id === item.id"
          :editing="editing"
          @submit="submitForm"
          @cancel="closeForm"
          @request-reset="resetOpen = true"
        />
        <TunnelRow
          v-else
          :item="item"
          :busy="!!busy[item.id] || updating"
          @start="start(item)"
          @stop="stop(item)"
          @pause="pause(item)"
          @resume="resume(item)"
          @edit="openEdit(item)"
          @remove="remove(item)"
          @logs="logId = logId === item.id ? '' : item.id"
          @qrcode="qrId = item.id"
        />
        <LogPanel v-if="logId === item.id" :item="item" @close="logId = ''" />
      </template>
    </div>

    <!-- 卡片视图：自适应网格；编辑表单与日志用全屏浮层承载 -->
    <div v-else-if="items.length && viewMode === 'card'" class="grid">
      <TunnelCard
        v-for="item in items"
        :key="item.id"
        :item="item"
        :busy="!!busy[item.id] || updating"
        @start="start(item)"
        @stop="stop(item)"
        @pause="pause(item)"
        @resume="resume(item)"
        @edit="openEdit(item)"
        @remove="remove(item)"
        @logs="logId = logId === item.id ? '' : item.id"
        @qrcode="qrId = item.id"
      />
    </div>

    <!-- 极简视图：更密的自适应网格，仅保留名称/状态与常用操作 -->
    <div v-else-if="items.length" class="compact-grid">
      <TunnelCompactCard
        v-for="item in items"
        :key="item.id"
        :item="item"
        :busy="!!busy[item.id] || updating"
        @start="start(item)"
        @stop="stop(item)"
        @pause="pause(item)"
        @resume="resume(item)"
        @qrcode="qrId = item.id"
      />
    </div>

    <ModalShell v-if="viewMode !== 'list' && editing" class="edit-modal" :title="'编辑隧道'" @close="closeForm">
      <TunnelForm
        :editing="editing"
        @submit="submitForm"
        @cancel="closeForm"
        @request-reset="resetOpen = true"
      />
    </ModalShell>
    <ModalShell
      v-if="viewMode !== 'list' && logId"
      class="log-modal"
      :title="logTitle"
      @close="logId = ''"
    >
      <template #title-extra>
        <span v-if="logPanelRef?.createdAtText" class="created">创建于：{{ logPanelRef.createdAtText }}</span>
      </template>
      <template #actions>
        <span v-if="logPanelRef?.copyTip" class="copy-tip">{{ logPanelRef.copyTip }}</span>
        <button
          class="icon-btn"
          :class="{ copied: logPanelRef?.copied }"
          :disabled="!logPanelRef?.hasLogs"
          :title="logPanelRef?.hasLogs ? '复制日志' : '暂无日志'"
          aria-label="复制日志"
          @click="logPanelRef?.copy()"
        ><Icon :name="logPanelRef?.copied ? 'check' : 'copy'" /></button>
      </template>
      <LogPanel v-if="logItem" ref="logPanelRef" :item="logItem" @close="logId = ''" />
    </ModalShell>

    <QrDialog v-if="qrItem && qrItem.url" :name="qrItem.name" :url="qrItem.url" @close="qrId = ''" />

    <AboutDialog v-if="aboutOpen" @close="aboutOpen = false" />

    <!-- SRV.US 域名重置确认弹窗 -->
    <ModalShell v-if="resetOpen" title="重置 SRV.US 域名" @close="cancelResetDomains">
      <div class="update-dialog">
        <div class="reset-desc">
          <p>通过重新生成SRV.US隧道共用的 SSH 密钥，重置现在的SRV.US快捷隧道</p>
          <p>正在运行或暂停的SRV.US隧道会自动重启并获取新域名，隧道配置与序号会保留。</p>
          <p>所有SRV.US的旧域名将立即失效且无法恢复，请及时更新已分享的链接。</p>
        </div>
        <div class="update-actions">
          <button :disabled="resetting" @click="cancelResetDomains">取消</button>
          <button class="confirm-danger" :disabled="resetting" @click="confirmResetDomains">
            {{ resetting ? '重置中…' : '确定重置' }}
          </button>
        </div>
      </div>
    </ModalShell>

    <!-- 内核更新确认弹窗 -->
    <ModalShell v-if="updateOpen" title="更新 Cloudflared 内核" @close="updateOpen = false">
      <div class="update-dialog">
        <p class="update-question">
          是否更新 Cloudflared 隧道内核到
          <strong class="update-version">{{ latestVersion }}</strong>
          版本？
        </p>
        <div class="update-warning">
          <strong>⚠ 注意事项</strong>
          <ul>
            <li>更新后，全部隧道将会重启。</li>
            <li>快捷隧道分配的域名地址将会发生变化。</li>
          </ul>
        </div>
        <div class="update-actions">
          <button class="primary" :disabled="busy['binary']" @click="confirmUpdate">
            {{ busy['binary'] ? '更新中…' : '确定' }}
          </button>
          <button :disabled="busy['binary']" @click="updateOpen = false">取消</button>
        </div>
      </div>
    </ModalShell>
  </div>
</template>

<style scoped>
.created {
  font-size: 12px;
  color: var(--muted);
  white-space: nowrap;
}

.copy-tip {
  font-size: 12px;
  color: var(--muted);
}

.icon-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 3px 8px;
}

.icon-btn svg {
  width: 15px;
  height: 15px;
  display: block;
}

.icon-btn.copied {
  background: var(--ok);
  border-color: var(--ok);
  color: var(--on-ok);
}

/* 编辑弹窗适当加宽，给地址栏和按钮留出空间 */
.edit-modal :deep(.box) {
  max-width: 860px;
}

/* 卡片/极简模式下日志弹窗与列表模式同宽 */
.log-modal :deep(.box) {
  max-width: 900px;
}

.page {
  max-width: 1320px;
  margin: 0 auto;
  padding: 24px 20px 48px;
}

header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
}

header > div:first-child {
  min-width: 0;
}

.ops {
  display: flex;
  gap: 10px;
  flex-shrink: 0;
}

h1 {
  margin: 0;
  font-size: 22px;
}

.ver {
  margin-left: 8px;
  font-size: 12px;
  font-weight: normal;
  color: var(--muted);
  vertical-align: middle;
}

.sub {
  margin: 4px 0 0;
  color: var(--muted);
  font-size: 13px;
}

.binary {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-top: 16px;
  padding: 10px 14px;
  background: var(--panel);
  border: 1px solid var(--border);
  border-left: 5px solid var(--ok);
  border-radius: 6px;
  color: var(--muted);
  font-size: 13px;
  box-shadow: var(--shadow-sm);
}

.binary.warn {
  border-left-color: var(--accent);
}

.binary.err {
  border-left-color: var(--err);
  color: var(--err-text);
}

/* 唯一隧道初始化提示：更大、加粗、亮黄色 */
.binary.hint {
  border-left-color: var(--accent);
  color: var(--accent);
  font-size: 15px;
  font-weight: 700;
}

/* 内核更新按钮：放在状态文字左侧 */
.update-kernel {
  padding: 2px 10px;
  margin-right: 8px;
  font-size: 12px;
  vertical-align: middle;
}

/* 重置 SRV.US 域名确认弹窗说明 */
.reset-desc {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 12px 14px;
  background: var(--panel-2);
  border: 1px solid var(--border);
  border-radius: 8px;
  color: var(--muted);
  font-size: 13px;
}

.reset-desc p {
  margin: 0;
  line-height: 1.6;
}

/* 内核更新确认弹窗 */
.update-dialog {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.update-question {
  margin: 0;
  font-size: 15px;
  line-height: 1.6;
}

.update-version {
  color: var(--accent);
  font-size: 16px;
}

.update-warning {
  padding: 12px 14px;
  background: var(--panel-2);
  border: 1px solid var(--border);
  border-radius: 8px;
  color: var(--muted);
  font-size: 13px;
}

.update-warning strong {
  color: var(--accent);
  display: block;
  margin-bottom: 6px;
}

.update-warning ul {
  margin: 0;
  padding-left: 20px;
}

.update-warning li {
  margin: 4px 0;
}

.update-actions {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
}

.list {
  margin-top: 16px;
  display: flex;
  flex-direction: column;
  gap: 10px;
}

/* 行内编辑表单和日志面板的间距由列表的 gap 控制 */
.list :deep(form.card),
.list :deep(.panel) {
  margin-top: 0;
}

/* 卡片视图：自适应网格。1320px 容器一行 4 列（300px × 4 + 14 × 3 = 1242） */
.grid {
  margin-top: 16px;
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(300px, 1fr));
  gap: 14px;
  align-items: stretch;
}

.grid > :deep(.card) {
  height: 100%;
}

/* 极简视图：自适应网格，按可用宽度自动增减列（1320px 容器最多 4 列，每列至少 300px） */
.compact-grid {
  margin-top: 16px;
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(300px, 1fr));
  gap: 8px;
}

@media (max-width: 520px) {
  .grid,
  .compact-grid {
    grid-template-columns: 1fr;
  }
}

.view-toggle {
  min-width: 56px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 6px 12px;
}

.view-toggle svg {
  width: 18px;
  height: 18px;
}

.empty {
  margin-top: 40px;
  text-align: center;
  color: var(--muted);
}

@media (max-width: 720px) {
  .page {
    padding: 16px 14px 40px;
  }

  header {
    flex-direction: column;
    align-items: stretch;
  }

  .ops button {
    flex: 1;
  }

  .binary {
    flex-direction: column;
    align-items: stretch;
    gap: 8px;
  }
}
</style>
