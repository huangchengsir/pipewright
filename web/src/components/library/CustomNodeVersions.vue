<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { NButton, NCheckbox, NInput, NModal, NSelect } from 'naive-ui'
import { useI18n } from 'vue-i18n'
import {
  applyCustomNodeRollout, getCustomNode, getCustomNodeTrialEnvironments,
  listCustomNodeVersions, previewCustomNodeRollout, publishCustomNodeVersion, startCustomNodeTrial,
  verifyCustomNodeTrial,
  type CustomNode, type CustomNodeRolloutProject, type CustomNodeVersion,
} from '../../api/customNodes'
import { getRun } from '../../api/runs'
import { HttpError } from '../../api/http'
import { requestId } from '../../api/opsChat'
import { useIdentityRequestScope } from '../../composables/useAuthorizedRequestScope'
import { usePermission } from '../../composables/usePermission'
import { reusableNodeMessages } from '../../i18n/reusableNodeMessages'

const props = defineProps<{ node: CustomNode }>()
const { t } = useI18n({ useScope: 'local', messages: reusableNodeMessages })
const canPublish = usePermission(computed(() => ({ action: 'custom_node.edit', resourceId: props.node.id })))
const open = ref(false)
const busy = ref(false)
const error = ref('')
const notice = ref('')
const draft = ref<CustomNode>()
const versions = ref<CustomNodeVersion[]>([])
const target = ref<number | null>(null)
const projects = ref<CustomNodeRolloutProject[]>([])
const selected = ref<string[]>([])
const next = ref('')
const pilot = ref<string | null>(null)
const environments = ref<{ label: string; value: string }[]>([])
const environment = ref<string | null>(null)
const branch = ref('')
const trialId = ref('')
const trialPassed = ref(false)
const trialStatus = ref('')
const results = ref<Record<string, string>>({})
let pendingTrial: { fingerprint: string; key: string } | undefined

function clearPilot(): void {
  pilot.value = null
  environments.value = []
  environment.value = null
  trialId.value = ''
  branch.value = ''
  pendingTrial = undefined
}
function clear(): void {
  open.value = false
  draft.value = undefined
  versions.value = []
  target.value = null
  projects.value = []
  selected.value = []
  results.value = {}
  notice.value = ''
  clearPilot()
}
const scope = useIdentityRequestScope(clear)
const versionOptions = computed(() => versions.value.map(row => ({ label: `v${row.version} · ${row.nodeType}`, value: row.version })))
const pilotOptions = computed(() => projects.value.filter(p => p.canApply).map(p => ({ label: p.projectName, value: p.projectId })))
const canTrial = computed(() => pilot.value !== null && environment.value !== null)
const chosenProjects = computed(() => projects.value.filter(p => p.canApply && selected.value.includes(p.projectId) && results.value[p.projectId] !== 'applied'))
watch(trialId, () => { trialPassed.value = false; trialStatus.value = '' })

async function perform(work: () => Promise<void>): Promise<void> {
  if (busy.value || !scope.active()) return
  busy.value = true
  error.value = ''
  notice.value = ''
  try {
    await work()
  } catch (err) {
    if (!scope.active()) return
    const code = err instanceof HttpError ? err.apiError?.code : undefined
    const messages: Record<string, string> = {
      custom_node_trial_local_build_only: 'localBuildOnly',
      custom_node_trial_branch_excludes_jobs: 'branchCoverage',
      custom_node_trial_parameters_need_defaults: 'requiredDefaults',
    }
    const message = messages[code ?? '']
    error.value = t(`reusableNode.${message ?? 'error'}`)
  } finally {
    busy.value = false
  }
}

async function fetchPage(append = false): Promise<void> {
  if (!target.value) return
  const data = await scope.run(() => previewCustomNodeRollout(
    props.node.id, target.value!, append ? next.value : '', scope.requestOptions,
  ))
  projects.value = append ? [...projects.value, ...data.projects] : data.projects
  next.value = data.next
  if (!append) selected.value = []
}
async function openPanel(): Promise<void> {
  clear()
  open.value = true
  await perform(async () => {
    const [node, history] = await scope.run(() => Promise.all([
      getCustomNode(props.node.id, scope.requestOptions),
      listCustomNodeVersions(props.node.id, scope.requestOptions),
    ]))
    draft.value = node
    versions.value = history.versions
    target.value = node.latestVersion ?? null
    await fetchPage()
  })
}
async function publish(): Promise<void> {
  if (!canPublish.allowed.value) return
  const base = draft.value
  if (!base?.latestVersion || !base.draftRevision) return
  await perform(async () => {
    const entry = await scope.run(() => publishCustomNodeVersion(props.node.id, base.latestVersion!, base.draftRevision!, scope.requestOptions))
    draft.value = { ...base, latestVersion: entry.version }
    versions.value = [entry, ...versions.value]
    target.value = entry.version
    clearPilot()
    results.value = {}
    await fetchPage()
    notice.value = t('reusableNode.published')
  })
}
async function changeVersion(value: number | null): Promise<void> {
  target.value = value
  clearPilot()
  results.value = {}
  await perform(() => fetchPage())
}
async function selectPilot(projectId: string | null): Promise<void> {
  pilot.value = projectId
  environment.value = null
  environments.value = []
  if (!projectId || !target.value) return
  await perform(async () => {
    const data = await scope.run(() => getCustomNodeTrialEnvironments(props.node.id, target.value!, projectId, scope.requestOptions))
    environments.value = data.environments.map(row => ({ label: row.name, value: row.id }))
    if (environments.value.length === 1) environment.value = environments.value[0]!.value
  })
}
async function startTrial(): Promise<void> {
  const project = projects.value.find(p => p.projectId === pilot.value && p.canApply)
  if (!project || !environment.value || !target.value) return
  const input = { projectId: project.projectId, revision: project.revision, environmentId: environment.value, branch: branch.value.trim() }
  const version = target.value
  const fingerprint = JSON.stringify([props.node.id, version, input])
  if (pendingTrial?.fingerprint !== fingerprint) pendingTrial = { fingerprint, key: requestId() }
  const key = pendingTrial.key
  await perform(async () => {
    const result = await scope.run(() => startCustomNodeTrial(props.node.id, version, { ...input, requestId: key }, scope.requestOptions))
    pendingTrial = undefined
    trialId.value = result.runId
    notice.value = t('reusableNode.queued')
  })
}
async function checkTrial(): Promise<void> {
  const id = trialId.value.trim()
  const version = target.value
  if (!id || !version) return
  await perform(async () => {
    const current = await scope.run(() => getRun(id, scope.requestOptions))
    const proof = current.status === 'success'
      ? await scope.run(() => verifyCustomNodeTrial(props.node.id, version, id, scope.requestOptions))
      : null
    if (id !== trialId.value.trim()) return
    trialStatus.value = proof?.verified === false ? t('reusableNode.review') : current.status
    trialPassed.value = proof?.verified === true
  })
}
async function apply(): Promise<void> {
  if (!target.value || !trialPassed.value || chosenProjects.value.length === 0 || chosenProjects.value.length > 32) return
  await perform(async () => {
    const selection = chosenProjects.value.map(row => ({ projectId: row.projectId, revision: row.revision }))
    const data = await scope.run(() => applyCustomNodeRollout(props.node.id, target.value!, trialId.value.trim(), selection, scope.requestOptions))
    results.value = { ...results.value, ...Object.fromEntries(data.results.map(row => [row.projectId, row.outcome])) }
    selected.value = selected.value.filter(id => results.value[id] !== 'applied')
  })
}
function toggleProject(id: string, checked: boolean): void {
  if (checked && selected.value.length < 32) selected.value = [...selected.value, id]
  if (!checked) selected.value = selected.value.filter(value => value !== id)
}
</script>

<template>
  <NButton v-if="node.latestVersion" size="small" secondary :aria-label="t('reusableNode.title')" @click="openPanel">{{ t('reusableNode.open') }}</NButton>
  <NModal v-model:show="open" preset="card" :title="`${node.name} · ${t('reusableNode.title')}`"
    style="width: min(780px, calc(100vw - 28px))" :mask-closable="false" :closable="!busy" :close-on-esc="!busy">
    <div class="rollout-toolbar">
      <label class="rollout-field"><span>{{ t('reusableNode.target') }}</span>
        <NSelect :value="target" :options="versionOptions" :disabled="busy" @update:value="changeVersion" />
      </label>
      <NButton v-if="canPublish.allowed.value" secondary :disabled="!draft?.latestVersion" :loading="busy" @click="publish">{{ t('reusableNode.publish') }}</NButton>
      <NButton secondary :disabled="busy || !target" @click="perform(() => fetchPage())">{{ t('reusableNode.refresh') }}</NButton>
    </div>
    <p v-if="error" class="rollout-error" role="alert">{{ error }}</p>
    <p v-if="notice" role="status">{{ notice }}</p>
    <div v-if="target" class="rollout-body">
      <div class="rollout-projects">
        <p v-if="!projects.length && !busy" class="rollout-muted">{{ t('reusableNode.none') }}</p>
        <article v-for="row in projects" :key="row.projectId" class="rollout-project">
          <NCheckbox :checked="selected.includes(row.projectId)" :disabled="busy || !row.canApply || results[row.projectId] === 'applied' || (!selected.includes(row.projectId) && selected.length >= 32)"
            @update:checked="toggleProject(row.projectId, $event)">{{ row.projectName }}</NCheckbox>
          <span v-if="results[row.projectId]" class="rollout-muted">{{ t(results[row.projectId] === 'applied' ? 'reusableNode.applied' : 'reusableNode.review') }}</span>
          <ul>
            <li v-for="job in row.jobs" :key="job.jobId">
              <div>{{ job.jobName }} <span class="rollout-muted">v{{ job.currentVersion }} → v{{ target }}</span></div>
              <small v-if="job.changed.length">{{ t('reusableNode.changed') }} {{ job.changed.join(' · ') }}</small>
              <small v-if="job.kept.length">{{ t('reusableNode.kept') }} {{ job.kept.join(' · ') }}</small>
              <small v-if="job.conflicts.length" class="rollout-error">{{ t('reusableNode.conflict') }} {{ job.conflicts.join(' · ') }}</small>
            </li>
          </ul>
        </article>
        <NButton v-if="next" secondary :disabled="busy" @click="perform(() => fetchPage(true))">{{ t('reusableNode.more') }}</NButton>
      </div>
      <section v-if="pilotOptions.length" class="rollout-pilot">
        <h3>{{ t('reusableNode.pilot') }}</h3>
        <p class="rollout-muted">{{ t('reusableNode.guide') }}</p>
        <label class="rollout-field"><span>{{ t('reusableNode.pickPilot') }}</span>
          <NSelect :value="pilot" :options="pilotOptions" :disabled="busy" @update:value="selectPilot" />
        </label>
        <label class="rollout-field"><span>{{ t('reusableNode.environment') }}</span>
          <NSelect v-model:value="environment" :options="environments" :disabled="busy || !pilot" />
        </label>
        <p v-if="pilot && !environments.length && !busy" class="rollout-muted">{{ t('reusableNode.noTestEnv') }}</p>
        <label class="rollout-field"><span>{{ t('reusableNode.branch') }}</span><NInput v-model:value="branch" :disabled="busy" /></label>
        <NButton secondary :disabled="busy || !canTrial" @click="startTrial">{{ t('reusableNode.trial') }}</NButton>
        <label class="rollout-field"><span>{{ t('reusableNode.trialId') }}</span><NInput v-model:value="trialId" :disabled="busy" /></label>
        <div class="rollout-run-actions">
          <NButton size="small" secondary :disabled="busy || !trialId" @click="checkTrial">{{ t('reusableNode.refresh') }}</NButton>
          <RouterLink v-if="trialId.trim()" :to="{ name: 'run-detail', params: { id: trialId.trim() } }">{{ t('reusableNode.openRun') }}</RouterLink>
          <span v-if="trialStatus" class="rollout-muted" aria-live="polite">{{ trialStatus }}</span>
        </div>
      </section>
    </div>
    <template v-if="pilotOptions.length" #footer>
      <div class="rollout-footer">
        <small class="rollout-muted">{{ t('reusableNode.chooseNote') }}</small>
        <NButton type="primary" :disabled="busy || !trialPassed || !chosenProjects.length" @click="apply">
          {{ t('reusableNode.apply') }} ({{ chosenProjects.length }})
        </NButton>
      </div>
    </template>
  </NModal>
</template>

<style scoped>
.rollout-toolbar,.rollout-footer,.rollout-run-actions { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 12px; }
.rollout-toolbar { align-items: end; padding-bottom: 16px; }
.rollout-field { display: grid; gap: 4px; min-inline-size: 0; font-size: .84rem; }
.rollout-toolbar > .rollout-field { flex: 1 1 172px; }
.rollout-body,.rollout-pilot { display: grid; gap: 12px; min-inline-size: 0; }
.rollout-projects { max-block-size: min(52vh, 420px); overflow: auto; min-inline-size: 0; }
.rollout-project { padding: 10px 2px; border-bottom: 1px solid var(--color-line); overflow-wrap: anywhere; }
.rollout-project ul { padding-inline-start: 20px; margin-block: 7px 0; }
.rollout-project small { display: block; padding-inline-start: 2px; }
.rollout-pilot { align-content: start; border-top: 1px solid var(--color-line); padding-block-start: 12px; }
.rollout-pilot h3,.rollout-pilot p { margin: 0; }
.rollout-footer { justify-content: space-between; }
.rollout-muted { color: var(--color-text-muted); }
.rollout-error { color: var(--color-danger); }
@media (min-width: 650px) {
  .rollout-body:has(.rollout-pilot) { grid-template-columns: minmax(0, 1fr) minmax(0, .8fr); }
  .rollout-pilot { border-top: 0; padding-block-start: 0; border-inline-start: 1px solid var(--color-line); padding-inline-start: 14px; }
}
@media (pointer: coarse) {
  .rollout-toolbar :deep(button), .rollout-pilot :deep(button), .rollout-footer :deep(button) { min-block-size: 44px; }
}
</style>
