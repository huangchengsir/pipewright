<script setup lang="ts">
import { computed, ref } from "vue";
import { useI18n } from "vue-i18n";
import type { RetryContext } from "../../api/runRetry";
import type { RunDetail } from "../../api/runs";
import { localizeName } from "../../lib/pipelineLabels";
import { criticalSteps, lifecycleTiming, parseClock, type TimingReading } from "./runTiming";

const props = defineProps<{
  run: RunDetail;
  context?: RetryContext | null;
}>();
const { t, n } = useI18n();
const expanded = ref(false);
function onToggle(event: Event) {
  expanded.value = (event.currentTarget as HTMLDetailsElement).open;
}

const created = computed(() => parseClock(props.run.createdAt));
const ended = computed(() => parseClock(props.run.finishedAt));
const total = computed(() => lifecycleTiming(props.run.createdAt, props.run.finishedAt, props.run.status));
const queue = computed(() => lifecycleTiming(props.run.createdAt, props.run.startedAt));
const critical = computed(() => expanded.value ? criticalSteps(props.run, props.context) : new Set<string>());
const criticalNodes = computed(() => props.run.steps
  .filter((step) => critical.value.has(step.id))
  .sort((a, b) => (parseClock(a.startedAt) ?? 0) - (parseClock(b.startedAt) ?? 0)));

interface Row {
  label: string;
  step?: string;
  id?: string;
  start: number;
  end: number;
}

const rows = computed<Row[]>(() => {
  if (!expanded.value) return [];
  const all = props.run.steps;
  const reused = new Set(
    props.context?.attemptRunId === props.run.id
      ? props.context.nodes.filter((item) => item.decision.action === "reuse").map((item) => item.attemptStepId)
      : [],
  );
  const names = new Map(all.map((step) => [step.id, localizeName(step.name)]));
  const measured = (props.run.timingSpans ?? [])
    .filter((span) =>
      Number.isSafeInteger(span.startedMs) && Number.isSafeInteger(span.finishedMs) &&
      span.finishedMs >= span.startedMs && span.startedMs >= (created.value ?? 1) &&
      (ended.value === null || span.finishedMs < ended.value + 1000) &&
      (!span.stepId || names.has(span.stepId) && !reused.has(span.stepId)))
    .map((span) => ({
      label: t("runTiming.phase." + span.kind),
      step: span.stepId ? names.get(span.stepId) : undefined,
      id: span.stepId,
      start: span.startedMs,
      end: span.finishedMs,
    }));
  // Existing step timestamps remain useful even for old runs and uninstrumented
  // execution paths. Keep their names, without guessing a phase from the text.
  const withPhases = new Set(measured.map((row) => row.id).filter(Boolean));
  for (const step of all) {
    if (step.status === "skipped" || reused.has(step.id) || withPhases.has(step.id)) continue;
    const start = parseClock(step.startedAt);
    const end = parseClock(step.finishedAt);
    if (start === null || end === null || end < start) continue;
    measured.push({ label: localizeName(step.name), step: undefined, id: step.id, start, end });
  }
  if (typeof queue.value === "number" && queue.value > 0 && created.value !== null) {
    measured.push({ label: t("runTiming.queue"), step: undefined, id: undefined, start: created.value, end: created.value + queue.value });
  }
  return measured.sort((a, b) => a.start - b.start || a.end - b.end);
});

const axisStart = computed(() => rows.value.reduce(
  (min, row) => Math.min(min, row.start), created.value ?? Infinity,
));
const axisEnd = computed(() => rows.value.reduce(
  (max, row) => Math.max(max, row.end), ended.value ?? -Infinity,
));
function trackStyle(row: Row) {
  const range = Math.max(1, axisEnd.value - axisStart.value);
  return { insetInlineStart: ((row.start - axisStart.value) * 100 / range) + "%",
    width: (Math.max(0.3, (row.end - row.start) * 100 / range)) + "%" };
}
function duration(ms: TimingReading): string {
  if (ms === null) return t("runTiming.unrecorded");
  if (typeof ms !== "number") return t("runTiming." + ms);
  return t("runTiming.seconds", { seconds: n(ms / 1000, { maximumFractionDigits: 2 }) });
}
</script>

<template>
  <details class="run-timing" @toggle="onToggle">
    <summary>{{ t("runTiming.title") }}</summary>
    <div v-if="expanded" class="timing-body">
      <dl class="time-metrics">
        <div>
          <dt>{{ t("runTiming.total") }}</dt>
          <dd>{{ duration(total) }}</dd>
        </div>
        <div>
          <dt>{{ t("runTiming.queue") }}</dt>
          <dd>{{ duration(queue) }}</dd>
        </div>
      </dl>
      <p v-if="criticalNodes.length" class="time-note">
        <strong>{{ t("runTiming.critical") }}</strong>
        {{ criticalNodes.map((step) => localizeName(step.name)).join(" · ") }}
      </p>
      <p v-else class="time-note">{{ t("runTiming.criticalUnavailable") }}</p>
      <p v-if="total !== 'inProgress' && !run.timingSpans?.length" class="time-note">{{ t("runTiming.noPhases") }}</p>
      <ul v-if="rows.length" class="time-list" tabindex="0" :aria-label="t('runTiming.timeline')">
        <li v-for="(row, i) in rows" :key="i" class="time-row">
          <span class="time-label" :title="row.step">{{ row.label }}<small v-if="row.step">{{ row.step }}</small></span>
          <span class="time-track" aria-hidden="true">
            <span class="time-bar" :class="{ 'time-bar-key': row.id && critical.has(row.id) }" :style="trackStyle(row)" />
          </span>
          <span class="time-value">{{ duration(row.end - row.start) }}</span>
        </li>
      </ul>
    </div>
  </details>
</template>

<style scoped>
.run-timing {
  border: 1px solid var(--color-line);
  border-radius: 8px;
  background: var(--color-card);
  margin-block: 0 16px;
}
.run-timing > summary {
  min-height: 44px;
  padding: 10px 14px;
  color: var(--color-text);
  font-weight: 600;
  cursor: pointer;
}
.timing-body { padding: 0 14px 14px; }
.time-metrics {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 24px;
  padding-block: 8px;
  margin: 0;
  border-block-start: 1px solid var(--color-line);
}
.time-metrics dt, .time-note, .time-label small { color: var(--color-text-soft); }
.time-metrics dd { margin: 0; font-variant-numeric: tabular-nums; font-weight: 650; }
.time-note { margin: 6px 0; font-size: .82rem; overflow-wrap: anywhere; }
.time-list {
  list-style: none;
  padding: 0;
  margin: 6px 0 0;
  max-height: 22rem;
  overflow: auto;
}
.time-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  align-items: center;
  gap: 4px 12px;
  padding: 8px 0;
  border-block-start: 1px solid var(--color-line);
}
.time-label { min-width: 0; overflow-wrap: anywhere; }
.time-label small { display: block; }
.time-value { grid-column: 2; grid-row: 1; white-space: nowrap; font-variant-numeric: tabular-nums; }
.time-track {
  grid-column: 1 / -1;
  position: relative;
  height: 6px;
  background: var(--color-inset);
  border-radius: 4px;
  overflow: hidden;
}
.time-bar {
  position: absolute;
  block-size: 100%;
  border-radius: 4px;
  background: color-mix(in srgb, var(--color-primary) 58%, var(--color-card));
}
.time-bar-key { background: var(--color-primary); }
@media (min-width: 700px) {
  .time-row { grid-template-columns: minmax(136px, 1fr) minmax(0, 3fr) auto; }
  .time-track { grid-column: 2; grid-row: 1; }
  .time-value { grid-column: 3; }
}
</style>
