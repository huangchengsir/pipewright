/**
 * Servers API — aligns to frozen 4.1 contract (FR-14).
 *
 * GET    /api/servers            → { items: Server[] }
 * POST   /api/servers            → Server          (needs CSRF)
 * GET    /api/servers/:id        → Server
 * PUT    /api/servers/:id        → Server          (needs CSRF)
 * DELETE /api/servers/:id        → 204             (needs CSRF)
 * POST   /api/servers/:id/test   → ServerTestResult (needs CSRF)
 *
 * A server binds a SSH credential by reference only (credentialId); the API
 * never returns the private key or password. Connectivity is proven by the
 * test endpoint, which runs a read-only `uname -a` over SSH and reports
 * latency / output, or a human-readable error — never the secret.
 */

import { http, HttpError, type HttpOptions } from './http'
import { sseParser } from './opsChat'
import { t, currentLocale } from '../i18n'

export interface Server {
  id: string
  name: string
  host: string
  port: number
  user: string
  /** Reference to a ssh_key credential — never the key material itself. */
  credentialId: string
  /** Redundant display name joined from credentials, for the list UI. */
  credentialName: string
  metricsAuthorizationState?: 'ready' | 'required'
  createdAt: string
  updatedAt: string
}

export interface CreateServerInput {
  name: string
  host: string
  port: number
  user: string
  credentialId: string
}

export interface UpdateServerInput {
  name?: string
  host?: string
  port?: number
  user?: string
  credentialId?: string
}

export interface ServerTestResult {
  ok: boolean
  latencyMs: number
  /** Truncated `uname -a` output on success; empty on failure. */
  output: string
  /** Human-readable error on failure; null on success. Never contains secrets. */
  error: string | null
}

export async function listServers(options:HttpOptions={}): Promise<Server[]> {
  const res = await http.get<{ items: Server[] }>('/api/servers',{...options,throwOnUnauthorized:true})
  return res.items
}

export async function createServer(input: CreateServerInput, options: HttpOptions = {}): Promise<Server> {
  return http.post<Server>('/api/servers', input, {...options,throwOnUnauthorized:true})
}

export async function updateServer(id: string, input: UpdateServerInput, options: HttpOptions = {}): Promise<Server> {
  return http.put<Server>(`/api/servers/${id}`, input, {...options,throwOnUnauthorized:true})
}

export async function deleteServer(id: string, options: HttpOptions = {}): Promise<void> {
  return http.delete<void>(`/api/servers/${id}`, {...options,throwOnUnauthorized:true})
}

export async function testServer(id: string, options: HttpOptions = {}): Promise<ServerTestResult> {
  return http.post<ServerTestResult>(`/api/servers/${id}/test`,undefined,{...options,throwOnUnauthorized:true})
}

// ─── Service logs (Story 6-2, FR-16) ──────────────────────────────────────────
//
// GET /api/servers/:id/logs         → ServerLogsResponse  (history; read-only)
// GET /api/servers/:id/logs/stream  → SSE `logline` (live tail) + `error`
//
// AC-SEC-02: source ∈ {journald|file|docker}; the target is strictly validated
// server-side (file: absolute path, no `..`, no shell metacharacters; journald
// unit `[\w.@-]+`; docker `[\w.-]+`) → 400 invalid_log_target. Commands are built
// as an argv array and never assembled into a shell string. SSH/command failures
// return 200 + a human `error` field instead of 500 — never the secret.

/** Log source kind. */
export type LogSource = 'journald' | 'file' | 'docker'

/** One log line. `ts` is always null in this contract (no per-line timestamp). */
export interface ServerLogLine {
  text: string
  ts: string | null
}

export interface ServerLogsResponse {
  serverId: string
  source: LogSource
  target: string
  lines: ServerLogLine[]
  truncated: boolean
  /** Human-readable error when SSH/command failed; absent on success. */
  error?: string
}

export interface GetServerLogsParams {
  source: LogSource
  target: string
  lines?: number
}

/** Fetch the most recent N lines of a log (history; one-shot). */
export async function getServerLogs(
  id: string,
  params: GetServerLogsParams,
  options: HttpOptions = {},
): Promise<ServerLogsResponse> {
  const qs = new URLSearchParams({ source: params.source, target: params.target })
  if (params.lines != null) qs.set('lines', String(params.lines))
  return http.get<ServerLogsResponse>(`/api/servers/${id}/logs?${qs.toString()}`, options)
}

export interface ServerLogStreamHandlers {
  /** A new live log line arrived. */
  onLine: (line: string) => void
  /** Backend signalled a human-readable stream error (SSH/command failure). */
  onError?: (message: string) => void
  /** EventSource transport error (connection dropped). */
  onTransportError?: (err: Event) => void
}

/**
 * Subscribe to a live `tail -f` style log stream over SSE.
 * Returns a cleanup function; calling it closes the EventSource, which makes the
 * backend tear down the SSH session (no leak). Same-origin EventSource carries
 * the session cookie automatically.
 */
export function subscribeServerLogs(
  id: string,
  params: GetServerLogsParams,
  handlers: ServerLogStreamHandlers,
  options: HttpOptions = {},
): () => void {
  const qs = new URLSearchParams({ source: params.source, target: params.target })
  if (params.lines != null) qs.set('lines', String(params.lines))
  const url = `/api/servers/${id}/logs/stream?${qs.toString()}`

  let es: EventSource | null = null
  let closed = false
  const controller = new AbortController()

  function cleanup(): void {
    closed = true
    controller.abort()
    options.signal?.removeEventListener('abort', cleanup)
    if (es) {
      es.close()
      es = null
    }
  }

  if (options.signal?.aborted) { cleanup(); return cleanup }
  options.signal?.addEventListener('abort', cleanup, { once: true })
  if (new Headers(options.headers).has('X-Pipewright-Team')) {
    void (async () => {
      try {
        const response = await fetch(url, { headers: options.headers, credentials: 'same-origin', cache: 'no-store', signal: controller.signal })
        if (closed) return
        if (!response.ok || !response.body) {
          handlers.onError?.(t('opsServer.log.errFetchStatus', { status: response.status }))
          cleanup()
          return
        }
        const reader = response.body.getReader(), decoder = new TextDecoder()
        const parse = sseParser(event => {
          if (closed) return
          const data = event.data as { text?: string; error?: string }
          if (event.type === 'logline' && typeof data.text === 'string') handlers.onLine(data.text)
          if (event.type === 'error') { handlers.onError?.(data.error ?? ''); cleanup() }
        })
        try {
          while (!closed) {
            const chunk = await reader.read()
            if (closed) break
            if (chunk.done) { handlers.onError?.(t('opsServer.log.errBackendUnreachable')); break }
            parse(decoder.decode(chunk.value, { stream: true }))
          }
        } finally { await reader.cancel().catch(() => {}); reader.releaseLock(); cleanup() }
      } catch {
        if (!closed) { handlers.onError?.(t('opsServer.log.errBackendUnreachable')); cleanup() }
      }
    })()
    return cleanup
  }

  try {
    es = new EventSource(url)

    es.addEventListener('logline', (ev: MessageEvent) => {
      if (closed) return
      try {
        const data = JSON.parse(ev.data) as { text: string }
        handlers.onLine(data.text)
      } catch {
        // Malformed JSON — ignore.
      }
    })

    es.addEventListener('error', (ev: MessageEvent) => {
      // Note: this fires for the backend-sent `error` event (named), which
      // carries JSON data. The transport `onerror` (below) has no `.data`.
      if (closed) return
      const data = (ev as MessageEvent).data
      if (typeof data === 'string' && data.length > 0) {
        try {
          const parsed = JSON.parse(data) as { error: string }
          handlers.onError?.(parsed.error)
          // code-review P7:后端发的具名 error 事件是终态业务失败(SSH 认证/连接/命令失败),
          // 随后后端关闭连接会触发 EventSource 默认自动重连 → 对永久失败的服务器形成无限 SSH
          // 重拨风暴。主动 cleanup() 关闭 ES 停止重连;用户可手动重开。
          cleanup()
          return
        } catch {
          // fall through to transport-error handling
        }
      }
    })

    es.onerror = (err) => {
      if (closed) return
      handlers.onTransportError?.(err)
      // EventSource auto-reconnects; we leave it to retry unless caller cleans up.
    }
  } catch {
    // EventSource unsupported / invalid URL — surface as transport error once.
    handlers.onTransportError?.(new Event('error'))
  }

  return cleanup
}

// ─── Server-layer metrics (Story 6-1, FR-15) ─────────────────────────────────
//
// GET /api/servers/:id/metrics  → ServerMetrics      (single host; read-only)
// GET /api/servers/metrics      → { items: ServerMetrics[] }  (batch; parallel)
//
// Metrics are collected over SSH by running a FIXED read-only command whitelist
// (`cat /proc/loadavg`/`uptime`, `nproc`/`getconf`, `free -b`, `df -B1 /`/`df -k /`).
// AC-SEC-02: the commands are static argv arrays and never incorporate any user
// input — no injection surface; metrics carry no secrets.
//
// Fault tolerance: an unreachable / auth-failed host returns reachable:false +
// a human `error` (HTTP 200, never 500), and does not affect other hosts. A
// metric whose command is missing or whose output can't be parsed comes back
// null (cross-platform best-effort: Linux first, macOS partial), independently
// of the other metrics.

/** CPU load + core count. Either sub-field may be null when unparseable. */
export interface CpuMetric {
  loadavg1: number | null
  cores: number | null
}

/** Memory used/total in bytes. */
export interface MemoryMetric {
  /** 进程真实占用,**不含**可回收页缓存(htop/node_exporter 同口径,反映内存压力)。 */
  usedBytes: number
  /** total - free,**含**页缓存;与 cgroup 总用量 / 容器面板的「已用」一致(口径之一,不绑定平台)。 */
  usedWithCacheBytes: number
  /** free 的 MemTotal:内核**可用**总量(已扣固件/内核保留)。 */
  totalBytes: number
  /** 物理/分配总量(dmidecode SMBIOS);0 表示采集不到(非 root / 无 dmidecode / 虚拟化未暴露)。 */
  physicalTotalBytes: number
  /** 交换分区 used/total(free 的 Swap 行);swapTotalBytes 为 0 表示未配置 swap。 */
  swapUsedBytes: number
  swapTotalBytes: number
}

/** Disk used/total in bytes for a mount path (root `/`). */
export interface DiskMetric {
  path: string
  usedBytes: number
  totalBytes: number
}

export interface ServerMetrics {
  serverId: string
  /** False when SSH/auth/connect failed; metrics are null and `error` is human-readable. */
  reachable: boolean
  /** Human-readable error when unreachable; empty otherwise. Never contains secrets. */
  error: string
  /** Null when the host is unreachable or CPU collection failed entirely. */
  cpu: CpuMetric | null
  /** Null on hosts without `free` (e.g. macOS) or on parse failure. */
  memory: MemoryMetric | null
  /** Null on parse failure; `df` is cross-platform so usually present. */
  disk: DiskMetric | null
  /** RFC3339 collection timestamp. */
  collectedAt: string
}

/** Fetch resource metrics for a single registered server (one-shot, read-only). */
export async function getServerMetrics(id: string): Promise<ServerMetrics> {
  return http.get<ServerMetrics>(`/api/servers/${id}/metrics`)
}

/** Fetch metrics for all registered servers (collected in parallel, each independent). */
export async function getAllServerMetrics(options:HttpOptions={}): Promise<ServerMetrics[]> {
  const res = await http.get<{ items: ServerMetrics[] }>('/api/servers/metrics',{...options,throwOnUnauthorized:true})
  return res.items
}

// ─── Service operations (Story 6-3, FR-17) ───────────────────────────────────
//
// POST /api/servers/:id/service/action → ServiceActionResult  (needs CSRF; write)
//
// Restart / stop / start a systemd unit or a docker container on a target host
// over SSH. AC-SEC-02: `type` ∈ {systemd|docker}; `target` is strictly validated
// server-side (first char `[\w]` — never `-`, so it can't be parsed as a flag;
// no shell metacharacters: systemd `^[\w][\w.@-]*$`, docker `^[\w][\w.-]*$`);
// `action` ∈ {restart|stop|start}. Illegal input → 400 invalid_service_target.
// The command is built as an argv array (`systemctl <action> <unit>` /
// `docker <action> <name>`) and never assembled into a shell string. SSH/command
// failures return 200 + ok:false + a human `error` instead of 500 — never the
// secret. Success is audited (append-only; detail scrubbed).

/** Service kind the operation targets. */
export type ServiceType = 'systemd' | 'docker'

/**
 * Lifecycle operation. Destructive (restart/stop/kill/rm) — UI should confirm.
 *
 * systemd accepts only restart/stop/start; docker additionally accepts
 * pause/unpause/kill/rm (container management). The server enforces the
 * per-type whitelist — this widened union is shared by both kinds.
 */
export type ServiceAction =
  | 'restart'
  | 'stop'
  | 'start'
  | 'pause'
  | 'unpause'
  | 'kill'
  | 'rm'

export interface ServiceActionInput {
  type: ServiceType
  target: string
  action: ServiceAction
}

export interface ServiceActionResult {
  serverId: string
  type: ServiceType
  target: string
  action: ServiceAction
  /** True when the remote command exited 0. */
  ok: boolean
  /** Truncated stdout from the command; may be empty. */
  output: string
  /** Human-readable error when ok is false; empty on success. Never contains secrets. */
  error: string
}

/** Execute a restart/stop/start against a systemd unit or docker container. */
export async function serviceAction(
  id: string,
  input: ServiceActionInput,
  options: HttpOptions = {},
): Promise<ServiceActionResult> {
  return http.post<ServiceActionResult>(`/api/servers/${id}/service/action`, input, options)
}

// ─── Container interactive terminal (Story 6-4, FR-18) ───────────────────────
//
// GET /api/servers/:id/containers/:containerId/terminal  → WebSocket upgrade
//
// Per the architecture rule, **WebSocket is used ONLY for the interactive
// container terminal**; every other realtime stream uses SSE. The WS handshake
// is a GET that passes through the same session-cookie auth as the rest of /api
// (not logged in → 401, no upgrade); CSRF is exempt for GET, so the server does
// a same-origin (Origin) check instead to prevent cross-site WS hijacking.
//
// AC-SEC-02: the command is `docker exec -it <containerId> <shell>`. The
// containerId is strictly validated server-side (first char `[\w]`, never `-`,
// so it can't be parsed as a flag; no shell metacharacters: `^[\w][\w.-]*$`) and
// the shell is restricted to an enum whitelist. The command is built as an argv
// array and never assembled into a shell string — no injection surface. The SSH
// credential is taken from the vault, used in-process, and never enters a WS
// frame or a log. Opening a terminal is audited (append-only; detail scrubbed).

/** Shells the backend allows entering a container with. */
export type TerminalShell =
  | '/bin/sh'
  | '/bin/bash'
  | '/bin/ash'
  | '/bin/zsh'
  | 'sh'
  | 'bash'

export interface TerminalHandlers {
  /** A chunk of terminal output (stdout+stderr merged) arrived from the container. */
  onData: (chunk: Uint8Array) => void | Promise<void>
  onTransport?: (transport: 'websocket' | 'http') => void
  /** The socket opened and the remote PTY is live. */
  onOpen?: () => void
  /** The socket closed (remote session ended or transport dropped). `reason` is human-readable. */
  onClose?: (reason: string) => void
}

/** A live container-terminal connection. */
export interface TerminalConnection {
  /** Send raw keystrokes / input bytes to the container stdin. */
  send: (data: string) => void
  /** Notify the backend of a new terminal size so it issues an SSH WindowChange. */
  resize: (cols: number, rows: number) => void
  /** Close the socket; the backend tears down the SSH PTY (no leak). */
  close: () => void
}

/**
 * Open an interactive terminal into a container on a registered server.
 *
 * Same-origin WebSocket carries the session cookie automatically. `shell`
 * defaults server-side to `/bin/sh` when omitted. Returns a connection handle
 * for input / resize / close. Output is delivered as binary chunks via
 * `handlers.onData`.
 */
export function openContainerTerminal(
  serverId: string,
  containerId: string,
  handlers: TerminalHandlers,
  shell?: TerminalShell,
  team?: string,
): TerminalConnection {
  const qs = terminalQuery(shell)
  return openTerminalWS(
    `/api/servers/${serverId}/containers/${encodeURIComponent(containerId)}/terminal${qs}`,
    handlers,
    team,
  )
}

/**
 * Build the terminal WS query string. Carries the active UI locale so the server
 * can localize WS close-reason messages — the browser can't set custom headers on
 * a WS upgrade, so locale travels as a query param (Accept-Language is the
 * server-side fallback).
 */
function terminalQuery(shell?: TerminalShell): string {
  const qs = new URLSearchParams()
  if (shell) qs.set('shell', shell)
  qs.set('locale', currentLocale())
  return `?${qs.toString()}`
}

/**
 * Open an interactive **host shell** on a registered server (SSH → login shell, no container).
 *
 * This is the default target of "open the server's terminal". Same-origin WebSocket carries the
 * session cookie. `shell` defaults server-side to `/bin/sh` when omitted.
 */
export function openServerTerminal(
  serverId: string,
  handlers: TerminalHandlers,
  shell?: TerminalShell,
  team?: string,
): TerminalConnection {
  const qs = terminalQuery(shell)
  return openTerminalWS(`/api/servers/${serverId}/terminal${qs}`, handlers, team)
}

/** Shared WS wiring for both host-shell and container terminals (path is the only difference). */
function openTerminalWS(path: string, handlers: TerminalHandlers, team?: string): TerminalConnection {
  const split = path.indexOf('?')
  const base = split < 0 ? path : path.slice(0, split)
  const query = split < 0 ? '' : path.slice(split)
  const shell = new URLSearchParams(query).get('shell') ?? undefined
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:'
  const headers = team ? { 'X-Pipewright-Team': team } : undefined
  let state: 'upgrade' | 'starting' | 'ws' | 'http' | 'closed' = 'upgrade'
  const isClosed = (): boolean => state === 'closed'
  let socket: WebSocket | undefined
  let timer: ReturnType<typeof setTimeout> | undefined
  let sessionID: string | undefined
  let seq = 0
  let queuedBytes = 0
  let writing = false
  let inputEnded = false
  const queue: Array<{ data?: Uint8Array; cols?: number; rows?: number }> = []
  const controller = new AbortController()
  const request = async <T>(
    method: 'GET' | 'POST',
    url: string,
    body?: unknown,
    closeSignal: AbortSignal | null = controller.signal,
  ): Promise<T> => {
    const call = new AbortController()
    const abort = (): void => call.abort()
    closeSignal?.addEventListener('abort', abort, { once: true })
    if (closeSignal?.aborted) call.abort()
    const deadline = setTimeout(abort, 20000)
    try {
      const options = { headers, signal: call.signal, throwOnUnauthorized: true, handleUnauthorized: () => !isClosed() }
      return await (method === 'GET' ? http.get<T>(url, options) : http.post<T>(url, body, options))
    } finally {
      clearTimeout(deadline)
      closeSignal?.removeEventListener('abort', abort)
    }
  }
  const encoder = new TextEncoder()
  const bytesToBase64 = (data: Uint8Array): string => {
    let raw = ''
    for (const byte of data) raw += String.fromCharCode(byte)
    return btoa(raw)
  }
  const removeSession = (): void => {
    if (!sessionID) return
    const id = sessionID
    sessionID = undefined
    void http.delete(`${base}/sessions/${id}`, {
      headers, throwOnUnauthorized: true, handleUnauthorized: () => false, keepalive: true,
    }).catch(() => {})
  }
  const stop = (reason?: string): void => {
    if (state === 'closed') return
    state = 'closed'
    clearTimeout(timer)
    controller.abort()
    queue.length = 0
    queuedBytes = 0
    try { socket?.close() } catch { /* already closed */ }
    removeSession()
    if (reason) handlers.onClose?.(reason)
  }
  const explain = (err: unknown, creating = false): string => {
    if (creating && err instanceof HttpError && [404, 405, 501].includes(err.status) && !err.apiError) {
      return t('serverTerminal.transportUpdateRequired')
    }
    return err instanceof Error ? err.message : t('labels.terminalSessionEnded')
  }
  const flush = async (): Promise<void> => {
    if (writing || state !== 'http' || !sessionID) return
    writing = true
    try {
      while (queue.length && state === 'http' && sessionID) {
        const item = queue.shift()!
        queuedBytes -= item.data?.byteLength ?? 0
        await request('POST', `${base}/sessions/${sessionID}/input`, {
          seq: ++seq,
          ...(item.data ? { data: bytesToBase64(item.data) } : { cols: item.cols, rows: item.rows }),
        })
      }
    } catch (err) {
      if (!isClosed() && err instanceof HttpError && err.status === 410 && err.apiError?.code === 'terminal_ended') {
        // EOF can precede a queued resize/input. Nothing was written: stop the
        // queue, but let poll render the remaining output before closing.
        inputEnded = true
        queue.length = 0
        queuedBytes = 0
      } else if (!isClosed()) stop(t('serverTerminal.inputUncertain'))
    } finally { writing = false }
  }
  const enqueue = (item: { data?: Uint8Array; cols?: number; rows?: number }): void => {
    if (state !== 'http' || !sessionID || inputEnded) return
    const size = item.data?.byteLength ?? 0
    if (queuedBytes + size > 256 * 1024 || queue.length >= 1024) { stop(t('serverTerminal.inputUncertain')); return }
    // Coalesce adjacent unsent events without changing input/resize order.
    const last = queue[queue.length - 1]
    if (!item.data && last && !last.data) queue[queue.length - 1] = item
    else if (item.data && last?.data && last.data.byteLength + size <= 16 * 1024) {
      // Batch keys waiting on a round trip without crossing a resize barrier.
      const joined = new Uint8Array(last.data.byteLength + size)
      joined.set(last.data)
      joined.set(item.data, last.data.byteLength)
      last.data = joined
      queuedBytes += size
    } else { queue.push(item); queuedBytes += size }
    void flush()
  }
  const poll = async (): Promise<void> => {
    let after = 0
    let failures = 0
    while (state === 'http' && sessionID) {
      try {
        const out = await request<{ data: string; next: number; closed: boolean; reason: string }>(
          'GET', `${base}/sessions/${sessionID}?after=${after}`,
        )
        if (state !== 'http') return
        failures = 0
        if (!Number.isSafeInteger(out.next) || out.next < after) throw new Error('Invalid terminal cursor')
        const data = Uint8Array.from(atob(out.data), c => c.charCodeAt(0))
        if (out.next !== after + data.length) throw new Error('Invalid terminal output')
        if (data.length) await handlers.onData(data)
        if (state !== 'http') return
        after = out.next // ACK only after xterm consumed the bytes.
        if (out.closed) { stop(out.reason || t('labels.terminalSessionEnded')); return }
      } catch (err) {
        if (isClosed()) return
        if (err instanceof HttpError && (err.status === 0 || err.status === 408 || err.status === 504) && failures++ < 2) {
          await new Promise<void>(resolve => {
            const finish = (): void => {
              clearTimeout(retry)
              controller.signal.removeEventListener('abort', finish)
              resolve()
            }
            const retry = setTimeout(finish, 250 * failures)
            controller.signal.addEventListener('abort', finish, { once: true })
            if (controller.signal.aborted) finish()
          })
          continue
        }
        stop(explain(err)); return
      }
    }
  }
  const fallback = async (): Promise<void> => {
    if (state !== 'upgrade') return
    state = 'http' // Lock first: a late onopen must never send start.
    clearTimeout(timer)
    try { socket?.close() } catch { /* connecting */ }
    try {
      const requestId = Array.from(globalThis.crypto.getRandomValues(new Uint8Array(24)), n => n.toString(16).padStart(2, '0')).join('')
      // The server may already have started the terminal. Keep this bounded
      // response alive after close so the returned ID can be deleted.
      const created = await request<{ id: string }>('POST', `${base}/sessions`, { requestId, shell }, null)
      if (typeof created?.id !== 'string' || !/^[A-Za-z0-9_-]{1,128}$/.test(created.id)) {
        throw new Error(t('serverTerminal.transportUpdateRequired'))
      }
      sessionID = created.id
      if (state !== 'http') { removeSession(); return }
      handlers.onTransport?.('http')
      handlers.onOpen?.()
      void poll()
    } catch (err) { if (!isClosed()) stop(explain(err, true)) }
  }
  // WebSocket upgrades cannot send a custom team header. Reuse the HTTP
  // transport for scoped sessions, with the same team on every request.
  if (team) void fallback()
  else try {
    socket = new WebSocket(`${proto}//${location.host}${base}/ws-v2${query}`)
    socket.binaryType = 'arraybuffer'
    timer = setTimeout(() => { void fallback() }, 3000)
    socket.onopen = () => {
      if (state !== 'upgrade') { socket?.close(); return }
      state = 'starting' // Irreversible BEFORE send: never replay a started terminal.
      clearTimeout(timer)
      try { socket!.send(JSON.stringify({ type: 'start' })) } catch { stop(t('labels.terminalSessionEnded')); return }
      timer = setTimeout(() => stop(t('serverTerminal.readyTimeout')), 15000)
    }
    socket.onmessage = ev => {
      if (state === 'starting') {
        if (typeof ev.data !== 'string') { stop(t('labels.terminalSessionEnded')); return }
        try {
          if ((JSON.parse(ev.data) as { type?: string }).type !== 'ready') throw new Error('ready')
        } catch { stop(t('labels.terminalSessionEnded')); return }
        state = 'ws'; clearTimeout(timer)
        handlers.onTransport?.('websocket'); handlers.onOpen?.()
      } else if (state === 'ws') {
        if (ev.data instanceof ArrayBuffer) void handlers.onData(new Uint8Array(ev.data))
        else if (typeof ev.data === 'string') void handlers.onData(encoder.encode(ev.data))
      }
    }
    socket.onclose = ev => {
      if (state === 'upgrade') { void fallback(); return }
      if (state === 'starting' || state === 'ws') stop(ev.reason || t('labels.terminalSessionEnded'))
    }
    socket.onerror = () => { /* onclose or upgrade deadline selects the transport */ }
  } catch { void fallback() }
  return {
    send(data): void {
      if (state === 'ws') { socket?.send(data); return }
      if (state !== 'http' || !sessionID) return
      const bytes = encoder.encode(data)
      for (let offset = 0; offset < bytes.length; offset += 16 * 1024) enqueue({ data: bytes.slice(offset, offset + 16 * 1024) })
    },
    resize(cols, rows): void {
      cols = Math.max(1, Math.min(1000, Math.floor(cols)))
      rows = Math.max(1, Math.min(1000, Math.floor(rows)))
      if (!Number.isFinite(cols) || !Number.isFinite(rows)) return
      if (state === 'ws') socket?.send(JSON.stringify({ type: 'resize', cols, rows }))
      else enqueue({ cols, rows })
    },
    close(): void { stop() },
  }
}

export interface ExecutionAssignment { teamId: string; hostKey: string; assignedAt: number }
export async function getExecutionAssignment(id: string, options: HttpOptions): Promise<ExecutionAssignment | null> {
  const result = await http.get<{ assignment: ExecutionAssignment | null }>(
    `/api/servers/${encodeURIComponent(id)}/execution-assignment`,
    options,
  )
  return result.assignment
}

export async function setExecutionAssignment(id: string, hostKey: string, options: HttpOptions): Promise<ExecutionAssignment | null> {
  const result = await http.put<{ assignment: ExecutionAssignment | null }>(
    `/api/servers/${encodeURIComponent(id)}/execution-assignment`,
    { hostKey },
    options,
  )
  return result.assignment
}
