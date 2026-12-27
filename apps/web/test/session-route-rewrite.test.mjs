import assert from "node:assert/strict";
import test from "node:test";

import nextConfig from "../next.config.ts";

test("Jellyfin Sessions rewrite 列表保持精确，不额外劫持 /sessions/:path*", async () => {
  const rewrites = await nextConfig.rewrites();
  const sessionSources = rewrites
    .map((rule) => rule.source)
    .filter((source) => source.toLowerCase().startsWith("/sessions"));

  assert.ok(!sessionSources.some((source) => source.toLowerCase() === "/sessions/:path*"));
  assert.deepEqual(sessionSources.sort(), [
    "/Sessions",
    "/Sessions/Capabilities",
    "/Sessions/Capabilities/:path*",
    "/Sessions/Playing",
    "/Sessions/Playing/:path*",
  ]);
});
