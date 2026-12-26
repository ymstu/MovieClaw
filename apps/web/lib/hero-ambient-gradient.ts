import { useEffect, useState } from "react";

import { visibleRect } from "./hero-edge-color.ts";
import { withImageWidth } from "./image-width.ts";

/**
 * 桌面发现页 / 详情页的整页海报色渐变氛围底（参考 Stitch 电影详情页的效果）。
 *
 * 大图本身用多段缓动遮罩（globals.css 的 .hero-image-fade）渐隐到透明，
 * 下面的氛围底不再是纯色，也不是整张糊图，而是按海报配色生成的多层渐变：
 * - 底色：取大图**露出部分**底边的平均色，保留色相、压成深色，做 4 档纵向线性渐变；
 * - 光晕：取画面右上 / 左下 / 底部三块区域的平均色，提饱和、提亮后做成 3 层大椭圆径向渐变；
 * - 所有颜色都来自当前海报，不会出现海报里没有的冷蓝或杂色；顶部底色与 Hero 底边同色系，
 *   配合缓动遮罩，Hero 渐隐下来没有可见边界，滚出后仍是这层非纯色的氛围渐变。
 * - 按「地址 + 显示比例 + 裁切锚点」缓存，同一张图只算一次。
 *
 * 大图是 object-cover：详情页桌面 Hero 是 object-top（顶部对齐），发现页是居中裁切，
 * 所以取样前按同一个锚点算露出区域，底边色才对得上。
 */

const SAMPLE_WIDTH = 240;
const GRID = 32;
/** 光晕颜色在区域平均色基础上的提饱和倍数 */
const SATURATION_BOOST = 2;
const GLOW_MIN_SATURATION = 0.42;
const GLOW_MAX_SATURATION = 0.86;
const GLOW_MIN_VALUE = 0.46;
const GLOW_MAX_VALUE = 0.76;
/** 光晕外圈颜色比内圈暗的比例（参考 Stitch 优化稿的两段不同颜色径向渐变） */
const GLOW_MID_VALUE_RATIO = 0.62;
/** 底色四档亮度（0–1），比纯黑亮、又压得住上面的白字 */
const BASE_VALUES = [0.106, 0.141, 0.157, 0.102] as const;
const BASE_STOPS = [0, 36, 68, 100] as const;

interface Zone {
  rect: readonly [number, number, number, number];
  ellipse: string;
  alpha: number;
  midAlpha: number;
  midStop: number;
  endStop: number;
}

/** 与 Stitch 参考稿一致的三处光晕位置；矩形按露出区域的比例取样 */
const ZONES: readonly Zone[] = [
  {
    rect: [0.55, 1, 0.12, 0.62],
    ellipse: "ellipse 85% 58% at 78% 48%",
    alpha: 0.36,
    midAlpha: 0.18,
    midStop: 46,
    endStop: 78,
  },
  {
    rect: [0, 0.42, 0.42, 0.88],
    ellipse: "ellipse 75% 55% at 18% 72%",
    alpha: 0.34,
    midAlpha: 0.18,
    midStop: 52,
    endStop: 82,
  },
  {
    rect: [0.35, 0.85, 0.62, 1],
    ellipse: "ellipse 90% 52% at 62% 96%",
    alpha: 0.32,
    midAlpha: 0.16,
    midStop: 50,
    endStop: 84,
  },
];

export type BackdropAnchor = "center" | "top";
type Rgb = [number, number, number];

interface Hsv {
  h: number;
  s: number;
  v: number;
}

const cache = new Map<string, Promise<string | null>>();

function clamp(value: number, min: number, max: number): number {
  return Math.max(min, Math.min(max, value));
}

function rgbToHsv([r, g, b]: Rgb): Hsv {
  const rn = r / 255;
  const gn = g / 255;
  const bn = b / 255;
  const max = Math.max(rn, gn, bn);
  const min = Math.min(rn, gn, bn);
  const delta = max - min;
  let h = 0;
  if (delta > 0) {
    if (max === rn) h = ((gn - bn) / delta) % 6;
    else if (max === gn) h = (bn - rn) / delta + 2;
    else h = (rn - gn) / delta + 4;
    h *= 60;
    if (h < 0) h += 360;
  }
  return { h: h / 360, s: max === 0 ? 0 : delta / max, v: max };
}

function hsvToRgb(h: number, s: number, v: number): Rgb {
  const hue = (((h % 1) + 1) % 1) * 6;
  const c = v * s;
  const x = c * (1 - Math.abs((hue % 2) - 1));
  const m = v - c;
  const [r, g, b] =
    hue < 1 ? [c, x, 0] : hue < 2 ? [x, c, 0] : hue < 3 ? [0, c, x] : hue < 4 ? [0, x, c] : hue < 5 ? [x, 0, c] : [c, 0, x];
  return [Math.round((r + m) * 255), Math.round((g + m) * 255), Math.round((b + m) * 255)];
}

function rgbCss([r, g, b]: Rgb): string {
  return `rgb(${r}, ${g}, ${b})`;
}

function rgbaCss([r, g, b]: Rgb, alpha: number): string {
  return `rgba(${r}, ${g}, ${b}, ${alpha})`;
}

function averageRegion(
  data: ArrayLike<number>,
  grid: number,
  x0: number,
  x1: number,
  y0: number,
  y1: number,
): Rgb {
  const xs = Math.max(0, Math.floor(x0 * grid));
  const xe = Math.min(grid, Math.max(xs + 1, Math.ceil(x1 * grid)));
  const ys = Math.max(0, Math.floor(y0 * grid));
  const ye = Math.min(grid, Math.max(ys + 1, Math.ceil(y1 * grid)));
  let r = 0;
  let g = 0;
  let b = 0;
  let count = 0;
  for (let y = ys; y < ye; y++) {
    for (let x = xs; x < xe; x++) {
      const index = (y * grid + x) * 4;
      r += data[index];
      g += data[index + 1];
      b += data[index + 2];
      count++;
    }
  }
  return [r / count, g / count, b / count];
}

/** 按「饱和度² ×（亮度 + 0.25）」加权求色相平均，与 hero-ambient-color.ts 同一口径 */
function dominantHue(data: ArrayLike<number>): { hue: number; saturation: number; weight: number } {
  let x = 0;
  let y = 0;
  let saturationSum = 0;
  let weightSum = 0;
  for (let index = 0; index + 3 < data.length; index += 4) {
    const { h, s, v } = rgbToHsv([data[index], data[index + 1], data[index + 2]]);
    if (v <= 0.12 || s <= 0.04) continue;
    const weight = s * s * (v + 0.25);
    x += Math.cos(h * 2 * Math.PI) * weight;
    y += Math.sin(h * 2 * Math.PI) * weight;
    saturationSum += s * weight;
    weightSum += weight;
  }
  if (weightSum <= 0.5) return { hue: 0, saturation: 0, weight: weightSum };
  let hue = Math.atan2(y, x) / (2 * Math.PI);
  if (hue < 0) hue += 1;
  return {
    hue,
    saturation: Math.min(0.72, Math.max(0.28, (saturationSum / weightSum) * 1.1)),
    weight: weightSum,
  };
}

/** 露出区域的 RGBA 像素网格 → 整页海报色渐变氛围底（CSS background 字符串）；纯函数便于单测 */
export function ambientGradientFromPixels(data: ArrayLike<number>, grid = GRID): string {
  const bottom = averageRegion(data, grid, 0, 1, 0.88, 1);
  const bottomHsv = rgbToHsv(bottom);
  const dominant = dominantHue(data);
  // 底边近黑 / 无彩色（夜景黑边、纯灰片）时改用整张图的主色相，避免底色变成死黑或乱入杂色
  const useDominant = bottomHsv.v <= 0.14 || bottomHsv.s <= 0.06;
  const baseHue = useDominant && dominant.weight > 0.5 ? dominant.hue : bottomHsv.h;
  const baseSat = useDominant && dominant.weight > 0.5 ? dominant.saturation : bottomHsv.s;
  const neutral = baseSat < 0.08;
  const baseSaturation = neutral ? 0 : clamp(baseSat, 0.28, 0.42);
  const baseColors = BASE_VALUES.map((value, index) =>
    hsvToRgb(baseHue, baseSaturation * [0.9, 1, 1.05, 0.9][index], value),
  );
  const glows = ZONES.map(({ rect, ellipse, alpha, midAlpha, midStop, endStop }) => {
    const average = averageRegion(data, grid, ...rect);
    const hsv = rgbToHsv(average);
    let hue = hsv.h;
    let saturation = hsv.s;
    let value = hsv.v;
    if (hsv.v < 0.08 || hsv.s < 0.1) {
      hue = baseHue;
      saturation = neutral ? 0 : 0.55;
      value = 0.55;
    } else {
      saturation = clamp(hsv.s * SATURATION_BOOST, GLOW_MIN_SATURATION, GLOW_MAX_SATURATION);
      value = clamp(hsv.v * 0.95, GLOW_MIN_VALUE, GLOW_MAX_VALUE);
    }
    const color = hsvToRgb(hue, saturation, value);
    const midColor = hsvToRgb(hue, saturation, value * GLOW_MID_VALUE_RATIO);
    return `radial-gradient(${ellipse}, ${rgbaCss(color, alpha)} 0%, ${rgbaCss(midColor, midAlpha)} ${midStop}%, ${rgbaCss(midColor, 0)} ${endStop}%)`;
  });
  const base = `linear-gradient(180deg, ${baseColors
    .map((color, index) => `${rgbCss(color)} ${BASE_STOPS[index]}%`)
    .join(", ")})`;
  return [...glows, base].join(", ");
}

function loadImage(url: string): Promise<HTMLImageElement> {
  return new Promise((resolve, reject) => {
    const img = new Image();
    img.crossOrigin = "anonymous";
    img.decoding = "async";
    img.onload = () => resolve(img);
    img.onerror = () => reject(new Error("大图加载失败"));
    img.src = withImageWidth(url, SAMPLE_WIDTH);
  });
}

function renderGradient(
  img: HTMLImageElement,
  containerAspect: number,
  anchor: BackdropAnchor,
): string | null {
  const width = img.naturalWidth;
  const height = img.naturalHeight;
  if (!width || !height) return null;
  const visible = visibleRect(width, height, containerAspect, anchor);
  const canvas = document.createElement("canvas");
  canvas.width = GRID;
  canvas.height = GRID;
  const context = canvas.getContext("2d", { willReadFrequently: true });
  if (!context) return null;
  context.imageSmoothingQuality = "high";
  context.drawImage(img, visible.x, visible.y, visible.width, visible.height, 0, 0, GRID, GRID);
  // 跨域图片会在这里抛 SecurityError（画布被污染），由调用方 catch 回落
  const { data } = context.getImageData(0, 0, GRID, GRID);
  return ambientGradientFromPixels(data, GRID);
}

/** 生成大图对应的整页海报色渐变氛围底（CSS background 字符串）；读不到返回 null */
export function heroAmbientGradient(
  url: string,
  containerAspect: number,
  anchor: BackdropAnchor = "center",
): Promise<string | null> {
  if (!url || !(containerAspect > 0)) return Promise.resolve(null);
  const key = `${url}#${Math.round(containerAspect * 100)}#${anchor}`;
  const hit = cache.get(key);
  if (hit) return hit;
  const pending = loadImage(url)
    .then((img) => renderGradient(img, containerAspect, anchor))
    .catch(() => null);
  cache.set(key, pending);
  void pending.then((gradient) => {
    if (!gradient) cache.delete(key);
  });
  return pending;
}

/**
 * 大图画框的整页海报色渐变氛围底：画框（container）挂上、地址就绪后按它当下的宽高比与
 * 裁切锚点生成；取到之前与取不到时都是 null（页面按黑底画）。换图 / 改窗口尺寸时
 * 保留旧底图直到新底图算出，不闪黑。
 */
export function useHeroAmbientGradient(
  src: string | undefined,
  container: HTMLElement | null,
  anchor: BackdropAnchor = "center",
): string | null {
  const [aspect, setAspect] = useState<number | null>(null);
  useEffect(() => {
    if (!container) {
      setAspect(null);
      return;
    }
    const measure = () =>
      container.clientHeight > 0 ? container.clientWidth / container.clientHeight : null;
    // 首次测量立即生效；之后的尺寸变化（侧栏展开/收起、拖拽窗口）等连续变化停下再更新。
    // 否则侧栏 300ms 过渡期间每一帧都会触发新宽高比 → 重算渐变 → 0.5s 交叉淡入多层叠在一起，
    // 背景跟着闪。旧渐变先保留，稳定后只换一次。
    setAspect(measure());
    if (typeof ResizeObserver === "undefined") return;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const observer = new ResizeObserver(() => {
      if (timer !== undefined) clearTimeout(timer);
      timer = setTimeout(() => {
        timer = undefined;
        setAspect(measure());
      }, 160);
    });
    observer.observe(container);
    return () => {
      observer.disconnect();
      if (timer !== undefined) clearTimeout(timer);
    };
  }, [container]);
  const [gradient, setGradient] = useState<string | null>(null);
  useEffect(() => {
    if (!src || !aspect) {
      if (!src) setGradient(null);
      return;
    }
    let cancelled = false;
    void heroAmbientGradient(src, aspect, anchor).then((next) => {
      if (!cancelled) setGradient(next);
    });
    return () => {
      cancelled = true;
    };
  }, [src, aspect, anchor]);
  return gradient;
}
