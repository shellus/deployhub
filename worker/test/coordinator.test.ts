import { evictDurableObject, reset } from "cloudflare:test";
import { afterEach, describe, expect, it } from "vitest";
import { TOKENS } from "./fixtures";
import { alarmAfter, api, FakeHost, publish, publishOk, read, stub, until } from "./helpers";

afterEach(() => reset());

const finished = (id: string) => until(async () => { const r = await read(id); return r.publication.status !== "running" && r; });

describe("HTTP 入口", () => {
  it("健康检查公开，未知路径与方法受限", async () => {
    const health = await (await api("/api/v1/health", null)).json<any>();
    expect(health.status).toBe("ok");
    expect((await api("/nope")).status).toBe(404);
    expect((await api("/api/v1/publications")).status).toBe(405);
    expect((await api("/api/v1/publications/pub_missing")).status).toBe(404);
  });

  it.each([
    [{ branch: "../main" }], [{ branch: "/main" }], [{ app: "Demo" }], [{ app: "a/b" }], [{ version: "v1;rm" }], [{ version: "" }],
    [{ artifact_url: "https://example.com/x" }], [{ metadata: { url: "https://example.com/x" } }], [{ metadata: { a: {} } }], [{ message: 1 }],
  ])("拒绝不合规输入 %j", async (body) => {
    expect((await publish(body)).status).toBe(400);
  });

  it("请求体上限 64 KiB", async () => {
    expect((await publish({ message: "x".repeat(70_000) })).status).toBe(413);
  });
});

describe("发布与回执", () => {
  it("无在线订阅主机时立即得出 no_subscribers", async () => {
    const pub = await publishOk();
    expect(pub).toMatchObject({ status: "no_subscribers", target_hosts: [] });
  });

  it("多机广播，全部成功才算成功，日志按偏移增量读取", async () => {
    const h1 = await FakeHost.connect();
    const h2 = await FakeHost.connect("prod-node-2", TOKENS.host2);
    const pub = await publishOk({ message: "feat: x", metadata: { migrate: false } });
    expect(pub.target_hosts.sort()).toEqual(["prod-node-1", "prod-node-2"]);
    expect(await h1.next("publish")).toMatchObject({ publication_id: pub.id, version: "v1", metadata: { migrate: false }, actor: "token:ci" });
    await h2.next("publish");

    h1.start(pub.id);
    h1.log(pub.id, "你好\n");
    const first = await until(async () => { const r = await read(pub.id, "?offset=0&wait_ms=2000"); return r.logs.length && r; });
    expect(first.logs).toEqual([{ host_id: "prod-node-1", offset: 0, text: "你好\n" }]);
    expect(first.next_offset).toBe(7);

    h1.done(pub.id);
    expect(await h1.next("receipt_ack")).toMatchObject({ publication_id: pub.id, attempt_id: "a1" });
    expect((await read(pub.id)).publication.status).toBe("running");

    h2.start(pub.id);
    h2.log(pub.id, "ok\n");
    h2.done(pub.id);
    const end = await finished(pub.id);
    expect(end.publication.status).toBe("succeeded");
    expect((await read(pub.id, "?offset=7")).logs).toEqual([{ host_id: "prod-node-2", offset: 7, text: "ok\n" }]);
  });

  it("任一主机失败则发布单失败并保留退出码", async () => {
    const h1 = await FakeHost.connect();
    const h2 = await FakeHost.connect("prod-node-2", TOKENS.host2);
    const pub = await publishOk();
    h1.start(pub.id);
    h1.done(pub.id, "failed", 7, { detail: "健康检查失败" });
    h2.start(pub.id);
    h2.done(pub.id);
    const end = await finished(pub.id);
    expect(end.publication.status).toBe("failed");
    expect(end.receipts[0]).toMatchObject({ host_id: "prod-node-1", status: "failed", exit_code: 7, detail: "健康检查失败" });
    const { topics } = await (await api("/api/v1/status")).json<any>();
    expect(topics[0].hosts.map((h: any) => h.in_sync)).toEqual([false, true]);
  });

  it("长轮询在状态变化时提前返回", async () => {
    const h = await FakeHost.connect();
    const pub = await publishOk();
    const began = Date.now();
    const waiting = read(pub.id, "?wait_ms=20000");
    setTimeout(() => h.start(pub.id), 50);
    expect((await waiting).receipts[0].status).toBe("running");
    expect(Date.now() - began).toBeLessThan(3000);
  });

  it("日志保留头部与尾部，淘汰中段并累计省略量", async () => {
    const h = await FakeHost.connect();
    const pub = await publishOk();
    h.start(pub.id);
    for (let i = 0; i < 100; i++) h.log(pub.id, String(i % 10).repeat(8192));
    h.done(pub.id);
    const end = await finished(pub.id);
    expect(end.log_bytes).toBe(819_200);
    expect(end.receipts[0].log_dropped_bytes).toBe(819_200 - 512 * 1024);
    let offset = 0, received = 0, gaps = 0;
    while (offset < end.log_bytes) {
      const page = await read(pub.id, `?offset=${offset}`);
      for (const c of page.logs) {
        gaps += c.offset - offset;
        offset = c.offset + c.text.length;
        received += c.text.length;
      }
    }
    expect(received).toBe(512 * 1024);
    expect(gaps).toBe(end.receipts[0].log_dropped_bytes);
  });

  it("仅保留最近 100 张发布单", async () => {
    const first = await publishOk();
    for (let i = 0; i < 100; i++) await publishOk({ version: `v${i}` });
    expect((await api(`/api/v1/publications/${first.id}`)).status).toBe(404);
  });
});

describe("连接与离线追平", () => {
  it("保活帧自动应答；hello 前的业务帧与非法帧被断开", async () => {
    const h = await FakeHost.open();
    h.send("ping");
    await h.next("pong");
    h.start("pub_x");
    expect((await until(() => h.closed)).code).toBe(1008);
  });

  it("离线期间的发布经 welcome 下发，追平回执不改写发布单结论", async () => {
    const pub = await publishOk({ version: "v2" });
    const h = await FakeHost.open();
    h.send({ type: "hello", subscriptions: ["main/demo-api", "main/none"], baselines: { "main/demo-api": "v1" } });
    const welcome = await h.next("welcome");
    expect(welcome.retained).toHaveLength(1);
    expect(welcome.retained[0]).toMatchObject({ version: "v2", publication_id: pub.id, awaiting_receipt: false });
    h.start(pub.id);
    h.done(pub.id, "succeeded", 0, { version: "v2" });
    await h.next("receipt_ack");
    const r = await read(pub.id);
    expect(r.publication.status).toBe("no_subscribers");
    expect(r.receipts[0]).toMatchObject({ targeted: false, status: "succeeded" });
    const { hosts } = await (await api("/api/v1/status")).json<any>();
    expect(hosts[0].baselines).toEqual({ "main/demo-api": "v2" });
  });

  it("休眠唤醒后连接、订阅与回执继续有效", async () => {
    const h = await FakeHost.connect();
    await evictDurableObject(stub());
    const pub = await publishOk();
    expect(pub.target_hosts).toEqual(["prod-node-1"]);
    await h.next("publish");
    h.start(pub.id);
    await evictDurableObject(stub());
    h.done(pub.id);
    expect((await finished(pub.id)).publication.status).toBe("succeeded");
  });

  it("执行中断线重连后按 seq 去重续传", async () => {
    const h = await FakeHost.connect();
    const pub = await publishOk();
    h.start(pub.id);
    h.log(pub.id, "one\n");
    await until(async () => (await read(pub.id)).log_bytes === 4);

    const again = await FakeHost.open();
    again.send({ type: "hello", subscriptions: ["main/demo-api"], baselines: {}, active_publications: [pub.id] });
    expect((await again.next("welcome")).receipts).toEqual([{ publication_id: pub.id, attempt_id: "a1", last_seq: 2 }]);
    expect((await until(() => h.closed)).code).toBe(4000);
    again.start(pub.id);
    again.log(pub.id, "one\n");
    again.log(pub.id, "two\n");
    again.done(pub.id);
    const end = await finished(pub.id);
    expect(end.logs.map((l: any) => l.text).join("")).toBe("one\ntwo\n");
    expect(end.publication.status).toBe("succeeded");
  });

  it("宿主机进程重启丢失上下文时要求重跑保留版本", async () => {
    const h = await FakeHost.connect();
    const pub = await publishOk();
    h.start(pub.id);
    await until(async () => (await read(pub.id)).receipts[0].status === "running");
    const again = await FakeHost.open();
    again.send({ type: "hello", subscriptions: ["main/demo-api"], baselines: {} });
    expect((await again.next("welcome")).retained[0].awaiting_receipt).toBe(true);
    again.start(pub.id, "a2");
    again.done(pub.id, "succeeded", 0, { attempt_id: "a2" });
    expect((await finished(pub.id)).publication.status).toBe("succeeded");
  });

  it("重启期间又有新版本时，旧发布单以 skipped 终结", async () => {
    const h = await FakeHost.connect();
    const old = await publishOk({ version: "v1" });
    await h.next("publish");
    await publishOk({ version: "v2" });
    const again = await FakeHost.open();
    again.send({ type: "hello", subscriptions: ["main/demo-api"], baselines: {} });
    expect((await again.next("welcome")).retained[0]).toMatchObject({ version: "v2", awaiting_receipt: true });
    expect((await finished(old.id)).receipts[0].status).toBe("skipped");
  });

  it("断线超过宽限期判定失败，宽限期内不误判", async () => {
    const h = await FakeHost.connect();
    const pub = await publishOk();
    h.start(pub.id);
    await until(async () => (await read(pub.id)).receipts[0].status === "running");
    await alarmAfter();
    expect((await read(pub.id)).publication.status).toBe("running");
    h.ws.close(1000);
    await until(async () => !(await (await api("/api/v1/status")).json<any>()).hosts[0].online);
    await alarmAfter();
    expect((await read(pub.id)).publication.status).toBe("running");
    await alarmAfter("UPDATE publication_receipts SET lost_at = lost_at - 100000");
    const end = await read(pub.id);
    expect(end.publication.status).toBe("failed");
    expect(end.receipts[0].detail).toContain("断线");
  });
});
