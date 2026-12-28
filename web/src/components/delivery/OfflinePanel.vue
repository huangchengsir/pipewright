<script setup lang="ts">
import { ref } from "vue";
import PermissionGate from "../PermissionGate.vue";
import AppButton from "../ui/AppButton.vue";
import AppSelect from "../ui/AppSelect.vue";
import DeliveryDialog from "./DeliveryDialog.vue";
import { date, size, useDelivery, requestId } from "./useDelivery";
import { useDeliveryText } from "./text";
interface Target {
  id: string;
  customer: string;
  version: string;
  platform: string;
  arch: string;
  baseline: string;
  irreversible: boolean;
  size: number;
  files: { path: string; sha256: string; size: number }[];
}
interface Option extends Target {
  revision: string;
}
interface Item extends Target {
  revision: number;
  digest: string;
  state: string;
  createdAt: number;
}
const props = defineProps<{ projectId: string; projectName?: string }>();
const { t, state, tone } = useDeliveryText();
const selected = ref(""),
  mode = ref(""),
  plan = ref<Option>(),
  item = ref<Item>(),
  receipt = ref<File>();
let key = "";
function close() {
  mode.value = "";
  plan.value = undefined;
  item.value = undefined;
  receipt.value = undefined;
  key = "";
}
const { data, error, busy, scope, reload, request, read, perform } =
  useDelivery<{ configured: boolean; items: Item[]; options: Option[] }>(
    "offline",
    props.projectId,
    "list",
    close,
  );
const query = (verb: string) => ({
  action: "offline." + verb,
  resourceId: props.projectId,
});
const title = (o: Target) =>
  [o.customer, o.version, o.platform, o.arch].join(" · ");
function open(i?: Item) {
  error.value = "";
  selected.value = data.value?.options?.[0]?.id ?? "";
  mode.value = i ? "receipt" : "package";
  item.value = i;
  key = requestId();
}
function choose(e: Event) {
  receipt.value = (e.target as HTMLInputElement).files?.[0];
}
function submit() {
  void perform(async () => {
    const i = item.value;
    if (i) {
      if (!receipt.value || receipt.value.size > 196608) throw Error();
      const content = JSON.parse(await receipt.value.text());
      await request("receipt", {
        id: i.id,
        revision: i.revision,
        receipt: content,
      });
    } else if (plan.value) {
      await request("create", {
        optionId: plan.value.id,
        revision: plan.value.revision,
        requestId: key,
      });
    } else {
      plan.value = await request<Option>("preview", {
        optionId: selected.value,
      });
      return;
    }
    close();
    await read();
  });
}
function download(i: Item) {
  void perform(async () => {
    const filename = "pipewright-" + i.id + ".pwb";
    const picker = (
      window as Window & {
        showSaveFilePicker?: (options: { suggestedName: string }) => Promise<{
          createWritable: () => Promise<WritableStream<Uint8Array>>;
        }>;
      }
    ).showSaveFilePicker;
    if (!picker && i.size > 256 * 1024 * 1024) {
      error.value = t("streamRequired");
      return;
    }
    let target: Awaited<ReturnType<NonNullable<typeof picker>>> | undefined;
    try {
      target = picker
        ? await picker.call(window, { suggestedName: filename })
        : undefined;
    } catch (e) {
      if (e instanceof DOMException && e.name === "AbortError") return;
      throw e;
    }
    try {
      const response = await scope.run(async () => {
        const { http } = await import("../../api/http");
        return http.post<Response>(
          "/api/delivery/offline/download",
          {
            projectId: props.projectId,
            payload: { id: i.id, revision: i.revision },
          },
          { ...scope.requestOptions, binaryResponse: true },
        );
      });
      if (!response.body) throw Error();
      if (target) {
        let count = 0;
        const verifySize = new TransformStream<Uint8Array, Uint8Array>({
          transform(chunk, controller) {
            count += chunk.byteLength;
            if (count > i.size) throw Error();
            controller.enqueue(chunk);
          },
          flush() {
            if (count !== i.size) throw Error();
          },
        });
        await response.body
          .pipeThrough(verifySize)
          .pipeTo(await target.createWritable(), {
            signal: scope.requestOptions.signal ?? undefined,
          });
      } else {
        const blob = await response.blob();
        if (!scope.active() || blob.size !== i.size) throw Error();
        const a = document.createElement("a");
        a.href = URL.createObjectURL(blob);
        a.download = filename;
        a.click();
        window.setTimeout(() => URL.revokeObjectURL(a.href), 30000);
      }
    } finally {
      if (scope.active()) await read();
    }
  });
}
</script>
<template>
  <section class="dl dl-panel">
    <div class="dl-bar">
      <h2>{{ projectName || t("offline") }}</h2>
      <div class="dl-actions">
        <AppButton :disabled="busy" @click="reload">{{
          t("refresh")
        }}</AppButton>
        <PermissionGate v-if="data?.options?.length" :query="query('create')"
          ><AppButton variant="primary" :disabled="busy" @click="open()">{{
            t("package")
          }}</AppButton></PermissionGate
        >
      </div>
    </div>
    <p v-if="!mode && error" role="alert">{{ error }}</p>
    <p v-if="data && !data.configured" class="muted">
      {{ t("unavailable") }} · <code>offline/catalog.json</code>
    </p>
    <p v-else-if="data && !data.options?.length" class="muted">
      {{ t("noApproval") }}
    </p>
    <div class="dl-list">
      <div v-for="i in data?.items" :key="i.id" class="dl-row">
        <div>
          <h3>{{ title(i) }}</h3>
          <small>{{ date(i.createdAt) }} · {{ size(i.size) }}</small
          ><code>SHA-256 · {{ i.digest }}</code>
        </div>
        <span class="dl-tag" :data-state="tone(i.state)">{{
          i.state === "ready"
            ? t("packed")
            : i.state === "pending"
              ? t("awaitReceipt")
              : state(i.state)
        }}</span>
        <div class="dl-actions">
          <PermissionGate
            v-if="['ready', 'pending'].includes(i.state)"
            :query="query('export')"
            ><AppButton :disabled="busy" @click="download(i)">{{
              t("export")
            }}</AppButton></PermissionGate
          >
          <PermissionGate v-if="i.state === 'pending'" :query="query('receipt')"
            ><AppButton :disabled="busy" @click="open(i)">{{
              t("receipt")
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
      <template v-if="item">
        <h3>{{ title(item) }}</h3>
        <code>SHA-256 · {{ item.digest }}</code>
        <label class="dl-field"
          >{{ t("receipt") }} · JSON<input
            type="file"
            accept=".json,application/json"
            @change="choose"
        /></label>
      </template>
      <template v-else-if="plan">
        <div>
          <h3>{{ title(plan) }}</h3>
          <small
            >{{ t("baseline") }} {{ plan.baseline || "—" }} ·
            {{ size(plan.size) }}</small
          >
        </div>
        <p v-if="plan.irreversible" role="alert">{{ t("irreversible") }}</p>
        <div class="dl-summary">
          <div v-for="f in plan.files" :key="f.path">
            <h3>{{ f.path }} · {{ size(f.size) }}</h3>
            <code>{{ f.sha256 }}</code>
          </div>
        </div>
      </template>
      <div v-else class="dl-field">
        {{ t("approved")
        }}<AppSelect
          v-model="selected"
          :aria-label="t('approved')"
          :options="
            (data?.options || []).map((o) => ({ value: o.id, label: title(o) }))
          "
          min-width="0"
        />
      </div>
      <template #actions>
        <AppButton
          :disabled="busy"
          @click="plan ? (plan = undefined) : close()"
          >{{ plan ? t("back") : t("close") }}</AppButton
        >
        <PermissionGate :query="query(item ? 'receipt' : 'create')"
          ><AppButton
            variant="primary"
            :loading="busy"
            :disabled="item ? !receipt : !selected"
            @click="submit"
            >{{ plan || item ? t("confirm") : t("preview") }}</AppButton
          ></PermissionGate
        >
      </template>
    </DeliveryDialog>
  </section>
</template>
