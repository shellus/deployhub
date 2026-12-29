// 合成测试凭据；摘要为对应明文的 SHA-256
export const TOKENS = {
  publish: "test-publish",
  read: "test-read",
  scoped: "test-scoped",
  host1: "test-host-1",
  host2: "test-host-2",
};

export const WEBHOOK_SECRET = "test-webhook-secret";

export const TEST_BINDINGS = {
  GITHUB_WEBHOOK_SECRET: WEBHOOK_SECRET,
  GITHUB_WEBHOOK_WORKFLOWS_JSON: JSON.stringify({
    "example-org/demo-api": ".github/workflows/ci.yml",
    "example-org/mono": ".github/workflows/ci.yml",
  }),
  ALLOWED_GITHUB_OWNERS: "example-org",
  GITHUB_APP_MAP_JSON: JSON.stringify({ "example-org/mono": ["mono-web", "mono-api"] }),
  PUBLISH_TOKENS_JSON: JSON.stringify([
    { name: "ci", scope: "publish", sha256: "af8d6a73cc28dd5b8389ec52beed83baeec6e2c3e22e2dcfed39a01da9ab4694" },
    { name: "viewer", scope: "read", sha256: "879735fccd74cf3d64936bc9cf84ef64c5f6cd97d9f9a58bbf131fddd9999624" },
    { name: "demo", scope: "publish", allowed_apps: ["demo-api"], sha256: "963eb56f7b38a626af97fd6ab7e89ab4b1673cd3e44c67ab9a80ee08e7987d90" },
  ]),
  HOST_TOKENS_JSON: JSON.stringify({
    "prod-node-1": "212b7edd1c0242a1db81a54430699a909b1601c45dcb06b03480a29c596583f6",
    "prod-node-2": "0fa4fdd9256fa5e7779fc8335fe8730e35b57c9809e650fb33c6dfda6c6437e7",
  }),
};
