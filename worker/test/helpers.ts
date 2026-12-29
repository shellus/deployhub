import { env, exports } from "cloudflare:workers";
import { runDurableObjectAlarm, runInDurableObject } from "cloudflare:test";
import { TOKENS } from "./fixtures";

export const stub = () => env.COORDINATOR.getByName("main");

export function api(path: string, token: string | null = TOKENS.publish, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers);
  if (token) headers.set("Authorization", `Bearer ${token}`);
  return exports.default.fetch(new Request(`https://cd.example.com${path}`, { ...init, headers }));
}

export const publish = (body: Record<string, unknown> = {}, token: string = TOKENS.publish) =>
  api("/api/v1/publications", token, {
    method: "POST",
    body: JSON.stringify({ branch: "main", app: "demo-api", version: "v1", ...body }),
  });

export async function publishOk(body: Record<string, unknown> = {}): Promise<any> {
  const res = await publish(body);
  if (res.status !== 201) throw new Error(`publish ${res.status}: ${await res.text()}`);
  return (await res.json<any>()).publication;
}

export const read = async (id: string, query = ""): Promise<any> => (await api(`/api/v1/publications/${id}${query}`)).json();

export class FakeHost {
  readonly frames: any[] = [];
  closed: { code: number } | null = null;
  private seq = 0;
  private constructor(readonly ws: WebSocket) {
    ws.addEventListener("message", (e) => {
      this.frames.push(e.data === "pong" ? "pong" : JSON.parse(e.data as string));
    });
    ws.addEventListener("close", (e) => {
      this.closed = { code: e.code };
    });
    ws.accept();
  }

  static async open(id = "prod-node-1", token = TOKENS.host1): Promise<FakeHost> {
    const res = await api("/ws", token, { headers: { Upgrade: "websocket", "X-Deployhub-Host": id } });
    if (!res.webSocket) throw new Error(`upgrade failed: ${res.status}`);
    return new FakeHost(res.webSocket);
  }

  static async connect(id = "prod-node-1", token = TOKENS.host1, hello: Record<string, unknown> = {}): Promise<FakeHost> {
    const host = await FakeHost.open(id, token);
    host.send({ type: "hello", app_version: "test", subscriptions: ["main/demo-api"], baselines: {}, ...hello });
    await host.next("welcome");
    return host;
  }

  send(frame: unknown): void {
    this.ws.send(typeof frame === "string" ? frame : JSON.stringify(frame));
  }

  async next(type: string): Promise<any> {
    return until(() => {
      const i = this.frames.findIndex((f) => f === type || f.type === type);
      return i >= 0 ? this.frames.splice(i, 1)[0] : undefined;
    });
  }

  start(id: string, attempt = "a1"): void {
    this.seq = 1;
    this.send({ type: "receipt_start", publication_id: id, attempt_id: attempt, seq: 1 });
  }
  log(id: string, chunk: string, attempt = "a1"): void {
    this.send({ type: "receipt_log", publication_id: id, attempt_id: attempt, seq: ++this.seq, chunk });
  }
  done(id: string, status = "succeeded", exit_code = 0, extra: Record<string, unknown> = {}): void {
    this.send({
      type: "receipt_done", publication_id: id, attempt_id: "a1", seq: ++this.seq,
      topic: "main/demo-api", version: "v1", status, exit_code, ...extra,
    });
  }
}

export async function until<T>(probe: () => T | undefined | false | null | Promise<T | undefined | false | null>): Promise<T> {
  for (let i = 0; i < 300; i++) {
    const v = await probe();
    if (v) return v;
    await new Promise((r) => setTimeout(r, 10));
  }
  throw new Error("等待超时");
}

/** 让目标表中的时间字段回拨，再触发 alarm，避免测试真实等待。 */
export async function alarmAfter(sql?: string): Promise<void> {
  if (sql) await runInDurableObject(stub(), (_i, state) => void state.storage.sql.exec(sql));
  if (!(await runDurableObjectAlarm(stub()))) throw new Error("没有已设置的 alarm");
}
