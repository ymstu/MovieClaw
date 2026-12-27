import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const discoverView = readFileSync(
  new URL("../components/discover-view.tsx", import.meta.url),
  "utf8",
);
const filteredView = readFileSync(
  new URL("../components/filtered-discovery-view.tsx", import.meta.url),
  "utf8",
);
const globalsCss = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");

test("发现页海报卡与筛选结果卡关闭黑色投影", () => {
  assert.match(discoverView, /<MediaRow[\s\S]*?noCardShadow/);
  assert.match(filteredView, /<PosterCard[^>]*noShadow/);
});

test("发现页文字关闭黑色投影，作用域限定在 discover-page 内", () => {
  assert.match(
    globalsCss,
    /\.detail-ambient \.text-on-image,\s*\.discover-page \.text-on-image \{\s*text-shadow: none;/,
  );
  // 主滚动区（银玻璃 / Netflix）、筛选结果、错误与骨架态都带 discover-page 作用域
  assert.equal((discoverView.match(/discover-page/g) || []).length, 5);
});
