<script setup lang="ts">
/**
 * JobTypePicker — Jenkins/云效-style task-type gallery (modal).
 *
 * Replaces the crude type dropdown: presents each task type as a card with its
 * own icon, name, and description, grouped by category. Used both when adding a
 * new node and when changing an existing node's type.
 *
 * Controlled by the parent via `open`; emits `select(type)` and `close`.
 */
import { ref, watch, nextTick } from 'vue'
import { useI18n } from 'vue-i18n'
import { groupedJobTypes } from './jobConfigSchema'
import { getCustomNodeVersion, listCustomNodes, type CustomNode } from '../../api/customNodes'
import JobTypeIcon from './JobTypeIcon.vue'
import PermissionGate from '../PermissionGate.vue'
import { usePermissionStore } from '../../stores/permissions'
import { useIdentityRequestScope } from '../../composables/useAuthorizedRequestScope'

const props = defineProps<{
  open: boolean
  /** Currently selected type (highlighted), if changing an existing node */
  current?: string
  /** Heading — "添加任务" vs "更换任务类型" */
  title?: string
  guideEnabled?: boolean
}>()

const emit = defineEmits<{
  (e: 'select', type: string): void
  (e: 'select-custom', node: CustomNode): void
  (e: 'link-custom', node: CustomNode): void
  (e: 'close'): void
}>()

const { t } = useI18n()

const groups = groupedJobTypes()
const dialogRef = ref<HTMLElement | null>(null)
let focusedBeforeOpen: HTMLElement | null = null

// 复用库 Tier 2:挑选时加载已保存的自定义节点(选中即插入预填好 config 的 Job)。
const customNodes = ref<CustomNode[]>([])
const customLoading = ref(false)
const pickingCustom = ref(false)
const customReadError = ref(false)
const permissions = usePermissionStore()
let customSequence = 0
function clearCustomNodes(): void {
  customSequence++
  customNodes.value = []
  customLoading.value = false
  pickingCustom.value = false
  customReadError.value = false
}
const customScope = useIdentityRequestScope(clearCustomNodes)
function canReadCustom(node: CustomNode): boolean {
  return customScope.active() && permissions.allowed(permissions.activeTeam, { action: 'custom_node.read', resourceId: node.id })
}

async function loadCustomNodes(): Promise<void> {
  if (!props.open || !customScope.active()) return
  const sequence = ++customSequence
  customLoading.value = true
  try {
    const nodes = await customScope.run(() => listCustomNodes(customScope.requestOptions))
    if (props.open && sequence === customSequence) customNodes.value = nodes
  } catch {
    // The optional library must not prevent selecting a built-in type.
    if (sequence === customSequence) customNodes.value = []
  } finally {
    if (sequence === customSequence) customLoading.value = false
  }
}

function choose(type: string): void {
  emit('select', type)
}

async function chooseCustom(node: CustomNode, link = false): Promise<void> {
  if (!props.open || !canReadCustom(node) || !customNodes.value.includes(node) || pickingCustom.value) return
  if (!node.latestVersion) {
    if (!link) emit('select-custom', node)
    return
  }
  const sequence = customSequence
  pickingCustom.value = true
  customReadError.value = false
  try {
    const version = await customScope.run(() => getCustomNodeVersion(node.id, node.latestVersion!, customScope.requestOptions))
    if (!props.open || sequence !== customSequence || !canReadCustom(node)) return
    const published = { ...node, config: version.config ?? {}, summary: version.summary, nodeType: version.nodeType }
    if (link) emit('link-custom', published)
    else emit('select-custom', published)
  } catch {
    if (sequence === customSequence) customReadError.value = true
  } finally {
    if (sequence === customSequence) pickingCustom.value = false
  }
}

function onKeydown(e: KeyboardEvent): void {
  if (!props.open) return
  if (e.key === 'Escape') {
    e.preventDefault()
    emit('close')
  }
}

watch(
  () => props.open,
  async (isOpen) => {
    if (isOpen) {
      focusedBeforeOpen = document.activeElement as HTMLElement | null
      void loadCustomNodes()
      await nextTick()
      dialogRef.value?.querySelector<HTMLElement>('.type-card')?.focus()
    } else {
      clearCustomNodes()
      focusedBeforeOpen?.focus?.()
    }
  },
)
</script>

<template>
  <Teleport to="body">
    <Transition name="jtp-overlay">
      <div
        v-if="open"
        class="jtp-overlay"
        @click.self="emit('close')"
        @keydown="onKeydown"
      >
        <div
          ref="dialogRef"
          class="jtp-dialog"
          role="dialog"
          aria-modal="true"
          aria-labelledby="jtp-title"
        >
          <header class="jtp-head">
            <h2 id="jtp-title" class="jtp-title">{{ title || t('pipelineCanvas.pickerDefaultTitle') }}</h2>
            <p class="jtp-sub">{{ t('pipelineCanvas.pickerSub') }}</p>
            <button class="jtp-close" :aria-label="t('pipelineCanvas.pickerClose')" @click="emit('close')">
              <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
                <path d="M18 6 6 18M6 6l12 12"/>
              </svg>
            </button>
          </header>

          <div class="jtp-body">
            <p v-if="guideEnabled" class="jtp-guide" data-testid="guide-picker-hint">{{ t('onboardingGuide.phases.choose.description') }}</p>
            <!-- 复用库 Tier 2:我的自定义节点(已保存的单节点,选中即预填 config) -->
            <section v-if="customLoading || customNodes.length" class="jtp-group">
              <h3 class="jtp-group-label">{{ t('pipelineCanvas.myCustomNodes') }}</h3>
              <p v-if="customLoading" class="jtp-custom-hint">{{ t('pipelineCanvas.loading') }}</p>
              <p v-if="customReadError" class="jtp-custom-hint" role="alert">{{ t('pipelineCanvas.reusableVersionUnavailable') }}</p>
              <div v-if="!customLoading" class="jtp-grid">
                <PermissionGate v-for="node in customNodes" :key="node.id" :query="{ action: 'custom_node.read', resourceId: node.id }"><div class="jtp-reusable-choice"><button
                  class="type-card type-card--custom"
                  :disabled="pickingCustom"
                  @click="chooseCustom(node)"
                >
                  <JobTypeIcon :type="node.nodeType" :size="38" />
                  <span class="type-card-body">
                    <span class="type-card-name">
                      {{ node.name }}
                      <span class="type-card-badge type-card-badge--custom">{{ node.latestVersion ? `v${node.latestVersion}` : t('pipelineCanvas.customBadge') }}</span>
                    </span>
                    <span class="type-card-desc">{{ node.description || node.summary || t('pipelineCanvas.savedCustomNode') }}</span>
                    <code class="type-card-token">{{ node.nodeType }}</code>
                  </span>
                </button><button v-if="current === node.nodeType && node.latestVersion" class="jtp-reusable-link" type="button" :disabled="pickingCustom" @click="chooseCustom(node, true)">{{ t('pipelineCanvas.linkReusableNode') }}</button></div></PermissionGate>
              </div>
            </section>

            <section v-for="group in groups" :key="group.id" class="jtp-group">
              <h3 class="jtp-group-label">{{ group.label }}</h3>
              <div class="jtp-grid">
                <button
                  v-for="spec in group.specs"
                  :key="spec.type"
                  :data-job-type="spec.type"
                  class="type-card"
                  :class="{ 'type-card--current': spec.type === current, 'type-card--guide': guideEnabled && spec.type === 'script' }"
                  @click="choose(spec.type)"
                >
                  <JobTypeIcon :type="spec.type" :size="38" />
                  <span class="type-card-body">
                    <span class="type-card-name">
                      {{ spec.label }}
                      <span v-if="spec.type === current" class="type-card-badge">{{ t('pipelineCanvas.currentBadge') }}</span>
                    </span>
                    <span class="type-card-desc">{{ spec.description }}</span>
                    <code class="type-card-token">{{ spec.type }}</code>
                  </span>
                </button>
              </div>
            </section>
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
.jtp-overlay {
  position: fixed;
  inset: 0;
  z-index: 8200;
  background: rgba(8, 10, 18, 0.5);
  backdrop-filter: blur(3px);
  display: grid;
  place-items: center;
  padding: 24px;
}
.jtp-guide { padding: 12px; margin: 0 0 16px; border-left: 3px solid var(--color-primary); background: var(--color-primary-soft); color: var(--color-text); font-size: 13px; line-height: 1.6; }
.type-card--guide { outline: 2px solid var(--color-primary); outline-offset: 2px; }

.jtp-dialog {
  width: min(840px, 100%);
  max-height: min(82vh, 760px);
  display: flex;
  flex-direction: column;
  background: var(--color-card);
  border: 1px solid var(--color-border-strong);
  border-radius: var(--rounded-lg, 14px);
  box-shadow: 0 24px 64px rgba(0, 0, 0, 0.32);
  overflow: hidden;
}

.jtp-head {
  position: relative;
  padding: 18px 22px 14px;
  border-bottom: 1px solid var(--color-border);
}

.jtp-title {
  margin: 0;
  font-size: 1.04rem;
  font-weight: 650;
  color: var(--color-text);
}

.jtp-sub {
  margin: 3px 0 0;
  font-size: 0.8rem;
  color: var(--color-faint);
}

.jtp-close {
  position: absolute;
  top: 14px;
  right: 14px;
  width: 30px;
  height: 30px;
  display: grid;
  place-items: center;
  background: none;
  border: none;
  border-radius: var(--rounded-md);
  color: var(--color-faint);
  cursor: pointer;
  transition: color var(--duration-fast), background-color var(--duration-fast);
}
.jtp-close:hover { color: var(--color-text); background: var(--color-inset); }
.jtp-close:focus-visible { outline: 2px solid var(--color-primary); outline-offset: 2px; }

.jtp-body {
  padding: 18px 22px 22px;
  overflow-y: auto;
}

.jtp-group + .jtp-group { margin-top: 18px; }

.jtp-group-label {
  margin: 0 0 9px;
  font-size: 0.72rem;
  font-weight: 600;
  letter-spacing: 0.04em;
  text-transform: uppercase;
  color: var(--color-faint);
}

.jtp-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(232px, 1fr));
  gap: 10px;
}

.type-card {
  display: flex;
  gap: 12px;
  align-items: flex-start;
  text-align: left;
  padding: 13px 14px;
  background: var(--color-inset);
  border: 1px solid var(--color-border);
  border-radius: var(--rounded);
  cursor: pointer;
  transition: border-color var(--duration-fast), background-color var(--duration-fast),
    transform var(--duration-fast), box-shadow var(--duration-fast);
}

.type-card:hover {
  border-color: var(--color-primary);
  background: var(--color-card);
  transform: translateY(-1px);
  box-shadow: 0 6px 18px rgba(0, 0, 0, 0.12);
}

.type-card:focus-visible {
  outline: none;
  border-color: var(--color-primary);
  box-shadow: 0 0 0 3px var(--color-primary-soft);
}

.type-card--current {
  border-color: var(--color-primary);
  background: var(--color-primary-soft);
}

/* 自定义节点卡:左侧强调条,与内建类型区分 */
.type-card--custom {
  border-left: 3px solid var(--color-primary);
}
.jtp-reusable-choice { display: grid; align-content: start; gap: 2px; }
.jtp-reusable-link {
  padding: 6px 8px;
  border: 0;
  background: none;
  color: var(--color-primary);
  text-align: start;
  cursor: pointer;
}
.jtp-reusable-link:focus-visible { outline: 2px solid var(--color-primary); }
@media (pointer: coarse) { .jtp-reusable-link { min-block-size: 44px; } }

.type-card-badge--custom {
  background: var(--color-accent, var(--color-primary));
}

.jtp-custom-hint {
  margin: 0;
  font-size: 0.78rem;
  color: var(--color-faint);
}

.type-card-body {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
}

.type-card-name {
  display: flex;
  align-items: center;
  gap: 7px;
  font-size: 0.88rem;
  font-weight: 600;
  color: var(--color-text);
}

.type-card-badge {
  font-size: 0.64rem;
  font-weight: 700;
  padding: 1px 6px;
  border-radius: 7px;
  background: var(--color-primary);
  color: #fff;
}

.type-card-desc {
  font-size: 0.76rem;
  line-height: 1.4;
  color: var(--color-dim);
}

.type-card-token {
  margin-top: 2px;
  font-family: var(--font-mono);
  font-size: 0.68rem;
  color: var(--color-faint);
}

.jtp-overlay-enter-active,
.jtp-overlay-leave-active { transition: opacity var(--duration-normal); }
.jtp-overlay-enter-from,
.jtp-overlay-leave-to { opacity: 0; }
</style>
