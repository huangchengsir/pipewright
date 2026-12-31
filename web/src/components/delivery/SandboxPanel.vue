<script setup lang="ts">
import { ref, computed, watch } from "vue";
import AppButton from "../ui/AppButton.vue";
import AppSelect from "../ui/AppSelect.vue";
import PermissionGate from "../PermissionGate.vue";
import DeliveryDialog from "./DeliveryDialog.vue";
import { date, requestId, useDelivery } from "./useDelivery";
import { useDeliveryText } from "./text";
interface Service {
  name: string;
  ref?: string;
  projectId?: string;
  commit?: string;
  image: string;
  port: number;
  dependsOn?: string[];
}
interface Template {
  id: string;
  revision: number;
  name: string;
  provider: string;
  maxHours: number;
  services: Service[];
}
interface Plan extends Template {
  digest: string;
  cpuMillis: number;
  memoryMiB: number;
  diskMiB: number;
  expiresAt: string;
}
interface Instance {
  id: string;
  revision: number;
  name: string;
  status: string;
  expiresAt: string;
  entry: string;
  provider: string;
  reason?: string;
  services: Service[];
  resources: { kind: string; name: string; status: string; reason?: string }[];
}
const props = defineProps<{ projectId: string }>();
const { t, state, tone } = useDeliveryText();
const mode = ref(""),
  selected = ref(""),
  name = ref(""),
  hours = ref(1),
  prNumber = ref<number | string>(""),
  refs = ref<Record<string, string>>({});
const plan = ref<Plan>(),
  current = ref<Instance>();
let key = "";
function close() {
  mode.value = "";
  plan.value = undefined;
  current.value = undefined;
  refs.value = {};
  key = "";
}
const { data, busy, error, perform, request, reload, read, poll } =
  useDelivery<{
    enabled: boolean;
    templates: Template[];
    instances: Instance[];
  }>("env", props.projectId, "list", close);
const template = computed(() =>
  data.value?.templates?.find((item) => item.id === selected.value),
);
const query = (verb: string) => ({
  action: "sandbox." + verb,
  resourceId: props.projectId,
});
poll(
  () =>
    !mode.value &&
    !!data.value?.instances?.some((i) =>
      ["creating", "cleaning"].includes(i.status),
    ),
);
function defaults() {
  hours.value = Math.min(24, template.value?.maxHours ?? 1);
  refs.value = Object.fromEntries(
    (template.value?.services ?? [])
      .filter((n) => n.projectId)
      .map((n) => [n.name, n.ref || "artifact"]),
  );
}
watch(selected, defaults);
function open(action: string, item?: Instance) {
  error.value = "";
  current.value = item;
  mode.value = action;
  if (!item) {
    selected.value = data.value?.templates?.[0]?.id || "";
    defaults();
    name.value = "";
    prNumber.value = "";
    key = requestId();
  } else hours.value = 1;
}
function submit() {
  void perform(async () => {
    if (current.value) {
      const { id, revision } = current.value;
      await request(mode.value, {
        id,
        revision,
        ...(mode.value === "renew" ? { hours: hours.value } : {}),
      });
    } else {
      const form = {
        templateId: selected.value,
        revision: template.value?.revision,
        name: name.value,
        hours: hours.value,
        refs: refs.value,
        ...(prNumber.value !== "" ? { prNumber: Number(prNumber.value) } : {}),
      };
      if (!plan.value) {
        plan.value = await request<Plan>("preview", form);
        return;
      }
      await request("create", {
        ...form,
        digest: plan.value.digest,
        requestId: key,
      });
    }
    close();
    await read();
  });
}
</script>
<template>
  <section class="dl dl-panel">
    <div class="dl-bar">
      <h2>{{ t("sandbox") }}</h2>
      <div class="dl-actions">
        <AppButton :disabled="busy" @click="reload">{{
          t("refresh")
        }}</AppButton>
        <PermissionGate
          v-if="data?.templates?.length"
          :query="[query('create'), query('cleanup')]"
          ><AppButton
            variant="primary"
            :disabled="busy"
            @click="open('create')"
            >{{ t("create") }}</AppButton
          ></PermissionGate
        >
      </div>
    </div>
    <p v-if="error && !mode" role="alert">{{ error }}</p>
    <p v-if="data && !data.enabled" class="muted">
      {{ t("unavailable") }} · <code>PIPEWRIGHT_SANDBOX_CONFIG</code>
    </p>
    <p v-else-if="data && !data.instances?.length" class="muted">
      {{ t("empty") }}
    </p>
    <div class="dl-list">
      <div v-for="i in data?.instances" :key="i.id" class="dl-row">
        <div>
          <h3>{{ i.name }}</h3>
          <small
            >{{ i.provider }} · {{ t("expires") }}
            {{ date(i.expiresAt) }}</small
          ><code v-if="i.entry">{{ i.entry }}</code>
          <small v-if="i.reason">{{ state(i.reason) }}</small>
          <details>
            <summary>{{ t("services") }} · {{ i.services?.length }}</summary>
            <div class="dl-summary">
              <code v-for="s in i.services" :key="s.name"
                >{{ s.name }} · {{ s.commit || s.image }} · {{ s.port }}</code
              >
            </div>
          </details>
        </div>
        <span class="dl-tag" :data-state="tone(i.status)">{{
          state(i.status)
        }}</span>
        <div class="dl-actions">
          <PermissionGate v-if="i.status === 'ready'" :query="query('renew')"
            ><AppButton :disabled="busy" @click="open('renew', i)">{{
              t("renew")
            }}</AppButton></PermissionGate
          >
          <PermissionGate
            v-if="['ready', 'failed', 'retained'].includes(i.status)"
            :query="query('cleanup')"
            ><AppButton :disabled="busy" @click="open('cleanup', i)">{{
              t("cleanup")
            }}</AppButton></PermissionGate
          >
        </div>
      </div>
    </div>
    <DeliveryDialog
      v-if="mode"
      :title="state(mode)"
      :error="error"
      :busy="busy"
      @close="close"
    >
      <template v-if="current">
        <h3>{{ current.name }} · {{ current.provider }}</h3>
        <label v-if="mode === 'renew'" class="dl-field"
          >{{ t("hours") }}<input v-model.number="hours" type="number" min="1"
        /></label>
        <div v-else class="dl-summary">
          <p>{{ t("resources") }} · {{ current.resources?.length || 0 }}</p>
          <code v-for="r in current.resources" :key="r.kind + r.name"
            >{{ r.kind }} · {{ r.name }} · {{ state(r.status) }}
            {{ r.reason ? state(r.reason) : "" }}</code
          >
        </div>
      </template>
      <template v-else-if="!plan">
        <div class="dl-field">
          {{ t("template")
          }}<AppSelect
            v-model="selected"
            min-width="0"
            :aria-label="t('template')"
            :options="
              (data?.templates || []).map((i) => ({
                label: i.name + ' · ' + i.provider,
                value: i.id,
              }))
            "
          />
        </div>
        <label class="dl-field"
          >{{ t("name")
          }}<input
            v-model.trim="name"
            maxlength="100"
            placeholder="checkout-qa"
        /></label>
        <div class="dl-grid">
          <label class="dl-field"
            >{{ t("hours") }} ≤ {{ template?.maxHours
            }}<input
              v-model.number="hours"
              type="number"
              min="1"
              :max="template?.maxHours"
          /></label>
          <label class="dl-field"
            >{{ t("pr")
            }}<input
              v-model.number="prNumber"
              type="number"
              min="1"
              placeholder="#"
          /></label>
        </div>
        <div class="dl-summary">
          <h3>{{ t("services") }}</h3>
          <small>branch:main · tag:v1 · artifact</small>
          <div v-for="s in template?.services" :key="s.name">
            <label v-if="s.projectId" class="dl-field"
              >{{ s.name }}<input v-model.trim="refs[s.name]" maxlength="256"
            /></label>
            <code v-else>{{ s.name }} · {{ s.image }}</code>
          </div>
        </div>
      </template>
      <template v-else>
        <h3>{{ name }} · {{ plan.provider }}</h3>
        <p>
          {{ plan.cpuMillis }} mCPU · {{ plan.memoryMiB }} MiB RAM ·
          {{ plan.diskMiB }} MiB
        </p>
        <small>{{ t("expires") }} {{ date(plan.expiresAt) }}</small>
        <div class="dl-summary">
          <div v-for="s in plan.services" :key="s.name">
            <h3>{{ s.name }} · {{ s.port }}</h3>
            <code>{{ s.commit || s.image }}</code
            ><small v-if="s.dependsOn?.length">
              ← {{ s.dependsOn.join(", ") }}</small
            >
          </div>
        </div>
      </template>
      <template #actions>
        <AppButton
          :disabled="busy"
          @click="plan ? (plan = undefined) : close()"
          >{{ plan ? t("back") : t("close") }}</AppButton
        >
        <PermissionGate
          :query="
            mode === 'create'
              ? [query('create'), query('cleanup')]
              : query(mode)
          "
          ><AppButton
            :variant="mode === 'cleanup' ? 'danger' : 'primary'"
            :disabled="
              mode !== 'cleanup' &&
              (!Number.isInteger(hours) ||
                hours < 1 ||
                (!current && (!name || !template || hours > template.maxHours)))
            "
            :loading="busy"
            @click="submit"
            >{{ current || plan ? t("confirm") : t("preview") }}</AppButton
          ></PermissionGate
        >
      </template>
    </DeliveryDialog>
  </section>
</template>
