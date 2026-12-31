<!--
  ServerStatus.vue — Story 6-1: 多机状态总览(FR-15,服务器层资源指标)

  在一个面板看所有已登记服务器的 CPU 负载 / 内存 / 磁盘使用,免逐台 SSH。
    · 登记服务器列表来自 4-1;指标经 6-1 批量端点并行采集(每台独立)。
    · 某台不可达 → 该卡灰显 + 人读错误,不连累其它台。
    · 某指标缺失(跨平台 best-effort,如 macOS 无 free)→ 该行「不可用」。
    · 「刷新」重取(指标实时、不落库)。

  这是一个**新增**的总览入口,不动 4-1 SettingsServers CRUD、6-2 日志入口。
-->
<script setup lang="ts">
import AgentPool from '../components/delivery/AgentPool.vue'
import {useSessionStore} from '../stores/session'
import {useDeliveryText} from '../components/delivery/text'
const deliveryUser=useSessionStore()
const {t:dt}=useDeliveryText()
const showAgents=ref(false)
const canManageAgents=computed(()=>deliveryUser.user && (!deliveryUser.user.multiTenant || deliveryUser.user.instanceAdmin))
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import {useIdentityRequestScope} from '../composables/useAuthorizedRequestScope'
import {usePermission} from '../composables/usePermission'
import {usePermissionStore} from '../stores/permissions'
import PermissionGate from '../components/PermissionGate.vue'
import { useI18n } from 'vue-i18n'
import { Robot, Refresh } from '@vicons/tabler'
import { getAllServerMetrics, listServers, type ServerMetrics, type Server } from '../api/servers'
import { HttpError } from '../api/http'
import ServerMetricsCard from '../components/ops/ServerMetricsCard.vue'
import ContainerAiPanel from '../components/ops/ContainerAiPanel.vue'
import AppButton from '../components/ui/AppButton.vue'
import EmptyState from '../components/ui/EmptyState.vue'
import ErrorState from '../components/ui/ErrorState.vue'
import SkeletonBlock from '../components/ui/SkeletonBlock.vue'

type LoadState = 'idle' | 'loading' | 'error'

const { t } = useI18n()
const aiTargets = ref<string[] | null>(null)
const permissions=usePermissionStore()
const aiQuery={action:'opschat.create',resourceId:'new-resource',create:true}
const aiPermission=usePermission(aiQuery)
function canOpenAI(ids: string[]) {
  return scope.active() && aiPermission.allowed.value &&
    ids.every(id => permissions.allowed(permissions.activeTeam, { action: 'server.inspect', resourceId: id }))
}
function openAI(ids: string[]) {
  if (canOpenAI(ids)) aiTargets.value = ids
}
watch(() => aiTargets.value === null || canOpenAI(aiTargets.value), (allowed) => {
  if (!allowed) aiTargets.value = null
}, { flush: 'sync' })

const loadState = ref<LoadState>('idle')
const loadError = ref('')
const metrics = ref<ServerMetrics[]>([])
/** serverId → 展示名(来自登记列表,用于卡片标题)。 */
const nameById = ref<Map<string, string>>(new Map())

/** 首次加载尚无数据时显示骨架;刷新时保留旧数据(stale-while-revalidate)。 */
const refreshing = ref(false)

const visibleMetrics=computed(()=>metrics.value.filter(m=>permissions.allowed(permissions.activeTeam,{action:"server.inspect",resourceId:m.serverId})))
const reachableCount = computed(() => visibleMetrics.value.filter((m) => m.reachable).length)
const totalCount = computed(() => visibleMetrics.value.length)

function displayName(m: ServerMetrics): string {
  return nameById.value.get(m.serverId) ?? m.serverId
}

async function load(): Promise<void> {
  if(!scope.active()||loadState.value==='loading')return
  const firstLoad = metrics.value.length === 0
  loadState.value = 'loading'
  loadError.value = ''
  if (!firstLoad) refreshing.value = true
  try {
    // 并行:登记列表(取展示名)+ 批量指标。互不阻塞。
    const [servers, items] = await Promise.all([
      loadServerNames(),
      scope.run(()=>getAllServerMetrics(scope.requestOptions)),
    ])
    if(!scope.active())return
    nameById.value = servers
    metrics.value = items
    loadState.value = 'idle'
  } catch (err) {
    if(!scope.active())return
    if (err instanceof HttpError) {
      loadError.value =
        err.status === 0
          ? t('serverStatus.errConnect')
          : (err.apiError?.message ?? t('serverStatus.errLoadStatus', { status: err.status }))
    } else {
      loadError.value = t('serverStatus.errLoadRetry')
    }
    loadState.value = 'error'
  } finally {
    refreshing.value = false
  }
}

async function loadServerNames(): Promise<Map<string, string>> {
  const servers: Server[] = await scope.run(()=>listServers(scope.requestOptions))
  const m = new Map<string, string>()
  for (const s of servers) m.set(s.id, s.name)
  return m
}

// ─── 自动刷新 ────────────────────────────────────────────────────────────────
// 指标实时、不落库,这里定时轮询(stale-while-revalidate:旧数据留屏、后台静默重取)。
// 标签页隐藏时暂停(省 SSH;终端常在新标签开,这页可能被晾在后台),回到前台立即补一次。
const REFRESH_INTERVAL_MS = 12_000
let pollTimer: ReturnType<typeof setInterval> | null = null

function startPolling(): void {
  if (pollTimer !== null) return
  pollTimer = setInterval(() => {
    // 上一轮还在飞 / 出错重试中就跳过这拍,避免叠请求。
    if (loadState.value !== 'loading') void load()
  }, REFRESH_INTERVAL_MS)
}

function stopPolling(): void {
  if (pollTimer !== null) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

function onVisibilityChange(): void {
  if (document.hidden) {
    stopPolling()
  } else {
    void load() // 回前台立即补一次,再恢复轮询
    startPolling()
  }
}

const scope=useIdentityRequestScope(()=>{metrics.value=[];nameById.value=new Map();aiTargets.value=null;loadError.value='';stopPolling()})
onMounted(() => {
  void load()
  startPolling()
  document.addEventListener('visibilitychange', onVisibilityChange)
})

onUnmounted(() => {
  stopPolling()
  document.removeEventListener('visibilitychange', onVisibilityChange)
})
</script>

<template>
  <div class="server-status">
    <header v-if="!canManageAgents || !showAgents" class="view-header">
      <div class="view-header__text">
        <h1 class="view-title">{{ t('serverStatus.title') }}</h1>
        <p class="view-sub">
          {{ t('serverStatus.subtitle') }}
          <span v-if="totalCount > 0" class="view-sub__count">
            · {{ t('serverStatus.reachableSummary', { reachable: reachableCount, total: totalCount }) }}
          </span>
          <span class="view-sub__count">· {{ t('serverStatus.autoRefresh', { n: 12 }) }}</span>
        </p>
      </div>
      <div class="view-header__actions">
        <PermissionGate :query="aiQuery"><AppButton variant="ai" @click="openAI([])">
          <Robot class="action-icon" aria-hidden="true" />{{ t('opsChat.title') }}
        </AppButton></PermissionGate>
        <AppButton
          variant="default"
          :loading="loadState === 'loading'"
          @click="load"
        >
          <Refresh
            v-if="loadState !== 'loading'"
            class="action-icon"
            aria-hidden="true"
          />{{ t('common.refresh') }}
        </AppButton>
      </div>
    </header>

    <div v-if="canManageAgents" class="dl-tabs">
      <button type="button" :aria-pressed="!showAgents" @click="showAgents=false">{{dt('servers')}}</button>
      <button type="button" :aria-pressed="showAgents" @click="showAgents=true">{{dt('agents')}}</button>
    </div>
    <AgentPool :ssh="visibleMetrics.map(m=>({id:m.serverId,name:displayName(m),reachable:m.reachable}))" v-if="canManageAgents && showAgents" :key="permissions.activeTeam"/>
    <template v-else>
    <!-- Initial loading skeletons -->
    <div
      v-if="loadState === 'loading' && metrics.length === 0"
      class="metrics-grid"
      aria-busy="true"
      :aria-label="t('serverStatus.loadingAria')"
    >
      <div v-for="n in 3" :key="n" class="skeleton-card">
        <SkeletonBlock :height="20" width="50%" />
        <SkeletonBlock :height="14" width="80%" />
        <SkeletonBlock :height="14" width="80%" />
      </div>
    </div>

    <!-- Load error (whole-page; metrics endpoint unreachable / 5xx) -->
    <ErrorState
      v-else-if="loadState === 'error'"
      :title="t('serverStatus.errTitle')"
      :description="loadError"
      @retry="load"
    />

    <!-- Empty: no registered servers -->
    <EmptyState
      v-else-if="metrics.length === 0"
      :title="t('serverStatus.emptyTitle')"
      :description="t('serverStatus.emptyDesc')"
    />

    <!-- Metrics grid (per-host cards) -->
    <div v-else class="metrics-grid" :aria-busy="refreshing || undefined">
      <PermissionGate v-for="m in metrics" :key="m.serverId" :query="{action:'server.inspect',resourceId:m.serverId}"><ServerMetricsCard
        :name="displayName(m)"
        :metrics="m"
      >
        <template #actions>
          <PermissionGate :query="aiQuery"><AppButton variant="ai" @click="openAI([m.serverId])">
            <Robot class="action-icon" aria-hidden="true" />{{ t('opsChat.title') }}
          </AppButton></PermissionGate>
        </template>
      </ServerMetricsCard></PermissionGate>
    </div>
    <ContainerAiPanel v-if="aiTargets !== null" context="overview" :initial-server-ids="aiTargets" @close="aiTargets = null" />
    </template>
  </div>
</template>

<style scoped>
.server-status .dl-tabs{margin-block:0}
.server-status {
  display: flex;
  flex-direction: column;
  gap: 24px;
}

.view-header {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
}
.view-header__text {
  display: flex;
  flex: 1 1 240px;
  min-width: 0;
  flex-direction: column;
  gap: 4px;
}
.view-header__actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  min-width: 0;
}
.action-icon {
  width: 18px;
  height: 18px;
  flex: none;
}
.view-title {
  margin: 0;
  font-size: var(--text-h1, 1.5rem);
  font-weight: 700;
  color: var(--color-text);
}
.view-sub {
  margin: 0;
  font-size: var(--text-label);
  color: var(--color-dim);
}
.view-sub__count {
  color: var(--color-faint);
  font-variant-numeric: tabular-nums;
}

.metrics-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(min(280px, 100%), 1fr));
  gap: 16px;
  transition: opacity var(--duration-fast) var(--ease-out-expo);
}
.metrics-grid[aria-busy='true'] {
  opacity: 0.65;
}

.skeleton-card {
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 18px;
  border: 1px solid var(--color-line);
  border-radius: var(--rounded-lg);
  background: var(--color-surface);
}
</style>
