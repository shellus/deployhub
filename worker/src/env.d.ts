declare namespace Cloudflare {
  interface GlobalProps {
    mainModule: typeof import("./index");
  }
  interface Env {
    COORDINATOR: DurableObjectNamespace<import("./coordinator").DeployHubCoordinator>;
    ALLOWED_GITHUB_OWNERS?: string;
    GITHUB_APP_MAP_JSON?: string;
    GITHUB_WEBHOOK_WORKFLOWS_JSON?: string;
    GITHUB_WEBHOOK_SECRET?: string;
    PUBLISH_TOKENS_JSON?: string;
    HOST_TOKENS_JSON?: string;
  }
}
interface Env extends Cloudflare.Env {}
