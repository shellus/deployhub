import { DurableObject } from "cloudflare:workers";
import {
  parseHostFrame,
  type HelloFrame,
  type Metadata,
  type PublicationStatus,
  type PublishInput,
  type ReceiptFrame,
  type ReceiptStatus,
  type Scope,
} from "./protocol";

const LOG_HEAD_BYTES = 64 * 1024;
const LOG_TAIL_BYTES = 448 * 1024;
const LOG_PAGE_BYTES = 256 * 1024;
const MAX_FRAME_CHARS = 64 * 1024;
const KEEP_PUBLICATIONS = 100;
const KEEP_MS = 7 * 86_400_000;

const ALARM_INTERVAL_MS = 30_000;
/** 执行中断线后等待宿主机重连的宽限期。 */
const LOST_GRACE_MS = 90_000;
/** 宿主机每 45 秒发送一次 ping；超过该时长视为半开连接。 */
const STALE_PING_MS = 150_000;
const MAX_PUBLICATION_MS = 2 * 3600_000;

const CLOSE_REPLACED = 4000;

interface Attachment {
  hostId: string;
  connectedAt: number;
  ready: boolean;
}

type PublicationRow = {
  id: string;
  topic: string;
  branch: string;
  app: string;
  version: string;
  message: string;
  author: string;
  actor: string;
  metadata_json: string;
  status: PublicationStatus;
  target_hosts_json: string;
  log_bytes: number;
  created_at: number;
  completed_at: number | null;
};

type ReceiptRow = {
  publication_id: string;
  host_id: string;
  targeted: number;
  status: ReceiptStatus;
  exit_code: number | null;
  detail: string;
  attempt_id: string;
  last_seq: number;
  log_bytes: number;
  dropped_bytes: number;
  lost_at: number | null;
  started_at: number | null;
  completed_at: number | null;
};

type RetainedRow = {
  topic: string;
  branch: string;
  app: string;
  version: string;
  message: string;
  author: string;
  metadata_json: string;
  publication_id: string;
  updated_at: number;
};

type HostRow = {
  host_id: string;
  subscriptions_json: string;
  baselines_json: string;
  last_seen_at: number;
  app_version: string;
};

const SCHEMA = `
CREATE TABLE IF NOT EXISTS retained_topics (
  topic TEXT PRIMARY KEY, branch TEXT NOT NULL, app TEXT NOT NULL, version TEXT NOT NULL,
  message TEXT NOT NULL, author TEXT NOT NULL, metadata_json TEXT NOT NULL,
  publication_id TEXT NOT NULL, updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS host_states (
  host_id TEXT PRIMARY KEY, subscriptions_json TEXT NOT NULL, baselines_json TEXT NOT NULL,
  last_seen_at INTEGER NOT NULL, app_version TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS publications (
  id TEXT PRIMARY KEY, topic TEXT NOT NULL, branch TEXT NOT NULL, app TEXT NOT NULL, version TEXT NOT NULL,
  message TEXT NOT NULL, author TEXT NOT NULL, actor TEXT NOT NULL, metadata_json TEXT NOT NULL,
  status TEXT NOT NULL, target_hosts_json TEXT NOT NULL, log_bytes INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL, completed_at INTEGER
);
CREATE INDEX IF NOT EXISTS publications_created ON publications (created_at);
CREATE TABLE IF NOT EXISTS publication_receipts (
  publication_id TEXT NOT NULL, host_id TEXT NOT NULL, targeted INTEGER NOT NULL,
  status TEXT NOT NULL, exit_code INTEGER, detail TEXT NOT NULL DEFAULT '',
  attempt_id TEXT NOT NULL DEFAULT '', last_seq INTEGER NOT NULL DEFAULT 0,
  log_bytes INTEGER NOT NULL DEFAULT 0, dropped_bytes INTEGER NOT NULL DEFAULT 0,
  lost_at INTEGER, started_at INTEGER, completed_at INTEGER,
  PRIMARY KEY (publication_id, host_id)
);
CREATE TABLE IF NOT EXISTS publication_log_chunks (
  publication_id TEXT NOT NULL, start_offset INTEGER NOT NULL, byte_length INTEGER NOT NULL,
  host_id TEXT NOT NULL, host_offset INTEGER NOT NULL, text TEXT NOT NULL,
  PRIMARY KEY (publication_id, start_offset)
);
CREATE INDEX IF NOT EXISTS log_chunks_host ON publication_log_chunks (publication_id, host_id, host_offset);
`;

const isTerminal = (s: ReceiptStatus) => s === "succeeded" || s === "failed" || s === "skipped";
const byteLength = (s: string) => new TextEncoder().encode(s).byteLength;

function newPublicationId(now: number): string {
  const random = crypto.getRandomValues(new Uint8Array(8));
  return `pub_${now.toString(36).padStart(9, "0")}${Array.from(random, (b) => b.toString(16).padStart(2, "0")).join("")}`;
}

function publicationView(row: PublicationRow) {
  return {
    id: row.id,
    topic: row.topic,
    branch: row.branch,
    app: row.app,
    version: row.version,
    message: row.message,
    author: row.author,
    actor: row.actor,
    metadata: JSON.parse(row.metadata_json) as Metadata,
    status: row.status,
    target_hosts: JSON.parse(row.target_hosts_json) as string[],
    created_at: row.created_at,
    completed_at: row.completed_at,
  };
}

export class DeployHubCoordinator extends DurableObject<Env> {
  private readonly sql: SqlStorage;
  private readonly waiters = new Map<string, Set<() => void>>();

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    this.sql = ctx.storage.sql;
    this.sql.exec(SCHEMA);
    ctx.setWebSocketAutoResponse(new WebSocketRequestResponsePair("ping", "pong"));
  }

  // ---- HTTP 侧（由 Worker 入口完成鉴权与输入校验后调用） ----

  /** 保留版本来自更晚的 CI 运行时返回 null，避免乱序完成或重复投递使线上回退到旧版本。 */
  async createPublicationUnlessStale(input: PublishInput, actor: string) {
    const [retained] = this.sql
      .exec<RetainedRow>("SELECT * FROM retained_topics WHERE topic = ?", `${input.branch}/${input.app}`)
      .toArray();
    const retainedRun = retained ? Number((JSON.parse(retained.metadata_json) as Metadata).run_id) : NaN;
    if (retainedRun > Number(input.metadata.run_id)) return null;
    return this.createPublication(input, actor);
  }

  async createPublication(input: PublishInput, actor: string) {
    const now = Date.now();
    const topic = `${input.branch}/${input.app}`;
    const id = newPublicationId(now);
    const metadataJson = JSON.stringify(input.metadata);
    const targets = this.readyHosts(now).filter(({ hostId }) => this.subscriptionsOf(hostId).includes(topic));
    const status: PublicationStatus = targets.length > 0 ? "running" : "no_subscribers";

    this.ctx.storage.transactionSync(() => {
      this.sql.exec(
        `INSERT INTO publications (id, topic, branch, app, version, message, author, actor, metadata_json, status, target_hosts_json, created_at, completed_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
        id, topic, input.branch, input.app, input.version, input.message, input.author, actor, metadataJson,
        status, JSON.stringify(targets.map((t) => t.hostId)), now, targets.length > 0 ? null : now,
      );
      for (const { hostId } of targets) {
        this.sql.exec(
          "INSERT INTO publication_receipts (publication_id, host_id, targeted, status) VALUES (?, ?, 1, 'pending')",
          id, hostId,
        );
      }
      this.sql.exec(
        `INSERT OR REPLACE INTO retained_topics (topic, branch, app, version, message, author, metadata_json, publication_id, updated_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
        topic, input.branch, input.app, input.version, input.message, input.author, metadataJson, id, now,
      );
      this.collectGarbage(now);
    });

    const frame = JSON.stringify({
      type: "publish", publication_id: id, topic, branch: input.branch, app: input.app, version: input.version,
      message: input.message, author: input.author, actor, metadata: input.metadata,
    });
    for (const { ws } of targets) this.send(ws, frame);
    if (targets.length > 0) await this.ensureAlarm();
    return publicationView(this.publication(id)!);
  }

  async readPublication(id: string, scope: Scope, offset: number, waitMs: number) {
    const row = this.publication(id);
    if (!row) return null;
    // 越权与不存在返回同样结果，不泄露其他应用的发布单
    if ((scope.apps && !scope.apps.includes(row.app)) || (scope.branch !== null && scope.branch !== row.branch)) return null;
    if (waitMs > 0 && row.status === "running" && row.log_bytes <= offset) await this.waitForChange(id, waitMs);
    return this.publicationSnapshot(id, offset);
  }

  async getStatus(scope: Scope) {
    const visible = (topic: string) => {
      const cut = topic.lastIndexOf("/");
      return (!scope.apps || scope.apps.includes(topic.slice(cut + 1))) && (scope.branch === null || scope.branch === topic.slice(0, cut));
    };
    const now = Date.now();
    const online = new Map(this.readyHosts(now).map((h) => [h.hostId, h.lastSeenAt]));
    const hosts = this.sql
      .exec<HostRow>("SELECT * FROM host_states ORDER BY host_id")
      .toArray()
      .map((h) => ({
        host_id: h.host_id,
        online: online.has(h.host_id),
        last_seen_at: Math.max(h.last_seen_at, online.get(h.host_id) ?? 0),
        app_version: h.app_version,
        subscriptions: (JSON.parse(h.subscriptions_json) as string[]).filter(visible),
        baselines: Object.fromEntries(
          Object.entries(JSON.parse(h.baselines_json) as Record<string, string>).filter(([t]) => visible(t)),
        ),
      }))
      .filter((h) => (scope.apps === null && scope.branch === null) || h.subscriptions.length > 0);

    const topics = this.sql
      .exec<RetainedRow>("SELECT * FROM retained_topics ORDER BY topic")
      .toArray()
      .filter((t) => visible(t.topic))
      .map(({ metadata_json, ...t }) => ({
        ...t,
        metadata: JSON.parse(metadata_json) as Metadata,
        hosts: hosts
          .filter((h) => h.subscriptions.includes(t.topic))
          .map((h) => ({
            host_id: h.host_id,
            online: h.online,
            baseline_version: h.baselines[t.topic] ?? null,
            in_sync: h.baselines[t.topic] === t.version,
            last_receipt: this.lastReceipt(t.topic, h.host_id),
          })),
      }));
    return { server_time: now, hosts, topics };
  }

  private lastReceipt(topic: string, hostId: string) {
    return (
      this.sql
        .exec<{ publication_id: string; version: string; status: ReceiptStatus; exit_code: number | null; completed_at: number | null }>(
          `SELECT r.publication_id, p.version, r.status, r.exit_code, r.completed_at
           FROM publication_receipts r JOIN publications p ON p.id = r.publication_id
           WHERE p.topic = ? AND r.host_id = ? ORDER BY p.created_at DESC, p.rowid DESC LIMIT 1`,
          topic, hostId,
        )
        .toArray()[0] ?? null
    );
  }

  // ---- WebSocket 侧 ----

  async fetch(request: Request): Promise<Response> {
    // X-Deployhub-Host 已由 Worker 入口与 host_token 绑定校验
    const hostId = request.headers.get("X-Deployhub-Host")!;
    const { 0: client, 1: server } = new WebSocketPair();
    this.ctx.acceptWebSocket(server, [hostId]);
    server.serializeAttachment({ hostId, connectedAt: Date.now(), ready: false } satisfies Attachment);
    return new Response(null, { status: 101, webSocket: client });
  }

  async webSocketMessage(ws: WebSocket, data: string | ArrayBuffer): Promise<void> {
    if (ws.readyState !== WebSocket.OPEN) return;
    if (typeof data !== "string" || data.length > MAX_FRAME_CHARS) return ws.close(1009, "frame rejected");
    const frame = parseHostFrame(data);
    if (!frame) return ws.close(1008, "invalid frame");
    const { hostId, ready } = ws.deserializeAttachment() as Attachment;
    if (frame.type === "hello") return this.onHello(ws, hostId, frame);
    if (!ready) return ws.close(1008, "hello required");
    if (frame.type === "baselines") return this.mergeBaselines(hostId, frame.baselines);
    this.onReceipt(ws, hostId, frame);
  }

  async webSocketClose(ws: WebSocket, code: number): Promise<void> {
    this.touchHost(ws);
    try {
      ws.close(code === 1005 || code === 1006 ? 1000 : code);
    } catch {
      // 对端已完成关闭握手
    }
  }

  async webSocketError(ws: WebSocket): Promise<void> {
    this.touchHost(ws);
  }

  private async onHello(ws: WebSocket, hostId: string, hello: HelloFrame): Promise<void> {
    const now = Date.now();
    for (const other of this.ctx.getWebSockets(hostId)) {
      if (other !== ws && other.readyState === WebSocket.OPEN) other.close(CLOSE_REPLACED, "replaced by new connection");
    }
    this.sql.exec(
      `INSERT OR REPLACE INTO host_states (host_id, subscriptions_json, baselines_json, last_seen_at, app_version) VALUES (?, ?, ?, ?, ?)`,
      hostId, JSON.stringify(hello.subscriptions), JSON.stringify(hello.baselines), now, hello.app_version,
    );
    ws.serializeAttachment({ hostId, connectedAt: now, ready: true } satisfies Attachment);

    const active = new Set(hello.active_publications);
    const retained = hello.subscriptions.flatMap((topic) =>
      this.sql.exec<RetainedRow>("SELECT * FROM retained_topics WHERE topic = ?", topic).toArray(),
    );
    const retainedIds = new Set(retained.map((r) => r.publication_id));
    const awaiting = new Set<string>();

    // 对账：宿主机已丢失上下文的未完成回执，要么随保留版本重跑，要么就地终结，不让 CI 空等
    for (const r of this.openReceipts("r.host_id = ?", hostId)) {
      if (active.has(r.publication_id)) {
        this.sql.exec(
          "UPDATE publication_receipts SET lost_at = NULL WHERE publication_id = ? AND host_id = ?",
          r.publication_id, hostId,
        );
      } else if (retainedIds.has(r.publication_id)) {
        this.sql.exec(
          "UPDATE publication_receipts SET lost_at = NULL, status = 'pending' WHERE publication_id = ? AND host_id = ?",
          r.publication_id, hostId,
        );
        awaiting.add(r.publication_id);
      } else if (hello.subscriptions.includes(r.topic)) {
        this.finishReceipt(r.publication_id, hostId, "skipped", 0, "已被更新的版本取代");
      } else {
        this.finishReceipt(r.publication_id, hostId, "failed", 1, "宿主机已不再订阅该主题");
      }
    }

    const progress = [...active].flatMap((id) => {
      const r = this.receipt(id, hostId);
      return r && r.attempt_id ? [{ publication_id: id, attempt_id: r.attempt_id, last_seq: r.last_seq }] : [];
    });
    this.send(
      ws,
      JSON.stringify({
        type: "welcome",
        server_time: now,
        retained: retained.map(({ metadata_json, updated_at, ...r }) => ({
          ...r,
          metadata: JSON.parse(metadata_json),
          awaiting_receipt: awaiting.has(r.publication_id),
        })),
        receipts: progress,
      }),
    );
  }

  private onReceipt(ws: WebSocket, hostId: string, frame: ReceiptFrame): void {
    const { publication_id: id, attempt_id: attemptId } = frame;
    const pub = this.publication(id);
    const ack = () => {
      if (frame.type === "receipt_done") this.send(ws, JSON.stringify({ type: "receipt_ack", publication_id: id, attempt_id: attemptId }));
    };
    const subscriptions = this.subscriptionsOf(hostId);
    // 被取代而跳过的版本并未部署，因此只有 succeeded 计入基线
    if (frame.type === "receipt_done" && frame.status === "succeeded" && subscriptions.includes(frame.topic)) {
      this.mergeBaselines(hostId, { [frame.topic]: frame.version });
    }
    // 发布单可能已被回收；仍需确认，避免宿主机无限补发
    if (!pub || !subscriptions.includes(pub.topic)) return ack();

    let r = this.receipt(id, hostId);
    if (!r) {
      // 离线追平：该主机不在发布时的目标清单内，回执仅作记录，不影响发布单结论
      this.sql.exec(
        "INSERT INTO publication_receipts (publication_id, host_id, targeted, status) VALUES (?, ?, 0, 'pending')",
        id, hostId,
      );
      r = this.receipt(id, hostId)!;
    }
    if (r.attempt_id !== attemptId) {
      if (frame.seq !== 1) return ack();
      this.sql.exec(
        `UPDATE publication_receipts SET attempt_id = ?, last_seq = 0, status = 'pending', exit_code = NULL, detail = '',
         started_at = NULL, completed_at = NULL, lost_at = NULL WHERE publication_id = ? AND host_id = ?`,
        attemptId, id, hostId,
      );
    } else if (frame.seq <= r.last_seq) {
      return ack();
    }
    this.sql.exec(
      "UPDATE publication_receipts SET last_seq = ? WHERE publication_id = ? AND host_id = ?",
      frame.seq, id, hostId,
    );

    if (frame.type === "receipt_start") {
      this.sql.exec(
        "UPDATE publication_receipts SET status = 'running', started_at = ? WHERE publication_id = ? AND host_id = ?",
        Date.now(), id, hostId,
      );
      this.notify(id);
    } else if (frame.type === "receipt_log") {
      this.appendLog(id, hostId, frame.chunk);
      this.notify(id);
    } else {
      this.finishReceipt(id, hostId, frame.status, frame.exit_code, frame.detail);
      ack();
    }
  }

  private appendLog(id: string, hostId: string, text: string): void {
    const size = byteLength(text);
    if (size === 0) return;
    this.sql.exec(
      `INSERT INTO publication_log_chunks (publication_id, start_offset, byte_length, host_id, host_offset, text)
       SELECT p.id, p.log_bytes, ?, r.host_id, r.log_bytes, ? FROM publications p
       JOIN publication_receipts r ON r.publication_id = p.id AND r.host_id = ? WHERE p.id = ?`,
      size, text, hostId, id,
    );
    this.sql.exec("UPDATE publications SET log_bytes = log_bytes + ? WHERE id = ?", size, id);
    this.sql.exec(
      "UPDATE publication_receipts SET log_bytes = log_bytes + ? WHERE publication_id = ? AND host_id = ?",
      size, id, hostId,
    );
    const { log_bytes: total } = this.receipt(id, hostId)!;
    if (total <= LOG_HEAD_BYTES + LOG_TAIL_BYTES) return;
    // 保留头部 64 KiB 与尾部 448 KiB，中间分片直接淘汰；读取端凭 offset 断档得知省略量
    const dropped = this.sql
      .exec<{ byte_length: number }>(
        `DELETE FROM publication_log_chunks WHERE publication_id = ? AND host_id = ?
         AND host_offset + byte_length > ? AND host_offset < ? RETURNING byte_length`,
        id, hostId, LOG_HEAD_BYTES, total - LOG_TAIL_BYTES,
      )
      .toArray()
      .reduce((sum, c) => sum + c.byte_length, 0);
    this.sql.exec(
      "UPDATE publication_receipts SET dropped_bytes = dropped_bytes + ? WHERE publication_id = ? AND host_id = ?",
      dropped, id, hostId,
    );
  }

  private finishReceipt(id: string, hostId: string, status: ReceiptStatus, exitCode: number, detail: string): void {
    const now = Date.now();
    this.sql.exec(
      `UPDATE publication_receipts SET status = ?, exit_code = ?, detail = ?, completed_at = ?, lost_at = NULL
       WHERE publication_id = ? AND host_id = ?`,
      status, exitCode, detail, now, id, hostId,
    );
    // 发布单一旦得出结论便不再改写；断线超时后补到的回执只更新主机自身记录
    if (this.publication(id)?.status === "running") {
      const receipts = this.sql
        .exec<{ status: ReceiptStatus }>("SELECT status FROM publication_receipts WHERE publication_id = ? AND targeted = 1", id)
        .toArray();
      if (receipts.every((r) => isTerminal(r.status))) {
        this.sql.exec(
          "UPDATE publications SET status = ?, completed_at = ? WHERE id = ?",
          receipts.some((r) => r.status === "failed") ? "failed" : "succeeded", now, id,
        );
      }
    }
    this.notify(id);
  }

  // ---- 执行中发布单的看护；没有执行中的发布单时不设置 alarm，保持零空闲计费 ----

  async alarm(): Promise<void> {
    const now = Date.now();
    const alive = new Set(this.readyHosts(now).map((h) => h.hostId));
    for (const r of this.openReceipts("1 = 1")) {
      if (now - r.created_at > MAX_PUBLICATION_MS) {
        this.finishReceipt(r.publication_id, r.host_id, "failed", 124, "发布单超过 2 小时未完成");
      } else if (alive.has(r.host_id)) {
        if (r.lost_at !== null) {
          this.sql.exec(
            "UPDATE publication_receipts SET lost_at = NULL WHERE publication_id = ? AND host_id = ?",
            r.publication_id, r.host_id,
          );
        }
      } else if (r.lost_at === null) {
        this.sql.exec(
          "UPDATE publication_receipts SET lost_at = ? WHERE publication_id = ? AND host_id = ?",
          now, r.publication_id, r.host_id,
        );
      } else if (now - r.lost_at > LOST_GRACE_MS) {
        this.finishReceipt(r.publication_id, r.host_id, "failed", 1, "宿主机断线且未在宽限期内重连");
      }
    }
    if (this.openReceipts("1 = 1").length > 0) await this.ensureAlarm();
  }

  private async ensureAlarm(): Promise<void> {
    if ((await this.ctx.storage.getAlarm()) === null) await this.ctx.storage.setAlarm(Date.now() + ALARM_INTERVAL_MS);
  }

  // ---- 查询与工具 ----

  private publication(id: string): PublicationRow | undefined {
    return this.sql.exec<PublicationRow>("SELECT * FROM publications WHERE id = ?", id).toArray()[0];
  }

  private receipt(id: string, hostId: string): ReceiptRow | undefined {
    return this.sql
      .exec<ReceiptRow>("SELECT * FROM publication_receipts WHERE publication_id = ? AND host_id = ?", id, hostId)
      .toArray()[0];
  }

  /** 执行中发布单里目标主机尚未终结的回执。where 只接受本文件内的常量片段。 */
  private openReceipts(where: string, ...params: string[]) {
    return this.sql
      .exec<ReceiptRow & { topic: string; created_at: number }>(
        `SELECT r.*, p.topic, p.created_at FROM publication_receipts r JOIN publications p ON p.id = r.publication_id
         WHERE p.status = 'running' AND r.targeted = 1 AND r.status IN ('pending', 'running') AND ${where}`,
        ...params,
      )
      .toArray();
  }

  private subscriptionsOf(hostId: string): string[] {
    const row = this.sql
      .exec<{ subscriptions_json: string }>("SELECT subscriptions_json FROM host_states WHERE host_id = ?", hostId)
      .toArray()[0];
    return row ? JSON.parse(row.subscriptions_json) : [];
  }

  private mergeBaselines(hostId: string, baselines: Record<string, string>): void {
    const row = this.sql
      .exec<{ baselines_json: string }>("SELECT baselines_json FROM host_states WHERE host_id = ?", hostId)
      .toArray()[0];
    if (!row) return;
    this.sql.exec(
      "UPDATE host_states SET baselines_json = ? WHERE host_id = ?",
      JSON.stringify({ ...JSON.parse(row.baselines_json), ...baselines }), hostId,
    );
  }

  /** 已完成 hello 且保活未过期的主机连接；半开连接不计入，避免发布单指向已失联主机。 */
  private readyHosts(now: number): { ws: WebSocket; hostId: string; lastSeenAt: number }[] {
    return this.ctx.getWebSockets().flatMap((ws) => {
      const attachment = ws.deserializeAttachment() as Attachment | null;
      if (ws.readyState !== WebSocket.OPEN || !attachment?.ready) return [];
      const pingedAt = this.ctx.getWebSocketAutoResponseTimestamp(ws)?.getTime() ?? 0;
      const lastSeenAt = Math.max(pingedAt, attachment.connectedAt);
      return now - lastSeenAt > STALE_PING_MS ? [] : [{ ws, hostId: attachment.hostId, lastSeenAt }];
    });
  }

  private touchHost(ws: WebSocket): void {
    const { hostId, ready } = ws.deserializeAttachment() as Attachment;
    if (ready) this.sql.exec("UPDATE host_states SET last_seen_at = ? WHERE host_id = ?", Date.now(), hostId);
  }

  private publicationSnapshot(id: string, offset: number) {
    const row = this.publication(id);
    if (!row) return null;
    const logs: { host_id: string; offset: number; text: string }[] = [];
    let nextOffset = Math.min(offset, row.log_bytes);
    let pageBytes = 0;
    for (const c of this.sql.exec<{ start_offset: number; byte_length: number; host_id: string; text: string }>(
      `SELECT start_offset, byte_length, host_id, text FROM publication_log_chunks
       WHERE publication_id = ? AND start_offset + byte_length > ? ORDER BY start_offset LIMIT 1000`,
      id, offset,
    )) {
      if (logs.length > 0 && pageBytes + c.byte_length > LOG_PAGE_BYTES) break;
      logs.push({ host_id: c.host_id, offset: c.start_offset, text: c.text });
      pageBytes += c.byte_length;
      nextOffset = c.start_offset + c.byte_length;
    }
    if (logs.length === 0) nextOffset = row.log_bytes;
    const receipts = this.sql
      .exec<ReceiptRow>("SELECT * FROM publication_receipts WHERE publication_id = ? ORDER BY host_id", id)
      .toArray()
      .map((r) => ({
        host_id: r.host_id,
        targeted: r.targeted === 1,
        status: r.status,
        exit_code: r.exit_code,
        detail: r.detail,
        log_dropped_bytes: r.dropped_bytes,
        started_at: r.started_at,
        completed_at: r.completed_at,
      }));
    return { publication: publicationView(row), receipts, logs, next_offset: nextOffset, log_bytes: row.log_bytes };
  }

  private collectGarbage(now: number): void {
    const expired = this.sql
      .exec<{ id: string }>(
        `SELECT id FROM publications WHERE status != 'running' AND (created_at < ?
         OR id NOT IN (SELECT id FROM publications ORDER BY created_at DESC, rowid DESC LIMIT ?))`,
        now - KEEP_MS, KEEP_PUBLICATIONS,
      )
      .toArray();
    for (const { id } of expired) {
      this.sql.exec("DELETE FROM publication_log_chunks WHERE publication_id = ?", id);
      this.sql.exec("DELETE FROM publication_receipts WHERE publication_id = ?", id);
      this.sql.exec("DELETE FROM publications WHERE id = ?", id);
    }
  }

  private waitForChange(id: string, waitMs: number): Promise<void> {
    return new Promise((resolve) => {
      const set = this.waiters.get(id) ?? new Set();
      this.waiters.set(id, set);
      const done = () => {
        clearTimeout(timer);
        set.delete(done);
        if (set.size === 0) this.waiters.delete(id);
        resolve();
      };
      const timer = setTimeout(done, waitMs);
      set.add(done);
    });
  }

  private notify(id: string): void {
    for (const done of [...(this.waiters.get(id) ?? [])]) done();
  }

  private send(ws: WebSocket, frame: string): void {
    try {
      ws.send(frame);
    } catch {
      // 连接正在关闭；宿主机重连后由 welcome 对账补齐
    }
  }
}
