import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const discoverApi = readFileSync(new URL("../lib/api/discover.ts", import.meta.url), "utf8");
const mediaDetail = readFileSync(
  new URL("../components/media-detail-view.tsx", import.meta.url),
  "utf8",
);

test("发现详情页标题优先显示 TMDB Logo，缺失或加载失败回退文字标题", () => {
  assert.match(discoverApi, /logo_url\?: string \| null;/);
  assert.match(discoverApi, /logoUrl: dto\.logo_url \? imageUrl\(dto\.logo_url\) : undefined/);
  assert.match(mediaDetail, /const logoUrl = item\?\.logoUrl;/);
  assert.match(mediaDetail, /src=\{logoUrl\}/);
  assert.match(mediaDetail, /onError=\{\(\) => setLogoFailed\(true\)\}/);
  assert.match(
    mediaDetail,
    /const titleHidden =\s*!logoReady && \(logoPending \|\| \(!isDouban && !logoUrl && !detail && !loadFailed\)\);/,
  );
  assert.match(mediaDetail, /<span className=\{titleHidden \? "invisible" : undefined\}>\{item\.title\}<\/span>/);
});
