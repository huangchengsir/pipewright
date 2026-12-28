<script setup lang="ts">
import { ref, watch } from "vue";
import AppButton from "../ui/AppButton.vue";
import AppSelect from "../ui/AppSelect.vue";
import PermissionGate from "../PermissionGate.vue";
import DeliveryDialog from "./DeliveryDialog.vue";
import { useDelivery, labels, platforms } from "./useDelivery";
import { useDeliveryText } from "./text";
const props = defineProps<{
  projectId: string;
  legacy: string;
  canEdit: boolean;
}>();
const emit = defineEmits<{ selected: [value: boolean]; changed: [] }>();
const { t } = useDeliveryText();
interface Config {
  orphaned?: boolean;
  canReset?: boolean;
  revision: number;
  pool: string;
  platform: string;
  labels: string[];
  pools: string[];
  enabled: boolean;
}
const mode = ref(""),
  pool = ref(""),
  platform = ref("linux/amd64"),
  tags = ref("");
const { data, busy, error, reload, perform, request } = useDelivery<Config>(
  "agents",
  props.projectId,
  "status",
  () => {
    mode.value = "";
    emit("selected", false);
  },
);
watch(data, (v) => emit("selected", !!v?.pool || !!v?.orphaned));
function open(action: string) {
  mode.value = action;
  pool.value = data.value?.pool || data.value?.pools?.[0] || "";
  platform.value = data.value?.platform || "linux/amd64";
  tags.value = data.value?.labels?.join(", ") || "";
  error.value = "";
}
function save() {
  const revision = data.value?.revision;
  void perform(async () => {
    data.value = await request<Config>(
      mode.value,
      mode.value === "clear"
        ? { revision, ...(data.value?.orphaned ? { resetOrphan: true } : {}) }
        : {
            revision,
            pool: pool.value,
            platform: platform.value,
            labels: labels(tags.value),
          },
    );
    mode.value = "";
    emit("changed");
  });
}
</script>
<template>
  <div
    v-if="error || data?.enabled || data?.pool || data?.orphaned"
    class="dl pool-select"
  >
    <div v-if="!mode && error" class="dl-bar">
      <span role="alert">{{ error }}</span
      ><AppButton @click="reload">{{ t("refresh") }}</AppButton>
    </div>
    <div v-if="data" class="dl-bar">
      <div>
        <h3>
          {{
            data.orphaned
              ? t("resetLocal")
              : data.pool
                ? t("pool") + " · " + data.pool
                : t("legacy")
          }}
        </h3>
        <small v-if="data.pool"
          >{{ data.platform }} ·
          {{ data.enabled ? t("noFallback") : t("unavailable") }}</small
        >
      </div>
      <PermissionGate
        v-if="canEdit"
        :query="{ action: 'agent.use', resourceId: projectId }"
      >
        <div class="dl-actions">
          <AppButton v-if="data.pool || data.canReset" @click="open('clear')">{{
            t("legacy")
          }}</AppButton>
          <AppButton
            v-if="data.enabled && !data.orphaned"
            :disabled="!data.pools?.length"
            @click="open('configure')"
            >{{ t("configure") }}</AppButton
          >
        </div>
      </PermissionGate>
    </div>
    <DeliveryDialog
      v-if="mode"
      :title="mode === 'clear' ? t('legacy') : t('configure')"
      :busy="busy"
      :error="error"
      @close="mode = ''"
    >
      <p v-if="mode === 'clear'">
        {{ data?.orphaned ? t("resetLocal") : t("legacy") + " · " + legacy }}
      </p>
      <template v-else>
        <div class="dl-grid">
          <div class="dl-field">
            {{ t("pool")
            }}<AppSelect
              v-model="pool"
              min-width="0"
              :options="
                (data?.pools ?? []).map((value) => ({ value, label: value }))
              "
              :aria-label="t('pool')"
            />
          </div>
          <div class="dl-field">
            {{ t("platform")
            }}<AppSelect
              v-model="platform"
              min-width="0"
              :options="platforms"
              :aria-label="t('platform')"
            />
          </div>
        </div>
        <label class="dl-field"
          >{{ t("labels") }}<input v-model="tags" placeholder="java, docker"
        /></label>
        <small>{{ t("noFallback") }}</small>
      </template>
      <template #actions
        ><AppButton :disabled="busy" @click="mode = ''">{{
          t("close")
        }}</AppButton
        ><PermissionGate
          v-if="canEdit"
          :query="{ action: 'agent.use', resourceId: projectId }"
          ><AppButton
            variant="primary"
            :loading="busy"
            :disabled="mode !== 'clear' && !pool"
            @click="save"
            >{{ t("confirm") }}</AppButton
          ></PermissionGate
        ></template
      >
    </DeliveryDialog>
  </div>
</template>
<style scoped>
.pool-select {
  margin-bottom: 12px;
}
</style>
