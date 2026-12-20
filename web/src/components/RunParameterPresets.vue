<script setup lang="ts">
import {computed, ref, watch} from 'vue'
import {useI18n} from 'vue-i18n'
import {NSelect} from 'naive-ui'
import {deleteParameterPreset, getParameterPresets, saveParameterPreset, type ParamDef, type RunParameterPresets} from '../api/parameters'
import {configRevisionOf} from '../api/configRevision'
import {HttpError} from '../api/http'
import {useConfirm} from '../composables/useConfirm'
import {useIdentityRequestScope} from '../composables/useAuthorizedRequestScope'
import {usePermission} from '../composables/usePermission'
import {useProjectConfigCommit} from '../composables/useProjectConfigRevisions'
import PermissionGate from './PermissionGate.vue'
import TypedRunParams from './TypedRunParams.vue'

const props = defineProps<{projectId: string; disabled?: boolean; manageOnly?: boolean; definitions?: ParamDef[]}>()
const values = defineModel<Record<string, string>>({required: true})
const {t} = useI18n()
const confirm = useConfirm()
const commitConfig = useProjectConfigCommit()
const editQuery = computed(() => ({action: 'pipeline.edit', resourceId: props.projectId}))
const edit = usePermission(editQuery)
const run = usePermission(() => ({action: 'run.start', resourceId: props.projectId, create: true}))
const data = ref<RunParameterPresets>()
const revision = ref<string>()
const selected = ref<string | null>(null)
const status = ref('')
const error = ref(false)
const busy = ref(false)
const form = ref<{id: string; name: string}>()
const confirming = ref(false)
const mayRead = computed(() => props.manageOnly ? edit.allowed.value : run.allowed.value)

const scope = useIdentityRequestScope(() => {
  data.value = undefined
  revision.value = undefined
  selected.value = null
  form.value = undefined
  status.value = ''
}, () => mayRead.value)

const current = computed(() => data.value?.items.find(item => item.id === selected.value))
const options = computed(() => data.value?.items.map(item => ({
  value: item.id,
  label: item.needsReview ? t('projectPanels.parameters.presetStaleName', {name: item.name}) : item.name,
})) ?? [])
const permittedValues = computed(() => Object.fromEntries((data.value?.allowedKeys ?? [])
  .filter(key => Object.hasOwn(values.value, key) && values.value[key].trim() !== '')
  .map(key => [key, values.value[key]])))
const canSave = computed(() => edit.allowed.value && !!revision.value && Object.keys(permittedValues.value).length > 0)
const locked = computed(() => props.disabled || busy.value || confirming.value)
const visible = computed(() => mayRead.value && (props.manageOnly || !!options.value.length || (edit.allowed.value && !!data.value?.allowedKeys.length) || error.value))
const managementFields = computed(() => props.manageOnly ? (props.definitions ?? []).filter(def => data.value?.allowedKeys.includes(def.key)) : [])

function show(message: string, failed = false) {
  status.value = message
  error.value = failed
}

async function load() {
  const id = props.projectId
  const response = await scope.run(() => getParameterPresets(id, scope.requestOptions))
  if (id !== props.projectId || !scope.active()) return
  data.value = response
  revision.value = configRevisionOf(response)
  if (selected.value && !response.items.some(item => item.id === selected.value)) selected.value = null
}

watch(mayRead, async allowed => {
  if (!allowed || !scope.active()) return
  try {
    await load()
    if (props.manageOnly && scope.active()) {
      values.value = Object.fromEntries(managementFields.value.filter(def => def.default !== '').map(def => [def.key, def.default]))
    }
  } catch {
    if (scope.active()) show(t('projectPanels.parameters.presetLoadFailed'), true)
  }
}, {immediate: true})

watch(() => edit.allowed.value, allowed => {
  if (!allowed) form.value = undefined
})

function apply(id: string | null) {
  if (locked.value || !scope.active()) return
  selected.value = id
  form.value = undefined
  show('')
  const item = current.value
  if (!item) return
  if (item.needsReview || !item.values) {
    show(t('projectPanels.parameters.presetReview'), true)
    return
  }
  values.value = {...values.value, ...item.values}
  show(t('projectPanels.parameters.presetApplied'))
}

function openForm(editSelected: boolean) {
  if (!scope.active() || locked.value || !canSave.value) return
  const item = editSelected ? current.value : undefined
  form.value = {id: item?.id ?? '', name: item?.name ?? ''}
  show('')
}

async function reportMutationError(err: unknown) {
  if (!scope.active()) return
  if (err instanceof HttpError && err.apiError?.code === 'parameter_preset_name_taken') {
    show(t('projectPanels.parameters.presetNameTaken'), true)
    return
  }
  if (err instanceof HttpError && ['revision_conflict', 'config_revision_required'].includes(err.apiError?.code ?? '')) {
    show(t('projectPanels.parameters.presetConflict'), true)
    try { await load() } catch { /* Preserve the conflict and the current run form. */ }
    return
  }
  show(t('projectPanels.parameters.presetSaveFailed'), true)
}

async function save() {
  const expected = revision.value
  const input = form.value
  if (!scope.active() || !canSave.value || locked.value || !expected || !input?.name.trim()) return
  busy.value = true
  try {
    const result = await scope.run(() => saveParameterPreset(props.projectId, {
      ...input, values: permittedValues.value,
    }, expected, scope.requestOptions))
    commitConfig(props.projectId, expected, result)
    form.value = undefined
    show(t('projectPanels.parameters.presetSaved'))
    try {
      await load()
      selected.value = result.id
    } catch {
      revision.value = undefined
    }
  } catch (err) {
    await reportMutationError(err)
  } finally {
    busy.value = false
  }
}

async function remove() {
  const item = current.value
  const expected = revision.value
  if (!scope.active() || locked.value || !edit.allowed.value || !item || !expected) return
  confirming.value = true
  try {
    const ok = await confirm.open({
      title: t('projectPanels.parameters.presetDelete'),
      body: t('projectPanels.parameters.presetDeleteBody', {name: item.name}),
    })
    if (!ok || !scope.active() || !edit.allowed.value || props.disabled) return
    const result = await scope.run(() => deleteParameterPreset(props.projectId, item.id, expected, scope.requestOptions))
    commitConfig(props.projectId, expected, result)
    selected.value = null
    form.value = undefined
    show(t('projectPanels.parameters.presetDeleted'))
    try { await load() } catch { revision.value = undefined }
  } catch (err) {
    await reportMutationError(err)
  } finally {
    confirming.value = false
  }
}
</script>

<template>
  <div v-if="visible" class="parameter-presets">
    <div class="preset-row">
      <NSelect
        v-if="options.length"
        :value="selected"
        :options="options"
        :disabled="locked"
        :placeholder="t('projectPanels.parameters.presetSelect')"
        :input-props="{ 'aria-label': t('projectPanels.parameters.presetSelect') }"
        clearable
        @update:value="apply"
      />
      <PermissionGate :query="editQuery">
        <div v-if="data?.allowedKeys.length || current" class="preset-actions">
          <button v-if="data?.allowedKeys.length" type="button" :disabled="locked || !canSave" @click="openForm(false)">
            {{ t('projectPanels.parameters.presetSaveAs') }}
          </button>
          <button v-if="current" type="button" :disabled="locked || !canSave" @click="openForm(true)">
            {{ t('projectPanels.parameters.presetUpdate') }}
          </button>
          <button v-if="current" type="button" :disabled="locked || !revision" @click="remove">
            {{ t('projectPanels.parameters.presetDelete') }}
          </button>
        </div>
      </PermissionGate>
    </div>
    <fieldset v-if="managementFields.length" :disabled="locked" class="preset-values">
      <TypedRunParams :defs="managementFields" v-model="values" />
    </fieldset>
    <p v-else-if="manageOnly && data && !options.length">{{ t('projectPanels.parameters.presetEnableHint') }}</p>
    <div v-if="form && edit.allowed.value" class="preset-row">
      <input v-model="form.name" :aria-label="t('projectPanels.parameters.presetName')" :placeholder="t('projectPanels.parameters.presetName')" maxlength="64" autocomplete="off" :disabled="locked" @keydown.enter.stop.prevent="save" />
      <button type="button" :disabled="locked || !canSave || !form.name.trim()" @click="save">{{ t('projectPanels.parameters.presetSave') }}</button>
      <button type="button" :disabled="locked" @click="form = undefined">{{ t('projectPanels.parameters.presetCancel') }}</button>
    </div>
    <p v-if="status" :role="error ? 'alert' : 'status'" :class="{error}">{{ status }}</p>
  </div>
</template>

<style scoped>
.parameter-presets { display: grid; gap: 8px; }
.preset-row { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; }
.preset-row > :first-child.n-select, .preset-row > input { flex: 1 1 170px; min-width: 0; }
.preset-actions { display: flex; gap: 6px; flex-wrap: wrap; }
.preset-values { margin: 0; padding: 0; border: 0; min-width: 0; }
button, input { font: inherit; color: var(--color-text); border: 1px solid var(--color-border); background: var(--color-card); border-radius: var(--rounded-md); padding: 6px 10px; min-height: 34px; }
button { cursor: pointer; }
button:disabled { color: var(--color-dim); cursor: default; }
button:not(:disabled):hover { border-color: var(--color-primary); }
button:focus-visible, input:focus-visible { outline: 2px solid var(--color-primary); outline-offset: 2px; }
p { margin: 0; color: var(--color-muted); }
.error { color: var(--color-danger); }
@media (max-width: 600px) {
  button, input { min-height: 44px; }
}
</style>
