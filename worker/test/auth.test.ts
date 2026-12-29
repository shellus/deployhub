import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { resetJwksCache } from "../src/auth";
import { TOKENS } from "./fixtures";
import { api, publish } from "./helpers";

const b64 = (data: string | ArrayBuffer) =>
  btoa(typeof data === "string" ? data : String.fromCharCode(...new Uint8Array(data)))
    .replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");

let keys: CryptoKeyPair;
let jwk: JsonWebKey;
beforeAll(async () => {
  keys = (await crypto.subtle.generateKey(
    { name: "RSASSA-PKCS1-v1_5", modulusLength: 2048, publicExponent: new Uint8Array([1, 0, 1]), hash: "SHA-256" },
    true, ["sign", "verify"],
  )) as CryptoKeyPair;
  jwk = (await crypto.subtle.exportKey("jwk", keys.publicKey)) as JsonWebKey;
});

async function jwt(claims: Record<string, unknown> = {}, header: Record<string, unknown> = {}): Promise<string> {
  const now = Math.floor(Date.now() / 1000);
  const body = {
    iss: "https://token.actions.githubusercontent.com", aud: "deployhub", exp: now + 300, nbf: now - 5,
    repository: "example-org/demo-api", repository_owner: "example-org", ref: "refs/heads/main", ref_type: "branch",
    event_name: "push", run_id: "1024", ...claims,
  };
  const signed = `${b64(JSON.stringify({ alg: "RS256", kid: "k1", ...header }))}.${b64(JSON.stringify(body))}`;
  return `${signed}.${b64(await crypto.subtle.sign("RSASSA-PKCS1-v1_5", keys.privateKey, new TextEncoder().encode(signed)))}`;
}

describe("静态令牌", () => {
  it("拒绝缺失与未知令牌", async () => {
    expect((await api("/api/v1/status", null)).status).toBe(401);
    expect((await api("/api/v1/status", "nope")).status).toBe(401);
    // 宿主机令牌不能用于 HTTP 接口
    expect((await api("/api/v1/status", TOKENS.host1)).status).toBe(401);
  });

  it("只读令牌可查询但不可发布", async () => {
    expect((await api("/api/v1/status", TOKENS.read)).status).toBe(200);
    expect((await publish({}, TOKENS.read)).status).toBe(403);
  });

  it("项目级令牌只能访问 allowed_apps", async () => {
    expect((await publish({}, TOKENS.scoped)).status).toBe(201);
    expect((await publish({ app: "other" }, TOKENS.scoped)).status).toBe(403);
    const { publication } = await (await publish({ app: "other" })).json<any>();
    expect((await api(`/api/v1/publications/${publication.id}`, TOKENS.scoped)).status).toBe(404);
    const { topics } = await (await api("/api/v1/status", TOKENS.scoped)).json<any>();
    expect(topics.map((t: any) => t.topic)).toEqual(["main/demo-api"]);
  });
});

describe("宿主机令牌", () => {
  const upgrade = (id: string, token: string) => api("/ws", token, { headers: { Upgrade: "websocket", "X-Deployhub-Host": id } });

  it("host_id 与令牌必须成对匹配", async () => {
    expect((await upgrade("prod-node-1", TOKENS.host2)).status).toBe(401);
    expect((await upgrade("unknown", TOKENS.host1)).status).toBe(401);
    expect((await upgrade("constructor", TOKENS.host1)).status).toBe(401);
    expect((await upgrade("prod-node-1", TOKENS.publish)).status).toBe(401);
    const ok = await upgrade("prod-node-1", TOKENS.host1);
    expect(ok.status).toBe(101);
    ok.webSocket!.accept();
    ok.webSocket!.close();
  });

  it("非升级请求返回 426", async () => {
    expect((await api("/ws", TOKENS.host1)).status).toBe(426);
  });
});

describe("GitHub Actions OIDC", () => {
  let jwksFetch: ReturnType<typeof vi.fn>;
  beforeEach(() => {
    resetJwksCache();
    jwksFetch = vi.fn(async () => Response.json({ keys: [{ ...jwk, kid: "k1" }] }));
    vi.stubGlobal("fetch", jwksFetch);
  });
  afterEach(() => vi.unstubAllGlobals());

  it("允许本仓库对应应用与分支发布，并缓存公钥", async () => {
    const res = await publish({}, await jwt());
    expect(res.status).toBe(201);
    const { publication } = await res.json<any>();
    expect(publication.actor).toBe("github:example-org/demo-api#run_1024");
    expect((await api(`/api/v1/publications/${publication.id}`, await jwt())).status).toBe(200);
    expect(jwksFetch).toHaveBeenCalledTimes(1);
  });

  it("按映射表允许单仓多应用", async () => {
    const token = await jwt({ repository: "example-org/mono" });
    expect((await publish({ app: "mono-web" }, token)).status).toBe(201);
    expect((await publish({ app: "mono" }, token)).status).toBe(403);
  });

  it.each([
    ["应用不匹配", { app: "other" }, {}, 403],
    ["分支不匹配", { branch: "staging" }, {}, 403],
    ["所有者不在白名单", {}, { repository_owner: "evil" }, 403],
    ["标签引用", {}, { ref: "refs/tags/main", ref_type: "tag" }, 403],
    ["PR 合并引用", {}, { ref: "refs/pull/1/merge", event_name: "pull_request" }, 403],
    ["pull_request_target", {}, { event_name: "pull_request_target" }, 403],
    ["audience 不匹配", {}, { aud: "sts.amazonaws.com" }, 401],
    ["已过期", {}, { exp: Math.floor(Date.now() / 1000) - 120 }, 401],
    ["签发者伪造", {}, { iss: "https://evil.example.com" }, 401],
  ])("拒绝：%s", async (_name, body, claims, status) => {
    expect((await publish(body, await jwt(claims))).status).toBe(status);
  });

  it("拒绝篡改载荷、alg=none 与未知公钥", async () => {
    const [h, , s] = (await jwt()).split(".");
    const forged = b64(JSON.stringify({ iss: "https://token.actions.githubusercontent.com", aud: "deployhub", exp: 9e9 }));
    expect((await publish({}, `${h}.${forged}.${s}`)).status).toBe(401);
    expect((await publish({}, await jwt({}, { alg: "none" }))).status).toBe(401);
    expect((await publish({}, await jwt({}, { kid: "k2" }))).status).toBe(401);
    expect((await publish({}, "a.b.c")).status).toBe(401);
  });

  it("公钥服务不可用时返回 503", async () => {
    vi.stubGlobal("fetch", async () => new Response("", { status: 500 }));
    expect((await publish({}, await jwt())).status).toBe(503);
  });
});
