import { mount, flushPromises, type VueWrapper } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, it, expect, vi } from "vitest";
import { useSessionStore } from "../../stores/session";
import { setLocale } from "../../i18n";
import { http, HttpError } from "../../api/http";
import AgentPool from "./AgentPool.vue";
import SandboxPanel from "./SandboxPanel.vue";
import OfflinePanel from "./OfflinePanel.vue";
import PoolSelection from "./PoolSelection.vue";
import { requestId } from "./useDelivery";

let w: VueWrapper;
const post = vi.spyOn(http, "post");
beforeEach(() => {
  setLocale("en");
  const pinia = createPinia();
  setActivePinia(pinia);
  useSessionStore().setUser({ username: "admin", multiTenant: false });
  post.mockReset();
  Object.defineProperty(HTMLDialogElement.prototype, "showModal", {
    configurable: true,
    value() {
      this.setAttribute("open", "");
    },
  });
  Object.defineProperty(HTMLDialogElement.prototype, "close", {
    configurable: true,
    value() {
      this.removeAttribute("open");
    },
  });
});
afterEach(() => {
  w?.unmount();
  vi.clearAllMocks();
});
async function click(text: string) {
  const b = w.findAll("button").find((n) => n.text() === text);
  expect(b?.exists(), w.text()).toBe(true);
  await b!.trigger("click");
  await flushPromises();
}
const scope = { projectId: "a" };
it("keeps the legacy runner until confirmed, clears explicitly and reports a stale policy", async () => {
  const legacy = {
    enabled: true,
    revision: 0,
    pool: "",
    pools: ["build"],
    labels: [],
  };
  post.mockResolvedValueOnce(legacy);
  w = mount(PoolSelection, {
    props: { ...scope, canEdit: true, legacy: "SSH-01" },
  });
  await flushPromises();
  expect(w.text()).toContain("agentless SSH");
  await click("Select build pool");
  expect(post).toHaveBeenCalledTimes(1);
  post.mockResolvedValueOnce({
    ...legacy,
    pool: "build",
    revision: 4,
    platform: "linux/amd64",
  });
  await click("Confirm");
  expect(post.mock.calls[1]?.[1]).toEqual({
    ...scope,
    payload: {
      pool: "build",
      labels: [],
      revision: 0,
      platform: "linux/amd64",
    },
  });
  expect(w.emitted("selected")?.at(-1)).toEqual([true]);
  await click("Local / agentless SSH");
  expect(w.text()).toContain("SSH-01");
  post.mockRejectedValueOnce(new HttpError(409, null, "stale"));
  await click("Confirm");
  expect(w.text()).toContain("Record changed");
  expect(w.emitted("selected")?.at(-1)).toEqual([true]);
});
it("clears the once-only enrollment code on sign-out", async () => {
  const empty = { enabled: true, nodes: [], tasks: [] };
  post
    .mockResolvedValueOnce(empty)
    .mockResolvedValueOnce({ code: "test-only-code", expiresAt: 1900000000 })
    .mockResolvedValueOnce(empty);
  w = mount(AgentPool);
  await flushPromises();
  await click("Add agent");
  const inputs = w.findAll("dialog input");
  await inputs[0]!.setValue("agent-01");
  await inputs[1]!.setValue("linux-ci");
  await w.get("dialog footer button:last-child").trigger("click");
  await flushPromises();
  expect(w.text()).toContain("test-only-code");
  useSessionStore().clearSession();
  await flushPromises();
  expect(w.text()).not.toContain("test-only-code");
});
it("previews refs, confirms the digest and scopes the cleanup to the visible revision", async () => {
  const svc = { name: "api", projectId: "a", ref: "branch:main", port: 8000 };
  const template = {
    id: "t",
    name: "Integration",
    revision: 4,
    maxHours: 12,
    services: [svc],
  };
  const list = { templates: [template], enabled: true, instances: [] };
  const instance = {
    id: "i",
    name: "test",
    revision: 7,
    services: [svc],
    status: "ready",
    resources: [{ kind: "network", name: "qa-net" }],
  };
  post
    .mockResolvedValueOnce(list)
    .mockResolvedValueOnce({ ...template, digest: "digest", cpuMillis: 200 })
    .mockResolvedValueOnce(instance)
    .mockResolvedValueOnce({ ...list, instances: [instance] });
  w = mount(SandboxPanel, { props: scope });
  await flushPromises();
  await click("Create sandbox");
  await w.get('input[placeholder="checkout-qa"]').setValue("test");
  await click("Preflight");
  expect(post).toHaveBeenCalledTimes(2);
  expect(w.text()).toContain("200 mCPU");
  await click("Confirm");
  expect(post.mock.calls[2]?.[1]).toEqual({
    ...scope,
    payload: {
      templateId: "t",
      revision: 4,
      name: "test",
      hours: 12,
      refs: { api: "branch:main" },
      digest: "digest",
      requestId: expect.any(String),
    },
  });
  await click("Reclaim");
  expect(w.text()).toContain("qa-net");
  expect(post).toHaveBeenCalledTimes(4);
  post.mockResolvedValueOnce({}).mockResolvedValueOnce(list);
  await click("Confirm");
  expect(post.mock.calls[4]?.[1]).toEqual({
    ...scope,
    payload: { id: "i", revision: 7 },
  });
});
it("shows approved options, irreversible warning, and distinguishes packed from installed", async () => {
  const target = {
    id: "p",
    version: "v1",
    customer: "store",
    size: 80,
    platform: "compose",
    arch: "amd64",
    revision: "abc",
    irreversible: true,
    files: [{ path: "app", sha256: "sum", size: 10 }],
  };
  const list = { configured: true, options: [target], items: [] };
  const item = { ...target, id: "delivery", state: "ready", revision: 1 };
  post
    .mockResolvedValueOnce(list)
    .mockResolvedValueOnce(target)
    .mockResolvedValueOnce(item)
    .mockResolvedValueOnce({ ...list, items: [item] });
  w = mount(OfflinePanel, { props: scope });
  await flushPromises();
  await click("Create package");
  await click("Preflight");
  expect(w.text()).toContain("Irreversible changes");
  await click("Confirm");
  expect(w.text()).toContain("Packaged");
  expect(w.text()).not.toContain("Installed");
  expect(post.mock.calls[2]?.[1]).toEqual({
    ...scope,
    payload: { optionId: "p", revision: "abc", requestId: expect.any(String) },
  });
  expect(requestId()).toMatch(/^[0-9a-f-]{36}$/);
});
