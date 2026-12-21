<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { http, HttpError } from '../api/http'
import AppButton from './ui/AppButton.vue'

interface Resource { kind: string; name: string; state: string; reason?: string }
interface PreviewRun { id: string; status: string; recordEligible: boolean; recordBlockedBy?: string; resources?: Resource[] }
interface Result { id: string; deleted: boolean; blockedBy?: string; resources: Resource[] }

const emit = defineEmits<{ cleaned: [] }>()
const { t, te } = useI18n()
const dialog = ref<HTMLDialogElement>()
const date = ref('')
const runID = ref('')
const preview = ref<PreviewRun[]>([])
const results = ref<Result[]>([])
const exceeded = ref(false)
const partial = ref(false)
const busy = ref(false)
const error = ref('')
const selection = computed(() => preview.value.filter(run => run.recordEligible).map(run => run.id))
const canPreview = computed(() => !!date.value !== !!runID.value.trim())

function label(key: string) {
  const path = 'issueCapabilities.' + key
  return te(path) ? t(path) : key
}
function clearPreview() {
  preview.value = []
  results.value = []
  exceeded.value = false
  partial.value = false
  error.value = ''
}
function show() {
  clearPreview()
  dialog.value?.showModal()
}
function close() {
  if (!busy.value) dialog.value?.close()
}
function message(problem: unknown): string {
  return problem instanceof HttpError ? problem.apiError?.message ?? label('operationFailed') : label('operationFailed')
}
async function previewCleanup() {
  if (!canPreview.value || busy.value) return
  clearPreview()
  busy.value = true
  try {
    const params = new URLSearchParams()
    if (runID.value.trim()) params.set('runId', runID.value.trim())
    else params.set('before', new Date(date.value + 'T00:00:00').toISOString())
    const data = await http.get<{ runs: PreviewRun[]; truncated: boolean }>(`/api/retention/cleanup-preview?${params}`)
    preview.value = data.runs
    exceeded.value = data.truncated
    if (!data.runs.length) error.value = label('noRuns')
  } catch (problem) {
    error.value = message(problem)
  } finally {
    busy.value = false
  }
}
async function apply() {
  if (!selection.value.length || busy.value) return
  busy.value = true
  error.value = ''
  try {
    const response = await http.post<{ runs: Result[]; partial: boolean }>('/api/retention/cleanup', { runIds: selection.value, confirmed: true })
    results.value = response.runs
    partial.value = response.partial
    if (results.value.some(result => result.deleted)) emit('cleaned')
    const completed = new Set(results.value.filter(result => result.deleted).map(result => result.id))
    preview.value = preview.value.filter(run => !completed.has(run.id))
  } catch (problem) {
    error.value = message(problem)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <AppButton variant="ghost" @click="show">{{ label('runCleanup') }}</AppButton>
  <dialog ref="dialog" class="cleanup-dialog settings-dialog" aria-labelledby="run-cleanup-title" @cancel.prevent="close">
    <header>
      <h2 id="run-cleanup-title">{{ label('runCleanup') }}</h2>
      <AppButton variant="ghost" :disabled="busy" @click="close">{{ t('access.close') }}</AppButton>
    </header>
    <div class="cleanup-body">
      <form @submit.prevent="previewCleanup">
        <label>{{ label('runID') }}<input v-model="runID" maxlength="128" :disabled="busy" @input="clearPreview" /></label>
        <label>{{ label('cutoffDate') }}<input v-model="date" type="date" :disabled="busy" @input="clearPreview" /></label>
        <AppButton type="submit" :disabled="!canPreview" :loading="busy">{{ label('previewCleanup') }}</AppButton>
      </form>
      <p v-if="error" role="alert">{{ error }}</p>
      <p v-if="exceeded">{{ label('firstHundred') }}</p>
      <p v-if="partial" role="status">{{ label('cleanup_incomplete') }}</p>
      <ul v-if="preview.length || results.length" class="cleanup-items">
        <li v-for="result in results" :key="`result-${result.id}`">
          <code>{{ result.id }}</code>
          <span>{{ label(result.deleted ? 'removed' : result.blockedBy ?? 'retained') }}</span>
          <ul v-if="result.resources.length"><li v-for="(resource, index) in result.resources" :key="index">{{ label(resource.kind) }} · {{ resource.name }} · {{ label(resource.reason ?? resource.state) }}</li></ul>
        </li>
        <li v-for="run in preview.filter(item => !results.some(result => result.id === item.id))" :key="run.id">
          <code>{{ run.id }}</code>
          <span>{{ label(run.recordBlockedBy ?? 'eligible') }}</span>
          <ul v-if="run.resources?.length"><li v-for="(resource, index) in run.resources" :key="index">{{ label(resource.kind) }} · {{ resource.name }} · {{ label(resource.reason ?? resource.state) }}</li></ul>
        </li>
      </ul>
    </div>
    <footer v-if="selection.length">
      <span>{{ t('issueCapabilities.cleanupCount', { count: selection.length }) }}</span>
      <AppButton variant="danger" :loading="busy" @click="apply">{{ label('confirmCleanup') }}</AppButton>
    </footer>
  </dialog>
</template>

<style scoped>
.cleanup-dialog { width: min(600px, calc(100vw - 24px)); padding: 0; background: var(--color-card); color: var(--color-text); border: 1px solid var(--color-border); border-radius: 12px; }
.cleanup-dialog::backdrop { background: rgb(0 0 0 / 42%); }
header, footer { display: flex; align-items: center; justify-content: space-between; padding: 10px 16px; gap: 10px; }
header { border-bottom: 1px solid var(--color-border); }
footer { border-top: 1px solid var(--color-border); }
h2 { margin: 0; font-size: 16px; }
.cleanup-body { padding: 12px 16px; }
form { display: flex; flex-wrap: wrap; align-items: end; gap: 8px; }
label { flex: 1 1 120px; display: grid; gap: 4px; }
input { width: 100%; min-width: 0; padding: 6px 8px; font: inherit; background: transparent; color: inherit; border: 1px solid var(--color-border); border-radius: 6px; }
.cleanup-items { max-height: min(45vh, 24rem); overflow: auto; padding: 0; margin-block: 12px 0; list-style: none; }
.cleanup-items > li { padding: 8px 0; border-top: 1px solid var(--color-border); overflow-wrap: anywhere; }
.cleanup-items > li > span { margin-inline-start: 8px; }
.cleanup-items ul { padding-inline-start: 20px; margin-top: 4px; }
</style>
