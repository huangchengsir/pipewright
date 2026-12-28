<script setup lang="ts">
import { computed, ref, watch } from "vue";
import AppSelect from "../ui/AppSelect.vue";
import PermissionGate from "../PermissionGate.vue";
import OfflinePanel from "./OfflinePanel.vue";
import { usePermissions } from "../../composables/usePermission";
import { usePermissionStore } from "../../stores/permissions";
import { useDeliveryText } from "./text";
const props = defineProps<{ projects: { id: string; name: string }[] }>();
const { t } = useDeliveryText();
const permissions = usePermissionStore();
const query = (id: string) => ({ action: "offline.read", resourceId: id });
usePermissions(() => props.projects.slice(0, 256).map((p) => query(p.id)));
const options = computed(() =>
  props.projects
    .filter((p) => permissions.allowed(permissions.activeTeam, query(p.id)))
    .map((p) => ({ label: p.name, value: p.id })),
);
const selected = ref(""),
  opened = ref(false);
watch(
  options,
  (list) => {
    if (!list.some((p) => p.value === selected.value))
      selected.value = list[0]?.value ?? "";
  },
  { immediate: true },
);
</script>
<template>
  <details
    v-if="options.length"
    class="delivery-section"
    @toggle="opened = ($event.target as HTMLDetailsElement).open"
  >
    <summary>
      <svg
        width="16"
        height="16"
        fill="none"
        viewBox="0 0 24 24"
        stroke="currentColor"
        stroke-width="1.7"
        aria-hidden="true"
      >
        <path
          d="M3 7 12 2 21 7V17L12 22 3 17Z M3 7 12 12 21 7 M12 12V22 M7.5 4.5 16.5 9.5"
        /></svg
      >{{ t("offline")
      }}<svg
        class="arrow"
        viewBox="0 0 16 16"
        width="14"
        height="14"
        fill="none"
        stroke="currentColor"
        aria-hidden="true"
      >
        <path d="M3 6 8 11 13 6" />
      </svg>
    </summary>
    <template v-if="opened && selected">
      <AppSelect
        v-if="options.length > 1"
        v-model="selected"
        :options="options"
        :aria-label="t('project')"
        searchable
        min-width="0"
      />
      <PermissionGate :query="query(selected)"
        ><OfflinePanel
          :key="permissions.activeTeam + ':' + selected"
          :project-id="selected"
          :project-name="options.find((o) => o.value === selected)?.label"
      /></PermissionGate>
    </template>
  </details>
</template>
<style scoped>
.delivery-section {
  display: grid;
  gap: 10px;
  min-width: 0;
}
.delivery-section[open] .arrow {
  transform: rotate(180deg);
}
.delivery-section summary {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  width: fit-content;
  list-style: none;
  font-size: 13px;
  font-weight: 600;
  cursor: pointer;
  padding: 7px 12px;
  border: 1px solid var(--color-border-strong);
  border-radius: 8px;
  background: var(--color-card);
  color: var(--color-text);
}
.delivery-section[open] summary {
  margin-bottom: 8px;
}
.delivery-section :deep(.dl-panel) {
  margin-top: 10px;
}
</style>
