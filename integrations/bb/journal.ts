import { type Stats, constants } from "node:fs";
import { lstat, open, opendir } from "node:fs/promises";
import { join } from "node:path";
import type { RunReport } from "./RunAnalytics.js";

export const stages = ["explore", "plan", "plan_review", "code", "tests", "checks", "replay", "mini_review", "review", "extra_review", "publish", "apply", "amend_analysis"] as const;
export const outcomes = ["ok", "approve", "reject", "red", "question", "unknown", "stopped", "cancelled"] as const;
export const reasonCodes = [
  "subscription_routes_unavailable", "claude_process", "claude_subscription_required", "claude_event_protocol",
  "claude_image_attestation", "claude_usage_credits_enabled",
  "pi_process", "pi_event_protocol", "pi_assistant_response", "pi_role_schema", "cancelled", "check_failure", "check_exit",
  "check_red", "mini_reject", "plan_review_reject", "review_reject", "plan_retry_limit", "repair_limit", "repair_unchanged", "repair_unresolved",
  "repair_private_context", "repair_reviewer_missing", "discovery_scope", "docs_plan", "docs_incomplete", "docs_draft",
  "question_wait_disabled", "question_expired", "question_repeated", "amendment_scope", "amendment_unknown", "amendment_format", "amendment_package",
  "bundle_limit", "images_unsupported", "empty_patch", "source_changed", "apply_conflict", "apply_partial",
] as const;
export const protocolKinds = ["json", "sequence", "retry", "identity", "thinking", "termination", "length"] as const;
export const amendmentStates = ["queued", "analyzed", "incompatible", "forwarded", "applied", "not_applied", "unknown"] as const;
type Stage = typeof stages[number];
type Outcome = typeof outcomes[number];
type AmendmentState = typeof amendmentStates[number];
type DocsLabel = { waves: number; pending?: true } & (
  { phase: "write"; wave: number; writer: number; writers: number } |
  { phase: "navigation"; writer: 1; writers: 1 }
);
type AttemptLabel = { stage: Stage; revision: number; attempt: number; check: number | null; tier?: "S" | "M" | "L"; docs?: DocsLabel };
export type Attempt = AttemptLabel & {
  state: Outcome | "running"; superseded: boolean; durationMs: number | null; liveStartMs: number | null;
};
type FailedCheck = { revision: number; check: number; candidateAttempt: number | null; repair: "code" | "tests" | null };
type ProtocolOrigin = { stage: Stage } | { source: "red_advisor" };
type ProtocolIssue = ProtocolOrigin & { kind: typeof protocolKinds[number] | null; line: number | null };
type Timing = {
  elapsedMs: number | null;
  startupMs: number | null;
  uncoveredMs: number | null;
  longest: (AttemptLabel & { durationMs: number }) | null;
  byStage?: Partial<Record<Stage, { durationMs: number | null; partial: boolean }>>;
};
type Measurement = { bytes: number | null; measured: number };
export type Analytics = {
  roleAttempts: number;
  roleFinished: number;
  input: Measurement;
  output: Measurement;
  reworked: boolean;
  technicalFailure: boolean;
  amended: boolean;
  waitMs: number | null;
  answers: number | null;
  returns: { code: number; count: number }[];
  outcomes: { state: Outcome; count: number }[];
  reasons: { code: typeof reasonCodes[number]; count: number }[];
  stopReason: typeof reasonCodes[number] | null;
};
export const repairStages = ["plan", "code", "tests"] as const;
export type Recovery = {
  restored: boolean | null;
  questions: number;
  startRetries: number;
  reworks: Record<typeof repairStages[number], number>;
  formatErrors: { model: string; count: number | null }[];
  repairUsage: PiTotals | null;
};
export type Projection = {
  revision: number;
  active: number;
  steps: Attempt[];
  timing: Timing | null;
  lastRed: FailedCheck | null;
  protocol: ProtocolIssue | null;
  amendment: AmendmentState | null;
  reportOnly: boolean;
  analytics: Analytics | null;
};
export type Screenshot = { path: string; size: number; mime: "image/png" | "image/jpeg" };
export type ResultCounters = { changedFiles: number; passedChecks: number; inputs: number; structureOnly?: true; projectApplied?: true };
export type ResultEvidence = ResultCounters & { screenshots: Screenshot[] };
export type ResultOverview = {
  candidateAttempt: number; added: number | null; removed: number | null;
  piCalls: number | null; callsPartial: boolean; screenshots: number; reportNotes: number;
};
export type RunReportData = { candidateAttempt: number; revision: number; summary: string; analytics: RunReport };
export type ResultDetail = "summary" | "report" | "patch";
export const patchLimit = 16 * 1024 * 1024;
export type AmendmentRecord = { id: string; report: boolean };
export type JournalProgress = 0 | 1 | 2;
export type Journal = Projection & {
  result: "running" | "ready" | "stopped" | "unknown";
  issue: "limit" | "journal" | null;
  progress: JournalProgress;
  noWork: "absent_out" | "early_exit" | null;
  clock?: { runBaseUnixMs: number; lastMonoMs: number };
  pendingQuestion?: { id: string; revision: number; attemptId: string };
  evidence?: ResultEvidence;
  overview?: ResultOverview;
  runReport?: RunReportData;
  verifiedPatch?: Buffer;
  amendmentRecords?: AmendmentRecord[];
  recovery?: Recovery;
};

const agents = new Set<Stage>(["explore", "plan", "plan_review", "code", "tests", "mini_review", "review", "extra_review", "amend_analysis"]);
export const structuralId = /^[A-Za-z0-9_-]{1,64}$/u;
export const revisionNumber = (value: unknown): value is number => unsigned(value) && value >= 1 && value <= 4096;
const screenshotPath = /^revision-([1-9][0-9]{0,3})\/candidate-([1-9][0-9]{0,3})\/artifacts-([1-9][0-9]{0,3})\/[A-Za-z0-9][A-Za-z0-9_.-]{0,95}\.(?:png|jpe?g)$/u;
const decoder = new TextDecoder("utf-8", { fatal: true });
const pathDecoder = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });
const limitError = new Error("limit");
const malformed = new Error("journal");

export function record(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

export function isMissing(error: unknown): boolean {
  return record(error) && error.code === "ENOENT";
}

function verifyPrivateDirectory(stat: Stats): void {
  if (!stat.isDirectory() || stat.uid !== process.getuid?.() || (stat.mode & 0o077) !== 0) throw malformed;
}

export async function assertPrivateDirectory(path: string): Promise<void> {
  verifyPrivateDirectory(await lstat(path));
}

export async function readBounded(path: string, limit: number, ownerOnly = true, stable = false): Promise<Buffer> {
  const fd = await open(path, constants.O_RDONLY | constants.O_NONBLOCK | constants.O_NOFOLLOW);
  try {
    const stat = await fd.stat();
    if (!stat.isFile() || (ownerOnly && (stat.uid !== process.getuid?.() || (stat.mode & 0o077) !== 0))) throw malformed;
    if (stat.size > limit) throw limitError;
    const bytes = Buffer.allocUnsafe(stat.size);
    let read = 0;
    while (read < bytes.length) {
      const { bytesRead } = await fd.read(bytes, read, bytes.length - read, read);
      if (bytesRead === 0) throw malformed;
      read += bytesRead;
    }
    if (stable) {
      const end = await fd.stat();
      if (end.size !== stat.size || end.mtimeMs !== stat.mtimeMs || end.ctimeMs !== stat.ctimeMs) throw malformed;
    }
    return bytes;
  } finally {
    await fd.close();
  }
}

export const emptyProjection: Projection = {
  revision: 1, active: 0, steps: [], timing: null, lastRed: null, protocol: null, amendment: null, reportOnly: false, analytics: null,
};
export function unsigned(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}

type Entry = Record<string, unknown> & { stage: string; event: string; revision: number; attempt_id: string };
function parseEntry(line: string): Entry {
  const row: unknown = JSON.parse(line);
  if (!record(row) || typeof row.stage !== "string" || typeof row.event !== "string" ||
    !revisionNumber(row.revision) || typeof row.attempt_id !== "string") throw malformed;
  return row as Entry;
}

export function docsLabel(value: unknown): value is DocsLabel {
  if (!record(value) || !unsigned(value.waves) || value.waves < 1 || value.waves > 3) return false;
  const fields = Object.keys(value).length - Number(value.pending === true);
  if (value.phase === "navigation") return fields === 4 && value.writer === 1 && value.writers === 1;
  return value.phase === "write" && fields === 5 &&
    unsigned(value.wave) && value.wave >= 1 && value.wave <= value.waves &&
    unsigned(value.writer) && unsigned(value.writers) && value.writer >= 1 && value.writer <= value.writers;
}

function docsFrom(row: Entry): DocsLabel | undefined {
  if (row.stage !== "code" || row.docs_phase === undefined) return;
  const label = { phase: row.docs_phase, waves: row.docs_waves, writer: row.docs_writer, writers: row.docs_writers,
    ...(row.docs_wave !== undefined ? { wave: row.docs_wave } : {}) };
  return docsLabel(label) ? label : undefined;
}

function protocolIssue(row: Entry, origin: ProtocolOrigin): ProtocolIssue {
  return {
    ...origin, kind: protocolKinds.find(kind => kind === row.protocol_kind) ?? null,
    line: unsigned(row.protocol_line) && row.protocol_line >= 1 ? row.protocol_line : null,
  };
}

type JournalAttempt = { started: Entry; finished?: Entry; stage: Stage };
type LabeledAttempt = JournalAttempt & { label: AttemptLabel };
type MarkKey = { revision: number; stage: string; attempt_id: string; event: string };
const markKey = ({ revision, stage, attempt_id, event }: MarkKey) => JSON.stringify([revision, stage, attempt_id, event]);

function measureAnalytics(all: readonly LabeledAttempt[], terminal: Entry | undefined, amended: boolean, revision: number): Analytics {
  const roles = all.filter(item => agents.has(item.stage));
  const totals = (field: "input_bytes" | "output_bytes"): Measurement => {
    let bytes = 0;
    let measured = 0;
    for (const { finished } of roles) {
      const value = finished?.[field];
      if (!unsigned(value)) continue;
      bytes += value;
      measured++;
    }
    return { bytes: measured && Number.isSafeInteger(bytes) ? bytes : null, measured };
  };
  const returns = new Map<number, number>();
  const counts = new Map<Outcome, number>();
  const reasons = new Map<typeof reasonCodes[number], number>();
  let retriedPlan = false;
  let rejectedPlan = false;
  for (const { stage, started, finished } of all) {
    if (started.revision === revision) {
      if (stage === "plan" && rejectedPlan && started.continuation_of === undefined) retriedPlan = true;
      if (stage === "plan_review") rejectedPlan = finished?.status === "reject";
    }
    if (!finished) continue;
    const state = finished.status as Outcome;
    counts.set(state, (counts.get(state) ?? 0) + 1);
    const reason = reasonCodes.find(code => code === finished.reason_code);
    if (reason) reasons.set(reason, (reasons.get(reason) ?? 0) + 1);
    const code = finished.exit_code;
    if (typeof code === "number" && Number.isSafeInteger(code) && code >= -255 && code <= 255) {
      returns.set(code, (returns.get(code) ?? 0) + 1);
    }
  }
  return {
    roleAttempts: roles.length, roleFinished: roles.filter(item => item.finished).length,
    input: totals("input_bytes"), output: totals("output_bytes"), amended,
    reworked: revision > 1 || retriedPlan || all.some(item => item.started.repair === true),
    technicalFailure: terminal?.status === "unknown" || counts.has("unknown"),
    waitMs: unsigned(terminal?.wait_ms) ? terminal.wait_ms : null,
    answers: unsigned(terminal?.answers) ? terminal.answers : null,
    returns: [...returns].sort(([a], [b]) => a - b).map(([code, count]) => ({ code, count })),
    outcomes: outcomes.flatMap(state => counts.has(state) ? [{ state, count: counts.get(state)! }] : []),
    reasons: [...reasons].map(([code, count]) => ({ code, count })),
    stopReason: reasonCodes.find(code => code === terminal?.reason_code) ?? null,
  };
}

async function readTimingMarks(out: string, rows: readonly Entry[]): Promise<Map<string, number>> {
  const bytes = await readBounded(join(out, "timing.jsonl"), 1024 * 1024);
  const end = bytes.lastIndexOf(10);
  const lines = end === -1 ? [] : decoder.decode(bytes.subarray(0, end)).split("\n");
  if (lines.length > 4096) throw limitError;
  const journalOrder = new Map(rows.map((row, index) => [markKey(row), index]));
  const seen = new Set<string>();
  const marks = new Map<string, number>();
  let lastMs = -1;
  let lastIndex = -1;
  for (const line of lines) {
    const mark: unknown = JSON.parse(line);
    if (!record(mark) || Object.keys(mark).length !== 5 || line.match(/"(?:[^"\\]|\\.)*"\s*:/gu)?.length !== 5 ||
      !revisionNumber(mark.revision) || typeof mark.stage !== "string" ||
      !/^[a-z_]+(?::[1-9][0-9]*)?$/u.test(mark.stage) || mark.stage.length > 64 ||
      typeof mark.attempt_id !== "string" || !/^[A-Za-z0-9_:-]{1,96}$/u.test(mark.attempt_id) ||
      (mark.event !== "started" && mark.event !== "finished") || typeof mark.mono_ms !== "number" ||
      !Number.isSafeInteger(mark.mono_ms) || mark.mono_ms < 0 || mark.mono_ms < lastMs) throw malformed;
    lastMs = mark.mono_ms;
    const key = markKey({ revision: mark.revision, stage: mark.stage, attempt_id: mark.attempt_id, event: mark.event });
    if (seen.has(key)) throw malformed;
    seen.add(key);
    const index = journalOrder.get(key);
    if (index === undefined) continue;
    if (index <= lastIndex) throw malformed;
    lastIndex = index;
    marks.set(key, mark.mono_ms);
  }
  return marks;
}

const timeGroups = {
  explore: "Разведка", plan: "План и его ревью", plan_review: "План и его ревью", code: "Код и тесты", tests: "Код и тесты",
  checks: "Проверка и воспроизведение", replay: "Проверка и воспроизведение", mini_review: "Ревью результата", review: "Ревью результата", extra_review: "Ревью результата",
  amend_analysis: "Анализ дополнений", publish: "Публикация", apply: "Применение изменений",
} satisfies Record<Stage, string>;
const reportNumbers = new Intl.NumberFormat("ru-RU");
const reportSeconds = new Intl.NumberFormat("ru-RU", { maximumFractionDigits: 2 });
function formatDuration(ms: number): string {
  if (ms < 1000) return `${ms} мс`;
  if (ms < 60_000) return `${reportSeconds.format(ms / 1000)} с`;
  return `${Math.floor(ms / 60_000)} мин ${Math.floor(ms % 60_000 / 1000)} с`;
}

type ReportInterval = { stage: Stage; start: number; end: number };
function measureIntervals(intervals: readonly ReportInterval[], elapsedMs: number | null, startupMs: number | null) {
  const edges = intervals.flatMap(({ stage, start, end }) => end > start
    ? [{ ms: start, stage, delta: 1 }, { ms: end, stage, delta: -1 }] : []).sort((a, b) => a.ms - b.ms);
  const active = new Map<Stage, number>();
  const totals = new Map<string, number>();
  let previous = 0;
  let coveredMs = 0;
  let writersOverlap = 0;
  for (const { ms, stage, delta } of edges) {
    const span = ms - previous;
    if (span > 0 && active.size > 0) {
      const bothWriters = active.has("code") && active.has("tests");
      const firstStage = active.keys().next().value!;
      const label = active.size === 1 || (bothWriters && active.size === 2) ? timeGroups[firstStage] : "Параллельно";
      totals.set(label, (totals.get(label) ?? 0) + span);
      if (bothWriters) writersOverlap += span;
      coveredMs += span;
    }
    previous = ms;
    const count = (active.get(stage) ?? 0) + delta;
    if (count) active.set(stage, count);
    else active.delete(stage);
  }
  const outsideStagesMs = elapsedMs !== null && startupMs !== null ? elapsedMs - startupMs - coveredMs : null;
  return { totals, writersOverlap, outsideStagesMs };
}

function reportTiming(report: RunReport, { totals, writersOverlap, outsideStagesMs }: ReturnType<typeof measureIntervals>,
  elapsedMs: number | null, startupMs: number | null, waitMs: number | null, complete: boolean, hasQuestions: boolean, docs = false): RunReport {
  const assignedWaitMs = hasQuestions && outsideStagesMs !== null && waitMs !== null && waitMs <= outsideStagesMs ? waitMs : null;
  const timingPartial = !complete || outsideStagesMs === null || outsideStagesMs < 0 ||
    (hasQuestions ? assignedWaitMs === null : waitMs !== null && waitMs > 0);
  const order = [...new Set(Object.values(timeGroups)), "Параллельно"];
  const segments = order.flatMap(label => totals.has(label)
    ? [{ label: docs && label === timeGroups.code ? "Документация" : label, ms: totals.get(label)! }] : []);
  if (assignedWaitMs !== null && assignedWaitMs > 0) segments.push({ label: "Ожидание ответа", ms: assignedWaitMs });
  if (!timingPartial && startupMs !== null) {
    const otherMs = startupMs + outsideStagesMs - (assignedWaitMs ?? 0);
    if (otherMs > 0) segments.push({ label: "Остальное", ms: otherMs });
  }
  const longest = segments.reduce<RunReport["segments"][number] | null>((best, segment) => !best || segment.ms > best.ms ? segment : best, null);
  const notes = [...report.notes];
  if (writersOverlap > 0) notes.push(`Работы над кодом и тестами шли параллельно ${formatDuration(writersOverlap)}`);
  if (assignedWaitMs === null && waitMs !== null && waitMs > 0) {
    notes.push(`По журналу ожидание ответа заняло ${formatDuration(waitMs)}. В разбивку это время не входит`);
  }
  return { ...report, segments, timingPartial, duration: elapsedMs === null ? report.duration : formatDuration(elapsedMs),
    insight: longest && !timingPartial ? `Больше всего времени · ${longest.label.toLowerCase()} (${formatDuration(longest.ms)})` : null, notes };
}

function overlappingAuthorQuestions(rows: readonly Entry[], all: readonly LabeledAttempt[]): Set<LabeledAttempt> {
  const order = new Map(rows.map((row, index) => [row, index]));
  const end = (item: LabeledAttempt) => item.finished ? order.get(item.finished)! : rows.length;
  const latestEnd = new Map<number, LabeledAttempt>();
  const overlapping = new Set<LabeledAttempt>();
  for (const item of all) {
    if ((item.stage !== "code" && item.stage !== "tests") ||
      item.started.continuation_of !== undefined || item.started.repair === true) continue;
    const other = latestEnd.get(item.started.revision);
    if (other && order.get(item.started)! < end(other)) {
      if (other.finished?.status === "question") overlapping.add(other);
      if (item.finished?.status === "question") overlapping.add(item);
    }
    if (!other || end(item) > end(other)) latestEnd.set(item.started.revision, item);
  }
  return overlapping;
}

async function withTiming(
  core: Journal, out: string, rows: readonly Entry[], all: readonly LabeledAttempt[], visible: readonly LabeledAttempt[],
): Promise<Journal> {
  const { runReport } = core;
  const waitMs = core.analytics?.waitMs ?? null;
  const hasQuestions = all.some(item => item.finished?.status === "question");
  try {
    const marks = await readTimingMarks(out, rows);
    const measured = (entry: Entry | undefined) => entry ? marks.get(markKey(entry)) ?? null : null;
    const runStart = rows[0];
    const startupMs = measured(runStart);
    const runEnd = rows.at(-1);
    const finished = runEnd?.stage === "run" && runEnd.event === "finished";
    const elapsedMs = startupMs !== null && finished ? measured(runEnd) : null;
    const runBaseUnixMs = runStart?.run_base_unix_ms;
    let clock: Journal["clock"];
    if (!finished && startupMs !== null && unsigned(runBaseUnixMs) && runBaseUnixMs > 0) {
      let lastMonoMs = startupMs;
      for (const ms of marks.values()) lastMonoMs = ms;
      clock = { runBaseUnixMs, lastMonoMs };
    }
    const intervals: ReportInterval[] = [];
    const durations = new Map<LabeledAttempt, number>();
    const overlappingQuestions = hasQuestions ? overlappingAuthorQuestions(rows, all) : new Set<LabeledAttempt>();
    const byStage: NonNullable<Timing["byStage"]> = {};
    const liveAuthor = clock && all.find(item => item.stage === "code" && item.started.revision === core.revision &&
      !item.finished && measured(item.started) !== null);
    const liveStart = measured(liveAuthor?.started);
    let codeEnd = 0;
    let longest: Timing["longest"] = null;
    for (const item of all) {
      const stageTime = item.label.revision === core.revision
        ? (byStage[item.stage] ??= { durationMs: null, partial: false }) : undefined;
      const start = measured(item.started);
      let end = measured(item.finished);
      if ((item.stage === "code" || item.stage === "tests") && item.finished?.status === "question") {
        const roleEnd = item.finished.role_end_ms;
        if (roleEnd !== undefined) {
          end = unsigned(roleEnd) && start !== null && end !== null && start <= roleEnd && roleEnd <= end ? roleEnd : null;
        } else if (overlappingQuestions.has(item)) end = null;
      }
      if (start === null || end === null) {
        if (stageTime && (item.finished || finished)) stageTime.partial = true;
        continue;
      }
      const durationMs = end - start;
      if (stageTime) {
        // Карточка сама считает время с начала работы первого активного автора
        let span = durationMs;
        if (item.stage === "code") {
          span = Math.max(0, Math.min(end, liveStart ?? end) - Math.max(start, codeEnd));
          codeEnd = Math.max(codeEnd, end);
        }
        const total = (stageTime.durationMs ?? 0) + span;
        if (!unsigned(total)) throw malformed;
        stageTime.durationMs = total;
      }
      intervals.push({ stage: item.stage, start, end });
      durations.set(item, durationMs);
      if (!longest || durationMs > longest.durationMs) longest = { ...item.label, durationMs };
    }
    const complete = intervals.length === all.length;
    let uncoveredMs = null;
    if (runReport || (complete && elapsedMs !== null)) {
      const summary = measureIntervals(intervals, elapsedMs, startupMs);
      if (complete) uncoveredMs = summary.outsideStagesMs;
      if (runReport) runReport.analytics = reportTiming(runReport.analytics, summary, elapsedMs, startupMs,
        waitMs, complete, hasQuestions, all.some(item => item.label.docs));
    }
    if (startupMs === null && longest === null) return core;
    return {
      ...core,
      clock,
      timing: { startupMs, elapsedMs, uncoveredMs, longest, byStage },
      steps: core.steps.map((step, index) => ({
        ...step, durationMs: durations.get(visible[index]) ?? null,
        liveStartMs: clock && step.state === "running" && !step.superseded ? measured(visible[index].started) : null,
      })),
    };
  } catch {
    if (runReport) runReport.analytics = reportTiming(runReport.analytics, measureIntervals([], null, null),
      null, null, waitMs, false, hasQuestions);
    return core;
  }
}

type AmendmentEntry = { accepted: Entry; analyzed?: Entry; forwarded?: Entry; superseded?: number };

function amendmentsMatch(value: unknown, amendments: readonly AmendmentEntry[]): boolean {
  return Array.isArray(value) && value.length === amendments.length &&
    value.every((id, index) => id === amendments[index].accepted.amendment_id);
}

function verifiedEvidence(pub: Entry, checks: readonly Entry[], inputs: number, patch: Buffer): ResultEvidence {
  const screenshots: Screenshot[] = [];
  if (pub.screenshots !== undefined) {
    if (!Array.isArray(pub.screenshots) || pub.screenshots.length > 4) throw malformed;
    const paths = new Set<string>();
    let total = 0;
    for (const shot of pub.screenshots) {
      if (!record(shot) || Object.keys(shot).length !== 3 || typeof shot.path !== "string" ||
        !unsigned(shot.size) || shot.size < 1 || shot.size > 1024 * 1024) throw malformed;
      const match = screenshotPath.exec(shot.path);
      const mime = /\.png$/iu.test(shot.path) ? "image/png" : "image/jpeg";
      const artifact = `revision-${pub.revision}/candidate-${pub.candidate_attempt}`;
      if (!match || shot.mime !== mime || Number(match[1]) !== pub.revision || Number(match[2]) !== pub.candidate_attempt ||
        !checks.some(check => check.stage === `check:${match[3]}` && check.artifact_dir === artifact) ||
        paths.has(shot.path.toLowerCase())) throw malformed;
      paths.add(shot.path.toLowerCase());
      total += shot.size;
      screenshots.push({ mime, path: shot.path, size: shot.size });
    }
    if (total > 3 * 1024 * 1024) throw malformed;

  }
  const changedFiles = patch.toString("utf8").match(/(?:^|\n)diff --git /gu)?.length ?? 0;
  if (!changedFiles) throw malformed;
  return { changedFiles, passedChecks: checks.length, inputs, screenshots,
    ...(checks.every(check => check.check_kind === "structure" || check.check_kind === "docs") ? { structureOnly: true } : {}) };
}

export function reportPath(value: unknown): value is string {
  return typeof value === "string" && Boolean(value.trim()) && !/[\\\x00-\x1f\x7f]|^[A-Za-z]:/u.test(value) &&
    value.split("/").every(part => !["", ".", "..", ".git"].includes(part.normalize("NFKC").toLowerCase()));
}

function unquotePatchPath(value: string): string {
  if (!value.startsWith('"') || !value.endsWith('"')) return value;
  const path = value.slice(1, -1);
  const bytes: Buffer[] = [];
  const escaped = { '"': 34, "\\": 92, a: 7, b: 8, t: 9, n: 10, v: 11, f: 12, r: 13 };
  let end = 0;
  for (const match of path.matchAll(/\\([0-3][0-7]{2}|["\\abtnvfr])/gu)) {
    bytes.push(Buffer.from(path.slice(end, match.index)), Buffer.from([
      match[1].length === 3 ? Number.parseInt(match[1], 8) : escaped[match[1] as keyof typeof escaped],
    ]));
    end = match.index + match[0].length;
  }
  bytes.push(Buffer.from(path.slice(end)));
  try { return pathDecoder.decode(Buffer.concat(bytes)); } catch { return ""; }
}

function patchPath(header: string): string | null {
  const quoted = header.startsWith('"');
  const wrap = quoted ? '"' : "";
  const pathEnd = wrap + " ";
  for (const left of ["baseline/", "tree/"]) {
    if (!header.startsWith(wrap + left)) continue;
    for (const right of ["tree/", "baseline/"]) {
      const length = (header.length - left.length - right.length - 1 - 4 * wrap.length) / 2;
      if (!Number.isInteger(length) || length < 1) continue;
      const start = wrap.length + left.length;
      const path = header.slice(start, start + length);
      if (header.slice(start + length) === pathEnd + wrap + right + path + wrap) {
        const decoded = unquotePatchPath(wrap + path + wrap);
        if (reportPath(decoded)) return decoded;
      }
    }
  }
  return null;
}

function patchFiles(patch: Buffer): RunReport["files"] {
  const files: RunReport["files"] = [];
  const seen = new Set<string>();
  let path: string | null = null;
  let unknownLines = false;
  let added = 0, removed = 0, oldLines = 0, newLines = 0;
  const save = () => {
    if (!path || seen.has(path)) return;
    seen.add(path);
    const measured = !unknownLines && oldLines === 0 && newLines === 0;
    files.push({ path, added: measured ? added : null, removed: measured ? removed : null });
  };
  let data: string;
  try { data = decoder.decode(patch); } catch { return files; }
  for (let offset = 0; offset < data.length;) {
    const end = data.indexOf("\n", offset);
    const line = data.slice(offset, end === -1 ? data.length : end);
    offset = end === -1 ? data.length : end + 1;
    if (line.startsWith("diff --git ")) {
      save();
      path = patchPath(line.slice(11));
      unknownLines = false;
      added = removed = oldLines = newLines = 0;
    } else if (oldLines || newLines) {
      if (line.startsWith("+")) { added++; newLines--; }
      else if (line.startsWith("-")) { removed++; oldLines--; }
      else if (line.startsWith(" ")) { oldLines--; newLines--; }
      else if (line === "\\ No newline at end of file") continue;
      else unknownLines = true;
      if (oldLines < 0 || newLines < 0 || unknownLines) {
        unknownLines = true;
        oldLines = newLines = 0;
      }
    } else if (line.startsWith("@@")) {
      const hunk = /^@@ -[0-9]+(?:,([0-9]+))? \+[0-9]+(?:,([0-9]+))? @@(?: |$)/u.exec(line);
      if (!hunk) unknownLines = true;
      else {
        oldLines = Number(hunk[1] ?? 1);
        newLines = Number(hunk[2] ?? 1);
        if (!unsigned(oldLines) || !unsigned(newLines)) { unknownLines = true; oldLines = newLines = 0; }
      }
    } else if (line === "GIT binary patch" || line.startsWith("Binary files ")) {
      unknownLines = true;
    } else if (line.startsWith("rename to ")) {
      const renamed = unquotePatchPath(line.slice(10));
      path = reportPath(renamed) ? renamed : null;
    }
  }
  save();
  return files;
}

export type PiTotals = { calls: number; measured: number; tokens: number };
type PiUsage = PiTotals & { advisors: number; corrections: number; partial: boolean; models: (PiTotals & { model: string })[] };
export function modelId(value: unknown): value is string {
  return typeof value === "string" && /^[A-Za-z0-9][A-Za-z0-9_.:/@+\-]{0,255}$/u.test(value) &&
    !value.split("/").some(part => ["", ".", ".."].includes(part)) && !/^[A-Za-z]:\//u.test(value);
}
function formatError(value: unknown): value is { model: string; count: number } {
  return record(value) && Object.keys(value).length === 2 && modelId(value.model) && unsigned(value.count) && value.count > 0;
}
export function piTotals(value: Record<string, unknown>): value is Record<string, unknown> & PiTotals {
  return unsigned(value.calls) && unsigned(value.measured) && value.measured <= value.calls && unsigned(value.tokens) &&
    (value.measured === 0 ? value.tokens === 0 : value.tokens >= value.measured);
}
function readPiUsage(value: unknown): PiUsage | null {
  if (!record(value) || !piTotals(value) || !unsigned(value.advisors) || value.advisors > value.calls ||
    !unsigned(value.corrections) || value.corrections > value.calls || typeof value.partial !== "boolean" || !Array.isArray(value.models)) return null;
  const models: PiUsage["models"] = [];
  const seen = new Set<string>();
  let modelCalls = 0, modelMeasured = 0, modelTokens = 0;
  for (const item of value.models) {
    if (!record(item) || !piTotals(item) || item.calls === 0 || !modelId(item.model) || seen.has(item.model)) return null;
    seen.add(item.model);
    modelCalls += item.calls;
    modelMeasured += item.measured;
    modelTokens += item.tokens;
    models.push({ model: item.model, calls: item.calls, measured: item.measured, tokens: item.tokens });
  }
  if (modelCalls > value.calls || modelMeasured !== value.measured || modelTokens !== value.tokens ||
    (!value.partial && (modelCalls !== value.calls || value.measured !== value.calls))) return null;
  return { calls: value.calls, measured: value.measured, tokens: value.tokens,
    advisors: value.advisors, corrections: value.corrections, partial: value.partial, models };
}

// Ask может завершиться после последней записи в журнале, т.к. работает отдельно
// пока у зарезервированного запроса нет корректного замера, число вызовов неизвестно
async function reportUsage(out: string, terminal: Entry) {
  const main = readPiUsage(terminal.pi_usage);
  const total: PiUsage = main ? { ...main } :
    { calls: 0, tokens: 0, measured: 0, advisors: 0, corrections: 0, partial: true, models: [] };
  const models = new Map(total.models.map(item => [item.model, item]));
  let scanned = 0, requests = 0, partial = false;
  try {
    for await (const file of await opendir(out)) {
      if (++scanned > 4096) { partial = true; break; }
      const id = /^\.ask-([A-Za-z0-9_-]{1,64})\.json$/u.exec(file.name)?.[1];
      if (!id || ["context", "plan", "decisions"].includes(id)) continue;
      if (++requests > 256) { partial = true; break; }
      try {
        const bytes = await readBounded(join(out, file.name), 8192, true, true);
        const row: unknown = JSON.parse(decoder.decode(bytes));
        const ask = record(row) && row.id === id ? readPiUsage(row.pi_usage) : null;
        if (!ask || !unsigned(total.tokens + ask.tokens) || !unsigned(total.calls + ask.calls)) {
          partial = true;
          continue;
        }
        partial ||= ask.partial;
        total.calls += ask.calls;
        total.measured += ask.measured;
        total.tokens += ask.tokens;
        total.corrections += ask.corrections;
        total.advisors += ask.advisors;
        for (const item of ask.models) {
          const prior = models.get(item.model);
          models.set(item.model, prior ? { model: item.model, calls: prior.calls + item.calls,
            measured: prior.measured + item.measured, tokens: prior.tokens + item.tokens } : item);
        }
      } catch { partial = true; }
    }
  } catch { partial = true; }
  total.partial ||= partial;
  total.models = [...models.values()];
  return { usage: main || total.calls ? total : null, main, askCalls: total.calls - (main?.calls ?? 0),
    hasAsk: requests > 0, askPartial: partial };
}

type ReportUsage = Awaited<ReturnType<typeof reportUsage>>;

function measureRecovery(all: readonly LabeledAttempt[], terminal: Entry | undefined, revision: number): Recovery {
  const usage = readPiUsage(terminal?.pi_usage);
  const raw = record(terminal?.pi_usage) ? terminal.pi_usage.repair_usage : undefined;
  const repairUsage = usage && record(raw) && Object.keys(raw).length === 3 && piTotals(raw) &&
    raw.calls <= usage.calls && raw.measured <= usage.measured && raw.tokens <= usage.tokens
    ? { calls: raw.calls, measured: raw.measured, tokens: raw.tokens } : null;
  const reworks = { plan: 0, code: 0, tests: 0 };
  const rejectedPlans = new Set<number>();
  const errors = new Map<string, number | null>();
  let questions = 0;
  let startRetries = 0;
  let correctedFormat = false;
  for (const { stage, started, finished } of all) {
    if (!agents.has(stage)) continue;
    if (finished?.status === "question") questions++;
    if (finished?.start_retry === true) startRetries++;
    if (finished?.correction === "pi_role_schema" || finished?.correction === "pi_assistant_response") correctedFormat = true;
    if (formatError(finished?.format_error)) {
      const { model, count } = finished.format_error;
      const previous = errors.get(model);
      const total = (previous ?? 0) + count;
      errors.set(model, previous !== null && unsigned(total) ? total : null);
    }
    if (stage === "plan_review" && finished?.status === "reject") rejectedPlans.add(started.revision);
    if (started.continuation_of !== undefined) continue;
    if (stage === "plan") {
      if (rejectedPlans.delete(started.revision) || started.plan_rework === true) reworks.plan++;
    } else if ((stage === "code" || stage === "tests") && started.repair === true) reworks[stage]++;
  }
  const restored = revision > 1 || startRetries > 0 || correctedFormat || errors.size > 0 ||
    Object.values(reworks).some(count => count > 0) || (usage?.corrections ?? 0) > 0 || (repairUsage?.calls ?? 0) > 0;
  return { restored: restored ? true : repairUsage ? false : null, questions, startRetries, reworks,
    formatErrors: [...errors].map(([model, count]) => ({ model, count })), repairUsage };
}

function resultOverview(candidateAttempt: number, evidence: ResultEvidence, patch: Buffer, usage: PiUsage | null, reportNotes: number): ResultOverview {
  const files = patchFiles(patch);
  const linesKnown = files.length === evidence.changedFiles && files.every(file => file.added !== null && file.removed !== null);
  return {
    candidateAttempt, reportNotes, screenshots: evidence.screenshots.length,
    added: linesKnown ? files.reduce((sum, file) => sum + (file.added ?? 0), 0) : null,
    removed: linesKnown ? files.reduce((sum, file) => sum + (file.removed ?? 0), 0) : null,
    piCalls: usage && (usage.calls || !usage.partial) ? usage.calls : null, callsPartial: usage?.partial ?? true,
  };
}

function makeRunReport(revision: number, candidateAttempt: number, all: readonly LabeledAttempt[], counts: ReportUsage,
  evidence: ResultEvidence, patch: Buffer, tier: AttemptLabel["tier"]): RunReportData {
  const { usage, main, askCalls, hasAsk, askPartial } = counts;
  let searches = 0, reads = 0, selections = 0;
  const notes: string[] = [];
  const files = patchFiles(patch);
  if (files.length !== evidence.changedFiles) notes.push("Список путей неполный. Все изменения есть в подтверждённом патче");
  const format = (count: number) => reportNumbers.format(count);
  const attempts = new Set<string>();
  const repairs = new Set<string>();
  const rejectedPlans = new Set<number>();
  const rejectedPatches = new Set<string>();
  const causes = new Map<string, number>();
  const cause = (label: string, count = 1) => causes.set(label, (causes.get(label) ?? 0) + count);
  if (revision > 1) cause("уточнение задачи", revision - 1);
  let planReworks = 0;
  let roleAttempts = 0;
  for (const { stage, started, finished } of all) {
    if (agents.has(stage)) roleAttempts++;
    if (stage === "explore" && finished?.status === "ok") {
      if (finished.discovery_action === "search") searches++;
      if (finished.discovery_action === "read") reads++;
      if (finished.discovery_action === "ok") selections++;
    }
    if (started.continuation_of === undefined && stage === "plan" && rejectedPlans.delete(started.revision)) planReworks++;
    if (stage === "plan_review" && finished?.status === "reject") {
      rejectedPlans.add(started.revision);
      if (finished.reason_code === "plan_review_reject") cause("план вернули на доработку");
    }
    const candidate = started.candidate_attempt;
    if (!unsigned(candidate) || candidate < 1) continue;
    const key = `${started.revision}/${candidate}`;
    if (stage === "checks") attempts.add(key);
    if ((stage === "code" || stage === "tests") && started.repair === true && started.continuation_of === undefined) repairs.add(key);
    if (stage === "checks" && finished?.status === "red" && finished.reason_code === "check_red") cause("проверка не прошла");
    if ((stage === "review" || stage === "extra_review") && finished?.status === "reject" &&
      finished.reason_code === "review_reject") rejectedPatches.add(key);
    if (stage === "mini_review" && finished?.status === "reject" && finished.reason_code === "mini_reject") cause("патч вернули после предварительного ревью");
  }
  if (rejectedPatches.size) cause("патч вернули после ревью", rejectedPatches.size);
  if (causes.size) notes.push(`Причины переделок: ${[...causes].map(([label, count]) => `${label} (${format(count)})`).join(", ")}`);
  if (searches || reads || selections) notes.push(`Разведка · поиск ${searches} · чтение ${reads} · выбор файлов ${selections}`);
  if (askPartial) notes.push("Расход на вопросы пользователя учтён частично. Когда получите ответ, откройте отчёт заново");
  notes.push("HTTP-запросы не измеряются");
  if (!usage) notes.push("Число вызовов Pi и расход токенов не измерены");
  else if (!usage.measured) notes.push("Расход токенов Pi не измерен");
  else if (usage.measured < usage.calls) notes.push(`Расход токенов измерен для ${format(usage.measured)} из ${format(usage.calls)} вызовов Pi`);
  if (usage?.models.length) notes.push("Расход по моделям");
  for (const model of usage?.models ?? []) {
    notes.push(`${model.model} · вызовов: ${format(model.calls)} · токены: ${model.measured
      ? `${format(model.tokens)} (${format(model.measured)} из ${format(model.calls)} вызовов)` : "не измерены"}`);
  }
  const reviews = tier === undefined ? ["Предварительное ревью", "Финальное ревью"] : [
    ...(tier === "S" ? [] : ["Ревью плана"]), "Ревью патча", ...(tier === "L" ? ["Дополнительное ревью патча"] : []),
  ];
  const checkCount = evidence.passedChecks;
  const checks = evidence.structureOnly ? "Проверена только структура." : `Подтверждённых проверок: ${format(checkCount)}.`;
  const result = evidence.projectApplied ? "Изменения применены к проекту." :
    all.some(item => item.stage === "apply") ? "Патч не применён из-за конфликта." : "Патч не применён.";
  return {
    candidateAttempt, revision,
    summary: `Принята попытка №${candidateAttempt}${revision > 1 ? ` (ревизия ${revision})` : ""}. Файлов в патче: ${format(evidence.changedFiles)}. ${checks} ${result}`,
    analytics: {
      duration: "Не измерено", files, segments: [], insight: null, timingPartial: true, callsPartial: usage?.partial ?? true, notes,
      metrics: [
        ...(!usage ? [{ label: "Запуски ролей", value: format(roleAttempts) }] : []),
        { label: "Вызовы Pi", value: usage && (usage.calls || !usage.partial) ? format(usage.calls) : "Не измерено" },
        ...(hasAsk ? [
          { label: "Основной конвейер", value: main ? format(main.calls) : "Не измерено" },
          { label: "Вопросы пользователя", value: askPartial && !askCalls ? "Не измерено" : format(askCalls) },
        ] : []),
        { label: "Советники", value: main && usage ? format(usage.advisors) : "Не измерено" },
        { label: "Повторы формата", value: main && usage ? format(usage.corrections) : "Не измерено" },
        { label: "Токены (измерено)", value: usage?.measured ? format(usage.tokens) : "Не измерено" },
        { label: "Переделки", value: format(repairs.size + planReworks + revision - 1) },
        { label: "Версии кандидата", value: format(attempts.size) },
      ],
      acceptance: [
        { label: evidence.structureOnly ? "Только структура" : "Проверки", value: `Пройдено: ${format(checkCount)}`, ok: true },
        { label: "Воспроизведение патча", value: "Пройдено", ok: true },
        ...reviews.map(label => ({ label, value: "Одобрено", ok: true })),
      ],
    },
  };
}

export async function readJournal(parent: string, detail?: ResultDetail, expectedApply?: boolean): Promise<Journal> {
  let progress: JournalProgress = 0;
  const out = join(parent, "out");
  const unreadable = (error: unknown): Journal => ({
    ...emptyProjection, result: "unknown", issue: error === limitError ? "limit" : "journal", progress, noWork: null,
  });
  try {
    await assertPrivateDirectory(parent);
    let outInfo: Stats;
    try { outInfo = await lstat(out); }
    catch (error) {
      if (isMissing(error)) return { ...emptyProjection, result: "running", issue: null, progress, noWork: "absent_out" };
      throw error;
    }
    progress = 1;
    verifyPrivateDirectory(outInfo);
    let bytes: Buffer;
    try { bytes = await readBounded(join(out, "journal.jsonl"), 2 * 1024 * 1024); }
    catch (error) {
      if (isMissing(error)) return { ...emptyProjection, result: "running", issue: null, progress, noWork: null };
      throw error;
    }
    const lastNewline = bytes.lastIndexOf(10);
    const lines = lastNewline === -1 ? [] : decoder.decode(bytes.subarray(0, lastNewline)).split("\n");
    if (lines.length > 4096) throw limitError;
    const attempts = new Map<string, JournalAttempt>();
    const rows: Entry[] = [];
    let started: Entry | undefined;
    let terminal: Entry | undefined;
    let lastRed: FailedCheck | null = null;
    let repairPending = false;
    let protocol: ProtocolIssue | null = null;
    const amendments: AmendmentEntry[] = [];
    const byAmendmentId = new Map<string, AmendmentEntry>();
    let nextAnalysis = 0;
    let revision = 1;
    for (const line of lines) {
      const row = parseEntry(line);
      rows.push(row);
      if (terminal) throw malformed;
      if (row.apply_changes !== undefined && (started || typeof row.apply_changes !== "boolean")) throw malformed;
      if ((row.start_retry !== undefined || row.format_error !== undefined) &&
        (row.event !== "finished" || !agents.has(row.stage as Stage) ||
          (row.start_retry !== undefined && row.start_retry !== true) ||
          (row.format_error !== undefined && !formatError(row.format_error)))) throw malformed;
      if (row.plan_rework !== undefined && (row.stage !== "plan" || row.event !== "started" || row.plan_rework !== true)) throw malformed;
      if (!started) {
        if (row.stage !== "run" || row.event !== "started" || row.attempt_id !== "run" || row.revision !== 1) throw malformed;
        if (expectedApply !== undefined && expectedApply !== (row.apply_changes === true)) throw malformed;
        started = row;
        continue;
      }
      if (row.revision !== revision) throw malformed;
      if (row.stage === "run") {
        if (row.event !== "finished" || row.attempt_id !== "run") throw malformed;
        terminal = row;
        if (row.status === "unknown" && row.reason_code === "pi_event_protocol" && row.protocol_source === "red_advisor") {
          protocol = protocolIssue(row, { source: "red_advisor" });
        }
        continue;
      }
      progress = 2;
      if (row.stage === "amendment") {
        const amendId = row.amendment_id;
        if (typeof amendId !== "string" || !structuralId.test(amendId) || row.attempt_id !== `amendment:${amendId}`) throw malformed;
        const item = byAmendmentId.get(amendId);
        if (!item && row.event === "accepted" && row.status === "queued") {
          const entry = { accepted: row };
          amendments.push(entry);
          byAmendmentId.set(amendId, entry);
          continue;
        }
        if (!item || row.event !== "finished") throw malformed;
        if (row.status === "analyzed" && !item.analyzed && amendments[nextAnalysis] === item && typeof row.compatible === "boolean") {
          if (row.effect !== undefined && (row.compatible ? !["report", "tests", "contract"].includes(String(row.effect)) :
            !["scope", "unknown"].includes(String(row.effect)))) throw malformed;
          item.analyzed = row;
          nextAnalysis++;
        } else if (row.status === "forwarded" && !item.forwarded && item.superseded !== undefined && item.superseded < revision &&
          amendments.find(entry => entry.superseded !== undefined && !entry.forwarded) === item &&
          typeof row.plan_attempt_id === "string" && attempts.get(row.plan_attempt_id)?.started.stage === "plan" &&
          attempts.get(row.plan_attempt_id)?.started.revision === revision) item.forwarded = row;
        else throw malformed;
        continue;
      }
      if (row.stage === "revision") {
        const item = typeof row.amendment_id === "string" ? byAmendmentId.get(row.amendment_id) : undefined;
        if (row.event !== "finished" || row.attempt_id !== `revision:${revision}` || row.status !== "superseded" || !item ||
          item.analyzed?.revision !== revision || item.analyzed.compatible !== true || item.analyzed.effect === "report" ||
          item.superseded !== undefined) throw malformed;
        item.superseded = revision;
        revision++;
        repairPending = false;
        continue;
      }
      const stage = /^check:[1-9][0-9]*$/u.test(row.stage) ? "checks" : stages.find(stage => stage === row.stage && stage !== "checks");
      if (!stage || !new RegExp(`^r${revision}:[1-9][0-9]*$`, "u").test(row.attempt_id)) throw malformed;
      if (stage === "apply") {
        const previous = rows.at(-2);
        if (started.apply_changes !== true || !previous || previous.revision !== revision ||
          !unsigned(row.candidate_attempt) || row.candidate_attempt < 1 || row.candidate_attempt !== previous.candidate_attempt) throw malformed;
        if (row.event === "started") {
          if (previous.stage !== "publish" || previous.event !== "finished" || previous.status !== "ok" ||
            attempts.get(previous.attempt_id)?.started.candidate_attempt !== row.candidate_attempt ||
            row.publish_attempt_id !== previous.attempt_id || row.status !== undefined || row.reason_code !== undefined) throw malformed;
        } else if (previous.stage !== "apply" || previous.event !== "started" || row.publish_attempt_id !== previous.publish_attempt_id ||
          !((row.status === "ok" && row.reason_code === undefined) || (row.status === "stopped" && row.reason_code === "apply_conflict") ||
            (row.status === "unknown" && row.reason_code === "apply_partial"))) throw malformed;
      } else if (row.status === "stopped") throw malformed;
      const attempt = attempts.get(row.attempt_id);
      if (!attempt && row.event === "started") {
        attempts.set(row.attempt_id, { started: row, stage });
        if (stage === "checks" || stage === "mini_review") repairPending = false;
        if ((stage === "code" || stage === "tests") && row.repair === true) {
          if (repairPending && lastRed?.revision === revision && lastRed.candidateAttempt !== null &&
            lastRed.candidateAttempt === row.candidate_attempt) lastRed.repair = stage;
          repairPending = false;
        }
      } else if (attempt && !attempt.finished && row.event === "finished" && attempt.started.stage === row.stage &&
        outcomes.some(status => status === row.status)) {
        attempt.finished = row;
        if (stage === "checks" && row.status === "red") {
          const check = Number(row.stage.slice(6));
          if (unsigned(check)) {
            const candidate = row.candidate_attempt;
            const candidateAttempt = unsigned(candidate) && candidate > 0 && candidate === attempt.started.candidate_attempt ? candidate : null;
            lastRed = { revision, check, candidateAttempt, repair: null };
            repairPending = true;
          }
        }
        if (agents.has(stage) && row.reason_code === "pi_event_protocol") {
          protocol = protocolIssue(row, { stage });
        }
      } else throw malformed;
    }

    const counts = new Map<string, number>();
    const all: LabeledAttempt[] = [...attempts.values()].map(item => {
      const { stage, started } = item;
      const group = `${started.revision}/${started.stage}`;
      const attempt = (counts.get(group) ?? 0) + 1;
      counts.set(group, attempt);
      const check = stage === "checks" ? Number(started.stage.slice(6)) : null;
      const docs = docsFrom(started) ?? (item.finished && docsFrom(item.finished));
      return { ...item, label: { stage, revision: started.revision, attempt, check: Number.isSafeInteger(check) ? check : null,
        ...(stage === "plan" && (started.tier === "S" || started.tier === "M" || started.tier === "L") && { tier: started.tier }),
        ...(docs && { docs }) } };
    });
    const groups = stages.map(stage => all.filter(item => item.stage === stage));
    // Для волн используем свободные места в общей истории этапов
    const spare = groups.reduce((sum, items) => sum + Math.max(0, 8 - items.length), 0);
    const visible = groups.flatMap(items => items.slice(items.some(item => item.label.docs) ? -8 - spare : -8));
    const amendmentRecords = [...byAmendmentId].map(([id, item]) => ({
      id, report: item.analyzed?.effect === "report" && item.analyzed.compatible === true,
    }));
    const last = amendments.at(-1);
    const reportOnly = last?.analyzed?.effect === "report" && last.analyzed.compatible === true;
    const amendment = !last ? null : last.forwarded ? "forwarded" : !last.analyzed ? "queued" :
      last.analyzed.compatible ? "analyzed" : "incompatible";
    const projection: Projection = {
      revision, amendment, reportOnly, timing: null, lastRed, protocol,
      analytics: started ? measureAnalytics(all, terminal, amendments.length > 0, revision) : null,
      active: terminal ? 0 : all.filter(attempt => !attempt.finished && attempt.started.revision === revision && agents.has(attempt.stage)).length,
      steps: visible.map(({ label, finished }) => ({
        ...label, state: (finished?.status ?? (terminal ? "unknown" : "running")) as Attempt["state"],
        durationMs: null, liveStartMs: null,
        superseded: label.revision < revision && label.stage !== "explore" && label.stage !== "amend_analysis",
      })),
    };
    const recovery = started ? measureRecovery(all, terminal, revision) : undefined;
    if (!terminal) {
      const resumed = new Set(rows.filter(row => row.event === "started").map(row => row.continuation_of));
      const waiting = [...rows].reverse().find(row => row.revision === revision && row.event === "finished" &&
        row.status === "question" && !resumed.has(row.attempt_id));
      const questionId = waiting?.question_id;
      const pendingQuestion = waiting && typeof questionId === "string" && structuralId.test(questionId)
        ? { id: questionId, revision, attemptId: waiting.attempt_id } : undefined;
      if (pendingQuestion) {
        const step = projection.steps[visible.findIndex(item => item.finished === waiting)];
        if (step?.docs) step.docs = { ...step.docs, pending: true };
      }
      return withTiming({ ...projection, result: "running", issue: null, progress, noWork: null, pendingQuestion, amendmentRecords, recovery }, out, rows, all, visible);
    }
    if (lastNewline !== bytes.length - 1) throw malformed;
    const accepted = last?.accepted;
    if (!amendmentsMatch(terminal.amendment_ids, amendments)) throw malformed;
    if (last && accepted) {
      if (terminal.amendment_id !== accepted.amendment_id) throw malformed;
      if (terminal.amendment_status === "applied" && terminal.status === "ok" &&
        (last.forwarded ? terminal.forwarded === true : reportOnly && terminal.forwarded === false) &&
        amendments.every(item => item.analyzed?.compatible === true && (item.forwarded || item.analyzed.effect === "report"))) projection.amendment = "applied";
      else if (terminal.amendment_status === "not_applied" && terminal.status === "stopped" && amendment !== "incompatible") projection.amendment = "not_applied";
      else if (terminal.amendment_status === "unknown" && terminal.status === "unknown") projection.amendment = "unknown";
      else if (!(terminal.amendment_status === "not_applied" && terminal.status === "stopped")) throw malformed;
    } else if (terminal.amendment_id !== undefined || terminal.amendment_status !== undefined) throw malformed;
    const application = all.find(attempt => attempt.stage === "apply");
    const conflict = terminal.reason_code === "apply_conflict";
    const partial = terminal.reason_code === "apply_partial";
    if (conflict || partial || (terminal.status === "ok" && started?.apply_changes === true)) {
      const end = application?.finished;
      if (!end || end !== rows.at(-2) || end.status !== terminal.status || end.reason_code !== terminal.reason_code ||
        end.publish_attempt_id !== terminal.publish_attempt_id) throw malformed;
    } else if (application && terminal.status !== "unknown") throw malformed;
    if ((terminal.status === "stopped" && !conflict) || terminal.status === "unknown") {
      let noWork: Journal["noWork"] = null;
      if (terminal.status === "unknown" && lines.length === 2) {
        try { await lstat(join(out, "result.patch")); }
        catch (error) {
          if (!isMissing(error)) throw error;
          noWork = "early_exit";
        }
      }
      return withTiming({ ...projection, result: terminal.status, issue: null, progress, noWork, amendmentRecords, recovery }, out, rows, all, visible);
    }
    const pubs = all.filter(attempt => attempt.stage === "publish");
    const pub = pubs[0]?.finished;
    const review = all.slice().reverse().find(attempt => attempt.stage === "review" && attempt.started.revision === revision)?.finished;
    if ((terminal.status !== "ok" && !conflict) || all.some(attempt => !attempt.finished) || pubs.length !== 1 || !pub || pub.status !== "ok" ||
      pub.path !== "result.patch" || pub.revision !== revision || pub.attempt_id !== terminal.publish_attempt_id ||
      pub.amendment_id !== accepted?.amendment_id ||
      !amendmentsMatch(pub.amendment_ids, amendments) || !review || review.status !== "approve" ||
      !unsigned(pub.candidate_attempt) || pub.candidate_attempt < 1 || review.candidate_attempt !== pub.candidate_attempt) throw malformed;
    const candidate = all.filter(item => item.finished?.revision === revision && item.finished.candidate_attempt === pub.candidate_attempt);
    const checks = candidate.flatMap(item => item.stage === "checks" && item.finished ? [item.finished] : []);
    if (!checks.length || checks.some(check => check.status !== "ok" || check.exit_code !== 0) ||
      !candidate.some(item => item.stage === "replay" && item.finished?.status === "ok")) throw malformed;
    const tier = pub.tier;
    if (review.tier !== tier || pubs[0].started.tier !== tier) throw malformed;
    if (tier === undefined) {
      if (!candidate.some(item => item.stage === "mini_review" && item.finished?.status === "approve")) throw malformed;
    } else {
      const current = all.filter(item => item.started.revision === revision).reverse();
      const plan = current.find(item => item.stage === "plan")?.finished;
      const planReview = current.find(item => item.stage === "plan_review")?.finished;
      const extra = candidate.slice().reverse().find(item => item.stage === "extra_review")?.finished;
      if ((tier !== "S" && tier !== "M" && tier !== "L") || plan?.tier !== tier || plan.status !== "ok" ||
        (tier !== "S" && (planReview?.tier !== tier || planReview.status !== "approve")) ||
        (tier === "L" ? extra?.tier !== tier || extra.status !== "approve" : extra !== undefined) ||
        candidate.some(item => (item.stage === "review" || item.stage === "extra_review") &&
          (item.started.tier !== tier || item.finished?.tier !== tier || item.finished?.status === "reject"))) throw malformed;
    }
    const revisionDir = join(out, `revision-${revision}`);
    const candidateDir = join(revisionDir, `candidate-${pub.candidate_attempt}`);
    if (!(await lstat(revisionDir)).isDirectory() || !(await lstat(candidateDir)).isDirectory()) throw malformed;
    const patch = await readBounded(join(out, "result.patch"), patchLimit, false, true);
    const reviewedPatch = await readBounded(join(candidateDir, "candidate.patch"), patchLimit, false, true);
    if (!patch.equals(reviewedPatch)) throw malformed;
    const evidence = verifiedEvidence(pub, checks, amendments.length, patch);
    if (application?.finished?.status === "ok") evidence.projectApplied = true;
    const verified: Journal = { ...projection, result: conflict ? "stopped" : "ready", issue: null, progress, noWork: null, evidence, amendmentRecords, recovery };
    // в карточке только счётчики основного запуска. Приватные файлы запросов Ask читаем при открытии полного отчёта
    if (detail === "summary") verified.overview = resultOverview(pub.candidate_attempt, evidence, patch, readPiUsage(terminal.pi_usage),
      amendmentRecords.filter(record => record.report).length);
    if (detail === "report") verified.runReport = makeRunReport(revision, pub.candidate_attempt, all, await reportUsage(out, terminal), evidence, patch, tier);
    if (detail === "patch") verified.verifiedPatch = patch;
    return withTiming(verified, out, rows, all, visible);
  } catch (error) {
    return unreadable(error);
  }
}
