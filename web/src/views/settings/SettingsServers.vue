<script setup lang="ts">
import ResourceUsageButton from '../../components/ResourceUsageButton.vue'
import { ref, computed, onBeforeUnmount, watch } from 'vue'
import PermissionGate from '../../components/PermissionGate.vue'
import AppSelect from '../../components/ui/AppSelect.vue'
import { usePermissionStore } from '../../stores/permissions'
import { useSessionStore } from '../../stores/session'
import {
  listServers,
  createServer,
  updateServer,
  deleteServer,
  testServer,
} from '../../api/servers'
import type {
  Server,
  CreateServerInput,
  UpdateServerInput,
  ServerTestResult,
} from '../../api/servers'
import { listCredentials } from '../../api/credentials'
import type { Credential } from '../../api/credentials'
import { HttpError, type HttpOptions } from '../../api/http'
import { useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import ServiceLogViewer from '../../components/ops/ServiceLogViewer.vue'
import ServiceOpsPanel from '../../components/ops/ServiceOpsPanel.vue'
import ContainerAiPanel from '../../components/ops/ContainerAiPanel.vue'
import ServerExecutionAssignment from '../../components/ops/ServerExecutionAssignment.vue'

const session=useSessionStore(),permissions=usePermissionStore()
const createQuery={action:"server.create",resourceId:"",create:true}
const permits=(action:string,id:string)=>permissions.allowed(permissions.activeTeam,{action,resourceId:id})
const executionQueries=(s:Server,action="server.use")=>[{action,resourceId:s.id},{action:"credential.use",resourceId:s.credentialId}]
const executable=(s:Server,action="server.use")=>executionQueries(s,action).every(q=>permissions.allowed(permissions.activeTeam,q))
let generation=0,loadRequest=0
let requests = new AbortController()

function requestOptions(): HttpOptions {
  const team = permissions.activeTeam
  return {
    signal: requests.signal,
    headers: session.user?.multiTenant ? { 'X-Pipewright-Team': team } : undefined,
    throwOnUnauthorized: true,
  }
}

onBeforeUnmount(() => {
  generation++
  requests.abort()
})
const router = useRouter()
const { t } = useI18n()
const aiTargets = ref<string[] | null>(null)
const aiQuery = { action: 'opschat.create', resourceId: 'new-resource', create: true }
const canOpenAI = computed(() => permissions.allowed(permissions.activeTeam, aiQuery))

function openAI(server: Server): void {
  if (canOpenAI.value && permits('server.inspect', server.id) && executable(server)) {
    aiTargets.value = [server.id]
  }
}

watch(canOpenAI, (allowed) => {
  if (!allowed) aiTargets.value = null
})

// ─── state ──────────────────────────────────────────────────────────────────

type LoadState = 'idle' | 'loading' | 'error'

const loadState = ref<LoadState>('idle')
const loadError = ref('')
const servers = ref<Server[]>([])

// SSH credentials available to bind (ssh_key private key, or ssh_password login password).
const sshCredentials = ref<Credential[]>([])

// ─── add / edit modal ───────────────────────────────────────────────────────

const modalOpen = ref(false)
const modalMode = ref<'add' | 'edit'>('add')
const editingId = ref<string | null>(null)

const form = ref({
  name: '',
  host: '',
  port: 22,
  user: '',
  credentialId: '',
})

const formErrors = ref({
  name: '',
  host: '',
  port: '',
  user: '',
  credentialId: '',
})

const formBanner = ref('')
const formSubmitting = ref(false)

const saveQueries=computed(()=>[modalMode.value==='add'?createQuery:{action:'server.edit',resourceId:editingId.value??''},{action:'credential.use',resourceId:form.value.credentialId}])
const canSave=computed(()=>saveQueries.value.every(q=>permissions.allowed(permissions.activeTeam,q)))
const visibleServers=computed(()=>servers.value.filter(s=>permits('server.inspect',s.id)))
const credentialOptions=computed(()=>sshCredentials.value.map(c=>({value:c.id,label:c.name})))

// ─── delete confirm ─────────────────────────────────────────────────────────

const deleteModalOpen = ref(false)
const deletingServer = ref<Server | null>(null)
const deleteSubmitting = ref(false)
const deleteBanner = ref('')

// ─── test connection ────────────────────────────────────────────────────────

const testingId = ref<string | null>(null)
const testResults = ref<Record<string, ServerTestResult>>({})

// ─── service logs viewer (Story 6-2, FR-16) ──────────────────────────────────

const logsModalOpen = ref(false)
const logsServer = ref<Server | null>(null)

function openLogsModal(s: Server): void {
  if(!executable(s))return
  logsServer.value = s
  logsModalOpen.value = true
}

function closeLogsModal(): void {
  logsModalOpen.value = false
  logsServer.value = null
}

// ─── service operations panel (Story 6-3, FR-17) ─────────────────────────────

const opsModalOpen = ref(false)
const opsServer = ref<Server | null>(null)

function openOpsModal(s: Server): void {
  if(!executable(s))return
  opsServer.value = s
  opsModalOpen.value = true
}

function closeOpsModal(): void {
  opsModalOpen.value = false
  opsServer.value = null
}

// ─── container terminal (Story 6-4, FR-18) ───────────────────────────────────
// 升级为独立全屏「AI 运维终端」页(左终端 / 右 AI 助手),替代旧内联弹窗。

function openTerminal(s: Server): void {
 if(!executable(s,"server.terminal"))return
  // 全屏终端在**新标签页**打开,保留当前服务器列表页(终端是长会话,不该顶掉原页面)。
  const route = router.resolve({
    name: 'server-terminal',
    params: { id: s.id },
    query: session.user?.multiTenant ? { team: permissions.activeTeam } : undefined,
  })
  window.open(route.href, '_blank', 'noopener')
}

// ─── helpers ────────────────────────────────────────────────────────────────

const hasSSHCredentials = computed(() => sshCredentials.value.length > 0)

function credentialLabel(id: string): string {
  const c = sshCredentials.value.find((c) => c.id === id)
  return c ? c.name : t('settingsServers.credentialDeleted')
}

// ─── data loading ────────────────────────────────────────────────────────────

async function loadServers(): Promise<void> {
  const current=generation,request=++loadRequest
  const options = requestOptions()
  loadState.value = 'loading'
  loadError.value = ''
  try {
    const [srv,creds]=await Promise.allSettled([listServers(options),listCredentials(options)])
    if(current!==generation||request!==loadRequest)return
    if(srv.status==='rejected')throw srv.reason
    servers.value=srv.value
    sshCredentials.value=creds.status==='fulfilled'?creds.value.filter(c=>c.type==='ssh_key'||c.type==='ssh_password'):[]
    loadState.value = 'idle'
  } catch (err) {
    if(current!==generation||request!==loadRequest)return
    servers.value=[];sshCredentials.value=[];testResults.value={}
    if (err instanceof HttpError) {
      if (err.status === 0) {
        loadError.value = t('settingsServers.errLoadConn')
      } else if (err.apiError?.code === 'vault_unconfigured') {
        loadError.value = t('settingsServers.errVaultUnconfigured')
      } else {
        loadError.value = err.apiError?.message ?? t('settingsServers.errLoadStatus', { status: err.status })
      }
    } else {
      loadError.value = t('settingsServers.errLoadRetry')
    }
    loadState.value = 'error'
  }
}

watch(()=>[session.user?.userId,session.user?.username,session.user?.multiTenant,session.user?.mustChangePassword,session.isNetworkError,permissions.activeTeam],()=>{
 requests.abort()
 requests = new AbortController()
 generation++;servers.value=[];sshCredentials.value=[];testResults.value={};modalOpen.value=false;deleteModalOpen.value=false;logsModalOpen.value=false;opsModalOpen.value=false;aiTargets.value=null;editingId.value=null;deletingServer.value=null;logsServer.value=null;opsServer.value=null;formSubmitting.value=false;deleteSubmitting.value=false;testingId.value=null
 if(session.user&&session.user.multiTenant!==undefined&&!session.user.mustChangePassword&&!session.isNetworkError&&(!session.user.multiTenant||permissions.activeTeam))void loadServers()
},{immediate:true,flush:'sync'})

// ─── modal open / close ─────────────────────────────────────────────────────

function openAddModal(): void {
 if(!permissions.allowed(permissions.activeTeam,createQuery))return
  modalMode.value = 'add'
  editingId.value = null
  form.value = {
    name: '',
    host: '',
    port: 22,
    user: '',
    credentialId: sshCredentials.value[0]?.id ?? '',
  }
  clearFormErrors()
  formBanner.value = ''
  modalOpen.value = true
}

function openEditModal(s: Server): void {
 if(!permits("server.edit",s.id))return
  modalMode.value = 'edit'
  editingId.value = s.id
  form.value = {
    name: s.name,
    host: s.host,
    port: s.port,
    user: s.user,
    credentialId: s.credentialId,
  }
  clearFormErrors()
  formBanner.value = ''
  modalOpen.value = true
}

function closeModal(): void {
  if (formSubmitting.value) return
  modalOpen.value = false
}

// ─── form validation ─────────────────────────────────────────────────────────

function clearFormErrors(): void {
  formErrors.value = { name: '', host: '', port: '', user: '', credentialId: '' }
}

function validateForm(): boolean {
  clearFormErrors()
  let ok = true
  if (!form.value.name.trim()) {
    formErrors.value.name = t('settingsServers.errNameRequired')
    ok = false
  }
  if (!form.value.host.trim()) {
    formErrors.value.host = t('settingsServers.errHostRequired')
    ok = false
  }
  if (!form.value.user.trim()) {
    formErrors.value.user = t('settingsServers.errUserRequired')
    ok = false
  }
  if (!Number.isInteger(form.value.port) || form.value.port < 1 || form.value.port > 65535) {
    formErrors.value.port = t('settingsServers.errPortRange')
    ok = false
  }
  if (!form.value.credentialId) {
    formErrors.value.credentialId = t('settingsServers.errCredentialRequired')
    ok = false
  }
  return ok
}

// ─── form submit ─────────────────────────────────────────────────────────────

async function handleFormSubmit(): Promise<void> {
  if (!canSave.value || formSubmitting.value || !validateForm()) return
 const current=generation
  formSubmitting.value = true
  formBanner.value = ''
  try {
    if (modalMode.value === 'add') {
      const payload: CreateServerInput = {
        name: form.value.name.trim(),
        host: form.value.host.trim(),
        port: form.value.port,
        user: form.value.user.trim(),
        credentialId: form.value.credentialId,
      }
      const created = await createServer(payload, requestOptions())
      if(current!==generation)return
      servers.value = [created, ...servers.value]
    } else if (editingId.value) {
      const payload: UpdateServerInput = {
        name: form.value.name.trim(),
        host: form.value.host.trim(),
        port: form.value.port,
        user: form.value.user.trim(),
        credentialId: form.value.credentialId,
      }
      const updated = await updateServer(editingId.value, payload, requestOptions())
      if(current!==generation)return
      servers.value = servers.value.map((s) => (s.id === updated.id ? updated : s))
      delete testResults.value[updated.id]
    }
    modalOpen.value = false
  } catch (err) {
    if(current!==generation)return
    if (err instanceof HttpError) {
      if (err.status === 0) {
        formBanner.value = t('settingsServers.errConnRetry')
      } else {
        formBanner.value = err.apiError?.message ?? t('settingsServers.errSaveStatus', { status: err.status })
      }
    } else {
      formBanner.value = t('settingsServers.errSaveRetry')
    }
  } finally {
    if(current===generation)formSubmitting.value = false
  }
}

// ─── delete ──────────────────────────────────────────────────────────────────

function openDeleteModal(s: Server): void {
 if(!permits("server.delete",s.id))return
  deletingServer.value = s
  deleteBanner.value = ''
  deleteModalOpen.value = true
}

function closeDeleteModal(): void {
  if (deleteSubmitting.value) return
  deleteModalOpen.value = false
  deletingServer.value = null
}

async function confirmDelete(): Promise<void> {
  if (!deletingServer.value || deleteSubmitting.value || !permits("server.delete",deletingServer.value.id)) return
 const current=generation
  deleteSubmitting.value = true
  deleteBanner.value = ''
  const id = deletingServer.value.id
  try {
    await deleteServer(id, requestOptions())
    if(current!==generation)return
    servers.value = servers.value.filter((s) => s.id !== id)
    delete testResults.value[id]
    deleteModalOpen.value = false
    deletingServer.value = null
  } catch (err) {
    if(current!==generation)return
    if (err instanceof HttpError) {
      if (err.status === 0) {
        deleteBanner.value = t('settingsServers.errConnRetry')
      } else {
        deleteBanner.value = err.apiError?.message ?? t('settingsServers.errDeleteStatus', { status: err.status })
      }
    } else {
      deleteBanner.value = t('settingsServers.errDeleteRetry')
    }
  } finally {
    if(current===generation)deleteSubmitting.value = false
  }
}

// ─── test connection ──────────────────────────────────────────────────────────

async function handleTest(s: Server): Promise<void> {
 if(!executable(s)||testingId.value===s.id)return
 const current=generation
  testingId.value = s.id
  try {
    const result = await testServer(s.id, requestOptions())
    if(current!==generation||!executable(s))return
    testResults.value = { ...testResults.value, [s.id]: result }
  } catch (err) {
    if(current!==generation||!executable(s))return
    let message = t('settingsServers.errTestRetry')
    if (err instanceof HttpError) {
      message = err.apiError?.message ?? t('settingsServers.errTestStatus', { status: err.status })
    }
    testResults.value = {
      ...testResults.value,
      [s.id]: { ok: false, latencyMs: 0, output: '', error: message },
    }
  } finally {
    if (current===generation && testingId.value === s.id) testingId.value = null
  }
}
</script>

<template>
  <div class="servers-root settings-page">
    <ContainerAiPanel v-if="canOpenAI && aiTargets !== null && aiTargets.every(id=>servers.some(s=>s.id===id&&permits('server.inspect',s.id)&&executable(s)))" context="servers" :initial-server-ids="aiTargets" @close="aiTargets = null" />
    <!-- ─── section header ──────────────────────────────────────────────────── -->
    <div class="section-head">
      <div class="section-head-text">
        <h2 class="section-title">{{ t('settingsServers.title') }}</h2>
        <p class="section-desc">
          {{ t('settingsServers.desc') }}
        </p>
      </div>
      <PermissionGate :query="createQuery"><button
        class="btn-primary"
        :disabled="loadState === 'loading' || !hasSSHCredentials"
        :title="!hasSSHCredentials ? t('settingsServers.addDisabledHint') : ''"
        @click="openAddModal"
      >
        <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" aria-hidden="true">
          <path d="M12 5v14M5 12h14" />
        </svg>
        {{ t('settingsServers.addServer') }}
      </button></PermissionGate>
    </div>

    <!-- ─── no-credential hint ────────────────────────────────────────────────── -->
    <div v-if="loadState === 'idle' && !hasSSHCredentials" class="banner banner--warn" role="status">
      <span>{{ t('settingsServers.noCredentialHint') }}</span>
    </div>

    <!-- ─── load error banner ─────────────────────────────────────────────────── -->
    <div v-if="loadState === 'error'" class="banner banner--error" role="alert">
      <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
        <circle cx="12" cy="12" r="9" /><path d="M12 8v4M12 16h.01" />
      </svg>
      <span>{{ loadError }}</span>
      <button class="banner-retry" @click="loadServers">↻ {{ t('settingsServers.retry') }}</button>
    </div>

    <!-- ─── servers panel ─────────────────────────────────────────────────────── -->
    <div class="panel" :class="{ 'panel--loading': loadState === 'loading' }">
      <div class="panel-head">
        <span>{{ t('settingsServers.registeredServers') }}</span>
        <span class="panel-meta" v-if="loadState === 'idle'">{{ t('settingsServers.serverCount', { n: visibleServers.length }) }}</span>
      </div>

      <template v-if="loadState === 'loading'">
        <div class="skel-row" v-for="i in 3" :key="i" aria-hidden="true">
          <div class="skel-bar" />
        </div>
      </template>

      <template v-else-if="loadState === 'idle' && servers.length === 0">
        <div class="empty-row" role="status">{{ t('settingsServers.emptyList') }}</div>
      </template>

      <ul v-else class="server-list">
        <PermissionGate v-for="s in servers" :key="permissions.activeTeam+'/'+s.id" :query="{action:'server.inspect',resourceId:s.id}"><li :id="'usage-server-' + s.id" class="server-row">
          <div class="server-main">
            <div class="server-name">{{ s.name }}</div>
            <div v-if="s.metricsAuthorizationState" class="monitoring-authorization" :title="t('settingsServers.monitoringHint')">
              {{ t(s.metricsAuthorizationState === 'ready' ? 'settingsServers.monitoringReady' : 'settingsServers.monitoringRequired') }}
            </div>
            <div class="server-addr">
              <span class="mono">{{ s.user }}@{{ s.host }}:{{ s.port }}</span>
              <span class="cred-tag">🔑 {{ credentialLabel(s.credentialId) }}</span>
            </div>
            <!-- test result -->
            <div
              v-if="testResults[s.id] && executable(s)"
              class="test-result"
              :class="testResults[s.id].ok ? 'test-result--ok' : 'test-result--fail'"
              role="status"
            >
              <template v-if="testResults[s.id].ok">
                ✓ {{ t('settingsServers.testOk', { ms: testResults[s.id].latencyMs }) }}
                <span class="mono uname">{{ testResults[s.id].output }}</span>
              </template>
              <template v-else>
                ✕ {{ testResults[s.id].error }}
              </template>
            </div>
          </div>
          <div class="server-actions">
            <PermissionGate :query="[...executionQueries(s), aiQuery]"><button class="btn-ghost" @click="openAI(s)">{{ t('opsChat.title') }}</button></PermissionGate>
            <PermissionGate :query="executionQueries(s)"><button class="btn-ghost" :disabled="testingId === s.id" @click="handleTest(s)">
              {{ testingId === s.id ? t('settingsServers.testing') : t('settingsServers.testConnection') }}
            </button></PermissionGate>
            <PermissionGate :query="executionQueries(s)"><button class="btn-ghost" @click="openLogsModal(s)">{{ t('settingsServers.logs') }}</button></PermissionGate>
            <PermissionGate :query="executionQueries(s, 'server.terminal')"><button class="btn-ghost" @click="openTerminal(s)">{{ t('settingsServers.terminal') }}</button></PermissionGate>
            <PermissionGate :query="executionQueries(s)"><button class="btn-ghost" @click="openOpsModal(s)">{{ t('settingsServers.serviceOps') }}</button></PermissionGate>
            <ResourceUsageButton kind="server" :resource-id="s.id" :name="s.name" />
            <PermissionGate :query="{action:'server.edit',resourceId:s.id}"><button class="btn-ghost" @click="openEditModal(s)">{{ t('settingsServers.edit') }}</button></PermissionGate>
            <PermissionGate :query="{action:'server.delete',resourceId:s.id}"><button class="btn-ghost btn-danger" @click="openDeleteModal(s)">{{ t('settingsServers.delete') }}</button></PermissionGate>
          </div>
        </li></PermissionGate>
      </ul>
    </div>

    <Teleport to="body">
    <!-- ─── add / edit modal ──────────────────────────────────────────────────── -->
    <div v-if="modalOpen && (modalMode==='add'?permissions.allowed(permissions.activeTeam,createQuery):permits('server.edit',editingId??''))" class="modal-backdrop settings-dialog" @click.self="closeModal">
      <div class="modal" role="dialog" aria-modal="true" aria-labelledby="server-modal-title">
        <h3 id="server-modal-title" class="modal-title">
          {{ modalMode === 'add' ? t('settingsServers.addServer') : t('settingsServers.editServer') }}
        </h3>

        <div v-if="formBanner" class="banner banner--error" role="alert">{{ formBanner }}</div>

        <form @submit.prevent="handleFormSubmit">
          <label class="field">
            <span class="field-label">{{ t('settingsServers.fieldName') }}</span>
            <input v-model="form.name" class="field-input" type="text" placeholder="web-prod-1" autocomplete="off" />
            <span v-if="formErrors.name" class="field-error">{{ formErrors.name }}</span>
          </label>

          <div class="field-row">
            <label class="field field-grow">
              <span class="field-label">{{ t('settingsServers.fieldHost') }}</span>
              <input v-model="form.host" class="field-input" type="text" placeholder="10.0.0.5" autocomplete="off" />
              <span v-if="formErrors.host" class="field-error">{{ formErrors.host }}</span>
            </label>
            <label class="field field-port">
              <span class="field-label">{{ t('settingsServers.fieldPort') }}</span>
              <input v-model.number="form.port" class="field-input" type="number" min="1" max="65535" />
              <span v-if="formErrors.port" class="field-error">{{ formErrors.port }}</span>
            </label>
          </div>

          <label class="field">
            <span class="field-label">{{ t('settingsServers.fieldUser') }}</span>
            <input v-model="form.user" class="field-input" type="text" placeholder="deploy" autocomplete="off" />
            <span v-if="formErrors.user" class="field-error">{{ formErrors.user }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('settingsServers.fieldCredential') }}</span>
            <AppSelect v-model="form.credentialId" :options="credentialOptions" :placeholder="t('settingsServers.selectCredential')" portal />
            <span v-if="formErrors.credentialId" class="field-error">{{ formErrors.credentialId }}</span>
          </label>

          <div class="modal-actions">
            <button type="button" class="btn-ghost" :disabled="formSubmitting" @click="closeModal">{{ t('settingsServers.cancel') }}</button>
            <PermissionGate :query="saveQueries"><button type="submit" class="btn-primary" :disabled="formSubmitting">
              {{ formSubmitting ? t('settingsServers.saving') : t('settingsServers.save') }}
            </button></PermissionGate>
          </div>
        </form>
        <ServerExecutionAssignment v-if="editingId" :server-id="editingId" />
      </div>
    </div>

    <!-- ─── delete confirm modal ──────────────────────────────────────────────── -->
    <div v-if="deleteModalOpen && deletingServer && permits('server.delete',deletingServer.id)" class="modal-backdrop settings-dialog" @click.self="closeDeleteModal">
      <div class="modal" role="dialog" aria-modal="true" aria-labelledby="server-del-title">
        <h3 id="server-del-title" class="modal-title">{{ t('settingsServers.deleteServer') }}</h3>
        <div v-if="deleteBanner" class="banner banner--error" role="alert">{{ deleteBanner }}</div>
        <p class="modal-text">
          <i18n-t keypath="settingsServers.deleteConfirm" tag="span">
            <template #name><strong>{{ deletingServer?.name }}</strong></template>
          </i18n-t>
        </p>
        <div class="modal-actions">
          <button type="button" class="btn-ghost" :disabled="deleteSubmitting" @click="closeDeleteModal">{{ t('settingsServers.cancel') }}</button>
          <PermissionGate :query="{action:'server.delete',resourceId:deletingServer?.id??''}"><button type="button" class="btn-primary btn-danger" :disabled="deleteSubmitting" @click="confirmDelete">
            {{ deleteSubmitting ? t('settingsServers.deleting') : t('settingsServers.confirmDelete') }}
          </button></PermissionGate>
        </div>
      </div>
    </div>

    <!-- ─── service logs modal (Story 6-2, FR-16) ─────────────────────────────── -->
    <div v-if="logsModalOpen && logsServer && executable(logsServer)" class="modal-backdrop settings-dialog" @click.self="closeLogsModal">
      <div class="modal modal--wide" role="dialog" aria-modal="true" aria-labelledby="server-logs-title">
        <div class="logs-modal-head">
          <h3 id="server-logs-title" class="modal-title">
            {{ t('settingsServers.serviceLogsTitle', { name: logsServer?.name }) }}
          </h3>
          <button type="button" class="btn-ghost" :aria-label="t('settingsServers.close')" @click="closeLogsModal">{{ t('settingsServers.close') }}</button>
        </div>
        <p class="logs-modal-sub mono">
          {{ logsServer?.user }}@{{ logsServer?.host }}:{{ logsServer?.port }}
        </p>
        <ServiceLogViewer
          v-if="logsServer"
          :server-id="logsServer.id"
          :server-name="logsServer.name"
        />
      </div>
    </div>

    <!-- ─── service operations modal (Story 6-3, FR-17) ───────────────────────── -->
    <div v-if="opsModalOpen && opsServer && executable(opsServer)" class="modal-backdrop settings-dialog" @click.self="closeOpsModal">
      <div class="modal" role="dialog" aria-modal="true" aria-labelledby="server-ops-title">
        <div class="logs-modal-head">
          <h3 id="server-ops-title" class="modal-title">
            {{ t('settingsServers.serviceOpsTitle', { name: opsServer?.name }) }}
          </h3>
          <button type="button" class="btn-ghost" :aria-label="t('settingsServers.close')" @click="closeOpsModal">{{ t('settingsServers.close') }}</button>
        </div>
        <p class="logs-modal-sub mono">
          {{ opsServer?.user }}@{{ opsServer?.host }}:{{ opsServer?.port }}
        </p>
        <ServiceOpsPanel
          v-if="opsServer"
          :server-id="opsServer.id"
          :server-name="opsServer.name"
        />
      </div>
    </div>
    </Teleport>
  </div>
</template>

<style scoped>
.monitoring-authorization { font-size: 12px; color: var(--text-secondary); margin-top: 4px; }
.servers-root {
  display: flex;
  flex-direction: column;
  gap: var(--settings-page-gap);
}

.section-head {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  gap: 24px;
}

.section-title {
  font-size: var(--settings-title-size);
  font-weight: 600;
  color: var(--color-text);
}

.section-desc {
  font-size: var(--settings-text-size);
  color: var(--color-faint);
  margin-top: 6px;
  max-width: 60ch;
  line-height: 1.55;
}

.btn-primary {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 8px 14px;
  font-size: var(--settings-label-size);
  font-weight: 600;
  color: #fff;
  background: var(--color-primary);
  border: none;
  border-radius: var(--radius-md);
  cursor: pointer;
  white-space: nowrap;
  transition: filter var(--duration-fast);

  min-height: var(--settings-action-height);
}
.btn-primary:hover:not(:disabled) {
  filter: brightness(1.08);
}
.btn-primary:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

.btn-ghost {
  padding: 6px 12px;
  font-size: var(--settings-label-size);
  font-weight: 500;
  color: var(--color-dim);
  background: transparent;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-sm);
  cursor: pointer;
  transition:
    color var(--duration-fast),
    border-color var(--duration-fast),
    background var(--duration-fast);

  min-height: var(--settings-action-height);
  display: inline-flex;
  align-items: center;
  justify-content: center;
}
.btn-ghost:hover:not(:disabled) {
  color: var(--color-text);
  border-color: var(--color-dim);
}
.btn-ghost:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.btn-danger {
  color: var(--color-danger, #d4503e);
}
.btn-danger:hover:not(:disabled) {
  border-color: var(--color-danger, #d4503e);
  color: var(--color-danger, #d4503e);
}
.btn-primary.btn-danger {
  color: #fff;
  background: var(--color-danger, #d4503e);
}

.banner {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 14px;
  font-size: var(--text-label);
  border-radius: var(--radius-md);
}
.banner--error {
  color: var(--color-danger, #d4503e);
  background: color-mix(in oklch, var(--color-danger, #d4503e) 10%, transparent);
}
.banner--warn {
  color: var(--color-warn, #b88600);
  background: color-mix(in oklch, var(--color-warn, #b88600) 12%, transparent);
}
.banner-retry {
  margin-left: auto;
  background: none;
  border: none;
  color: inherit;
  font-weight: 600;
  cursor: pointer;
}

.panel {
  border: 1px solid var(--color-border);
  border-radius: var(--radius-lg);
  background: var(--color-surface);
  overflow: hidden;
}
.panel--loading {
  opacity: 0.7;
}
.panel-head {
  display: flex;
  justify-content: space-between;
  padding: var(--settings-panel-header);
  font-size: var(--text-label);
  font-weight: 600;
  color: var(--color-dim);
  border-bottom: 1px solid var(--color-border);
}
.panel-meta {
  color: var(--color-faint);
  font-weight: 500;
}

.skel-row {
  padding: 16px 18px;
}
.skel-bar {
  height: 16px;
  border-radius: 4px;
  background: linear-gradient(90deg, var(--color-border) 25%, transparent 50%, var(--color-border) 75%);
  background-size: 200% 100%;
  animation: skel 1.4s ease-in-out infinite;
}
@keyframes skel {
  0% {
    background-position: 200% 0;
  }
  100% {
    background-position: -200% 0;
  }
}

.empty-row {
  padding: var(--settings-empty-padding);
  text-align: center;
  font-size: var(--text-label);
  color: var(--color-faint);
}

.server-list {
  list-style: none;
}
.server-row:target { outline: 2px solid var(--color-primary); outline-offset: -2px; }

.server-row {
  display: flex;
  justify-content: space-between;
  align-items: flex-start;
  gap: 16px;
  padding: 16px 18px;
  border-bottom: 1px solid var(--color-border);

  flex-wrap: wrap;
}
.server-row:last-child {
  border-bottom: none;
}
.server-main {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
}
.server-name {
  font-size: var(--text-body);
  font-weight: 600;
  color: var(--color-text);
}
.server-addr {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 12px;
  font-size: var(--text-label);
  color: var(--color-faint);
}
.mono {
  font-family: var(--font-mono, ui-monospace, monospace);
}
.cred-tag {
  color: var(--color-dim);
}
.test-result {
  margin-top: 6px;
  font-size: var(--text-label);
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  align-items: baseline;
}
.test-result--ok {
  color: var(--color-success, #2e8b57);
}
.test-result--fail {
  color: var(--color-danger, #d4503e);
}
.uname {
  color: var(--color-faint);
  font-size: 0.85em;
  word-break: break-all;
}
.server-actions {
  display: flex;
  gap: 8px;
  flex-shrink: 1;

  flex-wrap: wrap;
  justify-content: flex-end;
}

/* modal */
.modal-backdrop {
  position: fixed;
  inset: 0;
  background: color-mix(in oklch, var(--color-text) 40%, transparent);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px;
  z-index: 100;
}
.modal {
  width: 100%;
  max-width: 440px;
  background: var(--color-surface);
  border: 1px solid var(--color-border);
  border-radius: var(--radius-lg);
  padding: var(--settings-dialog-padding);
  display: flex;
  flex-direction: column;
  gap: 16px;
  box-shadow: var(--shadow-lg, 0 24px 60px rgba(0, 0, 0, 0.24));
}
.modal--wide {
  max-width: min(960px, 92vw);
}
.logs-modal-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}
.logs-modal-sub {
  font-size: 0.78rem;
  color: var(--color-dim);
  margin-top: -8px;
}
.modal-title {
  font-size: var(--settings-dialog-title-size);
  font-weight: 600;
  color: var(--color-text);
}
.modal-text {
  font-size: var(--settings-text-size);
  color: var(--color-dim);
  line-height: 1.5;
}
.modal-actions {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  margin-top: 4px;
}

.field {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-bottom: 14px;
}
.field-row {
  display: flex;
  gap: 12px;
}
.field-grow {
  flex: 1;
}
.field-port {
  width: 96px;
}
.field-label {
  font-size: var(--settings-label-size);
  font-weight: 500;
  color: var(--color-dim);
}
.field-input {
  padding: 8px 12px;
  font-size: var(--settings-text-size);
  color: var(--color-text);
  background: var(--color-bg, var(--color-surface));
  border: 1px solid var(--color-border);
  border-radius: var(--radius-sm);
  transition: border-color var(--duration-fast);

  min-height: var(--settings-control-height);
}
.field-input:focus {
  outline: none;
  border-color: var(--color-primary);
}
.field-error {
  font-size: var(--settings-help-size);
  color: var(--color-danger, #d4503e);
}
</style>
