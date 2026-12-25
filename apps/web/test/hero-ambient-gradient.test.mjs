import assert from "node:assert/strict";
import test from "node:test";

import { ambientGradientFromPixels } from "../lib/hero-ambient-gradient.ts";

const GRID = 32;

/** 生成一张 32×32 的纯色网格（RGBA），供取色测试使用 */
function solidGrid([r, g, b]) {
  const data = new Uint8ClampedArray(GRID * GRID * 4);
  for (let index = 0; index < data.length; index += 4) {
    data[index] = r;
    data[index + 1] = g;
    data[index + 2] = b;
    data[index + 3] = 255;
  }
  return data;
}

/** 按归一化矩形给网格刷上指定颜色 */
function paint(data, [x0, x1, y0, y1], [r, g, b]) {
  for (let y = Math.floor(y0 * GRID); y < Math.ceil(y1 * GRID); y++) {
    for (let x = Math.floor(x0 * GRID); x < Math.ceil(x1 * GRID); x++) {
      const index = (y * GRID + x) * 4;
      data[index] = r;
      data[index + 1] = g;
      data[index + 2] = b;
      data[index + 3] = 255;
    }
  }
}

function extractGradients(css) {
  return css.split(/(?=radial-gradient\()/);
}

test("海报色氛围底生成三层径向光晕 + 纵向底色渐变，位置与参考稿一致", () => {
  const data = solidGrid([120, 60, 30]);
  const css = ambientGradientFromPixels(data, GRID);
  assert.match(css, /^radial-gradient\(ellipse 85% 58% at 78% 48%/);
  assert.match(css, /radial-gradient\(ellipse 75% 55% at 18% 72%/);
  assert.match(css, /radial-gradient\(ellipse 90% 52% at 62% 96%/);
  assert.match(
    css,
    /linear-gradient\(180deg, rgb\(\d+, \d+, \d+\) 0%, rgb\(\d+, \d+, \d+\) 36%, rgb\(\d+, \d+, \d+\) 68%, rgb\(\d+, \d+, \d+\) 100%\)$/,
  );
  // Stitch 优化稿：每层光晕内外两段颜色不同（外圈更暗）
  for (const layer of extractGradients(css).slice(0, 3)) {
    const colors = [...layer.matchAll(/rgba\((\d+), (\d+), (\d+)/g)].map((m) => `${m[1]},${m[2]},${m[3]}`);
    assert.ok(colors.length >= 3, "径向渐变应包含内圈、外圈与透明端");
    assert.notEqual(colors[0], colors[1], "径向渐变内外圈应是两个不同颜色");
  }
  // 非纯色：底色四档不是同一个值
  const baseColors = css.match(/linear-gradient\(180deg, ([^)]+\)[^)]+\)[^)]+\)[^)]+\))/);
  assert.ok(baseColors, "底色应是多档线性渐变");
  const distinct = new Set(baseColors[1].match(/rgb\(\d+, \d+, \d+\)/g));
  assert.ok(distinct.size >= 3, "底色不应是单一纯色");
});

test("三处光晕的颜色来自海报对应区域的色相，不会混入无关的冷蓝", () => {
  const data = solidGrid([30, 20, 16]);
  // 右上暖橙、左下暗红、底部金色——一张纯暖色海报
  paint(data, [0.55, 1, 0.12, 0.62], [220, 100, 30]);
  paint(data, [0, 0.42, 0.42, 0.88], [120, 40, 20]);
  paint(data, [0.35, 0.85, 0.62, 1], [200, 140, 40]);
  const css = ambientGradientFromPixels(data, GRID);
  const layers = extractGradients(css);
  // 三层光晕都是暖色（R > G > B），没有任何一层偏蓝
  for (const layer of layers.slice(0, 3)) {
    const [r, g, b] = layer.match(/rgba\((\d+), (\d+), (\d+)/).slice(1).map(Number);
    assert.ok(r > g && g > b, `光晕应保持海报暖色，实际 rgb(${r}, ${g}, ${b})`);
  }
  // 底色同样保持暖色相
  const baseRgb = css.match(/linear-gradient\(180deg, rgb\((\d+), (\d+), (\d+)\)/).slice(1).map(Number);
  assert.ok(baseRgb[0] > baseRgb[2], "底色应跟随海报暖色相");
});

test("底边近黑时用整张图的主色相兜底，而不是铺死黑或无关颜色", () => {
  const data = solidGrid([0, 0, 0]);
  // 上半部分是一片蓝青色画面，底边是黑边
  paint(data, [0, 1, 0, 0.5], [30, 120, 160]);
  const css = ambientGradientFromPixels(data, GRID);
  const baseRgb = css.match(/linear-gradient\(180deg, rgb\((\d+), (\d+), (\d+)\)/).slice(1).map(Number);
  assert.ok(baseRgb[2] > baseRgb[0], "底边为黑时应从画面主色相取蓝青色底色");
  assert.ok(baseRgb[2] > 10, "底色不能是纯黑");
});

test("灰调海报只生成中性灰氛围底，不注入彩色", () => {
  const data = solidGrid([120, 120, 120]);
  const css = ambientGradientFromPixels(data, GRID);
  for (const match of css.matchAll(/rgba?\((\d+), (\d+), (\d+)/g)) {
    const [r, g, b] = match.slice(1).map(Number);
    assert.ok(Math.max(r, g, b) - Math.min(r, g, b) <= 2, `灰片不应带色相：rgb(${r}, ${g}, ${b})`);
  }
});
