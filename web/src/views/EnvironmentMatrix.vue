<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { useI18n } from "vue-i18n";
import {
  Box as IconBox,
  GitCommit as IconGitCommit,
  Search as IconSearch,
  X as IconX,
  AlertCircle as IconAlertCircle,
} from "@vicons/tabler";
import AppSelect from "../components/ui/AppSelect.vue";
import AppButton from "../components/ui/AppButton.vue";
import { useIdentityRequestScope } from "../composables/useAuthorizedRequestScope";
import {
  listEnvironmentDeployments,
  type EnvironmentTimeline,
} from "../api/environments";
import { different, attention, versionLabel } from "./environmentMatrix";
const { t } = useI18n();
const props = defineProps<{ projects: { id: string; name: string }[] }>();
const emit = defineEmits<{ (e: "select", id: string): void }>();
type Row = {
  id: string;
  name: string;
  items: EnvironmentTimeline[];
  error?: boolean;
};
const rows = ref<Row[]>([]),
  page = ref(1),
  term = ref(""),
  filter = ref("all"),
  base = ref(""),
  loading = ref(false);
const dialog = ref<HTMLDialogElement>(),
  detail = ref<{ row: Row; env: EnvironmentTimeline }>();
const size = 8;
const pages = computed(() =>
  Math.max(1, Math.ceil(props.projects.length / size)),
);
const columns = computed(() =>
  Array.from(
    new Set(rows.value.flatMap((r) => r.items.map((item) => item.environment))),
  ),
);
const choices = computed(() => [
  { label: t("delivery.baseline"), value: "" },
  ...columns.value.map((value) => ({ label: value, value })),
]);
const visible = computed(() =>
  rows.value.filter((row) => {
    const q = term.value.toLowerCase().trim();
    if (
      q &&
      !row.name.toLowerCase().includes(q) &&
      !row.items.some((e) =>
        [e.active?.commit, versionLabel(e)].some((s) =>
          s?.toLowerCase().includes(q),
        ),
      )
    )
      return false;
    if (filter.value === "diff")
      return row.items.some((e) => different(e, find(row, base.value)));
    if (filter.value === "review")
      return row.error || row.items.some(attention);
    return true;
  }),
);
function find(row: Row, name: string) {
  return row.items.find((e) => e.environment === name);
}
let seq = 0;
function clear() {
  seq++;
  rows.value = [];
  detail.value = undefined;
  if (dialog.value?.open) dialog.value.close();
  loading.value = false;
}
const scope = useIdentityRequestScope(clear);
async function load() {
  clear();
  if (!scope.active()) return;
  const ticket = seq;
  loading.value = true;
  const list = props.projects.slice((page.value - 1) * size, page.value * size);
  const result: Row[] = [];
  // Bound the fan-out and retain the authorized project order.
  for (let i = 0; i < list.length; i += 2) {
    const batch = await Promise.all(
      list.slice(i, i + 2).map(async (p) => {
        try {
          return {
            ...p,
            items: await scope.run(() =>
              listEnvironmentDeployments(p.id, undefined, scope.requestOptions),
            ),
          };
        } catch {
          return { ...p, items: [], error: true };
        }
      }),
    );
    if (seq !== ticket || !scope.active()) return;
    result.push(...batch);
  }
  rows.value = result;
  if (base.value && !columns.value.includes(base.value)) {
    base.value = "";
    filter.value = "all";
  }
  loading.value = false;
}
function inspect(row: Row, name: string) {
  const env = find(row, name);
  if (!env) return;
  detail.value = { row, env };
  if (!dialog.value?.open) dialog.value?.showModal();
}
watch(
  () => props.projects,
  () => {
    if (page.value !== 1) page.value = 1;
    else void load();
  },
  { immediate: true },
);
watch(page, () => {
  term.value = "";
  void load();
});
watch(base, () => {
  if (!base.value && filter.value === "diff") filter.value = "all";
});
onBeforeUnmount(clear);
defineExpose({ load });
</script>
<template>
  <section class="delivery-surface matrix" :aria-busy="loading">
    <div class="dv-tools">
      <div class="dv-tabs">
        <button
          v-for="k in ['all', 'diff', 'review']"
          :key="k"
          type="button"
          :disabled="k === 'diff' && !base"
          :aria-pressed="filter === k"
          @click="filter = k"
        >
          {{ t("delivery." + k) }}
        </button>
      </div>
      <div class="dv-fields">
        <AppSelect
          v-model="base"
          :options="choices"
          :aria-label="t('delivery.baseline')"
          min-width="0"
          portal
          searchable
        />
        <label class="dv-input"
          ><IconSearch /><input
            type="search"
            v-model="term"
            :placeholder="t('delivery.search')"
            :aria-label="t('delivery.search')"
        /></label>
      </div>
    </div>
    <div v-if="loading" class="dv-empty" role="status">
      {{ t("delivery.loading") }}
    </div>
    <div v-else-if="!visible.length" class="dv-empty">
      {{ t("delivery.empty") }}
    </div>
    <div
      v-else
      class="matrix-scroll"
      tabindex="0"
      role="region"
      :aria-label="t('delivery.matrix')"
    >
      <table>
        <thead>
          <tr>
            <th scope="col">{{ t("delivery.app") }}</th>
            <th
              v-for="c in columns"
              :key="c"
              scope="col"
              :class="{ baseline: c === base }"
            >
              <IconGitCommit /> {{ c }}
            </th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in visible" :key="row.id">
            <th scope="row">
              <button
                class="app-link"
                type="button"
                @click="emit('select', row.id)"
              >
                <span class="box"><IconBox /></span
                ><span>{{ row.name }}</span></button
              ><small v-if="row.error || !row.items.length">{{
                t(row.error ? "delivery.unavailable" : "delivery.noVersion")
              }}</small>
            </th>
            <td
              v-for="name in columns"
              :key="name"
              :data-env="name"
              :class="{ baseline: name === base }"
            >
              <template
                v-for="env in [find(row, name)]"
                :key="env?.environmentId ?? name"
              >
                <button
                  v-if="env"
                  class="version"
                  type="button"
                  @click="inspect(row, name)"
                >
                  <span
                    ><i :class="{ warn: attention(env) }" /><b>{{
                      versionLabel(env) || t("delivery.unknown")
                    }}</b
                    ><small
                      v-if="different(env, find(row, base))"
                      class="flag"
                      >{{ t("delivery.different") }}</small
                    ></span
                  >
                  <small v-if="attention(env)" class="attention"
                    ><IconAlertCircle /> {{ t("delivery.review") }}</small
                  >
                  <small v-else-if="env.active"
                    ><template
                      v-if="
                        versionLabel(env) !== env.active.commit?.slice(0, 7)
                      "
                      >{{ env.active.commit?.slice(0, 7) }} · </template
                    >{{
                      new Date(env.active.deployedAt).toLocaleDateString()
                    }}</small
                  >
                </button>
                <span v-else class="blank">—</span>
              </template>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
    <footer class="dv-tools">
      <small>{{ t("delivery.latest") }}</small>
      <div class="dv-fields" v-if="pages > 1">
        <AppButton :disabled="loading || page === 1" @click="page--">{{
          t("delivery.prev")
        }}</AppButton
        >{{ page }} / {{ pages
        }}<AppButton :disabled="loading || page === pages" @click="page++">{{
          t("delivery.next")
        }}</AppButton>
      </div>
    </footer>
    <dialog
      ref="dialog"
      class="dv-sheet"
      :aria-label="t('delivery.details')"
      @close="detail = undefined"
    >
      <header class="dv-tools">
        <h2>{{ t("delivery.details") }}</h2>
        <button
          class="dv-close"
          autofocus
          type="button"
          :aria-label="t('delivery.close')"
          @click="dialog?.close()"
        >
          <IconX />
        </button>
      </header>
      <div class="dv-pad" v-if="detail">
        <h3>{{ detail.row.name }}</h3>
        <div class="levels">
          <button
            type="button"
            v-for="e in detail.row.items"
            :key="e.environment"
            :aria-pressed="e.environment === detail.env.environment"
            @click="inspect(detail.row, e.environment)"
          >
            <small>{{ e.environment }}</small
            ><strong>{{ versionLabel(e) || "—" }}</strong>
          </button>
        </div>
        <p v-if="attention(detail.env)" class="attention">
          {{ t("delivery.reviewHint") }}
        </p>
        <div v-if="detail.env.active" class="facts">
          <b>{{ t("delivery.success") }}</b>
          <code>{{ detail.env.active.commit || "—" }}</code>
          <small
            >{{ detail.env.active.branch }} ·
            {{ new Date(detail.env.active.deployedAt).toLocaleString() }}</small
          >
          <template v-if="detail.env.active.artifacts?.length"
            ><b>{{ t("delivery.artifacts") }}</b>
            <code
              v-for="artifact in detail.env.active.artifacts"
              :key="artifact.id"
              >{{ artifact.name }} · {{ artifact.reference }}</code
            ></template
          >
          <div
            v-for="target in detail.env.active.targets"
            :key="target.serverId"
            class="dv-tools"
          >
            {{ target.serverName }} <small>{{ target.status }}</small>
          </div>
          <router-link
            :to="{
              name: 'run-detail',
              params: { id: detail.env.active.runId },
            }"
            >{{ t("delivery.run") }}</router-link
          >
        </div>
        <p v-else>{{ t("delivery.noVersion") }}</p>
        <AppButton @click="emit('select', detail.row.id)">{{
          t("delivery.history")
        }}</AppButton>
      </div>
    </dialog>
  </section>
</template>
<style scoped>
.dv-fields :deep(.app-select) {
  flex: 1 1 160px;
  width: 180px;
  max-width: 100%;
}
.dv-fields .dv-input {
  flex: 1 1 180px;
  max-width: 260px;
}
@media (max-width: 640px) {
  .dv-fields .dv-input {
    max-width: 100%;
  }
}
.matrix-scroll {
  overflow: auto;
  max-height: 65dvh;
}
table {
  width: 100%;
  border-collapse: separate;
  border-spacing: 0;
  text-align: left;
}
thead {
  display: none;
}
tbody,
td,
th,
tr {
  display: block;
}
td,
th {
  padding: 8px 14px;
  border-block-start: 1px solid var(--color-border);
  vertical-align: middle;
}
td {
  display: grid;
  grid-template-columns: minmax(70px, 35%) 1fr;
  align-items: center;
}
td:before {
  content: attr(data-env);
  overflow-wrap: anywhere;
  color: var(--color-dim);
}
th {
  overflow-wrap: anywhere;
}
.levels button,
.version,
.app-link {
  font: inherit;
  color: inherit;
  background: none;
  border: 0;
  cursor: pointer;
}
.version,
.app-link {
  min-height: 44px;
  text-align: left;
  width: 100%;
  padding: 7px;
  border-radius: 8px;
  display: grid;
  gap: 5px;
  overflow-wrap: anywhere;
}
.app-link,
.version > span,
.attention,
.box {
  display: flex;
  align-items: center;
  gap: 9px;
}
.version > span {
  flex-wrap: wrap;
}
.app-link {
  font-weight: 600 !important;
}
.app-link:hover,
.version:hover,
.levels button[aria-pressed="true"] {
  background: var(--color-primary-soft);
  color: var(--color-primary);
}
.box {
  width: 33px;
  height: 33px;
  justify-content: center;
  border-radius: 9px;
  background: var(--color-primary-soft);
  color: var(--color-primary);
  flex: none;
}
.version i {
  height: 7px;
  width: 7px;
  border-radius: 50%;
  background: var(--color-green);
}
.version .warn {
  background: var(--color-amber);
}
.flag {
  background: var(--color-primary-soft);
  color: var(--color-primary);
  font-size: 11px;
  padding: 2px 6px;
  border-radius: 5px;
}
.attention {
  color: var(--color-amber);
}
.blank {
  color: var(--color-dim);
  padding: 6px;
}
.facts {
  display: grid;
  gap: 14px;
  overflow-wrap: anywhere;
  margin: 20px 0;
}
.levels {
  display: grid;
  gap: 9px;
  grid-template-columns: repeat(auto-fit, minmax(100px, 1fr));
  margin: 18px 0;
}
.levels button {
  padding: 10px;
  border: 1px solid var(--color-border-strong);
  border-radius: 9px;
  text-align: start;
  overflow-wrap: anywhere;
}
.levels strong {
  display: block;
  margin-top: 4px;
}
@media (min-width: 720px) {
  thead {
    display: table-header-group;
  }
  tbody {
    display: table-row-group;
  }
  tr {
    display: table-row;
  }
  td,
  th {
    display: table-cell;
    min-width: 175px;
    max-width: 250px;
  }
  td:before {
    display: none;
  }
  th {
    position: sticky;
    left: 0;
    background: var(--color-card);
    z-index: 1;
  }
  thead th {
    left: auto;
    top: 0;
    z-index: 2;
    padding: 14px 20px;
    background: var(--color-card-2);
    font-size: 13px;
    color: var(--color-dim);
  }
  thead th:first-child {
    left: 0;
    z-index: 3;
  }
  .baseline {
    background: var(--color-card-2);
    color: var(--color-primary);
  }
}
</style>
