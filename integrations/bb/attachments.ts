import { randomUUID } from "node:crypto";
import { record, unsigned } from "./journal.js";

export const bundleLimit = 8 * 1024 * 1024;
export type AttachmentRef = { path: string; name: string; sourceProjectId?: string; sizeBytes?: number };
type AttachmentBytes = { bytes: Uint8Array; sizeBytes: number; mimeType: string };

export function attachmentList(value: unknown): value is AttachmentRef[] {
  return Array.isArray(value) && value.length <= 8 && value.every(item => record(item) &&
    Object.keys(item).every(key => ["path", "name", "sourceProjectId", "sizeBytes"].includes(key)) &&
    typeof item.path === "string" && item.path.length <= 1024 && !/[\\\p{Cc}]|^[A-Za-z]:/u.test(item.path) &&
    item.path.split("/").every(part => part && part !== "." && part !== "..") &&
    typeof item.name === "string" && item.name.length > 0 && Buffer.byteLength(item.name) <= 255 &&
    !/[/\\\p{Cc}\uD800-\uDFFF]/u.test(item.name) && !item.name.includes(":") && ![".", "..", ".git"].includes(item.name.toLowerCase()) &&
    (item.sourceProjectId === undefined || (typeof item.sourceProjectId === "string" && item.sourceProjectId.length <= 128)) &&
    (item.sizeBytes === undefined || unsigned(item.sizeBytes)));
}

export class AttachmentError extends Error {
  constructor(readonly index: number, readonly reason: "attachment_scope" | "attachment_missing" | "attachment_limit") { super(reason); }
}

export async function makeBundle(text: string, refs: readonly AttachmentRef[], projectId: string,
  read: (path: string) => Promise<AttachmentBytes>): Promise<string> {
  let total = 0;
  const files = [];
  for (const [index, ref] of refs.entries()) {
    if (ref.sourceProjectId !== undefined && ref.sourceProjectId !== projectId) throw new AttachmentError(index, "attachment_scope");
    if ((ref.sizeBytes ?? 0) > bundleLimit - total) throw new AttachmentError(index, "attachment_limit");
    let file: AttachmentBytes;
    try { file = await read(ref.path); }
    catch { throw new AttachmentError(index, "attachment_missing"); }
    if (!(file.bytes instanceof Uint8Array) || file.sizeBytes !== file.bytes.byteLength ||
      (ref.sizeBytes && ref.sizeBytes !== file.sizeBytes)) throw new AttachmentError(index, "attachment_missing");
    total += file.sizeBytes;
    if (total > bundleLimit) throw new AttachmentError(index, "attachment_limit");
    const mimeType = file.mimeType.split(";", 1)[0].trim().toLowerCase();
    const mime = /^[a-z0-9][a-z0-9.+-]{0,62}\/[a-z0-9][a-z0-9.+-]{0,62}$/u.test(mimeType) ? mimeType : "application/octet-stream";
    const bytes = Buffer.from(file.bytes);
    files.push({ id: randomUUID(), name: ref.name, mime, size: bytes.length,
      data: bytes.toString("base64") });
  }
  const bundle = JSON.stringify({ version: 1, text, files });
  if (Buffer.byteLength(bundle) > 12 * 1024 * 1024) throw new AttachmentError(Math.max(0, files.length - 1), "attachment_limit");
  return bundle;
}
