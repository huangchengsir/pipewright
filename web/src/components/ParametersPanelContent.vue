<script setup lang="ts">
/**
 * ParametersPanel — 项目级「类型化运行参数定义」编辑器(P0 typed params)。
 *
 * 自包含卡片,自管载入/保存 /api/projects/{id}/parameters。定义一组参数
 * (key/label/type/default/options/required);手动触发弹窗据此渲染类型化控件并校验。
 * 无定义 = 触发回退自由 KV(向后兼容)。嵌于 TriggersPanel(ConcurrencyPanel 之后)。
 */
import { ref, computed, onMounted, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import {
  getParameters,
  saveParameters,
  paramTypeOptions,
  type ParamDef,
  type ParamType,
} from '../api/parameters'
import { HttpError } from '../api/http'
import {useAuthorizedRequestScope} from '../composables/useAuthorizedRequestScope'
import {usePermission} from '../composables/usePermission'
import PermissionGate from './PermissionGate.vue'
import RunParameterPresets from './RunParameterPresets.vue'
import { configRevisionOf } from '../api/configRevision'
import { useProjectConfigRevisionParticipant } from '../composables/useProjectConfigRevisions'

const props = defineProps<{
  projectId: string
}>()

const { t, locale } = useI18n()

// 经组件内 locale 触发重算 → 语言切换时下拉 label 实时更新。
const typeOptions = computed(() => {
  void locale.value
  return paramTypeOptions()
})

interface Row extends ParamDef {
  rid: number
  optionsText: string
}

type LoadState = 'idle' | 'loading' | 'error'
const loadState = ref<LoadState>('idle')
const loadError = ref('')
const rows = ref<Row[]>([])
const savedDefinitions = ref<ParamDef[]>([])
const presetSettingsOpen = ref(false)
const presetSettingsValues = ref<Record<string, string>>({})
const saveSubmitting = ref(false)
const saveBanner = ref('')
const saveSuccess = ref(false)
const configRevision = ref<string>()
const revisionSync = useProjectConfigRevisionParticipant({
  projectId: () => props.projectId,
  read: () => configRevision.value,
  advance: (_from, to) => { configRevision.value = to },
  ready: () => loadState.value === 'idle' && !saveSubmitting.value,
  reload: load,
})

let ridSeq = 0
function toRow(d: ParamDef): Row {
  return {
    rid: ++ridSeq,
    key: d.key,
    label: d.label,
    type: d.type,
    default: d.default,
    options: d.options ?? [],
    optionsText: (d.options ?? []).join(', '),
    required: d.required,
    allowPreset: d.allowPreset,
  }
}

let loadGeneration = 0
async function load(): Promise<void> {
  if (!scope.active()) return
  const generation = ++loadGeneration
  const id = props.projectId
  const initial = revisionSync.isInitialRead(id)
  if (!initial) loadState.value = 'loading'
  loadError.value = ''
  try {
    const definitions = await scope.run(()=>getParameters(id,scope.requestOptions))
    if (!scope.active() || id !== props.projectId || generation !== loadGeneration) return
    if (initial && !revisionSync.canAcceptInitialRead()) return
    configRevision.value = configRevisionOf(definitions)
    savedDefinitions.value = definitions
    rows.value = definitions.map(toRow)
    loadState.value = 'idle'
  } catch (err) {
    if (!scope.active() || id !== props.projectId || generation !== loadGeneration) return
    if (initial) return
    loadState.value = 'error'
    loadError.value = err instanceof HttpError ? err.message : t('projectPanels.parameters.errLoad')
  }
}

function addRow(): void {
  if (!canEdit.value || !scope.active()) return
  rows.value.push(toRow({ key: '', label: '', type: 'string', default: '', options: [], required: false }))
  clearBanner()
}
function removeRow(rid: number): void {
  if (!canEdit.value || !scope.active()) return
  rows.value = rows.value.filter((r) => r.rid !== rid)
  clearBanner()
}
function clearBanner(): void {
  saveBanner.value = ''
  saveSuccess.value = false
}
function onTypeChange(row: Row): void {
  if (row.type !== 'choice') row.optionsText = ''
  if (row.type === 'string') row.allowPreset = false
  clearBanner()
}

async function handleSave(): Promise<void> {
  if (!canSave.value || !scope.active() || saveSubmitting.value) return
  const id = props.projectId
  const previousRevision = configRevision.value
  clearBanner()
  const defs: ParamDef[] = rows.value.map((r) => ({
    key: r.key.trim(),
    label: r.label.trim(),
    type: r.type as ParamType,
    default: r.default,
    options:
      r.type === 'choice'
        ? r.optionsText.split(',').map((s) => s.trim()).filter((s) => s !== '')
        : undefined,
    required: r.required,
    allowPreset: r.type !== 'string' && r.allowPreset === true,
  }))
  saveSubmitting.value = true
  try {
    const definitions = await scope.run(()=>saveParameters(id, defs, configRevision.value,scope.requestOptions))
    if (!scope.active() || id !== props.projectId) return
    revisionSync.committed(previousRevision, definitions, id)
    configRevision.value = configRevisionOf(definitions)
    savedDefinitions.value = definitions
    presetSettingsOpen.value = false
    rows.value = definitions.map(toRow)
    saveSuccess.value = true
    saveBanner.value = t('projectPanels.parameters.savedOk')
  } catch (err) {
    if (!scope.active() || id !== props.projectId) return
    saveSuccess.value = false
    saveBanner.value =
      err instanceof HttpError
        ? (err.apiError?.message ?? t('projectPanels.parameters.errSaveFailed', { status: err.status }))
        : t('projectPanels.parameters.errSaveRetry')
  } finally {
    saveSubmitting.value = false
  }
}

const edit=usePermission({action:'pipeline.edit',resourceId:props.projectId})
const canEdit=computed(()=>edit.allowed.value)
const scope=useAuthorizedRequestScope({action:'pipeline.read',resourceId:props.projectId},()=>{
 loadGeneration++;configRevision.value=undefined;saveBanner.value='';saveSuccess.value=false;rows.value=[]
 savedDefinitions.value=[];presetSettingsOpen.value=false;presetSettingsValues.value={}
})
const canSave=canEdit
onMounted(load)
watch(() => props.projectId, () => {
  savedDefinitions.value = []
  presetSettingsOpen.value = false
  presetSettingsValues.value = {}
  void load()
})
</script>

<template>
  <section class="config-card" aria-labelledby="param-heading">
    <div class="card-head">
      <span class="card-icon" aria-hidden="true">
        <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9">
          <path d="M4 7h16M4 12h16M4 17h10" />
        </svg>
      </span>
      <h2 id="param-heading" class="card-title">{{ t('projectPanels.parameters.title') }}</h2>
      <span class="card-sub">{{ t('projectPanels.parameters.sub') }}</span>
    </div>

    <div class="card-body card-body--pad">
      <p v-if="loadState === 'loading'" class="muted">{{ t('projectPanels.parameters.loading') }}</p>
      <p v-else-if="loadState === 'error'" class="err" role="alert">{{ loadError }}</p>

      <template v-else>
        <p v-if="rows.length === 0" class="muted empty">
          {{ t('projectPanels.parameters.empty') }}
        </p>

        <div v-for="row in rows" :key="row.rid" class="param-def">
          <button class="def-del" :aria-label="t('projectPanels.parameters.removeParamAria')" @click="removeRow(row.rid)" :disabled="!canEdit">✕</button>
          <div class="def-grid">
            <label class="def-fld">
              <span class="def-lbl">{{ t('projectPanels.parameters.keyLabel') }}</span>
              <input v-model="row.key" class="def-input is-mono" :placeholder="t('projectPanels.parameters.keyPlaceholder')" autocomplete="off" @input="clearBanner" :disabled="!canEdit" />
            </label>
            <label class="def-fld">
              <span class="def-lbl">{{ t('projectPanels.parameters.labelLabel') }}</span>
              <input v-model="row.label" class="def-input" :placeholder="t('projectPanels.parameters.labelPlaceholder')" autocomplete="off" @input="clearBanner" :disabled="!canEdit" />
            </label>
            <label class="def-fld def-fld--type">
              <span class="def-lbl">{{ t('projectPanels.parameters.typeLabel') }}</span>
              <select v-model="row.type" class="def-input" @change="onTypeChange(row)" :disabled="!canEdit">
                <option v-for="opt in typeOptions" :key="opt.value" :value="opt.value">{{ opt.label }}</option>
              </select>
            </label>
          </div>
          <div class="def-grid">
            <label v-if="row.type === 'boolean'" class="def-fld">
              <span class="def-lbl">{{ t('projectPanels.parameters.defaultLabel') }}</span>
              <select v-model="row.default" class="def-input" @change="clearBanner" :disabled="!canEdit">
                <option value="false">false</option>
                <option value="true">true</option>
              </select>
            </label>
            <label v-else class="def-fld">
              <span class="def-lbl">{{ t('projectPanels.parameters.defaultLabel') }}</span>
              <input
                v-model="row.default"
                class="def-input"
                :type="row.type === 'number' ? 'number' : 'text'"
                :placeholder="t('projectPanels.parameters.defaultPlaceholder')"
                autocomplete="off"
                @input="clearBanner"
              :disabled="!canEdit" />
            </label>
            <label v-if="row.type === 'choice'" class="def-fld def-fld--grow">
              <span class="def-lbl">{{ t('projectPanels.parameters.optionsLabel') }}</span>
              <input v-model="row.optionsText" class="def-input is-mono" :placeholder="t('projectPanels.parameters.optionsPlaceholder')" autocomplete="off" @input="clearBanner" :disabled="!canEdit" />
            </label>
            <label class="def-req">
              <input v-model="row.required" type="checkbox" @change="clearBanner" :disabled="!canEdit" />
              <span>{{ t('projectPanels.parameters.required') }}</span>
            </label>
          </div>
          <label v-if="row.type !== 'string'" class="def-req">
            <input v-model="row.allowPreset" type="checkbox" @change="clearBanner" :disabled="!canEdit" />
            <span>{{ t('projectPanels.parameters.presetAllow') }}</span>
          </label>
        </div>

        <button class="link-add" @click="addRow" :disabled="!canEdit">{{ t('projectPanels.parameters.addParam') }}</button>

        <p v-if="saveBanner" class="banner" :class="saveSuccess ? 'banner--ok' : 'banner--err'" role="status">{{ saveBanner }}</p>

        <div class="save-row">
          <PermissionGate :query="{action:'pipeline.edit',resourceId:props.projectId}">
            <button type="button" class="link-add" :aria-expanded="presetSettingsOpen" @click="presetSettingsOpen = !presetSettingsOpen">
              {{ t('projectPanels.parameters.presetManage') }}
            </button>
          </PermissionGate>
          <PermissionGate :query="{action:'pipeline.edit',resourceId:props.projectId}"><button class="btn-primary" :disabled="!canSave || saveSubmitting" :aria-busy="saveSubmitting" @click="handleSave">
            <span v-if="saveSubmitting" class="spinner" aria-hidden="true" />
            {{ saveSubmitting ? t('projectPanels.parameters.saving') : t('projectPanels.parameters.save') }}
          </button></PermissionGate>
        </div>
        <RunParameterPresets
          v-if="presetSettingsOpen && canEdit"
          :key="props.projectId"
          :project-id="props.projectId"
          :definitions="savedDefinitions"
          :disabled="saveSubmitting"
          manage-only
          v-model="presetSettingsValues"
        />
      </template>
    </div>
  </section>
</template>

<style scoped>
.config-card { border: 1px solid var(--color-border); border-radius: 8px; background: var(--color-card); overflow: hidden; }
.card-head { display: flex; align-items: center; gap: 8px; padding: 14px 16px; border-bottom: 1px solid var(--color-border); flex-wrap: wrap; }
.card-icon { display: grid; place-items: center; width: 26px; height: 26px; border-radius: var(--rounded-md); background: var(--color-primary-soft); color: var(--color-primary); flex: none; }
.card-title { font-size: 14px; font-weight: 650; color: var(--color-text); }
.card-sub { font-size: 0.76rem; color: var(--color-faint); flex: 1; min-width: 0; }
.card-body--pad { padding: 16px; display: flex; flex-direction: column; gap: 12px; }

.muted { margin: 0; font-size: 0.82rem; color: var(--color-faint); }
.muted.empty { line-height: 1.55; }
.err { margin: 0; font-size: 0.82rem; color: var(--color-danger, #dc2626); }

.param-def {
  position: relative;
  border: 1px solid var(--color-border);
  border-left: 3px solid var(--color-primary);
  border-radius: var(--rounded-md);
  background: var(--color-inset);
  padding: 11px 12px;
  display: flex;
  flex-direction: column;
  gap: 9px;
}
.def-del {
  position: absolute; top: 8px; right: 8px;
  width: 22px; height: 22px; border: none; background: none;
  color: var(--color-faint); cursor: pointer; border-radius: 5px;
}
.def-del:hover { color: var(--color-danger, #dc2626); background: var(--color-card); }
.def-grid { display: grid; grid-template-columns: 1fr 1fr auto; gap: 9px; align-items: end; }
.def-fld { display: flex; flex-direction: column; gap: 4px; min-width: 0; }
.def-fld--type { width: 96px; }
.def-fld--grow { grid-column: 2 / 4; }
.def-lbl { font-size: 0.7rem; font-weight: 600; color: var(--color-faint); }
.def-input {
  height: 32px; padding: 0 9px;
  border: 1px solid var(--color-border-strong); border-radius: var(--rounded-md);
  background: var(--color-card); color: var(--color-text);
  font: inherit; font-size: 0.82rem; outline: none; width: 100%;
}
.def-input:focus { border-color: var(--color-primary); box-shadow: 0 0 0 2px var(--color-primary-soft); }
.is-mono { font-family: var(--font-mono, ui-monospace, monospace); font-size: 0.78rem; }
.def-req { display: inline-flex; align-items: center; gap: 6px; font-size: 0.78rem; color: var(--color-dim); height: 32px; white-space: nowrap; }

.link-add {
  align-self: flex-start; background: none; border: none;
  color: var(--color-primary); font: inherit; font-size: 0.8rem; font-weight: 600; cursor: pointer; padding: 0;
}
.link-add:hover { text-decoration: underline; }

.banner { margin: 0; font-size: 0.8rem; font-weight: 500; }
.banner--ok { color: var(--color-success, #16a34a); }
.banner--err { color: var(--color-danger, #dc2626); }

.save-row { display: flex; flex-wrap: wrap; gap: 8px; justify-content: flex-end; }
.btn-primary {
  display: inline-flex; align-items: center; gap: 7px; height: 34px; padding: 0 16px;
  border: none; background: var(--color-primary); color: #fff;
  font-family: var(--font-sans); font-size: 0.83rem; font-weight: 600;
  border-radius: var(--rounded); cursor: pointer;
  box-shadow: none;
  transition: background-color var(--duration-fast), transform var(--duration-fast); white-space: nowrap;
}
.btn-primary:hover:not(:disabled) { background: var(--color-primary-press); transform: translateY(-1px); }
.btn-primary:disabled { opacity: 0.45; cursor: not-allowed; transform: none; box-shadow: none; }
.spinner { display: inline-block; width: 13px; height: 13px; border: 2px solid rgba(255,255,255,0.35); border-top-color: #fff; border-radius: var(--rounded-full); animation: spin 0.7s linear infinite; flex-shrink: 0; }
@keyframes spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .spinner { animation: none; border-top-color: currentColor; } }
@media (max-width: 640px) {
 input:not([type="checkbox"]):not([type="radio"]), select, textarea { min-height: 44px; font-size: 16px; min-width: 0; box-sizing: border-box; }
 button { min-height: 44px; white-space: normal; }
 .def-grid { grid-template-columns: minmax(0, 1fr); }
 .def-fld--type { width: 100%; }
 .def-fld--grow { grid-column: auto; }
 .def-del { min-width: 44px; } }
</style>
