<!--
  ServerTerminal.vue — AI 运维终端(独立全屏页;对标阿里云 Cloud Shell + 运维助手)。

  左终端 / 右 AI 助手双栏(shell 外全屏,需鉴权,进出经路由 /servers/:id/terminal?container=&shell=)。
  · 终端复用 ContainerTerminal 的 xterm + WebSocket(openContainerTerminal:WS ↔ SSH → docker exec)。
  · 补齐**完整终端交互**(原弹窗缺口):选中即复制、⌘/Ctrl+C(有选区复制 / 无选区 SIGINT)、
    ⌘/Ctrl+V·Ctrl+Shift+V 粘贴、右键菜单(复制 / 粘贴 / 全选 / 清屏)、选区高亮对齐主题。
  · 右栏复用现有 AI 运维会话，选区先本地脱敏再显式引用；工具操作沿用既有审批。

  设计照 demos/ai-terminal-demo.html:Mission-control / 工程师驾驶舱,cyan=智能、JetBrains Mono 主角、
  氛围辉光 + 栅格、设计过的 hover/focus/active。安全上下文(localhost/https)才有剪贴板,失败优雅降级。
-->
<script setup lang="ts">
import { ref, shallowRef, computed, watch, onMounted, onBeforeUnmount, nextTick, reactive } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute, useRouter } from 'vue-router'
import { setDocumentTitle } from '../router'
import { usePermissionStore } from '../stores/permissions'
import { useSessionStore } from '../stores/session'
import {
  listServers,
  openServerTerminal,
  openContainerTerminal,
  type Server,
  type TerminalConnection,
  type TerminalHandlers,
  type TerminalShell,
} from '../api/servers'
import AiOpsPanel from '../components/ops/AiOpsPanel.vue'
import CopyTextDialog from '../components/ops/CopyTextDialog.vue'
import { copyText } from '../utils/clipboard'
import { completeCommand, previewTerminal, type TerminalPreview } from '../api/aiOps'
import { onOpsAuthReset, opsAuthEpoch } from '../utils/opsAuth'
import { utf8Bytes } from '../api/opsChat'
import TerminalReviewDialog from '../components/ops/TerminalReviewDialog.vue'

import type { Terminal as XTerm } from '@xterm/xterm'
import type { FitAddon as XFitAddon } from '@xterm/addon-fit'

const { t: tg } = useI18n()
const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const permissions = usePermissionStore()
const team = computed(() => session.user?.multiTenant ? permissions.activeTeam : '')
const canConnect = computed(() => !!session.user && !session.user.mustChangePassword &&
  !session.isNetworkError && (!session.user.multiTenant || !!team.value))

const serverId = computed(() => String(route.params.id ?? ''))
const allowedShells: TerminalShell[] = ['/bin/sh', '/bin/bash', '/bin/ash', '/bin/zsh', 'sh', 'bash']

// 容器目标:带 ?container=<名/ID> 时,终端直接 `docker exec -it` 进该容器;否则连主机 shell。
// 从「容器」页点行内「终端」即带此参数过来。空串 = 主机 shell 模式。
const containerName = computed(() => String(route.query.container ?? '').trim())
// 容器短 ID(展示用,由「容器」页一并带过来);docker exec 用名字即可,ID 仅用于显示区分。
const containerId = computed(() => String(route.query.cid ?? '').trim())
const isContainer = computed(() => containerName.value !== '')
// 容器人读标签:有 ID 则「redis · b2d5b2c20e9a」,否则仅名字。
const containerLabel = computed(() =>
  containerId.value ? `${containerName.value} · ${containerId.value}` : containerName.value,
)

// ─── session controls(顶栏会话段) ───────────────────────────────────────────────
// 终端目标 = 服务器**主机 shell**(SSH 直起登录 shell),或 ?container= 指定的**容器内 shell**。
const server = ref<Server | null>(null)
const shell = ref<TerminalShell>(
  allowedShells.includes(route.query.shell as TerminalShell) ? (route.query.shell as TerminalShell) : '/bin/sh',
)

type ConnState = 'idle' | 'connecting' | 'connected' | 'closed' | 'error'
const terminalTransport = ref<'websocket' | 'http'>('websocket')
const connState = ref<ConnState>('idle')
const statusMsg = ref('')
const latencyMs = ref<number | null>(null)

const hostLabel = computed(() =>
  server.value ? `${server.value.user}@${server.value.host}:${server.value.port}` : serverId.value,
)
const serverName = computed(() => server.value?.name ?? tg('serverTerminal.serverFallback'))

// 标签页标题随服务器名 + 连接状态细化(终端常在新标签页打开:多开时一眼区分是哪台机,
// 且后台挂着的 tab 掉线时标题前缀能直接看出来,不用切过去)。router 的 afterEach 先兜底
// 成「运维终端」,这里在服务器名 / 连接态变化时覆写。
watch(
  [serverName, connState],
  ([name, st]) => {
    const prefix = st === 'connected' ? '' : st === 'connecting' ? tg('serverTerminal.titleConnecting') : tg('serverTerminal.titleDisconnected')
    const scope = isContainer.value ? `${containerName.value} · ` : ''
    setDocumentTitle(`${prefix}${scope}${name} · ${tg('serverTerminal.titleSuffix')}`)
  },
  { immediate: true },
)

const aiContext = computed(() => ({
  os: 'linux',
  shell: shell.value,
  container: isContainer.value ? containerName.value : tg('serverTerminal.hostMachine'),
}))

// ─── AI 助手折叠态 ────────────────────────────────────────────────────────────────
// 终端是主角,AI 助手是辅助:默认收起让终端占满,点右侧「✦ AI 助手」一键滑出侧栏。
// 记忆上次开合(localStorage);切换后 refit 让 xterm 适配新宽度。
const AI_OPEN_KEY = 'pw-terminal-ai-open'
function readAiOpen(): boolean {
  try {
    return localStorage.getItem(AI_OPEN_KEY) === '1'
  } catch {
    return false
  }
}
const aiOpen = ref(readAiOpen())
const aiPanel = ref<InstanceType<typeof AiOpsPanel> | null>(null)
function setAiOpen(open: boolean): void {
  aiOpen.value = open
  try {
    localStorage.setItem(AI_OPEN_KEY, open ? '1' : '0')
  } catch {
    /* 隐私模式 / 配额:退化为仅内存态 */
  }
  // 宽度变了,等布局稳定后让终端重新 fit。
  void nextTick(() => refit())
}
async function toggleAi(): Promise<void> {
  if (aiOpen.value) {
    await aiPanel.value?.close()
  } else {
    setAiOpen(true)
  }
}

// ─── P2 智能补全:输入上方建议条 + Tab 接受 ─────────────────────────────────────────
// 终端是裸 PTY,无现成「当前输入行」模型 —— 用 onData 跟踪用户键入(printable/退格/Enter/
// Ctrl-C 重置)近似维护 lineBuffer；自动补全仅用本地字典，模型请求必须逐次预览确认。
// 建议以「建议条」形式悬于输入上方(不动终端显示,稳健),Tab 接受发后缀到 PTY,Esc 忽略。
const COMPLETE_KEY = 'pw-terminal-complete'
function readComplete(): boolean {
  try {
    return localStorage.getItem(COMPLETE_KEY) !== '0' // 默认开
  } catch {
    return true
  }
}
const completeEnabled = ref(readComplete())
function toggleComplete(): void {
  completeEnabled.value = !completeEnabled.value
  try {
    localStorage.setItem(COMPLETE_KEY, completeEnabled.value ? '1' : '0')
  } catch {
    /* ignore */
  }
  if (!completeEnabled.value) clearSuggestion()
}

const sensitive = ref(false)
const connectionEpoch = ref(0)
let disposed = false
let actionSeq = 0
const targetKey = computed(() =>
  JSON.stringify([
    serverId.value,
    team.value,
    session.user,
    session.isNetworkError,
    containerName.value,
    containerId.value,
    shell.value,
  ]),
)
const sourceBinding = computed(
  () => `${targetKey.value}:${connectionEpoch.value}:${sensitive.value}`,
)
const sourceLabel = computed(
  () =>
    `${serverName.value} · ${containerLabel.value || tg('serverTerminal.hostShell')} · ${shell.value}`,
)
interface Review {
  kind: 'paste' | 'model' | 'selection'
  text: string
  raw?: string
  source: string
  binding: string
  auth: number
  values?: string[]
  provider?: TerminalPreview['provider']
  chatBinding?: string
  busy: boolean
  seq: number
}
const review = shallowRef<Review | null>(null)
const reviewBusy = ref(false)
let lineBuffer = ''

const suggestionVersion = ref(0)
const suggestion = ref('') // 补全后的完整命令(以 lineBuffer 开头);空=无建议
const suggestionSuffix = computed(() =>
  suggestion.value.startsWith(lineBuffer) ? suggestion.value.slice(lineBuffer.length) : '',
)
let completeTimer: number | null = null
let completeAbort: AbortController | null = null

// 光标像素坐标(把内联 ghost 叠层钉到光标格,像 IDE/zsh 接着打的字)。
const caret = ref<{ left: number; top: number; cellH: number } | null>(null)
function updateCaret(): void {
  const t = term.value
  const host = termHost.value
  if (!t || !host) {
    caret.value = null
    return
  }
  const screen = host.querySelector('.xterm-screen') as HTMLElement | null
  const rect = (screen ?? host).getBoundingClientRect()
  const cols = t.cols || 80
  const rows = t.rows || 24
  const cellW = rect.width / cols
  const cellH = rect.height / rows
  const buf = t.buffer.active
  caret.value = {
    left: rect.left + buf.cursorX * cellW,
    top: rect.top + buf.cursorY * cellH,
    cellH,
  }
}
function showSuggestion(full: string): void {
  if (!full.startsWith(lineBuffer) || full === lineBuffer) return
  suggestionVersion.value++
  suggestion.value = full
  updateCaret()
}

// 本地常用运维命令字典(即时兜底 + AI 未配时仍可用)。
const COMMON_COMMANDS = [
  'ls -la', 'ls -lah', 'cd ..', 'df -h', 'du -sh *', 'du -ah . | sort -rh | head -20',
  'ps aux', 'ps aux --sort=-%mem | head', 'top -b -n1 | head -20', 'free -m',
  'tail -f ', 'cat ', 'grep -rn ', 'find . -name ', 'mkdir -p ', 'rm -rf ',
  'docker ps', 'docker ps -a', 'docker logs -f ', 'docker exec -it ',
  'systemctl status ', 'systemctl restart ', 'journalctl -u ',
  'netstat -tlnp', 'ss -tlnp', 'lsof -i :', 'curl -sS ',
  'kubectl get pods', 'kubectl logs -f ', 'uname -a', 'whoami', 'env',
]
function localComplete(partial: string): string {
  return COMMON_COMMANDS.find((c) => c.startsWith(partial) && c !== partial) ?? ''
}

function clearSuggestion(): void {
  suggestionVersion.value++
  suggestion.value = ''
  caret.value = null
  completeAbort?.abort()
  completeAbort = null
}

// 全屏 TUI 程序(vim/top/less 等)会切到备用屏缓冲;此时不做命令补全(否则在 vim 里
// 弹 shell 命令灰字就错了)。仅在普通 shell(normal buffer)给补全。
function inAltScreen(): boolean {
  return term.value?.buffer.active.type === 'alternate'
}

function scheduleComplete(): void {
  if (completeTimer) window.clearTimeout(completeTimer)
  if (!completeEnabled.value || sensitive.value) return
  if (inAltScreen()) {
    clearSuggestion()
    return
  }
  const snapshot = lineBuffer
  completeTimer = window.setTimeout(() => {
    completeTimer = null
    void fetchSuggestion(snapshot)
  }, 450)
}

async function fetchSuggestion(partial: string): Promise<void> {
  if (!completeEnabled.value || sensitive.value || connState.value !== 'connected' || inAltScreen()) {
    clearSuggestion()
    return
  }
  if (partial !== lineBuffer || partial.trim().length < 2) {
    clearSuggestion()
    return
  }
  // 即时本地兜底。
  const local = localComplete(partial)
  if (local) showSuggestion(local)

}

function acceptSuggestion(event?: MouseEvent): void {
  if (disposed || review.value || reviewBusy.value) return
  if (event && (event.currentTarget as HTMLElement | null)?.dataset.suggestionVersion !== String(suggestionVersion.value)) return
  const suffix = suggestionSuffix.value
  if (!suffix || sensitive.value || connState.value !== 'connected' || inAltScreen() || /[\x00-\x1f\x7f-\x9f\u2028\u2029]/u.test(suffix)) return
  conn.value?.send(suffix)
  lineBuffer = suggestion.value
  clearSuggestion()
  term.value?.focus()
}

// onData 跟踪输入行 + 转发到 PTY。
let pasting = false
function onTermData(data: string): void {
  if (connState.value !== 'connected' || disposed || review.value) return
  conn.value?.send(data)
  clearSuggestion()
  if (pasting || sensitive.value || inAltScreen()) {
    lineBuffer = ''
    return
  }
  if (data === '\x7f' || data === '\b') lineBuffer = lineBuffer.slice(0, -1)
  else if (
    !/[\x00-\x1f\x7f-\x9f\u2028\u2029]/u.test(data) &&
    utf8Bytes(lineBuffer + data) <= 1024
  )
    lineBuffer += data
  else lineBuffer = ''
  scheduleComplete()
}
function cancelReview(): void {
  if (completeTimer !== null) window.clearTimeout(completeTimer)
  completeTimer = null
  actionSeq++
  review.value = null
  reviewBusy.value = false
  completeAbort?.abort()
  completeAbort = null
}
function invalidateInput(): void {
  cancelReview()
  lineBuffer = ''
  clearSuggestion()
  manualCopyText.value = null
  if (completeTimer) window.clearTimeout(completeTimer)
}
function toggleSensitive(): void {
  sensitive.value = !sensitive.value
  invalidateInput()
}
function validReview(value: Review): boolean {
  return (
    !disposed &&
    value.binding === sourceBinding.value &&
    value.auth === opsAuthEpoch() &&
    connState.value === 'connected'
  )
}
function currentOperation(binding: string, auth: number, seq: number): boolean {
  return (
    !disposed &&
    binding === sourceBinding.value &&
    auth === opsAuthEpoch() &&
    seq === actionSeq &&
    connState.value === 'connected' &&
    !sensitive.value
  )
}
function showPaste(
  text: string,
  binding = sourceBinding.value,
  auth = opsAuthEpoch(),
): void {
  if (
    disposed ||
    binding !== sourceBinding.value ||
    auth !== opsAuthEpoch() ||
    connState.value !== 'connected' ||
    !text
  )
    return
  if (utf8Bytes(text) > 65536) {
    flashToast('paste', tg('serverTerminal.contentTooLarge'))
    return
  }
  cancelReview()
  lineBuffer = ''
  clearSuggestion()
  if (/[\x00-\x1f\x7f-\x9f\u2028\u2029]/u.test(text)) {
    review.value = {
      kind: 'paste',
      raw: text,
      text: text.replace(
        /[\x00-\x08\x0b\x0c\x0e-\x1f\x7f-\x9f]/gu,
        (c) => `⟦0x${c.charCodeAt(0).toString(16).padStart(2, '0')}⟧`,
      ),
      source: sourceLabel.value,
      binding,
      auth,
      busy: false,
      seq: actionSeq,
    }
  } else pasteText(text)
}
function pasteText(text: string): void {
  if (connState.value !== 'connected') return
  lineBuffer = ''
  clearSuggestion()
  pasting = true
  try {
    term.value?.paste(text)
  } finally {
    pasting = false
  }
}
function nativePaste(event: ClipboardEvent): void {
  event.preventDefault()
  event.stopImmediatePropagation()
  showPaste(event.clipboardData?.getData('text/plain') ?? '')
}
async function openReview(kind: 'model' | 'selection'): Promise<void> {
  if (
    sensitive.value ||
    connState.value !== 'connected' ||
    (kind === 'model' && inAltScreen())
  )
    return
  const text =
    kind === 'model' ? lineBuffer : (term.value?.getSelection() ?? '')
  if (!text.trim()) {
    flashToast('copy', tg('serverTerminal.selectOutput'))
    return
  }
  if (utf8Bytes(text) > (kind === 'model' ? 1024 : 8192)) {
    flashToast('copy', tg('serverTerminal.contentTooLarge'))
    return
  }
  if (kind === 'model' && /[\x00-\x1f\x7f-\x9f\u2028\u2029]/u.test(text)) return
  cancelReview()
  clearSuggestion()
  const seq = actionSeq,
    binding = sourceBinding.value,
    auth = opsAuthEpoch()
  const values = [
    text,
    serverId.value,
    containerName.value,
    containerId.value,
    shell.value,
    new Date().toISOString(),
    serverName.value,
  ]
  let chatBinding: string | undefined
  if (kind === 'selection') {
    setAiOpen(true)
    reviewBusy.value = true
    await nextTick()
    if (!currentOperation(binding, auth, seq)) return
    chatBinding =
      (await aiPanel.value?.prepareTerminal(binding, auth)) ?? undefined
    if (!currentOperation(binding, auth, seq)) return
    if (!chatBinding) {
      reviewBusy.value = false
      flashToast('copy', tg('serverTerminal.assistantNotReady'))
      return
    }
  }
  completeAbort = new AbortController()
  reviewBusy.value = true
  try {
    const result = await previewTerminal(values, completeAbort.signal)
    if (
      !currentOperation(binding, auth, seq) ||
      (kind === 'model' && text !== lineBuffer)
    )
      return
    if (kind === 'model' && result.values[0] !== text) {
      flashToast('copy', tg('serverTerminal.sensitiveRejected'))
      return
    }
    if (kind === 'model' && !result.provider.configHash) {
      flashToast('copy', tg('serverTerminal.modelUnavailable'))
      return
    }
    review.value = {
      kind,
      text: result.values[0] ?? '',
      values: result.values,
      provider: result.provider,
      source: [
        `${result.values[6] ?? result.values[1]} (${result.values[1]})`,
        result.values[2] || tg('serverTerminal.hostShell'),
        result.values[4],
        result.values[5],
      ].join(' · '),
      binding,
      auth,
      busy: false,
      seq,
      chatBinding,
    }
  } catch {
    if (currentOperation(binding, auth, seq))
      flashToast('copy', tg('serverTerminal.reviewFailed'))
  } finally {
    if (seq === actionSeq) reviewBusy.value = false
  }
}
async function confirmReview(): Promise<void> {
  const value = review.value
  if (!value || value.busy) return
  if (!validReview(value)) {
    cancelReview()
    return
  }
  if (value.kind === 'paste') {
    cancelReview()
    pasteText(value.raw ?? '')
    return
  }
  if (sensitive.value) {
    cancelReview()
    return
  }
  value.busy = true
  reviewBusy.value = true
  const seq = value.seq
  try {
    if (value.kind === 'model') {
      if (value.text !== lineBuffer || inAltScreen()) {
        cancelReview()
        return
      }
      const result = await completeCommand(
        value.text,
        { os: 'linux', shell: value.values?.[4], container: value.values?.[2] },
        value.provider!,
        completeAbort?.signal,
      )
      if (
        review.value === value &&
        currentOperation(value.binding, value.auth, seq) &&
        value.text === lineBuffer &&
        !inAltScreen() &&
        result.available &&
        result.completion.startsWith(lineBuffer) &&
        !/[\x00-\x1f\x7f-\x9f\u2028\u2029]/u.test(result.completion)
      ) {
        cancelReview()
        showSuggestion(result.completion)
      }
    } else {
      if (
        !value.chatBinding ||
        value.chatBinding !== aiPanel.value?.terminalTarget()
      ) {
        cancelReview()
        return
      }
      const result = await previewTerminal(
        [value.text, ...(value.values ?? []).slice(1)],
        completeAbort?.signal,
      )
      if (
        review.value !== value ||
        !currentOperation(value.binding, value.auth, seq) ||
        value.chatBinding !== aiPanel.value?.terminalTarget()
      )
        return
      if (result.values[0] !== value.text) {
        value.text = result.values[0] ?? ''
        flashToast('copy', tg('serverTerminal.redactedAgain'))
        return
      }
      const text = `${tg('serverTerminal.referenceSource')}: ${value.source}\n${tg('serverTerminal.referenceUntrusted')}\n${JSON.stringify({ terminalSelection: result.values[0] })}`
      if (aiPanel.value?.attachTerminal(text, value.chatBinding)) {
        cancelReview()
      } else flashToast('copy', tg('serverTerminal.contentTooLarge'))
    }
  } catch {
    if (review.value === value && validReview(value))
      flashToast('copy', tg('serverTerminal.reviewFailed'))
    cancelReview()
  } finally {
    value.busy = false
    if (seq === actionSeq) reviewBusy.value = false
  }
}
const reviewTitle = computed(() =>
  tg(
    'serverTerminal.' +
      (review.value?.kind === 'paste'
        ? 'pasteReview'
        : review.value?.kind === 'model'
          ? 'modelReview'
          : 'selectionReview'),
  ),
)
const reviewNotice = computed(() =>
  review.value?.kind === 'paste'
    ? tg('serverTerminal.pasteNotice', {
        n: (review.value.raw ?? '').split(/\r\n|\r|\n/u).length,
      })
    : review.value?.kind === 'model'
      ? tg('serverTerminal.modelNotice', {
          provider: review.value.provider?.provider,
          model: review.value.provider?.model,
        })
      : tg('serverTerminal.selectionNotice'),
)
const unAuth = onOpsAuthReset(() => {
  disconnect()
  invalidateInput()
})
watch(
  [targetKey],
  () => {
    disconnect()
    term.value?.reset()
    server.value = null
    void loadServer()
  },
  { flush: 'sync' },
)
watch(
  () => aiOpen.value,
  (open) => {
    if (!open && review.value?.kind === 'selection') cancelReview()
  },
)

// ─── xterm + ws wiring(复用 ContainerTerminal 思路) ─────────────────────────────
const termHost = ref<HTMLElement | null>(null)
const term = shallowRef<XTerm | null>(null)
const fitAddon = shallowRef<XFitAddon | null>(null)
const conn = shallowRef<TerminalConnection | null>(null)
let resizeObserver: ResizeObserver | null = null

/** 剪贴板是否可用(安全上下文:localhost / https)。 */
const clipboardOK = typeof navigator !== 'undefined' && !!navigator.clipboard && window.isSecureContext

// 终端字体常量:xterm 渲染在 canvas 上,CSS var() 无法解析 → 必须用字面字体栈。
// 同一份值复用于 document.fonts.load(预热)与 .caret-ghost(行内补全)。
const TERM_FONT_SIZE = 13
const TERM_FONT_FAMILY = '"JetBrains Mono", ui-monospace, "SF Mono", Menlo, Consolas, monospace'

async function ensureTerm(): Promise<XTerm> {
  if (term.value) return term.value
  const [{ Terminal }, { FitAddon }] = await Promise.all([import('@xterm/xterm'), import('@xterm/addon-fit')])
  await import('@xterm/xterm/css/xterm.css')

  const t = new Terminal({
    cursorBlink: true,
    fontFamily: TERM_FONT_FAMILY,
    fontSize: TERM_FONT_SIZE,
    lineHeight: 1.15,
    letterSpacing: 0,
    convertEol: false,
    scrollback: 8000,
    theme: {
      background: '#08080b',
      foreground: '#e6e6ea',
      cursor: '#7fe3f0',
      // 选区高亮对齐主题(cyan,与命令卡 / 智能强调同源)。
      selectionBackground: 'rgba(120, 225, 240, 0.30)',
      selectionForeground: '#d6f6fb',
    },
  })
  const fit = new FitAddon()
  t.loadAddon(fit)

  // 键盘:⌘/Ctrl+C(有选区复制 / 无选区透传 SIGINT)、Ctrl+Shift+C 复制、
  // ⌘/Ctrl+V·Ctrl+Shift+V 粘贴。返回 false = 吞掉不发 PTY;true = 交终端处理。
  t.attachCustomKeyEventHandler((e: KeyboardEvent): boolean => {
    if (e.type !== 'keydown') return true
    // Tab 接受当前本地或已确认模型建议；无建议时透传给 Shell。
    // 必须 preventDefault,否则浏览器原生 Tab 会把焦点移走(终端失焦,光标变空心)。
    if (e.key === 'Tab' && !e.metaKey && !e.ctrlKey && !e.altKey && suggestionSuffix.value) {
      e.preventDefault()
      acceptSuggestion()
      return false
    }
    // Esc:有建议时仅忽略建议(吞掉);无建议则透传(vi 模式等)。
    if (e.key === 'Escape' && suggestion.value) {
      e.preventDefault()
      clearSuggestion()
      return false
    }
    const mod = e.metaKey || e.ctrlKey
    const key = e.key.toLowerCase()
    if (mod && key === 'c') {
      if (e.shiftKey) {
        void copySelection()
        return false
      }
      if (t.hasSelection()) {
        void copySelection()
        return false
      }
      // 无选区:仅 Ctrl(非 Cmd)透传 ^C(SIGINT);Cmd+C 无选区什么也不做。
      if (e.ctrlKey && !e.metaKey) {
        flashToast('sig', tg('serverTerminal.toastSigintMsg'), tg('serverTerminal.toastSigintSub'))
        return true
      }
      return false
    }
    if (mod && key === 'v') {
      return false
    }
    return true
  })

  // xterm 在 canvas 上一次性测量单元格尺寸;JetBrains Mono 由 @fontsource 异步(font-display:
  // swap)加载,若 open() 时字体未就绪会按 fallback(偏窄/偏矮)测量、算出偏多的行数,字体到位
  // 后单元格变高 → 末行溢出到底部状态栏后面被挡。故先等该等宽字体真正加载完再 open + fit,
  // 保证首测就用正确字体度量。本地 woff2,通常已缓存、瞬时 resolve。
  if (typeof document !== 'undefined' && document.fonts?.load) {
    try {
      await document.fonts.load(`${TERM_FONT_SIZE}px "JetBrains Mono"`)
    } catch {
      /* 字体加载失败则退回 fallback 度量,不阻塞终端 */
    }
  }
  await nextTick()
  if(disposed){t.dispose();return t}
  if(term.value){t.dispose();return term.value}
  // term.value / fitAddon.value 先就位,好让 refit() 在 open 后立即可用。
  term.value = t
  fitAddon.value = fit
  if (termHost.value) {
    t.open(termHost.value)
    refit()
    // 兜底:字体即便已 load,canvas 字符图集仍可能缓存了首次 fallback 测量。改一下 fontSize
    // 触发 xterm 重新测量单元格,再 refit 校正行数(双写确保值变化被监听到)。
    if (typeof document !== 'undefined' && document.fonts?.ready) {
      void document.fonts.ready.then(() => {
        try {
          t.options.fontSize = TERM_FONT_SIZE + 1
          t.options.fontSize = TERM_FONT_SIZE
          refit()
        } catch {
          /* host 尚未布局完成,忽略 */
        }
      })
    }
  }
  // 键入 → 跟踪输入行(智能补全)+ 转发到容器 stdin。
  t.onData(onTermData)

  return t
}

/**
 * 适配终端尺寸。FitAddon 按「容器高 ÷ 单元格高」算行数,但单元格高的度量(canvas 字体测量 +
 * sub-pixel 取整)偶尔偏小,会多算半行~一行 —— 多出来的末行 .xterm-screen 溢出 .term-host 底边,
 * 落到下方状态栏(.term-status)后面被遮住一半。FitAddon 自身不感知这点。
 * 故 fit 之后再按真实渲染几何兜底:若 .xterm-screen 底边超出 host 内容区(host 底边 − padding-bottom),
 * 逐行 resize 收敛,直到终端完全容纳在自己的容器里、绝不与状态栏重叠。
 */
function refit(): void {
  const fit = fitAddon.value
  const t = term.value
  const host = termHost.value
  if (!fit || !t || !host) return
  const bounds = host.getBoundingClientRect()
  if (!host.isConnected || bounds.width <= 0 || bounds.height <= 0) return
  try {
    fit.fit()
    const screen = host.querySelector('.xterm-screen') as HTMLElement | null
    if (screen) {
      const padBottom = parseFloat(getComputedStyle(host).paddingBottom) || 0
      let guard = 4
      while (guard-- > 0 && t.rows > 1) {
        const limit = host.getBoundingClientRect().bottom - padBottom
        if (screen.getBoundingClientRect().bottom <= limit + 0.5) break
        t.resize(t.cols, t.rows - 1)
      }
    }
    conn.value?.resize(t.cols, t.rows)
  } catch {
    /* host not laid out yet */
  }
}

/**
 * 连接成功后注入的提示符美化脚本(随 onOpen 发到 PTY)。
 * 远端 shell 的 PS1(默认 `sh-5.1#`)是原样字节,前端无法重新着色 —— 只能让 shell 自己发
 * 带 ANSI 的提示符。这里把 PS1 换成 `[user@host dir]$`:方括号包裹 + 主题青色(与光标/选区
 * 同源),末尾重置颜色,使随后键入的命令保持默认色,提示符与命令/输出一眼可分。
 *   · `\[ \]` 是 bash readline 的非打印标记(正确计算行宽),故仅在 bash 下设置;
 *     dash/zsh 等不支持会显示成乱码,因此用 $BASH_VERSION 守卫,非 bash 保持原样只 clear。
 *   · 颜色 38;2;127;227;240 = #7fe3f0,与终端 cursor / selection 的青色一致。
 */
function promptInitScript(): string {
  const ps1 = "\\[\\e[38;2;127;227;240m\\][\\u@\\h \\W]\\$\\[\\e[0m\\] "
  return `if [ -n "$BASH_VERSION" ]; then export PS1='${ps1}'; fi; clear\n`
}

async function connect(): Promise<void> {
  if (!canConnect.value) return
  disconnect()
  terminalTransport.value = 'websocket'

  const epoch=connectionEpoch.value, binding=targetKey.value, auth=opsAuthEpoch()
  const t = await ensureTerm()
  const current=()=>!disposed && epoch===connectionEpoch.value && binding===targetKey.value && auth===opsAuthEpoch()
  if(!current()) return
  // reset() 而非 clear():clear 会保留当前 prompt 行,重连时新会话 prompt 接在旧
  // 「sh-5.1# 」后面叠成「sh-5.1# sh-5.1# …」;reset 彻底清空缓冲区+光标归位。
  t.reset()
  t.focus()
  connState.value = 'connecting'
  statusMsg.value = isContainer.value
    ? tg('serverTerminal.enteringContainer', { name: containerName.value, host: hostLabel.value })
    : tg('serverTerminal.connectingHost', { host: hostLabel.value })
  const startedAt = performance.now()

  const handlers: TerminalHandlers = {
      onTransport(transport) { if(current()) terminalTransport.value = transport },
      onOpen() {
        if(!current()) return
        connState.value = 'connected'
        statusMsg.value = ''
        latencyMs.value = Math.round(performance.now() - startedAt)
        refit()
        t.focus()
        // 注入更易读的提示符:[user@host dir]$ 形式 + 主题青色,与命令/输出区分。
        conn.value?.send(promptInitScript())
      },
      onData(chunk) {
        if(!current()) return Promise.resolve()
        return new Promise<void>(resolve => t.write(chunk, () => {
          if(current() && inAltScreen()){lineBuffer='';clearSuggestion();if(review.value?.kind==='model')cancelReview()}
          resolve()
        }))
      },
      onClose(reason) {
        if(!current()) return
        connectionEpoch.value++;invalidateInput()
        conn.value=null
        if (connState.value === 'connecting') {
          connState.value = 'error'
          statusMsg.value = reason || tg('serverTerminal.connectFailedDetail')
        } else {
          connState.value = 'closed'
          statusMsg.value = reason || tg('serverTerminal.sessionEnded')
        }
        t.write('\r\n\x1b[2m── ' + (statusMsg.value || tg('serverTerminal.sessionEndedShort')) + ' ──\x1b[0m\r\n')
      },
  }

  // 容器模式 → docker exec -it <容器> <shell>;否则主机登录 shell。
  conn.value = isContainer.value
    ? openContainerTerminal(serverId.value, containerName.value, handlers, shell.value, team.value || undefined)
    : openServerTerminal(serverId.value, handlers, shell.value, team.value || undefined)

  if (!resizeObserver && termHost.value) {
    resizeObserver = new ResizeObserver(() => refit())
    resizeObserver.observe(termHost.value)
  }
}

function disconnect(): void {
  connectionEpoch.value++;invalidateInput()
  const previous=conn.value
  conn.value=null
  previous?.close()
  lineBuffer = ''
  clearSuggestion()
  if (connState.value === 'connected' || connState.value === 'connecting') {
    connState.value = 'closed'
  }
}

function closePage(): void {
  disconnect()
  router.push({ name: 'settings-servers' })
}

// ─── 剪贴板 / 选中复制 / 右键菜单 ─────────────────────────────────────────────────
const manualCopyText = shallowRef<string | null>(null)
let copying = false
async function copySelection(): Promise<void> {
  if (copying || manualCopyText.value !== null) return
  const t = term.value
  if (!t) return
  const sel = t.getSelection()
  if (!sel) return
  const binding = sourceBinding.value,
    auth = opsAuthEpoch(),
    seq = actionSeq
  const allowed = () =>
    !disposed &&
    seq === actionSeq &&
    binding === sourceBinding.value &&
    auth === opsAuthEpoch()
  copying = true
  try {
    const copied = await copyText(sel, allowed)
    if (!allowed()) return
    if (copied) {
      flashToast(
        'copy',
        tg('serverTerminal.toastCopied'),
        tg('serverTerminal.charCount', { n: sel.length }),
      )
    } else {
      manualCopyText.value = sel
    }
  } finally {
    copying = false
  }
}

async function pasteFromClipboard(): Promise<void> {
  if (!clipboardOK) {
    flashToast(
      'paste',
      tg('serverTerminal.toastClipboardUnavailable'),
      tg('serverTerminal.toastClipboardSecureCtx'),
    )
    return
  }
  cancelReview()
  const binding = sourceBinding.value,
    auth = opsAuthEpoch(),
    seq = actionSeq
  const current = () =>
    !disposed &&
    binding === sourceBinding.value &&
    auth === opsAuthEpoch() &&
    seq === actionSeq &&
    connState.value === 'connected'
  let text = ''
  try {
    text = await navigator.clipboard.readText()
  } catch {
    if (current())
      flashToast(
        'paste',
        tg('serverTerminal.toastClipboardDenied'),
        tg('serverTerminal.toastClipboardAllow'),
      )
    return
  }
  if (current()) showPaste(text, binding, auth)
}

// copyOnSelect:在终端里选完(mouseup)即复制当前选区。
function onTermMouseUp(): void {
  const t = term.value
  if (t && t.hasSelection()) void copySelection()
}

// 右键菜单
const ctxMenu = reactive({ open: false, x: 0, y: 0, hasSelection: false })
function onTermContextMenu(e: MouseEvent): void {
  e.preventDefault()
  ctxMenu.hasSelection = !!term.value?.hasSelection()
  ctxMenu.x = Math.min(e.clientX, window.innerWidth - 200)
  ctxMenu.y = Math.min(e.clientY, window.innerHeight - 200)
  ctxMenu.open = true
}
function closeCtxMenu(): void {
  ctxMenu.open = false
}
function ctxCopy(): void {
  void copySelection()
  closeCtxMenu()
}
function ctxPaste(): void {
  void pasteFromClipboard()
  closeCtxMenu()
}
function ctxSelectAll(): void {
  term.value?.selectAll()
  closeCtxMenu()
}
function ctxClear(): void {
  term.value?.clear()
  closeCtxMenu()
}

// ─── toasts(轻量反馈,照 demo) ──────────────────────────────────────────────────
type ToastKind = 'copy' | 'paste' | 'sig'
interface Toast {
  id: number
  kind: ToastKind
  msg: string
  sub: string
}
const toasts = ref<Toast[]>([])
let toastSeq = 0
const toastIcon: Record<ToastKind, string> = { copy: '⧉', paste: '⇲', sig: '^C' }
function flashToast(kind: ToastKind, msg: string, sub = ''): void {
  const id = ++toastSeq
  toasts.value.push({ id, kind, msg, sub })
  window.setTimeout(() => {
    const i = toasts.value.findIndex((x) => x.id === id)
    if (i >= 0) toasts.value.splice(i, 1)
  }, 1600)
}

// ─── lifecycle ───────────────────────────────────────────────────────────────────
let metadataRequest: AbortController | undefined
async function loadServer(): Promise<void> {
  metadataRequest?.abort()
  if (!canConnect.value) return
  const controller = new AbortController()
  metadataRequest = controller
  const id = serverId.value
  const headers = team.value ? { 'X-Pipewright-Team': team.value } : undefined
  try {
    const list = await listServers({ headers, signal: controller.signal, throwOnUnauthorized: true })
    if (!controller.signal.aborted) server.value = list.find(s => s.id === id) ?? null
  } catch {
    // Metadata is optional. Starting the terminal still checks authorization.
  }
}
onMounted(async () => {
  // 取服务器信息(顶栏 host 显示);失败不致命(host 退化为 id)。
  await loadServer()
  if(disposed)return
  await ensureTerm()
  if(disposed)return
  document.addEventListener('click', closeCtxMenu)
  // 主机 shell:打开即连。
  void connect()
})

onBeforeUnmount(() => {
  disposed=true;unAuth()
  metadataRequest?.abort()
  document.removeEventListener('click', closeCtxMenu)
  if (completeTimer) window.clearTimeout(completeTimer)
  resizeObserver?.disconnect()
  resizeObserver = null
  disconnect()
  term.value?.dispose()
  term.value = null
})
</script>

<template>
  <!-- data-theme="dark":运维终端是刻意的深色驾驶舱面,固定深色 token,不随全局浅/深主题翻转。 -->
  <div class="shell" data-theme="dark">
    <!-- 顶栏:驾驶舱状态条 -->
    <header class="top">
      <div class="brand"><span class="logo">p&gt;</span> Pipewright</div>
      <span class="crumb">{{ tg('serverTerminal.titleSuffix') }} · <b>{{ serverName }}</b></span>
      <span class="grow" />

      <div class="seg">
        <div class="cell">
          <span class="k">{{ isContainer ? tg('serverTerminal.kindContainer') : tg('serverTerminal.kindHost') }}</span>
          <span class="v">{{ isContainer ? `${containerLabel} @ ${hostLabel}` : hostLabel }}</span>
        </div>
        <div class="cell">
          <span class="k">{{tg('serverTerminal.nextShell')}}</span>
          <select v-model="shell" class="seg-select" aria-label="Shell" :disabled="connState==='connected' || connState==='connecting'">
            <option v-for="s in allowedShells" :key="s" :value="s">{{ s }}</option>
          </select>
        </div>
      </div>

      <span v-if="connState === 'connected'" class="live"><span class="dot" /> LIVE</span>
      <span v-else-if="connState === 'connecting'" class="conn-state">{{ tg('serverTerminal.connecting') }}</span>
      <span v-else-if="connState === 'error'" class="conn-state err">{{ tg('serverTerminal.connectFailed') }}</span>

      <button
        v-if="connState === 'connected'"
        class="tbtn danger"
        type="button"
        @click="disconnect"
      >{{ tg('serverTerminal.disconnect') }}</button>
      <button
        v-else
        class="tbtn"
        type="button"
        :disabled="!canConnect || connState === 'connecting'"
        @click="connect"
      >
        {{ connState === 'closed' || connState === 'error' ? tg('serverTerminal.reconnect') : tg('serverTerminal.connect') }}
      </button>
      <button class="tbtn" type="button" @click="closePage">{{ tg('serverTerminal.close') }}</button>
    </header>

    <div class="main" :class="{ 'ai-open': aiOpen }">
      <!-- 终端 -->
      <section class="term-wrap">
        <div class="term-bar">
          <span class="tdot r" /><span class="tdot y" /><span class="tdot g" />
          <span class="name">{{ serverName }} · <b>{{ isContainer ? tg('serverTerminal.containerLabel', { label: containerLabel }) : tg('serverTerminal.hostShell') }}</b></span>
        </div>
        <div class="terminal-actions">
          <button type="button" :aria-pressed="sensitive" :class="{sensitive}" @click="toggleSensitive">{{tg(sensitive?'serverTerminal.sensitiveOn':'serverTerminal.sensitiveOff')}}</button>
          <button type="button" :disabled="sensitive || reviewBusy || connState!=='connected'" @click="openReview('model')">{{tg('serverTerminal.modelComplete')}}</button>
          <button type="button" :disabled="sensitive || reviewBusy || connState!=='connected'" @click="openReview('selection')">{{tg('serverTerminal.shareSelection')}}</button>
          <span>{{tg('serverTerminal.newShellNotice')}}</span>
        </div>

        <div
          ref="termHost"
          class="term-host"
          tabindex="0"
          :aria-label="tg('serverTerminal.terminalAria')"
          @paste.capture="nativePaste"
          @mouseup="onTermMouseUp"
          @contextmenu="onTermContextMenu"
        />

        <div v-if="connState === 'idle'" class="term-hint">
          {{ isContainer ? tg('serverTerminal.hintContainer', { name: containerName }) : tg('serverTerminal.hintHost') }}
        </div>
        <div v-else-if="statusMsg && connState !== 'connected'" class="term-hint err">{{ statusMsg }}</div>

        <!-- 终端状态行 -->
        <div class="term-status">
          <span class="s">⟢ <b>{{ isContainer ? tg('serverTerminal.containerLabel', { label: containerLabel }) : serverName }}</b></span>
          <span v-if="latencyMs !== null && connState === 'connected'" class="s">{{ tg('serverTerminal.latency') }} <b>{{ latencyMs }}ms</b></span>
          <span v-if="connState === 'connected' && terminalTransport === 'http'" class="s">{{ tg('serverTerminal.compatibilityMode') }}</span>
          <span class="s"><kbd>⌘C</kbd> {{ tg('serverTerminal.copy') }}</span>
          <span class="s"><kbd>⌘V</kbd> {{ tg('serverTerminal.paste') }}</span>
          <span class="s"><kbd>^C</kbd> {{ tg('serverTerminal.interrupt') }}</span>
          <span class="s">{{ tg('serverTerminal.contextMenu') }}</span>
          <span v-if="!clipboardOK" class="s warn">{{ tg('opsContainer.manualCopy.compatibleHint') }}</span>
          <button
            class="ai-toggle"
            :class="{ on: completeEnabled }"
            type="button"
            :title="completeEnabled ? tg('serverTerminal.completeDisableTitle') : tg('serverTerminal.completeEnableTitle')"
            @click="toggleComplete"
          >
            <span class="d" aria-hidden="true" /> {{ tg('serverTerminal.localComplete') }} {{ completeEnabled ? tg('serverTerminal.on') : tg('serverTerminal.off') }}
          </button>
        </div>
      </section>

      <!-- Closing flushes the draft; persisted sessions restore on reopening. -->
      <AiOpsPanel
        ref="aiPanel"
        v-if="aiOpen"
        :initial-server-ids="[serverId]"
        :context="'terminal:'+serverId"
        :terminal-epoch="sourceBinding"
        @collapse="setAiOpen(false)"
      />
    </div>

    <!-- 收起态:右侧边缘「✦ AI 助手」唤起 tab(终端占满,需要时一键滑出) -->
    <button v-if="!aiOpen" class="ai-launcher" type="button" :title="tg('serverTerminal.aiLauncherTitle')" @click="toggleAi">
      <span class="ai-launcher-spark" aria-hidden="true">✦</span>
      <span class="ai-launcher-label">{{ tg('serverTerminal.aiAssistant') }}</span>
    </button>

    <!-- 光标处内联补全 ghost(像 IDE / zsh:接着你打的字补灰字,Tab 接受) -->
    <div
      v-if="caret && suggestionSuffix && connState === 'connected'"
      class="caret-ghost"
      :style="{ left: caret.left + 'px', top: caret.top + 'px', height: caret.cellH + 'px', lineHeight: caret.cellH + 'px' }"
      :data-suggestion-version="suggestionVersion"
      @click="acceptSuggestion"
    >
      <span class="cg-text">{{ suggestionSuffix }}</span>
      <span class="cg-tab">Tab ⇥</span>
    </div>

    <!-- 右键菜单 -->
    <div
      v-if="ctxMenu.open"
      class="ctx"
      :style="{ left: ctxMenu.x + 'px', top: ctxMenu.y + 'px' }"
      @click.stop
    >
      <button type="button" :disabled="!ctxMenu.hasSelection" @click="ctxCopy">{{ tg('serverTerminal.copy') }}<span class="kbd">⌘C</span></button>
      <button type="button" @click="ctxPaste">{{ tg('serverTerminal.paste') }}<span class="kbd">⌘V</span></button>
      <button type="button" @click="ctxSelectAll">{{ tg('serverTerminal.selectAll') }}<span class="kbd">⌘A</span></button>
      <div class="div" />
      <button type="button" @click="ctxClear">{{ tg('serverTerminal.clearScreen') }}</button>
    </div>

    <TerminalReviewDialog v-if="review" :title="reviewTitle" :notice="reviewNotice" :source="review.source" :text="review.text" :editable="review.kind==='selection'" :busy="reviewBusy" :confirm-label="tg(review.kind==='paste'?'serverTerminal.confirmPaste':review.kind==='model'?'serverTerminal.confirmModel':'serverTerminal.attachReference')" @update:text="review && (review.text=$event)" @close="cancelReview" @confirm="confirmReview" />
    <CopyTextDialog v-if="manualCopyText !== null" :text="manualCopyText" @close="manualCopyText = null" />

    <!-- toasts -->
    <div class="toasts">
      <div v-for="t in toasts" :key="t.id" class="toast" :class="t.kind">
        <span class="ic">{{ toastIcon[t.kind] }}</span>
        <span>{{ t.msg }}</span>
        <span v-if="t.sub" class="sub">{{ t.sub }}</span>
      </div>
    </div>
  </div>
</template>

<style scoped>
.terminal-actions{display:flex;align-items:center;gap:6px;flex-wrap:wrap;padding:8px 14px;border-bottom:1px solid var(--color-border);flex:none}
.terminal-actions button{min-height:32px;padding:5px 10px;color:var(--color-text);background:transparent;border:1px solid var(--color-border-strong);border-radius:6px;font-size:13px;cursor:pointer;line-height:1.4}
.terminal-actions button:disabled{opacity:.45;cursor:default}.terminal-actions button.sensitive{color:var(--color-amber);border-color:var(--color-amber)}
.terminal-actions span{font-size:12px;color:var(--color-dim);line-height:1.5;flex:1;min-width:180px}.terminal-actions button:focus-visible{outline:2px solid var(--color-primary);outline-offset:2px}

.shell {
  position: fixed;
  inset: 0;
  z-index: 30;
  display: flex;
  flex-direction: column;
  overflow: hidden;
  color: var(--color-text);
  background:
    var(--color-canvas);
}

/* 顶栏 */
.top {
  display: flex;
  align-items: center;
  gap: 10px;
  /* Reserve room for App's fixed language picker without covering controls. */
  padding: 8px 150px 8px 16px;
  height: auto;
  flex: none;
  position: relative;
  border-bottom: 1px solid var(--color-border);
  background: var(--color-card);
  min-height:54px;
  flex-wrap:wrap;padding-block:8px;
}
.brand {
  display: flex;
  flex-shrink: 0;
  align-items: center;
  gap: 8px;
  font-weight: 700;
  font-size: 14px;
  letter-spacing: 0.01em;
}
.brand .logo {
  width: 28px;
  height: 28px;
  border-radius: 7px;
  display: grid;
  place-items: center;
  font-family: var(--font-mono);
  font-size: 0.78rem;
  font-weight: 700;
  color: #fff;
  background: var(--color-primary);
  box-shadow: none;
}
.crumb {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--color-faint);
  font-size: 0.82rem;
}
.crumb b {
  color: var(--color-dim);
  font-weight: 600;
}
.grow {
  flex: 1;
}

/* 会话信息:连体段控件 */
.seg {
  flex-shrink: 0;
  display: flex;
  align-items: stretch;
  background: oklch(12% 0.004 270);
  border: 1px solid var(--color-border-strong);
  border-radius: 7px;
  overflow: auto;
  box-shadow: none;
  max-width:100%;
}
.seg .cell {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 0 10px;
  height: 34px;
  font-size: 0.8rem;
  border-right: 1px solid var(--color-border);
}
.seg .cell:last-child {
  border-right: none;
}
.seg .k {
  color: var(--color-faint);
  font-size: 0.68rem;
  letter-spacing: 0.04em;
  text-transform: uppercase;
}
.seg .v {
  font-family: var(--font-mono);
  color: var(--color-text);
  font-size: 0.8rem;
  max-width:40vw;
  overflow:hidden;
  text-overflow:ellipsis;
}
.seg-input {
  width: 96px;
  background: none;
  border: none;
  color: oklch(90% 0.09 195);
  font: inherit;
  font-family: var(--font-mono);
  font-size: 0.8rem;
  outline: none;
}
.seg-input::placeholder {
  color: var(--color-faint);
}
.seg-select {
  background: none;
  border: none;
  color: var(--color-text);
  font: inherit;
  font-family: var(--font-mono);
  font-size: 0.8rem;
  outline: none;
  cursor: pointer;
}
.seg-select option {
  background: var(--color-card);
  color: var(--color-text);
}

.live {
  flex-shrink: 0;
  display: flex;
  align-items: center;
  gap: 7px;
  color: var(--color-green);
  font-size: 0.78rem;
  font-weight: 600;
  letter-spacing: 0.02em;
}
.live .dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: var(--color-green);
  box-shadow: 0 0 8px var(--color-green);
  animation: pulse 2s infinite;
}
@keyframes pulse {
  0%,
  100% {
    opacity: 1;
  }
  50% {
    opacity: 0.45;
  }
}
.conn-state {
  font-size: 0.76rem;
  color: var(--color-faint);
}
.conn-state.err {
  color: var(--color-red);
}

.tbtn {
  flex-shrink: 0;
  font: inherit;
  font-size: 13px;
  font-weight: 600;
  border-radius: 6px;
  padding: 5px 11px;
  cursor: pointer;
  border: 1px solid var(--color-border-strong);
  background: oklch(100% 0 0 / 0.03);
  color: var(--color-dim);
  transition: border-color var(--duration-fast), color var(--duration-fast), background var(--duration-fast);
  min-height:34px;
}
.tbtn:hover:not(:disabled) {
  border-color: var(--color-line-strong);
  color: var(--color-text);
  background: oklch(100% 0 0 / 0.06);
}
.tbtn:disabled {
  opacity: 0.45;
  cursor: not-allowed;
}
.tbtn.danger:hover:not(:disabled) {
  border-color: var(--color-red-line);
  color: var(--color-red);
  background: var(--color-red-soft);
}
.tbtn:focus-visible {
  outline: 2px solid var(--color-primary);
  outline-offset: 2px;
}

/* 主区。默认单列(终端占满,AI 收起);.ai-open 时滑出 AI 侧栏成双列。
   grid-template-rows: minmax(0,1fr) —— 把单行钉死到容器高度,防终端列 xterm 内容把行
   撑高、连带把 AI 列(stretch 等高)的底部(chips/compose)顶出 .shell 的 overflow:hidden 视口。 */
.main {
  flex: 1;
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  grid-template-rows: minmax(0, 1fr);
  min-height: 0;
  transition: grid-template-columns var(--duration-normal, 300ms) var(--ease-out-expo);
}
.main.ai-open {
  grid-template-columns: minmax(0, 1fr) minmax(300px, 360px);
}

/* 收起态唤起 tab:右侧边缘竖向 pill,cyan 辉光,点击滑出 AI 助手 */
.ai-launcher {
  position: fixed;
  top: 50%;
  right: 0;
  translate: 0 -50%;
  z-index: 40;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 9px;
  padding: 16px 9px;
  border: 1px solid var(--color-cyan-line);
  border-right: none;
  border-radius: 14px 0 0 14px;
  background: linear-gradient(180deg, var(--color-card), var(--color-canvas));
  color: var(--color-cyan);
  cursor: pointer;
  box-shadow: -8px 0 28px oklch(0% 0 0 / 0.35), inset 0 1px 0 oklch(100% 0 0 / 0.05);
  transition: transform var(--duration-fast) var(--ease-out-expo), box-shadow var(--duration-fast),
    background var(--duration-fast);
}
.ai-launcher:hover {
  transform: translateX(-2px);
  box-shadow: -10px 0 32px var(--color-cyan-line);
  background: linear-gradient(180deg, var(--color-card-2), var(--color-card));
}
.ai-launcher:focus-visible {
  outline: 2px solid var(--color-cyan);
  outline-offset: 2px;
}
.ai-launcher-spark {
  font-size: 1.1rem;
  filter: drop-shadow(0 0 6px var(--color-cyan-line));
}
.ai-launcher-label {
  writing-mode: vertical-rl;
  font-size: 0.74rem;
  font-weight: 600;
  letter-spacing: 0.12em;
}

/* 终端面板(最深层) */
.term-wrap {
  display: flex;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
  overflow: hidden;
  position: relative;
  border-right: 1px solid var(--color-border);
  background: var(--color-term, #08080b);
}
.term-bar {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 6px 14px;
  height: auto;
  flex: none;
  border-bottom: 1px solid var(--color-border);
  background: oklch(10% 0.004 270);
  position: relative;
  z-index: 1;
  min-height:34px;
}
.tdot {
  width: 11px;
  height: 11px;
  border-radius: 50%;
  box-shadow: inset 0 0 0 0.5px oklch(0% 0 0 / 0.3);
}
.tdot.r {
  background: #ff5f57;
}
.tdot.y {
  background: #febc2e;
}
.tdot.g {
  background: #28c840;
}
.term-bar .name {
  margin-left: 8px;
  color: var(--color-faint);
  font-family: var(--font-mono);
  font-size: 0.76rem;
  min-width:0;
  overflow-wrap:anywhere;
}
.term-bar .name b {
  color: oklch(90% 0.09 195);
  font-weight: 500;
}

.term-host {
  flex: 1;
  min-height: 0;
  padding: 12px 14px 6px;
  overflow: hidden;
  position: relative;
  z-index: 1;
  cursor: text;
}
.term-host:focus-visible {
  outline: none;
}

.term-hint {
  position: absolute;
  left: 18px;
  bottom: 46px;
  right: 18px;
  font-size: 0.78rem;
  color: var(--color-faint);
  pointer-events: none;
  z-index: 1;
}
.term-hint.err {
  color: var(--color-red);
}

/* 终端状态行 */
.term-status {
  flex: none;
  display: flex;
  align-items: center;
  gap: 6px 12px;
  height: auto;
  padding: 6px 14px;
  z-index: 1;
  border-top: 1px solid var(--color-border);
  background: oklch(10% 0.004 270);
  color: var(--color-faint);
  font-size: 0.72rem;
  font-family: var(--font-mono);
  overflow: visible;
  min-height:34px;
  flex-wrap:wrap;
}
.term-status .s {
  display: flex;
  align-items: center;
  gap: 6px;
  white-space: nowrap;
}
.term-status .s.warn {
  color: var(--color-amber);
}

/* AI 补全开关(状态行最右) */
.ai-toggle {
  margin-left: auto;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font: inherit;
  font-family: var(--font-mono);
  font-size: 0.72rem;
  color: var(--color-faint);
  background: none;
  border: 1px solid transparent;
  border-radius: 7px;
  padding: 2px 8px;
  cursor: pointer;
  white-space: nowrap;
  transition: color var(--duration-fast), border-color var(--duration-fast), background var(--duration-fast);
  min-height:24px;
}
.ai-toggle .d {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--color-line-num);
}
.ai-toggle.on {
  color: var(--color-cyan);
}
.ai-toggle.on .d {
  background: var(--color-cyan);
  box-shadow: 0 0 6px var(--color-cyan);
}
.ai-toggle:hover {
  border-color: var(--color-border-strong);
  background: oklch(100% 0 0 / 0.04);
}

/* 光标处内联补全 ghost(像 IDE / zsh-autosuggestions:灰青 ghost 接着光标延展,Tab 接受) */
.caret-ghost {
  position: fixed;
  z-index: 45;
  display: inline-flex;
  align-items: center;
  gap: 8px;
  font-family: "JetBrains Mono", ui-monospace, "SF Mono", Menlo, Consolas, monospace;
  font-size: 13px; /* 与 xterm fontSize 对齐 */
  white-space: pre;
  cursor: pointer;
  user-select: none;
  animation: ghost-in 0.12s var(--ease-out-expo);
}
@keyframes ghost-in {
  from {
    opacity: 0;
  }
  to {
    opacity: 1;
  }
}
.cg-text {
  color: oklch(66% 0.05 215); /* 灰青 ghost,明显区别于已输入的亮字 */
}
.cg-tab {
  font-family: var(--font-sans);
  font-size: 0.58rem;
  font-weight: 600;
  letter-spacing: 0.04em;
  color: var(--color-cyan);
  background: var(--color-cyan-soft);
  border: 1px solid var(--color-cyan-line);
  border-radius: 5px;
  padding: 1px 6px;
  align-self: center;
}
.term-status .s b {
  color: var(--color-dim);
  font-weight: 500;
}
.term-status kbd {
  font-family: var(--font-mono);
  background: oklch(100% 0 0 / 0.06);
  border: 1px solid var(--color-border-strong);
  border-radius: 5px;
  padding: 1px 6px;
  color: var(--color-dim);
}

/* 右键菜单 */
.ctx {
  position: fixed;
  z-index: 50;
  min-width: 184px;
  padding: 6px;
  border-radius: 8px;
  background: oklch(18% 0.006 268 / 0.96);
  backdrop-filter: blur(12px);
  border: 1px solid var(--color-border-strong);
  box-shadow: 0 8px 24px oklch(0% 0 0 / 0.3);
  animation: ctxin 0.12s ease-out;
}
@keyframes ctxin {
  from {
    opacity: 0;
    translate: 0 -4px;
  }
  to {
    opacity: 1;
    translate: 0 0;
  }
}
.ctx button {
  display: flex;
  align-items: center;
  gap: 10px;
  width: 100%;
  font: inherit;
  font-size: 0.82rem;
  color: var(--color-dim);
  background: none;
  border: none;
  border-radius: 6px;
  padding: 6px 10px;
  cursor: pointer;
  text-align: left;
  transition: background var(--duration-fast), color var(--duration-fast);
  min-height:32px;
}
.ctx button:hover:not(:disabled) {
  background: var(--color-cyan-soft);
  color: var(--color-cyan);
}
.ctx button:disabled {
  color: var(--color-faint);
  opacity: 0.5;
  cursor: default;
}
.ctx button .kbd {
  margin-left: auto;
  font-family: var(--font-mono);
  font-size: 0.68rem;
  color: var(--color-faint);
}
.ctx .div {
  height: 1px;
  background: var(--color-border);
  margin: 5px 6px;
}

/* toasts */
.toasts {
  position: fixed;
  bottom: 22px;
  left: 50%;
  translate: -50% 0;
  z-index: 60;
  display: flex;
  flex-direction: column;
  gap: 8px;
  align-items: center;
}
.toast {
  display: flex;
  align-items: center;
  gap: 9px;
  font-size: 0.82rem;
  font-weight: 500;
  color: var(--color-text);
  background: oklch(20% 0.006 268 / 0.96);
  backdrop-filter: blur(10px);
  border: 1px solid var(--color-border-strong);
  border-radius: 11px;
  padding: 9px 15px;
  box-shadow: 0 12px 36px oklch(0% 0 0 / 0.45);
  animation: tin 0.2s var(--ease-out-expo);
}
.toast .ic {
  width: 18px;
  height: 18px;
  border-radius: 6px;
  display: grid;
  place-items: center;
  font-size: 0.7rem;
  font-weight: 700;
}
.toast.copy .ic {
  background: var(--color-cyan-soft);
  color: var(--color-cyan);
}
.toast.paste .ic {
  background: var(--color-primary-soft);
  color: oklch(72% 0.15 256);
}
.toast.sig .ic {
  background: var(--color-red-soft);
  color: var(--color-red);
}
.toast .sub {
  color: var(--color-faint);
  font-size: 0.74rem;
  font-weight: 400;
}
@keyframes tin {
  from {
    opacity: 0;
    translate: -50% 12px;
  }
  to {
    opacity: 1;
    translate: -50% 0;
  }
}

@media (max-width: 880px) {
  .crumb {
    display: none;
  }
  /* Narrow screens give the assistant the main area; closing restores the terminal. */
  .main.ai-open {
    grid-template-columns: 1fr;
    grid-template-rows: minmax(0, 1fr);
  }
  .main.ai-open .term-wrap {
    display: none;
  }
  .main.ai-open ~ .caret-ghost,
  .main.ai-open ~ .ctx {
    display: none;
  }
  .seg .cell .v {
    max-width: 120px;
    overflow: hidden;
    text-overflow: ellipsis;
  }
}

@media (max-width: 640px) {
  .top {
    gap: 8px;
    padding-left: 12px;
    padding:52px 12px 10px;
  }
  .brand {
    font-size: 0;
    gap: 0;
  }
  .seg .cell:first-child {
    display: none;
  }
  .tbtn, .terminal-actions button, .ai-toggle, .ctx button{min-height:44px}
  .seg .cell{min-height:44px}
  .seg-select{font-size:16px}
  .terminal-actions{padding:8px 12px}
  .terminal-actions span{flex-basis:100%;min-width:0}
  .term-bar, .term-status{padding-inline:12px}
}

@media (prefers-reduced-motion: reduce) {
  .live .dot {
    animation: none;
  }
  .ctx,
  .toast {
    animation: none;
  }
}
@media(min-width:900px){.top{flex-wrap:nowrap}.terminal-actions span{margin-left:8px}}
@media(prefers-reduced-motion:reduce){.live .dot{animation:none}}
</style>
