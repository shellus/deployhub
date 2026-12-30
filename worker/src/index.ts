import { authenticate, authenticateHost } from "./auth";
import { HttpError, MAX_BODY_BYTES, MAX_WAIT_MS, parsePublishInput } from "./protocol";
import { MAX_WEBHOOK_BYTES, parseGithubWebhook } from "./webhook";

export { DeployHubCoordinator } from "./coordinator";

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), {
    status,
    headers: {
      "content-type": "application/json; charset=utf-8",
      "cache-control": "no-store",
      "x-content-type-options": "nosniff",
    },
  });

/** 边读边计数，避免缺失或伪造 Content-Length 时读入超限请求体。 */
async function readBody(request: Request, limit: number): Promise<Uint8Array> {
  const chunks: Uint8Array[] = [];
  let size = 0;
  for await (const chunk of request.body ?? []) {
    size += chunk.byteLength;
    if (size > limit) throw new HttpError(413, "payload_too_large", `请求体超过 ${limit / 1024} KiB`);
    chunks.push(chunk);
  }
  return new Uint8Array(await new Blob(chunks).arrayBuffer());
}

async function readJson(request: Request): Promise<unknown> {
  const body = await readBody(request, MAX_BODY_BYTES);
  try {
    return JSON.parse(new TextDecoder().decode(body));
  } catch {
    throw new HttpError(400, "invalid_request", "请求体不是合法 JSON");
  }
}

function intParam(url: URL, name: string, max: number): number {
  const raw = url.searchParams.get(name) ?? "0";
  if (!/^\d{1,15}$/.test(raw)) throw new HttpError(400, "invalid_request", `${name} 必须是非负整数`);
  return Math.min(Number(raw), max);
}

function requireMethod(request: Request, method: string): void {
  if (request.method !== method) throw new HttpError(405, "method_not_allowed", `仅支持 ${method}`);
}

async function route(request: Request, env: Env): Promise<Response> {
  const url = new URL(request.url);
  const hub = () => env.COORDINATOR.getByName("main");

  if (url.pathname === "/api/v1/health") {
    requireMethod(request, "GET");
    return json({ status: "ok", server_time: Date.now() });
  }

  if (url.pathname === "/ws") {
    requireMethod(request, "GET");
    if (request.headers.get("Upgrade")?.toLowerCase() !== "websocket") {
      throw new HttpError(426, "upgrade_required", "需要 WebSocket 升级");
    }
    await authenticateHost(request, env);
    return hub().fetch(request);
  }

  if (url.pathname === "/api/v1/status") {
    requireMethod(request, "GET");
    return json(await hub().getStatus(await authenticate(request, env)));
  }

  if (url.pathname === "/api/v1/publications") {
    requireMethod(request, "POST");
    const principal = await authenticate(request, env);
    if (!principal.canPublish) throw new HttpError(403, "forbidden", "只读令牌不能发布");
    const input = parsePublishInput(await readJson(request));
    if (principal.apps && !principal.apps.includes(input.app)) {
      throw new HttpError(403, "forbidden", "令牌无权发布该应用");
    }
    if (principal.branch !== null && principal.branch !== input.branch) {
      throw new HttpError(403, "forbidden", "branch 与 OIDC 引用不一致");
    }
    const publication = input.reject_stale
      ? await hub().createPublicationUnlessStale(input, principal.actor)
      : await hub().createPublication(input, principal.actor);
    if (!publication) throw new HttpError(409, "stale", "该主题已发布过较新的构建，本次发布未生效");
    return json({ publication }, 201);
  }

  if (url.pathname === "/api/v1/webhooks/github") {
    requireMethod(request, "POST");
    const result = await parseGithubWebhook(request, await readBody(request, MAX_WEBHOOK_BYTES), env);
    if ("ignored" in result) return json(result);
    const publications = [];
    for (const input of result.inputs) {
      const publication = await hub().createPublicationUnlessStale(input, result.actor);
      if (publication) publications.push(publication);
    }
    return publications.length > 0 ? json({ publications }, 201) : json({ ignored: "stale" });
  }

  const id = /^\/api\/v1\/publications\/([a-zA-Z0-9_-]{1,64})$/.exec(url.pathname)?.[1];
  if (id) {
    requireMethod(request, "GET");
    const { apps, branch } = await authenticate(request, env);
    const offset = intParam(url, "offset", Number.MAX_SAFE_INTEGER);
    const result = await hub().readPublication(id, { apps, branch }, offset, intParam(url, "wait_ms", MAX_WAIT_MS));
    if (!result) throw new HttpError(404, "not_found", "发布单不存在");
    return json(result);
  }

  throw new HttpError(404, "not_found", "接口不存在");
}

export default {
  async fetch(request, env): Promise<Response> {
    try {
      return await route(request, env);
    } catch (err) {
      if (err instanceof HttpError) return json({ error: { code: err.code, message: err.message } }, err.status);
      console.error("unhandled", err);
      return json({ error: { code: "internal", message: "服务内部错误" } }, 500);
    }
  },
} satisfies ExportedHandler<Env>;
