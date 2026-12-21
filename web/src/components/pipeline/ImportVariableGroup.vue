<script setup lang="ts">
import { ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { NButton, NModal } from 'naive-ui'
import AppSelect from '../ui/AppSelect.vue'
import { listVariableGroups, type VariableGroup } from '../../api/variableGroups'
import type { BuildVar } from '../../api/pipelineSettings'
import { useIdentityRequestScope } from '../../composables/useAuthorizedRequestScope'

const props = defineProps<{ disabled?: boolean; existing: readonly BuildVar[] }>()
const emit = defineEmits<{ copied: [variables: BuildVar[]] }>()
const { t } = useI18n()
const open = ref(false)
const loading = ref(false)
const selected = ref('')
const groups = ref<VariableGroup[]>([])
const status = ref('')
let generation = 0
function clear() {
  generation++
  open.value = false
  loading.value = false
  selected.value = ''
  groups.value = []
}
const scope = useIdentityRequestScope(() => { clear(); status.value = '' })
watch(() => props.disabled, (disabled) => { if (disabled) { clear(); status.value = '' } })
watch(open, (show) => { if (!show) clear() })

async function show() {
  if (props.disabled || !scope.active()) return
  open.value = true
  status.value = ''
  loading.value = true
  const nonce = ++generation
  try {
    const data = await scope.run(() => listVariableGroups(scope.requestOptions))
    if (nonce === generation) groups.value = data
  } catch {
    if (nonce === generation) status.value = t('resourceUsage.importError')
  } finally {
    if (nonce === generation) loading.value = false
  }
}
function apply() {
  const source = groups.value.find((group) => group.id === selected.value)
  if (!scope.active() || props.disabled || !source) return
  const keys = new Set(props.existing.map((variable) => variable.key.trim()))
  const copies = source.vars.filter((variable) => !keys.has(variable.key)).map((variable) => ({
    ...variable,
    id: '',
    sourceGroupId: source.id,
  }))
  const skipped = source.vars.length - copies.length
  if (copies.length) emit('copied', copies)
  status.value = t('resourceUsage.copied', { count: copies.length, skipped })
  clear()
}
</script>

<template>
  <NButton size="small" :disabled="disabled" @click="show">{{ t('resourceUsage.import') }}</NButton>
  <span v-if="!open && status" class="copy-status" role="status">{{ status }}</span>
  <NModal v-if="open" v-model:show="open" preset="card" style="width: min(480px, calc(100vw - 28px))" :title="t('resourceUsage.import')" :mask-closable="false">
    <p>{{ t('resourceUsage.importHelp') }}</p>
    <p v-if="status" role="alert">{{ status }}</p>
    <p v-else-if="!loading && groups.length === 0" role="status">{{ t('resourceUsage.noGroups') }}</p>
    <AppSelect v-else v-model="selected" :options="groups.map((group) => ({ value: group.id, label: group.name }))" :placeholder="t('resourceUsage.group')" :disabled="loading" />
    <template #footer>
      <div class="import-actions">
        <NButton @click="clear">{{ t('resourceUsage.close') }}</NButton>
        <NButton type="primary" :disabled="!selected || loading || disabled" @click="apply">{{ t('resourceUsage.copy') }}</NButton>
      </div>
    </template>
  </NModal>
</template>

<style scoped>
.import-actions { display: flex; justify-content: flex-end; gap: 8px; }
.copy-status { color: var(--color-dim); font-size: .86em; }
</style>
