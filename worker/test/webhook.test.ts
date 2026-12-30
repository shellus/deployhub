import { describe, expect, it } from "vitest";
import { WEBHOOK_SECRET } from "./fixtures";
import { api, FakeHost, publish, publishOk } from "./helpers";

async function sign(body: string, secret = WEBHOOK_SECRET): Promise<string> {
  const enc = new TextEncoder();
  const key = await crypto.subtle.importKey("raw", enc.encode(secret), { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const mac = new Uint8Array(await crypto.subtle.sign("HMAC", key, enc.encode(body)));
  return `sha256=${[...mac].map((b) => b.toString(16).padStart(2, "0")).join("")}`;
}

function payload(run: Record<string, unknown> = {}, repository = "example-org/demo-api", action = "completed") {
  return {
    action,
    repository: { full_name: repository, default_branch: "main" },
    workflow_run: {
      id: 2000, run_attempt: 1, name: "ci", path: ".github/workflows/ci.yml", event: "push", conclusion: "success",
      head_branch: "main", head_sha: "abc123", head_repository: { full_name: repository },
      head_commit: { message: "feat: 标题\n\n正文" }, actor: { login: "octocat" }, ...run,
    },
  };
}

async function deliver(body: unknown, headers: Record<string, string> = {}): Promise<Response> {
  const raw = JSON.stringify(body);
  return api("/api/v1/webhooks/github", null, {
    method: "POST",
    body: raw,
    headers: { "X-GitHub-Event": "workflow_run", "X-Hub-Signature-256": await sign(raw), ...headers },
  });
}

const ignored = async (res: Response) => {
  expect(res.status).toBe(200);
  return (await res.json<any>()).ignored;
};

describe("GitHub Webhook", () => {
  it("推送触发的成功运行发布对应主题并送达订阅主机", async () => {
    const host = await FakeHost.connect();
    const res = await deliver(payload());
    expect(res.status).toBe(201);
    const { publications } = await res.json<any>();
    expect(publications).toHaveLength(1);
    expect(publications[0]).toMatchObject({
      topic: "main/demo-api", version: "abc123", actor: "github:example-org/demo-api#run_2000", status: "running",
    });
    expect(await host.next("publish")).toMatchObject({
      version: "abc123", message: "feat: 标题", author: "octocat", metadata: { run_id: "2000", run_attempt: "1", workflow: "ci" },
    });
  });

  it("单仓多应用逐个发布", async () => {
    const { publications } = await (await deliver(payload({}, "example-org/mono"))).json<any>();
    expect(publications.map((p: any) => p.topic)).toEqual(["main/mono-web", "main/mono-api"]);
  });

  it("拒绝缺失、伪造签名与超限请求体", async () => {
    const forged = await sign(JSON.stringify(payload()), "other-secret");
    expect((await deliver(payload(), { "X-Hub-Signature-256": "" })).status).toBe(401);
    expect((await deliver(payload(), { "X-Hub-Signature-256": forged })).status).toBe(401);
    expect((await deliver({ pad: "x".repeat(1024 * 1024) })).status).toBe(413);
    expect((await api("/api/v1/webhooks/github")).status).toBe(405);
  });

  it("忽略外部 PR、失败运行、标签、未登记的仓库或工作流及其他事件", async () => {
    const topics = async () => (await (await api("/api/v1/status")).json<any>()).topics;
    const before = await topics();
    expect(await ignored(await deliver(payload(), { "X-GitHub-Event": "ping" }))).toBe("event");
    expect(await ignored(await deliver(payload({}, undefined, "requested")))).toBe("not_successful");
    expect(await ignored(await deliver(payload({ conclusion: "failure" })))).toBe("not_successful");
    expect(await ignored(await deliver(payload({}, "example-org/other")))).toBe("workflow");
    expect(await ignored(await deliver(payload({ path: ".github/workflows/lint.yml" })))).toBe("workflow");
    expect(await ignored(await deliver(payload({ event: "pull_request" })))).toBe("not_push");
    expect(await ignored(await deliver(payload({ head_repository: { full_name: "stranger/demo-api" } })))).toBe("not_push");
    expect(await ignored(await deliver(payload({ head_branch: "v1.0.0" })))).toBe("branch");
    expect(await topics()).toEqual(before);
  });

  it("较早的运行晚到时不回退版本，手动发布后仍可继续自动发布", async () => {
    expect((await deliver(payload({ id: 3000, head_sha: "new" }))).status).toBe(201);
    expect(await ignored(await deliver(payload({ id: 2999, head_sha: "old" })))).toBe("stale");
    const version = async () => (await (await api("/api/v1/status")).json<any>()).topics[0].version;
    expect(await version()).toBe("new");
    await publishOk({ version: "manual" });
    expect((await deliver(payload({ id: 3001, head_sha: "newer" }))).status).toBe(201);
    expect(await version()).toBe("newer");
  });

  it("声明 reject_stale 的发布不覆盖较新的构建，未声明时允许回退", async () => {
    const run = (run_id: string, version: string) => publish({ version, reject_stale: true, metadata: { run_id } });
    expect((await run("5000", "new")).status).toBe(201);
    const stale = await run("4999", "old");
    expect(stale.status).toBe(409);
    expect((await stale.json<any>()).error.code).toBe("stale");
    expect((await run("5000", "new")).status).toBe(201);
    expect((await publish({ reject_stale: true })).status).toBe(400);
    expect((await publish({ reject_stale: "yes", metadata: { run_id: "1" } })).status).toBe(400);
    expect((await publish({ version: "rollback", metadata: { run_id: "4999" } })).status).toBe(201);
  });
});
