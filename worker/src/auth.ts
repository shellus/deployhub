import { HttpError, isBranch, type Scope } from "./protocol";

export interface Principal extends Scope {
  actor: string;
  canPublish: boolean;
}

interface StaticToken {
  name: string;
  sha256: string;
  scope: "publish" | "read";
  allowed_apps?: string[];
}

const GITHUB_ISSUER = "https://token.actions.githubusercontent.com";
const JWKS_URL = `${GITHUB_ISSUER}/.well-known/jwks`;
const AUDIENCE = "deployhub";
const JWKS_TTL_MS = 3600_000;
const JWKS_MIN_REFRESH_MS = 30_000;
const CLOCK_SKEW_S = 60;

const unauthorized = (message: string) => new HttpError(401, "unauthorized", message);
const forbidden = (message: string) => new HttpError(403, "forbidden", message);

export function parseConfig<T>(raw: string | undefined, name: string, fallback: T): T {
  if (!raw) return fallback;
  try {
    return JSON.parse(raw) as T;
  } catch {
    // 不回显原文，避免密钥摘要进入日志
    throw new HttpError(500, "server_misconfigured", `${name} 不是合法 JSON`);
  }
}

async function sha256(text: string): Promise<Uint8Array> {
  return new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text)));
}

function matchesHash(actual: Uint8Array, expectedHex: unknown): boolean {
  if (typeof expectedHex !== "string" || !/^[0-9a-f]{64}$/i.test(expectedHex)) return false;
  const expected = Uint8Array.from(expectedHex.match(/../g)!, (h) => parseInt(h, 16));
  return crypto.subtle.timingSafeEqual(actual, expected);
}

function bearer(request: Request): string {
  const token = /^Bearer\s+(\S+)$/i.exec(request.headers.get("Authorization") ?? "")?.[1];
  if (!token) throw unauthorized("缺少 Bearer 令牌");
  return token;
}

export async function authenticate(request: Request, env: Env): Promise<Principal> {
  const token = bearer(request);
  const digest = await sha256(token);
  for (const item of parseConfig<StaticToken[]>(env.PUBLISH_TOKENS_JSON, "PUBLISH_TOKENS_JSON", [])) {
    if (matchesHash(digest, item.sha256)) {
      return { actor: `token:${item.name}`, canPublish: item.scope === "publish", apps: item.allowed_apps ?? null, branch: null };
    }
  }
  if (token.split(".").length === 3) return verifyGithubOidc(token, env);
  throw unauthorized("令牌无效");
}

/** 校验宿主机凭据并返回 host_id。 */
export async function authenticateHost(request: Request, env: Env): Promise<string> {
  const token = bearer(request);
  const hostId = request.headers.get("X-Deployhub-Host") ?? "";
  const hosts = parseConfig<Record<string, string>>(env.HOST_TOKENS_JSON, "HOST_TOKENS_JSON", {});
  const expected = Object.hasOwn(hosts, hostId) ? hosts[hostId] : undefined;
  if (!matchesHash(await sha256(token), expected)) throw unauthorized("宿主机凭据无效");
  return hostId;
}

/** 仓库可发布的应用名：优先取映射表，否则为仓库名；repository 须为小写 owner/name。 */
export function appsOfRepository(repository: string, env: Env): string[] {
  const map = parseConfig<Record<string, string[]>>(env.GITHUB_APP_MAP_JSON, "GITHUB_APP_MAP_JSON", {});
  const mapped = Object.entries(map).find(([repo]) => repo.toLowerCase() === repository)?.[1];
  return mapped ?? [repository.slice(repository.indexOf("/") + 1)];
}

type Jwk = JsonWebKey & { kid?: string };
let jwksCache: { keys: Jwk[]; fetchedAt: number } | null = null;

export function resetJwksCache(): void {
  jwksCache = null;
}

async function findKey(kid: string): Promise<CryptoKey> {
  const age = jwksCache ? Date.now() - jwksCache.fetchedAt : Infinity;
  const known = jwksCache?.keys.some((k) => k.kid === kid) ?? false;
  if (age > JWKS_TTL_MS || (!known && age > JWKS_MIN_REFRESH_MS)) {
    const res = await fetch(JWKS_URL).catch(() => null);
    if (!res?.ok) throw new HttpError(503, "jwks_unavailable", "无法获取 GitHub OIDC 公钥");
    jwksCache = { keys: (await res.json<{ keys: Jwk[] }>()).keys, fetchedAt: Date.now() };
  }
  const jwk = jwksCache?.keys.find((k) => k.kid === kid);
  if (!jwk) throw unauthorized("OIDC 签名公钥未知");
  return crypto.subtle.importKey("jwk", jwk, { name: "RSASSA-PKCS1-v1_5", hash: "SHA-256" }, false, ["verify"]);
}

function base64url(text: string): Uint8Array {
  return Uint8Array.from(atob(text.replace(/-/g, "+").replace(/_/g, "/")), (c) => c.charCodeAt(0));
}

function decodeSegment(segment: string): Record<string, unknown> {
  const value: unknown = JSON.parse(new TextDecoder().decode(base64url(segment)));
  if (typeof value !== "object" || value === null) throw new Error("not an object");
  return value as Record<string, unknown>;
}

async function verifyGithubOidc(token: string, env: Env): Promise<Principal> {
  const [head, payload, signature] = token.split(".") as [string, string, string];
  let header: Record<string, unknown>;
  let claims: Record<string, unknown>;
  let signatureBytes: Uint8Array;
  try {
    header = decodeSegment(head);
    claims = decodeSegment(payload);
    signatureBytes = base64url(signature);
  } catch {
    throw unauthorized("令牌无效");
  }
  if (claims.iss !== GITHUB_ISSUER || header.alg !== "RS256" || typeof header.kid !== "string") throw unauthorized("令牌无效");

  const key = await findKey(header.kid);
  const signed = new TextEncoder().encode(`${head}.${payload}`);
  if (!(await crypto.subtle.verify("RSASSA-PKCS1-v1_5", key, signatureBytes, signed))) throw unauthorized("OIDC 签名无效");

  const now = Date.now() / 1000;
  if (typeof claims.exp !== "number" || claims.exp < now - CLOCK_SKEW_S) throw unauthorized("OIDC 令牌已过期");
  if (typeof claims.nbf === "number" && claims.nbf > now + CLOCK_SKEW_S) throw unauthorized("OIDC 令牌尚未生效");
  if (claims.aud !== AUDIENCE) throw unauthorized("OIDC audience 不匹配");

  const owner = String(claims.repository_owner ?? "").toLowerCase();
  const owners = (env.ALLOWED_GITHUB_OWNERS ?? "").split(",").map((o) => o.trim().toLowerCase());
  if (!owner || !owners.includes(owner)) throw forbidden("仓库所有者不在白名单内");

  // PR 事件的 ref_type 同样是 branch，必须一并排除，避免 PR 触发生产主题
  const event = String(claims.event_name ?? "");
  const ref = String(claims.ref ?? "");
  const branch = ref.startsWith("refs/heads/") ? ref.slice("refs/heads/".length) : "";
  if (claims.ref_type !== "branch" || event.startsWith("pull_request") || !isBranch(branch)) {
    throw forbidden("仅允许分支引用发布");
  }

  const repository = String(claims.repository ?? "").toLowerCase();
  return {
    actor: `github:${String(claims.repository)}#run_${String(claims.run_id)}`,
    canPublish: true,
    apps: appsOfRepository(repository, env),
    branch,
  };
}
