import { describe, expect, it } from "vitest";
import type { RetryContext, RetryNode } from "../../api/runRetry";
import type { RunStep } from "../../api/runs";
import { criticalSteps, lifecycleTiming, stageWallTime } from "./runTiming";

const clock = (seconds: number) => new Date(Date.UTC(2026, 11, 21, 9, 0, seconds)).toISOString();

function observed(id: string, start: number, finish: number): RunStep {
  return {
    id, name: id, startedAt: clock(start), finishedAt: clock(finish),
    status: "success", durationMs: (finish - start) * 1000,
  };
}

function context(): RetryContext {
  const graphNodes = ["long", "prepare", "short", "reused", "barrier", "deploy"];
  const nodes = graphNodes.map<RetryNode>((key) => ({
    key, name: key, type: key === "barrier" ? "control" : "script",
    controlKey: key === "barrier" ? "barrier" : undefined,
    stageId: "stage", executionStageId: "stage",
  }));
  return {
    logicalRunId: "run", attemptRunId: "run", headAttemptId: "run",
    revision: 1, manifestFingerprint: "fixture", outcomeUnknown: false,
    graph: {
      nodes, version: 1,
      edges: [
        { from: "prepare", to: "short", kind: "control" },
        { from: "long", to: "barrier", kind: "control" },
        { from: "short", to: "barrier", kind: "control" },
        { from: "reused", to: "barrier", kind: "control" },
        { from: "barrier", to: "deploy", kind: "control" },
        { from: "deploy", to: "prepare", kind: "input" },
      ],
    },
    nodes: nodes.map((node, ordinal) => ({
      node, ordinal, sourceOrdinal: 0, attemptStepId: node.key,
      executionStarted: node.key !== "reused",
      decision: { action: node.key === "reused" ? "reuse" : "executed", status: "success" },
    })),
  };
}

function fixture() {
  return {
    id: "run", finishedAt: clock(15),
    steps: [
      observed("long", 0, 10),
      observed("prepare", 0, 8),
      observed("short", 8, 12),
      observed("reused", 13, 15),
      observed("deploy", 12, 15),
    ],
  };
}

describe("run timing", () => {
  it("shows same-second lifecycle stamps as under one second and preserves missing finishes", () => {
    const coarse = "2026-12-21T09:00:00Z";
    expect(lifecycleTiming(coarse, coarse, "success")).toBe("lessThanSecond");
    expect(lifecycleTiming(coarse, "2026-12-21T17:00:00+08:00")).toBe("lessThanSecond");
    expect(lifecycleTiming(clock(0), clock(0))).toBe(0);
    expect(lifecycleTiming(coarse, clock(1), "success")).toBe(1000);
    expect(lifecycleTiming(coarse, null, "running")).toBe("inProgress");
    expect(lifecycleTiming(coarse, null, "waiting_action")).toBe("inProgress");
    expect(lifecycleTiming(coarse, null, "failed")).toBeNull();
    expect(lifecycleTiming(coarse, null)).toBeNull();
    expect(lifecycleTiming(coarse, "invalid", "success")).toBeNull();
  });

  it("measures parallel sibling wall time and keeps incomplete stages unmeasured", () => {
    const a = observed("a", 1, 13);
    const b = observed("b", 3, 11);
    expect(stageWallTime([a, b])).toBe(12000);
    expect(stageWallTime([a, { ...b, status: "running", finishedAt: null }])).toBeNull();
    expect(stageWallTime([{ ...a, startedAt: null, finishedAt: null }])).toBeNull();
    expect(stageWallTime([a, { ...b, status: "skipped", finishedAt: null }])).toBe(12000);
  });

  it("traces the observed controlling predecessor through frozen control edges", () => {
    expect(criticalSteps(fixture(), context())).toEqual(new Set(["deploy", "short", "prepare"]));
  });

  it("keeps both measured branches when their finish times tie", () => {
    const run = fixture();
    run.steps[0] = observed("long", 0, 12);
    expect(criticalSteps(run, context())).toEqual(new Set(["deploy", "long", "short", "prepare"]));
  });

  it("does not carry an execution chain through an inherited checkpoint", () => {
    const attempt = context();
    attempt.graph.edges = [
      { from: "prepare", to: "short", kind: "control" },
      { from: "short", to: "reused", kind: "control" },
      { from: "reused", to: "barrier", kind: "control" },
      { from: "barrier", to: "deploy", kind: "control" },
    ];
    expect(criticalSteps(fixture(), attempt)).toEqual(new Set(["deploy"]));
  });

  it("leaves legacy, mismatched, unfinished, and incomplete attempts unattributed", () => {
    const run = fixture();
    expect(criticalSteps(run, null)).toEqual(new Set());
    expect(criticalSteps(run, { ...context(), attemptRunId: "other" })).toEqual(new Set());
    expect(criticalSteps(run, { ...context(), outcomeUnknown: true })).toEqual(new Set());
    expect(criticalSteps({ ...run, finishedAt: null }, context())).toEqual(new Set());
    const incomplete = context();
    incomplete.nodes[2]!.attemptStepId = "some-other-attempt";
    expect(criticalSteps(run, incomplete)).toEqual(new Set());
    const cycle = context();
    cycle.graph.edges.push({ from: "deploy", to: "prepare", kind: "control" });
    expect(criticalSteps(run, cycle)).toEqual(new Set());
  });
});
