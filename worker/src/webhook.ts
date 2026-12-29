import { appsOfRepository, parseConfig } from "./auth";
import { HttpError, parsePublishInput, type PublishInput } from "./protocol";

/** workflow_run 载荷内嵌完整仓库与提交信息，明显大于普通控制请求。 */
export const MAX_WEBHOOK_BYTES = 1024 * 1024;

export type WebhookResult = { ignored: string } | { actor: string; inputs: PublishInput[] };

async function verifySignature(request: Request, body: Uint8Array, secret: string): Promise<void> {
  const hex = /^sha256=([0-9a-f]{64})$/i.exec(request.headers.get("X-Hub-Signature-256") ?? "")?.[1];
  if (!hex) throw new HttpError(401, "unauthorized", "缺少 Webhook 签名");
  const key = await crypto.subtle.importKey(
    "raw", new TextEncoder().encode(secret), { name: "HMAC", hash: "SHA-256" }, false, ["verify"],
  );
  const signature = Uint8Array.from(hex.match(/../g)!, (h) => parseInt(h, 16));
  if (!(await crypto.subtle.verify("HMAC", key, signature, body))) throw new HttpError(401, "unauthorized", "Webhook 签名无效");
}

const text = (v: unknown) => (typeof v === "string" ? v : "");
const object = (v: unknown) => (typeof v === "object" && v !== null ? (v as Record<string, unknown>) : {});

/** 校验 GitHub workflow_run 事件并转换为发布输入；与发布无关的合法事件返回 ignored。 */
export async function parseGithubWebhook(request: Request, body: Uint8Array, env: Env): Promise<WebhookResult> {
  if (!env.GITHUB_WEBHOOK_SECRET) throw new HttpError(404, "not_found", "接口不存在");
  await verifySignature(request, body, env.GITHUB_WEBHOOK_SECRET);

  if (request.headers.get("X-GitHub-Event") !== "workflow_run") return { ignored: "event" };
  let payload: Record<string, unknown>;
  try {
    payload = object(JSON.parse(new TextDecoder().decode(body)));
  } catch {
    throw new HttpError(400, "invalid_request", "请求体不是合法 JSON");
  }
  const run = object(payload.workflow_run);
  if (payload.action !== "completed" || run.conclusion !== "success") return { ignored: "not_successful" };

  const fullName = text(object(payload.repository).full_name);
  const repository = fullName.toLowerCase();
  const workflows = parseConfig<Record<string, string>>(env.GITHUB_WEBHOOK_WORKFLOWS_JSON, "GITHUB_WEBHOOK_WORKFLOWS_JSON", {});
  const workflow = Object.entries(workflows).find(([repo]) => repo.toLowerCase() === repository)?.[1];
  if (!workflow || run.path !== workflow) return { ignored: "workflow" };
  // 外部 PR 的运行同样会以本仓库名义投递，只接受本仓库分支推送
  if (run.event !== "push" || text(object(run.head_repository).full_name).toLowerCase() !== repository) return { ignored: "not_push" };
  // 标签推送的 event 同为 push 且 head_branch 为标签名，载荷中无法区分，故只接受默认分支
  if (!run.head_branch || run.head_branch !== object(payload.repository).default_branch) return { ignored: "branch" };
  if (!Number.isSafeInteger(run.id)) throw new HttpError(400, "invalid_request", "workflow_run.id 无效");

  const runId = String(run.id);
  const message = text(object(run.head_commit).message).trim().split("\n", 1)[0]!;
  const common = {
    branch: run.head_branch,
    version: run.head_sha,
    message: [...message].slice(0, 500).join(""),
    author: text(object(run.actor).login),
    metadata: { run_id: runId, run_attempt: String(run.run_attempt ?? 1), workflow: text(run.name).slice(0, 256) },
  };
  return {
    actor: `github:${fullName}#run_${runId}`,
    inputs: appsOfRepository(repository, env).map((app) => parsePublishInput({ ...common, app })),
  };
}
