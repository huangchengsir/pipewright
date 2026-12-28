<script setup lang="ts">
import { computed, reactive, ref } from "vue";
import AppButton from "../ui/AppButton.vue";
import AppSelect from "../ui/AppSelect.vue";
import DeliveryDialog from "./DeliveryDialog.vue";
import { labels, platforms, useDelivery, date } from "./useDelivery";
import { useDeliveryText } from "./text";
interface Node {
  id: string;
  revision: number;
  name: string;
  pool: string;
  labels: string[];
  slots: number;
  busy: number;
  platform: string;
  state: string;
  lastSeen: number;
  fingerprint: string;
}
interface Task {
  created: number;
  id: string;
  pool: string;
  runId: string;
  state: string;
  reason: string;
}
interface Pair {
  id: string;
  code: string;
  expiresAt: number;
}
const { t, state, tone } = useDeliveryText();
const pairing = ref<Pair>();
const node = ref<Node>();
const mode = ref("");
const fingerprint = ref("");
const form = reactive({
  name: "",
  pool: "",
  labels: "",
  slots: 1,
  platform: "linux/amd64",
});
function close() {
  mode.value = "";
  pairing.value = undefined;
  node.value = undefined;
  fingerprint.value = "";
}
const { data, busy, error, request, read, reload, perform, poll } =
  useDelivery<{ enabled: boolean; nodes: Node[]; tasks: Task[] }>(
    "agents",
    "",
    "list",
    close,
  );
const props = defineProps<{
  ssh?: { id: string; name: string; reachable: boolean }[];
}>();
const search = ref("");
const filter = ref("all");
function matches(...values: string[]) {
  return values
    .join(" ")
    .toLocaleLowerCase()
    .includes(search.value.trim().toLocaleLowerCase());
}
const filtered = computed(() =>
  filter.value === "ssh"
    ? []
    : nodes.value.filter((n) =>
        matches(n.name, n.pool, n.platform, ...(n.labels || [])),
      ),
);
const direct = computed(() =>
  filter.value === "agent"
    ? []
    : props.ssh?.filter((n) => matches(n.name)) || [],
);
const queued = computed(
  () => data.value?.tasks?.filter((j) => j.state === "queued").length || 0,
);
const buckets = computed(() => {
  const now = Date.now() / 1000;
  const values = Array.from({ length: 12 }, () => 0);
  for (const job of data.value?.tasks ?? []) {
    const i = 11 - Math.floor((now - job.created) / 300);
    if (i >= 0 && i < 12) values[i] = (values[i] ?? 0) + 1;
  }
  const max = Math.max(1, ...values);
  return values.map((count) => ({ count, height: (count / max) * 100 + "%" }));
});
const nodes = computed(() => data.value?.nodes ?? []);
const active = computed(() => nodes.value.filter((n) => n.state === "online"));
const slots = computed(() => active.value.reduce((a, n) => a + n.slots, 0));
const used = computed(() => active.value.reduce((a, n) => a + n.busy, 0));
poll(() => !mode.value && !!data.value?.enabled);
function open(action: string, n?: Node) {
  error.value = "";
  mode.value = action;
  node.value = n;
  if (!n)
    Object.assign(form, {
      name: "",
      pool: "",
      labels: "",
      slots: 1,
      platform: "linux/amd64",
    });
}
async function submit() {
  const n = node.value;
  await perform(async () => {
    if (!n) {
      pairing.value = await request<Pair>("pair", {
        ...form,
        labels: labels(form.labels),
      });
      mode.value = "pairCode";
    } else {
      await request(mode.value, {
        id: n.id,
        revision: n.revision,
        ...(mode.value === "approve"
          ? { fingerprint: fingerprint.value.trim() }
          : {}),
      });
      close();
    }
    await read();
  });
}
</script>
<template>
  <section class="dl dl-panel pool-dashboard">
    <div class="dl-bar">
      <h2>{{ t("agents") }}</h2>
      <div class="dl-actions">
        <AppButton :disabled="busy" @click="reload">{{
          t("refresh")
        }}</AppButton
        ><AppButton
          v-if="data?.enabled"
          variant="primary"
          :disabled="busy"
          @click="open('pair')"
          >{{ t("pair") }}</AppButton
        >
      </div>
    </div>
    <p v-if="!mode && error" role="alert">{{ error }}</p>
    <p v-if="data && !data.enabled" class="muted">
      {{ t("unavailable") }} · <code>PIPEWRIGHT_AGENT_ENABLED=1</code>
    </p>
    <div v-if="data" class="pool-summary">
      <div class="pool-metrics">
        <div>
          <small>{{ t("running") }}</small
          ><strong
            >{{ used }} <small>/ {{ slots }}</small></strong
          >
        </div>
        <div>
          <small>{{ t("queued") }}</small
          ><strong>{{ queued }}</strong>
        </div>
        <div>
          <small>{{ t("online") }}</small
          ><strong
            >{{ active.length }} <small>/ {{ nodes.length }}</small></strong
          >
        </div>
      </div>
      <div v-if="data.tasks?.length" class="pool-history">
        <small>{{ t("history") }}</small>
        <div class="pool-bars">
          <i
            v-for="(b, k) of buckets"
            :key="k"
            :style="{ height: b.height }"
            :title="String(b.count)"
          />
        </div>
      </div>
    </div>
    <div v-if="data" class="dl-bar">
      <div class="pool-filter">
        <button
          v-for="item in [
            {
              id: 'all',
              name: t('all'),
              total: nodes.length + (ssh?.length || 0),
            },
            { id: 'agent', name: 'Agent', total: nodes.length },
            { id: 'ssh', name: 'SSH', total: ssh?.length || 0 },
          ]"
          :key="item.id"
          type="button"
          :aria-pressed="item.id === filter"
          @click="filter = item.id"
        >
          {{ item.name }} {{ item.total }}
        </button>
      </div>
      <label class="dl-field"
        ><input
          type="search"
          v-model="search"
          :aria-label="t('search')"
          :placeholder="t('search')"
      /></label>
    </div>
    <p v-if="data && !filtered.length && !direct.length" class="muted">
      {{ t("empty") }}
    </p>
    <div v-else class="dl-list">
      <div v-for="n in filtered" :key="n.id" class="dl-row">
        <div>
          <h3>{{ n.name }}</h3>
          <code>{{ n.platform }} {{ n.labels?.join(" · ") }}</code>
        </div>
        <span class="pool-type">{{ n.pool }}</span>
        <span class="dl-tag" :data-state="tone(n.state)">{{
          state(n.state)
        }}</span>
        <span class="pool-meter"
          ><meter
            :max="n.slots"
            :value="n.busy"
            :aria-label="t('slots')"
          ></meter
          ><code>{{ n.busy }} / {{ n.slots }}</code></span
        >
        <small>{{ t("seen") }} {{ date(n.lastSeen * 1000) }}</small>
        <div
          v-if="n.state !== 'revoked' && n.state !== 'expired'"
          class="dl-actions"
        >
          <AppButton
            v-if="n.state === 'pending' && data?.enabled"
            :disabled="busy"
            @click="open('approve', n)"
            >{{ t("approve") }}</AppButton
          >
          <AppButton
            v-if="
              ['online', 'offline', 'paused'].includes(n.state) && data?.enabled
            "
            :disabled="busy"
            @click="open(n.state === 'paused' ? 'resume' : 'pause', n)"
            >{{ n.state === "paused" ? t("resume") : t("pause") }}</AppButton
          >
          <AppButton
            variant="ghost"
            :disabled="busy"
            @click="open('revoke', n)"
            >{{ t("revoke") }}</AppButton
          >
        </div>
      </div>
      <div v-for="n in direct" :key="'ssh-' + n.id" class="dl-row">
        <div>
          <h3>{{ n.name }}</h3>
          <small>{{ t("legacy") }}</small>
        </div>
        <span class="pool-type">SSH</span
        ><span class="dl-tag" :data-state="n.reachable ? 'is-ok' : ''">{{
          n.reachable ? t("online") : t("offlineNode")
        }}</span>
      </div>
    </div>
    <template v-if="data?.tasks?.length"
      ><h3>{{ t("tasks") }}</h3>
      <div class="dl-list">
        <div v-for="job in data.tasks" :key="job.id" class="dl-row">
          <div>
            {{ job.pool }}<code>{{ job.runId }}</code>
          </div>
          <span class="dl-tag" :data-state="tone(job.state)">{{
            state(job.state)
          }}</span
          ><small v-if="job.reason">{{ state(job.reason) }}</small>
        </div>
      </div>
    </template>
    <DeliveryDialog
      v-if="mode"
      :title="state(mode)"
      :busy="busy"
      :error="error"
      @close="close"
    >
      <template v-if="pairing">
        <p>{{ t("pairHelp") }}</p>
        <div class="dl-summary">
          <code>{{ pairing.code }}</code
          ><small
            >{{ t("expires") }} {{ date(pairing.expiresAt * 1000) }}</small
          >
        </div>
        <code
          >pipewright-agent -server https://&lt;host&gt; -identity
          /path/to/identity</code
        >
      </template>
      <template v-else-if="!node">
        <div class="dl-grid">
          <label class="dl-field"
            >{{ t("name")
            }}<input
              v-model.trim="form.name"
              autocomplete="off"
              maxlength="63"
              placeholder="build-01"
          /></label>
          <label class="dl-field"
            >{{ t("pool")
            }}<input
              v-model.trim="form.pool"
              maxlength="63"
              placeholder="linux-ci"
          /></label>
          <div class="dl-field">
            {{ t("platform")
            }}<AppSelect
              v-model="form.platform"
              :options="platforms"
              :aria-label="t('platform')"
              min-width="0"
            />
          </div>
          <label class="dl-field"
            >{{ t("slots")
            }}<input v-model.number="form.slots" type="number" min="1" max="16"
          /></label>
        </div>
        <label class="dl-field"
          >{{ t("labels")
          }}<input v-model="form.labels" placeholder="java, docker"
        /></label>
      </template>
      <template v-else>
        <div class="dl-summary">
          <h3>{{ node.name }} · {{ node.pool }}</h3>
          <code>{{ node.platform }}</code>
        </div>
        <label v-if="mode === 'approve'" class="dl-field"
          >{{ t("fingerprint")
          }}<input
            v-model.trim="fingerprint"
            autocomplete="off"
            placeholder="SHA-256"
        /></label>
        <p v-else>{{ state(mode) }} · {{ node.name }}?</p>
      </template>
      <template #actions>
        <AppButton :disabled="busy" @click="close">{{ t("close") }}</AppButton>
        <AppButton
          v-if="!pairing"
          :variant="mode === 'revoke' ? 'danger' : 'primary'"
          :loading="busy"
          :disabled="
            node
              ? mode === 'approve' &&
                (!fingerprint || fingerprint !== node.fingerprint)
              : !form.name ||
                !form.pool ||
                !Number.isInteger(form.slots) ||
                form.slots < 1 ||
                form.slots > 16
          "
          @click="submit"
          >{{ state(mode) }}</AppButton
        >
      </template>
    </DeliveryDialog>
  </section>
</template>

<style scoped>
.pool-dashboard {
  container-type: inline-size;
}
.pool-summary {
  display: flex;
  align-items: center;
  gap: 24px;
  border-block: var(--dl-line);
  padding-block: 18px;
  flex-wrap: wrap;
}
.pool-metrics {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 12px;
  flex: 1 1 320px;
}
.pool-metrics strong {
  display: block;
  font-size: 25px;
  font-weight: 600;
  line-height: 1.35;
  font-variant-numeric: tabular-nums;
}
.pool-metrics strong small {
  font-size: 14px;
  font-weight: 450;
}
.pool-history {
  flex: 1 1 260px;
}
.pool-bars {
  display: flex;
  align-items: end;
  height: 42px;
  gap: 5px;
}
.pool-bars i {
  flex: 1;
  background: var(--color-primary);
  min-height: 2px;
  border-radius: 3px 3px 1px 1px;
}
.pool-filter,
.pool-meter {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}
.pool-filter button {
  border: none;
  border-radius: 7px;
  background: none;
  padding: 4px 10px;
  color: var(--color-dim);
  cursor: pointer;
}
.pool-filter button[aria-pressed="true"] {
  background: var(--color-primary-soft);
  color: var(--color-primary);
}
.pool-meter meter {
  width: 62px;
  height: 10px;
  accent-color: var(--color-primary);
}
.pool-meter meter::-webkit-meter-optimum-value {
  background: var(--color-primary);
}
.pool-type {
  max-width: 18%;
}
@container (max-width:800px) {
  .pool-dashboard .dl-row {
    flex-wrap: wrap;
    gap: 8px;
  }
  .pool-dashboard .dl-row > div:first-child {
    flex-basis: 100%;
  }
  .pool-type {
    max-width: 100%;
  }
}
</style>
