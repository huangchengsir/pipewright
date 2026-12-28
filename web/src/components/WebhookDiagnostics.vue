<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useI18n } from "vue-i18n";
import {
  X,
  ChevronDown,
  GitBranch,
  Activity,
  ArrowUpRight,
} from "@vicons/tabler";
import {
  deliveries,
  simulatePush,
  type DeliveryRecord,
  type RuleResult,
} from "../api/triggerDiagnostics";
import { useAuthorizedRequestScope } from "../composables/useAuthorizedRequestScope";
import AppButton from "./ui/AppButton.vue";
import "../styles/delivery.css";

const props = defineProps<{ projectId: string }>();
const { t } = useI18n();
const items = ref<DeliveryRecord[]>([]),
  picked = ref(0),
  page = ref(1),
  more = ref(false);
const current = computed(() => items.value[picked.value]);
const panel = ref<HTMLDetailsElement>(),
  dialog = ref<HTMLDialogElement>();
const branch = ref(""),
  paths = ref(""),
  result = ref<RuleResult>();
const busy = ref(false),
  failed = ref(false),
  checking = ref(false),
  invalid = ref(false);
let seq = 0,
  previewSeq = 0;
function resetPreview() {
  previewSeq++;
  result.value = undefined;
  invalid.value = false;
  checking.value = false;
}
watch([branch, paths], resetPreview, { flush: "sync" });
const scope = useAuthorizedRequestScope(
  { action: "pipeline.read", resourceId: props.projectId },
  () => {
    seq++;
    if (dialog.value?.open) dialog.value.close();
    items.value = [];
    branch.value = "";
    paths.value = "";
    resetPreview();
  },
);
function reason(outcome: string) {
  if (outcome === "no_branch_match") outcome = "unmatched_ignored";
  return t(
    "delivery." +
      ([
        "accepted",
        "event_not_subscribed",
        "unmatched_ignored",
        "unmatched_recorded",
        "path_no_match",
        "duplicate",
      ].includes(outcome)
        ? outcome
        : "unknown"),
  );
}
async function load(n: number) {
  if (!panel.value?.open || !scope.active()) return;
  const ticket = ++seq;
  busy.value = true;
  failed.value = false;
  items.value = [];
  more.value = false;
  try {
    const data = await scope.run(() =>
      deliveries(props.projectId, n, scope.requestOptions),
    );
    if (ticket !== seq) return;
    page.value = n;
    picked.value = 0;
    items.value = data.items;
    more.value = data.more;
  } catch {
    if (ticket === seq) failed.value = true;
  } finally {
    if (ticket === seq) busy.value = false;
  }
}
async function simulate() {
  if (!scope.active() || checking.value || !branch.value.trim()) return;
  resetPreview();
  const ticket = previewSeq;
  const files = paths.value
    .split(/\r?\n/)
    .map((f) => f.trim())
    .filter(Boolean);
  if (files.length > 100) {
    invalid.value = true;
    return;
  }
  checking.value = true;
  try {
    const data = await scope.run(() =>
      simulatePush(
        props.projectId,
        branch.value.trim(),
        files,
        scope.requestOptions,
      ),
    );
    if (ticket === previewSeq) result.value = data;
  } catch {
    if (ticket === previewSeq) invalid.value = true;
  } finally {
    if (ticket === previewSeq) checking.value = false;
  }
}
function stamp(value: string) {
  const d = new Date(value);
  return Number.isFinite(d.getTime()) ? d.toLocaleString() : "—";
}
</script>

<template>
  <details ref="panel" class="delivery-surface diagnostics" @toggle="load(1)">
    <summary>
      <Activity />{{ t("delivery.webhook") }}<ChevronDown class="caret" />
    </summary>
    <header class="dv-tools">
      <h3>{{ t("delivery.recent") }}</h3>
      <div class="dv-fields">
        <AppButton variant="ghost" :loading="busy" @click="load(1)">{{
          t("common.refresh")
        }}</AppButton>
        <AppButton variant="primary" @click="dialog?.showModal()">{{
          t("delivery.simulate")
        }}</AppButton>
      </div>
    </header>
    <div v-if="busy || failed || !items.length" class="dv-empty" role="status">
      {{
        t(
          busy
            ? "delivery.loading"
            : failed
              ? "delivery.unavailable"
              : "delivery.none",
        )
      }}
    </div>
    <div v-else class="records">
      <div class="recent">
        <button
          v-for="(item, i) in items"
          :key="i"
          type="button"
          :aria-pressed="i === picked"
          @click="picked = i"
        >
          <b><GitBranch /> {{ item.branch || "—" }}</b>
          <small>{{ stamp(item.createdAt) }}</small>
          <span class="verdict" :class="{ ok: item.outcome === 'accepted' }">{{
            reason(item.outcome)
          }}</span>
        </button>
      </div>
      <article v-if="current" class="dv-pad" aria-live="polite">
        <small>{{ stamp(current.createdAt) }}</small>
        <h3>{{ current.event }} · {{ current.branch || "—" }}</h3>
        <code v-if="current.commit">{{ current.commit }}</code>
        <div class="response" :class="{ ok: current.outcome === 'accepted' }">
          {{ reason(current.outcome) }}
        </div>
        <router-link
          v-if="current.runId"
          :to="{ name: 'run-detail', params: { id: current.runId } }"
          >{{ t("delivery.run") }} <ArrowUpRight
        /></router-link>
      </article>
    </div>
    <footer v-if="more || page > 1" class="dv-tools">
      <AppButton :disabled="busy || page <= 1" @click="load(page - 1)">{{
        t("delivery.prev")
      }}</AppButton>
      {{ page }}
      <AppButton :disabled="busy || !more" @click="load(page + 1)">{{
        t("delivery.next")
      }}</AppButton>
    </footer>
    <dialog
      ref="dialog"
      class="dv-sheet"
      :aria-label="t('delivery.simulate')"
      @close="resetPreview"
    >
      <header class="dv-tools">
        <h2>{{ t("delivery.simulate") }}</h2>
        <button
          type="button"
          class="dv-close"
          :aria-label="t('delivery.close')"
          @click="dialog?.close()"
        >
          <X />
        </button>
      </header>
      <form class="dv-pad" @submit.prevent="simulate">
        <small>{{ t("delivery.saved") }}</small>
        <label
          >{{ t("delivery.branch")
          }}<input
            v-model="branch"
            class="dv-input"
            maxlength="255"
            placeholder="release/1.0"
            required
            autofocus
        /></label>
        <label
          >{{ t("delivery.files")
          }}<textarea
            v-model="paths"
            class="dv-input"
            rows="4"
            maxlength="51200"
            placeholder="src/main.go"
          />
        </label>
        <div
          v-if="result"
          class="response"
          :class="{ ok: result.outcome === 'accepted' }"
          role="status"
        >
          <b>{{
            result.outcome === "accepted"
              ? t("delivery.matched")
              : reason(result.outcome)
          }}</b>
          <code v-if="result.pattern">{{ result.pattern }}</code>
          <span v-if="result.pathCheck !== 'not_reached'">{{
            t(`delivery.path_${result.pathCheck}`)
          }}</span>
        </div>
        <p v-if="invalid" role="alert">{{ t("delivery.invalid") }}</p>
        <AppButton
          variant="primary"
          type="submit"
          :loading="checking"
          :disabled="!branch.trim()"
          >{{ t("delivery.check") }}</AppButton
        >
      </form>
    </dialog>
  </details>
</template>
<style scoped>
.diagnostics {
  margin-block: 16px;
}
summary {
  display: flex;
  gap: 10px;
  align-items: center;
  cursor: pointer;
  min-height: 48px;
  padding: 0 18px;
  font-weight: 600;
}
summary::-webkit-details-marker {
  display: none;
}
summary svg:first-child {
  color: var(--color-primary);
}
.caret {
  margin-inline-start: auto;
}
details[open] .caret {
  transform: rotate(180deg);
}
details[open] summary,
.recent button:not(:last-child) {
  border-bottom: 1px solid var(--color-border);
}
.records {
  display: grid;
  grid-template-columns: minmax(0, 42%) minmax(0, 1fr);
  border-top: 1px solid var(--color-border);
}
.recent {
  overflow: auto;
  max-height: 345px;
  border-inline-end: 1px solid var(--color-border);
  padding: 6px;
}
.recent button {
  display: grid;
  gap: 4px;
  width: 100%;
  text-align: start;
  border: 0;
  padding: 12px;
  background: transparent;
  font: inherit;
  color: inherit;
  cursor: pointer;
  overflow-wrap: anywhere;
  border-radius: 8px;
}
.recent button:hover {
  background: var(--color-card-2);
}
.recent button[aria-pressed="true"] {
  background: var(--color-primary-soft);
  color: var(--color-primary);
}
.verdict {
  color: var(--color-dim);
  font-size: 12px;
}
.verdict:before {
  content: "";
  display: inline-block;
  margin-right: 6px;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: currentColor;
}
article h3,
article code {
  display: block;
  margin-block: 10px;
}
article code {
  color: var(--color-dim);
  font-size: 12px;
}
.response {
  display: grid;
  gap: 6px;
  padding: 14px;
  background: var(--color-card-2);
  border-radius: 9px;
  margin-block: 12px;
  overflow-wrap: anywhere;
}
.ok {
  color: var(--color-green);
}
.response.ok {
  background: var(--color-green-soft);
}
form,
label {
  display: grid;
  gap: 8px;
  min-width: 0;
}
form {
  gap: 16px;
}
form button {
  justify-self: end;
}
form .dv-input {
  width: 100%;
  resize: vertical;
  color: inherit;
}
@media (max-width: 680px) {
  .records {
    display: block;
  }
  .recent {
    max-height: 200px;
    border: 0;
    border-bottom: 1px solid var(--color-border);
  }
}
</style>
