import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const hScroller = readFileSync(new URL("../components/h-scroller.tsx", import.meta.url), "utf8");
const pageNav = readFileSync(new URL("../components/page-nav.tsx", import.meta.url), "utf8");
const upNextRow = readFileSync(new URL("../components/up-next-row.tsx", import.meta.url), "utf8");
const css = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");

test("发现页卡片行左右翻页钮使用毛玻璃材质", () => {
  assert.match(hScroller, /hscroll-arrow/);
  assert.match(
    css,
    /html:not\(\[data-glass="off"\]\) \.discover-page \.hscroll-arrow\s*\{[\s\S]*?background:\s*rgba\(255, 255, 255, 0\.18\);[\s\S]*?backdrop-filter:\s*blur\(12px\) saturate\(150%\);/,
  );
  assert.match(
    css,
    /html:not\(\[data-glass="off"\]\) \.discover-page \.hscroll-arrow:hover\s*\{[\s\S]*?background:\s*rgba\(255, 255, 255, 0\.28\);/,
  );
});

test("媒体库「继续观看」播放键的边框与按钮阴影和发现页毛玻璃按钮统一", () => {
  assert.match(upNextRow, /rounded-full border border-white\/\[0\.22\]/);
  assert.match(upNextRow, /shadow-none/);
  assert.doesNotMatch(upNextRow, /hover:border-white\/60|group-hover\/recent:border-white\/60/);
  assert.doesNotMatch(upNextRow, /hover:shadow-\[|shadow-\[inset_0_1px_0_rgba\(255,255,255,0\.35\)/);
});

test("媒体库「继续观看」播放键默认隐藏，仅悬停/聚焦/触屏时显示", () => {
  assert.match(upNextRow, /opacity-0 shadow-none backdrop-blur-md/);
  assert.match(upNextRow, /group-hover\/recent:pointer-events-auto group-hover\/recent:opacity-100/);
  assert.match(upNextRow, /group-focus-within\/recent:pointer-events-auto group-focus-within\/recent:opacity-100/);
  assert.match(upNextRow, /pointer-coarse:pointer-events-auto pointer-coarse:opacity-100/);
});

test("媒体库等页面的顶栏圆钮复用同一套毛玻璃样式", () => {
  assert.match(
    css,
    /html:not\(\[data-glass="off"\]\) \.page-nav-btn\s*\{[\s\S]*?border-color:\s*rgba\(255, 255, 255, 0\.22\);[\s\S]*?background:\s*rgba\(255, 255, 255, 0\.18\);[\s\S]*?backdrop-filter:\s*blur\(12px\) saturate\(150%\);[\s\S]*?box-shadow:\s*none;/,
  );
  assert.match(
    css,
    /html:not\(\[data-glass="off"\]\) \.page-nav-btn:hover\s*\{[\s\S]*?background:\s*rgba\(255, 255, 255, 0\.28\);/,
  );
});

test("发现页「全部」筛选键与详情页返回键使用毛玻璃", () => {
  assert.match(
    css,
    /html:not\(\[data-glass="off"\]\) \.discover-page \.page-nav-btn\s*\{[\s\S]*?background:\s*rgba\(255, 255, 255, 0\.18\);[\s\S]*?backdrop-filter:\s*blur\(12px\) saturate\(150%\);/,
  );
  assert.match(
    css,
    /html:not\(\[data-glass="off"\]\) \.discover-page \.page-nav-btn:hover\s*\{[\s\S]*?background:\s*rgba\(255, 255, 255, 0\.28\);/,
  );
  assert.match(pageNav, /minimal \? " detail-back-btn" : ""/);
  assert.match(
    css,
    /html:not\(\[data-glass="off"\]\) \.page-nav-btn\.detail-back-btn\s*\{[\s\S]*?background:\s*rgba\(255, 255, 255, 0\.18\);[\s\S]*?backdrop-filter:\s*blur\(12px\) saturate\(150%\);/,
  );
});
