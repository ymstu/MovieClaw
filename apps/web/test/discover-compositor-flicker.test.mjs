import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const css = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");
const discover = readFileSync(new URL("../components/discover-view.tsx", import.meta.url), "utf8");
const appShell = readFileSync(new URL("../components/app-shell.tsx", import.meta.url), "utf8");
const hScroller = readFileSync(new URL("../components/h-scroller.tsx", import.meta.url), "utf8");
const mediaDetail = readFileSync(
  new URL("../components/media-detail-view.tsx", import.meta.url),
  "utf8",
);

test("发现页滚动容器内不再叠 backdrop-filter 合成层", () => {
  // 高刷 + Skia Graphite 下，overflow 滚动容器里的 backdrop-filter 层会让整页合成层
  // 单帧闪掉（Chromium 497855639 / 524030512）：横滚翻页钮与页内筛选键一律去掉模糊。
  assert.match(css, /\.surface-raised\.surface-flat\s*\{\s*backdrop-filter:\s*none;/);
  assert.match(hScroller, /surface-raised surface-flat/);
  assert.match(mediaDetail, /surface-raised surface-flat/);
  assert.match(
    css,
    /html:not\(\[data-glass="off"\]\) \.hero-scroll-source \.page-nav-btn\s*\{[\s\S]*?backdrop-filter:\s*none;/,
  );
  // 已订阅 Hero 的 CTA 也在滚动容器内，不再挂 backdrop-blur。
  assert.doesNotMatch(discover, /bg-white\/\[0\.18\][^"]*backdrop-blur-md/);
});

test("发现页桌面蒙版预模糊，沉浸侧栏不叠 backdrop-filter", () => {
  const condition = appShell.match(/const desktopDetailScrim =([\s\S]*?);/);
  assert.ok(condition, "未找到 app-shell 的桌面详情蒙版条件");
  assert.match(condition[1], /pathname\.startsWith\("\/discover\/"\)/);
  assert.match(appShell, /const desktopDiscover = !cinema && !isMobile && pathname\.startsWith\("\/discover\/"\);/);
  assert.match(
    appShell,
    /document\.documentElement\.classList\.toggle\("discover-immersive", desktopDiscover\)/,
  );
  // 全屏蒙版与侧栏的模糊都已提前烘好 / 背后本身是柔焦氛围底，滚动时不再重算。
  assert.match(css, /html\.detail-preblur \.page-scrim\s*\{\s*backdrop-filter:\s*none;/);
  assert.match(css, /html\.discover-immersive \.panel--sidebar\s*\{\s*backdrop-filter:\s*none;/);
});
