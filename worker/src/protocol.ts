// 协议模型与输入校验；契约见 docs/dev-spec/protocol.md

export const MAX_BODY_BYTES = 64 * 1024;
export const MAX_WAIT_MS = 20_000;

const BRANCH_RE = /^[a-zA-Z0-9._/-]{1,64}$/;
const APP_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const VERSION_RE = /^[a-zA-Z0-9._+-]{1,64}$/;

export const isBranch = (v: unknown): v is string =>
  typeof v === "string" && BRANCH_RE.test(v) && !v.includes("..") && !v.startsWith("/") && !v.endsWith("/");
export const isApp = (v: unknown): v is string => typeof v === "string" && APP_RE.test(v);
export const isVersion = (v: unknown): v is string => typeof v === "string" && VERSION_RE.test(v);
export const isHostId = isApp;

/** 应用名不含斜杠，因此以最后一个斜杠切分主题。 */
export function isTopic(v: unknown): v is string {
  if (typeof v !== "string") return false;
  const cut = v.lastIndexOf("/");
  return cut > 0 && isBranch(v.slice(0, cut)) && isApp(v.slice(cut + 1));
}

export type Metadata = Record<string, string | number | boolean>;
export type ReceiptStatus = "pending" | "running" | "succeeded" | "failed" | "skipped";
export type PublicationStatus = "running" | "succeeded" | "failed" | "no_subscribers";

export interface PublishInput {
  branch: string;
  app: string;
  version: string;
  message: string;
  author: string;
  metadata: Metadata;
  /** 为 true 时，若主题已发布过 run_id 更大的构建则拒绝本次发布。 */
  reject_stale: boolean;
}

/** 访问范围；null 表示不限制。 */
export interface Scope {
  apps: string[] | null;
  branch: string | null;
}

export class HttpError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
  ) {
    super(message);
  }
}

const invalid = (message: string) => new HttpError(400, "invalid_request", message);

const cleanText = (v: string) => v.replace(/[\u0000-\u0008\u000b-\u001f\u007f]/g, " ").trim();

function optionalText(body: Record<string, unknown>, key: string, max: number): string {
  const v = body[key];
  if (v === undefined || v === null) return "";
  if (typeof v !== "string") throw invalid(`${key} 必须是字符串`);
  if (v.length > max) throw invalid(`${key} 不得超过 ${max} 个字符`);
  return cleanText(v);
}

function parseMetadata(v: unknown): Metadata {
  if (v === undefined || v === null) return {};
  if (typeof v !== "object" || Array.isArray(v)) throw invalid("metadata 必须是对象");
  const entries = Object.entries(v);
  if (entries.length > 32) throw invalid("metadata 最多 32 项");
  for (const [key, value] of entries) {
    if (!/^[a-zA-Z0-9_.-]{1,64}$/.test(key)) throw invalid("metadata 键名不合规");
    if (typeof value === "string") {
      if (value.length > 256) throw invalid(`metadata.${key} 不得超过 256 个字符`);
      if (value.includes("://")) throw invalid(`metadata.${key} 不得携带 URL`);
    } else if (typeof value !== "number" && typeof value !== "boolean") {
      throw invalid(`metadata.${key} 只允许字符串、数字或布尔值`);
    }
  }
  return Object.fromEntries(entries) as Metadata;
}

const PUBLISH_FIELDS = new Set(["branch", "app", "version", "message", "author", "metadata", "reject_stale"]);

export function parsePublishInput(raw: unknown): PublishInput {
  if (typeof raw !== "object" || raw === null || Array.isArray(raw)) throw invalid("请求体必须是 JSON 对象");
  const body = raw as Record<string, unknown>;
  const unknown = Object.keys(body).find((k) => !PUBLISH_FIELDS.has(k));
  if (unknown !== undefined) throw invalid(`不支持的字段: ${unknown.slice(0, 64)}`);
  const { branch, app, version } = body;
  if (!isBranch(branch)) throw invalid("branch 不合规");
  if (!isApp(app)) throw invalid("app 不合规");
  if (!isVersion(version)) throw invalid("version 不合规");
  const metadata = parseMetadata(body.metadata);
  const rejectStale = body.reject_stale ?? false;
  if (typeof rejectStale !== "boolean") throw invalid("reject_stale 必须是布尔值");
  if (rejectStale && !/^\d{1,15}$/.test(String(metadata.run_id ?? ""))) throw invalid("reject_stale 需要数字形式的 metadata.run_id");
  return {
    branch,
    app,
    version,
    message: optionalText(body, "message", 1024),
    author: optionalText(body, "author", 128),
    metadata,
    reject_stale: rejectStale,
  };
}

// ---- 宿主机 -> 中继总台 ----

export interface HelloFrame {
  type: "hello";
  app_version: string;
  subscriptions: string[];
  baselines: Record<string, string>;
  active_publications: string[];
}

interface ReceiptFrameBase {
  publication_id: string;
  /** 单次执行的唯一标识，与 seq 一起用于重连补发去重。 */
  attempt_id: string;
  seq: number;
}
export interface ReceiptStartFrame extends ReceiptFrameBase {
  type: "receipt_start";
}
export interface ReceiptLogFrame extends ReceiptFrameBase {
  type: "receipt_log";
  chunk: string;
}
export interface ReceiptDoneFrame extends ReceiptFrameBase {
  type: "receipt_done";
  topic: string;
  version: string;
  status: "succeeded" | "failed" | "skipped";
  exit_code: number;
  detail: string;
}
export type ReceiptFrame = ReceiptStartFrame | ReceiptLogFrame | ReceiptDoneFrame;
export type HostFrame = HelloFrame | ReceiptFrame | { type: "baselines"; baselines: Record<string, string> };

const isId = (v: unknown): v is string => typeof v === "string" && /^[a-zA-Z0-9_-]{1,64}$/.test(v);

function parseBaselines(v: unknown): Record<string, string> | null {
  if (typeof v !== "object" || v === null || Array.isArray(v)) return null;
  const entries = Object.entries(v);
  return entries.every(([t, ver]) => isTopic(t) && isVersion(ver)) ? (Object.fromEntries(entries) as Record<string, string>) : null;
}

/** 解析宿主机业务帧；任何不合规输入返回 null，由调用方断开连接。 */
export function parseHostFrame(text: string): HostFrame | null {
  let f: Record<string, unknown>;
  try {
    f = JSON.parse(text);
  } catch {
    return null;
  }
  if (typeof f !== "object" || f === null) return null;
  if (f.type === "hello") {
    const baselines = parseBaselines(f.baselines ?? {});
    const active = f.active_publications ?? [];
    if (!Array.isArray(f.subscriptions) || f.subscriptions.length > 200 || !f.subscriptions.every(isTopic)) return null;
    if (!baselines || !Array.isArray(active) || !active.every(isId)) return null;
    return {
      type: "hello",
      app_version: typeof f.app_version === "string" ? f.app_version.slice(0, 64) : "",
      subscriptions: [...new Set(f.subscriptions as string[])],
      baselines,
      active_publications: active,
    };
  }
  if (f.type === "baselines") {
    const baselines = parseBaselines(f.baselines);
    return baselines && { type: "baselines", baselines };
  }
  if (!isId(f.publication_id) || !isId(f.attempt_id) || !Number.isSafeInteger(f.seq) || (f.seq as number) < 1) return null;
  const base = { publication_id: f.publication_id, attempt_id: f.attempt_id, seq: f.seq as number };
  switch (f.type) {
    case "receipt_start":
      return { type: "receipt_start", ...base };
    case "receipt_log":
      return typeof f.chunk === "string" ? { type: "receipt_log", ...base, chunk: f.chunk } : null;
    case "receipt_done": {
      const { status, exit_code, topic, version } = f;
      if (status !== "succeeded" && status !== "failed" && status !== "skipped") return null;
      if (!Number.isSafeInteger(exit_code) || !isTopic(topic) || !isVersion(version)) return null;
      const detail = typeof f.detail === "string" ? f.detail.slice(0, 2048) : "";
      return { type: "receipt_done", ...base, topic, version, status, exit_code: exit_code as number, detail };
    }
    default:
      return null;
  }
}
