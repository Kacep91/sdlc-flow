import { useCallback, useEffect, useId, useLayoutEffect, useRef, useState, useSyncExternalStore } from "react";
import {
  definePluginApp, useComposer,
  experimental_PluginRpcCallError, experimental_saveFile, experimental_usePluginId, useRealtime, useRealtimeConnectionState, useRpc, useSdk, useSettings,
} from "@get-bb/plugin-sdk/app";
import type { BundleDiagnostic, Inspection, Preparation, Question, RefusalReason, ReportNotes, rpcContract, RunRates, RunScreenshots, View } from "./server.js";
import { RunAnalytics, RunReliability } from "./RunAnalytics.js";
import type { Attempt, RunReportData } from "./journal.js";

const sentinelText = "Flow SDK privacy sentinel";
const labels = {
  explore: "Поиск файлов", plan: "План", plan_review: "Ревью плана", code: "Код", tests: "Написание тестов",
  checks: "Запуск проверок", replay: "Воспроизведение патча", mini_review: "Мини-ревью", review: "Приёмка", extra_review: "Дополнительное ревью",
  publish: "Публикация патча", apply: "Применение изменений", amend_analysis: "Анализ уточнения",
};
const stageKeys = Object.keys(labels) as Array<keyof typeof labels>;
const phaseLabels = {
  starting: "Запускается", running: "В работе", ready: "Патч готов", stopped: "Остановлен",
  input_error: "Не начался", unknown: "Исход неизвестен",
};
function phaseLabel(view: View) {
  return view.phase === "ready" && view.report?.projectApplied === true ? "Изменения применены" : phaseLabels[view.phase];
}
function hasPatch(view: View) {
  return Boolean(view.report) && (view.phase === "ready" ||
    (view.phase === "stopped" && view.analytics?.stopReason === "apply_conflict"));
}
const stateLabels = {
  running: "В работе", ok: "Готово", approve: "Принято", reject: "Не принято", red: "Проверка не прошла",
  question: "Нужен ответ", unknown: "Исход неизвестен", stopped: "Остановлено", cancelled: "Прервано",
};
const green = "text-emerald-700 dark:text-emerald-300";
const blue = "text-sky-700 dark:text-sky-300";
const amber = "text-amber-800 dark:text-amber-300";
const red = "text-red-700 dark:text-red-300";
const muted = "text-muted-foreground";
const phaseMarks = {
  starting: ["◌", blue], running: ["●", blue], ready: ["✓", green], stopped: ["■", amber],
  input_error: ["!", amber], unknown: ["?", amber],
};
const stageMarks = {
  running: ["●", blue, "в работе"], ok: ["✓", green, ""], approve: ["✓", green, ""], reject: ["×", red, "отказ"],
  red: ["×", red, "ошибка"], question: ["?", amber, "нужен ответ"], unknown: ["?", amber, "исход неизвестен"],
  stopped: ["■", amber, "остановлено"], cancelled: ["■", amber, "прервано"], waiting: ["○", muted, ""],
};
const protocolLabels = {
  json: "формат события", sequence: "порядок событий", retry: "недопустимый повтор",
  identity: "идентификатор модели", thinking: "уровень рассуждений модели", termination: "завершение потока", length: "достигнут лимит длины ответа",
};
const receiptLabels = {
  pending: "Ожидаем квитанцию", queued: "Уточнение принято в очередь", duplicate: "Это уточнение уже отправлено",
  invalid: "Flow не принял уточнение. Черновик сохранён. Проверьте вложения",
  closed: "Flow больше не принимает уточнения", slot_full: "Место для уточнения уже занято", id_conflict: "Для этого запроса уже указан другой текст",
  unknown: "Не удалось подтвердить квитанцию. Повторной отправки не будет",
  not_sent: "Не удалось подготовить приватный файл. Уточнение не отправлено",
};
const refusalLabels: Record<RefusalReason, string> = {
  thread: "Откройте тред с окружением в Pi, Codex, Claude Code или OMP",
  host: "Для запуска нужно готовое окружение BB на локальном Mac",
  repo_scan: "BB вернул неполный список репозиториев",
  repo_match: "Откройте корень Git-репозитория или включите в настройках Flow \"Использовать текущую папку окружения с незакоммиченными изменениями\" (workingTree)",
  binary: "В настройках Flow укажите абсолютный путь к исполняемому файлу sdlc. Проверьте права на запуск",
  cli_incompatible: "Не удалось проверить совместимость sdlc. В настройках Flow укажите путь к sdlc из той же версии проекта, что и плагин",
  profile: "Проверьте абсолютный путь к доверенному JSON-профилю вне проекта. Если поле пустое, профиль выбирает sdlc",
  storage: "Не удалось подготовить приватное хранилище Flow вне репозитория",
  binding: "Изменились окружение, папка проекта или настройки запуска. Сверьте их и проверьте состояние запуска",
  request_conflict: "Этот запрос уже связан с другим запуском",
  run_busy: "В этом треде Flow уже запущен или результат прошлого запуска неизвестен",
  privacy: "Режим проверки приватности изменился. Откройте Flow заново",
  not_running: "Не удалось подтвердить, что Flow сейчас принимает уточнения",
  amend_busy: "Для этого запуска уже отправляли уточнение. Проверьте квитанцию в карточке Flow",
  amend_file: "Не удалось подготовить приватный файл с уточнением",
  preparation: "Результат подготовки устарел или не подтверждён. Подготовьте задачу заново",
  question_closed: "Сейчас Flow не принимает ответ на этот вопрос",
  result_unavailable: "Не удалось подтвердить, что запуск завершился и патч готов",
  attachment_scope: "Вложение из другого проекта. Загрузите файл в этот проект и повторите отправку",
  attachment_missing: "Не удалось получить вложение целиком. Загрузите его заново",
  attachment_limit: "Можно отправить до 8 файлов общим размером до 8 МиБ. Уберите часть файлов или уменьшите их размер",
  local: "Не удалось подтвердить локальные настройки или состояние Flow",
};
const amendLabels = {
  queued: "Уточнение в очереди", analyzed: "Flow проанализировал уточнение", incompatible: "Уточнение выходит за рамки задачи",
  forwarded: "Flow включил уточнение в новую ревизию", applied: "Уточнение учтено в патче", not_applied: "Уточнение не применено",
  unknown: "Результат уточнения неизвестен",
};
type StopReason = NonNullable<NonNullable<View["analytics"]>["stopReason"]>;
const stopLabels: Record<StopReason, [reason: string, next: string]> = {
  subscription_routes_unavailable: ["Нет доступной модели для роли", "Проверьте лимиты подписок и резервные модели в профиле"],
  claude_process: ["Не удалось получить ответ Claude Code", "Проверьте доступность claude и модели из профиля"],
  claude_subscription_required: ["Для ревью нужна подписка Claude", "Войдите в Claude Code по подписке"],
  claude_event_protocol: ["Claude Code не подтвердил условия запуска", "Проверьте модель и версию Claude Code"],
  claude_image_attestation: ["Claude Code не подтвердил получение вложений", "Проверьте версию Claude Code и изображения"],
  claude_usage_credits_enabled: ["Claude Code перешёл на платное использование", "Проверьте лимиты подписки"],
  pi_process: ["Из-за технического сбоя не удалось назначить исполнителя для исправления проверки", "Проверьте, доступен ли Pi"],
  pi_event_protocol: ["Сбой протокола Pi", "Откройте диагностику запуска и проверьте версию Pi"],
  pi_assistant_response: ["Pi не вернул полный ответ", "Проверьте, доступна ли модель"],
  pi_role_schema: ["Ответ исполнителя не соответствует формату роли", "Найдите этап в истории запуска. В разделе roles профиля проверьте модель для этой роли"],
  cancelled: ["Запуск прерван", "Проверьте, на каком этапе остановилась работа"],
  check_failure: ["Не удалось выполнить проверку", "Проверьте окружение и сценарий проверок"],
  check_exit: ["Проверка вернула неожиданный код выхода", "Сверьте коды выхода команды со списком red_exit_codes в разделе checks профиля"],
  check_red: ["Проверка не прошла", "Уточните ожидаемое поведение и примеры для тестов"],
  mini_reject: ["Изменения не прошли мини-ревью", "Проверьте, хватит ли разрешённых правок в тестах"],
  plan_review_reject: ["План не прошёл ревью", "Уточните границы задачи и критерии приёмки"],
  review_reject: ["Изменения не прошли приёмку", "Уточните требования и ожидаемый результат"],
  plan_retry_limit: ["Flow исчерпал все попытки согласовать план", "Сузьте задачу и укажите основные файлы"],
  repair_limit: ["Flow исчерпал все попытки исправить ошибку", "Проверьте историю этапов и уточните требования"],
  repair_unchanged: ["Автор вернул файлы без изменений", "Проверьте причину отказа в истории этапов"],
  repair_unresolved: ["Проверка не прошла. Не удалось определить, кто должен исправить ошибку", "Уточните, что можно менять в коде и тестах"],
  repair_private_context: ["Советнику по RED недоступны приватные вопросы, ответы и уточнения", "Добавьте условия в задачу и повторите запуск без открытого вопроса"],
  repair_reviewer_missing: ["Для исправления после RED нужен ревьюер Astra", "Назначьте openai-codex/gpt-6.3-astra с уровнем medium на роль review. В старом профиле подойдёт mini_review или review. Запустите задачу заново"],
  discovery_scope: ["Не удалось выбрать файлы в пределах проекта", "Укажите основные файлы и границы задачи"],
  docs_plan: ["План документации не прошел проверку", "Проверьте число волн. Укажите каждую страницу в плане один раз"],
  docs_incomplete: ["Авторы вернули не все страницы документации", "Сверьте список страниц с планом и повторите запуск"],
  docs_draft: ["Черновик документации не прошел проверку текста", "Проверьте требования к страницам в задаче"],
  question_wait_disabled: ["Нужен ответ, но приватные вопросы выключены", "Добавьте решение в задачу"],
  question_repeated: ["Flow снова задал тот же вопрос", "Уточните решение в задаче"],
  question_expired: ["Срок ответа истёк", "Добавьте решение в задачу"],
  amendment_package: ["Flow не смог принять одно из дополнений целиком", "Проверьте список и размер вложений"],
  amendment_scope: ["Уточнение выходит за рамки задачи", "Укажите новые границы задачи"],
  amendment_unknown: ["Не удалось оценить, как уточнение повлияет на задачу", "Опишите, как оно меняет ожидаемый результат"],
  amendment_format: ["Flow повторно разобрал уточнение, но не смог его применить", "Добавьте уточнение в задачу"],
  bundle_limit: ["Задача и материалы вместе превышают лимит Flow", "Сузьте задачу или уменьшите размер вложений"],
  images_unsupported: ["Не удалось подтвердить, что модель поддерживает изображения", "Уберите изображения или выберите для роли explore модель с поддержкой изображений"],
  empty_patch: ["Патч пуст", "Уточните, что и в каких файлах нужно изменить"],
  source_changed: ["Исходные файлы изменились или стали недоступны", "Проверьте версию файлов и доступ к ним"],
  apply_conflict: ["Конфликт при применении патча", "Скачайте патч и сравните его с текущими файлами проекта"],
  apply_partial: ["Flow не смог полностью отменить изменения. Часть правок могла остаться в проекте", "Проверьте файлы проекта вручную и сравните их с версией до запуска"],
};
const preparationLabels = {
  "": "Готово к подтверждению", paths: "Проверьте пути в полях \"Чтение\", \"Запись кода\" и \"Запись тестов\"",
  scenario: "Выберите сценарий из доверенного каталога", limit: "Задача и материалы превышают лимит подготовки. Сузьте задачу или уменьшите размер вложений",
  bundle: "Не удалось безопасно разобрать материалы. Проверьте вложения и повторите отправку",
  check: "Недоступна доверенная проверка или её пробный запуск", incompatible: "Пробная проверка не прошла в песочнице. Flow не начал работу",
};
const issueLabels = {
  terminal: "Не удалось подтвердить, что процесс завершился", journal: "Не удалось прочитать журнал или подтвердить патч",
  limit: "Журнал или патч слишком велик для чтения", binding: "Не удалось подтвердить, к какому локальному окружению привязан тред",
  repo_scan: "BB вернул неполный список репозиториев. Снова проверяем состояние",
  input: "Flow завершился до первого этапа. Проверьте профиль, задачу и списки файлов",
  exit: "Процесс завершился, но результат Flow не подтверждён",
};
const bindingRefusals = ["binding", "repo_match", "thread", "host", "storage"] as const;
function isBindingRefusal(reason: string | null | undefined): reason is typeof bindingRefusals[number] {
  return bindingRefusals.some(refusal => refusal === reason);
}

type Composer = ReturnType<typeof useComposer>;
type Binding = { key: string; threadId: string; environmentId: string; projectId: string };
type StatusReader = (requestId?: string) => Promise<View | null>;
type AskResult = { runId: string; message?: string; shown?: true };
type StatusSnapshot = {
  owner?: string; view?: View | null; receivedAt?: number; epoch: number; changeVersion: number;
  visible: boolean; failed: boolean; ask?: AskResult; questionRevocation: number; amendmentRevocation: number;
  detail?: "ask" | "amend";
};
type StatusRead = { execute: (reader: StatusReader, epoch: number) => Promise<void>; reject: () => void };
const initialStatus: StatusSnapshot = { visible: false, failed: false, epoch: 0, changeVersion: 0, questionRevocation: 0, amendmentRevocation: 0 };
const flowStatuses = new Map<string, FlowStatusStore>();

function flowBinding(composer: Composer, pluginId: string): Binding | null {
  const { scope } = composer;
  if (scope.kind !== "thread" || !scope.environmentId) return null;
  const { threadId, environmentId, projectId } = scope;
  return { key: JSON.stringify([pluginId, threadId, environmentId, projectId]), threadId, environmentId, projectId };
}

class FlowStatusStore {
  private snapshot = initialStatus;
  private listeners = new Set<() => void>();
  private readers = new Map<string, StatusReader>();
  private connected = false;
  private inFlight = false;
  private queued = false;
  private retryOnFailure = false;
  private timer?: ReturnType<typeof setTimeout>;
  private requests = new Map<string, StatusRead>();
  private confirmedStatus?: { view: View; changeVersion: number };
  private bindingRevision = 0;
  private questionsSetting?: boolean;
  private questionsDenied = false;
  private answered?: { runId: string; ids: Set<string> };
  private privateAmendment?: { runId: string; text: string; requestId?: string };
  private amendmentsSetting?: boolean;

  constructor(readonly binding: Binding) {}

  getSnapshot = () => this.snapshot;
  subscribe = (listener: () => void) => {
    this.listeners.add(listener);
    return () => { this.listeners.delete(listener); };
  };

  private publish(change: Partial<StatusSnapshot>) {
    this.snapshot = { ...this.snapshot, ...change };
    this.listeners.forEach(listener => listener());
  }

  attach(id: string, reader: StatusReader) {
    this.readers.set(id, reader);
    if (!this.snapshot.owner) this.publish({ owner: id });
    return () => {
      this.readers.delete(id);
      if (this.snapshot.owner === id) this.publish({ owner: this.readers.keys().next().value });
      if (this.readers.size) return;
      // A popup can replace another popup in the same commit.
      queueMicrotask(() => {
        if (this.readers.size) return;
        this.connected = false;
        this.answered = undefined;
        this.clearPrivateAmendment();
        this.publish({ ask: undefined, detail: undefined, view: undefined, receivedAt: undefined });
        this.invalidate();
        pendingStarts.delete(this.binding.key);
        pendingAmendments.delete(this.binding.key);
        this.discardUnused();
      });
    };
  }

  private discardUnused() {
    if (!this.readers.size && !this.inFlight && flowStatuses.get(this.binding.key) === this) flowStatuses.delete(this.binding.key);
  }

  private invalidate(failed = false, change?: Partial<StatusSnapshot>) {
    clearTimeout(this.timer);
    this.requests.forEach(request => request.reject());
    this.requests.clear();
    this.publish({ ...change, visible: false, failed, epoch: this.snapshot.epoch + 1 });
  }

  setConnection(id: string, connected: boolean) {
    if (this.snapshot.owner !== id || this.connected === connected) return;
    this.connected = connected;
    this.reconfirm();
  }

  visibilityChanged = () => this.reconfirm();

  setQuestionsSetting(setting: boolean | undefined) {
    if (this.questionsSetting === setting) return;
    this.questionsSetting = setting;
    if (setting === false) this.revokeQuestions();
    else {
      if (setting === true) this.questionsDenied = false;
      this.reconfirm();
    }
  }

  openDetail = (detail?: "ask" | "amend") => this.publish({ detail });

  changed(id: string) {
    if (this.snapshot.owner !== id) return;
    this.requireFreshStatus();
  }

  requireFreshStatus = () => {
    this.publish({ changeVersion: this.snapshot.changeVersion + 1 });
    this.refresh();
  };

  refresh = () => this.enqueue(true);
  reconfirm = () => {
    this.invalidate();
    this.refresh();
  };

  checkRequest = async (requestId: string) => {
    const { view, bindingVersion } = await this.read(`status/${requestId}`, async reader => ({
      bindingVersion: this.bindingRevision, view: await reader(requestId),
    }));
    if (isBindingRefusal(view?.issue) || view?.issue === "repo_scan") this.handleBindingRefusal(view.issue, bindingVersion, view.runId);
    return view;
  };

  read<T>(key: string, operation: (reader: StatusReader) => Promise<T>) {
    return new Promise<T>((resolve, reject) => {
      const unavailable = () => reject(new Error("Состояние Flow не подтверждено."));
      if (!this.snapshot.owner || !this.connected || document.visibilityState === "hidden" || this.requests.has(key)) {
        unavailable();
        return;
      }
      this.requests.set(key, {
        reject: unavailable,
        execute: async (reader, epoch) => {
          const result = await operation(reader);
          if (this.snapshot.epoch === epoch) resolve(result);
          else unavailable();
        },
      });
      void this.load();
    });
  }

  private isAvailable() {
    return this.connected && document.visibilityState !== "hidden";
  }

  private enqueue(retry: boolean) {
    this.queued = true;
    this.retryOnFailure ||= retry;
    void this.load();
  }

  private async load() {
    const owner = this.snapshot.owner;
    const reader = owner && this.readers.get(owner);
    if (!reader || !this.isAvailable() || this.inFlight) return;
    const requestId = this.requests.keys().next().value;
    if (!requestId && !this.queued) return;
    const request = requestId ? this.requests.get(requestId) : undefined;
    clearTimeout(this.timer);
    this.inFlight = true;
    const retryOnFailure = this.retryOnFailure;
    if (!request) { this.queued = false; this.retryOnFailure = false; }
    const { epoch, questionRevocation, changeVersion: version } = this.snapshot;
    const observed = pendingAmendments.get(this.binding.key);
    let retry = false;
    try {
      if (request) { await request.execute(reader, epoch); return; }
      const result = await reader();
      if (!this.readers.size) return;
      const stale = this.snapshot.epoch !== epoch || this.snapshot.changeVersion !== version;
      if (stale || !observeAmendmentRun(this.binding.key, result?.runId ?? null, observed)) {
        if (result?.questionsEnabled === false) this.revokeQuestions(questionRevocation, result.runId);
        retry = !stale;
        return;
      }
      const revoked = result?.questionsEnabled === false ? this.denyQuestions() : undefined;
      if (result?.questionsEnabled === true && this.questionsSetting !== false) this.questionsDenied = false;
      const view = result && { ...result, ...(this.questionsSetting === false || this.questionsDenied
        ? { questionId: null, questionUnavailable: undefined, questionsEnabled: false } : {}) };
      const lostBinding = isBindingRefusal(view?.issue);
      if (!lostBinding && this.answered && view?.runId !== this.answered.runId) this.answered = undefined;
      const bindingChange = lostBinding ? this.clearBinding() : this.snapshot.view && view?.runId !== this.snapshot.view.runId
        ? this.clearBinding(view?.runId) : undefined;
      if (!bindingChange && view?.issue !== "repo_scan" && view?.receiptRequestId && acceptedReceipt(view.receipt)) {
        this.clearPrivateAmendment(view.runId, view.receiptRequestId);
      }
      const ask = this.snapshot.ask;
      this.confirmedStatus = view ? { view, changeVersion: version } : undefined;
      this.publish({ view, visible: true, failed: false, receivedAt: performance.now(),
        ask: ask && view?.runId === ask.runId && view.questionsEnabled !== false ? ask : undefined, ...revoked, ...bindingChange });
    } catch {
      if (request) request.reject();
      else if (this.snapshot.epoch === epoch) {
        this.invalidate(true);
        retry = retryOnFailure;
      }
    } finally {
      if (requestId && this.requests.get(requestId) === request) this.requests.delete(requestId);
      this.inFlight = false;
      if (!this.readers.size) this.discardUnused();
      else if (this.queued || this.requests.size) void this.load();
      else if (this.isAvailable() && (retry || this.snapshot.view?.polling)) {
        this.timer = setTimeout(() => this.enqueue(false), 2500);
      }
    }
  }

  bindingVersion() { return this.bindingRevision; }

  isCurrentStatus(view: View) {
    return this.isAvailable() && this.snapshot.visible && this.snapshot.view === view &&
      this.confirmedStatus?.view === view && this.confirmedStatus.changeVersion === this.snapshot.changeVersion;
  }

  private clearBinding(nextRunId?: string) {
    this.bindingRevision++;
    const key = this.binding.key;
    if (pendingStarts.get(key)?.id !== nextRunId) pendingStarts.delete(key);
    if (nextRunId === undefined) pendingAmendments.delete(key);
    this.revokePrivateAmendment(this.privateAmendmentVersion());
    return { ask: undefined, questionRevocation: this.snapshot.questionRevocation + 1 };
  }

  handleBindingRefusal(reason: RefusalReason, bindingVersion: number, runId?: string) {
    const { view, epoch } = this.snapshot;
    if (!this.readers.size || bindingVersion !== this.bindingRevision || (runId !== undefined && view?.runId !== runId)) return;
    if (isBindingRefusal(reason)) this.invalidate(false, this.clearBinding());
    else if (reason === "repo_scan" && view && view.issue !== "repo_scan" && !isBindingRefusal(view.issue)) {
      this.publish({ view: { runId: view.runId, revision: view.revision, phase: "unknown", issue: "repo_scan", polling: true,
        active: 0, steps: [], timing: null, lastRed: null, protocol: null, amendment: null, reportOnly: false, analytics: null,
        report: null, liveElapsedMs: null, receipt: null, receiptRequestId: null, questionId: null, exitCode: null }, epoch: epoch + 1 });
      if (!this.inFlight) {
        clearTimeout(this.timer);
        this.timer = setTimeout(() => this.enqueue(false), 2500);
      }
    }
  }

  canBeginAsk(runId: string) {
    return this.canAsk(runId) && (!this.snapshot.ask || this.snapshot.ask.shown === true);
  }

  beginAsk(runId: string) {
    if (!this.canBeginAsk(runId)) return;
    const ask = { runId };
    this.publish({ ask });
    return ask;
  }

  finishAsk(ask: AskResult, message: string) {
    if (this.snapshot.ask !== ask) return;
    this.publish({ ask: { runId: ask.runId, message } });
    this.refresh();
  }

  markAskShown(ask: AskResult) {
    const { view } = this.snapshot;
    if (this.snapshot.ask !== ask || ask.message === undefined || ask.shown ||
      view?.runId !== ask.runId || !this.isCurrentStatus(view) || view.phase === "unknown" || view.questionsEnabled === false) return;
    this.publish({ ask: { ...ask, shown: true } });
  }

  private denyQuestions() {
    const questionRevocation = this.snapshot.questionRevocation + (this.questionsDenied ? 0 : 1);
    this.questionsDenied = true;
    return { questionRevocation, ask: undefined };
  }

  revokeQuestions(revocation = this.snapshot.questionRevocation, runId?: string) {
    if (!this.readers.size || this.questionsDenied || revocation !== this.snapshot.questionRevocation ||
      (runId !== undefined && this.snapshot.view?.runId !== runId)) return;
    this.invalidate(false, this.denyQuestions());
    this.refresh();
  }

  canAnswer({ runId, questionId, revision }: QuestionTarget, epoch: number, questionRevocation: number) {
    return this.canAsk(runId) && this.snapshot.epoch === epoch && this.snapshot.questionRevocation === questionRevocation &&
      this.snapshot.view?.questionId === questionId && this.snapshot.view.revision === revision;
  }

  markQuestionUnavailable(target: QuestionTarget, epoch: number, questionRevocation: number) {
    const { view } = this.snapshot;
    if (!view || !this.canAnswer(target, epoch, questionRevocation)) return;
    this.publish({ view: { ...view, questionId: null, questionsEnabled: true, questionUnavailable: true }, epoch: epoch + 1 });
  }

  claimAnswer(target: QuestionTarget, epoch: number, questionRevocation: number) {
    const { runId, questionId } = target;
    if (!this.canAnswer(target, epoch, questionRevocation) || this.hasSentAnswer(runId, questionId)) return false;
    if (this.answered?.runId !== runId) this.answered = { runId, ids: new Set() };
    this.answered.ids.add(questionId);
    return true;
  }

  hasSentAnswer(runId: string, questionId: string) {
    return this.answered?.runId === runId && this.answered.ids.has(questionId);
  }

  canAsk(runId: string) {
    const { view } = this.snapshot;
    return view?.runId === runId && this.isCurrentStatus(view) && !this.questionsDenied && view.phase === "running" && view.questionsEnabled !== false;
  }

  setAmendmentsSetting(setting: boolean | undefined) {
    if (this.amendmentsSetting === setting) return;
    this.amendmentsSetting = setting;
    if (setting === false) this.revokePrivateAmendment(this.privateAmendmentVersion());
  }

  privateAmendmentVersion() { return this.snapshot.amendmentRevocation; }

  revokePrivateAmendment(version: number, runId?: string) {
    if (version !== this.privateAmendmentVersion() || (runId !== undefined && this.snapshot.view?.runId !== runId)) return false;
    this.clearPrivateAmendment(runId);
    this.publish({ amendmentRevocation: version + 1 });
    return true;
  }

  privateAmendmentText(runId: string) {
    return this.privateAmendment?.runId === runId ? this.privateAmendment.text : "";
  }

  editPrivateAmendment(runId: string, text: string) {
    const { visible, view } = this.snapshot;
    if (!visible || view?.runId !== runId || view.phase !== "running" || this.amendmentsSetting === false) return;
    this.privateAmendment = text ? { runId, text } : undefined;
    amendmentChanges.dispatchEvent(new Event("change"));
  }

  markPrivateAmendmentSent(runId: string, text: string, requestId: string) {
    const draft = this.privateAmendment;
    if (draft?.runId === runId && draft.text === text) draft.requestId = requestId;
  }

  clearPrivateAmendment(runId?: string, requestId?: string) {
    const draft = this.privateAmendment;
    if (!draft || (runId !== undefined && draft.runId !== runId) || (requestId !== undefined && draft.requestId !== requestId)) return;
    this.privateAmendment = undefined;
    amendmentChanges.dispatchEvent(new Event("change"));
  }
}

function FlowStatusEvents({ store, owner }: { store: FlowStatusStore; owner: string }) {
  const connection = useRealtimeConnectionState();
  const sdk = useSdk();
  const settings = useSettings().values;
  const questions = settings?.questionsVerified;
  const amendments = settings?.amendmentsVerified;
  useLayoutEffect(() => store.setQuestionsSetting(typeof questions === "boolean" ? questions : undefined), [questions, store]);
  useLayoutEffect(() => store.setAmendmentsSetting(typeof amendments === "boolean" ? amendments : undefined), [amendments, store]);
  const onChange = useCallback((payload: unknown) => {
    if (typeof payload === "object" && payload !== null && "threadId" in payload && payload.threadId === store.binding.threadId) store.changed(owner);
  }, [store, owner]);
  useRealtime("flow-changed", onChange);
  useEffect(() => sdk.subscribe?.({ event: "system:config-changed", callback: store.reconfirm }), [sdk, store]);
  useLayoutEffect(() => store.setConnection(owner, connection === "connected"), [connection, owner, store]);
  useEffect(() => {
    document.addEventListener("visibilitychange", store.visibilityChanged);
    return () => document.removeEventListener("visibilitychange", store.visibilityChanged);
  }, [store]);
  return null;
}

function useFlowStatus(binding: Binding) {
  const { call } = useRpc<typeof rpcContract>();
  const rpc = useRef(call);
  const id = useId();
  const [store, setStore] = useState<FlowStatusStore>();
  useLayoutEffect(() => { rpc.current = call; }, [call]);
  useLayoutEffect(() => {
    let current = flowStatuses.get(binding.key);
    if (!current) {
      current = new FlowStatusStore(binding);
      flowStatuses.set(binding.key, current);
    }
    setStore(current);
    return current.attach(id, requestId => rpc.current("status", { threadId: binding.threadId, ...(requestId ? { requestId } : {}) }));
  }, [binding.key, binding.threadId, id]);
  const scoped = store?.binding.key === binding.key ? store : undefined;
  const status = useSyncExternalStore(scoped?.subscribe ?? emptySubscription, scoped?.getSnapshot ?? getInitialStatus);
  return { ...status, store: scoped,
    events: scoped && status.owner === id ? <FlowStatusEvents store={scoped} owner={id} /> : null };
}
const emptySubscription = () => () => {};
const getInitialStatus = () => initialStatus;
const supportsFlow = (provider?: string | null) => ["pi", "codex", "claude-code", "acp-omp"].includes(provider ?? "");

function FlowBanner() {
  const composer = useComposer();
  const binding = flowBinding(composer, experimental_usePluginId());
  return binding && supportsFlow(composer.selection?.providerId) ? <FlowStatus key={binding.key} binding={binding} composer={composer} /> : null;
}

function FlowStatus({ binding, composer }: { binding: Binding; composer: Composer }) {
  const pluginId = experimental_usePluginId();
  const { view, visible, receivedAt, epoch, failed, store, events } = useFlowStatus(binding);
  useEffect(() => {
    if (visible && view && store) settleDrafts(store, composer, view, pluginId);
  }, [composer, visible, view, pluginId, store]);
  return <>{events}{(view || failed) && <section aria-label="Прогресс Flow" className="min-w-0 max-w-full space-y-2 rounded-lg border border-border bg-card px-3 py-2.5 text-sm leading-snug text-foreground [overflow-wrap:anywhere]">
    {visible && view && store ? <FlowProgress key={`${view.runId}/${view.revision}/${epoch}`} view={view} receivedAt={receivedAt}
      store={store} composer={composer} /> : <p className="text-muted-foreground" role="status">
      <strong className="text-foreground">Flow</strong> · ждём подтверждения статуса от BB{" "}
      <button className={primaryButton} type="button" onClick={store?.refresh}>Проверить состояние</button>
    </p>}
    {!visible && <details className="space-y-2 text-xs">
      <summary className={`w-fit cursor-pointer font-medium ${bannerFocus}`}>Детали запуска</summary>
      {store && <ThreadRunRates store={store} />}
    </details>}
  </section>}</>;
}

function RunNotice({ view, showPhase }: { view: View; showPhase?: boolean }) {
  const { phase, issue, blocked } = view;
  if (phase !== "unknown" && phase !== "stopped" && phase !== "input_error") return null;
  const code = view.analytics?.stopReason;
  const stop = code && Object.hasOwn(stopLabels, code) ? stopLabels[code] : undefined;
  const input = blocked && (blocked.issue === "bundle" ? bundleMessage(blocked) : autoIssues[blocked.issue]);
  const truncated = view.protocol?.kind === "length" && (!stop || code === "pi_event_protocol");
  const reason = input || (truncated && "Pi прервал ответ из-за ограничения длины") || stop?.[0] ||
    (issue && issueLabels[issue]) || (phase === "input_error" ? issueLabels.input :
      phase === "unknown" ? "BB не подтвердил результат" : "Причина остановки не указана");
  const checkFiles = code === "apply_partial" || view.steps.some(step => step.stage === "apply");
  const next = phase === "unknown"
    ? `${checkFiles ? stopLabels.apply_partial[1] : "Нажмите \"Проверить состояние\""}. Повторная отправка заблокирована`
    : blocked?.issue === "bundle" ? "Проверьте вложения в черновике"
    : stop?.[1] ?? (phase === "stopped" ? "Проверьте историю этапов и диагностику запуска" : null);
  return <div role="status" className="min-w-0 space-y-1 rounded-md bg-muted/60 px-2.5 py-2 text-xs">
    {showPhase && <p className={`font-semibold ${amber}`}>{phaseLabel(view)}</p>}
    <p className="font-medium">{reason}</p>
    {next && <p className={checkFiles ? "font-medium" : muted}>{next}</p>}
  </div>;
}

function attemptTitle({ docs, stage, check, tier }: Pick<Attempt, "docs" | "stage" | "check" | "tier">) {
  if (stage === "plan" && tier) return labels[stage] + " · " + tier;
  if (!docs) return labels[stage] + (check == null ? "" : ` №${check}`);
  return docs.phase === "navigation" ? "Документация · сборка навигации" :
    `Документация · волна ${docs.wave}/${docs.waves} · автор ${docs.writer}/${docs.writers}`;
}

const pendingAuthor = (view: View, step: Attempt) => view.questionId && step.state === "question" && step.docs?.pending;

function CurrentStage({ view, liveMs }: { view: View; liveMs: number | null }) {
  if (view.phase === "starting") return <p className={muted}>Ждём начала первого этапа</p>;
  if (view.phase !== "running") return null;
  if (view.questionUnavailable) return <p className={amber}>Вопрос Flow временно недоступен</p>;
  const running = view.steps.filter(step => step.revision === view.revision && !step.superseded &&
    (step.state === "running" || pendingAuthor(view, step)));
  if (!running.length) return view.questionId ? null : <p className={muted}>Ждём данные о текущем этапе</p>;
  return <div role="group" aria-label="Текущий этап Flow" className="flex flex-wrap gap-x-4 gap-y-1">
    {running.map(step => <p key={`${step.stage}/${step.check}/${step.attempt}`} className="flex flex-wrap items-baseline gap-x-1.5">
      <strong className="font-semibold">{attemptTitle(step)}</strong>
      {step.state === "question" && <span className={amber}>Нужен ответ</span>}
      {!step.docs && step.attempt > 1 && <span className="text-xs text-muted-foreground">попытка {step.attempt}</span>}
      {liveMs !== null && step.liveStartMs != null && <span className="text-xs tabular-nums text-muted-foreground">
        {durationLabel(null, liveMs - step.liveStartMs)}</span>}
    </p>)}
  </div>;
}

function FlowProgress({ view, receivedAt, store, composer }: {
  view: View; receivedAt: number | undefined; store: FlowStatusStore; composer: Composer;
}) {
  const liveElapsedMs = view.liveElapsedMs ?? null;
  const ticking = liveElapsedMs !== null;
  const [tick, setTick] = useState(0);
  useEffect(() => {
    if (!ticking) return;
    const timer = setInterval(() => {
      if (document.visibilityState !== "hidden") setTick(performance.now());
    }, 500);
    return () => clearInterval(timer);
  }, [ticking]);
  const liveMs = liveElapsedMs !== null && receivedAt !== undefined
    ? liveElapsedMs + Math.max(0, Math.floor(tick - receivedAt)) : null;
  const patchAvailable = hasPatch(view);
  const askResult = store.getSnapshot().ask;
  const runTime = view.timing?.elapsedMs ?? null;
  const wait = view.analytics?.waitMs ?? null;
  const timedWait = patchAvailable && runTime !== null && wait !== null && wait > 0 && wait <= runTime;
  const canAmend = useSettings().values?.amendmentsVerified !== false;
  const canAsk = view.questionsEnabled !== false;
  const questionId = view.phase === "running" && canAsk ? view.questionId : null;
  const answerSent = questionId && store.hasSentAnswer(view.runId, questionId);
  const canAnswer = questionId && !answerSent;
  const [marker, tone] = canAnswer ? ["?", amber] : phaseMarks[view.phase];
  const askReady = askResult?.message !== undefined && !askResult.shown;
  const needsCheck = view.questionUnavailable || answerSent || (!canAmend && !canAsk) || view.receipt === "unknown";
  const action = view.phase !== "running" ? null : canAnswer ? "answer" : askReady ? "open" :
    needsCheck ? "check" : canAmend ? "amend" : "ask";
  const { lastRed, protocol } = view;
  const coveredReceipt = (view.receipt === "queued" || view.receipt === "duplicate") &&
    view.amendmentRequestId != null && view.amendmentRequestId === view.receiptRequestId &&
    view.amendment !== null && view.amendment !== "queued" && view.amendment !== "unknown";
  function openDetails(detail: "ask" | "amend") {
    store.openDetail(detail);
    if (!composer.experimental_openPopup("flow")) store.openDetail();
  }
  return <>
    <header className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
      <p className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 font-semibold">
        <span>Flow</span>
        <span role="status" className={`rounded-md bg-muted px-1.5 py-0.5 text-xs ${tone}`}><span aria-hidden="true">{marker} </span>{canAnswer ? "Ждёт ответа" : phaseLabel(view)}</span>
        {!patchAvailable && view.revision > 1 && <span className="text-xs font-normal text-muted-foreground">рев. {view.revision}</span>}
      </p>
      {!patchAvailable && <p className="text-xs tabular-nums text-muted-foreground">{runTime !== null || liveMs !== null ?
        <>Всего <strong className="font-medium text-foreground">{durationLabel(runTime, liveMs)}</strong></> : "Время не измерено"}</p>}
    </header>
    <RunNotice view={view} />
    <CurrentStage view={view} liveMs={liveMs} />
    {answerSent && <p className="text-xs text-muted-foreground" role="status">Ответ уже отправляли. Ждём обновления статуса</p>}
    {patchAvailable && <PatchResult store={store} view={view}
      duration={timedWait ? `Работа ${elapsed(runTime - wait)} · ожидание ${elapsed(wait)}` : `Всего ${durationLabel(runTime, null)}`} />}
    {store.isCurrentStatus(view) && view.amendment && <p className="text-xs text-muted-foreground">{view.reportOnly && view.amendment === "applied"
      ? "Flow сохранил уточнение только в отчёте. Патч не изменился" : amendLabels[view.amendment]}</p>}
    {store.isCurrentStatus(view) && view.receipt && !coveredReceipt && <p className="text-xs text-muted-foreground" role="status">{receiptLabels[view.receipt]}</p>}
    <div className="flex flex-wrap gap-1.5 empty:hidden">
      {action === "answer" && <button className={primaryButton} type="button" aria-label="Ответить на вопрос Flow"
        onClick={() => composer.experimental_openPopup("flow-question")}>Ответить</button>}
      {(action === "check" || view.phase === "unknown" || view.phase === "starting") &&
        <button className={primaryButton} type="button" onClick={store.refresh}>Проверить состояние</button>}
      {(view.phase === "stopped" || view.phase === "input_error") && canStart(view) &&
        <button className={patchAvailable ? bannerButton : primaryButton} type="button" onClick={() => composer.experimental_openPopup("flow")}>Подготовить задачу</button>}
      {askResult && view.phase !== "unknown" && <button className={action === "open" ? primaryButton : bannerButton}
        type="button" onClick={() => composer.experimental_openPopup("flow-ask")}>{askResult.message === undefined ? "Готовим ответ" : "Открыть ответ"}</button>}
      {view.phase === "running" && <>
        <button className={action === "amend" ? primaryButton : bannerButton} type="button" onClick={() => openDetails("amend")}>Дополнить</button>
        {canAsk && <button className={action === "ask" ? primaryButton : bannerButton} type="button" onClick={() => openDetails("ask")}>Спросить</button>}
      </>}
    </div>
    {view.phase !== "ready" && (view.steps.length > 0 || view.phase === "starting") && <StageGroups view={view} />}
    <details className="space-y-2 border-t border-border pt-1.5 text-xs">
      <summary className={`w-fit cursor-pointer font-medium ${bannerFocus}`}>Детали запуска</summary>
      <details className="space-y-2">
        <summary className={`w-fit cursor-pointer font-medium ${bannerFocus}`}>История этапов</summary>
        <Timeline view={view} liveMs={liveMs} />
      </details>
      <details className="space-y-2">
        <summary className={`w-fit cursor-pointer font-medium ${bannerFocus}`}>Диагностика</summary>
        {lastRed && <p><strong className={red}>Последняя неудачная проверка: №{lastRed.check}</strong>
          <span className={muted}> · рев. {lastRed.revision}{lastRed.candidateAttempt !== null && `, кандидат ${lastRed.candidateAttempt}`}</span>
          {lastRed.repair && <> · На исправление: {lastRed.repair === "code" ? "автору кода" : "автору тестов"}</>}</p>}
        {protocol && <p className={amber}><strong>Сбой протокола Pi</strong>
          {" · "}{"source" in protocol ? "Выбор исполнителя" : labels[protocol.stage]}
          {protocol.kind && ` · ${protocolLabels[protocol.kind]}`}{protocol.line !== null && ` · событие №${protocol.line}`}</p>}
        <AnalyticsDetails view={view} />
      </details>
      <ThreadRunRates store={store} />
    </details>
  </>;
}

const stageGroups = [
  { name: "Поиск", stages: ["explore"] }, { name: "План", stages: ["plan", "plan_review"] },
  { name: "Разработка", stages: ["code", "tests"] }, { name: "Проверки", stages: ["checks", "replay"] },
  { name: "Приёмка", stages: ["mini_review", "review", "extra_review", "publish"] },
  { name: "Применение", stages: ["apply"] },
  { name: "Анализ уточнения", stages: ["amend_analysis"] },
] as const satisfies readonly { name: string; stages: readonly (keyof typeof labels)[] }[];

function StageGroups({ view }: { view: View }) {
  const active = view.phase === "running" || view.phase === "starting";
  const steps = view.steps.filter(step => !step.superseded && step.revision === view.revision);
  const docs = steps.some(step => step.docs);
  const inProgress = (state: keyof typeof stageMarks) => state === "running" || (state === "question" && Boolean(view.questionId));
  return <ul aria-label="Группы этапов Flow" className="flex flex-wrap items-center gap-x-1.5 gap-y-1 text-xs" style={unmarkedList}>
    {stageGroups.map(({ name, stages }) => {
      const entries = stages.map(stage => {
        const current = steps.filter(step => step.stage === stage);
        const latest = current.find(step => pendingAuthor(view, step)) ?? current.find(step => step.state === "running") ?? current.at(-1);
        const state: keyof typeof stageMarks = latest?.state === "running" && !active ? "unknown" : latest?.state ?? "waiting";
        return { stage, state };
      });
      if ((name === "Анализ уточнения" || name === "Применение") && entries.every(entry => entry.state === "waiting")) return null;
      const current = entries.filter(entry => active && inProgress(entry.state));
      const group = current[0] ?? entries.filter(entry => entry.state !== "waiting").at(-1);
      const [marker, tone] = stageMarks[group?.state ?? "waiting"];
      const development = name === "Разработка";
      const authors = development && group && (docs || view.phase === "stopped" ||
        steps.some(step => ["checks", "replay", "mini_review", "review", "extra_review", "publish", "apply"].includes(step.stage)))
        ? entries.filter(entry => entry.state !== "waiting") : entries;
      return <li key={name} aria-current={current.length ? "step" : undefined}
        className={`min-w-0 rounded-md px-1.5 py-1 ${current.length ? "bg-muted font-semibold" : group ? "font-medium" : muted}`}>
        {development ? <span className="sr-only">{name} </span> : <>
          <span className={tone} aria-hidden="true">{marker} </span>{name}
          <span className="sr-only"> · {group && group.state !== "waiting" ? stateLabels[group.state] : "Ожидает"}</span>
        </>}
        {development && authors.map(({ stage, state }, index) => {
          const [mark, tone] = stageMarks[state];
          return <span key={stage} className={`inline-block ${index ? "ml-2" : ""} ${tone}`}><span aria-hidden="true">{mark} </span>
            {stage === "tests" ? "Тесты" : docs ? "Документация" : labels[stage]}<span className="sr-only"> · {state === "waiting" ? "Ожидает" : stateLabels[state]}</span></span>;
        })}
      </li>;
    })}
  </ul>;
}

const seconds = new Intl.NumberFormat("ru-RU", { maximumFractionDigits: 3 });
const shortSeconds = new Intl.NumberFormat("ru-RU", { maximumFractionDigits: 1 });
function elapsed(ms: number, precision?: Intl.NumberFormat): string {
  if (ms < 1000) return `${ms} мс`;
  const displayMs = precision === shortSeconds ? Math.round(ms / 100) * 100 : ms;
  if (displayMs < 60_000) return `${(precision ?? seconds).format(displayMs / 1000)} с`;
  const remainder = displayMs % 60_000 / 1000;
  return `${Math.floor(displayMs / 60_000)} мин ${precision ? precision.format(remainder) : Math.floor(remainder)} с`;
}

function durationLabel(exact: number | null, estimate: number | null, precision?: Intl.NumberFormat): string {
  if (exact !== null) return elapsed(exact, precision);
  if (estimate === null) return "не измерено";
  if (precision) return `≈ ${elapsed(estimate, precision)}`;
  const wholeSeconds = Math.floor(estimate / 1000);
  return `≈ ${wholeSeconds === 0 ? "0 с" : elapsed(wholeSeconds * 1000)}`;
}

function TimingSummary({ timing }: Pick<View, "timing">) {
  if (!timing) return null;
  const { elapsedMs, startupMs, uncoveredMs, longest } = timing;
  return (
    <div className="text-muted-foreground">
      <p>Длительность запуска: {elapsedMs === null ? "не измерено" : elapsed(elapsedMs)}
        {startupMs !== null && ` · до первой записи в журнале: ${elapsed(startupMs)}`}
        {uncoveredMs !== null && ` · вне измеренных этапов: ${elapsed(uncoveredMs)}`}</p>
      {longest && <p>Самая долгая попытка по замерам: {attemptTitle(longest)}
        {` · ревизия ${longest.revision} · попытка ${longest.attempt} · ${elapsed(longest.durationMs)}`}</p>}
    </div>
  );
}

function ThreadRunRates({ store }: { store: FlowStatusStore }) {
  const { call } = useRpc<typeof rpcContract>();
  const [rates, setRates] = useState<RunRates>();
  const [message, setMessage] = useState<string>();
  const [busy, setBusy] = useState(false);
  async function loadRates() {
    const bindingVersion = store.bindingVersion();
    const runId = store.getSnapshot().view?.runId;
    setBusy(true);
    setRates(undefined);
    setMessage(undefined);
    try {
      const answer = await call("analytics", { threadId: store.binding.threadId });
      if ("reason" in answer) {
        store.handleBindingRefusal(answer.reason, bindingVersion, runId);
        setMessage(refusalLabels[answer.reason]);
      } else if (store.bindingVersion() === bindingVersion && store.getSnapshot().view?.issue !== "repo_scan") setRates(answer);
    } catch { setMessage("Не удалось прочитать сводку"); }
    finally { setBusy(false); }
  }
  return <>
    <button className={bannerButton} type="button" disabled={busy} onClick={() => void loadRates()}>{busy ? "Читаем…" : "Сводка по прогонам треда"}</button>
    {message && <p role="status">{message}</p>}
    {rates && <div className="space-y-2 text-xs">
      <p role="status">Проверено {rates.assessed} из {rates.sampled} последних запусков в этом окружении (до 20)</p>
      <p className="font-medium">Прежние доли по всей выборке</p>
      {rates.assessed > 0 ? <p>Без повторного планирования, исправлений или смены ревизии: {rates.withoutRework} из {rates.assessed}.
        Без технического сбоя: {rates.withoutTechnicalFailure} из {rates.assessed}.</p> : <p>Пока нет подтверждённых результатов, чтобы рассчитать доли</p>}
      <RunReliability data={rates.reliability} elapsed={elapsed} />
    </div>}
  </>;
}

function AnalyticsDetails({ view }: { view: View }) {
  const data = view.analytics;
  if (!data && !view.timing) return null;
  const formatBytes = (measurement: NonNullable<View["analytics"]>["input"], finished: number) =>
    `${measurement.bytes === null ? "нет данных" : `${measurement.bytes} Б`} (${measurement.measured} из ${finished} завершённых попыток)`;
  return <details className="space-y-2 text-xs">
    <summary className="w-fit cursor-pointer rounded font-medium text-muted-foreground focus-visible:outline focus-visible:outline-2 focus-visible:outline-ring">Аналитика Flow</summary>
    <p className="text-muted-foreground">Ревизия {view.revision} · исполнителей в работе: {view.active}</p>
    <TimingSummary timing={view.timing} />
    {data && <ul className="text-muted-foreground">
      <li>Запуски ролей: {data.roleAttempts} начато, {data.roleFinished} завершено</li>
      <li>Входные данные ролей: {formatBytes(data.input, data.roleFinished)}</li><li>Выходные данные ролей: {formatBytes(data.output, data.roleFinished)}</li>
      {data.waitMs !== 0 && <li>Ожидание решения: {data.waitMs === null ? "нет данных" : elapsed(data.waitMs)}</li>}
      <li>Уточнение {data.amended ? "принято" : "не принято"} · ответов: {data.answers ?? "нет данных"}</li>
      <li>Код выхода процесса: {view.exitCode ?? "не подтверждён"} · коды выхода по попыткам: {data.returns.length
        ? data.returns.map(({ code, count }) => `${code} × ${count}`).join(", ") : "нет данных"}</li>
      <li>Результаты попыток: {data.outcomes.length
        ? data.outcomes.map(({ state, count }) => `${stateLabels[state]} × ${count}`).join(", ") : "нет завершённых"}</li>
      <li className="break-words">Коды причин: {data.reasons.length
        ? data.reasons.map(({ code, count }) => `${code} × ${count}`).join(", ") : "нет данных"}
        {data.stopReason && Object.hasOwn(stopLabels, data.stopReason) && ` · остановка: ${data.stopReason}`}</li>
    </ul>}
  </details>;
}

const reportTargets = new Map<string, { runId: string; revision: number }>();
const unknownLineMetrics = { added: null, removed: null };

function PatchResult({ store, view, duration }: {
  store: FlowStatusStore; view: View; duration?: string;
}) {
  const composer = useComposer();
  const { call } = useRpc<typeof rpcContract>();
  const { threadId, key: bindingKey } = store.binding;
  const { runId, report: counters, revision } = view;
  const overview = counters?.overview;
  const [report, setReport] = useState<RunReportData>();
  const reportLoading = useRef(false);
  const [reportError, setReportError] = useState<string>();
  const [screenshots, setScreenshots] = useState<RunScreenshots>();
  const [loadingScreenshots, setLoadingScreenshots] = useState(false);
  const [downloading, setDownloading] = useState(false);
  const [message, setMessage] = useState<string>();
  const screenshotsId = useId();
  const mounted = useRef(false);
  useLayoutEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  function stillHasPatch(bindingVersion: number) {
    const current = store.getSnapshot().view;
    return mounted.current && store.bindingVersion() === bindingVersion && current?.phase === view.phase && hasPatch(current) &&
      current.runId === runId && current.revision === revision && store.isCurrentStatus(current);
  }

  function reject(reason: RefusalReason, bindingVersion: number, show: (text: string) => void) {
    if (isBindingRefusal(reason) || reason === "repo_scan") {
      store.handleBindingRefusal(reason, bindingVersion, runId);
      return;
    }
    if (!mounted.current || store.bindingVersion() !== bindingVersion) return;
    if (reason === "result_unavailable") {
      mounted.current = false;
      store.reconfirm();
    } else show(refusalLabels[reason]);
  }
  async function loadReport() {
    if (!mounted.current || reportLoading.current || report?.analytics.callsPartial === false) return;
    const bindingVersion = store.bindingVersion();
    reportLoading.current = true;
    setReportError(undefined);
    try {
      const answer = await call("runReport", { threadId, runId });
      if ("reason" in answer) reject(answer.reason, bindingVersion, setReportError);
      else if (!stillHasPatch(bindingVersion)) return;
      else if (answer.revision !== revision || (overview && answer.candidateAttempt !== overview.candidateAttempt)) {
        reject("result_unavailable", bindingVersion, setReportError);
      } else setReport(answer);
    } catch { if (mounted.current) setReportError("Не удалось подтвердить данные аналитики"); }
    finally { reportLoading.current = false; }
  }
  async function download() {
    if (!mounted.current || downloading) return;
    const bindingVersion = store.bindingVersion();
    setDownloading(true);
    setMessage(undefined);
    try {
      const answer = await call("downloadPatch", { threadId, runId });
      if ("reason" in answer) reject(answer.reason, bindingVersion, setMessage);
      else if (stillHasPatch(bindingVersion)) {
        const bytes = Uint8Array.from(window.atob(answer.data), char => char.charCodeAt(0));
        await experimental_saveFile({ fileName: "result.patch", blob: new Blob([bytes], { type: "text/x-diff" }) });
      }
    } catch { if (mounted.current) setMessage("Не удалось скачать патч"); }
    finally { if (mounted.current) setDownloading(false); }
  }
  async function revealScreenshots() {
    if (!mounted.current || loadingScreenshots) return;
    if (screenshots) { setScreenshots(undefined); return; }
    const bindingVersion = store.bindingVersion();
    setLoadingScreenshots(true);
    setMessage(undefined);
    try {
      const answer = await call("runScreenshots", { threadId, runId });
      if ("reason" in answer) reject(answer.reason, bindingVersion, setMessage);
      else if (!stillHasPatch(bindingVersion)) return;
      else if (answer.screenshots.length || answer.unavailableScreenshots) setScreenshots(answer);
      else setMessage("Снимки проверки больше недоступны");
    } catch { if (mounted.current) setMessage("Не удалось подтвердить снимки проверки"); }
    finally { if (mounted.current) setLoadingScreenshots(false); }
  }
  function showNotes() {
    if (!mounted.current) return;
    reportTargets.set(bindingKey, { runId, revision });
    if (!composer.experimental_openPopup("flow-report-notes")) {
      reportTargets.delete(bindingKey);
      setMessage("Не удалось открыть приватное окно с заметками");
    }
  }

  if (!store.isCurrentStatus(view)) return null;
  const accepted = overview?.candidateAttempt ?? report?.candidateAttempt;
  return <div className="min-w-0 space-y-2 text-xs">
    <div className="space-y-1 tabular-nums text-muted-foreground">
      <p>
        {accepted !== undefined && <><strong className="font-semibold text-foreground">Принята попытка №{accepted}</strong>
          {revision > 1 && ` (рев. ${revision})`}{" · "}</>}
        {counters?.projectApplied !== true && <strong className="text-foreground">Патч не применён. </strong>}Сохранен файл <code>result.patch</code>
      </p>
      {counters && <p className="flex flex-wrap gap-x-3 gap-y-1">
        <span>Файлов в патче: <strong className="text-foreground">{counters.changedFiles}</strong></span>
        {!counters.structureOnly && <span>Проверок пройдено: <strong className="text-foreground">{counters.passedChecks}</strong></span>}
        {counters.inputs > 0 && <span>Дополнений: <strong className="text-foreground">{counters.inputs}</strong></span>}
      </p>}
      {counters?.structureOnly && <p className={`font-medium ${amber}`}>Проверена только структура. Тесты проекта не запускались</p>}
      {duration && <p>{duration}</p>}
    </div>
    <div className="flex flex-wrap gap-1.5">
      <button type="button" className={primaryButton} disabled={downloading} onClick={() => void download()}>
        {downloading ? "Проверяем патч…" : "Скачать патч"}</button>
      {Boolean(overview?.screenshots) && <button type="button" className={bannerButton} aria-expanded={Boolean(screenshots)}
        aria-controls={screenshotsId} disabled={loadingScreenshots} onClick={() => void revealScreenshots()}>
        {loadingScreenshots ? "Проверяем снимки…" : screenshots ? "Скрыть снимки" : "Снимки проверки"}</button>}
      {Boolean(overview?.reportNotes ?? counters?.inputs) && <button type="button" className={bannerButton} onClick={showNotes}>Открыть заметки отчёта</button>}
    </div>
    {message && <p role="status">{message}</p>}
    {Boolean(overview?.screenshots) && <div id={screenshotsId} hidden={!screenshots} className="space-y-2">
      {screenshots?.screenshots.map((shot, index) => <img className="max-h-96 max-w-full rounded object-contain" key={index}
        alt={`Снимок доверенной проверки ${index + 1}`} src={`data:${shot.mime};base64,${shot.data}`} />)}
      {Boolean(screenshots?.unavailableScreenshots) && <p>Не удалось подтвердить снимки: {screenshots?.unavailableScreenshots}.</p>}
    </div>}
    <RunAnalytics data={report?.analytics} summary={report?.summary} compact={overview ?? unknownLineMetrics} structureOnly={counters?.structureOnly}
      onOpen={() => void loadReport()} placeholder={reportError ? <p role="status">{reportError}{" "}
        <button type="button" className={bannerButton} onClick={() => void loadReport()}>Повторить</button></p>
        : <p role="status" className="text-muted-foreground">Проверяем аналитику…</p>} />
  </div>;
}

const bannerFocus = "focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-ring";
const bannerButton = `rounded-md border border-border px-2 py-1 text-xs font-medium hover:bg-muted disabled:opacity-50 ${bannerFocus}`;
const primaryButton = `max-w-full rounded-md border border-primary bg-primary px-3 py-1.5 text-xs font-semibold text-primary-foreground hover:opacity-90 disabled:opacity-50 ${bannerFocus}`;
const unmarkedList = { listStyle: "none", padding: 0, margin: 0 };

function Timeline({ view, liveMs }: { view: View; liveMs: number | null }) {
  const [selected, setSelected] = useState<keyof typeof labels | null>(null);
  const details = useId();
  const active = view.phase === "running" || view.phase === "starting";
  type Step = View["steps"][number];
  const displayState = (step: Step) => step.state === "running" && (!active || step.superseded || step.revision !== view.revision) ? "unknown" : step.state;
  const estimate = (step: Step) => displayState(step) === "running" && liveMs !== null && step.liveStartMs != null
    ? liveMs - step.liveStartMs : null;
  const attempts = view.steps.filter(step => step.stage === selected);
  const docs = view.steps.some(step => step.docs);
  const title = (stage: keyof typeof labels) => docs && stage === "code" ? "Документация" : labels[stage];
  return <>
    <ol aria-label="Этапы Flow" className="m-0 flex list-none flex-wrap gap-1 p-0" style={unmarkedList}>
      {stageKeys.map(key => {
        const history = view.steps.filter(step => step.stage === key && !step.superseded);
        if ((key === "amend_analysis" || key === "apply" || (docs && key === "tests")) && !history.length) return null;
        const inRevision = history.filter(step => step.revision === view.revision);
        const current = inRevision.find(step => pendingAuthor(view, step)) ?? inRevision.find(step => displayState(step) === "running") ?? inRevision.at(-1);
        const state = current ? displayState(current) : "waiting";
        const [marker, tone, short] = stageMarks[state];
        const stageTime = view.timing?.byStage?.[key];
        const durations = inRevision.filter(step => step.state === "running").map(estimate);
        const measured = stageTime?.durationMs ?? null;
        const live = durations.reduce<number | null>((total, ms) => ms === null ? total :
          key === "code" ? Math.max(total ?? 0, ms) : (total ?? 0) + ms, null);
        const partial = stageTime?.partial || durations.includes(null) ||
          (!stageTime && inRevision.some(step => step.state !== "running"));
        const duration = live === null ? durationLabel(measured, null, shortSeconds)
          : durationLabel(null, (measured ?? 0) + live, shortSeconds);
        const chip = state === "running" ? "border-sky-600/50 bg-sky-500/15 hover:bg-sky-500/20" :
          state === "red" || state === "reject" ? "border-red-600/30 bg-red-500/5 hover:bg-muted" : "border-border hover:bg-muted";
        return <li className="min-w-0 max-w-full list-none" style={{ listStyle: "none" }} key={key}>
          <button type="button" className={`flex max-w-full flex-wrap items-center gap-x-1.5 gap-y-0.5 rounded-md border px-1.5 py-1 text-left text-xs leading-tight ${chip} ${bannerFocus} ${selected === key && state !== "running" ? "bg-muted" : ""}`}
            aria-controls={details} aria-expanded={selected === key} onClick={() => setSelected(selected === key ? null : key)}>
            <span className={`shrink-0 font-semibold ${tone}`} aria-hidden="true">{marker}</span>
            <span className={state === "waiting" ? muted : state === "running" ? "font-semibold" : "font-medium"}>{title(key)}</span>
            {short ? <span className={tone}><span aria-hidden="true">· </span>{short}</span>
              : <span className="sr-only">{state === "waiting" ? "Ожидает" : stateLabels[state]}</span>}
            {inRevision.length > 0 && <span className={`whitespace-nowrap tabular-nums ${state === "running" ? "font-semibold text-foreground" : muted}`}>
              {partial && (measured !== null || live !== null) && "часть: "}{duration}</span>}
          </button>
        </li>;
      })}
    </ol>
    <div id={details} hidden={!selected} className="space-y-1 rounded-md border border-border bg-muted/40 px-2 py-1.5 text-xs">
      {selected && <>
        <p className="font-medium">{title(selected)}</p>
        {attempts.length ? <ul className="m-0 list-none space-y-0.5 p-0 text-muted-foreground" style={unmarkedList}>{attempts.map(item => (
          <li key={`${item.revision}/${item.check ?? "stage"}/${item.attempt}`}>
            Ревизия {item.revision}{item.check !== null && ` · проверка №${item.check}`} · попытка {item.attempt}
            {item.docs && ` · ${attemptTitle(item)}`}
            {` · ${stateLabels[displayState(item)]} · ${durationLabel(item.durationMs, estimate(item), seconds)}`}{item.superseded ? " · заменена" : ""}
          </li>
        ))}</ul> : <p className="text-muted-foreground">Этап ещё не начинался</p>}
      </>}
    </div>
  </>;
}

function FlowPopup() {
  const composer = useComposer();
  const binding = flowBinding(composer, experimental_usePluginId());
  return binding ? <FlowForm key={binding.key} binding={binding} composer={composer} /> : null;
}

const field = `mt-1 block w-full min-w-0 max-w-full rounded-md border border-border bg-background px-2 py-1.5 text-sm ${bannerFocus}`;
const button = `max-w-full rounded-md border border-border px-3 py-1.5 text-xs font-medium hover:bg-muted disabled:opacity-50 ${bannerFocus}`;
const bytes = (value: string) => new TextEncoder().encode(value).length;
const paths = (value: string) => value.split(/\r?\n/u).filter(line => line.trim().length > 0);
const amendKey = (pluginId: string, runId: string) => `${pluginId}:amend:${runId}`;

const autoIssues = {
  scenario: "Для автовыбора должен подойти ровно один сценарий. В разделе scenarios профиля сверьте script с package.json и marker с AGENTS.md",
  limit: "Flow не успел или не смог разобрать задачу и материалы с заданными лимитами. Сузьте задачу или уменьшите размер вложений",
  check: "Программа для проверки недоступна. В разделе checks профиля проверьте первый элемент argv и убедитесь, что эта программа есть на хосте BB",
  incompatible: "Пробный запуск проверки не прошёл. В разделе checks профиля сверьте команду argv и параметры пробного запуска (probeArgv, fixtureId, probeExitCode)",
  bundle: "Не удалось разобрать вложение. Проверьте формат и размер файла или перенесите нужный текст в черновик",
};
const bundleIssueLabels = {
  format: "Flow не поддерживает формат или содержимое файла",
  limit: "Размер файла или его содержимого превышает лимит",
  corrupt: "Файл повреждён или не прошёл проверку целостности",
  decoder: "Не удалось найти безопасный способ разобрать файл",
};
function bundleMessage(data: BundleDiagnostic, draft?: Composer["draft"]): string {
  const name = data.attachment === undefined ? "" : `${draft?.attachments[data.attachment - 1]?.name ?? `Вложение №${data.attachment}`}: `;
  return data.bundle_reason ? `${name}${bundleIssueLabels[data.bundle_reason]}${draft ? ". Черновик сохранён" : ""}` : `${name}${autoIssues.bundle}`;
}
const canStart = (view: View | null | undefined) => view === null || (view != null && !view.polling &&
  (view.phase === "ready" || view.phase === "stopped" || view.phase === "input_error"));
const stoppedBeforeWork = (view: View) => view.steps.length === 0 && (view.phase === "input_error" || view.phase === "stopped");
const draftKept = "Flow не начал работу. Черновик сохранён";
const awaitingStart = "Flow принял задачу. Проверяем, что работа началась.";

type PendingDraft = { id: string; draft: Composer["draft"] };
type AmendmentRun = { runId: string | null; pending?: PendingDraft };
type AmendmentFeedback = { runId: string; id: string; settled: boolean };
type ReceiptFeedback = { text: string; changeVersion: number; amendment?: AmendmentFeedback };
const pendingStarts = new Map<string, PendingDraft>();
const pendingAmendments = new Map<string, AmendmentRun>();
const amendmentChanges = new EventTarget();
const bundleKey = (pluginId: string, runId: string) => `${pluginId}:bundle:${runId}`;

function subscribeAmendments(listener: () => void) {
  amendmentChanges.addEventListener("change", listener);
  return () => amendmentChanges.removeEventListener("change", listener);
}
function readAmendmentLock(key: string) {
  try { return sessionStorage.getItem(key); }
  catch { return undefined; }
}
function observeAmendmentRun(bindingKey: string, runId: string | null, observed: AmendmentRun | undefined) {
  const current = pendingAmendments.get(bindingKey);
  if (current?.runId === runId) return true;
  if (current !== observed) return false;
  pendingAmendments.set(bindingKey, { runId });
  amendmentChanges.dispatchEvent(new Event("change"));
  return true;
}

function clearDraft(bindingKey: string, composer: Composer, sent: Composer["draft"], confirmedView: View) {
  const store = flowStatuses.get(bindingKey);
  if (!store) return;
  const bindingVersion = store.bindingVersion();
  composer.replace(current => {
    if (flowStatuses.get(bindingKey) !== store || store.bindingVersion() !== bindingVersion || !store.isCurrentStatus(confirmedView) ||
      current.text !== sent.text || JSON.stringify(current.mentions) !== JSON.stringify(sent.mentions) ||
      JSON.stringify(current.attachments) !== JSON.stringify(sent.attachments)) return current;
    return { text: "", mentions: [], attachments: [] };
  });
}

const acceptedReceipt = (receipt: View["receipt"]) => receipt === "queued" || receipt === "duplicate";
const settledReceipt = (receipt: View["receipt"]) => acceptedReceipt(receipt) || receipt === "not_sent";

function settleAmendment(bindingKey: string, key: string, runId: string, id: string, receipt: View["receipt"]) {
  const current = pendingAmendments.get(bindingKey);
  const ownsLock = readAmendmentLock(key) === id;
  const settled = settledReceipt(receipt);
  if (receipt === "not_sent" && current?.runId === runId && current.pending?.id === id) delete current.pending;
  if (settled && ownsLock && !clearLock(key, id)) return;
  return current?.runId === runId && ownsLock ? { runId, id, settled } : undefined;
}

function settleStartDraft(bindingKey: string, composer: Composer, view: View) {
  const start = pendingStarts.get(bindingKey);
  if (start?.id === view.runId && view.phase !== "unknown" && (view.steps.length || stoppedBeforeWork(view))) {
    pendingStarts.delete(bindingKey);
    if (view.steps.length) clearDraft(bindingKey, composer, start.draft, view);
  }
}
function settleDrafts(store: FlowStatusStore, composer: Composer, view: View, pluginId: string) {
  if (!store.isCurrentStatus(view) || isBindingRefusal(view.issue) || view.issue === "repo_scan") return;
  const { key: bindingKey } = store.binding;
  settleStartDraft(bindingKey, composer, view);
  const current = pendingAmendments.get(bindingKey);
  const { runId, receipt, receiptRequestId } = view;
  if (receiptRequestId && current?.runId === runId) {
    if (view.phase !== "unknown" && acceptedReceipt(receipt) && current.pending?.id === receiptRequestId) {
      const { draft } = current.pending;
      delete current.pending;
      clearDraft(bindingKey, composer, draft, view);
    }
    settleAmendment(bindingKey, bundleKey(pluginId, runId), runId, receiptRequestId, receipt);
    if (settledReceipt(receipt)) clearLock(amendKey(pluginId, runId), receiptRequestId);
  }
}

function clearLock(key: string, id: string) {
  try {
    if (sessionStorage.getItem(key) !== id) return false;
    sessionStorage.removeItem(key);
    amendmentChanges.dispatchEvent(new Event("change"));
    return true;
  } catch { return false; }
}

function claimRequest(key: string, id: string, setMessage: (message: string) => void) {
  try {
    if (sessionStorage.getItem(key) !== null) return false;
    sessionStorage.setItem(key, id);
    amendmentChanges.dispatchEvent(new Event("change"));
    return true;
  } catch { setMessage("BB не смог сохранить идентификатор запроса. Запрос не отправлен"); return false; }
}

function draftPayload(binding: Binding, draft: Composer["draft"], requestId: string) {
  const { threadId, projectId } = binding;
  return { threadId, projectId, requestId, text: draft.text.trim() ? draft.text : "",
    attachments: draft.attachments.map(({ path, name, sourceProjectId, sizeBytes }) => ({ path, name,
      ...(sourceProjectId === undefined ? {} : { sourceProjectId }), ...(sizeBytes === undefined ? {} : { sizeBytes }) })) };
}

const hasDraftContent = (draft: Composer["draft"]) => Boolean(draft.text.trim() || draft.attachments.length);

function draftState(draft: Composer["draft"], projectId: string) {
  return {
    hasDraft: hasDraftContent(draft),
    local: draft.attachments.some(item => item.hostId !== undefined),
    foreign: draft.attachments.some(item => item.sourceProjectId !== undefined && item.sourceProjectId !== projectId),
    limit: draft.attachments.length > 8 ? refusalLabels.attachment_limit :
      bytes(draft.text) > 65536 ? "Сократите текст черновика до 64 КиБ" : undefined,
  };
}

function DraftAttachments({ local, foreign, limit, composer }: { local: boolean; foreign: boolean; limit?: string; composer: Composer }) {
  return <>
    {local && <div className="space-y-1"><p>Загрузите локальные файлы через BB, чтобы Flow получил все вложения</p>
      <button className={button} type="button" onClick={() => composer.experimental_openPopup("flow-upload")}>Загрузить файлы через BB</button></div>}
    {foreign && <p>{refusalLabels.attachment_scope}</p>}
    {limit && <p>{limit}</p>}
    {!local && !foreign && !limit && composer.isSubmittingBlocked &&
      <p>BB пока блокирует отправку. Проверьте, загрузились ли вложения и доступен ли чат</p>}
  </>;
}

function draftRefusal(refusal: { reason: RefusalReason; fileIndex?: number }, draft?: Composer["draft"]) {
  const file = refusal.fileIndex === undefined ? undefined : draft?.attachments[refusal.fileIndex];
  return `${file ? `${file.name}: ` : ""}${refusalLabels[refusal.reason]}`;
}

function ComposerFlow({ composer, store, view, workingTree, mode, modeSummaryId, startLock, setStartLock, finishStart }: {
  startLock: string | null | undefined; setStartLock: (value: string | null) => void;
  composer: Composer; store: FlowStatusStore; view: View | null | undefined; workingTree?: true;
  mode: { patchOnly?: true; patchOnce?: true; docs?: true }; modeSummaryId: string; finishStart: (state: View) => void;
}) {
  const { call } = useRpc<typeof rpcContract>();
  const pluginId = experimental_usePluginId();
  const { key: bindingKey, threadId, projectId } = store.binding;
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState<string>();
  const [diagnostic, setDiagnostic] = useState(false);
  const hint = useId();
  const sending = useRef(false);
  const startKey = `${pluginId}:start:${threadId}`;
  useEffect(() => {
    if (!view || !store.isCurrentStatus(view)) return;
    settleDrafts(store, composer, view, pluginId);
    if (startLock && view.runId === startLock) {
      if (view.steps.length && view.phase !== "unknown") setMessage(current => current === awaitingStart ? undefined : current);
      else if (stoppedBeforeWork(view)) setMessage(draftKept);
      finishStart(view);
    }
  }, [view, startLock, composer, pluginId, finishStart, store]);

  const { draft } = composer;
  const { hasDraft, local, foreign, limit } = draftState(draft, projectId);
  const disabled = busy || composer.isSubmittingBlocked || local || foreign || Boolean(limit);
  async function send() {
    const latest = store.getSnapshot();
    if (!latest.visible || !canStart(latest.view) || !hasDraft || disabled || sending.current) return;
    const bindingVersion = store.bindingVersion();
    const id = crypto.randomUUID();
    if (!claimRequest(startKey, id, setMessage)) return;
    const unlock = () => {
      if (pendingStarts.get(bindingKey)?.id === id) pendingStarts.delete(bindingKey);
      if (clearLock(startKey, id)) setStartLock(null);
    };
    setStartLock(id);
    pendingStarts.set(bindingKey, { id, draft });
    sending.current = true;
    setBusy(true);
    setMessage(undefined);
    try {
      const result = await call("submit", {
        ...draftPayload(store.binding, draft, id),
        ...(workingTree ? { workingTree } : {}),
        ...mode,
        ...(diagnostic ? { diagnostic: true } : {}),
      });
      if (typeof result === "string") setDiagnostic(false);
      if (result === "submitted") {
        if (pendingStarts.get(bindingKey)?.id === id) setMessage(awaitingStart);
      } else if (result === "unknown") setMessage("Запуск не подтверждён. Повторной отправки не будет. Нажмите \"Проверить отправку\"");
      else {
        if (result.state === "not_sent") store.handleBindingRefusal(result.reason, bindingVersion, latest.view?.runId);
        unlock();
        if (result.state === "blocked") setMessage(result.issue === "bundle" ? bundleMessage(result, draft) :
          result.issue === "limit" ? `${autoIssues.limit}. Черновик сохранён` : autoIssues[result.issue]);
        else setMessage(draftRefusal(result, draft));
      }
    } catch (error) {
      if (error instanceof experimental_PluginRpcCallError && error.code === "invalid_input") {
        unlock();
        setMessage("Черновик не отправлен. Проверьте текст и вложения");
      } else {
        setDiagnostic(false);
        setMessage("BB не подтвердил отправку. Черновик сохранён. Повторной отправки не будет");
      }
    } finally { sending.current = false; setBusy(false); store.refresh(); }
  }
  async function reconcile() {
    if (busy || sending.current || !startLock) return;
    const bindingVersion = store.bindingVersion();
    sending.current = true;
    setBusy(true);
    try {
      const state = await store.checkRequest(startLock);
      if (store.bindingVersion() !== bindingVersion) return;
      if (state) finishStart(state);
      setMessage(!state ? "BB не подтвердил этот запуск. Повторной отправки не будет" : stoppedBeforeWork(state) ? draftKept : `Flow · ${phaseLabel(state)}`);
    } catch { setMessage("Не удалось подтвердить статус запроса. Повторной отправки не будет"); }
    finally { sending.current = false; setBusy(false); store.refresh(); }
  }
  return <div className="space-y-2 empty:hidden">
    {canStart(view) && startLock === null && (hasDraft ? <>
      <div id={hint} className="space-y-1 text-xs text-muted-foreground">
        <p>Flow получит весь черновик чата. Вложений: {draft.attachments.length}</p>
        <DraftAttachments local={local} foreign={foreign} limit={limit} composer={composer} />
      </div>
      <button className={primaryButton} type="button" disabled={disabled} aria-describedby={`${hint} ${modeSummaryId}`} onClick={() => void send()}>
        {mode.patchOnly || mode.patchOnce ? "Запустить без применения" : "Запустить и применить"}</button>
      <details className="space-y-1.5 text-xs">
        <summary className={`w-fit cursor-pointer font-medium ${bannerFocus}`}>Тип запуска · {diagnostic ? "диагностический" : "рабочий"}</summary>
        <label className="flex items-center gap-2"><input type="checkbox" checked={diagnostic} disabled={disabled}
          onChange={event => setDiagnostic(event.target.checked)} />Диагностический запуск</label>
        <p className={muted}>Flow выполнит задачу как обычно. В сводке диагностические запуски учитываются отдельно</p>
      </details>
    </> : <>
      <p>Добавьте текст или файлы в черновик чата и снова откройте Flow</p>
      <button className={primaryButton} type="button" onClick={() => composer.experimental_closePopup()}>К черновику</button>
    </>)}
    {startLock && <button className={view?.phase === "running" ? button : primaryButton} type="button" disabled={busy} onClick={() => void reconcile()}>Проверить отправку</button>}
    {busy && <p role="status">Проверяем отправку в Flow…</p>}
    {message && <p className="break-words" role="status">{message}</p>}
  </div>;
}

const popupSection = "max-h-[65dvh] w-[min(32rem,85vw)] max-w-full space-y-2.5 overflow-y-auto p-3 text-sm leading-snug text-foreground [overflow-wrap:anywhere]";

function RunInput({ composer, store, runId, view, inspection, intent, amendmentAllowed }: {
  composer: Composer; store: FlowStatusStore; runId: string; view?: View;
  inspection: Inspection; intent?: "ask" | "amend"; amendmentAllowed: boolean;
}) {
  const { call } = useRpc<typeof rpcContract>();
  const pluginId = experimental_usePluginId();
  const { key: bindingKey, threadId, projectId } = store.binding;
  const { draft } = composer;
  const { hasDraft, local, foreign, limit } = draftState(draft, projectId);
  const privateText = useSyncExternalStore(subscribeAmendments, () => store.privateAmendmentText(runId));
  const [privateMode, setPrivateMode] = useState(() => !hasDraft || Boolean(privateText));
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState<string | ReceiptFeedback>();
  const [amendRevoked, setAmendRevoked] = useState(false);
  const sending = useRef(false);
  const bundle = bundleKey(pluginId, runId);
  const legacy = amendKey(pluginId, runId);
  const askKey = `${pluginId}:ask:${runId}`;
  const bundleLock = useSyncExternalStore(subscribeAmendments, () => readAmendmentLock(bundle));
  const legacyLock = useSyncExternalStore(subscribeAmendments, () => readAmendmentLock(legacy));
  const askLock = useSyncExternalStore(subscribeAmendments, () => readAmendmentLock(askKey));
  const available = view?.phase === "running";
  const ask = intent === "ask" && view?.questionsEnabled !== false;
  const sentinel = inspection.sentinelOnly;
  const fromDraft = ask || (!sentinel && !privateMode);
  const sendingDisabled = !available || busy || (fromDraft && (composer.isSubmittingBlocked || local || foreign || Boolean(limit) || !hasDraft));
  const privateBytes = bytes(privateText);
  const validPrivate = Boolean(privateText.trim()) && privateBytes <= 4096;
  const compatibleReceipt = view?.receipt == null || view.receipt === "not_sent" || (fromDraft && ["queued", "duplicate"].includes(view.receipt));
  const amendEnabled = amendmentAllowed && !amendRevoked && bundleLock === null && legacyLock === null && compatibleReceipt;
  const askResult = store.getSnapshot().ask;
  const pendingAsk = askResult !== undefined && askResult.message === undefined;
  const unshownAsk = askResult?.runId === runId && askResult.message !== undefined && !askResult.shown;

  useLayoutEffect(() => {
    if (sentinel) store.revokePrivateAmendment(store.privateAmendmentVersion(), runId);
  }, [sentinel, runId, store]);

  function showReceipt(changeVersion: number, text: string, amendment?: AmendmentFeedback) {
    if (store.getSnapshot().changeVersion === changeVersion) setMessage({ changeVersion, text, amendment });
  }

  function finishAmendment(id: string, receipt: View["receipt"], changeVersion: number, text: string) {
    const feedback = settleAmendment(bindingKey, bundle, runId, id, receipt);
    if (feedback) showReceipt(changeVersion, text, feedback);
  }

  async function send() {
    if (sending.current || sendingDisabled) return;
    const latest = store.getSnapshot();
    if (!latest.visible || latest.view?.runId !== runId || latest.view.phase !== "running") return;
    if (ask ? (!store.canBeginAsk(runId) || askLock !== null) : (!amendEnabled || (!fromDraft && !sentinel && !validPrivate))) return;
    const observed = pendingAmendments.get(bindingKey);
    if (!ask && observed?.runId !== runId) return;
    const id = crypto.randomUUID();
    const key = ask ? askKey : fromDraft ? bundle : legacy;
    if (!claimRequest(key, id, setMessage)) return;
    sending.current = true;
    setBusy(true);
    setMessage(undefined);
    const unlock = () => clearLock(key, id);
    const bindingVersion = store.bindingVersion();
    const amendmentVersion = store.privateAmendmentVersion();
    function handleAmendmentRefusal(reason: RefusalReason) {
      if (readAmendmentLock(key) !== id) return;
      if (reason === "privacy" && store.revokePrivateAmendment(amendmentVersion, runId)) setAmendRevoked(true);
      else store.handleBindingRefusal(reason, bindingVersion, runId);
    }
    let request: AskResult | undefined;
    try {
      if (ask) {
        if (!composer.experimental_openPopup("flow-ask")) {
          unlock();
          setMessage("Не удалось открыть приватное окно для вопроса");
          return;
        }
        request = store.beginAsk(runId);
        if (!request) { unlock(); return; }
        const result = await call("ask", { ...draftPayload(store.binding, draft, id), runId });
        const ownsLock = readAmendmentLock(askKey) === id;
        if (result !== "unknown") unlock();
        if (!ownsLock || store.bindingVersion() !== bindingVersion) return;
        if (typeof result === "object" && "reason" in result) {
          if (result.reason === "privacy") store.revokeQuestions(latest.questionRevocation, runId);
          else store.handleBindingRefusal(result.reason, bindingVersion, runId);
        }
        if (typeof result === "object" && "reason" in result && (result.reason === "privacy" || isBindingRefusal(result.reason))) return;
        store.finishAsk(request, result === "unknown" ? "Неизвестно, ответил ли Flow. Повторно вопрос не отправим" :
          result === "refused" ? "Flow не смог ответить на вопрос по текущим материалам" : "reason" in result ? draftRefusal(result, draft) : result.answer);
      } else if (fromDraft && observed) {
        observed.pending = { id, draft };
        amendmentChanges.dispatchEvent(new Event("change"));
        const result = await call("amendBundle", { ...draftPayload(store.binding, draft, id), runId });
        if (store.bindingVersion() !== bindingVersion) {
          if (typeof result === "object" && result.state === "not_sent") unlock();
          return;
        }
        if (typeof result === "object" && result.state === "not_sent") handleAmendmentRefusal(result.reason);
        finishAmendment(id, typeof result === "object" ? result.state : result, latest.changeVersion,
          typeof result !== "object" ? receiptLabels[result] : result.state === "invalid" ? bundleMessage(result, draft) : draftRefusal(result, draft));
      } else {
        if (!sentinel) store.markPrivateAmendmentSent(runId, privateText, id);
        const result = await call("amend", { threadId, runId, id, sentinel, text: sentinel ? sentinelText : privateText });
        if (store.bindingVersion() !== bindingVersion) {
          if (typeof result === "object") unlock();
          return;
        }
        if (readAmendmentLock(legacy) !== id) return;
        if (typeof result === "object") {
          handleAmendmentRefusal(result.reason);
          unlock();
          showReceipt(latest.changeVersion, refusalLabels[result.reason]);
        } else {
          if (acceptedReceipt(result)) store.clearPrivateAmendment(runId, id);
          if (settledReceipt(result)) unlock();
          showReceipt(latest.changeVersion, result === "pending" ? "Запрос передан в BB. Квитанция появится в карточке Flow" : receiptLabels[result]);
        }
      }
    } catch (error) {
      const invalid = error instanceof experimental_PluginRpcCallError && error.code === "invalid_input";
      const currentBinding = store.bindingVersion() === bindingVersion;
      if (invalid && (request || !currentBinding)) unlock();
      if (!currentBinding) return;
      if (request) {
        store.finishAsk(request, invalid ? "Вопрос не отправлен. Проверьте текст и список вложений" : "Неизвестно, ответил ли Flow. Повторно вопрос не отправим");
      } else if (fromDraft) finishAmendment(id, invalid ? "not_sent" : "unknown", latest.changeVersion, invalid ? "Черновик не отправлен. Проверьте текст и вложения"
        : "BB не подтвердил отправку. Черновик сохранён. Повторной отправки не будет");
      else if (readAmendmentLock(legacy) === id) {
        if (invalid) unlock();
        showReceipt(latest.changeVersion, invalid ? "Уточнение не отправлено. Проверьте текст в форме" : "BB не подтвердил отправку уточнения. Повторной отправки не будет");
      }
    } finally {
      sending.current = false;
      setBusy(false);
      if (!ask && store.bindingVersion() === bindingVersion) store.refresh();
    }
  }

  async function reconcile() {
    const latest = store.getSnapshot();
    if (sending.current || !latest.visible || latest.view?.runId !== runId || latest.view.phase !== "running") return;
    const requestId = bundleLock ?? legacyLock;
    if (!requestId) return;
    const key = bundleLock ? bundle : legacy;
    const bindingVersion = store.bindingVersion();
    const amendmentVersion = store.privateAmendmentVersion();
    sending.current = true;
    setBusy(true);
    try {
      const state = await call("amendReceipt", { threadId, runId, requestId });
      const receipt = typeof state !== "object" ? state : state.state === "not_sent" && state.reason === "amend_file" ? "not_sent" : null;
      if (store.bindingVersion() !== bindingVersion) {
        if (receipt === "not_sent") clearLock(key, requestId);
        return;
      }
      const pending = pendingAmendments.get(bindingKey)?.pending;
      const text = typeof state !== "object" ? receiptLabels[state] : state.state === "invalid"
        ? bundleMessage(state, pending?.id === requestId ? pending.draft : undefined) : refusalLabels[state.reason];
      if (typeof state === "object" && state.state === "not_sent" && readAmendmentLock(key) === requestId) {
        if (state.reason === "privacy" && store.revokePrivateAmendment(amendmentVersion, runId)) setAmendRevoked(true);
        else store.handleBindingRefusal(state.reason, bindingVersion, runId);
      }
      if (bundleLock) finishAmendment(requestId, receipt, latest.changeVersion, text);
      else if (readAmendmentLock(legacy) === requestId) {
        if (acceptedReceipt(receipt)) store.clearPrivateAmendment(runId, requestId);
        if (settledReceipt(receipt)) clearLock(legacy, requestId);
        showReceipt(latest.changeVersion, text);
      }
    } catch { showReceipt(latest.changeVersion, "Не удалось подтвердить статус запроса. Повторной отправки не будет"); }
    finally { sending.current = false; setBusy(false); if (store.bindingVersion() === bindingVersion) store.refresh(); }
  }

  const currentStatus = view && store.isCurrentStatus(view);
  const amendment = typeof message === "object" ? message.amendment : undefined;
  const feedback = typeof message !== "object" ? message : currentStatus && message.changeVersion === store.getSnapshot().changeVersion &&
    (!amendment || amendment.runId === runId && (bundleLock === amendment.id || (amendment.settled && bundleLock === null))) ? message.text : undefined;
  if (!available) return view && canStart(view) && amendmentAllowed && !amendRevoked && !sentinel && privateText ?
    <label className="block">Сохранённый текст уточнения<textarea className={field} rows={4} readOnly value={privateText} /></label> : null;
  const action = view.questionId ? button : primaryButton;
  const locked = ask ? askLock === undefined : legacyLock === undefined || bundleLock === undefined;
  return <section aria-label="Ввод для текущего запуска" className="space-y-2">
    <div className="flex flex-wrap gap-1" role="group" aria-label="Действие с текущим запуском">
      {view.questionsEnabled !== false && <button className={`${button} aria-pressed:bg-muted`} type="button" aria-pressed={ask} disabled={busy}
        onClick={() => { setMessage(undefined); store.openDetail("ask"); }}>Спросить</button>}
      <button className={`${button} aria-pressed:bg-muted`} type="button" aria-pressed={!ask} disabled={busy}
        onClick={() => { setMessage(undefined); store.openDetail("amend"); }}>Дополнить</button>
    </div>
    {ask && <p className="text-xs text-muted-foreground">Вопрос не изменит задачу. Ответ откроется в приватном окне</p>}
    {!ask && amendmentAllowed && !amendRevoked && !sentinel && <label className="block">Источник дополнения<select className={field}
      value={privateMode ? "private" : "draft"} disabled={busy} onChange={event => setPrivateMode(event.target.value === "private")}>
      <option value="draft">Черновик и вложения чата</option><option value="private">Приватный ввод</option>
    </select></label>}
    {fromDraft && <>
      <p className={muted}>{hasDraft ? "Flow получит текст черновика и все вложения" : "Добавьте текст или вложения в черновик чата"}</p>
      {hasDraft && <DraftAttachments local={local} foreign={foreign} limit={limit} composer={composer} />}
    </>}
    {!ask && (!amendmentAllowed || amendRevoked) && <p role="status">{refusalLabels.privacy}</p>}
    {!ask && amendmentAllowed && !amendRevoked && (sentinel ? <>
      <p className={muted}>Приватные уточнения выключены</p>
      <details className="space-y-2 text-xs">
        <summary className={`w-fit cursor-pointer font-medium ${bannerFocus}`}>Проверка приватности</summary>
        <p>В этом запуске синтетическое уточнение займёт место обычного. Черновик чата не отправится</p>
        <button className={button} type="button" disabled={sendingDisabled || !amendEnabled}
          onClick={() => void send()}>Отправить синтетическое уточнение</button>
      </details>
    </> : privateMode && <>
        <label className="block">Уточнение<textarea className={field} value={privateText} rows={4} maxLength={4096}
          aria-invalid={privateBytes > 4096} disabled={busy} onChange={event => store.editPrivateAmendment(runId, event.target.value)} /></label>
        <p className={`text-xs ${privateBytes > 4096 ? red : muted}`}>{privateBytes} из 4096 Б{privateBytes > 4096 ? " · сократите текст" :
          !privateText.trim() && " · введите уточнение"}</p>
      </>)}
    <div className="flex flex-wrap gap-2 empty:hidden">
      {ask && unshownAsk ? <button className={action} type="button" onClick={() => composer.experimental_openPopup("flow-ask")}>Открыть ответ</button>
        : ask ? <button className={action} type="button" disabled={sendingDisabled || askLock !== null || pendingAsk}
        onClick={() => void send()}>Отправить вопрос</button> : !sentinel && <button className={bundleLock || legacyLock ? button : action} type="button"
        disabled={sendingDisabled || !amendEnabled || (!fromDraft && !validPrivate)} onClick={() => void send()}>Отправить уточнение</button>}
      {!ask && (bundleLock || legacyLock) && <button className={action} type="button" disabled={busy} onClick={() => void reconcile()}>Проверить отправку</button>}
    </div>
    {locked && <p role="status">Отправка недоступна, потому что браузер не может сохранить идентификатор запроса</p>}
    {ask && askLock && <p role="status">{pendingAsk ? "Flow читает текущие материалы…" : "Ответ на предыдущий вопрос не подтверждён. Повторно вопрос не отправим"}</p>}
    {!ask && currentStatus && view.receipt && !feedback && <p role="status">{receiptLabels[view.receipt]}</p>}
    {feedback && <p className="break-words" role="status">{feedback}</p>}
  </section>;
}

function AskPopup() {
  const composer = useComposer();
  const binding = flowBinding(composer, experimental_usePluginId());
  const originalBinding = useRef(binding?.key);
  useLayoutEffect(() => {
    if (originalBinding.current !== binding?.key) composer.experimental_closePopup();
  }, [binding?.key, composer]);
  return binding && originalBinding.current === binding.key ? <AskResultPopup key={binding.key} binding={binding} composer={composer} /> : null;
}

function AskResultPopup({ binding, composer }: { binding: Binding; composer: Composer }) {
  const { ask, view, events, store, questionRevocation } = useFlowStatus(binding);
  const [statusRequested, setStatusRequested] = useState(false);
  useLayoutEffect(() => {
    if (!store) return;
    store.requireFreshStatus();
    setStatusRequested(true);
  }, [store]);
  const target = useRef<{ runId: string; questionRevocation: number }>(undefined);
  const revoked = target.current !== undefined && target.current.questionRevocation !== questionRevocation;
  useLayoutEffect(() => {
    if (revoked || (target.current && (!ask || ask.runId !== target.current.runId))) composer.experimental_closePopup();
    else if (ask) target.current = { runId: ask.runId, questionRevocation };
  }, [ask, composer, questionRevocation, revoked]);
  const confirmed = !revoked && statusRequested && view != null && store?.isCurrentStatus(view) &&
    view.phase !== "unknown" && view.questionsEnabled !== false && (!ask || view.runId === ask.runId);
  useEffect(() => {
    if (confirmed && ask?.message !== undefined) store?.markAskShown(ask);
  }, [confirmed, ask, store]);
  return <>{events}<section className={popupSection}>
    <h2 className="font-medium">Вопрос к текущему Flow</h2>
    <p className="whitespace-pre-wrap break-words" role="status">{!confirmed ? "Проверяем доступ к ответу…" :
      ask?.message ?? (ask ? "Flow читает текущие материалы…" : "Вопрос не отправлен")}</p>
  </section></>;
}

function ReportNotesPopup() {
  const composer = useComposer();
  const binding = flowBinding(composer, experimental_usePluginId());
  return binding ? <ReportNotesForm key={binding.key} binding={binding} /> : null;
}

function ReportNotesForm({ binding }: { binding: Binding }) {
  const { key: bindingKey, threadId } = binding;
  const { call } = useRpc<typeof rpcContract>();
  const { store, view, events, amendmentRevocation } = useFlowStatus(binding);
  const allowed = useSettings().values?.amendmentsVerified !== false;
  const [target] = useState(() => reportTargets.get(bindingKey));
  const [offset, setOffset] = useState(0);
  const [resultPage, setPage] = useState<{ page: ReportNotes; bindingVersion: number; amendmentVersion: number }>();
  const [message, setMessage] = useState<string>();
  useLayoutEffect(() => {
    setPage(current => allowed && current?.amendmentVersion === amendmentRevocation ? current : undefined);
  }, [allowed, amendmentRevocation]);
  useEffect(() => {
    if (!target || !store || !allowed) return;
    if (reportTargets.get(bindingKey) === target) reportTargets.delete(bindingKey);
    const bindingVersion = store.bindingVersion();
    const amendmentVersion = store.privateAmendmentVersion();
    let mounted = true;
    setMessage(undefined);
    void call("reportNotes", { threadId, runId: target.runId, offset }).then(result => {
      if ("reason" in result) {
        if (result.reason === "privacy" && store.bindingVersion() === bindingVersion) {
          store.revokePrivateAmendment(amendmentVersion, target.runId);
        } else store.handleBindingRefusal(result.reason, bindingVersion, target.runId);
      }
      if (!mounted) return;
      if ("reason" in result) setMessage(result.reason === "privacy" ? "Приватные заметки отчёта выключены" : refusalLabels[result.reason]);
      else if (store.bindingVersion() === bindingVersion && store.privateAmendmentVersion() === amendmentVersion) {
        setPage({ page: result, bindingVersion, amendmentVersion });
      }
    }, () => { if (mounted) setMessage("Не удалось проверить заметки отчёта"); });
    return () => { mounted = false; };
  }, [allowed, bindingKey, call, offset, store, target, threadId]);
  function showPage(next: number) {
    setPage(undefined);
    setMessage(undefined);
    setOffset(next);
  }
  const page = allowed && view && hasPatch(view) && store?.isCurrentStatus(view) && view.runId === target?.runId && view.revision === target.revision && resultPage &&
    resultPage.bindingVersion === store?.bindingVersion() && resultPage.amendmentVersion === amendmentRevocation ? resultPage.page : undefined;
  const next = page?.next;
  return <>{events}<section className="max-h-[65dvh] w-[min(32rem,85vw)] space-y-2 overflow-auto p-3 text-sm">
    <h2 className="font-medium">Приватные заметки отчёта</h2>
    {!page && <p role="status">{!allowed ? "Приватные заметки отчёта выключены" :
      message ?? (target ? "Проверяем отчёт и заметки…" : "Сначала откройте проверенный отчёт")}</p>}
    {page && (page.notes.length ? <ol start={offset + 1} className="list-decimal space-y-2 pl-5">{page.notes.map((note, index) =>
      <li key={offset + index} className="whitespace-pre-wrap break-words">{note.state === "text" ? note.text :
        note.state === "empty" ? "В дополнении нет текста" : "Не удалось подтвердить исходную заметку"}</li>)}</ol> : <p>В отчёте нет заметок</p>)}
    {page && <div className="flex flex-wrap gap-2">
      {offset > 0 && <button type="button" className={button} onClick={() => showPage(0)}>В начало</button>}
      {typeof next === "number" && <button type="button" className={button} onClick={() => showPage(next)}>Следующие заметки</button>}
    </div>}
  </section></>;
}

function QuestionPopup() {
  const composer = useComposer();
  const binding = flowBinding(composer, experimental_usePluginId());
  return binding ? <CurrentQuestion key={binding.key} binding={binding} /> : null;
}

type QuestionTarget = { runId: string; questionId: string; revision: number };
function CurrentQuestion({ binding }: { binding: Binding }) {
  const { view, visible, store, events, epoch, questionRevocation } = useFlowStatus(binding);
  const [last, setLast] = useState<(QuestionTarget & { questionRevocation: number })>();
  const runId = view?.runId;
  const revision = view?.revision;
  const repoScan = visible && view?.issue === "repo_scan";
  const unavailable = visible && (view?.questionUnavailable === true || repoScan);
  const questionId = visible && view?.phase === "running" && view.questionsEnabled !== false ? view.questionId : null;
  const changedRun = last !== undefined && last.runId !== runId;
  const closed = visible && (changedRun || !repoScan &&
    (view === null || view?.questionsEnabled === false || isBindingRefusal(view?.issue) ||
      (view !== undefined && view.phase !== "unknown" && !questionId && !unavailable) ||
      (last !== undefined && unavailable && last.revision !== revision)));
  useLayoutEffect(() => {
    if (runId && questionId && revision !== undefined) setLast({ runId, questionId, revision, questionRevocation });
    else setLast(previous => !closed && previous?.questionRevocation === questionRevocation ? previous : undefined);
  }, [runId, questionId, revision, closed, questionRevocation]);
  const target = runId && questionId && revision !== undefined ? { runId, questionId, revision }
    : !closed && last?.questionRevocation === questionRevocation ? last : undefined;
  return <>{events}<section className={popupSection}>
    {target && store ? <QuestionForm key={`${target.runId}/${target.revision}/${target.questionId}/${questionRevocation}`} {...target}
      store={store} epoch={epoch} questionRevocation={questionRevocation} confirmed={Boolean(questionId && view && store.isCurrentStatus(view))} /> : !unavailable &&
        <p role="status">{visible && view?.questionsEnabled === false ? "Приватные вопросы выключены"
          : visible && view?.phase !== "unknown" ? "Flow сейчас не ждёт ответа" : "Проверяем, открыт ли вопрос…"}</p>}
    {unavailable && <p role="status">{repoScan ? issueLabels.repo_scan : "Вопрос Flow временно недоступен"}</p>}
    {!questionId && !closed && !unavailable && <>
      {target && <p role="status">Проверяем, открыт ли вопрос…</p>}
      <button className={button} type="button" onClick={store?.reconfirm}>Проверить состояние</button>
    </>}
  </section></>;
}

function UploadPopup() {
  const composer = useComposer();
  const sdk = useSdk();
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState<string>();
  const local = composer.draft.attachments.filter(item => item.hostId !== undefined);
  const scope = composer.scope;
  async function upload(original: Composer["draft"]["attachments"][number], file: File | undefined) {
    if (!file || scope.kind !== "thread" || busy) return;
    if (file.name !== original.name || (original.sizeBytes && file.size !== original.sizeBytes) || file.size > 8 * 1024 * 1024) {
      setMessage("Выберите тот же файл размером до 8 МиБ"); return;
    }
    setBusy(true);
    setMessage(undefined);
    try {
      const next = await sdk.projects.attachments.upload({ projectId: scope.projectId, clientFile: file });
      composer.replace(current => current.attachments.includes(original)
        ? { ...current, attachments: current.attachments.map(item => item === original ? next : item) } : current);
    } catch { setMessage("BB не загрузил файл. Исходное вложение осталось в черновике"); }
    finally { setBusy(false); }
  }
  return <section className="max-h-[65dvh] w-[min(32rem,85vw)] space-y-2 overflow-auto p-3 text-sm">
    <h2 className="font-medium">Загрузить локальные вложения в проект</h2>
    {local.length ? local.map((item, index) => <label key={index} className="block break-all">{item.name}
      <input className={field} disabled={busy} type="file" onChange={event => void upload(item, event.target.files?.[0])} /></label>)
      : <p>Файлы готовы. Вернитесь к черновику чата, чтобы отправить их в Flow</p>}
    {message && <p role="status">{message}</p>}
  </section>;
}

function QuestionForm({ store, runId, questionId, revision, epoch, questionRevocation, confirmed }: QuestionTarget & {
  store: FlowStatusStore; epoch: number; questionRevocation: number; confirmed: boolean;
}) {
  const { call } = useRpc<typeof rpcContract>();
  const { threadId } = store.binding;
  const choiceName = useId();
  const sizeId = useId();
  const deadlineLimit = useRef<number>(undefined);
  const [data, setData] = useState<{ question: Question; epoch: number }>();
  const [deadline, setDeadline] = useState<number>();
  const [choice, setChoice] = useState<string | null>();
  const [text, setText] = useState("");
  const [message, setMessage] = useState<string>();
  const [now, setNow] = useState(Date.now);
  const expired = deadline !== undefined && deadline <= Math.max(now, Date.now());
  const sent = store.hasSentAnswer(runId, questionId);
  useEffect(() => {
    const target = { runId, questionId, revision };
    if (!confirmed || expired || sent || !store.canAnswer(target, epoch, questionRevocation)) return;
    const bindingVersion = store.bindingVersion();
    let disposed = false;
    setMessage(undefined);
    void call("question", { threadId, runId, questionId }).then(result => {
      if ("reason" in result && (result.reason === "privacy" || isBindingRefusal(result.reason))) {
        if (result.reason === "privacy") store.revokeQuestions(questionRevocation, runId);
        else store.handleBindingRefusal(result.reason, bindingVersion, runId);
        return;
      }
      if (disposed || !store.canAnswer(target, epoch, questionRevocation)) return;
      if ("reason" in result) {
        if (result.reason === "repo_scan") {
          store.handleBindingRefusal(result.reason, bindingVersion, runId);
          return;
        }
        if (result.reason === "local") {
          store.markQuestionUnavailable(target, epoch, questionRevocation);
          return;
        }
        setMessage(refusalLabels[result.reason]);
        if (result.reason === "question_closed") {
          setChoice(undefined);
          setText("");
          store.refresh();
        }
      } else if (result.id === questionId && result.revision === revision) {
        setNow(Date.now());
        const deadline = Math.min(deadlineLimit.current ?? result.deadline_ms, result.deadline_ms);
        deadlineLimit.current = deadline;
        setDeadline(deadline);
        setData({ question: { ...result, deadline_ms: deadline }, epoch });
        setChoice(current => !result.choices.length ? null : current && !result.choices.some(item => item.id === current) ? undefined : current);
      } else setMessage("Flow не подтвердил, что это текущий вопрос");
    }, () => {
      if (!disposed && store.canAnswer(target, epoch, questionRevocation)) setMessage("Не удалось прочитать вопрос Flow");
    });
    return () => { disposed = true; };
  }, [call, threadId, runId, questionId, revision, epoch, questionRevocation, confirmed, expired, sent, store]);
  useEffect(() => {
    if (deadline === undefined || expired) return;
    const timer = setInterval(() => setNow(Date.now()), 500);
    const expiry = setTimeout(() => setNow(Date.now()), Math.max(0, Math.min(2_147_483_647, deadline - Date.now())));
    return () => { clearInterval(timer); clearTimeout(expiry); };
  }, [deadline, expired]);
  useLayoutEffect(() => {
    if (!confirmed || data?.epoch !== epoch) setData(undefined);
  }, [confirmed, data?.epoch, epoch]);
  useLayoutEffect(() => {
    if (!expired) return;
    setData(undefined);
    setChoice(undefined);
    setText("");
  }, [expired]);

  const question = confirmed && !expired && !sent && data?.epoch === epoch ? data.question : undefined;
  const response = choice === null ? { text } : choice ? { choiceId: choice } : undefined;
  const size = response ? bytes(JSON.stringify(response)) : 0;
  const valid = response !== undefined && size <= 4096 && ("choiceId" in response || Boolean(response.text.trim()));
  async function answer() {
    if (!question || !response || !valid || question.deadline_ms <= Date.now() ||
      !store.claimAnswer({ runId, questionId, revision }, epoch, questionRevocation)) return;
    const bindingVersion = store.bindingVersion();
    const sameAccess = () => store.getSnapshot().questionRevocation === questionRevocation;
    setChoice(undefined);
    setText("");
    setData(undefined);
    setMessage("Отправляем ответ…");
    try {
      const outcome = await call("answer", { threadId, runId, questionId, response });
      if (typeof outcome === "object" && (outcome.reason === "privacy" || isBindingRefusal(outcome.reason) || outcome.reason === "repo_scan")) {
        if (outcome.reason === "privacy") store.revokeQuestions(questionRevocation, runId);
        else store.handleBindingRefusal(outcome.reason, bindingVersion, runId);
        return;
      }
      if (!sameAccess()) return;
      setMessage(outcome === "accepted" ? "Ответ принят. Flow продолжит этот запуск" : outcome === "refused" ? "Flow не принял ответ. Повторной отправки не будет"
        : typeof outcome === "object" ? refusalLabels[outcome.reason] : "Неизвестно, принял ли Flow ответ. Повторной отправки не будет");
    } catch { if (sameAccess()) setMessage("BB не подтвердил ответ. Повторной отправки не будет"); }
    finally { if (sameAccess()) store.refresh(); }
  }
  if (!confirmed) return null;
  if (!question) return <>
    <p role="status">{message ?? (expired ? "Срок ответа истёк. Проверьте карточку Flow" : sent ? "Ответ уже отправляли. Повторной отправки не будет" : "Проверяем, открыт ли вопрос…")}</p>
    {!sent && message && <button className={button} type="button" onClick={store.reconfirm}>Проверить состояние</button>}
  </>;
  return <fieldset className="min-w-0 space-y-2">
    <legend className="font-medium">Вопрос Flow</legend>
    <p className="whitespace-pre-wrap break-words">{question.question}</p>
    <p className={muted}>Осталось <strong className="tabular-nums">{elapsed(Math.ceil((question.deadline_ms - Math.max(now, Date.now())) / 1000) * 1000)}</strong>
      {" · до "}<time dateTime={new Date(question.deadline_ms).toISOString()}>{new Date(question.deadline_ms).toLocaleTimeString("ru-RU")}</time></p>
    {question.choices.map(item => <label key={item.id} className="flex items-start gap-2 break-words">
      <input type="radio" name={choiceName} checked={choice === item.id} onChange={() => setChoice(item.id)} />
      <span className="min-w-0">{item.label}</span>
    </label>)}
    {question.choices.length > 0 && <label className="flex items-center gap-2"><input type="radio" name={choiceName}
      checked={choice === null} onChange={() => setChoice(null)} />Свой ответ</label>}
    {choice === null && <>
      <label className="block">Ответ<textarea className={field} rows={3} maxLength={4096} value={text} aria-describedby={sizeId}
        aria-invalid={size > 4096} onChange={event => setText(event.target.value)} /></label>
      <p id={sizeId} className={size > 4096 ? red : muted}>{size} из 4096 Б в JSON{size > 4096 && " · сократите ответ"}</p>
    </>}
    <button className={primaryButton} type="button" disabled={!valid} onClick={() => void answer()}>Отправить ответ</button>
  </fieldset>;
}

function FlowForm({ binding, composer }: { binding: Binding; composer: Composer }) {
  const { threadId, environmentId } = binding;
  const { call } = useRpc<typeof rpcContract>();
  const pluginId = experimental_usePluginId();
  const { view, visible, failed, epoch, store, events, detail } = useFlowStatus(binding);
  const settings = useSettings().values;
  const amendmentsSetting = settings?.amendmentsVerified;
  const workingTreeSetting = settings?.workingTree === true;
  const patchOnlySetting = settings?.patchOnly === true;
  const [loadError, setLoadError] = useState<string>();
  const inspectionFailed = useRef(false);
  const [checked, setChecked] = useState<{
    data: Inspection; setting: typeof amendmentsSetting; workingTree: boolean; patchOnly: boolean; epoch: number;
  }>();
  const launchSettingsCurrent = checked?.workingTree === workingTreeSetting && checked.patchOnly === patchOnlySetting && checked.epoch === epoch;
  const inspection = checked?.data;
  const repoScan = view?.issue === "repo_scan";
  const [task, setTask] = useState(composer.text);
  const [input, setInput] = useState("");
  const [code, setCode] = useState("");
  const [tests, setTests] = useState("");
  const [scenario, setScenario] = useState("");
  const [receipt, setReceipt] = useState<Preparation>();
  const [dirty, setDirty] = useState(false);
  const [showPaths, setShowPaths] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const [patchOnce, setPatchOnce] = useState(false);
  const [docs, setDocs] = useState(false);
  const modeSummaryId = useId();
  const writeHint = useId();
  const mode = inspection?.patchOnly ? { patchOnly: true as const } : patchOnce ? { patchOnce: true as const } : {};
  const onlyPatch = inspection?.patchOnly || patchOnce;
  const [startLock, setStartLock] = useState<string | null>();
  const [busy, setBusy] = useState<"prepare" | "start">();
  const [result, setResult] = useState<string>();
  const sending = useRef(false);
  const startKey = `${pluginId}:start:${threadId}`;
  const finishStart = useCallback((state: View) => {
    if (state.runId !== startLock || !canStart(state) || !clearLock(startKey, state.runId)) return;
    setStartLock(null);
    if (!stoppedBeforeWork(state)) {
      setDocs(false);
      setPatchOnce(false);
      setConfirmed(false);
    }
  }, [startKey, startLock]);
  useEffect(() => {
    try { setStartLock(sessionStorage.getItem(startKey)); }
    catch { setResult("Отправка недоступна, потому что браузер не может сохранить идентификатор запуска"); }
  }, [startKey]);
  useEffect(() => {
    if (!store || !visible || repoScan || (checked && checked.setting === amendmentsSetting &&
      launchSettingsCurrent && !inspectionFailed.current)) return;
    let disposed = false;
    function rejectInspection(message: string) {
      inspectionFailed.current = true;
      setLoadError(message);
    }
    setLoadError(undefined);
    void store.read("inspect", async () => ({
      bindingVersion: store.bindingVersion(), amendmentVersion: store.privateAmendmentVersion(), data: await call("inspect", { threadId }),
    })).then(({ bindingVersion, amendmentVersion, data }) => {
      if (disposed || store.bindingVersion() !== bindingVersion) return;
      if ("reason" in data) {
        if (data.reason === "privacy") store.revokePrivateAmendment(amendmentVersion);
        else store.handleBindingRefusal(data.reason, bindingVersion);
        rejectInspection(refusalLabels[data.reason]);
      } else if (data.environmentId !== environmentId || (inspection && data.repo !== inspection.repo) || isBindingRefusal(data.view?.issue)) {
        store.handleBindingRefusal("binding", bindingVersion);
        rejectInspection(refusalLabels.binding);
      } else if (data.view?.issue === "repo_scan") {
        store.handleBindingRefusal("repo_scan", bindingVersion);
        rejectInspection(issueLabels.repo_scan);
      } else {
        inspectionFailed.current = false;
        if (inspection && data.patchOnly !== inspection.patchOnly) {
          setDirty(true);
          setConfirmed(false);
        }
        setChecked({ data, setting: amendmentsSetting, workingTree: workingTreeSetting, patchOnly: patchOnlySetting, epoch });
      }
    }, () => { if (!disposed) rejectInspection("BB не подтвердил окружение Flow"); });
    return () => { disposed = true; };
  }, [call, store, visible, repoScan, threadId, environmentId, amendmentsSetting, workingTreeSetting, patchOnlySetting,
    launchSettingsCurrent, epoch, checked, inspection]);
  const checkingLaunch = visible && !loadError && canStart(view) && !launchSettingsCurrent;
  const current = visible && !loadError && !checkingLaunch ? view : undefined;
  const start = canStart(current);
  const validTask = Boolean(task.trim()) && bytes(task) <= 65536;
  const effective = receipt?.ready === true && !dirty && confirmed && !startLock;
  const amendmentAllowed = checked?.setting === amendmentsSetting && (amendmentsSetting !== false || inspection?.sentinelOnly === true);
  const showRunInput = view && !isBindingRefusal(view.issue) &&
    (view.phase === "unknown" || view.phase === "running" || Boolean(store?.privateAmendmentText(view.runId)));
  function edit() { setDirty(true); setConfirmed(false); setResult(undefined); }
  if (!inspection || !store || checked?.workingTree !== workingTreeSetting) return <>{events}<div className={popupSection}>
    <p role="status">{loadError ?? (repoScan ? issueLabels.repo_scan : "Проверяем окружение Flow…")}</p>
    {(loadError || failed || repoScan) && <button className={primaryButton} type="button" onClick={store?.reconfirm}>Проверить состояние</button>}
  </div></>;

  async function prepare(manual: boolean) {
    if (!store) return;
    const latest = store.getSnapshot();
    if (!latest.visible || !canStart(latest.view) || !validTask || sending.current || startLock !== null) return;
    const bindingVersion = store.bindingVersion();
    sending.current = true;
    setBusy("prepare");
    setConfirmed(false);
    setDirty(true);
    setResult(undefined);
    try {
      const data = await call("prepare", { threadId, task, ...(manual ? {
        paths: { input: paths(input), code: paths(code), tests: paths(tests) }, ...(scenario ? { scenarioId: scenario } : {}),
      } : {}) });
      if ("reason" in data) {
        store.handleBindingRefusal(data.reason, bindingVersion, latest.view?.runId);
        setResult(refusalLabels[data.reason]);
      } else if (data.repo !== inspection?.repo) {
        if (latest.view) store.handleBindingRefusal("binding", bindingVersion, latest.view.runId);
        setResult(refusalLabels.binding);
      }
      else {
        setReceipt(data);
        setShowPaths(true);
        setInput(data.input_paths.join("\n"));
        setCode(data.write_paths.code.join("\n"));
        setTests(data.write_paths.tests.join("\n"));
        setScenario(data.scenario);
        setDirty(false);
      }
    } catch (error) {
      setResult(error instanceof experimental_PluginRpcCallError && error.code === "invalid_input"
        ? "Проверьте текст и относительные пути в форме" : "BB не подтвердил подготовку задачи. Роли не запускались");
    } finally { sending.current = false; setBusy(undefined); }
  }
  async function startRun() {
    if (!store || !inspection) return;
    const latest = store.getSnapshot();
    if (!latest.visible || !canStart(latest.view) || !receipt || !effective || sending.current) return;
    const bindingVersion = store.bindingVersion();
    const id = crypto.randomUUID();
    try {
      const pending = sessionStorage.getItem(startKey);
      if (pending) { setStartLock(pending); return; }
      sessionStorage.setItem(startKey, id);
    } catch { setResult("Браузер не смог сохранить идентификатор запуска. Задача не отправлена"); return; }
    sending.current = true;
    setStartLock(id);
    setBusy("start");
    setConfirmed(false);
    try {
      const state = await call("start", { threadId, requestId: id, preparationId: receipt.preparationId, ...mode });
      if (state === "submitted") composer.experimental_closePopup();
      else if (typeof state === "object") {
        store.handleBindingRefusal(state.reason, bindingVersion, latest.view?.runId);
        if (clearLock(startKey, id)) setStartLock(null);
        if (state.reason === "preparation") setDirty(true);
        setResult(`Задача не отправлена. ${refusalLabels[state.reason]}`);
      } else setResult("Не удалось подтвердить запуск. Повторной отправки не будет. Нажмите \"Проверить отправку\"");
    } catch (error) {
      if (error instanceof experimental_PluginRpcCallError && error.code === "invalid_input") {
        if (clearLock(startKey, id)) setStartLock(null);
        setDirty(true);
        setResult("Задача не отправлена. Подготовьте её заново");
      } else setResult("BB не подтвердил запуск. Повторной отправки не будет. Нажмите \"Проверить отправку\"");
    } finally { sending.current = false; setBusy(undefined); store?.refresh(); }
  }
  return (
    <>{events}<section aria-label="Flow" className={popupSection}>
      {!start && !checkingLaunch && <h2 className="font-semibold">Текущий Flow</h2>}
      {current && <RunNotice view={current} showPhase />}
      {current && hasPatch(current) && <details className="min-w-0 space-y-2 text-xs" key={`${current.runId}/${current.revision}/${epoch}`}
        open={current.phase === "stopped" ? true : undefined}>
        <summary className={`w-fit max-w-full cursor-pointer font-medium ${bannerFocus}`}>Последний результат ·{" "}
          {current.report?.projectApplied ? "Изменения применены" : "Патч сохранён без применения"}</summary>
        <PatchResult store={store} view={current} />
      </details>}
      {(start || checkingLaunch) && <h2 className="font-semibold">Подготовка Flow</h2>}
      {start && <details className="space-y-1.5 text-xs">
        <summary id={modeSummaryId} className={`w-fit max-w-full cursor-pointer font-medium ${bannerFocus}`}>
          Режим · {inspection.workingTree ? "Папка" : "Git HEAD"}{docs && " · Документация"} · {onlyPatch ? "Только патч" : "С применением"}
        </summary>
        {(docs || hasDraftContent(composer.draft)) && <button type="button" aria-pressed={docs}
          className={`${bannerButton} aria-pressed:border-primary aria-pressed:bg-muted`} disabled={startLock !== null || busy !== undefined}
          onClick={() => { setDocs(!docs); setConfirmed(false); }}>Только документация</button>}
        {docs && <p className={muted}>В этом запуске Flow сверит текст с исходниками. В патч попадут только файлы .md и .mdx</p>}
        {inspection.patchOnly
          ? <p className="font-medium">Режим "Только патч" включён в настройках Flow</p>
          : <label className="flex items-start gap-2 font-medium">
            <input type="checkbox" className={`mt-0.5 shrink-0 ${bannerFocus}`} aria-describedby={writeHint}
              checked={patchOnce} disabled={startLock !== null || busy !== undefined}
              onChange={event => { setPatchOnce(event.target.checked); setConfirmed(false); }} />
            Только патч для этого запуска
          </label>}
        <p id={writeHint} role="status">{onlyPatch
          ? <>Flow сохранит <code>result.patch</code> <strong>без изменения файлов проекта</strong>.</>
          : <><strong>После приёмки Flow изменит файлы проекта</strong> и сохранит <code>result.patch</code>.</>}</p>
        <p className={muted}>{inspection.workingTree ? "Flow использует файлы из текущей папки, включая незакоммиченные изменения. Для обычной папки Git не нужен"
          : "Flow использует снимок Git HEAD без незакоммиченных изменений"}</p>
      </details>}
      {checkingLaunch && <p role="status">Проверяем настройки запуска…</p>}
      {current?.phase === "starting" && <p role="status">Flow запускается. Ждём начала первого этапа</p>}
      <ComposerFlow composer={composer} store={store} view={current} workingTree={inspection.workingTree} mode={docs ? { ...mode, docs } : mode}
        modeSummaryId={modeSummaryId} startLock={startLock} setStartLock={setStartLock} finishStart={finishStart} />
      {loadError && <p role="status">{loadError}</p>}
      {(!visible || loadError || current?.phase === "unknown") && <button className={startLock ? button : primaryButton} type="button"
        onClick={loadError ? store.reconfirm : store.refresh}>Проверить состояние</button>}
      {current?.phase === "running" && current.questionId && current.questionsEnabled !== false &&
        (store.hasSentAnswer(current.runId, current.questionId) ? <p role="status">Ответ уже отправляли. Ждём обновления статуса</p>
          : <button className={primaryButton} type="button" onClick={() => composer.experimental_openPopup("flow-question")}>Ответить на вопрос Flow</button>)}
      {showRunInput && <RunInput key={`${view.runId}/${inspection.sentinelOnly}`} composer={composer} store={store}
        runId={view.runId} view={current ?? undefined} inspection={inspection} intent={detail}
        amendmentAllowed={amendmentAllowed && !loadError} />}
      {startLock && start && <p>Пока BB не подтвердит предыдущую отправку, запустить Flow снова нельзя</p>}
      {start && startLock === null && !loadError && !inspection.workingTree && !docs && <details className="space-y-2 border-t border-border pt-2">
        <summary className={`w-fit cursor-pointer text-xs font-medium ${bannerFocus}`}>Расширенные настройки</summary>
        <fieldset className="min-w-0 space-y-2" disabled={busy !== undefined}>
          <legend className="font-medium">Ручная подготовка без вложений</legend>
          <label className="block">Задача<textarea className={field} value={task} rows={4} maxLength={65536}
            onChange={event => { setTask(event.target.value); edit(); }} /></label>
          <p className="text-xs text-muted-foreground">{!task.trim() ? "Опишите задачу, чтобы выбрать пути" : !validTask ? "Сократите текст до 64 КиБ" :
            "Укажите в задаче основной файл, чтобы Flow предложил соседние тесты и зависимости"}</p>
          <div className="flex flex-wrap gap-2">
            <button className={button} type="button" disabled={!validTask} onClick={() => void prepare(false)}>
              {busy === "prepare" ? "Проверяем…" : receipt ? "Предложить пути заново" : "Предложить пути"}
            </button>
            {!showPaths && <button className={button} type="button" onClick={() => setShowPaths(true)}>Указать пути вручную</button>}
          </div>
          {showPaths && <>
            {receipt && <label className="block">Сценарий проверок<select className={field} value={scenario}
              onChange={event => { setScenario(event.target.value); edit(); }}>
              <option value="">Автовыбор</option>
              {receipt.scenarios.map(id => <option key={id} value={id}>{id}</option>)}
            </select></label>}
            <div className="grid gap-2" style={{ gridTemplateColumns: "repeat(auto-fit, minmax(min(100%, 8rem), 1fr))" }}>
              <label className="min-w-0">Чтение<textarea className={field} value={input} rows={3} maxLength={65536}
                onChange={event => { setInput(event.target.value); edit(); }} /></label>
              <label className="min-w-0">Запись кода<textarea className={field} value={code} rows={3} maxLength={65536}
                onChange={event => { setCode(event.target.value); edit(); }} /></label>
              <label className="min-w-0">Запись тестов<textarea className={field} value={tests} rows={3} maxLength={65536}
                onChange={event => { setTests(event.target.value); edit(); }} /></label>
            </div>
            <p className="text-muted-foreground">Укажите по одному пути от корня Git-репозитория на строку. Поле "Чтение" можно оставить пустым. При проверке Flow добавит туда существующие файлы, которые вы указали для записи. Новые файлы указывайте только на запись</p>
            {receipt && (dirty ? <p role="status">Данные в форме изменились. Перед подтверждением проверьте их заново</p> : <div className="space-y-1" role="status">
              <p>{preparationLabels[receipt.issue]}</p>
              <p className="break-all">HEAD: <code>{receipt.head}</code> · вход: {receipt.input_bytes} Б</p>
              <p>Новые файлы{receipt.new_paths.length > 0 ? ":" : " отсутствуют в списках"}</p>
              {receipt.new_paths.length > 0 && <ul className="list-disc pl-5">{receipt.new_paths.map(path => <li className="break-all" key={path}>{path}</li>)}</ul>}
            </div>)}
            <button type="button" className={button} disabled={!validTask} onClick={() => void prepare(true)}>Проверить выбранные пути</button>
            {!dirty && receipt?.ready && <>
              <label className="flex items-start gap-2"><input type="checkbox" checked={confirmed} onChange={event => setConfirmed(event.target.checked)} />
                Подтверждаю задачу, снимок, сценарий и списки файлов</label>
              <button type="button" className={button} aria-describedby={modeSummaryId} disabled={!effective || !visible} onClick={() => void startRun()}>
                {onlyPatch ? "Запустить без применения" : "Запустить с применением"}</button>
            </>}
          </>}
        </fieldset>
      </details>}
      {result && <p role="status">{result}</p>}
      {current !== undefined && !isBindingRefusal(current?.issue) && !repoScan && <details className="space-y-1 text-xs text-muted-foreground">
        <summary className={`w-fit cursor-pointer ${bannerFocus}`}>Папка проекта</summary>
        <p className="break-all">{inspection.repo}</p>
      </details>}
    </section></>
  );
}

export default definePluginApp(app => {
  app.composer.customize({
    id: "flow",
    scopes: ["thread"],
    experimental_popups: [{ id: "flow", label: "Детали Flow", component: FlowPopup },
      { id: "flow-question", label: "Вопрос Flow", component: QuestionPopup },
      { id: "flow-ask", label: "Спросить Flow", component: AskPopup },
      { id: "flow-report-notes", label: "Приватные заметки отчёта", component: ReportNotesPopup },
      { id: "flow-upload", label: "Вложения Flow", component: UploadPopup }],
    banners: [{ id: "flow", chrome: "bare", component: FlowBanner }],
  });
  app.composer.experimental_registerCommand({
    id: "flow", title: "Flow", scopes: ["thread"],
    isAvailable: ({ composer }) => composer.scope.kind === "thread" && composer.scope.environmentId !== null && supportsFlow(composer.selection?.providerId),
    run: ({ composer }) => { composer.experimental_openPopup("flow"); },
  });
});
