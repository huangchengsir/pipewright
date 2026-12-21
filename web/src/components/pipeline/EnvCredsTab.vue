<script setup lang="ts">
/**
 * EnvCredsTab — 环境与凭据 tab (Story 2.4).
 * Environment list (name + default target servers + env vars) + image-registry
 * binding (type + url + vault credential). Edits a local Environment[] copy and emits
 * `update`; the parent (ProjectPipeline) owns save.
 *
 * Secret env vars / registry credentials reference a vault credentialId — plaintext is
 * never entered, stored, or shown; only the server-computed mask appears.
 */
import { ref, computed, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import type {
  Environment,
  BuildVar,
  RegistryType,
} from '../../api/pipelineSettings'
import type { Credential } from '../../api/credentials'
import type { Server } from '../../api/servers'
import AppSelect from '../ui/AppSelect.vue'
import ImportVariableGroup from './ImportVariableGroup.vue'

interface Props {
  environments: Environment[]
  credentials: Credential[]
  servers?: Server[]
  disabled?: boolean
}
const props = defineProps<Props>()

const { t } = useI18n()

const emit = defineEmits<{
  update: [environments: Environment[]]
}>()

// ─── Local editable copy ────────────────────────────────────────────────────────

let keySeq = 0
interface VarRow extends BuildVar {
  _key: number
}
interface EnvRow {
  _key: number
  id: string
  name: string
  targetServerIds: string[]
  envVars: VarRow[]
  registryType: RegistryType | ''
  registryUrl: string
  registryCredentialId: string
}

function toEnvRow(e: Environment): EnvRow {
  return {
    _key: keySeq++,
    id: e.id,
    name: e.name,
    targetServerIds: [...e.targetServerIds],
    envVars: e.envVars.map((v) => ({ ...v, _key: keySeq++ })),
    registryType: e.imageRegistry.type,
    registryUrl: e.imageRegistry.url,
    registryCredentialId: e.imageRegistry.credentialId ?? '',
  }
}

const envs = ref<EnvRow[]>(props.environments.map(toEnvRow))

watch(
  () => props.environments,
  (list) => {
    if (envsKey(list) === envsKey(compose())) return
    envs.value = list.map(toEnvRow)
  },
)

const REGISTRY_TYPES = computed<Array<{ key: RegistryType; label: string }>>(() => [
  { key: 'harbor', label: 'Harbor' },
  { key: 'acr', label: t('pipelinePanels.envRegistryAcr') },
  { key: 'dockerhub', label: 'Docker Hub' },
  { key: 'custom', label: t('pipelinePanels.envRegistryCustom') },
])
const vaultOptions = computed(() => props.credentials.map((c) => ({ value: c.id, label: `${c.name} · ${c.maskedValue}` })))
const registryOptions = computed(() => [
  { value: '', label: t('pipelinePanels.envRegistryUnbound') },
  ...REGISTRY_TYPES.value.map((r) => ({ value: r.key, label: r.label })),
])
const registryCredentialOptions = computed(() => [
  { value: '', label: t('pipelinePanels.envRegistryCredOptional') },
  ...props.credentials
    .filter((c) => c.type === 'registry')
    .map((c) => ({ value: c.id, label: `${c.name} · ${c.maskedValue}` })),
])
const environmentRows = computed(() => {
  const servers = props.servers ?? []
  const visibleServerIds = new Set(servers.map((server) => server.id))
  const registryCredentialIds = new Set(registryCredentialOptions.value.map((option) => option.value))
  return envs.value.map((env) => {
    const registryCredentialUnavailable = !registryCredentialIds.has(env.registryCredentialId)
    return {
      env,
      serverOptions: [
        ...servers.map((server) => ({ id: server.id, name: server.name, host: server.host, unavailable: false })),
        ...[...new Set(env.targetServerIds)]
          .filter((id) => !visibleServerIds.has(id))
          .map((id) => ({ id, name: id, host: '', unavailable: true })),
      ],
      registryCredentialUnavailable,
      registryCredentialOptions: registryCredentialUnavailable
        ? [...registryCredentialOptions.value, {
            value: env.registryCredentialId,
            label: t('pipelinePanels.envRegistryCredUnavailable', { id: env.registryCredentialId }),
          }]
        : registryCredentialOptions.value,
    }
  })
})

// ─── Compose + emit on change ───────────────────────────────────────────────────

function compose(): Environment[] {
  return envs.value.map((e) => ({
    id: e.id,
    name: e.name,
    targetServerIds: [...e.targetServerIds],
    envVars: e.envVars.map(({ _key, ...v }) => {
      void _key
      return v
    }),
    imageRegistry: {
      type: e.registryType,
      url: e.registryUrl.trim(),
      credentialId: e.registryCredentialId || undefined,
    },
  }))
}

// 规范化内容键用于跳过父组件的等价回写,保留输入行的 _key 和焦点;
// 同时防止本地变更与父组件之间的重复 emit。
function envsKey(list: Environment[]): string {
  return JSON.stringify(
    list.map((e) => ({
      id: e.id ?? '',
      name: e.name,
      targetServerIds: (e.targetServerIds ?? []).map((s) => s.trim()).filter(Boolean),
      envVars: e.envVars.map((v) => ({
        id: v.id ?? '',
        key: v.key,
        secret: !!v.secret,
        value: v.value ?? '',
        credentialId: v.credentialId ?? '',
        maskedValue: v.maskedValue ?? '',
        sourceGroupId: v.sourceGroupId ?? '',
      })),
      registryType: e.imageRegistry.type,
      registryUrl: e.imageRegistry.url.trim(),
      registryCredentialId: e.imageRegistry.credentialId || '',
    })),
  )
}

watch(
  envs,
  () => {
    const next = compose()
    if (envsKey(next) !== envsKey(props.environments)) emit('update', next)
  },
  { deep: true },
)

// ─── Env ops ────────────────────────────────────────────────────────────────────

function addEnv(): void {
  envs.value.push({
    _key: keySeq++,
    id: '',
    name: '',
    targetServerIds: [],
    envVars: [],
    registryType: '',
    registryUrl: '',
    registryCredentialId: '',
  })
}

function removeEnv(envKey: number): void {
  envs.value = envs.value.filter((e) => e._key !== envKey)
}

function toggleServer(env: EnvRow, id: string, event: Event): void {
  if (props.disabled) return
  const checked = (event.target as HTMLInputElement).checked
  if (checked && !env.targetServerIds.includes(id)) env.targetServerIds.push(id)
  if (!checked) env.targetServerIds = env.targetServerIds.filter((selected) => selected !== id)
}

function addVar(env: EnvRow, secret: boolean): void {
  env.envVars.push({
    _key: keySeq++,
    id: '',
    key: '',
    secret,
    value: secret ? undefined : '',
    credentialId: secret ? '' : undefined,
  })
}

function addGroupVariables(env: EnvRow, copies: BuildVar[]): void {
  env.envVars.push(...copies.map((value) => ({ ...value, _key: keySeq++ })))
}

function removeVar(env: EnvRow, rowKey: number): void {
  env.envVars = env.envVars.filter((v) => v._key !== rowKey)
}

function setVariableCredential(row: VarRow, credentialId: string): void {
  if (props.disabled || row.credentialId === credentialId) return
  row.credentialId = credentialId
  row.maskedValue = undefined
}

function toggleSecret(row: VarRow): void {
  if (props.disabled) return
  row.secret = !row.secret
  row.maskedValue = undefined
  if (row.secret) {
    row.value = undefined
    row.credentialId = ''
  } else {
    row.credentialId = undefined
    row.value = ''
  }
}

function maskFor(row: VarRow): string {
  if (row.maskedValue) return row.maskedValue
  const c = props.credentials.find((x) => x.id === row.credentialId)
  return c ? c.maskedValue : '••••'
}
</script>

<template>
  <div class="env-root">
    <!-- ─── Environments ────────────────────────────────────────────────────── -->
    <section class="env-section">
      <header class="card-head">
        <span class="card-ic" aria-hidden="true">
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9"><rect x="3" y="3" width="18" height="18" rx="2"/><path d="M3 9h18M9 21V9"/></svg>
        </span>
        {{ t('pipelinePanels.envEnvironments') }}
        <span class="card-sub">{{ t('pipelinePanels.envCardSub') }}</span>
        <button type="button" class="head-add" :disabled="disabled" @click="addEnv">{{ t('pipelinePanels.envAddEnv') }}</button>
      </header>

      <div v-if="!envs.length" class="env-empty">
        <p>{{ t('pipelinePanels.envEmpty') }}</p>
        <button type="button" class="addbtn" :disabled="disabled" @click="addEnv">
          <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" aria-hidden="true"><path d="M12 5v14M5 12h14"/></svg>
          {{ t('pipelinePanels.envAddFirst') }}
        </button>
      </div>

      <article v-for="{ env, serverOptions, registryCredentialOptions: credentialOptions, registryCredentialUnavailable } in environmentRows" :key="env._key" class="env">
        <header class="env-h">
          <input
            v-model="env.name"
            class="env-name"
            type="text"
            :placeholder="t('pipelinePanels.envNamePlaceholder')"
            :aria-label="t('pipelinePanels.envNameAria')"
            :disabled="disabled"
          >
          <button
            type="button"
            class="env-del"
            :aria-label="t('pipelinePanels.envDelAria')"
            :disabled="disabled"
            @click="removeEnv(env._key)"
          >
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="M3 6h18M8 6V4h8v2M6 6l1 14h10l1-14"/></svg>
          </button>
        </header>

        <div class="env-body">
          <!-- target servers -->
          <div class="eg">
            <div :id="`env-targets-${env._key}`" class="eg-l">{{ t('pipelinePanels.envTargetServers') }}</div>
            <p :id="`env-targets-hint-${env._key}`" class="eg-hint">{{ t('pipelinePanels.envTargetServersHint') }}</p>
            <p v-if="!servers?.length" class="eg-hint server-empty">{{ t('pipelinePanels.envNoServers') }}</p>
            <div v-if="serverOptions.length" class="server-list" role="group" :aria-labelledby="`env-targets-${env._key}`" :aria-describedby="`env-targets-hint-${env._key}`">
              <label v-for="server in serverOptions" :key="server.id" class="server-row" :class="{ 'server-row--unavailable': server.unavailable, 'server-row--disabled': disabled }">
                <input type="checkbox" :value="server.id" :checked="env.targetServerIds.includes(server.id)" :disabled="disabled" @change="toggleServer(env, server.id, $event)">
                <span class="server-name">{{ server.name }}</span>
                <span v-if="server.unavailable" class="server-status">{{ t('pipelinePanels.envServerUnavailable') }}</span>
                <span v-else class="server-host mono">{{ server.host }}</span>
              </label>
            </div>
          </div>

          <!-- env vars -->
          <div class="eg">
            <div class="eg-l">{{ t('pipelinePanels.envEnvVars') }}</div>
            <p class="eg-hint">{{ t('pipelinePanels.envEnvVarsHint') }}</p>
            <div class="evar-list">
              <div v-for="row in env.envVars" :key="row._key" class="evar-row">
                <input v-model="row.key" class="ev-k mono" type="text" placeholder="KEY" :aria-label="t('pipelinePanels.envVarKeyAria')" :disabled="disabled">
                <AppSelect
                  v-if="row.secret"
                  :model-value="row.credentialId ?? ''"
                  :options="vaultOptions"
                  :placeholder="t('pipelinePanels.envSelectVaultCred')"
                  :aria-label="t('pipelinePanels.envVaultCredAria')"
                  :disabled="disabled"
                  min-width="0"
                  portal
                  @update:model-value="setVariableCredential(row, $event)"
                />
                <input v-else v-model="row.value" class="ev-v mono" type="text" :placeholder="t('pipelinePanels.envVarValuePlaceholder')" :aria-label="t('pipelinePanels.envVarValueAria')" :disabled="disabled">
                <button
                  type="button"
                  class="vfrom"
                  :class="row.secret ? 'vfrom--vault' : 'vfrom--plain'"
                  :disabled="disabled"
                  :title="row.secret ? t('pipelinePanels.envSwitchToPlain') : t('pipelinePanels.envSwitchToVault')"
                  @click="toggleSecret(row)"
                >
                  <template v-if="row.secret">{{ t('pipelinePanels.envVault') }} <span class="mask mono">{{ maskFor(row) }}</span></template>
                  <template v-else>{{ t('pipelinePanels.envPlain') }}</template>
                </button>
                <button type="button" class="ev-del" :aria-label="t('pipelinePanels.envDelVarAria')" :disabled="disabled" @click="removeVar(env, row._key)">
                  <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="M3 6h18M8 6V4h8v2M6 6l1 14h10l1-14"/></svg>
                </button>
              </div>
              <div class="addrow">
                <button type="button" class="addbtn addbtn--sm" :disabled="disabled" @click="addVar(env, false)">{{ t('pipelinePanels.envAddPlainVar') }}</button>
                <button type="button" class="addbtn addbtn--sm addbtn--vault" :disabled="disabled" @click="addVar(env, true)">{{ t('pipelinePanels.envAddVaultSecret') }}</button>
                <ImportVariableGroup :existing="env.envVars" :disabled="disabled" @copied="addGroupVariables(env, $event)" />
              </div>
            </div>
          </div>

          <!-- image registry -->
          <div class="eg">
            <div class="eg-l">
              {{ t('pipelinePanels.envImageRegistry') }}
              <span class="eg-hint">{{ t('pipelinePanels.envRegistryHint') }}</span>
            </div>
            <div class="reg-grid">
              <AppSelect :model-value="env.registryType" :options="registryOptions" :aria-label="t('pipelinePanels.envRegistryTypeAria')" :disabled="disabled" min-width="0" portal @update:model-value="env.registryType = $event as RegistryType | ''" />
              <input
                v-model="env.registryUrl"
                class="ev-v mono"
                type="text"
                :placeholder="t('pipelinePanels.envRegistryUrlPlaceholder')"
                :aria-label="t('pipelinePanels.envRegistryUrlAria')"
                :disabled="disabled || env.registryType === ''"
              >
              <AppSelect
                v-model="env.registryCredentialId"
                :options="credentialOptions"
                :aria-label="t('pipelinePanels.envRegistryCredAria')"
                :disabled="disabled || env.registryType === ''"
                min-width="0"
                portal
              />
            </div>
            <p v-if="registryCredentialUnavailable" class="field-warning" role="status">{{ t('pipelinePanels.envRegistryCredWarning') }}</p>
          </div>
        </div>
      </article>
    </section>

    <!-- ─── Security note ───────────────────────────────────────────────────── -->
    <p class="sec-note">
      <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" aria-hidden="true"><rect x="4" y="11" width="16" height="9" rx="2"/><path d="M8 11V8a4 4 0 0 1 8 0v3"/></svg>
      {{ t('pipelinePanels.envSecNote') }}
    </p>
  </div>
</template>

<style scoped>
.env-root { display: flex; flex-direction: column; gap: 16px; max-width: 980px; }

.env-section { min-width: 0; }
.card-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 9px;
  padding: 13px 18px;
  border-bottom: 1px solid var(--color-border);
  font-size: 0.88rem;
  font-weight: 600;
  color: var(--color-text);
}
.card-ic {
  width: 22px; height: 22px;
  border-radius: 6px;
  background: var(--color-primary-soft);
  color: var(--color-primary);
  display: grid; place-items: center;
  flex: none;
}
.card-ic svg { width: 13px; height: 13px; }
.card-sub { margin-left: 4px; font-size: 0.73rem; color: var(--color-faint); font-weight: 400; }
.head-add {
  margin-left: auto;
  font-size: 0.78rem;
  font-weight: 500;
  color: var(--color-primary);
  background: transparent;
  border: 1px solid var(--color-border-strong);
  border-radius: 7px;
  padding: 5px 11px;
  cursor: pointer;
  font-family: var(--font-sans);
}
.head-add:hover:not(:disabled) { border-color: var(--color-primary); background: var(--color-primary-soft); }
.head-add:focus-visible { outline: 2px solid var(--color-primary); outline-offset: 2px; }
.head-add:disabled { opacity: 0.5; cursor: not-allowed; }

.env-empty { padding: 40px 18px; text-align: center; display: flex; flex-direction: column; align-items: center; gap: 14px; }
.env-empty p { font-size: 0.84rem; color: var(--color-faint); }

/* ─── Single environment ─────────────────────────────────────────────────── */
.env { border-bottom: 1px solid var(--color-border); }
.env:last-of-type { border-bottom: none; }
.env-h {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 12px 18px;
  background: var(--color-card-2);
}
.env-name {
  flex: 1;
  min-width: 0;
  height: 32px;
  border: 1px solid transparent;
  background: transparent;
  color: var(--color-text);
  font-size: 0.9rem;
  font-weight: 600;
  border-radius: 7px;
  padding: 0 8px;
}
.env-name:hover:not(:disabled) { background: var(--color-inset); }
.env-name:focus { outline: none; border-color: var(--color-primary); background: var(--color-inset); box-shadow: 0 0 0 3px var(--color-primary-soft); }
.env-del {
  width: 30px; height: 30px;
  border: 1px solid var(--color-border);
  background: transparent;
  color: var(--color-faint);
  border-radius: 7px;
  cursor: pointer;
  display: grid; place-items: center;
  flex: none;
}
.env-del:hover:not(:disabled) { color: var(--color-red); border-color: var(--color-red-line); }
.env-del:focus-visible { outline: 2px solid var(--color-primary); }

.env-body { padding: 14px 18px; display: flex; flex-direction: column; gap: 16px; }
.eg-l {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  font-size: var(--text-label);
  font-weight: 500;
  color: var(--color-dim);
  margin-bottom: 7px;
}
.eg-hint { font-size: 0.75rem; color: var(--color-faint); font-weight: 400; line-height: 1.5; }
p.eg-hint { margin: 0 0 8px; }
.server-empty { padding: 8px 0; }
.server-list { max-height: 192px; overflow-y: auto; overscroll-behavior: contain; }
.server-row { display: grid; grid-template-columns: 16px minmax(0, 1fr) minmax(0, 1fr); align-items: center; gap: 10px; min-height: 36px; padding: 6px 8px; cursor: pointer; }
.server-row + .server-row { border-top: 1px solid var(--color-border); }
.server-row:hover:not(.server-row--disabled) { background: var(--color-inset); }
.server-row input { width: 16px; height: 16px; margin: 0; accent-color: var(--color-primary); }
.server-row input:focus-visible { outline: 2px solid var(--color-primary); outline-offset: 2px; }
.server-name, .server-host, .server-status { overflow-wrap: anywhere; font-size: 13px; }
.server-name { color: var(--color-text); }
.server-host { color: var(--color-faint); }
.server-status, .field-warning { color: var(--color-amber); }
.server-row--disabled { cursor: not-allowed; opacity: 0.6; }
.field-warning { margin: 8px 0 0; font-size: 0.75rem; line-height: 1.5; }

.eg-input, .ev-k, .ev-v, .ev-sel {
  height: 32px;
  border: 1px solid var(--color-border-strong);
  background: var(--color-inset);
  color: var(--color-text);
  border-radius: 6px;
  padding: 0 10px;
  font-size: 13px;
  width: 100%;
}
.eg-input:focus, .ev-k:focus, .ev-v:focus, .ev-sel:focus { outline: none; border-color: var(--color-primary); box-shadow: 0 0 0 3px var(--color-primary-soft); }
.ev-sel { font-family: var(--font-sans); cursor: pointer; }
.mono { font-family: var(--font-mono); }

.evar-list { display: flex; flex-direction: column; gap: 8px; }
.evar-row { display: grid; grid-template-columns: 160px minmax(0, 1fr) 124px 30px; gap: 8px; align-items: center; }

.vfrom {
  height: 28px;
  border-radius: 7px;
  font-size: 0.69rem;
  font-weight: 500;
  padding: 0 8px;
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  gap: 5px;
  white-space: nowrap;
  font-family: var(--font-sans);
}
.vfrom--plain { color: var(--color-dim); background: var(--color-inset); border: 1px solid var(--color-border); }
.vfrom--vault { color: var(--color-cyan); background: var(--color-cyan-soft); border: 1px solid var(--color-cyan-line); }
.vfrom:hover:not(:disabled) { filter: brightness(1.1); }
.vfrom:focus-visible { outline: 2px solid var(--color-primary); outline-offset: 1px; }
.vfrom .mask { letter-spacing: 0.06em; }

.ev-del {
  width: 28px; height: 28px;
  border: 1px solid var(--color-border);
  background: transparent;
  color: var(--color-faint);
  border-radius: 7px;
  cursor: pointer;
  display: grid; place-items: center;
}
.ev-del:hover:not(:disabled) { color: var(--color-red); border-color: var(--color-red-line); }
.ev-del:focus-visible { outline: 2px solid var(--color-primary); }

.reg-grid { display: grid; grid-template-columns: 150px minmax(0, 1fr) 200px; gap: 8px; }
@media (max-width: 700px) { .reg-grid { grid-template-columns: 1fr; } .evar-row { grid-template-columns: 1fr; } }

.addrow { display: flex; gap: 8px; flex-wrap: wrap; margin-top: 2px; }
.addbtn {
  display: inline-flex; align-items: center; gap: 6px;
  font-size: 13px; font-weight: 500;
  color: var(--color-primary);
  background: transparent;
  border: 1px dashed var(--color-border-strong);
  border-radius: 6px;
  padding: 7px 12px;
  cursor: pointer;
  font-family: var(--font-sans);
}
.addbtn--sm { padding: 5px 10px; font-size: 0.75rem; }
.addbtn:hover:not(:disabled) { border-color: var(--color-primary); background: var(--color-primary-soft); }
.addbtn:focus-visible { outline: 2px solid var(--color-primary); outline-offset: 2px; }
.addbtn--vault { color: var(--color-cyan); }
.addbtn--vault:hover:not(:disabled) { border-color: var(--color-cyan-line); background: var(--color-cyan-soft); }

.sec-note {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.76rem;
  color: var(--color-faint);
  line-height: 1.5;
  padding: 4px 2px;
}
.sec-note svg { color: var(--color-cyan); flex: none; }
.sec-note b { color: var(--color-dim); font-weight: 600; }
@media (max-width: 640px) {

 input:not([type="checkbox"]):not([type="radio"]), select, textarea { min-height: 44px; font-size: 16px; min-width: 0; box-sizing: border-box; }

 button { min-height: 44px; }

 .server-row { grid-template-columns: 16px minmax(0, 1fr); min-height: 44px; }

 .server-host { grid-column: 2; }

 .ev-del { min-width: 44px; } }
</style>
