import { modelId, reasonCodes, record, repairStages, unsigned, type Analytics, type Journal } from "./journal.js";

const cohorts = ["working", "diagnostic", "unclassified"] as const;
type StopReason = Analytics["stopReason"];
type ObservedTotal = { runs: number; total: number | null };
type Cohort = {
  runs: number;
  firstAttempt: number;
  recovered: number;
  successUnclassified: number;
  stopped: number;
  unknown: number;
  running: number;
  stopReasons: { code: StopReason; count: number }[];
  observedRuns: number;
  questions: number;
  answers: ObservedTotal;
  waitMs: ObservedTotal;
  reworks: Record<typeof repairStages[number], number>;
  startRetries: number;
  formatErrors: { model: string; count: number | null }[];
  repairUsage: { runs: number; calls: number | null; measured: number | null; tokens: number | null };
};
export type Reliability = Record<typeof cohorts[number], Cohort>;

const emptyCohort = (): Cohort => ({
  runs: 0, firstAttempt: 0, recovered: 0, successUnclassified: 0, stopped: 0, unknown: 0, running: 0,
  stopReasons: [], observedRuns: 0, questions: 0, answers: { runs: 0, total: null }, waitMs: { runs: 0, total: null },
  reworks: { plan: 0, code: 0, tests: 0 }, startRetries: 0, formatErrors: [],
  repairUsage: { runs: 0, calls: null, measured: null, tokens: null },
});
export const emptyReliability = (): Reliability => ({ working: emptyCohort(), diagnostic: emptyCohort(), unclassified: emptyCohort() });

function sum(prior: number | null, next: number): number | null {
  return prior !== null && unsigned(prior + next) ? prior + next : null;
}
function observe(metric: ObservedTotal, next: number | null) {
  if (next === null) return;
  metric.total = sum(metric.runs ? metric.total : 0, next);
  metric.runs++;
}

export function addReliability(summary: Reliability, diagnostic: 0 | 1 | null,
  outcome: "ready" | "stopped" | "running" | "unknown", journal: Journal | undefined) {
  const group = summary[diagnostic === 1 ? "diagnostic" : diagnostic === 0 ? "working" : "unclassified"];
  const data = journal?.recovery;
  group.runs++;
  if (outcome === "ready") {
    if (data?.restored === true) group.recovered++;
    else if (data?.restored === false) group.firstAttempt++;
    else group.successUnclassified++;
  } else {
    group[outcome]++;
    if (outcome === "stopped") {
      const code = journal?.analytics?.stopReason ?? null;
      const existing = group.stopReasons.find(item => item.code === code);
      if (existing) existing.count++;
      else group.stopReasons.push({ code, count: 1 });
    }
  }
  if (!data) return;
  group.observedRuns++;
  group.questions += data.questions;
  group.startRetries += data.startRetries;
  observe(group.answers, journal?.analytics?.answers ?? null);
  observe(group.waitMs, journal?.analytics?.waitMs ?? null);
  for (const stage of repairStages) group.reworks[stage] += data.reworks[stage];
  for (const { model, count } of data.formatErrors) {
    const existing = group.formatErrors.find(item => item.model === model);
    if (existing) existing.count = count === null ? null : sum(existing.count, count);
    else group.formatErrors.push({ model, count });
  }
  if (data.repairUsage) {
    const metric = group.repairUsage;
    for (const key of ["calls", "measured", "tokens"] as const) metric[key] = sum(metric.runs ? metric[key] : 0, data.repairUsage[key]);
    metric.runs++;
  }
}

function exact(value: Record<string, unknown>, keys: readonly string[]): boolean {
  return Object.keys(value).length === keys.length && keys.every(key => Object.hasOwn(value, key));
}
function observed(value: unknown, maxRuns: number): value is ObservedTotal {
  return record(value) && exact(value, ["runs", "total"]) && unsigned(value.runs) && value.runs <= maxRuns &&
    (value.total === null || (value.runs > 0 && unsigned(value.total)));
}
const nullableCount = (value: unknown) => value === null || unsigned(value);
function cohort(value: unknown): value is Cohort {
  const counts = ["firstAttempt", "recovered", "successUnclassified", "stopped", "unknown", "running"] as const;
  if (!record(value) || !exact(value, ["runs", ...counts, "stopReasons", "observedRuns", "questions", "answers", "waitMs", "reworks",
    "startRetries", "formatErrors", "repairUsage"]) || !unsigned(value.runs) || value.runs > 20 ||
    !counts.every(key => unsigned(value[key])) || counts.reduce((total, key) => total + (value[key] as number), 0) !== value.runs ||
    !unsigned(value.observedRuns) || value.observedRuns > value.runs || !unsigned(value.questions) || !unsigned(value.startRetries) ||
    !observed(value.answers, value.observedRuns) || !observed(value.waitMs, value.observedRuns) ||
    !record(value.reworks) || !exact(value.reworks, repairStages) || !Object.values(value.reworks).every(unsigned) ||
    !Array.isArray(value.stopReasons) || value.stopReasons.length > reasonCodes.length + 1 ||
    !Array.isArray(value.formatErrors) || value.formatErrors.length > 20 * 4096) return false;
  const usage = value.repairUsage;
  return record(usage) && exact(usage, ["runs", "calls", "measured", "tokens"]) && unsigned(usage.runs) && usage.runs <= value.observedRuns &&
    (usage.runs ? [usage.calls, usage.measured, usage.tokens].every(nullableCount) : [usage.calls, usage.measured, usage.tokens].every(item => item === null)) &&
    value.stopReasons.every(item => record(item) && exact(item, ["code", "count"]) && unsigned(item.count) && item.count > 0 &&
      (item.code === null || reasonCodes.some(code => code === item.code))) &&
    value.stopReasons.reduce((total, item) => total + item.count, 0) === value.stopped &&
    value.formatErrors.every(item => record(item) && exact(item, ["model", "count"]) && modelId(item.model) &&
      (item.count === null || (unsigned(item.count) && item.count > 0)));
}
export function isReliability(value: unknown, sampled: number): value is Reliability {
  if (!record(value) || !exact(value, cohorts)) return false;
  const { working, diagnostic, unclassified } = value;
  return cohort(working) && cohort(diagnostic) && cohort(unclassified) && working.runs + diagnostic.runs + unclassified.runs === sampled;
}
