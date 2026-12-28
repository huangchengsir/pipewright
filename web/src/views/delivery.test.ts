import { beforeEach, expect, it, vi } from "vitest";
import { mount, flushPromises } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { useSessionStore } from "../stores/session";
import { usePermissionStore } from "../stores/permissions";
import {
  listEnvironmentDeployments,
  type EnvironmentTimeline,
  type EnvDeployment,
} from "../api/environments";
import { deliveries, simulatePush } from "../api/triggerDiagnostics";
import { different, attention, versionLabel } from "./environmentMatrix";
import EnvironmentMatrix from "./EnvironmentMatrix.vue";
import { getRunTestReport } from "../api/runs";
import TestReportPanel from "../components/run/TestReportPanel.vue";
vi.mock("../api/runs", () => ({ getRunTestReport: vi.fn() }));
import WebhookDiagnostics from "../components/WebhookDiagnostics.vue";
vi.mock("../api/environments", () => ({ listEnvironmentDeployments: vi.fn() }));
vi.mock("../api/triggerDiagnostics", () => ({
  deliveries: vi.fn(),
  simulatePush: vi.fn(),
}));

function timeline(commit: string, name = "test"): EnvironmentTimeline {
  const active: EnvDeployment = {
    commit,
    runId: "r",
    status: "success",
    branch: "main",
    triggeredBy: "test",
    deployedAt: "2026-01-01T00:00:00Z",
    active: true,
    targets: [],
    artifacts: [],
  };
  return { environment: name, active, deployments: [active] };
}
beforeEach(() => {
  vi.resetAllMocks();
  setActivePinia(createPinia());
  useSessionStore().setUser({ userId: "u", username: "u", multiTenant: false });
});
it("uses full active commits, never a failed deployment or missing evidence", () => {
  const left = timeline("1234567aaa");
  const right = timeline("1234567bbb", "prod");
  left.deployments.unshift({
    ...left.active!,
    status: "partial_failed",
    active: false,
    commit: "bad",
  });
  expect(attention(left)).toBe(true);
  expect(versionLabel(left)).toBe("1234567");
  expect(different(left, right)).toBe(true);
  expect(different(left, timeline(""))).toBe(false);
  right.active!.branch = "refs/tags/v2.1";
  expect(versionLabel(right)).toBe("v2.1");
  left.active = null;
  expect(versionLabel(left)).toBe("");
  expect(different(left, right)).toBe(false);
});
it("keeps identical environment names scoped to rows and clears details on team switch", async () => {
  vi.mocked(listEnvironmentDeployments).mockImplementation(async (id) => [
    timeline(id + "123456"),
  ]);
  const w = mount(EnvironmentMatrix, {
    props: {
      projects: [
        { id: "a", name: "first" },
        { id: "b", name: "second" },
      ],
    },
    global: { stubs: { AppSelect: true, RouterLink: true } },
  });
  await flushPromises();
  const rows = w.findAll("tbody tr");
  expect(rows).toHaveLength(2);
  expect(rows[0].text()).toContain("a123456");
  expect(rows[0].text()).not.toContain("b123456");
  await rows[1].get(".app-link").trigger("click");
  expect(w.emitted("select")).toEqual([["b"]]);
  usePermissionStore().setTeam("another");
  await flushPromises();
  expect(w.text()).not.toContain("a123456");
  w.unmount();
});
it("lazily loads deliveries and clears the simulation when the files change", async () => {
  vi.mocked(deliveries).mockResolvedValue({
    items: [
      {
        event: "push",
        branch: "release/foo",
        commit: "",
        outcome: "unmatched_recorded",
        createdAt: "2026-01-01T00:00:00Z",
      },
    ],
    more: false,
  });
  vi.mocked(simulatePush).mockResolvedValue({
    outcome: "accepted",
    pattern: "release/*",
    pathCheck: "match",
  });
  const w = mount(WebhookDiagnostics, {
    props: { projectId: "p" },
    global: { stubs: { RouterLink: true } },
  });
  expect(deliveries).not.toHaveBeenCalled();
  w.get("details").element.setAttribute("open", "");
  await w.get("details").trigger("toggle");
  await flushPromises();
  expect(w.text()).toContain("release/foo");
  await w.get("input").setValue("release/foo");
  await w.get("textarea").setValue("src/main.go\n\n web/main.ts");
  await w.get("form").trigger("submit");
  await flushPromises();
  expect(simulatePush).toHaveBeenCalledWith(
    "p",
    "release/foo",
    ["src/main.go", "web/main.ts"],
    expect.anything(),
  );
  expect(w.get("form").text()).toContain("release/*");
  await w.get("textarea").setValue("other");
  expect(w.get("form").text()).not.toContain("release/*");
  w.unmount();
});

it("shows the block reason without claiming zero tests when the required report is missing", async () => {
  const reason = "missing test report";
  vi.mocked(getRunTestReport).mockResolvedValue({
    reports: [
      {
        id: "s",
        stageId: "s",
        stageName: "test",
        format: "junit_unavailable",
        total: 0,
        passed: 0,
        failed: 0,
        skipped: 0,
        durationSec: 0,
        coverage: -1,
        gateEnabled: true,
        gatePassed: false,
        gateReason: reason,
        createdAt: "2026-01-01T00:00:00Z",
      },
    ],
    gate: { enabled: true, passed: false, reasons: [reason] },
  });
  const wrapper = mount(TestReportPanel, { props: { runId: "r" } });
  await flushPromises();
  expect(wrapper.get(".gate-reasons").text()).toContain(reason);
  expect(wrapper.find(".tr-summary").exists()).toBe(false);
  wrapper.unmount();
});
