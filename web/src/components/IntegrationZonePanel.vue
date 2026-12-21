<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { http, HttpError } from '../api/http'
import AppButton from './ui/AppButton.vue'

interface Zone {
  enabled: boolean
  revision: number
  base: string
  target: string
  branches: string[]
  autoRebuild: boolean
  baseCommit?: string
  publishedCommit?: string
  sourceCommits?: Record<string, string>
  conflicts?: string[]
  pending?: boolean
}

const props = defineProps<{ projectId: string }>()
const { t } = useI18n()
const url = computed(() => `/api/projects/${encodeURIComponent(props.projectId)}/integration-zone`)
const zone = ref<Zone>()
const busy = ref(false)
const error = ref('')
const draft = reactive({ enabled: false, base: '', target: '', autoRebuild: false, branches: [] as string[] })
const branch = ref('')
const newBranch = computed(() => branch.value.trim())
const canJoin = computed(() => !!newBranch.value && ![draft.base, draft.target, ...draft.branches].includes(newBranch.value) && draft.branches.length < 12)
let generation = 0

function populate(data: Zone) {
  zone.value = data
  Object.assign(draft, { enabled: data.enabled, base: data.base, target: data.target, autoRebuild: data.autoRebuild, branches: [...(data.branches ?? [])] })
}

async function load() {
  const current = ++generation
  busy.value = true
  error.value = ''
  zone.value = undefined
  try {
    const data = await http.get<Zone>(url.value)
    if (current === generation) populate(data)
  } catch (problem) {
    if (current === generation) error.value = problem instanceof HttpError ? problem.apiError?.message ?? t('issueCapabilities.operationFailed') : t('issueCapabilities.operationFailed')
  } finally {
    if (current === generation) busy.value = false
  }
}

async function apply() {
  if (!zone.value || busy.value) return
  const current = generation
  const id = props.projectId
  busy.value = true
  error.value = ''
  try {
    const data = await http.put<Zone>(url.value, {
      ...draft, base: draft.base.trim(), target: draft.target.trim(),
      autoRebuild: draft.enabled && draft.autoRebuild, revision: zone.value.revision,
    })
    if (current === generation && id === props.projectId) populate(data)
  } catch (problem) {
    if (current === generation) error.value = problem instanceof HttpError ? problem.apiError?.message ?? t('issueCapabilities.operationFailed') : t('issueCapabilities.operationFailed')
  } finally {
    if (current === generation) busy.value = false
  }
}

function join() {
  if (!busy.value && canJoin.value) {
    draft.branches.push(newBranch.value)
    branch.value = ''
  }
}

watch(() => props.projectId, load, { immediate: true })
</script>

<template>
  <details class="integration-zone">
    <summary>{{ t('issueCapabilities.integrationZone') }}</summary>
    <p v-if="error" role="alert">{{ error }} <AppButton variant="ghost" :disabled="busy" @click="load">{{ t('common.refresh') }}</AppButton></p>
    <form v-if="zone" @submit.prevent="apply">
      <label class="check"><input v-model="draft.enabled" type="checkbox" :disabled="busy || zone.pending" /> {{ t('issueCapabilities.enableZone') }}</label>
      <template v-if="draft.enabled">
        <p>{{ t('issueCapabilities.zoneHelp') }}</p>
        <div class="integration-fields">
          <label>{{ t('issueCapabilities.baseBranch') }}<input v-model="draft.base" required maxlength="160" :disabled="busy" spellcheck="false" /></label>
          <label>{{ t('issueCapabilities.integrationBranch') }}<input v-model="draft.target" required maxlength="160" :disabled="busy || !!zone.publishedCommit || zone.pending" spellcheck="false" /></label>
        </div>
        <div class="integration-fields">
          <label>{{ t('issueCapabilities.sourceBranch') }}<input v-model="branch" :disabled="busy" maxlength="160" spellcheck="false" @keydown.enter.prevent="join" /></label>
          <AppButton :disabled="!canJoin || busy" @click="join">{{ t('issueCapabilities.addBranch') }}</AppButton>
        </div>
        <ul v-if="draft.branches.length" class="integration-branches">
          <li v-for="(name, index) in draft.branches" :key="name">
            <code>{{ name }}</code><code v-if="zone.sourceCommits?.[name]">{{ zone.sourceCommits[name].slice(0, 8) }}</code>
            <AppButton variant="ghost" :disabled="busy" :aria-label="`${t('issueCapabilities.removeBranch')} ${name}`" @click="draft.branches.splice(index, 1)">{{ t('issueCapabilities.removeBranch') }}</AppButton>
          </li>
        </ul>
        <label class="check"><input v-model="draft.autoRebuild" type="checkbox" :disabled="busy" /> {{ t('issueCapabilities.autoRebuild') }}</label>
      </template>
      <div class="integration-footer">
        <span v-if="zone.publishedCommit">{{ t('issueCapabilities.publishedCommit') }} <code>{{ zone.publishedCommit.slice(0, 8) }}</code></span>
        <AppButton variant="primary" type="submit" :loading="busy">{{ t(draft.enabled ? 'issueCapabilities.applyBranches' : 'common.save') }}</AppButton>
      </div>
      <p v-if="zone.pending" role="status">{{ t('issueCapabilities.zonePending') }}</p>
      <div v-if="zone.conflicts?.length" role="status">
        <p>{{ t('issueCapabilities.zoneConflict') }}</p>
        <ul class="integration-branches"><li v-for="file in zone.conflicts" :key="file"><code>{{ file }}</code></li></ul>
      </div>
    </form>
  </details>
</template>

<style scoped>
.integration-zone { max-width: 100%; padding: 12px 16px; margin-block: 0 16px; border: 1px solid var(--color-border); border-radius: 10px; }
summary { cursor: pointer; font-weight: 600; }
form { display: grid; gap: 12px; margin-top: 12px; }
p { margin: 0; }
.integration-fields, .integration-footer, li { display: flex; flex-wrap: wrap; align-items: end; gap: 8px; }
.integration-fields label { min-width: 0; flex: 1 1 180px; display: grid; gap: 4px; }
.integration-footer { align-items: center; justify-content: space-between; }
input:not([type='checkbox']) { min-width: 0; width: 100%; padding: 6px 8px; font: inherit; color: inherit; background: transparent; border: 1px solid var(--color-border); border-radius: 6px; }
.integration-branches { padding: 0; margin: 0; max-height: 13rem; overflow: auto; }
li { align-items: center; padding: 4px 0; }
code { overflow-wrap: anywhere; }
</style>
