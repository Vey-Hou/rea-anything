import { unsupportedText } from "./format";
import type { Job, Listing } from "./types";

export const defaultMaxUploadBytes = 100 * 1024 * 1024;

export class ApiError extends Error {
  readonly status: number;
  readonly retryAfter: number | undefined;
  readonly kind: string | undefined;
  readonly supported: readonly string[];

  constructor(status: number, message: string, retryAfter?: number, kind?: string, supported: readonly string[] = []) {
    super(message);
    this.status = status;
    this.retryAfter = retryAfter;
    this.kind = kind;
    this.supported = supported;
  }
}

interface Created {
  job_id: string;
  reused?: boolean;
}

export interface Submitted {
  jobId: string;
  reused: boolean;
}

export interface SubmitOptions {
  onProgress?: ProgressListener;
  store?: ResumeStore | undefined;
  rerun?: boolean;
}

function submitted(created: Created): Submitted {
  return { jobId: created.job_id, reused: created.reused === true };
}

async function parse<T>(response: Response): Promise<T> {
  if (response.ok) {
    return (await response.json()) as T;
  }
  let message = "请求失败";
  let kind: string | undefined;
  let supported: string[] = [];
  try {
    const body = (await response.json()) as { error?: unknown; kind?: unknown; supported?: unknown };
    if (typeof body.error === "string") message = body.error;
    if (typeof body.kind === "string" && body.kind !== "") kind = body.kind;
    if (Array.isArray(body.supported)) supported = body.supported.filter((item): item is string => typeof item === "string");
  } catch {
    message = "请求失败";
  }
  const retry = Number(response.headers.get("Retry-After"));
  throw new ApiError(response.status, message, Number.isFinite(retry) && retry > 0 ? retry : undefined, kind, supported);
}

export const singleRequestBytes = 32 * 1024 * 1024;
const partAttempts = 5;
const resumePrefix = "rea-upload:";

interface Session {
  upload_id: string;
  size: number;
  received: number;
  part_bytes: number;
}

export interface ResumeStore {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
  removeItem(key: string): void;
}

export type ProgressListener = (sentBytes: number, totalBytes: number) => void;

interface Outgoing {
  method: string;
  headers: Record<string, string>;
  body: Blob | FormData;
}

type ByteListener = (sentBytes: number) => void;

function xhrResponse(xhr: XMLHttpRequest): Response {
  const headers = new Headers();
  const retry = xhr.getResponseHeader("Retry-After");
  if (retry) headers.set("Retry-After", retry);
  const empty = xhr.status === 204 || xhr.status === 205 || xhr.status === 304;
  return new Response(empty ? null : xhr.responseText, { status: xhr.status, headers });
}

function sendWithXhr(url: string, outgoing: Outgoing, onBytes: ByteListener): Promise<Response> {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open(outgoing.method, url);
    for (const [name, value] of Object.entries(outgoing.headers)) xhr.setRequestHeader(name, value);
    xhr.upload.onprogress = (event) => onBytes(event.loaded);
    xhr.onload = () => {
      if (xhr.status < 200 || xhr.status > 599) reject(new TypeError("upload failed"));
      else resolve(xhrResponse(xhr));
    };
    xhr.onerror = () => reject(new TypeError("network error"));
    xhr.onabort = () => reject(new TypeError("upload aborted"));
    xhr.ontimeout = () => reject(new TypeError("upload timed out"));
    xhr.send(outgoing.body);
  });
}

function send(url: string, outgoing: Outgoing, onBytes?: ByteListener): Promise<Response> {
  if (onBytes && typeof XMLHttpRequest !== "undefined") return sendWithXhr(url, outgoing, onBytes);
  return fetch(url, outgoing);
}

function resumeKey(file: File): string {
  return `${resumePrefix}${file.name}:${file.size}:${file.lastModified}`;
}

function validSession(value: unknown, size: number): value is Session {
  if (typeof value !== "object" || value === null) return false;
  const session = value as Partial<Session>;
  return (
    typeof session.upload_id === "string" &&
    session.size === size &&
    typeof session.received === "number" &&
    session.received >= 0 &&
    session.received <= size &&
    typeof session.part_bytes === "number" &&
    session.part_bytes > 0
  );
}

async function sessionState(id: string, size: number): Promise<Session | undefined> {
  const response = await fetch(`/api/uploads/sessions/${encodeURIComponent(id)}`, { cache: "no-store" });
  if (!response.ok) return undefined;
  const body: unknown = await response.json();
  return validSession(body, size) ? body : undefined;
}

async function openSession(file: File, store: ResumeStore | undefined): Promise<Session> {
  const remembered = store?.getItem(resumeKey(file));
  if (remembered) {
    const resumed = await sessionState(remembered, file.size).catch(() => undefined);
    if (resumed) return resumed;
    store?.removeItem(resumeKey(file));
  }
  const created = await parse<Session>(
    await fetch("/api/uploads/sessions", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ filename: file.name, size: file.size }),
    }),
  );
  if (!validSession(created, file.size)) throw new ApiError(502, "the server answered with an unusable upload session");
  store?.setItem(resumeKey(file), created.upload_id);
  return created;
}

async function sendPart(session: Session, file: File, onProgress: ProgressListener | undefined): Promise<number> {
  const start = session.received;
  const end = Math.min(start + session.part_bytes, file.size);
  const onBytes = onProgress ? (sent: number) => onProgress(start + Math.min(sent, end - start), file.size) : undefined;
  const response = await send(
    `/api/uploads/sessions/${encodeURIComponent(session.upload_id)}`,
    {
      method: "PUT",
      headers: { "Content-Type": "application/octet-stream", "Upload-Offset": String(start) },
      body: file.slice(start, end),
    },
    onBytes,
  );
  if (response.ok || response.status === 409) {
    const body: unknown = await response.json();
    if (validSession(body, file.size)) return body.received;
    throw new ApiError(502, "the server answered with an unusable upload session");
  }
  return parse<never>(response);
}

function retryable(error: unknown): boolean {
  return !(error instanceof ApiError) || error.status >= 500 || error.status === 400;
}

async function uploadInParts(file: File, onProgress: ProgressListener | undefined, store: ResumeStore | undefined, rerun: boolean): Promise<Submitted> {
  const session = await openSession(file, store);
  onProgress?.(session.received, file.size);
  let failures = 0;
  while (session.received < file.size) {
    try {
      session.received = await sendPart(session, file, onProgress);
      failures = 0;
    } catch (error) {
      failures += 1;
      if (!retryable(error) || failures >= partAttempts) {
        if (!retryable(error)) store?.removeItem(resumeKey(file));
        throw error;
      }
      const current = await sessionState(session.upload_id, file.size).catch(() => undefined);
      if (current) session.received = current.received;
    }
    onProgress?.(session.received, file.size);
  }
  const created = await parse<Created>(
    await fetch(`/api/uploads/sessions/${encodeURIComponent(session.upload_id)}/complete${rerun ? "?rerun=1" : ""}`, { method: "POST", headers: {} }),
  ).finally(() => store?.removeItem(resumeKey(file)));
  return submitted(created);
}

function browserStore(): ResumeStore | undefined {
  try {
    return typeof window === "undefined" ? undefined : window.localStorage;
  } catch {
    return undefined;
  }
}

export async function submitFile(file: File, options: SubmitOptions = {}): Promise<Submitted> {
  const store = "store" in options ? options.store : browserStore();
  const rerun = options.rerun === true;
  if (file.size > singleRequestBytes) return uploadInParts(file, options.onProgress, store, rerun);
  const form = new FormData();
  form.append("file", file);
  const onProgress = options.onProgress;
  onProgress?.(0, file.size);
  const onBytes = onProgress ? (sent: number) => onProgress(Math.min(sent, file.size), file.size) : undefined;
  return submitted(await parse<Created>(await send(rerun ? "/api/uploads?rerun=1" : "/api/uploads", { method: "POST", body: form, headers: {} }, onBytes)));
}

export async function uploadFile(file: File, onProgress?: ProgressListener, store: ResumeStore | undefined = browserStore()): Promise<string> {
  const options: SubmitOptions = { store };
  if (onProgress) options.onProgress = onProgress;
  return (await submitFile(file, options)).jobId;
}



export async function retryJob(id: string): Promise<string> {
  const created = await parse<Created>(await fetch(`/api/jobs/${encodeURIComponent(id)}/retry`, { method: "POST" }));
  return created.job_id;
}

export function retryErrorText(error: unknown): string {
  if (!(error instanceof ApiError)) return "重试失败，请检查网络后重试。";
  switch (error.status) {
    case 451:
      return takenDownText;
    case 410:
      return "原始文件已过期销毁，请重新上传。";
    case 409:
      return "当前状态不可重试。";
    case 404:
      return "未找到该分析，或无权操作。";
    case 429:
    case 503:
      return uploadErrorText(error);
    default:
      return "重试失败，请稍后重试。";
  }
}

export async function fetchJob(id: string): Promise<Job> {
  return parse<Job>(await fetch(`/api/jobs/${encodeURIComponent(id)}`, { cache: "no-store" }));
}

export async function deleteJob(id: string): Promise<void> {
  const response = await fetch(`/api/jobs/${encodeURIComponent(id)}`, { method: "DELETE" });
  if (!response.ok) await parse<never>(response);
}

export async function fetchMine(): Promise<Listing[]> {
  const body = await parse<{ jobs: Listing[] }>(await fetch("/api/mine", { cache: "no-store" }));
  return body.jobs;
}

export interface Intake {
  queued: number;
  running: number | undefined;
  waitSeconds: number | undefined;
  ownKeyWaitSeconds: number | undefined;
  accepted: string[];
  maxUploadBytes: number;
  links: boolean;
}

function count(value: unknown): number | undefined {
  return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : undefined;
}

export async function fetchIntake(): Promise<Intake> {
  const body = await parse<{
    queued?: unknown;
    running?: unknown;
    wait_seconds?: unknown;
    own_key_wait_seconds?: unknown;
    accepted?: unknown;
    max_upload_bytes?: unknown;
    links?: unknown;
  }>(await fetch("/api/queue", { cache: "no-store" }));
  return {
    queued: typeof body.queued === "number" ? body.queued : 0,
    running: count(body.running),
    waitSeconds: count(body.wait_seconds),
    ownKeyWaitSeconds: count(body.own_key_wait_seconds),
    accepted: Array.isArray(body.accepted) ? body.accepted.filter((item): item is string => typeof item === "string") : [],
    maxUploadBytes: typeof body.max_upload_bytes === "number" && body.max_upload_bytes > 0 ? body.max_upload_bytes : defaultMaxUploadBytes,
    links: body.links === true,
  };
}

export function isFormatRefusal(error: unknown): boolean {
  return error instanceof ApiError && error.status === 415;
}

export const takenDownText = "该文件此前因举报已被下架，不再接受分析。如有异议请发邮件至 hello@wqu.guru。";

export function uploadErrorText(error: unknown): string {
  if (!(error instanceof ApiError)) return "上传失败，请检查网络后重试。";
  switch (error.status) {
    case 451:
      return takenDownText;
    case 413:
      return "文件过大，超出大小上限。";
    case 415:
      return unsupportedText(error.kind);
    case 429:
      if (error.message.includes("already")) return "已有分析任务正在排队或运行中，请等待其结束。";
      if (error.message.includes("network")) return "当前网络上传过于频繁，请一小时后重试。";
      return "达到本机任务限制，请稍后重试。";
    case 503:
      return "当前排队人数较多，请稍后重试。";
    case 507:
      return "服务器存储空间不足，暂无法接收新文件，请稍后重试。";
    case 400:
      return error.message.includes("key") ? "DeepSeek 密钥配置有误。" : "文件无法读取，请更换文件重试。";
    default:
      return "上传失败，请稍后重试。";
  }
}
