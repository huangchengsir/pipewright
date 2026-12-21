import type { RetryContext } from "../../api/runRetry";
import type { RunDetail, RunStatus, RunStep } from "../../api/runs";

export function parseClock(value: string | null): number | null {
  if (!value) return null;
  const time = Date.parse(value);
  return Number.isFinite(time) ? time : null;
}

export function elapsed(start: number | null, end: number | null): number | null {
  return start === null || end === null || end < start ? null : end - start;
}

export type TimingReading = number | "lessThanSecond" | "inProgress" | null;

export function lifecycleTiming(start: string | null, finish: string | null, status?: RunStatus): TimingReading {
  if (!finish && status && ["queued", "running", "waiting_approval", "waiting_action"].includes(status)) {
    return "inProgress";
  }
  const duration = elapsed(parseClock(start), parseClock(finish));
  // These persisted timestamps currently have one-second precision. Two equal
  // whole-second timestamps cannot distinguish zero from a brief duration.
  const wholeSecond = /:\d{2}(?:Z|[+-]\d{2}:\d{2})$/;
  return duration === 0 && start && finish && wholeSecond.test(start) && wholeSecond.test(finish)
    ? "lessThanSecond"
    : duration;
}

// Parallel siblings share a wall clock. The sum of their durations is not the
// stage's elapsed time. Return no final duration while a step is still active.
export function stageWallTime(steps: readonly RunStep[]): number | null {
  let first = Infinity;
  let last = -Infinity;
  for (const step of steps) {
    if (["running", "waiting_action", "waiting_approval"].includes(step.status)) return null;
    if (step.status === "skipped" || !step.startedAt) continue;
    const start = parseClock(step.startedAt);
    const end = parseClock(step.finishedAt);
    if (start === null || end === null || end < start) return null;
    first = Math.min(first, start);
    last = Math.max(last, end);
  }
  return Number.isFinite(first) ? last - first : null;
}

interface ObservedStep {
  id: string;
  start: number;
  end: number;
}

// Trace the controlling dependencies of the final measured step(s). At a
// join, only predecessors whose measured branch ends last are controlling.
// Trace all observed ties, as coarse timestamps cannot prove a winner.
export function criticalSteps(
  run: Pick<RunDetail, "id" | "steps" | "finishedAt">,
  context: RetryContext | null | undefined,
): ReadonlySet<string> {
  const none = new Set<string>();
  if (
    !run.finishedAt || !context || context.outcomeUnknown ||
    context.attemptRunId !== run.id || !context.graph.nodes.length
  ) return none;

  const graph = new Map(context.graph.nodes.map((node) => [node.key, node]));
  const decisions = new Map(context.nodes.map((item) => [item.node.key, item]));
  if (graph.size !== context.graph.nodes.length || decisions.size !== graph.size) return none;
  const incoming = new Map<string, Set<string>>();
  const outgoing = new Map<string, Set<string>>();
  for (const key of graph.keys()) {
    incoming.set(key, new Set());
    outgoing.set(key, new Set());
  }
  for (const { from, to, kind } of context.graph.edges) {
    if (kind !== "control") continue;
    if (!graph.has(from) || !graph.has(to) || from === to) return none;
    incoming.get(to)!.add(from);
    outgoing.get(from)!.add(to);
  }

  const byStepID = new Map(run.steps.map((step) => [step.id, step]));
  const seenStepIDs = new Set<string>();
  const measured = new Map<string, ObservedStep>();
  const inactive = new Set<string>();
  for (const [key, node] of graph) {
    const item = decisions.get(key);
    if (!item) return none;
    if (["reuse", "skip", "blocked"].includes(item.decision.action)) {
      inactive.add(key);
      continue;
    }
    if (node.controlKey) continue;
    if (!["execute", "executed"].includes(item.decision.action)) return none;
    const step = item.attemptStepId ? byStepID.get(item.attemptStepId) : undefined;
    if (step?.status === "skipped" || item.decision.status === "skipped") {
      inactive.add(key);
      continue;
    }
    if (!step || seenStepIDs.has(step.id)) return none;
    const start = parseClock(step.startedAt);
    const end = parseClock(step.finishedAt);
    if (start === null || end === null || end < start) return none;
    seenStepIDs.add(step.id);
    measured.set(key, { id: step.id, start, end });
  }
  if (!measured.size) return none;

  const remaining = new Map([...incoming].map(([key, sources]) => [key, sources.size]));
  const queue = [...remaining].filter(([, size]) => size === 0).map(([key]) => key);
  const controlling = new Map<string, string[]>();
  const availableAt = new Map<string, number>();
  for (let i = 0; i < queue.length; i++) {
    const key = queue[i];
    // A reused checkpoint is ready in this attempt without running its old
    // chain. It cannot carry an observed dependency from this attempt.
    const sources = inactive.has(key) ? [] : [...incoming.get(key)!];
    const latest = sources.reduce(
      (max, source) => Math.max(max, availableAt.get(source) ?? -Infinity), -Infinity,
    );
    const prev = Number.isFinite(latest)
      ? sources.filter((source) => availableAt.get(source) === latest)
      : [];
    controlling.set(key, prev);
    const step = measured.get(key);
    if (step && step.start < latest) return none;
    availableAt.set(key, step?.end ?? latest);
    for (const next of outgoing.get(key)!) {
      const count = remaining.get(next)! - 1;
      remaining.set(next, count);
      if (count === 0) queue.push(next);
    }
  }
  if (queue.length !== graph.size) return none;

  // Execution can finish before a frozen graph's sinks when nodes are blocked.
  // Anchor in the final observed job(s) and trace their controlling predecessors.
  const finish = [...measured.values()].reduce((last, step) => Math.max(last, step.end), -Infinity);
  const trace = [...measured].filter(([, step]) => step.end === finish).map(([key]) => key);
  const visited = new Set<string>();
  const result = new Set<string>();
  for (let i = 0; i < trace.length; i++) {
    const key = trace[i];
    if (visited.has(key)) continue;
    visited.add(key);
    const step = measured.get(key);
    if (step) result.add(step.id);
    trace.push(...controlling.get(key)!);
  }
  return result;
}
