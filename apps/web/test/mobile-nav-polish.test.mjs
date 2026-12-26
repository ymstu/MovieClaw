import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const globals = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");
const netflix = readFileSync(new URL("../../../plugins/netflix/src/theme.css", import.meta.url), "utf8");
const hero = readFileSync(new URL("../components/immersive-hero.tsx", import.meta.url), "utf8");
const tabBar = readFileSync(new URL("../components/glass-tab-bar.tsx", import.meta.url), "utf8");
const posterWall = readFileSync(new URL("../components/poster-wall.tsx", import.meta.url), "utf8");

function ruleBlock(css, selector) {
  const start = css.indexOf(selector);
  assert.notEqual(start, -1, `missing selector: ${selector}`);
  const open = css.indexOf("{", start);
  const close = css.indexOf("}", open);
  return css.slice(open + 1, close);
}

test("移动端顶栏与 Hero 顶部是渐变模糊而不是黑色渐晕", () => {
  const topbar = ruleBlock(globals, ".mobile-topbar {");
  assert.match(topbar, /background:\s*transparent/);
  assert.doesNotMatch(topbar, /rgba\(0,\s*0,\s*0/);
  assert.match(topbar, /backdrop-filter:\s*blur\(/);
  assert.match(topbar, /mask-image:\s*linear-gradient/);

  const netflixTopbar = ruleBlock(netflix, 'html[data-theme="netflix"] .mobile-topbar {');
  assert.match(netflixTopbar, /background:\s*transparent/);

  const heroBlur = ruleBlock(globals, ".hero-top-blur {");
  assert.match(heroBlur, /backdrop-filter:\s*blur\(/);
  assert.match(heroBlur, /mask-image:\s*linear-gradient/);
  assert.match(hero, /hero-top-blur pointer-events-none absolute inset-x-0 top-0 h-\[26%\] md:hidden/);
  assert.doesNotMatch(hero, /from-black\/50/);
});

test("移动端液态玻璃底栏内部不再有黑色阴影，取消动画时清理行进态", () => {
  const moving = ruleBlock(globals, '.glass-tabbar__indicator[data-moving="true"],');
  assert.doesNotMatch(moving, /rgba\(0,\s*0,\s*0/);
  assert.match(moving, /inset 0 1px 0 rgba\(255, 255, 255/);

  assert.match(tabBar, /delete el\.dataset\.moving;/);
});

test("移动端竖版海报墙固定两列，横版墙保持 160px auto-fill", () => {
  assert.match(posterWall, /max-md:\[grid-template-columns:repeat\(2,minmax\(0,1fr\)\)\]/);
  assert.match(posterWall, /WALL_GRID_WIDE =[\s\S]*?max-md:\[grid-template-columns:repeat\(auto-fill,minmax\(160px,1fr\)\)\]/);
  assert.match(posterWall, /mobile:\s*\{\s*minColumn:\s*160,\s*columns:\s*2,\s*gapX:\s*12,\s*gapY:\s*20\s*\}/);
});
