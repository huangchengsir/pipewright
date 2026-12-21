<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { NButton, NModal } from 'naive-ui'
import { listResourceUsage, type UsageKind, type UsageReference } from '../api/resourceUsage'
import { useIdentityRequestScope } from '../composables/useAuthorizedRequestScope'
import { usePermission } from '../composables/usePermission'

const props = defineProps<{ kind: UsageKind; resourceId: string; name: string }>()
const { t } = useI18n()
const actions = {
  credential: 'credential.metadata',
  server: 'server.inspect',
  variable_group: 'variable_group.read',
  custom_node: 'custom_node.read',
} as const
const permission = usePermission(() => ({ action: actions[props.kind], resourceId: props.resourceId }))
const open = ref(false)
const busy = ref(false)
const failed = ref(false)
const incomplete = ref(false)
const items = ref<UsageReference[]>([])
const total = ref(0)
const page = ref(1)
const search = ref('')
const applied = ref('')
const pages = computed(() => Math.max(1, Math.ceil(total.value / 30)))
let generation = 0

function reset() {
  generation++
  open.value = false
  items.value = []
  incomplete.value = false
  total.value = 0
  page.value = 1
  search.value = ''
  applied.value = ''
  busy.value = false
  failed.value = false
}
const scope = useIdentityRequestScope(reset)
watch(() => [props.kind, props.resourceId, permission.allowed.value], reset)
watch(open, (show) => { if (!show) reset() })

async function load(target = page.value) {
  if (!scope.active() || !permission.allowed.value) return
  const nonce = ++generation
  const id = props.resourceId
  busy.value = true
  failed.value = false
  items.value = []
  incomplete.value = false
  try {
    const data = await scope.run(() => listResourceUsage(props.kind, id, target, applied.value, scope.requestOptions))
    if (nonce !== generation || props.resourceId !== id || !permission.allowed.value) return
    page.value = target
    items.value = data.items
    total.value = data.total
    incomplete.value = data.incomplete
  } catch {
    if (nonce !== generation) return
    failed.value = true
    total.value = 0
  } finally {
    if (nonce === generation) busy.value = false
  }
}
function show() {
  if (!permission.allowed.value || !scope.active()) return
  open.value = true
  void load(1)
}
function searchForUsage() {
  applied.value = search.value.trim()
  void load(1)
}
function destination(item: UsageReference) {
  if (item.serverId) return { name: 'settings-servers', hash: '#usage-server-' + item.serverId }
  if (!item.projectId) return { name: 'projects' }
  if (item.location === 'repository') return { name: 'projects', hash: '#usage-project-' + item.projectId }
  const tab = { node: 'canvas', stage: 'canvas', build: 'vars', step: 'vars', environment: 'envs', trigger: 'triggers', runner: 'triggers', server: 'canvas' }[item.location]
  return { name: 'project-pipeline', params: { id: item.projectId }, query: { tab } }
}
</script>

<template>
  <NButton v-if="permission.allowed.value" size="small" secondary @click="show">{{ t('resourceUsage.open') }}</NButton>
  <NModal v-if="open" v-model:show="open" preset="card" :title="t('resourceUsage.title', { name })" class="usage-modal" style="width: min(660px, calc(100vw - 28px))" :mask-closable="false">
    <form class="usage-filter" @submit.prevent="searchForUsage">
      <input v-model="search" type="search" maxlength="100" :aria-label="t('resourceUsage.search')" :placeholder="t('resourceUsage.search')">
      <NButton attr-type="submit" :disabled="busy">{{ t('resourceUsage.filter') }}</NButton>
    </form>
    <p v-if="incomplete" class="usage-summary" role="status">{{ t('resourceUsage.incomplete') }}</p>
    <p v-if="busy" role="status">{{ t('resourceUsage.loading') }}</p>
    <div v-else-if="failed" role="alert">
      <p>{{ t('resourceUsage.error') }}</p>
      <NButton @click="load()">{{ t('resourceUsage.retry') }}</NButton>
    </div>
    <p v-else-if="items.length === 0">{{ t('resourceUsage.empty') }}</p>
    <template v-else>
      <p class="usage-summary" aria-live="polite">{{ t('resourceUsage.count', { count: total }) }}</p>
      <ul class="usage-list">
        <li v-for="(item, i) in items" :key="i">
          <div class="usage-text">
            <strong>{{ item.projectName || item.label }}</strong>
            <span>{{ t('resourceUsage.location.' + item.location) }}<template v-if="item.projectName && item.label"> · {{ item.label }}</template><template v-if="item.environment"> · {{ item.environment }}</template><template v-if="item.version"> · {{ t('resourceUsage.version', { version: item.version }) }}</template></span>
          </div>
          <RouterLink :to="destination(item)" @click="reset">{{ t('resourceUsage.details') }}</RouterLink>
        </li>
      </ul>
      <div v-if="pages > 1" class="usage-page">
        <NButton size="small" :disabled="page <= 1" @click="load(page - 1)">{{ t('resourceUsage.previous') }}</NButton>
        <span>{{ page }} / {{ pages }}</span>
        <NButton size="small" :disabled="page >= pages" @click="load(page + 1)">{{ t('resourceUsage.next') }}</NButton>
      </div>
    </template>
  </NModal>
</template>

<style scoped>
.usage-modal { max-height: calc(100dvh - 36px); overflow: auto; }
.usage-filter, .usage-page { display: flex; align-items: center; gap: 8px; }
.usage-filter input { flex: 1; min-width: 0; min-height: 34px; padding: 6px 9px; border: 1px solid var(--color-border); border-radius: var(--radius-sm); color: var(--color-text); background: var(--color-bg-subtle); }
.usage-summary { color: var(--color-dim); margin: 12px 0 8px; }
.usage-list { padding: 0; list-style: none; }
.usage-list li { display: flex; justify-content: space-between; align-items: center; gap: 12px; padding: 9px 0; border-top: 1px solid var(--color-border); }
.usage-text { display: grid; min-width: 0; gap: 3px; overflow-wrap: anywhere; }
.usage-text span { color: var(--color-dim); font-size: .86em; }
.usage-list a { flex: none; color: var(--color-primary); }
.usage-page { justify-content: flex-end; }
</style>
