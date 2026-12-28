import type { BbPluginApi } from "@get-bb/plugin-sdk";
import { attachmentList, type AttachmentRef } from "./attachments.js";

export const commands = [
  { name: "active", summary: "Номер текущего сообщения, состояние запуска и открытый вопрос", usage: "bb flow active [--message-seq N]" },
  { name: "start", summary: "Начать задачу из сообщения. Для запроса только патча всегда указывайте --patch-only.", usage: "bb flow start --message-seq N [--patch-only]" },
  { name: "amend", summary: "Дополнить текущую задачу", usage: "bb flow amend --message-seq N --run-id UUID" },
  { name: "ask", summary: "Задать вопрос, не меняя задачу", usage: "bb flow ask --message-seq N --run-id UUID" },
  { name: "answer", summary: "Ответить на открытый вопрос", usage: "bb flow answer --message-seq N --run-id UUID --question-id ID" },
  { name: "report", summary: "Показать подтверждённый результат запуска", usage: "bb flow report --run-id UUID" },
];

export function chatArgs([action, ...args]: string[]) {
  const command = commands.find(entry => entry.name === action);
  if (!command) return null;
  const patchOnce = action === "start" && args.at(-1) === "--patch-only";
  if (patchOnce) args.pop();
  if (args.includes("--patch-only")) return null;
  const expected = new Set<string>();
  if (action !== "report" && (action !== "active" || args.length)) expected.add("--message-seq");
  if (action !== "active" && action !== "start") expected.add("--run-id");
  if (action === "answer") expected.add("--question-id");
  const flags = new Map<string, string>();
  for (let i = 0; i < args.length; i += 2) {
    if (!args[i + 1] || !expected.delete(args[i])) return null;
    flags.set(args[i], args[i + 1]);
  }
  if (expected.size) return null;
  const seq = flags.get("--message-seq");
  if (seq !== undefined && (!/^[1-9][0-9]*$/u.test(seq) || !Number.isSafeInteger(Number(seq)))) return null;
  return { action, messageSeq: Number(seq), runId: flags.get("--run-id"), questionId: flags.get("--question-id"), patchOnce };
}

export async function chatInput(bb: BbPluginApi, threadId: string, projectId: string, signal?: AbortSignal, expectedSeq?: number) {
  const thread = await bb.sdk.threads.get({ threadId });
  if (thread.id !== threadId || thread.projectId !== projectId || thread.providerId !== "pi" || thread.archivedAt !== null || thread.deletedAt !== null) return null;
  const readMessage = (seq: number) => bb.sdk.threads.message({ threadId, seq, before: 0, after: 0, signal });
  const expected = expectedSeq === undefined ? undefined : await readMessage(expectedSeq);
  const events = await bb.sdk.threads.events.list({ threadId, order: "desc", limit: "100", signal,
    types: ["client/turn/requested", "turn/started", "turn/completed", "turn/input/accepted"] });
  if (events.some(row => row.threadId !== threadId)) return null;
  const closed = new Set(events.flatMap(row => row.type === "turn/completed" && row.scope.kind === "turn" ? [row.scope.turnId] : []));
  const open = events.filter(row => row.type === "turn/started" && row.scope.kind === "turn" && !closed.has(row.scope.turnId));
  if (open.length !== 1 || open[0].scope.kind !== "turn") return null;
  const turnId = open[0].scope.turnId;
  const accepted = events.filter(row => row.type === "turn/input/accepted" && row.scope.kind === "turn" && row.scope.turnId === turnId);
  if (accepted.length !== 1 || accepted[0].type !== "turn/input/accepted") return null;
  const id = accepted[0].data.clientRequestId;
  const requests = events.filter(row => row.type === "client/turn/requested" && row.data.requestId === id);
  const request = requests[0];
  if (!id || requests.length !== 1 || request.type !== "client/turn/requested" || request.scope.kind !== "thread" ||
    request.data.initiator !== "user" || request.data.senderThreadId || request.data.inputGroups?.length || request.seq >= accepted[0].seq) return null;
  if (expectedSeq !== undefined && expectedSeq !== request.seq) return null;
  const { message } = expected ?? await readMessage(request.seq);
  if (message.threadId !== threadId || message.role !== "user" || message.initiator !== "user" || message.senderThreadId ||
    (message.turnId != null && message.turnId !== turnId) || message.messageSeq !== request.seq || message.sourceSeqStart !== request.seq ||
    message.turnRequest.status !== "accepted" || message.turnRequest.isGrouped !== false) return null;
  const parts: string[] = [];
  const attachments: AttachmentRef[] = [];
  for (const item of request.data.input) {
    if (item.visibility === "agent-only") return null;
    if (item.type === "text") { parts.push(item.text); continue; }
    if ((item.type !== "localFile" && item.type !== "localImage") || item.hostId !== undefined ||
      (item.sourceProjectId !== undefined && item.sourceProjectId !== projectId)) return null;
    const name = item.type === "localFile" ? item.name : undefined;
    attachments.push({ path: item.path, name: name ?? item.path.split("/").at(-1)!,
      ...(item.type === "localFile" && item.sizeBytes !== undefined ? { sizeBytes: item.sizeBytes } : {}) });
  }
  if (!attachmentList(attachments) || (message.attachments && (message.attachments.webImages ||
    message.attachments.localFiles + message.attachments.localImages !== attachments.length))) return null;
  return { messageSeq: request.seq, turnId, text: parts.join("\n"), attachments };
}
