import { ref, onBeforeUnmount, onMounted } from "vue";
import { http, HttpError } from "../../api/http";
import { useIdentityRequestScope } from "../../composables/useAuthorizedRequestScope";
import { useDeliveryText } from "./text";

export function useDelivery<T>(
  area: "agents" | "env" | "offline",
  projectId: string,
  action = "list",
  reset?: () => void,
) {
  const { t } = useDeliveryText();
  const data = ref<T>();
  const busy = ref(false);
  const error = ref("");
  const scope = useIdentityRequestScope(
    () => {
      data.value = undefined;
      reset?.();
    },
    undefined,
    () => {
      error.value = t("denied");
    },
  );
  const request = <R>(verb: string, payload: unknown = {}) =>
    scope.run(() =>
      http.post<R>(
        "/api/delivery/" + area + "/" + verb,
        { projectId, payload },
        scope.requestOptions,
      ),
    );
  async function perform(task: () => Promise<void>) {
    if (busy.value || !scope.active()) return;
    busy.value = true;
    error.value = "";
    try {
      await task();
    } catch (e) {
      if (!scope.active()) return;
      const code = e instanceof HttpError ? e.apiError?.code : "";
      error.value =
        e instanceof HttpError && e.status === 409
          ? t("changed")
          : code === "sandbox_quota"
            ? t("quota")
            : code === "sandbox_unapproved_commit" ||
                code === "sandbox_ref_missing"
              ? t("badRef")
              : code === "delivery_unavailable" ||
                  code === "sandbox_unavailable"
                ? t("unavailable")
                : t("failed");
    } finally {
      busy.value = false;
    }
  }
  async function read() {
    data.value = await request<T>(action);
  }
  const reload = () => perform(read);
  let timer: number | undefined;
  function poll(when: () => boolean) {
    onMounted(() => {
      timer = window.setInterval(() => {
        if (!document.hidden && when() && !error.value) void reload();
      }, 8000);
    });
  }
  onBeforeUnmount(() => window.clearInterval(timer));
  onMounted(reload);
  return { scope, request, busy, error, perform, data, read, reload, poll };
}
export function labels(s: string) {
  return Array.from(new Set(s.split(/[,，\s]+/).filter(Boolean)));
}
export const platforms = ["linux/amd64", "linux/arm64"].map((value) => ({
  label: value,
  value,
}));
export function date(value: string | number) {
  return value ? new Date(value).toLocaleString() : "—";
}
export function size(value: number) {
  return value < 1024
    ? value + " B"
    : value < 1048576
      ? (value / 1024).toFixed(1) + " KiB"
      : (value / 1048576).toFixed(1) + " MiB";
}

export function requestId() {
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  bytes[6] = ((bytes[6] ?? 0) & 15) | 64;
  bytes[8] = ((bytes[8] ?? 0) & 63) | 128;
  return Array.from(
    bytes,
    (b, i) =>
      ([4, 6, 8, 10].includes(i) ? "-" : "") + b.toString(16).padStart(2, "0"),
  ).join("");
}
