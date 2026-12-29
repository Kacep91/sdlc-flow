import { execFile } from "node:child_process";
import { createHash, randomInt, randomUUID } from "node:crypto";
import { constants } from "node:fs";
import { access, lstat, mkdir, realpath, stat, unlink, writeFile } from "node:fs/promises";
import { dirname, isAbsolute, join, relative, sep } from "node:path";
import { promisify } from "node:util";
import { defineRpcContract, experimental_BbHttpError, type BbPluginApi, type PluginRpcHandlers, type StandardSchemaV1 } from "@get-bb/plugin-sdk";
import { amendmentStates, assertPrivateDirectory, docsLabel, emptyProjection, isMissing, outcomes, patchLimit, protocolKinds, reasonCodes, readBounded, readJournal, record, reportPath, revisionNumber, stages, structuralId, unsigned, type AmendmentRecord, type Analytics, type Journal, type JournalProgress, type Projection, type ResultCounters, type ResultDetail, type ResultOverview, type RunReportData, type Screenshot } from "./journal.js";

import { chatArgs, chatInput, commands } from "./chat.js";
import { attachmentList, AttachmentError, makeBundle, type AttachmentRef } from "./attachments.js";
import { addReliability, emptyReliability, isReliability, type Reliability } from "./reliability.js";

const alphabet = "23456789abcdefghijkmnpqrstuvwxyz";
const threadId = /^thr_[23456789abcdefghijkmnpqrstuvwxyz]{10}$/u;
const requestId = /^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/u;
const terminalId = () => `term_${Array.from({ length: 10 }, () => alphabet[randomInt(alphabet.length)]).join("")}`;
const receipts = ["pending", "queued", "duplicate", "closed", "slot_full", "id_conflict", "invalid", "unknown", "not_sent"] as const;
const refusalReasons = ["thread", "host", "repo_scan", "repo_match", "binary", "cli_incompatible", "profile", "storage",
  "binding", "request_conflict", "run_busy", "privacy", "not_running", "amend_busy", "amend_file", "preparation", "question_closed", "result_unavailable", "attachment_scope", "attachment_missing", "attachment_limit", "local"] as const;
const cliHelp = promisify(execFile);
const profileLimit = 256 * 1024;
const phases = ["starting", "running", "ready", "stopped", "input_error", "unknown"] as const;
const issues = ["terminal", "journal", "limit", "binding", "repo_scan", "input", "exit"] as const;
const notesPageSize = 8;
const preparationIssues = ["", "paths", "scenario", "limit", "check", "incompatible", "bundle"] as const;
const answerReceipts = ["accepted", "refused", "unknown"] as const;
const sentinelText = "Flow SDK privacy sentinel";
type Receipt = typeof receipts[number];
export type RefusalReason = typeof refusalReasons[number];
type NotSent = { state: "not_sent"; reason: RefusalReason; fileIndex?: number };
class NotSentError extends Error {
  constructor(readonly reason: RefusalReason) { super(reason); }
}
export type View = Projection & {
  amendmentRequestId?: string | null;
  questionsEnabled?: boolean;
  questionUnavailable?: boolean;
  liveElapsedMs: number | null; report: (ResultCounters & { overview?: ResultOverview }) | null;
  blocked?: AutoIssue; runId: string; phase: typeof phases[number]; issue: typeof issues[number] | null; receipt: Receipt | null; receiptRequestId: string | null; polling: boolean; questionId: string | null; exitCode: 0 | 2 | 3 | null };
type Target = { threadId: string; environmentId: string; hostId: string; cwd: string; projectId: string | null };
type Checkout = Target & { repo: string; plainFolder?: true };
type Run = Checkout & { id: string; terminalId: string; cli: string; fingerprint: string; preparationId: string | null; diagnostic: 0 | 1 | null };
type PreparationRow = Checkout & { id: string; cli: string; profile: string; ready: number; automatic: number; hasBundle: number; patchOnly: number };
type RunRow = Run & { exitCode: 0 | 2 | 3 | null; progress: JournalProgress };
type Amendment = { runId: string; id: string; terminalId: string; receipt: Receipt };
type AmendmentRow = Amendment & { attachment: number | null; bundleReason: BundleReason | null };
const bundleReasons = ["format", "limit", "corrupt", "decoder"] as const;
type BundleReason = typeof bundleReasons[number];
export type BundleDiagnostic = { attachment?: number; bundle_reason?: BundleReason };
type InvalidBundle = { state: "invalid" } & BundleDiagnostic;
type Scope = { threadId: string };
type Paths = { input: string[]; code: string[]; tests: string[] };
type Prepare = Scope & { task: string; paths?: Paths; scenarioId?: string };
type PreparationReceipt = BundleDiagnostic & {
  version: 1; head: string; scenario: string; scenarios: string[]; input_paths: string[];
  write_paths: { code: string[]; tests: string[] }; new_paths: string[]; input_bytes: number;
  ready: boolean; issue: typeof preparationIssues[number];
};
export type Preparation = PreparationReceipt & { preparationId: string; repo: string };
type Draft = Scope & { projectId: string; requestId: string; text: string; attachments: AttachmentRef[] };
type Submit = Draft & { diagnostic?: boolean; workingTree?: true; patchOnly?: true; patchOnce?: true; docs?: true };
type RunDraft = Draft & { runId: string };
type Submission = "submitted" | "unknown" | NotSent;
type AutoIssue = { state: "blocked"; issue: Exclude<PreparationReceipt["issue"], "" | "paths"> } & BundleDiagnostic;
export type RunScreenshots = { screenshots: { mime: "image/png" | "image/jpeg"; data: string }[]; unavailableScreenshots: number };
export type PatchResultData = RunScreenshots & { path: string; report: ResultCounters };
type Start = Scope & { requestId: string; preparationId: string; patchOnly?: true; patchOnce?: true };
type RunScope = Scope & { runId: string };
type ReportScope = RunScope & { offset: number };
export type ReportNote = { state: "text"; text: string } | { state: "empty" | "unavailable" };
export type ReportNotes = { notes: ReportNote[]; next: number | null };
type QuestionScope = RunScope & { questionId: string };
export type Question = { id: string; revision: number; attempt_id: string; deadline_ms: number; question: string; choices: { id: string; label: string }[] };
type Answer = QuestionScope & { response: { choiceId: string } | { text: string } };
export type RunRates = { sampled: number; assessed: number; withoutRework: number; withoutTechnicalFailure: number; reliability: Reliability };
type Amend = Scope & { runId: string; id: string; text: string; sentinel: boolean };
export type Inspection = { environmentId: string; repo: string; sentinelOnly: boolean; workingTree?: true; patchOnly?: true; view: View | null };

function schema<T>(valid: (value: unknown) => value is T): StandardSchemaV1<T> {
  return { "~standard": { version: 1, vendor: "flow-local", validate: value => valid(value) ? { value } : { issues: [{ message: "Некорректные данные Flow." }] } } };
}
function oneOf<const T extends readonly string[]>(values: T, value: unknown): value is T[number] {
  return values.some(item => item === value);
}
function shape(value: Record<string, unknown>, keys: string): boolean {
  const names = keys.split(" ");
  return Object.keys(value).length === names.length && names.every(key => Object.hasOwn(value, key));
}
function diagnosticShape(value: Record<string, unknown>, keys: string, allowed: boolean): boolean {
  const attachment = Object.hasOwn(value, "attachment");
  const reason = Object.hasOwn(value, "bundle_reason");
  if ((attachment || reason) && !allowed) return false;
  if (attachment && (!unsigned(value.attachment) || value.attachment < 1 || value.attachment > 8)) return false;
  if (reason && !oneOf(bundleReasons, value.bundle_reason)) return false;
  return shape(value, `${keys}${attachment ? " attachment" : ""}${reason ? " bundle_reason" : ""}`);
}
function diagnosticFields(data: BundleDiagnostic): BundleDiagnostic {
  return { ...(data.attachment === undefined ? {} : { attachment: data.attachment }),
    ...(data.bundle_reason === undefined ? {} : { bundle_reason: data.bundle_reason }) };
}
function text(value: unknown, limit: number): value is string {
  return typeof value === "string" && Boolean(value.trim()) && Buffer.byteLength(value) <= limit && !/[\u0000\uD800-\uDFFF]/u.test(value);
}
function notSent(value: unknown): value is NotSent {
  return record(value) && value.state === "not_sent" && oneOf(refusalReasons, value.reason) &&
    (shape(value, "state reason") || (shape(value, "state reason fileIndex") && unsigned(value.fileIndex) && value.fileIndex < 8));
}
function scope(value: unknown): value is Scope & Record<string, unknown> {
  return record(value) && typeof value.threadId === "string" && threadId.test(value.threadId);
}
function pathList(value: unknown, min: number, max = 128): value is string[] {
  return Array.isArray(value) && value.length >= min && value.length <= max && new Set(value).size === value.length &&
    value.every(path => text(path, 512) && !/[\\\x00-\x1f\x7f]|^[A-Za-z]:/u.test(path) &&
      path.split("/").every(part => !["", ".", "..", ".git"].includes(part.toLowerCase())));
}
const milliseconds = unsigned;
const uuid = (value: unknown): value is string => typeof value === "string" && requestId.test(value);
const safeId = (value: unknown): value is string => typeof value === "string" && structuralId.test(value);
function selection(value: unknown): value is Paths {
  return record(value) && shape(value, "input code tests") && pathList(value.input, 0) && pathList(value.code, 0) && pathList(value.tests, 0);
}
function preparationReceipt(value: unknown): value is PreparationReceipt {
  if (!record(value) || value.version !== 1 || typeof value.ready !== "boolean" ||
    typeof value.head !== "string" || !/^(?:[a-f0-9]{40}|[a-f0-9]{64})$/u.test(value.head) ||
    (value.scenario !== "" && !safeId(value.scenario)) || !Array.isArray(value.scenarios) || value.scenarios.length > 128 ||
    !value.scenarios.every(safeId) || new Set(value.scenarios).size !== value.scenarios.length ||
    !pathList(value.input_paths, 0) || !record(value.write_paths) || !shape(value.write_paths, "code tests") ||
    !pathList(value.write_paths.code, 0) || !pathList(value.write_paths.tests, 0) || !pathList(value.new_paths, 0, 256) ||
    !unsigned(value.input_bytes) || !oneOf(preparationIssues, value.issue)) return false;
  if (!value.ready) return value.issue !== "";
  const { code, tests } = value.write_paths;
  return value.issue === "" && value.scenarios.includes(value.scenario) &&
    ((code.length > 0 && tests.length > 0) || (!code.length && !tests.length && !value.input_paths.length)) && code.every(path => !tests.includes(path)) &&
    value.new_paths.every(path => code.includes(path) || tests.includes(path));
}
const preparationKeys = "version head scenario scenarios input_paths write_paths new_paths input_bytes ready issue";
function runScope(value: unknown): value is RunScope & Record<string, unknown> {
  return scope(value) && uuid(value.runId);
}
const draftKeys = "threadId projectId requestId text attachments";
function draft(value: unknown): value is Draft & Record<string, unknown> {
  return scope(value) && text(value.projectId, 128) && uuid(value.requestId) &&
    typeof value.text === "string" && (value.text === "" || text(value.text, 65536)) && attachmentList(value.attachments) &&
    (Boolean(value.text) || value.attachments.length > 0);
}
function askAnswer(value: unknown): value is { id: string; answer: string } {
  return record(value) && shape(value, "id answer") && uuid(value.id) && text(value.answer, 16 * 1024);
}
function amendmentReceipt(value: unknown): value is Exclude<Receipt, "not_sent"> | NotSent {
  return (value !== "not_sent" && oneOf(receipts, value)) || notSent(value);
}
function bundleReceipt(value: unknown): value is Exclude<Receipt, "not_sent"> | NotSent | InvalidBundle {
  return amendmentReceipt(value) || (record(value) && value.state === "invalid" && diagnosticShape(value, "state", true));
}
function resultCounters(value: unknown): value is ResultCounters {
  return record(value) && shape(value, "changedFiles passedChecks inputs" + (value.structureOnly === true ? " structureOnly" : "") +
    (value.projectApplied === true ? " projectApplied" : "")) &&
    unsigned(value.changedFiles) && value.changedFiles > 0 && unsigned(value.passedChecks) && value.passedChecks > 0 && unsigned(value.inputs);
}
function resultOverview(value: unknown): value is ResultOverview {
  return record(value) && shape(value, "candidateAttempt added removed piCalls callsPartial screenshots reportNotes") &&
    unsigned(value.candidateAttempt) && value.candidateAttempt > 0 &&
    (value.added === null ? value.removed === null : unsigned(value.added) && unsigned(value.removed)) &&
    typeof value.callsPartial === "boolean" && (value.piCalls === null ? value.callsPartial : unsigned(value.piCalls)) &&
    unsigned(value.screenshots) && value.screenshots <= 4 && unsigned(value.reportNotes);
}
function statusReport(value: unknown): value is NonNullable<View["report"]> {
  if (!record(value)) return false;
  const { overview, ...counters } = value;
  return resultCounters(counters) && (overview === undefined || (resultOverview(overview) && overview.reportNotes <= counters.inputs));
}
function screenshotData(value: Record<string, unknown>): boolean {
  return unsigned(value.unavailableScreenshots) && value.unavailableScreenshots <= 4 && Array.isArray(value.screenshots) &&
    value.screenshots.length + value.unavailableScreenshots <= 4 && value.screenshots.every(item => record(item) &&
      shape(item, "mime data") && (item.mime === "image/png" || item.mime === "image/jpeg") &&
      typeof item.data === "string" && item.data.length <= Math.ceil(1024 * 1024 / 3) * 4);
}
function resultData(value: unknown): value is PatchResultData {
  return record(value) && shape(value, "path report screenshots unavailableScreenshots") &&
    text(value.path, 4096) && isAbsolute(value.path) && resultCounters(value.report) && screenshotData(value);
}
function runReportData(value: unknown): value is RunReportData {
  if (!record(value) || !shape(value, "candidateAttempt revision summary analytics") ||
    !unsigned(value.candidateAttempt) || value.candidateAttempt < 1 || !revisionNumber(value.revision) || !text(value.summary, 512)) return false;
  const report = value.analytics;
  const metric = (item: unknown) => record(item) && shape(item, "label value") && text(item.label, 256) && text(item.value, 256);
  return record(report) && shape(report, "duration files segments insight metrics notes acceptance timingPartial callsPartial") &&
    typeof report.timingPartial === "boolean" && typeof report.callsPartial === "boolean" && text(report.duration, 128) &&
    (report.insight === null || text(report.insight, 512)) &&
    Array.isArray(report.files) && report.files.every(item => record(item) && shape(item, "path added removed") && reportPath(item.path) &&
      (item.added === null ? item.removed === null : unsigned(item.added) && unsigned(item.removed))) &&
    Array.isArray(report.segments) && report.segments.every(item => record(item) && shape(item, "label ms") &&
      text(item.label, 256) && unsigned(item.ms) && item.ms > 0) &&
    Array.isArray(report.metrics) && report.metrics.every(metric) &&
    Array.isArray(report.notes) && report.notes.every(note => text(note, 1024)) &&
    Array.isArray(report.acceptance) && report.acceptance.every(item => record(item) && shape(item, "label value ok") &&
      text(item.label, 256) && text(item.value, 256) && (item.ok === null || typeof item.ok === "boolean"));
}
function patchDownload(value: unknown): value is { data: string } {
  return record(value) && shape(value, "data") && typeof value.data === "string" && value.data.length > 0 && value.data.length % 4 === 0 &&
    Buffer.byteLength(value.data, "base64") <= patchLimit && /^[A-Za-z0-9+/]*={0,2}$/u.test(value.data);
}
function questionScope(value: unknown): value is QuestionScope & Record<string, unknown> {
  return runScope(value) && safeId(value.questionId);
}
function question(value: unknown): value is Question {
  return record(value) && shape(value, "id revision attempt_id deadline_ms question choices") && safeId(value.id) &&
    revisionNumber(value.revision) && typeof value.attempt_id === "string" && new RegExp(`^r${value.revision}:[1-9][0-9]{0,3}$`, "u").test(value.attempt_id) &&
    unsigned(value.deadline_ms) && value.deadline_ms <= 8_640_000_000_000_000 && text(value.question, 4096) && Array.isArray(value.choices) && value.choices.length <= 8 &&
    value.choices.every(item => record(item) && shape(item, "id label") && safeId(item.id) && text(item.label, 256)) &&
    new Set(value.choices.map(item => item.id)).size === value.choices.length;
}
function answerResponse(value: unknown): value is Answer["response"] {
  return record(value) && ((shape(value, "choiceId") && safeId(value.choiceId)) || (shape(value, "text") &&
    text(value.text, 4096) && Buffer.byteLength(JSON.stringify({ text: value.text })) <= 4096));
}
function analytics(value: unknown): value is Analytics | null {
  const measurement = (m: unknown) => record(m) && shape(m, "bytes measured") && (m.bytes === null || unsigned(m.bytes)) && unsigned(m.measured);
  return value === null || (record(value) && shape(value, "roleAttempts roleFinished input output reworked technicalFailure amended waitMs answers returns outcomes reasons stopReason") &&
    unsigned(value.roleAttempts) && unsigned(value.roleFinished) && value.roleFinished <= value.roleAttempts && measurement(value.input) && measurement(value.output) &&
    typeof value.reworked === "boolean" && typeof value.technicalFailure === "boolean" && typeof value.amended === "boolean" &&
    (value.waitMs === null || unsigned(value.waitMs)) && (value.answers === null || unsigned(value.answers)) &&
    Array.isArray(value.returns) && value.returns.length <= 511 && value.returns.every(item => record(item) && shape(item, "code count") &&
      typeof item.code === "number" && Number.isSafeInteger(item.code) && item.code >= -255 && item.code <= 255 && unsigned(item.count)) &&
    Array.isArray(value.outcomes) && value.outcomes.length <= outcomes.length && value.outcomes.every(item => record(item) &&
      shape(item, "state count") && oneOf(outcomes, item.state) && unsigned(item.count)) &&
    Array.isArray(value.reasons) && value.reasons.length <= reasonCodes.length && value.reasons.every(item => record(item) &&
      shape(item, "code count") && oneOf(reasonCodes, item.code) && unsigned(item.count)) &&
    (value.stopReason === null || oneOf(reasonCodes, value.stopReason)));
}
function attemptLabel(value: Record<string, unknown>, fields: string): boolean {
  const hasDocs = Object.hasOwn(value, "docs");
  const hasTier = Object.hasOwn(value, "tier");
  if (!shape(value, "stage revision attempt check " + fields + (hasDocs ? " docs" : "") + (hasTier ? " tier" : ""))) return false;
  if (hasTier && (value.stage !== "plan" || !oneOf(["S", "M", "L"], value.tier))) return false;
  if (hasDocs && (value.stage !== "code" || !docsLabel(value.docs) || (value.docs.pending && value.state !== "question"))) return false;
  return oneOf(stages, value.stage) && revisionNumber(value.revision) &&
    milliseconds(value.attempt) && value.attempt >= 1 && value.attempt <= 4096 &&
    (value.check === null || (value.stage === "checks" && milliseconds(value.check) && value.check >= 1));
}
function timing(value: unknown): boolean {
  if (value === null) return true;
  if (!record(value)) return false;
  const hasStageTimes = Object.hasOwn(value, "byStage");
  return shape(value, `startupMs elapsedMs uncoveredMs longest${hasStageTimes ? " byStage" : ""}`) &&
    [value.startupMs, value.elapsedMs, value.uncoveredMs].every(ms => ms === null || milliseconds(ms)) &&
    (value.longest === null || (record(value.longest) && attemptLabel(value.longest, "durationMs") && milliseconds(value.longest.durationMs))) &&
    (!hasStageTimes || (record(value.byStage) && Object.entries(value.byStage).every(([stage, item]) =>
      oneOf(stages, stage) && record(item) && shape(item, "durationMs partial") &&
      (item.durationMs === null || milliseconds(item.durationMs)) && typeof item.partial === "boolean")));
}
function autoIssue(value: unknown): value is AutoIssue {
  return record(value) && diagnosticShape(value, "state issue", value.issue === "bundle") && value.state === "blocked" &&
    oneOf(preparationIssues, value.issue) && value.issue !== "" && value.issue !== "paths";
}
function view(value: unknown): value is View {
  return record(value) && (value.blocked === undefined || autoIssue(value.blocked)) &&
    shape(value, "runId phase issue receipt receiptRequestId polling questionId exitCode revision active steps timing amendment reportOnly analytics lastRed protocol liveElapsedMs report" +
      (value.blocked ? " blocked" : "") + (value.amendmentRequestId !== undefined ? " amendmentRequestId" : "") +
      (value.questionsEnabled !== undefined ? " questionsEnabled" : "") +
      (value.questionUnavailable !== undefined ? " questionUnavailable" : "")) &&
    (value.questionUnavailable === undefined || (value.questionUnavailable === true &&
      value.questionsEnabled === true && value.questionId === null && value.phase === "running")) &&
    (value.amendmentRequestId == null || safeId(value.amendmentRequestId)) &&
    (value.questionsEnabled === undefined || typeof value.questionsEnabled === "boolean") &&
    typeof value.runId === "string" && requestId.test(value.runId) && oneOf(phases, value.phase) &&
    (value.issue === null || oneOf(issues, value.issue)) && (value.receipt === null ? value.receiptRequestId === null : oneOf(receipts, value.receipt) &&
      typeof value.receiptRequestId === "string" && requestId.test(value.receiptRequestId)) &&
    revisionNumber(value.revision) && typeof value.active === "number" && Number.isSafeInteger(value.active) && value.active >= 0 && value.active <= 4096 && typeof value.polling === "boolean" &&
    (value.questionId === null || safeId(value.questionId)) && (value.exitCode === null || value.exitCode === 0 || value.exitCode === 2 || value.exitCode === 3) &&
    typeof value.reportOnly === "boolean" && analytics(value.analytics) && timing(value.timing) && (value.amendment === null || oneOf(amendmentStates, value.amendment)) &&
    (value.phase === "ready" ? value.exitCode === 0 && statusReport(value.report) :
      value.phase === "stopped" && value.analytics?.stopReason === "apply_conflict"
        ? value.exitCode === 2 && statusReport(value.report) && !value.report.projectApplied : value.report === null) &&
    (value.liveElapsedMs === null || ((value.phase === "running" || value.phase === "starting") && milliseconds(value.liveElapsedMs))) &&
    (value.lastRed === null || (record(value.lastRed) && shape(value.lastRed, "revision check candidateAttempt repair") &&
      revisionNumber(value.lastRed.revision) && value.lastRed.revision <= value.revision && unsigned(value.lastRed.check) && value.lastRed.check >= 1 &&
      (value.lastRed.candidateAttempt === null ? value.lastRed.repair === null : unsigned(value.lastRed.candidateAttempt) && value.lastRed.candidateAttempt >= 1) &&
      (value.lastRed.repair === null || value.lastRed.repair === "code" || value.lastRed.repair === "tests"))) &&
    (value.protocol === null || (record(value.protocol) &&
      ((shape(value.protocol, "stage kind line") && oneOf(stages, value.protocol.stage)) ||
        (shape(value.protocol, "source kind line") && value.protocol.source === "red_advisor")) &&
      (value.protocol.kind === null || oneOf(protocolKinds, value.protocol.kind)) && (value.protocol.line === null || unsigned(value.protocol.line) && value.protocol.line >= 1))) &&
    Array.isArray(value.steps) && value.steps.length <= stages.length * 8 &&
    value.steps.every(step => record(step) && attemptLabel(step, "state superseded durationMs liveStartMs") &&
      (step.state === "running" || oneOf(outcomes, step.state)) && typeof step.superseded === "boolean" &&
      (step.durationMs === null || (step.state !== "running" && milliseconds(step.durationMs))) &&
      (step.liveStartMs === null || (step.state === "running" && !step.superseded && milliseconds(step.liveStartMs) &&
        milliseconds(value.liveElapsedMs) && step.liveStartMs <= value.liveElapsedMs)));
}
export const rpcContract = defineRpcContract({
  status: {
    input: schema((value): value is Scope & { requestId?: string } => scope(value) &&
      (shape(value, "threadId") || (shape(value, "threadId requestId") && uuid(value.requestId)))),
    output: schema((value): value is View | null => value === null || view(value)),
  },
  inspect: {
    input: schema((value): value is Scope => scope(value) && Object.keys(value).length === 1),
    output: schema((value): value is Inspection | NotSent => notSent(value) || (record(value) &&
      shape(value, "environmentId repo sentinelOnly view" + (value.workingTree === true ? " workingTree" : "") +
        (value.patchOnly === true ? " patchOnly" : "")) &&
      typeof value.environmentId === "string" && text(value.repo, 4096) &&
      typeof value.sentinelOnly === "boolean" && (value.view === null || view(value.view)))),
  },
  prepare: {
    input: schema((value): value is Prepare => scope(value) && text(value.task, 65536) &&
      Object.keys(value).every(key => ["threadId", "task", "paths", "scenarioId"].includes(key)) &&
      (!Object.hasOwn(value, "paths") || selection(value.paths)) && (!Object.hasOwn(value, "scenarioId") || safeId(value.scenarioId))),
    output: schema((value): value is Preparation | NotSent => notSent(value) || (record(value) &&
      diagnosticShape(value, `${preparationKeys} preparationId repo`, value.issue === "bundle") && uuid(value.preparationId) && text(value.repo, 4096) && preparationReceipt(value))),
  },
  start: {
    input: schema((value): value is Start => scope(value) && shape(value, "threadId requestId preparationId" +
      (value.patchOnly === true ? " patchOnly" : "") + (value.patchOnce === true ? " patchOnce" : "")) &&
      uuid(value.requestId) && uuid(value.preparationId)),
    output: schema((value): value is "submitted" | "unknown" | NotSent => value === "submitted" || value === "unknown" || notSent(value)),
  },
  submit: {
    input: schema((value): value is Submit => draft(value) && shape(value, draftKeys +
      (typeof value.diagnostic === "boolean" ? " diagnostic" : "") + (value.workingTree === true ? " workingTree" : "") +
      (value.patchOnly === true ? " patchOnly" : "") + (value.patchOnce === true ? " patchOnce" : "") +
      (value.docs === true ? " docs" : ""))),
    output: schema((value): value is Submission | AutoIssue => value === "submitted" || value === "unknown" || notSent(value) ||
      autoIssue(value)),
  },
  amendBundle: {
    input: schema((value): value is RunDraft => draft(value) && shape(value, `${draftKeys} runId`) && uuid(value.runId)),
    output: schema(bundleReceipt),
  },
  amendReceipt: {
    input: schema((value): value is RunScope & { requestId: string } => runScope(value) && shape(value, "threadId runId requestId") && uuid(value.requestId)),
    output: schema(bundleReceipt),
  },
  ask: {
    input: schema((value): value is RunDraft => draft(value) && shape(value, `${draftKeys} runId`) && uuid(value.runId)),
    output: schema((value): value is { id: string; answer: string } | "refused" | "unknown" | NotSent =>
      value === "refused" || value === "unknown" || askAnswer(value) || notSent(value)),
  },
  result: {
    input: schema((value): value is RunScope => runScope(value) && shape(value, "threadId runId")),
    output: schema((value): value is PatchResultData | NotSent => notSent(value) || resultData(value)),
  },
  runReport: {
    input: schema((value): value is RunScope => runScope(value) && shape(value, "threadId runId")),
    output: schema((value): value is RunReportData | NotSent => notSent(value) || runReportData(value)),
  },
  runScreenshots: {
    input: schema((value): value is RunScope => runScope(value) && shape(value, "threadId runId")),
    output: schema((value): value is RunScreenshots | NotSent => notSent(value) || (record(value) &&
      shape(value, "screenshots unavailableScreenshots") && screenshotData(value))),
  },
  downloadPatch: {
    input: schema((value): value is RunScope => runScope(value) && shape(value, "threadId runId")),
    output: schema((value): value is { data: string } | NotSent => notSent(value) || patchDownload(value)),
  },
  reportNotes: {
    input: schema((value): value is ReportScope => runScope(value) && shape(value, "threadId runId offset") &&
      unsigned(value.offset) && value.offset <= 4096),
    output: schema((value): value is ReportNotes | NotSent => notSent(value) || (record(value) && shape(value, "notes next") &&
      (value.next === null || (unsigned(value.next) && value.next <= 4096)) && Array.isArray(value.notes) && value.notes.length <= notesPageSize &&
      value.notes.every(note => record(note) && (note.state === "text" ? shape(note, "state text") && text(note.text, 65536) :
        (note.state === "empty" || note.state === "unavailable") && shape(note, "state"))))),
  },
  analytics: {
    input: schema((value): value is Scope => scope(value) && shape(value, "threadId")),
    output: schema((value): value is RunRates | NotSent => notSent(value) || (record(value) &&
      shape(value, "sampled assessed withoutRework withoutTechnicalFailure reliability") && unsigned(value.sampled) && unsigned(value.assessed) &&
      unsigned(value.withoutRework) && unsigned(value.withoutTechnicalFailure) && value.assessed <= value.sampled &&
      value.withoutRework <= value.assessed && value.withoutTechnicalFailure <= value.assessed && isReliability(value.reliability, value.sampled))),
  },
  question: {
    input: schema((value): value is QuestionScope => questionScope(value) && shape(value, "threadId runId questionId")),
    output: schema((value): value is Question | NotSent => question(value) || notSent(value)),
  },
  answer: {
    input: schema((value): value is Answer => questionScope(value) && shape(value, "threadId runId questionId response") && answerResponse(value.response)),
    output: schema((value): value is typeof answerReceipts[number] | NotSent => oneOf(answerReceipts, value) || notSent(value)),
  },
  amend: {
    input: schema((value): value is Amend => record(value) && scope(value) && shape(value, "threadId runId id text sentinel") &&
      typeof value.runId === "string" && requestId.test(value.runId) && typeof value.id === "string" && requestId.test(value.id) &&
      typeof value.sentinel === "boolean" && (value.sentinel ? value.text === sentinelText : text(value.text, 4096))),
    output: schema((value): value is Exclude<Receipt, "not_sent"> | NotSent => (value !== "not_sent" && oneOf(receipts, value)) || notSent(value)),
  },
});

function refuse(reason: RefusalReason): never {
  throw new NotSentError(reason);
}
function refusal(reason: RefusalReason): NotSent {
  return { state: "not_sent", reason };
}
function sameTarget(a: Target, b: Target): boolean {
  return a.threadId === b.threadId && a.environmentId === b.environmentId && a.hostId === b.hostId && a.cwd === b.cwd &&
    (a.projectId === null || a.projectId === b.projectId);
}

export default function plugin(bb: BbPluginApi) {
  const settings = bb.settings.define({
    binary: { type: "string", label: "Абсолютный путь к исполняемому файлу sdlc", secret: true },
    profile: { type: "string", label: "Абсолютный путь к профилю Flow (необязательно)", secret: true },
    workingTree: { type: "boolean", label: "Использовать текущую папку окружения с незакоммиченными изменениями", default: false },
    patchOnly: { type: "boolean", label: "Сохранить только result.patch без изменения файлов проекта", default: false },
    questionsVerified: { type: "boolean", label: "Проверена приватность вопросов BB на этом хосте", default: false },
    amendmentsVerified: { type: "boolean", label: "Проверена приватность уточнений BB на этом хосте", default: false },
  });
  type Settings = Awaited<ReturnType<typeof settings.get>>;
  function launchOptions(options: Settings, target?: Checkout) {
    return { ...(options.workingTree === true || target?.plainFolder ? { workingTree: true as const } : {}),
      ...(options.patchOnly === true ? { patchOnly: true as const } : {}) };
  }
  const db = bb.storage.database();
  bb.storage.migrate(db, [`
    CREATE TABLE flow_runs (
      id TEXT PRIMARY KEY, threadId TEXT NOT NULL, environmentId TEXT NOT NULL, hostId TEXT NOT NULL,
      cwd TEXT NOT NULL, repo TEXT NOT NULL, terminalId TEXT NOT NULL UNIQUE, cli TEXT NOT NULL, fingerprint TEXT NOT NULL
    );
    CREATE INDEX flow_by_thread ON flow_runs(threadId);
    CREATE TABLE flow_amendments (
      runId TEXT NOT NULL REFERENCES flow_runs(id), id TEXT NOT NULL, terminalId TEXT NOT NULL UNIQUE,
      fingerprint TEXT NOT NULL, receipt TEXT NOT NULL, PRIMARY KEY (runId, id)
    );
  `, `
    ALTER TABLE flow_runs ADD COLUMN exitCode INTEGER CHECK (exitCode IN (0, 2, 3));
    ALTER TABLE flow_runs ADD COLUMN progress INTEGER NOT NULL DEFAULT 0 CHECK (progress BETWEEN 0 AND 2);
  `, `
    ALTER TABLE flow_runs ADD COLUMN preparationId TEXT;
    CREATE UNIQUE INDEX flow_once_per_preparation ON flow_runs(preparationId);
    CREATE TABLE flow_preparations (
      threadId TEXT PRIMARY KEY, id TEXT NOT NULL, environmentId TEXT NOT NULL, hostId TEXT NOT NULL,
      cwd TEXT NOT NULL, repo TEXT NOT NULL, cli TEXT NOT NULL, profile TEXT NOT NULL, ready INTEGER NOT NULL DEFAULT 0
    );
  `, `
    ALTER TABLE flow_runs ADD COLUMN projectId TEXT;
    ALTER TABLE flow_preparations ADD COLUMN projectId TEXT;
    ALTER TABLE flow_preparations ADD COLUMN automatic INTEGER NOT NULL DEFAULT 0;
    ALTER TABLE flow_preparations ADD COLUMN hasBundle INTEGER NOT NULL DEFAULT 0;
    CREATE TABLE flow_material_requests (id TEXT PRIMARY KEY);
    ALTER TABLE flow_amendments ADD COLUMN attachment INTEGER;
    ALTER TABLE flow_amendments ADD COLUMN bundleReason TEXT;
  `, `
    ALTER TABLE flow_amendments ADD COLUMN messageKey TEXT;
    CREATE UNIQUE INDEX flow_amendment_message ON flow_amendments(messageKey);
  `, `
    ALTER TABLE flow_runs ADD COLUMN diagnostic INTEGER CHECK (diagnostic IN (0, 1));
  `, `
    ALTER TABLE flow_preparations ADD COLUMN patchOnly INTEGER NOT NULL DEFAULT 1 CHECK (patchOnly IN (0, 1));
  `]);
  const reserveMaterialRequest = db.prepare<[string]>("INSERT OR IGNORE INTO flow_material_requests VALUES (?)");
  const latestPreparation = db.prepare<[string], PreparationRow>("SELECT * FROM flow_preparations WHERE threadId = ?");
  const beginPreparation = db.prepare(`INSERT OR REPLACE INTO flow_preparations
    (threadId, id, environmentId, hostId, cwd, repo, cli, profile, projectId, automatic, hasBundle, patchOnly)
    VALUES (@threadId, @id, @environmentId, @hostId, @cwd, @repo, @cli, @profile, @projectId, @automatic, @hasBundle, @patchOnly)`);
  const markReady = db.prepare<[string, string]>("UPDATE flow_preparations SET ready = 1 WHERE threadId = ? AND id = ?");
  const recentRuns = db.prepare<[string, string, string, string, string], RunRow>(`SELECT * FROM flow_runs
    WHERE threadId = ? AND environmentId = ? AND hostId = ? AND cwd = ? AND repo = ? ORDER BY rowid DESC LIMIT 20`);
  const usedPreparation = db.prepare<[string], RunRow>("SELECT * FROM flow_runs WHERE preparationId = ?");
  const perThread = db.prepare<[string], RunRow>("SELECT * FROM flow_runs WHERE threadId = ? ORDER BY rowid DESC LIMIT 1");
  const byRunId = db.prepare<[string], RunRow>("SELECT * FROM flow_runs WHERE id = ?");
  const latestAmendment = db.prepare<[string], Amendment>("SELECT * FROM flow_amendments WHERE runId = ? ORDER BY rowid DESC LIMIT 1");
  const byMessage = db.prepare<[string], Amendment>("SELECT * FROM flow_amendments WHERE messageKey = ?");
  const byAmendmentId = db.prepare<[string, string], AmendmentRow>("SELECT * FROM flow_amendments WHERE runId = ? AND id = ?");
  const persistReceipt = db.prepare<[Receipt, string, string]>(
    "UPDATE flow_amendments SET receipt = ? WHERE runId = ? AND id = ? AND receipt IN ('pending', 'unknown')",
  );
  const observeInvalidBundle = db.prepare<[number | null, BundleReason | null, string, string]>(
    "UPDATE flow_amendments SET receipt = 'invalid', attachment = ?, bundleReason = ? WHERE runId = ? AND id = ? AND receipt IN ('pending', 'unknown')",
  );
  const observeExit = db.prepare<[0 | 2 | 3, string, string]>(
    "UPDATE flow_runs SET exitCode = ? WHERE id = ? AND terminalId = ? AND exitCode IS NULL",
  );
  const observeProgress = db.prepare<[JournalProgress, string, JournalProgress]>(
    "UPDATE flow_runs SET progress = ? WHERE id = ? AND progress < ?",
  );
  const abandonRun = db.prepare<[string]>("DELETE FROM flow_runs WHERE id = ?");
  const reserveRun = db.transaction((run: Run, previous: string | undefined) => {
    if (byRunId.get(run.id) || perThread.get(run.threadId)?.id !== previous ||
      (run.preparationId && (usedPreparation.get(run.preparationId) || latestPreparation.get(run.threadId)?.id !== run.preparationId))) return false;
    db.prepare(`INSERT INTO flow_runs (id, threadId, environmentId, hostId, cwd, repo, terminalId, cli, fingerprint, preparationId, projectId, diagnostic)
      VALUES (@id, @threadId, @environmentId, @hostId, @cwd, @repo, @terminalId, @cli, @fingerprint, @preparationId, @projectId, @diagnostic)`).run(run);
    return true;
  });
  const reserveAmendment = db.transaction((thread: string, amend: Amendment, bundle = false, messageKey: string | null = null) => {
    const previous = latestAmendment.get(amend.runId);
    if (perThread.get(thread)?.id !== amend.runId || byAmendmentId.get(amend.runId, amend.id) ||
      (previous && previous.receipt !== "not_sent" && !(bundle && (previous.receipt === "queued" || previous.receipt === "duplicate")))) return false;
    db.prepare("INSERT INTO flow_amendments (runId, id, terminalId, fingerprint, receipt, messageKey) VALUES (@runId, @id, @terminalId, '', @receipt, @messageKey)")
      .run({ ...amend, messageKey });
    return true;
  });
  const launching = new Set<string>();

  function changed(thread: string): void {
    try { bb.realtime.publish("flow-changed", { threadId: thread }); }
    catch { /* потеря уведомления не меняет исход отправки */ }
  }
  async function resolveTarget(thread: string, piOnly: boolean): Promise<Target> {
    const [item, system] = await Promise.all([bb.sdk.threads.get({ threadId: thread }), bb.sdk.system.config()]);
    if (item.id !== thread || !oneOf(["pi", "codex", "claude-code", "acp-omp"], item.providerId) || (piOnly && item.providerId !== "pi") ||
      !item.environmentId || item.archivedAt !== null || item.deletedAt !== null) {
      refuse("thread");
    }
    const env = await bb.sdk.environments.get({ environmentId: item.environmentId });
    if (env.id !== item.environmentId || (env.projectId !== undefined && env.projectId !== item.projectId)) refuse("binding");
    if (process.platform !== "darwin" || !system.primaryHostId || env.hostId !== system.primaryHostId ||
      env.hostLifecycle !== "active" || env.status !== "ready" || !env.path || !isAbsolute(env.path)) {
      refuse("host");
    }
    return { threadId: item.id, environmentId: env.id, hostId: env.hostId, cwd: await realpath(env.path), projectId: item.projectId ?? null };
  }
  async function resolveCheckout(thread: string, options?: Settings, piOnly = false): Promise<Checkout> {
    const target = await resolveTarget(thread, piOnly);
    if ((options ?? await settings.get()).workingTree === true) {
      if (!(await stat(target.cwd)).isDirectory()) refuse("repo_match");
      return { ...target, repo: target.cwd };
    }
    const { repos, truncated } = await bb.sdk.environments.experimental_repos({ environmentId: target.environmentId });
    if (truncated) refuse("repo_scan");
    if (!repos.length) {
      // Не переключаем подпапку репозитория или повреждённый .git в режим обычной папки.
      for (let dir = target.cwd; ; dir = dirname(dir)) {
        const marker = await lstat(join(dir, ".git")).catch(error => {
          if (!isMissing(error)) refuse("repo_match");
          return null;
        });
        if (marker) refuse("repo_match");
        if (dir === dirname(dir)) break;
      }
      if (!(await stat(target.cwd)).isDirectory()) refuse("repo_match");
      return { ...target, repo: target.cwd, plainFolder: true };
    }
    const matches = (await Promise.all(repos.map(({ rootPath }: { rootPath: string }) => isAbsolute(rootPath) ? realpath(rootPath) : null)))
      .filter((root: string | null): root is string => root !== null && root === target.cwd);
    if (matches.length !== 1) refuse("repo_match");
    return { ...target, repo: matches[0] };
  }
  async function resolveBinary(binary: string | undefined): Promise<string> {
    if (!binary || !isAbsolute(binary)) refuse("binary");
    try {
      const cli = await realpath(binary);
      if (!(await stat(cli)).isFile()) refuse("binary");
      await access(cli, constants.X_OK);
      return cli;
    } catch { refuse("binary"); }
  }
  async function builtinProfile(repo: string, defaults: Record<string, unknown>): Promise<string> {
    const bytes = Buffer.from(JSON.stringify(defaults));
    if (bytes.length > profileLimit) refuse("profile");
    const hash = createHash("sha256").update(bytes).digest("hex");
    const path = join(await privateStorage(repo), `profile-${hash}.json`);
    try { await writeFile(path, bytes, { flag: "wx", mode: 0o600 }); }
    catch (error) { if (!record(error) || error.code !== "EEXIST") throw error; }
    const info = await lstat(path);
    if (!info.isFile() || info.nlink !== 1 || (info.mode & 0o7777) !== 0o600 ||
      !(await readBounded(path, profileLimit, true, true)).equals(bytes)) refuse("profile");
    return path;
  }
  async function resolveProfile(path: string | undefined, cli: string, repo: string): Promise<string> {
    try {
      const decoder = new TextDecoder("utf-8", { fatal: true });
      if (path === undefined || path === "") {
        const { stdout } = await cliHelp(cli, ["config", "--resolve", repo],
          { timeout: 3000, killSignal: "SIGKILL", maxBuffer: profileLimit, encoding: "buffer" });
        const value: unknown = JSON.parse(decoder.decode(stdout));
        if (!record(value)) refuse("profile");
        if (shape(value, "path defaults") && value.path === null && record(value.defaults)) {
          return await builtinProfile(repo, value.defaults);
        }
        if (!shape(value, "path") || typeof value.path !== "string") refuse("profile");
        path = value.path;
      }
      if (!isAbsolute(path) || insideRepo(repo, path)) refuse("profile");
      const canonical = await realpath(path);
      if (insideRepo(repo, canonical) || !record(JSON.parse(decoder.decode(await readBounded(canonical, profileLimit, false, true))))) refuse("profile");
      return canonical;
    } catch (error) {
      if (error instanceof NotSentError) throw error;
      refuse("profile");
    }
  }
  async function requirePrivateCli(cli: string, operation: "prepared" | "interactive" | "amend" | "answer" | "bundle-amend" | "ask",
    automatic?: { workingTree: boolean; docs: boolean }): Promise<void> {
    const options = { timeout: 3000, killSignal: "SIGKILL", maxBuffer: 8 * 1024, encoding: "utf8" } as const;
    const flags: [string, string[]][] = operation === "amend" ? [["amend", ["file"]]] : operation === "answer" ? [["answer", ["out", "id", "file"]]] :
      operation === "bundle-amend" ? [["amend", ["out", "id", "file", "bundle"]]] : operation === "ask" ? [["ask", ["out", "id", "config", "bundle"]]] : [
      ["amend", ["file"]],
      ...(automatic ? [] : [["prepare", ["repo", "task", "config", "prepared", "selection"]] as [string, string[]]]),
      ["run", ["quiet", "patch-only", ...(automatic ? ["auto", "bundle"] : ["prepared"]),
        ...(automatic ? [automatic.workingTree ? "worktree" : "committed"] : []), ...(automatic?.docs ? ["docs"] : []),
        ...(operation === "interactive" ? ["interactive"] : [])]],
      ...(operation === "interactive" ? [["answer", ["out", "id", "file"]] as [string, string[]]] : []),
    ];
    try {
      await Promise.all(flags.map(async ([command, names]) => {
        const { stdout } = await cliHelp(cli, [command, "--help"], options);
        const usage = stdout.split(/\r?\n/u).find(line => line.startsWith(`usage: sdlc ${command} `));
        if (!usage || !names.every(name => new RegExp(`--${name}(?=[\\s=\\]]|$)`, "u").test(usage))) refuse("cli_incompatible");
      }));
    } catch { refuse("cli_incompatible"); }
  }
  function insideRepo(repo: string, path: string): boolean {
    const nesting = relative(repo.normalize("NFD").toLowerCase(), path.normalize("NFD").toLowerCase());
    return !nesting || (nesting !== ".." && !nesting.startsWith(`..${sep}`) && !isAbsolute(nesting));
  }
  async function privateStorage(repo: string): Promise<string> {
    const storage = await realpath(bb.storage.experimental_directory());
    if (insideRepo(repo, storage)) refuse("storage");
    await assertPrivateDirectory(storage);
    return storage;
  }
  async function privateSubdirectory(storage: string, name: string): Promise<string> {
    const directory = join(storage, name);
    await mkdir(directory, { mode: 0o700, recursive: true });
    await assertPrivateDirectory(directory);
    return directory;
  }
  function pathsFor(runId: string): string {
    return join(bb.storage.experimental_directory(), "runs", runId);
  }
  async function terminal(binding: Target, id: string, title: string) {
    try {
      const session = await bb.sdk.terminals.get({ terminalId: id });
      return session.id === id && session.title === title && session.threadId === null && session.environmentId === binding.environmentId &&
        session.hostId === binding.hostId && await realpath(session.initialCwd).catch(() => null) === binding.cwd ? session : null;
    } catch (error) {
      if (error instanceof experimental_BbHttpError && error.status === 404) return undefined;
      throw error;
    }
  }
  function observedLaunch(session: Awaited<ReturnType<typeof terminal>>): boolean {
    return session?.status === "starting" || session?.status === "running" ||
      (session?.status === "exited" && session.closeReason === "process-exit" && session.exitCode !== null);
  }
  const runTitle = "Flow · запуск";
  const amendTitle = "Flow · уточнение";
  async function launch(binding: Target, id: string, title: string, argv: string[]): Promise<boolean> {
    try {
      await bb.sdk.terminals.create({ scope: { kind: "environment", environmentId: binding.environmentId }, id,
        title, cols: 120, rows: 40, start: { mode: "argv", argv } });
    } catch {
      // ответ мог потеряться после запуска, поэтому проверяем только зарезервированный ID
    }
    return observedLaunch(await terminal(binding, id, title).catch(() => null));
  }
  async function recoverReceipt(run: Run, item: Amendment): Promise<"queued" | "unknown"> {
    try {
      if (await resolveBinary((await settings.get()).binary) !== run.cli) return "unknown";
      const runs = join(await privateStorage(run.repo), "runs");
      const parent = join(runs, run.id);
      const out = join(parent, "out");
      for (const dir of [runs, parent, out]) await assertPrivateDirectory(dir);
      const { stdout } = await cliHelp(run.cli, ["receipt", `--out=${out}`, `--id=${item.id}`],
        { timeout: 5000, killSignal: "SIGKILL", maxBuffer: 1024, encoding: "utf8" });
      const parsed: unknown = JSON.parse(stdout);
      if (record(parsed) && shape(parsed, "id status") && parsed.id === item.id &&
        parsed.status === "queued" && stdout.match(/:/gu)?.length === 2) return "queued";
    } catch { return "unknown"; }
    return "unknown";
  }
  async function receipt(run: Run, item: Amendment): Promise<Receipt> {
    if ((item.receipt !== "pending" && item.receipt !== "unknown") || launching.has(item.terminalId)) return item.receipt;
    const session = await terminal(run, item.terminalId, amendTitle).catch(() => null);
    if (session?.status === "starting" || session?.status === "running") return "pending";
    let result: Receipt = "unknown";
    if (session?.status === "exited" && session.closeReason === "process-exit" && session.lastUserInputAt === null) {
      try {
        const output = await bb.sdk.terminals.output({ terminalId: item.terminalId, sinceSeq: 0, tailBytes: 1024, limitChunks: 16 });
        if (!output.truncated && output.status === "exited" && output.exitCode === session.exitCode && output.closeReason === "process-exit") {
          const bytes = Buffer.concat(output.chunks.map((chunk: { dataBase64: string }) => Buffer.from(chunk.dataBase64, "base64")));
          const line = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
          if (bytes.length <= 1024 && /^\{[^\r\n]+\}\r?\n$/u.test(line)) {
            const parsed: unknown = JSON.parse(line);
            if (record(parsed) && diagnosticShape(parsed, "id status", parsed.status === "invalid") &&
              parsed.id === item.id) {
              if ((parsed.status === "queued" || parsed.status === "duplicate") && session.exitCode === 0) result = parsed.status;
              if ((parsed.status === "closed" || parsed.status === "slot_full" || parsed.status === "id_conflict") && session.exitCode === 2) result = parsed.status;
              if (parsed.status === "invalid" && session.exitCode === 2) {
                observeInvalidBundle.run(typeof parsed.attachment === "number" ? parsed.attachment : null,
                  oneOf(bundleReasons, parsed.bundle_reason) ? parsed.bundle_reason : null, run.id, item.id);
                result = "invalid";
              }
            }
          }
        }
      } catch { /* если не получили квитанцию из терминала, проверим её по ID */ }
    }
    if (result === "unknown") result = await recoverReceipt(run, item);
    if (result === "unknown") return result;
    persistReceipt.run(result, run.id, item.id);
    return byAmendmentId.get(run.id, item.id)?.receipt ?? "unknown";
  }
  async function materialReceipt(run: Run, item: Amendment | undefined) {
    const state = item ? await receipt(run, item).catch(() => "unknown" as const) : "unknown";
    if ((await settings.get()).amendmentsVerified !== true) return "unknown";
    if (state === "invalid" && item) {
      const stored = byAmendmentId.get(run.id, item.id);
      return { state: "invalid" as const, ...diagnosticFields({ attachment: stored?.attachment ?? undefined,
        bundle_reason: stored?.bundleReason ?? undefined }) };
    }
    return state === "not_sent" ? refusal("amend_file") : state;
  }
  // null означает, что на вопрос ответили или время вышло. При ошибке чтения вопрос может остаться открытым
  async function loadQuestion(parent: string, pending: NonNullable<Journal["pendingQuestion"]>): Promise<Question | null | undefined> {
    try {
      try { await lstat(join(parent, `answer-${pending.id}.json`)); return null; }
      catch (error) { if (!isMissing(error)) return undefined; }
      const value: unknown = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(await readBounded(join(parent, "out", "question.json"), 16 * 1024)));
      if (record(value) && !Object.hasOwn(value, "choices")) value.choices = [];
      if (question(value) && value.id === pending.id && value.attempt_id === pending.attemptId && value.revision === pending.revision)
        return value.deadline_ms > Date.now() ? value : null;
    } catch { return undefined; }
    return undefined;
  }
  async function readRunJournal(run: Run, detail?: ResultDetail) {
    const parent = join(await privateStorage(run.repo), "runs", run.id);
    await assertPrivateDirectory(join(parent, ".."));
    const expectedApply = ["apply", "worktree:apply", "docs:apply", "docs:worktree:apply"].includes(run.fingerprint);
    return { parent, journal: await readJournal(parent, detail, expectedApply) };
  }
  async function inspectRun(run: RunRow, target?: Checkout,
    evidence?: (journal: Journal, parent: string, question: Question | null) => void, detail?: ResultDetail | "history"): Promise<View> {
    const history = detail === "history";
    const unknown: View = { ...emptyProjection, runId: run.id, phase: "unknown", issue: "binding", receipt: null,
      receiptRequestId: null, polling: false, questionId: null, exitCode: null, liveElapsedMs: null, report: null };
    try {
      const checkout = target ?? await resolveCheckout(run.threadId);
      if (!sameTarget(run, checkout) || run.repo !== checkout.repo) return unknown;
      const amend = latestAmendment.get(run.id);
      const session = await terminal(run, run.terminalId, runTitle);
      const live = launching.has(run.terminalId) || session?.status === "starting" || session?.status === "running";
      const exited = session?.status === "exited" && session.closeReason === "process-exit";
      const code = exited ? session.exitCode : null;
      if (!history && (code === 0 || code === 2 || code === 3) && run.exitCode === null) observeExit.run(code, run.id, run.terminalId);
      if (launching.has(run.terminalId)) return { ...unknown, phase: "starting", issue: null, polling: true };
      const { parent, journal } = await readRunJournal(run, history ? undefined : detail);
      const confirmation = history ? amend?.receipt ?? null : amend ? await receipt(run, amend).catch(() => "unknown" as const) : null;
      const { result, issue, progress, noWork, pendingQuestion, evidence: resultEvidence, clock, steps,
        amendmentRecords: _amendmentRecords, overview, runReport: _runReport, verifiedPatch: _verifiedPatch, recovery: _recovery, ...projection } = journal;
      // сохраняем прогресс на случай, если папка out пропадет уже после начала работы
      if (!history && progress > run.progress) observeProgress.run(progress, run.id, progress);
      const polling = live || confirmation === "pending" || (history && confirmation === "unknown");
      const saved = byRunId.get(run.id);
      const confirmedExit = history && saved?.exitCode === null && (code === 0 || code === 2 || code === 3) ? code :
        session === undefined || code === saved?.exitCode ? saved?.exitCode ?? null : null;
      const questionsEnabled = !history && (await settings.get()).questionsVerified === true;
      const openQuestion = live && !issue && pendingQuestion && questionsEnabled &&
        perThread.get(run.threadId)?.id === run.id ? await loadQuestion(parent, pendingQuestion) : null;
      const questionId = openQuestion?.id ?? null;
      evidence?.(journal, parent, openQuestion ?? null);
      const wallElapsed = clock ? Date.now() - clock.runBaseUnixMs : null;
      const liveElapsedMs = live && !issue && clock && unsigned(wallElapsed) && wallElapsed >= clock.lastMonoMs ? wallElapsed : null;
      const base = { ...projection, runId: run.id, receipt: confirmation, receiptRequestId: amend?.id ?? null, polling, questionId,
        amendmentRequestId: journal.amendmentRecords?.at(-1)?.id ?? null, questionsEnabled,
        exitCode: confirmedExit, liveElapsedMs, report: null,
        steps: clock && liveElapsedMs === null ? steps.map(step => ({ ...step, liveStartMs: null })) : steps };
      if (issue) return { ...base, phase: "unknown", active: 0, issue };
      // если попытка пропала из журнала, продолжаем опрос. Запуск уже начался, а вопрос может быть открыт
      if (live && saved && progress < saved.progress) return { ...base, phase: "unknown", active: 0, issue: "journal" };
      if (openQuestion === undefined) return { ...base, phase: "running", issue: null, questionUnavailable: true };
      if (live) return { ...base, phase: !steps.length && result === "running" ? "starting" : "running", issue: null };
      if (resultEvidence && ((confirmedExit === 0 && result === "ready") ||
        (confirmedExit === 2 && result === "stopped" && projection.analytics?.stopReason === "apply_conflict"))) {
        const { screenshots: _screenshots, ...counters } = resultEvidence;
        return { ...base, phase: result, issue: null, report: { ...counters, ...(overview ? { overview } : {}) } };
      }
      if (confirmedExit === 2 && result === "stopped") return { ...base, phase: "stopped", issue: null };
      if (confirmedExit === 3 && saved && saved.progress < 2 && progress === 1 && !run.preparationId && result === "running") {
        try {
          const bytes = await readBounded(join(parent, "out", "input-error.json"), 1024, true, true);
          const blocked: unknown = { state: "blocked", ...JSON.parse(bytes.toString("utf8")) };
          if (autoIssue(blocked)) return { ...base, phase: "input_error", issue: "input", active: 0, blocked };
        } catch { return unknown; }
      }
      if (confirmedExit === 3 && saved &&
        ((noWork === "absent_out" && saved.progress === 0) || (noWork === "early_exit" && saved.progress < 2))) {
        return { ...base, phase: "input_error", issue: "input", active: 0 };
      }
      return { ...base, phase: "unknown", active: 0, issue: exited || confirmedExit != null ? "exit" : "terminal" };
    } catch (error) {
      if (error instanceof NotSentError) {
        // по неполному списку нельзя понять, остался корень прежним или изменился
        if (error.reason === "repo_scan") return { ...unknown, issue: "repo_scan", polling: true };
        return unknown;
      }
      throw new Error("Статус Flow сейчас недоступен.");
    }
  }
  const canReplace = (view: View) => !view.polling &&
    (view.phase === "ready" || view.phase === "stopped" || view.phase === "input_error");

  // сначала проверяем доступ, иначе можно ошибочно сообщить, что вопрос закрыт, запуск занят или патч недоступен
  async function inspectForAction(...args: Parameters<typeof inspectRun>) {
    const state = await inspectRun(...args);
    if (state.issue === "binding" || state.issue === "repo_scan") refuse(state.issue);
    return state;
  }

  async function preflight<T>(work: () => Promise<T>): Promise<T | NotSent> {
    try { return await work(); }
    catch (error) {
      if (error instanceof AttachmentError) return { ...refusal(error.reason), fileIndex: error.index };
      return refusal(error instanceof NotSentError ? error.reason : "local");
    }
  }
  async function pendingQuestion(input: QuestionScope) {
    const options = await settings.get();
    if (options.questionsVerified !== true) refuse("privacy");
    const checkout = await resolveCheckout(input.threadId, options);
    const run = perThread.get(input.threadId);
    if (!run || run.id !== input.runId || !sameTarget(run, checkout) || run.repo !== checkout.repo) refuse("binding");
    const evidence: { question?: Question; parent?: string } = {};
    const state = await inspectForAction(run, checkout, (_journal, parent, value) => {
      if (value) Object.assign(evidence, { parent, question: value });
    });
    if (!(await settings.get()).questionsVerified) refuse("privacy");
    if (state.questionUnavailable || state.phase === "unknown") refuse("local");
    if (state.phase !== "running" || !evidence.question || !evidence.parent || state.questionId !== input.questionId) refuse("question_closed");
    return { run, parent: evidence.parent, question: evidence.question };
  }
  function checkSettings(expected: Settings, current: Settings) {
    if ((expected.workingTree === true) !== (current.workingTree === true) ||
      (expected.patchOnly === true) !== (current.patchOnly === true)) refuse("binding");
    if (expected.binary !== current.binary) refuse("binary");
    if (expected.profile !== current.profile) refuse("profile");
  }
  async function bindProfile(options: Settings, target: Checkout, cli: string) {
    const cliVersion = await fileVersion(cli);
    const profile = await resolveProfile(options.profile, cli, target.repo);
    const profileVersion = await fileVersion(profile);
    async function recheck(verify?: VerifyInput) {
      const latest = await settings.get();
      checkSettings(options, latest);
      if (cli !== await resolveBinary(latest.binary) || cliVersion !== await fileVersion(cli)) refuse("binary");
      if (profile !== await resolveProfile(latest.profile, cli, target.repo)) refuse("profile");
      const fresh = await resolveCheckout(target.threadId, latest);
      if (!sameTarget(target, fresh) || fresh.repo !== target.repo || fresh.plainFolder !== target.plainFolder) refuse("binding");
      const current = verify ? await verify(undefined, options.questionsVerified === true) : await settings.get();
      checkSettings(options, current);
      if (cliVersion !== await fileVersion(cli)) refuse("binary");
      if (profileVersion !== await fileVersion(profile)) refuse("profile");
      return current;
    }
    return { profile, recheck };
  }
  async function prepareRun(input: Prepare): Promise<Preparation> {
    const options = await settings.get();
    if (options.workingTree === true) refuse("preparation");
    const target = await resolveCheckout(input.threadId, options);
    if (target.plainFolder) refuse("preparation");
    const current = perThread.get(input.threadId);
    if (current && !canReplace(await inspectForAction(current, target))) refuse("run_busy");
    const cli = await resolveBinary(options.binary);
    await requirePrivateCli(cli, "prepared");
    const { profile, recheck } = await bindProfile(options, target, cli);
    const storage = await privateStorage(target.repo);
    const preparations = await privateSubdirectory(storage, "preparations");
    const id = randomUUID();
    const dir = join(preparations, id);
    beginPreparation.run({ ...target, id, cli, profile, automatic: 0, hasBundle: 0, patchOnly: options.patchOnly === true ? 1 : 0 });
    await mkdir(dir, { mode: 0o700 });
    const taskFile = join(dir, "task.txt");
    const preparedFile = join(dir, "prepared.json");
    await writeFile(taskFile, input.task, { flag: "wx", mode: 0o600 });
    const args = ["prepare", `--repo=${target.repo}`, `--task=${taskFile}`, `--config=${profile}`, `--prepared=${preparedFile}`];
    if (input.paths || input.scenarioId) {
      const selected = input.paths ?? { input: [], code: [], tests: [] };
      const file = join(dir, "selection.json");
      await writeFile(file, JSON.stringify({ input_paths: selected.input,
        write_paths: { code: selected.code, tests: selected.tests }, scenario: input.scenarioId ?? "" }), { flag: "wx", mode: 0o600 });
      args.push(`--selection=${file}`);
    }
    await recheck();
    let receipt: unknown;
    try {
      const { stdout } = await cliHelp(cli, args, { timeout: 25_000, killSignal: "SIGKILL", maxBuffer: 512 * 1024, encoding: "buffer" });
      receipt = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(stdout));
    } catch { refuse("preparation"); }
    if (!record(receipt) || !diagnosticShape(receipt, preparationKeys, receipt.issue === "bundle") || !preparationReceipt(receipt)) refuse("preparation");
    const entry = await lstat(preparedFile).catch(error => {
      if (!isMissing(error)) refuse("preparation");
      return null;
    });
    if (receipt.ready && !receipt.write_paths.code.length) refuse("preparation");
    if (receipt.ready ? !entry?.isFile() || entry.uid !== process.getuid?.() || (entry.mode & 0o777) !== 0o600 : entry !== null) {
      refuse("preparation");
    }
    const fresh = await resolveCheckout(input.threadId);
    checkSettings(options, await settings.get());
    if (!sameTarget(target, fresh) || fresh.repo !== target.repo || latestPreparation.get(input.threadId)?.id !== id) refuse("preparation");
    if (receipt.ready && markReady.run(input.threadId, id).changes !== 1) refuse("preparation");
    return { ...receipt, preparationId: id, repo: target.repo };
  }
  async function fileVersion(path: string) {
    const info = await lstat(path, { bigint: true });
    return [info.dev, info.ino, info.size, info.ctimeNs].join(":");
  }
  type VerifyInput = (file?: string, interactive?: boolean) => Promise<Settings>;
  async function startRun(input: Start | Submit, verify?: VerifyInput): Promise<Submission> {
    const options = await settings.get();
    const automatic = "attachments" in input;
    const docs = automatic && input.docs === true;
    const target = await resolveCheckout(input.threadId, options);
    const workingTree = options.workingTree === true || target.plainFolder === true;
    const configuredPatchOnly = options.patchOnly === true;
    const patchOnly = configuredPatchOnly || input.patchOnce === true;
    if (!automatic && workingTree) refuse("preparation");
    const requestedFolder = automatic && (input.workingTree === true || (verify !== undefined && target.plainFolder === true));
    if ((input.patchOnly === true) !== configuredPatchOnly || (automatic && requestedFolder !== workingTree)) refuse("binding");
    if (automatic && input.projectId !== target.projectId) refuse("binding");
    const preparationId = automatic ? null : input.preparationId;
    const diagnostic = automatic && input.diagnostic === true ? 1 : 0;
    // Historical "" and "worktree" runs only published a patch.
    const fingerprint = [docs && "docs", workingTree && "worktree", !patchOnly && "apply"].filter(Boolean).join(":");
    const existing = byRunId.get(input.requestId);
    if (existing) {
      if (!sameTarget(existing, target) || existing.repo !== target.repo || existing.preparationId !== preparationId ||
        existing.fingerprint !== fingerprint || (existing.diagnostic ?? 0) !== diagnostic) refuse("request_conflict");
      const submitted = existing.exitCode !== null || observedLaunch(await terminal(existing, existing.terminalId, runTitle).catch(() => null));
      checkSettings(options, await settings.get());
      return submitted ? "submitted" : "unknown";
    }
    if (automatic && !claimMaterialRequest(input)) return "unknown";
    const previous = perThread.get(input.threadId);
    if (previous && !canReplace(await inspectForAction(previous, target))) refuse("run_busy");
    const cli = await resolveBinary(options.binary);
    const { profile, recheck } = await bindProfile(options, target, cli);
    const storage = await privateStorage(target.repo);
    const preparations = join(storage, "preparations");
    if (!automatic) {
      const prepared = latestPreparation.get(input.threadId);
      if (!prepared || prepared.automatic || prepared.id !== preparationId || prepared.ready !== 1 ||
        prepared.patchOnly !== Number(configuredPatchOnly) || usedPreparation.get(prepared.id) ||
        !sameTarget(prepared, target) || prepared.repo !== target.repo || prepared.cli !== cli || prepared.profile !== profile) refuse("preparation");
      await assertPrivateDirectory(preparations);
      await assertPrivateDirectory(join(preparations, prepared.id));
    }
    const interactive = options.questionsVerified === true;
    await requirePrivateCli(cli, interactive ? "interactive" : "prepared", automatic ? { workingTree, docs } : undefined);
    const bundle = automatic && input.attachments.length ? await draftBundle(input, "") : undefined;
    const runs = await privateSubdirectory(storage, "runs");
    const { plainFolder: _, ...checkout } = target;
    const run: Run = { ...checkout, id: input.requestId, terminalId: terminalId(), cli, preparationId, diagnostic, fingerprint };
    if (!reserveRun(run, previous?.id)) refuse("preparation");
    launching.add(run.terminalId);
    let dispatched = false;
    try {
      changed(run.threadId);
      const parent = join(runs, run.id);
      await mkdir(parent, { mode: 0o700 });
      const dir = automatic ? parent : join(preparations, input.preparationId);
      if (automatic) {
        await writeFile(join(dir, "task.txt"), input.text || "Изучи приложенные материалы и выполни описанную в них задачу.", { flag: "wx", mode: 0o600 });
        if (bundle) await writeFile(join(dir, "bundle.json"), bundle, { flag: "wx", mode: 0o600 });
      }
      const latestOptions = await recheck(verify);
      if (interactive !== (latestOptions.questionsVerified === true)) refuse("privacy");
      if (!automatic && latestPreparation.get(input.threadId)?.id !== preparationId) refuse("preparation");
      const args = [cli, "run", "--quiet", `--repo=${run.repo}`, `--task=${join(dir, "task.txt")}`,
        `--config=${profile}`, automatic ? "--auto" : `--prepared=${join(dir, "prepared.json")}`, `--out=${join(parent, "out")}`];
      if (docs) args.push("--docs");
      if (automatic) args.push(workingTree ? "--worktree" : "--committed");
      if (patchOnly) args.push("--patch-only");
      if (interactive) args.push("--interactive");
      if (bundle) args.push(`--bundle=${join(dir, "bundle.json")}`);
      dispatched = true;
      return await launch(run, run.terminalId, runTitle, args) ? "submitted" : "unknown";
    } catch (error) {
      if (dispatched) return "unknown";
      abandonRun.run(run.id);
      return refusal(error instanceof NotSentError ? error.reason : "storage");
    } finally {
      launching.delete(run.terminalId);
      changed(run.threadId);
    }
  }

  function claimMaterialRequest(input: Draft | RunDraft): boolean {
    return reserveMaterialRequest.run(input.requestId).changes === 1;
  }
  async function draftBundle(input: Draft, body: string): Promise<string> {
    return makeBundle(body, input.attachments, input.projectId, path =>
      bb.sdk.projects.attachments.read({ projectId: input.projectId, path }));
  }
  async function boundRun(input: RunScope, current = true) {
    const target = await resolveCheckout(input.threadId);
    const run = current ? perThread.get(input.threadId) : byRunId.get(input.runId);
    if (!run || run.id !== input.runId || !sameTarget(run, target) || run.repo !== target.repo) refuse("binding");
    return { run, target };
  }
  async function activeBundleRun(input: RunDraft, operation: "bundle-amend" | "ask") {
    const options = await settings.get();
    if ((operation === "ask" ? options.questionsVerified : options.amendmentsVerified) !== true) refuse("privacy");
    const { run, target } = await boundRun(input);
    if (!target.projectId || target.projectId !== input.projectId) refuse("binding");
    const state = await inspectForAction(run, target);
    if (state.phase !== "running" || launching.has(run.terminalId)) refuse("not_running");
    if (await resolveBinary(options.binary) !== run.cli) refuse("binary");
    const parent = join(await privateStorage(run.repo), "runs", run.id);
    const out = join(parent, "out");
    for (const dir of [join(parent, ".."), parent, out]) await assertPrivateDirectory(dir);
    return { run, target, parent, out, options };
  }
  async function confirmedResult(input: RunScope, current = false, detail?: ResultDetail) {
    const { run, target } = await boundRun(input, current);
    const captured: { journal?: Journal; parent?: string } = {};
    const state = await inspectForAction(run, target, (journal, parent) => { captured.journal = journal; captured.parent = parent; }, detail);
    const { journal, parent } = captured;
    if (!state.report || !parent || !journal?.evidence) refuse("result_unavailable");
    const latestOptions = await settings.get();
    await boundRun(input, current);
    return { run, parent, evidence: journal.evidence, amendments: journal.amendmentRecords ?? [], latestOptions,
      runReport: journal.runReport, verifiedPatch: journal.verifiedPatch };
  }
  async function readReportNote(run: Run, parent: string, proof: AmendmentRecord): Promise<ReportNote> {
    const origin = byAmendmentId.get(run.id, proof.id);
    const unavailable = { state: "unavailable" } as const;
    if (!origin || origin.receipt === "not_sent") return unavailable;
    for (const [extension, limit] of [["json", 12 * 1024 * 1024], ["txt", 4096]] as const) {
      try {
        const bytes = await readBounded(join(parent, `amend-${proof.id}.${extension}`), limit, true, true);
        let body = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
        if (extension === "json") {
          const parsed: unknown = JSON.parse(body);
          if (!record(parsed) || !shape(parsed, "version text files") || parsed.version !== 1 || typeof parsed.text !== "string") return unavailable;
          body = parsed.text;
        }
        if (!body.trim()) return { state: "empty" };
        return text(body, 65536) ? { state: "text", text: body } : unavailable;
      } catch (error) { if (!isMissing(error)) return unavailable; }
    }
    return unavailable;
  }
  async function readScreenshots(parent: string, expected: Screenshot[]): Promise<RunScreenshots> {
    const screenshots: RunScreenshots["screenshots"] = [];
    for (const item of expected) {
      try {
        const file = join(parent, "out", item.path);
        if (await realpath(file) !== file) continue;
        const bytes = await readBounded(file, item.size, false, true);
        const signature = item.mime === "image/png" ? "89504e470d0a1a0a" : "ffd8ff";
        if (bytes.length !== item.size || !bytes.subarray(0, 8).toString("hex").startsWith(signature)) continue;
        screenshots.push({ mime: item.mime, data: bytes.toString("base64") });
      } catch { continue; }
    }
    return { screenshots, unavailableScreenshots: expected.length - screenshots.length };
  }
  const operations = (verify?: VerifyInput, messageKey?: string): PluginRpcHandlers<typeof rpcContract> => ({
    async status({ threadId, requestId }) {
      const run = requestId ? byRunId.get(requestId) : perThread.get(threadId);
      return run?.threadId === threadId ? inspectRun(run, undefined, undefined, "summary") : null;
    },
    inspect: ({ threadId }) => preflight(async () => {
      const options = await settings.get();
      const target = await resolveCheckout(threadId, options);
      const run = perThread.get(threadId);
      const view = run ? await inspectRun(run, target, undefined, "summary") : null;
      return { environmentId: target.environmentId, repo: target.repo, sentinelOnly: !options.amendmentsVerified, view, ...launchOptions(options, target) };
    }),
    prepare: input => preflight(() => prepareRun(input)),
    start: input => preflight(() => startRun(input)),
    submit: input => preflight(() => startRun(input, verify)),
    result: input => preflight(async () => {
      const { evidence, parent } = await confirmedResult(input);
      const { screenshots, ...report } = evidence;
      return { path: join(parent, "out", "result.patch"), report, ...await readScreenshots(parent, screenshots) };
    }),
    runScreenshots: input => preflight(async () => {
      const { evidence, parent } = await confirmedResult(input, true);
      const screenshots = await readScreenshots(parent, evidence.screenshots);
      await boundRun(input);
      return screenshots;
    }),
    runReport: input => preflight(async () => {
      const { runReport } = await confirmedResult(input, true, "report");
      if (!runReport) refuse("result_unavailable");
      return runReport;
    }),
    downloadPatch: input => preflight(async () => {
      const { verifiedPatch } = await confirmedResult(input, true, "patch");
      if (!verifiedPatch) refuse("result_unavailable");
      return { data: verifiedPatch.toString("base64") };
    }),
    reportNotes: input => preflight(async () => {
      const options = await settings.get();
      if (options.amendmentsVerified !== true) refuse("privacy");
      const { run, parent, amendments, latestOptions } = await confirmedResult(input, true);
      if (latestOptions.amendmentsVerified !== true) refuse("privacy");
      const reports = amendments.filter(proof => proof.report);
      const page = reports.slice(input.offset, input.offset + notesPageSize);
      const notes = [];
      for (const proof of page) notes.push(await readReportNote(run, parent, proof));
      const fresh = await settings.get();
      if (fresh.amendmentsVerified !== true) refuse("privacy");
      await boundRun(input);
      return { notes, next: input.offset + page.length < reports.length ? input.offset + page.length : null };
    }),
    analytics: ({ threadId }) => preflight(async () => {
      const target = await resolveCheckout(threadId);
      const rows = recentRuns.all(target.threadId, target.environmentId, target.hostId, target.cwd, target.repo);
      const rates = { sampled: rows.length, assessed: 0, withoutRework: 0, withoutTechnicalFailure: 0, reliability: emptyReliability() };
      async function inspectHistory(run: RunRow) {
        let journal: Journal | undefined;
        const state = await inspectRun(run, target, value => { journal = value; }, "history").catch(() => null);
        return { run, state, journal };
      }
      // Bound concurrent patch verification and retain newest-first ordering.
      for (let i = 0; i < rows.length; i += 3) {
        const batch = await Promise.all(rows.slice(i, i + 3).map(inspectHistory));
        for (const { run, state, journal } of batch) {
          const phase = state?.phase;
          const outcome = phase === "running" || phase === "starting" ? "running" :
            !state?.polling && (phase === "ready" || phase === "stopped") ? phase : "unknown";
          addReliability(rates.reliability, run.diagnostic, outcome, journal);
          if (!state?.analytics || state.polling ||
            !(phase === "ready" || phase === "stopped" ||
              (state.exitCode === 3 && journal?.result === "unknown" && phase !== "input_error"))) continue;
          rates.assessed++;
          if (!state.analytics.reworked) rates.withoutRework++;
          if (!state.analytics.technicalFailure) rates.withoutTechnicalFailure++;
        }
      }
      return rates;
    }),
    question: input => preflight(async () => (await pendingQuestion(input)).question),
    answer: input => preflight(async () => {
      const { run } = await pendingQuestion(input);
      if (await resolveBinary((await settings.get()).binary) !== run.cli) refuse("binary");
      await requirePrivateCli(run.cli, "answer");
      const fresh = await pendingQuestion(input);
      const choiceId = "choiceId" in input.response ? input.response.choiceId : undefined;
      if (choiceId && !fresh.question.choices.some(item => item.id === choiceId)) {
        refuse("question_closed");
      }
      const { parent } = fresh;
      const file = join(parent, `answer-${input.questionId}.json`);
      try { await writeFile(file, JSON.stringify(input.response), { flag: "wx", mode: 0o600 }); }
      catch { return "unknown"; }
      await verify?.(file);
      try {
        await cliHelp(run.cli, ["answer", `--out=${join(parent, "out")}`, `--id=${input.questionId}`, `--file=${file}`],
          { timeout: 5000, killSignal: "SIGKILL", maxBuffer: 4096 });
        return "accepted";
      } catch (error) { return record(error) && error.code === 2 ? "refused" : "unknown"; }
      finally { changed(run.threadId); }
    }),
    amendReceipt: input => preflight(async () => {
      const { run } = await boundRun(input, false);
      return materialReceipt(run, byAmendmentId.get(run.id, input.requestId));
    }),
    amendBundle: input => preflight(async () => {
      const options = await settings.get();
      if (options.amendmentsVerified !== true) refuse("privacy");
      const { run, target } = await boundRun(input);
      if (!target.projectId || input.projectId !== target.projectId) refuse("binding");
      if (!claimMaterialRequest(input)) {
        return materialReceipt(run, byAmendmentId.get(run.id, input.requestId));
      }
      await activeBundleRun(input, "bundle-amend");
      await requirePrivateCli(run.cli, "bundle-amend");
      const bundle = await draftBundle(input, input.text);
      const { parent, out } = await activeBundleRun(input, "bundle-amend");
      const amendment = await dispatchAmendment(run, input.requestId, parent, out, { bundle, verify, messageKey });
      return amendment ? materialReceipt(run, amendment) : refusal("amend_file");
    }),
    ask: input => preflight(async () => {
      const { run, target, options } = await activeBundleRun(input, "ask");
      if (!claimMaterialRequest(input)) return "unknown";
      await requirePrivateCli(run.cli, "ask");
      const { profile, recheck } = await bindProfile(options, target, run.cli);
      const bundle = await draftBundle(input, input.text);
      const { parent, out } = await activeBundleRun(input, "ask");
      const file = join(parent, `ask-${input.requestId}.json`);
      await writeFile(file, bundle, { flag: "wx", mode: 0o600 });
      try { if ((await recheck(verify)).questionsVerified !== true) refuse("privacy"); }
      catch (error) { await unlink(file); throw error; }
      try {
        const { stdout } = await cliHelp(run.cli, ["ask", `--out=${out}`, `--id=${input.requestId}`, `--bundle=${file}`, `--config=${profile}`],
          { timeout: 120_000, killSignal: "SIGKILL", maxBuffer: 128 * 1024, encoding: "buffer" });
        const value: unknown = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(stdout));
        return askAnswer(value) && value.id === input.requestId && (await settings.get()).questionsVerified === true ? value : "unknown";
      } catch (error) { return record(error) && error.code === 2 ? "refused" : "unknown"; }
    }),
    amend: input => preflight(async () => {
      let opts: Settings;
      let target: Checkout;
      let run: RunRow;
      let existing: Amendment | undefined;
      try {
        opts = await settings.get();
        target = await resolveCheckout(input.threadId, opts);
        const current = perThread.get(input.threadId);
        if (!current || current.id !== input.runId || !sameTarget(current, target) || current.repo !== target.repo) refuse("binding");
        run = current;
        existing = byAmendmentId.get(run.id, input.id);
      } catch (error) {
        if (error instanceof NotSentError) throw error;
        return "unknown";
      }
      if (existing) return textAmendmentReceipt(run, existing);
      if (input.sentinel === opts.amendmentsVerified) refuse("privacy");
      const state = await inspectForAction(run, target);
      if (state.phase !== "running" || launching.has(run.terminalId)) refuse("not_running");
      if (state.receipt !== null && state.receipt !== "not_sent") refuse("amend_busy");
      const parent = pathsFor(run.id);
      const out = join(parent, "out");
      await assertPrivateDirectory(join(parent, ".."));
      await assertPrivateDirectory(parent);
      await assertPrivateDirectory(out);
      const latestOptions = await settings.get();
      const fresh = await resolveCheckout(input.threadId, latestOptions);
      if (!sameTarget(run, fresh) || fresh.repo !== run.repo) refuse("binding");
      if (input.sentinel === latestOptions.amendmentsVerified) refuse("privacy");
      if (await resolveBinary(latestOptions.binary) !== run.cli) refuse("binary");
      await requirePrivateCli(run.cli, "amend");
      const amendment = await dispatchAmendment(run, input.id, parent, out, { text: input.text });
      return amendment ? textAmendmentReceipt(run, amendment) : refusal("amend_file");
    }),
  });
  async function textAmendmentReceipt(run: Run, amendment: Amendment) {
    const status = await receipt(run, amendment).catch(() => "unknown" as const);
    return status === "not_sent" ? refusal("amend_file") : status;
  }
  async function dispatchAmendment(run: Run, id: string, parent: string, out: string,
    input: { text: string } | { bundle: string; verify?: VerifyInput; messageKey?: string }): Promise<Amendment | null> {
    const bundle = "bundle" in input;
    const amendment: Amendment = { runId: run.id, id, terminalId: terminalId(), receipt: "pending" };
    if (!reserveAmendment(run.threadId, amendment, bundle, bundle ? input.messageKey : undefined)) refuse("amend_busy");
    launching.add(amendment.terminalId);
    try {
      const file = join(parent, `amend-${id}.${bundle ? "json" : "txt"}`);
      try { await writeFile(file, bundle ? input.bundle : input.text, { flag: "wx", mode: 0o600 }); }
      catch { persistReceipt.run("not_sent", run.id, id); return null; }
      if (bundle) {
        try { await input.verify?.(file); }
        catch (error) { persistReceipt.run("not_sent", run.id, id); throw error; }
      }
      await launch(run, amendment.terminalId, amendTitle, [run.cli, "amend", `--out=${out}`, `--id=${id}`,
        `--${bundle ? "bundle" : "file"}=${file}`]);
      return amendment;
    } finally {
      launching.delete(amendment.terminalId);
      changed(run.threadId);
    }
  }
  const handlers = operations();
  bb.rpc.register(rpcContract, handlers);
  bb.cli.register({
    name: "flow", summary: "Flow по явному запросу пользователя текущего Pi-треда", commands,
    async run(argv, ctx) {
      const fail = (reason: string) => ({ exitCode: 1, stderr: reason });
      const output = (data: unknown) => ({ exitCode: 0, stdout: JSON.stringify(data) + "\n" });
      const args = chatArgs(argv);
      const { threadId: thread, projectId, signal } = ctx;
      if (!args || !thread || !threadId.test(thread) || !projectId ||
        (args.runId !== undefined && !uuid(args.runId)) || (args.questionId !== undefined && !safeId(args.questionId))) {
        return fail("Проверьте команду и контекст текущего Pi-треда");
      }
      const { action, messageSeq, runId, questionId } = args;
      const messageKey = thread + ":" + messageSeq;
      const receiptWarning = " Доставка не подтверждена. Не повторяйте отправку.";
      const warning = action === "active" && Number.isSafeInteger(messageSeq) ? receiptWarning : "";
      let readStage = "проверка репозитория";
      try {
        if (action === "active" || action === "report") {
          const target = await resolveCheckout(thread, undefined, true);
          if (target.projectId !== projectId) return fail("Проект треда изменился." + warning);
          if (action === "active" && Number.isSafeInteger(messageSeq)) {
            readStage = "проверка разрешений";
            const item = byMessage.get(messageKey);
            const run = item && byRunId.get(item.runId);
            if (!item || !run || !sameTarget(run, target) || run.repo !== target.repo || run.projectId !== projectId ||
              !(await settings.get()).amendmentsVerified) return fail("Квитанция сообщения недоступна." + receiptWarning);
            readStage = "чтение квитанции";
            const confirmation = await receipt(run, item);
            readStage = "проверка разрешений";
            if ((await settings.get()).amendmentsVerified !== true || signal?.aborted) return fail("Квитанция сообщения недоступна." + receiptWarning);
            return output({ messageSeq, runId: run.id, receiptRequestId: item.id, receipt: confirmation });
          }
          if (action === "report" && runId) {
            const result = await handlers.result({ threadId: thread, runId });
            if (notSent(result)) return output(result);
            return output({ ...result, screenshots: result.screenshots.length,
              summary: result.report.projectApplied ? "Изменения применены к проекту." : "Патч не применён." });
          }
          readStage = "проверка запуска";
          const current = perThread.get(thread);
          const state = current && await inspectRun(current, target);
          const pending = state?.questionId && await handlers.question({ threadId: thread, runId: state.runId, questionId: state.questionId });
          readStage = "чтение сообщения";
          const input = await chatInput(bb, thread, projectId, signal);
          readStage = "проверка разрешений";
          const permissions = await settings.get();
          if (signal?.aborted) return fail("Запрос отменён.");
          return output({ messageSeq: input?.messageSeq ?? null, runId: state?.runId ?? null, phase: state?.phase ?? null,
            patchOnly: permissions.patchOnly === true,
            issue: state?.blocked ?? state?.issue ?? null, receipt: permissions.amendmentsVerified === true ? state?.receipt ?? null : null, revision: state?.revision ?? null,
            stopReason: state?.analytics?.stopReason ?? null, question: permissions.questionsVerified === true && question(pending) ? pending : null });
        }
        const mode = action === "start" ? launchOptions(await settings.get()) : {};
        const source = await chatInput(bb, thread, projectId, signal);
        if (!source || source.messageSeq !== messageSeq) return fail("Не удалось однозначно определить текущее сообщение. Отправьте его отдельно с файлами, загруженными через BB");
        const input = { threadId: thread, projectId, requestId: randomUUID(), text: source.text, attachments: source.attachments };
        if (!draft(input)) return fail("Проверьте размер текста и вложения");
        const response = { text: input.text };
        if (action === "answer" && (input.attachments.length || !answerResponse(response))) return fail("Отправьте только текст без вложений. Проверьте, что ответ укладывается в лимит");
        const verify: VerifyInput = async (file, interactive = true) => {
          try {
            const fresh = await chatInput(bb, thread, projectId, signal, messageSeq).catch(() => null);
            if (!fresh || fresh.turnId !== source.turnId || fresh.text !== source.text ||
              JSON.stringify(fresh.attachments) !== JSON.stringify(source.attachments)) refuse("binding");
            const permissions = await settings.get();
            if (signal?.aborted) refuse("binding");
            if (action === "amend" ? permissions.amendmentsVerified !== true :
              interactive !== (permissions.questionsVerified === true)) refuse("privacy");
            return permissions;
          } catch (error) {
            if (file) await unlink(file);
            throw error;
          }
        };
        if (signal?.aborted || !reserveMaterialRequest.run(messageKey).changes) return fail("Сообщение уже использовано или запрос отменён. Не повторяйте отправку.");
        const ops = operations(verify, messageKey);
        if (action === "start") return output({ runId: input.requestId,
          result: await ops.submit({ ...input, ...mode, ...(args.patchOnce ? { patchOnce: true } : {}) }) });
        if (!runId) return fail("Укажите идентификатор запуска");
        const scope = { threadId: thread, runId };
        if (action === "answer" && questionId) return output({ runId, result: await ops.answer({ ...scope, questionId, response }) });
        const result = await (action === "amend" ? ops.amendBundle : ops.ask)({ ...input, runId });
        return output({ runId, result });
      } catch (error) {
        if (action !== "active") return fail("Исход Flow не подтверждён. Проверьте состояние без повторной отправки.");
        const reason = error instanceof NotSentError ? error.reason : readStage;
        return fail(`Не удалось прочитать состояние Flow: ${reason}.${warning}`);
      }
    },
  });
}
