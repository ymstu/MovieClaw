/**
 * 媒体库静态封面生成——纯 Canvas 2D 绘制逻辑。
 *
 * 22 套模板对应 NanShare 的 static_1..static_22，画布固定 16:9（854×480 参考
 * 坐标系，再按实际分辨率等比缩放）。不依赖 React / 网络 / 图片解码：调用方把
 * 已经加载好的海报图（以及可选的横版剧照）传进来，按选定模板、标题、副标题和
 * 分辨率画到 canvas 上。同一套绘制既用于弹窗里的实时预览，也用于导出 JPEG
 * 上传，还能在 node:test 里用假 context 验证每种模板都不会抛错。
 */

export type CoverStyleId =
  | "static_1"
  | "static_2"
  | "static_3"
  | "static_4"
  | "static_5"
  | "static_6"
  | "static_7"
  | "static_8"
  | "static_9"
  | "static_10"
  | "static_11"
  | "static_12"
  | "static_13"
  | "static_14"
  | "static_15"
  | "static_16"
  | "static_17"
  | "static_18"
  | "static_19"
  | "static_20"
  | "static_21"
  | "static_22";

export type CoverResolutionId = "480p" | "720p" | "1080p";

export interface CoverResolution {
  id: CoverResolutionId;
  width: number;
  height: number;
}

export const COVER_STYLES: readonly CoverStyleId[] = [
  "static_1",
  "static_2",
  "static_3",
  "static_4",
  "static_5",
  "static_6",
  "static_7",
  "static_8",
  "static_9",
  "static_10",
  "static_11",
  "static_12",
  "static_13",
  "static_14",
  "static_15",
  "static_16",
  "static_17",
  "static_18",
  "static_19",
  "static_20",
  "static_21",
  "static_22",
];

export const COVER_RESOLUTIONS: readonly CoverResolution[] = [
  { id: "480p", width: 854, height: 480 },
  { id: "720p", width: 1280, height: 720 },
  { id: "1080p", width: 1920, height: 1080 },
];

export interface CoverRenderInput {
  width: number;
  height: number;
  style: CoverStyleId;
  title: string;
  subtitle: string;
  /** 竖版海报（2:3）；不足时循环复用，空数组时只画底色与标题 */
  posters: CanvasImageSource[];
  /** 横版剧照/背景；为空时回落到 posters */
  backdrops?: CanvasImageSource[];
}

const REF_W = 854;
const REF_H = 480;
const TITLE_SIZE = (170 * REF_H) / 1080;
const SUBTITLE_SIZE = 36;
const BG_BLUR = 30;

const TITLE_FONT_FAMILY =
  '"PingFang SC", "Hiragino Sans GB", "Microsoft YaHei", "Noto Sans CJK SC", "Source Han Sans SC", system-ui, -apple-system, "Segoe UI", sans-serif';
const SUBTITLE_FONT_FAMILY = 'Georgia, "Times New Roman", "Noto Serif", serif';

function imageSize(image: CanvasImageSource): { width: number; height: number } {
  const candidate = image as unknown as {
    naturalWidth?: number;
    naturalHeight?: number;
    videoWidth?: number;
    videoHeight?: number;
    width?: number;
    height?: number;
  };
  const width = candidate.naturalWidth || candidate.videoWidth || candidate.width || 0;
  const height = candidate.naturalHeight || candidate.videoHeight || candidate.height || 0;
  return { width, height };
}

function roundedRectPath(
  ctx: CanvasRenderingContext2D,
  x: number,
  y: number,
  w: number,
  h: number,
  radius: number,
): void {
  const r = Math.max(0, Math.min(radius, w / 2, h / 2));
  ctx.beginPath();
  ctx.moveTo(x + r, y);
  ctx.lineTo(x + w - r, y);
  ctx.arcTo(x + w, y, x + w, y + r, r);
  ctx.lineTo(x + w, y + h - r);
  ctx.arcTo(x + w, y + h, x + w - r, y + h, r);
  ctx.lineTo(x + r, y + h);
  ctx.arcTo(x, y + h, x, y + h - r, r);
  ctx.lineTo(x, y + r);
  ctx.arcTo(x, y, x + r, y, r);
  ctx.closePath();
}

function roundedPolygonPath(
  ctx: CanvasRenderingContext2D,
  points: Array<[number, number]>,
  radius: number,
): void {
  const n = points.length;
  if (n < 3) return;
  ctx.beginPath();
  const r = Math.max(0, radius);
  const [sx, sy] = points[0];
  const [lx, ly] = points[n - 1];
  const startX = sx + ((lx - sx) * r) / Math.hypot(lx - sx, ly - sy || 1);
  const startY = sy + ((ly - sy) * r) / Math.hypot(lx - sx, ly - sy || 1);
  ctx.moveTo(startX, startY);
  for (let i = 0; i < n; i += 1) {
    const curr = points[i];
    const next = points[(i + 1) % n];
    ctx.arcTo(curr[0], curr[1], next[0], next[1], r);
  }
  ctx.closePath();
}

function drawImageCoverRaw(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource,
  x: number,
  y: number,
  w: number,
  h: number,
): void {
  const { width: iw, height: ih } = imageSize(image);
  if (!iw || !ih) return;
  const scale = Math.max(w / iw, h / ih);
  const sw = w / scale;
  const sh = h / scale;
  const sx = (iw - sw) / 2;
  const sy = (ih - sh) / 2;
  ctx.drawImage(image, sx, sy, sw, sh, x, y, w, h);
}

function pickAt(images: readonly CanvasImageSource[], index: number): CanvasImageSource | null {
  if (!images.length) return null;
  const normalized = ((index % images.length) + images.length) % images.length;
  return images[normalized];
}

function posterAt(posters: readonly CanvasImageSource[], index: number): CanvasImageSource | null {
  return pickAt(posters, index);
}

function backdropAt(
  backdrops: readonly CanvasImageSource[],
  posters: readonly CanvasImageSource[],
  index: number,
): CanvasImageSource | null {
  return pickAt(backdrops.length ? backdrops : posters, index);
}

interface BackgroundOptions {
  blur?: number;
  brightness?: number;
  vignette?: number;
  leftGradient?: number;
}

function createScratchCanvas(
  ctx: CanvasRenderingContext2D,
  width: number,
  height: number,
): HTMLCanvasElement | OffscreenCanvas | null {
  const canvas = (ctx as unknown as { canvas?: HTMLCanvasElement }).canvas;
  const doc = canvas?.ownerDocument ?? (typeof document !== "undefined" ? document : null);
  if (doc?.createElement) {
    const scratch = doc.createElement("canvas");
    scratch.width = Math.max(1, Math.round(width));
    scratch.height = Math.max(1, Math.round(height));
    return scratch;
  }
  if (typeof OffscreenCanvas !== "undefined") {
    return new OffscreenCanvas(Math.max(1, Math.round(width)), Math.max(1, Math.round(height)));
  }
  return null;
}

function getContextScale(ctx: CanvasRenderingContext2D): { sx: number; sy: number } {
  const transform = typeof ctx.getTransform === "function" ? ctx.getTransform() : null;
  return {
    sx: transform && transform.a ? Math.abs(transform.a) : 1,
    sy: transform && transform.d ? Math.abs(transform.d) : 1,
  };
}

function drawImageContainRaw(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource,
  x: number,
  y: number,
  w: number,
  h: number,
): void {
  const { width: iw, height: ih } = imageSize(image);
  if (!iw || !ih) return;
  const scale = Math.min(w / iw, h / ih);
  const dw = iw * scale;
  const dh = ih * scale;
  ctx.drawImage(image, x + (w - dw) / 2, y + (h - dh) / 2, dw, dh);
}

/** 把图片按 cover 铺满参考画布；可选模糊 / 亮度 / 透明度 / 额外 filter。 */
function drawCoverLayer(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource,
  options: { blur?: number; brightness?: number; alpha?: number; filter?: string } = {},
): void {
  const { blur = 0, brightness = 1, alpha = 1, filter } = options;
  const filters: string[] = [];
  if (blur > 0) filters.push(`blur(${blur}px)`);
  if (brightness !== 1) filters.push(`brightness(${brightness})`);
  if (filter) filters.push(filter);

  const { width: iw, height: ih } = imageSize(image);

  if (blur > 0 && iw && ih) {
    const margin = Math.ceil(blur * 3 + 8);
    const { sx: scaleX, sy: scaleY } = getContextScale(ctx);
    const base = createScratchCanvas(
      ctx,
      (REF_W + margin * 2) * scaleX,
      (REF_H + margin * 2) * scaleY,
    );
    const scratch = base
      ? createScratchCanvas(
          ctx,
          (REF_W + margin * 2) * scaleX,
          (REF_H + margin * 2) * scaleY,
        )
      : null;
    const baseCtx = base?.getContext("2d") as CanvasRenderingContext2D | null;
    const scratchCtx = scratch?.getContext("2d") as CanvasRenderingContext2D | null;
    if (base && baseCtx && scratch && scratchCtx) {
      baseCtx.save();
      baseCtx.scale(scaleX, scaleY);
      const scale = Math.max(REF_W / iw, REF_H / ih);
      const dw = iw * scale;
      const dh = ih * scale;
      const imgX = margin + (REF_W - dw) / 2;
      const imgY = margin + (REF_H - dh) / 2;
      baseCtx.drawImage(image, imgX, imgY, dw, dh);
      // 用边缘像素向外延伸一圈，避免模糊在画布边缘采样到透明像素而发黑。
      const edge = Math.max(1, margin);
      baseCtx.drawImage(image, 0, 0, 1, ih, imgX - edge, imgY, edge, dh);
      baseCtx.drawImage(image, iw - 1, 0, 1, ih, imgX + dw, imgY, edge, dh);
      baseCtx.drawImage(image, 0, 0, iw, 1, imgX, imgY - edge, dw, edge);
      baseCtx.drawImage(image, 0, ih - 1, iw, 1, imgX, imgY + dh, dw, edge);
      baseCtx.drawImage(image, 0, 0, 1, 1, imgX - edge, imgY - edge, edge, edge);
      baseCtx.drawImage(image, iw - 1, 0, 1, 1, imgX + dw, imgY - edge, edge, edge);
      baseCtx.drawImage(image, 0, ih - 1, 1, 1, imgX - edge, imgY + dh, edge, edge);
      baseCtx.drawImage(image, iw - 1, ih - 1, 1, 1, imgX + dw, imgY + dh, edge, edge);
      baseCtx.restore();

      scratchCtx.save();
      scratchCtx.scale(scaleX, scaleY);
      if (filters.length) scratchCtx.filter = filters.join(" ");
      scratchCtx.drawImage(base, 0, 0, REF_W + margin * 2, REF_H + margin * 2);
      scratchCtx.restore();

      ctx.save();
      if (alpha !== 1) ctx.globalAlpha *= alpha;
      ctx.drawImage(scratch, -margin, -margin, REF_W + margin * 2, REF_H + margin * 2);
      ctx.restore();
      return;
    }
  }

  ctx.save();
  if (alpha !== 1) ctx.globalAlpha *= alpha;
  if (filters.length) ctx.filter = filters.join(" ");
  drawImageCoverRaw(ctx, image, 0, 0, REF_W, REF_H);
  ctx.restore();
}

const dominantColorCache = new WeakMap<object, [number, number, number] | null>();

function sampleDominantColor(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource,
): [number, number, number] | null {
  if (typeof image !== "object" || image === null) return null;
  const key = image as object;
  const cached = dominantColorCache.get(key);
  if (cached !== undefined) return cached;
  const scratch = createScratchCanvas(ctx, 24, 24);
  const scratchCtx = scratch?.getContext("2d") as CanvasRenderingContext2D | null;
  let result: [number, number, number] | null = null;
  if (scratch && scratchCtx) {
    try {
      drawImageCoverRaw(scratchCtx, image, 0, 0, 24, 24);
      const data = scratchCtx.getImageData(0, 0, 24, 24).data;
      const sr: number[] = [];
      const sg: number[] = [];
      const sb: number[] = [];
      let ar = 0;
      let ag = 0;
      let ab = 0;
      let an = 0;
      let lr = 0;
      let lg = 0;
      let lb = 0;
      let ln = 0;
      for (let i = 0; i < data.length; i += 4) {
        if (data[i + 3] < 128) continue;
        const cr = data[i];
        const cg = data[i + 1];
        const cb = data[i + 2];
        ar += cr;
        ag += cg;
        ab += cb;
        an += 1;
        const luma = 0.299 * cr + 0.587 * cg + 0.114 * cb;
        if (luma >= 25 && luma <= 235) {
          lr += cr;
          lg += cg;
          lb += cb;
          ln += 1;
          const sat = Math.max(cr, cg, cb) - Math.min(cr, cg, cb);
          if (sat >= 40) {
            sr.push(cr);
            sg.push(cg);
            sb.push(cb);
          }
        }
      }
      const median = (values: number[]) => {
        values.sort((a, b) => a - b);
        return values[values.length >> 1];
      };
      if (sr.length > 0) result = [median(sr), median(sg), median(sb)];
      else if (ln > 0) result = [lr / ln, lg / ln, lb / ln];
      else if (an > 0) result = [ar / an, ag / an, ab / an];
    } catch {
      result = null;
    }
  }
  dominantColorCache.set(key, result);
  return result;
}

function rgbString(color: [number, number, number], factor = 1): string {
  const clamp = (value: number) => Math.max(0, Math.min(255, Math.round(value)));
  return `rgb(${clamp(color[0] * factor)}, ${clamp(color[1] * factor)}, ${clamp(color[2] * factor)})`;
}

/** 椭圆径向暗角：t=0 中心、t=1 四角，alpha = strength * t^power。 */
function applyEllipticalVignette(
  ctx: CanvasRenderingContext2D,
  stops: Array<[number, number]>,
): void {
  ctx.save();
  ctx.translate(REF_W / 2, REF_H / 2);
  ctx.scale(1, REF_H / REF_W);
  const radius = (REF_W / 2) * Math.SQRT2;
  const gradient = ctx.createRadialGradient(0, 0, 0, 0, 0, radius);
  for (const [t, alpha] of stops) {
    gradient.addColorStop(t, `rgba(0, 0, 0, ${alpha})`);
  }
  ctx.fillStyle = gradient;
  ctx.fillRect(-900, -900, 1800, 1800);
  ctx.restore();
}

/** 覆盖整个参考画布的轻微胶片颗粒（仅背景使用）。 */
function drawFilmGrain(
  ctx: CanvasRenderingContext2D,
  seed: number,
  strength: number,
): void {
  if (!(strength > 0)) return;
  const size = 128;
  const tile = createScratchCanvas(ctx, size, size);
  const tileCtx = tile?.getContext("2d") as CanvasRenderingContext2D | null;
  if (!tile || !tileCtx) return;
  let state = seed >>> 0;
  const rand = () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let t = state;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
  const image = tileCtx.createImageData(size, size);
  const data = image.data;
  // 噪声目标标准差约等于 strength；中等亮度下 0.577 * alpha * 130 ≈ strength。
  const maxAlpha = Math.max(0, Math.min(1, strength / 75));
  for (let i = 0; i < data.length; i += 4) {
    const n = rand() * 2 - 1;
    const value = n >= 0 ? 255 : 0;
    data[i] = value;
    data[i + 1] = value;
    data[i + 2] = value;
    data[i + 3] = Math.round(Math.abs(n) * maxAlpha * 255);
  }
  tileCtx.putImageData(image, 0, 0);
  const pattern = ctx.createPattern?.(tile, "repeat");
  if (!pattern) return;
  ctx.save();
  ctx.fillStyle = pattern;
  ctx.fillRect(0, 0, REF_W, REF_H);
  ctx.restore();
}

/** 把灰度径向渐变以 multiply 方式压到已有画面上；k 为 0..1 的亮度系数。 */
function applyRadialMultiplyAt(
  ctx: CanvasRenderingContext2D,
  cx: number,
  cy: number,
  rx: number,
  ry: number,
  kAt: (rell: number) => number,
): void {
  ctx.save();
  ctx.globalCompositeOperation = "multiply";
  ctx.translate(cx, cy);
  ctx.scale(1, ry / rx);
  const maxRel = Math.SQRT2;
  const radius = rx * maxRel;
  const gradient = ctx.createRadialGradient(0, 0, 0, 0, 0, radius);
  const steps = 14;
  for (let i = 0; i <= steps; i += 1) {
    const t = i / steps;
    const k = Math.max(0, Math.min(1, kAt(t * maxRel)));
    const value = Math.round(k * 255);
    gradient.addColorStop(t, `rgb(${value}, ${value}, ${value})`);
  }
  ctx.fillStyle = gradient;
  ctx.fillRect(-900, -900, 1800, 1800);
  ctx.restore();
}

function applyRadialMultiply(
  ctx: CanvasRenderingContext2D,
  kAt: (rell: number) => number,
): void {
  applyRadialMultiplyAt(ctx, REF_W / 2, REF_H / 2, REF_W / 2, REF_H / 2, kAt);
}

/** 样式 2–4：主色底 + contain 矩形外叠加模糊 cover、矩形内叠加清晰 contain（加法混合）+ 可选白色叠层。 */
function drawContainBlurBackground(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource | null,
  options: {
    blur?: number;
    blurWeight?: number;
    baseFactor?: number;
    containAlpha?: number;
    whiteOverlay?: number;
    grainSeed?: number;
    grainStrength?: number;
  } = {},
): void {
  if (!image) return;
  const {
    blur = 30,
    blurWeight = 0.2,
    baseFactor = 0.67,
    containAlpha = 0.2,
    whiteOverlay = 0,
    grainSeed = 1,
    grainStrength = 0,
  } = options;
  const dominant = sampleDominantColor(ctx, image);
  ctx.save();
  if (dominant) {
    // 颗粒噪声在亮/暗通道上的均值偏移不同，填充底色时做轻微补偿。
    const clamp = (v: number) => Math.max(0, Math.min(255, Math.round(v)));
    const r = clamp(dominant[0] * baseFactor + 0.5 * grainStrength);
    const g = clamp(dominant[1] * baseFactor - 0.55 * grainStrength);
    const b = clamp(dominant[2] * baseFactor - 0.65 * grainStrength);
    ctx.fillStyle = `rgb(${r}, ${g}, ${b})`;
  } else {
    ctx.fillStyle = "rgb(153, 38, 36)";
  }
  ctx.fillRect(0, 0, REF_W, REF_H);
  ctx.restore();

  const { width: iw, height: ih } = imageSize(image);
  if (iw && ih) {
    const scale = Math.min(REF_W / iw, REF_H / ih);
    const dw = iw * scale;
    const dh = ih * scale;
    const dx = (REF_W - dw) / 2;
    const dy = (REF_H - dh) / 2;

    // contain 矩形之外：加法叠加模糊 cover 图
    ctx.save();
    ctx.beginPath();
    ctx.rect(0, 0, REF_W, REF_H);
    ctx.rect(dx, dy, dw, dh);
    ctx.clip("evenodd");
    ctx.globalCompositeOperation = "lighter";
    ctx.globalAlpha *= blurWeight;
    drawCoverLayer(ctx, image, { blur });
    ctx.restore();

    // contain 矩形之内：加法叠加清晰 contain 图
    ctx.save();
    ctx.beginPath();
    ctx.rect(dx, dy, dw, dh);
    ctx.clip();
    ctx.globalCompositeOperation = "lighter";
    ctx.globalAlpha *= containAlpha;
    drawImageContainRaw(ctx, image, 0, 0, REF_W, REF_H);
    ctx.restore();

    if (whiteOverlay > 0) {
      ctx.save();
      ctx.fillStyle = `rgba(255, 255, 255, ${whiteOverlay})`;
      ctx.fillRect(dx, dy, dw, dh);
      ctx.restore();
    }
  }
  drawFilmGrain(ctx, grainSeed, grainStrength);
}

/** 样式 11：轻微放大的锐利 cover 背景 + 强径向压暗（中心保持原亮度）。 */
/** 样式 5–16 通用：主色底 + 模糊 cover 图（权重 weight）+ 椭圆暗角。 */
function drawSoftBackground(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource | null,
  options: {
    blur?: number;
    weight?: number;
    colorFactor?: number;
    vignette?: number;
    grainSeed?: number;
    grainStrength?: number;
  } = {},
): void {
  if (!image) return;
  const {
    blur = 30,
    weight = 0.35,
    colorFactor = 0.35,
    vignette = 0.65,
    grainSeed = 1,
    grainStrength = 0,
  } = options;
  const dominant = sampleDominantColor(ctx, image);
  if (dominant) {
    ctx.save();
    ctx.fillStyle = rgbString(dominant, colorFactor);
    ctx.fillRect(0, 0, REF_W, REF_H);
    ctx.restore();
    ctx.save();
    ctx.globalAlpha *= weight;
    drawCoverLayer(ctx, image, { blur });
    ctx.restore();
  } else {
    drawCoverLayer(ctx, image, { blur, brightness: 0.55 });
  }
  const stops: Array<[number, number]> = [];
  for (let i = 0; i <= 8; i += 1) {
    const t = i / 8;
    stops.push([t, vignette * t * t]);
  }
  applyEllipticalVignette(ctx, stops);
  if (grainStrength > 0) drawFilmGrain(ctx, grainSeed, grainStrength);
}

/** 样式 13：主色纯色底 + 中心轻微提亮。 */
function drawFlatColorBackground(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource | null,
): void {
  if (!image) return;
  const dominant = sampleDominantColor(ctx, image);
  ctx.save();
  ctx.fillStyle = dominant ? rgbString(dominant, 0.3) : "rgb(68, 17, 16)";
  ctx.fillRect(0, 0, REF_W, REF_H);
  ctx.restore();
  const stops: Array<[number, number]> = [];
  for (let i = 0; i <= 8; i += 1) {
    const t = i / 8;
    stops.push([t, 0.17 * t ** 5]);
  }
  applyEllipticalVignette(ctx, stops);
}

/** 样式 1：放大 poster 主体 + 低透明度 contain 叠层 + 左侧压暗渐变。 */
function drawStyle1Background(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource | null,
): void {
  if (!image) return;
  const dominant = sampleDominantColor(ctx, image);
  ctx.save();
  ctx.fillStyle = dominant ? rgbString(dominant, 0.81) : "rgb(74, 20, 18)";
  ctx.fillRect(0, 0, REF_W, REF_H);
  ctx.restore();

  const { width: iw, height: ih } = imageSize(image);
  if (iw && ih) {
    const scale = 999 / ih;
    const dw = iw * scale;
    const dh = ih * scale;
    const left = 547 - dw / 2;
    const top = 238 - dh / 2;
    ctx.save();
    ctx.filter = "brightness(0.81)";
    ctx.drawImage(image, left, top, dw, dh);
    ctx.restore();
    ctx.save();
    ctx.globalAlpha *= 0.06;
    ctx.filter = "brightness(0.81)";
    drawImageContainRaw(ctx, image, 0, 0, REF_W, REF_H);
    ctx.restore();
  }

  const gradient = ctx.createLinearGradient(0, 0, 510, 0);
  const stops: Array<[number, number]> = [
    [0, 0.89],
    [0.2, 0.81],
    [0.4, 0.7],
    [0.51, 0.62],
    [0.61, 0.56],
    [0.71, 0.34],
    [0.8, 0.18],
    [0.9, 0.058],
    [1, 0],
  ];
  for (const [t, alpha] of stops) gradient.addColorStop(t, `rgba(0, 0, 0, ${alpha})`);
  ctx.save();
  ctx.fillStyle = gradient;
  ctx.fillRect(0, 0, 510, REF_H);
  ctx.restore();
}

function drawBackground(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource | null,
  options: BackgroundOptions = {},
): void {
  if (!image) return;
  const { blur = 0, brightness = 1, vignette = 0, leftGradient = 0 } = options;
  drawCoverLayer(ctx, image, { blur, brightness });

  if (leftGradient > 0) {
    const gradient = ctx.createLinearGradient(0, 0, 500, 0);
    gradient.addColorStop(0, `rgba(0, 0, 0, ${leftGradient})`);
    gradient.addColorStop(1, "rgba(0, 0, 0, 0)");
    ctx.fillStyle = gradient;
    ctx.fillRect(0, 0, 500, REF_H);
  }
  if (vignette > 0) {
    const stops: Array<[number, number]> = [];
    for (let i = 0; i <= 8; i += 1) {
      const t = i / 8;
      stops.push([t, vignette * t * t]);
    }
    applyEllipticalVignette(ctx, stops);
  }
}

interface CardShadow {
  blur?: number;
  offsetY?: number;
  color?: string;
}

interface CardOptions {
  cx: number;
  cy: number;
  w: number;
  h: number;
  radius?: number;
  rotation?: number;
  brightness?: number;
  shadow?: boolean | CardShadow;
  blur?: number;
  filter?: string;
  alpha?: number;
  fit?: "cover" | "square";
}

function drawCard(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource | null,
  options: CardOptions,
): void {
  if (!image) return;
  const {
    cx,
    cy,
    w,
    h,
    radius = 8,
    rotation = 0,
    brightness = 1,
    shadow = true,
    blur = 0,
    filter,
    alpha = 1,
    fit = "cover",
  } = options;

  ctx.save();
  if (alpha < 1) ctx.globalAlpha = alpha;
  ctx.translate(cx, cy);
  if (rotation) ctx.rotate((rotation * Math.PI) / 180);

  if (shadow) {
    const config = typeof shadow === "object" ? shadow : {};
    ctx.save();
    ctx.shadowColor = config.color ?? "rgba(0, 0, 0, 0.55)";
    ctx.shadowBlur = config.blur ?? 14;
    ctx.shadowOffsetY = config.offsetY ?? 8;
    ctx.fillStyle = "#000000";
    roundedRectPath(ctx, -w / 2, -h / 2, w, h, radius);
    ctx.fill();
    ctx.restore();
  }

  ctx.save();
  roundedRectPath(ctx, -w / 2, -h / 2, w, h, radius);
  ctx.clip();
  const filters: string[] = [];
  if (blur > 0) filters.push(`blur(${blur}px)`);
  if (filter) filters.push(filter);
  if (filters.length) ctx.filter = filters.join(" ");
  if (fit === "square") {
    // 取源图居中正方形再拉伸填满卡片（窄卡片会等比压窄字形）。
    const { width: iw, height: ih } = imageSize(image);
    if (iw && ih) {
      const side = Math.min(iw, ih);
      ctx.drawImage(image, (iw - side) / 2, (ih - side) / 2, side, side, -w / 2, -h / 2, w, h);
    }
  } else {
    drawImageCoverRaw(ctx, image, -w / 2, -h / 2, w, h);
  }
  ctx.filter = "none";
  if (brightness < 1) {
    ctx.fillStyle = `rgba(0, 0, 0, ${Math.max(0, Math.min(1, 1 - brightness))})`;
    ctx.fillRect(-w / 2, -h / 2, w, h);
  }
  ctx.restore();
  ctx.restore();
}

/**
 * 把标题按可用宽度折行。中文逐字、拉丁文按词折行，避免英文单词被拦腰截断。
 * 导出的纯函数供测试直接验证换行规则。
 */
export function wrapCoverText(
  text: string,
  maxWidth: number,
  measure: (text: string) => number,
): string[] {
  const cleaned = text.replace(/\s+/g, " ").trim();
  if (!cleaned) return [];
  const tokens =
    cleaned.match(
      /[\u3400-\u9fff\u3040-\u30ff\uac00-\ud7af]|[^\s\u3400-\u9fff\u3040-\u30ff\uac00-\ud7af]+|\s+/g,
    ) ?? [cleaned];
  const lines: string[] = [];
  let line = "";
  for (const token of tokens) {
    if (!line && /^\s+$/.test(token)) continue;
    const next = line + token;
    if (line && measure(next) > maxWidth) {
      lines.push(line.trimEnd());
      line = /^\s+$/.test(token) ? "" : token.trimStart();
    } else {
      line = next;
    }
  }
  if (line.trim()) lines.push(line.trimEnd());
  return lines;
}

/**
 * 在最大/最小字号之间找一个能塞进 maxLines 行的字号，超长时末行省略。
 */
export function fitCoverLines(
  text: string,
  maxWidth: number,
  maxLines: number,
  maxSize: number,
  minSize: number,
  setFont: (size: number) => void,
  measure: (text: string) => number,
): { lines: string[]; size: number } {
  const cleaned = text.replace(/\s+/g, " ").trim();
  if (!cleaned) return { lines: [], size: maxSize };
  const high = Math.max(8, Math.round(maxSize));
  const low = Math.max(8, Math.min(high, Math.round(minSize)));
  const step = Math.max(1, Math.ceil((high - low) / 24));
  let lines: string[] = [];
  let size = low;
  for (let candidate = high; candidate >= low; candidate -= step) {
    size = candidate;
    setFont(size);
    lines = wrapCoverText(cleaned, maxWidth, measure);
    if (lines.length <= maxLines && lines.every((line) => measure(line) <= maxWidth + 0.5)) {
      break;
    }
  }
  if (lines.length > maxLines) {
    lines = lines.slice(0, maxLines);
  }
  const fits = (value: string) => measure(value) <= maxWidth + 0.5;
  lines = lines.map((line) => {
    if (fits(line)) return line;
    let trimmed = line;
    while (Array.from(trimmed).length > 1 && !fits(trimmed + "…")) {
      trimmed = Array.from(trimmed).slice(0, -1).join("");
    }
    return trimmed + "…";
  });
  return { lines, size };
}

function fitSingleLine(
  ctx: CanvasRenderingContext2D,
  text: string,
  maxWidth: number,
  maxSize: number,
  minSize: number,
  setFont: (size: number) => void,
): { text: string; size: number } {
  const cleaned = text.replace(/\s+/g, " ").trim();
  if (!cleaned) return { text: "", size: maxSize };
  const low = Math.max(8, Math.min(maxSize, minSize));
  setFont(maxSize);
  if (ctx.measureText(cleaned).width <= maxWidth) return { text: cleaned, size: maxSize };

  let lo = low;
  let hi = maxSize;
  let best = low;
  for (let i = 0; i < 22; i += 1) {
    const mid = (lo + hi) / 2;
    setFont(mid);
    if (ctx.measureText(cleaned).width <= maxWidth) {
      best = mid;
      lo = mid;
    } else {
      hi = mid;
    }
  }
  setFont(best);
  if (ctx.measureText(cleaned).width <= maxWidth) return { text: cleaned, size: best };

  let output = cleaned;
  while (Array.from(output).length > 1) {
    const next = Array.from(output).slice(0, -1).join("");
    setFont(best);
    if (ctx.measureText(next + "…").width <= maxWidth) {
      output = next + "…";
      break;
    }
    output = next;
  }
  return { text: output, size: best };
}

interface CoverTextOptions {
  x: number;
  top: number;
  align?: "left" | "center";
  maxWidth: number;
  color?: string;
  glow?: boolean;
  shadow?: boolean | CardShadow;
}

function applyTextShadow(
  ctx: CanvasRenderingContext2D,
  shadow: boolean | CardShadow | undefined,
): void {
  if (shadow === false) {
    ctx.shadowColor = "transparent";
    ctx.shadowBlur = 0;
    ctx.shadowOffsetY = 0;
    return;
  }
  const config = typeof shadow === "object" ? shadow : {};
  ctx.shadowColor = config.color ?? "rgba(0, 0, 0, 0.55)";
  ctx.shadowBlur = config.blur ?? 10;
  ctx.shadowOffsetY = config.offsetY ?? 3;
}

function drawTitleText(
  ctx: CanvasRenderingContext2D,
  text: string,
  options: CoverTextOptions,
): void {
  const fit = fitSingleLine(
    ctx,
    text,
    options.maxWidth,
    TITLE_SIZE,
    TITLE_SIZE * 0.45,
    (size) => {
      ctx.font = `900 ${size}px ${TITLE_FONT_FAMILY}`;
    },
  );
  if (!fit.text) return;
  const size = fit.size;
  ctx.save();
  ctx.font = `900 ${size}px ${TITLE_FONT_FAMILY}`;
  ctx.textBaseline = "top";
  ctx.textAlign = options.align ?? "left";
  ctx.fillStyle = options.color ?? "#ffffff";
  const inkDx = size * 0.0265;
  const x = options.align === "center" ? options.x : options.x - inkDx;
  const y = options.top - inkDx;
  if (options.glow) {
    ctx.shadowColor = "rgba(255, 255, 255, 0.65)";
    ctx.shadowBlur = 12;
    ctx.shadowOffsetY = 0;
    ctx.fillText(fit.text, x, y);
    ctx.shadowColor = "rgba(255, 255, 255, 0.35)";
    ctx.shadowBlur = 4;
    ctx.fillText(fit.text, x, y);
  } else {
    applyTextShadow(ctx, options.shadow);
    ctx.fillText(fit.text, x, y);
  }
  ctx.restore();
}

function drawSubtitleText(
  ctx: CanvasRenderingContext2D,
  text: string,
  options: CoverTextOptions,
): void {
  const fit = fitSingleLine(
    ctx,
    text,
    options.maxWidth,
    SUBTITLE_SIZE,
    SUBTITLE_SIZE * 0.45,
    (size) => {
      ctx.font = `italic 700 ${size}px ${SUBTITLE_FONT_FAMILY}`;
    },
  );
  if (!fit.text) return;
  const size = fit.size;
  ctx.save();
  ctx.font = `italic 700 ${size}px ${SUBTITLE_FONT_FAMILY}`;
  ctx.textBaseline = "top";
  ctx.textAlign = options.align ?? "left";
  ctx.fillStyle = options.color ?? "#ffffff";
  const inkDx = size * 0.0556;
  const x = options.align === "center" ? options.x : options.x - inkDx;
  const y = options.top;
  // 系统衬线斜体比 NanShare 的展示字体略高，纵向轻微压缩以对齐字高与基线。
  const squash = 0.88;
  const inkTop = size / 12;
  ctx.translate(0, (y + inkTop) * (1 - squash));
  ctx.scale(1, squash);
  if (options.glow) {
    ctx.shadowColor = "rgba(255, 255, 255, 0.65)";
    ctx.shadowBlur = 10;
    ctx.shadowOffsetY = 0;
    ctx.fillText(fit.text, x, y);
    ctx.shadowColor = "rgba(255, 255, 255, 0.35)";
    ctx.shadowBlur = 4;
    ctx.fillText(fit.text, x, y);
  } else {
    applyTextShadow(ctx, options.shadow);
    ctx.fillText(fit.text, x, y);
  }
  ctx.restore();
}

function drawStandardText(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  variant: "standard" | "bottom" | "style13" = "standard",
): void {
  const top = variant === "bottom" ? 295 : variant === "style13" ? 77 : 75;
  const subtitleTop = variant === "bottom" ? 400 : 180;
  drawTitleText(ctx, input.title, {
    x: 48,
    top,
    maxWidth: 760,
    align: "left",
  });
  drawSubtitleText(ctx, input.subtitle, {
    x: 49,
    top: subtitleTop,
    maxWidth: 760,
    align: "left",
  });
}

function drawRoundedBar(
  ctx: CanvasRenderingContext2D,
  x: number,
  y: number,
  w: number,
  h: number,
  color: string,
): void {
  ctx.save();
  ctx.fillStyle = color;
  roundedRectPath(ctx, x, y, w, h, 2);
  ctx.fill();
  ctx.restore();
}

function style1(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
): void {
  drawStyle1Background(ctx, posterAt(posters, 0));
  const centersX = [97, 232, 367, 502, 637, 772];
  const centersY = [350, 354, 355, 353, 348, 346];
  for (let i = 0; i < 6; i += 1) {
    drawCard(ctx, posterAt(posters, i + 1), {
      cx: centersX[i],
      cy: centersY[i],
      w: 119,
      h: 181,
      radius: 8,
      shadow: { blur: 16, offsetY: 10, color: "rgba(0, 0, 0, 0.5)" },
    });
  }
  drawStandardText(ctx, input);
}

function style2(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawContainBlurBackground(ctx, backdropAt(backdrops, posters, 0), {
    blurWeight: 0.2,
    baseFactor: 0.67,
    containAlpha: 0.2,
    whiteOverlay: 0.1,
    grainSeed: 2,
    grainStrength: 4.6,
  });
  const gridMap: Record<number, number[]> = {
    [-1]: [3, 4, 9],
    0: [1, 2, 8],
    1: [5, 6, 7],
  };
  for (let row = 1; row >= -1; row -= 1) {
    for (let col = 2; col >= 0; col -= 1) {
      const cx = 456.6 + col * 204 + row * 76 + (col === 2 ? 17 : 0);
      const cy = 253 + row * 267 - (col === 2 ? 70 : 0);
      drawCard(ctx, backdropAt(backdrops, posters, gridMap[row][col]), {
        cx,
        cy,
        w: 182,
        h: 267,
        radius: 14,
        rotation: -15.8,
        shadow: { blur: 18, offsetY: 10, color: "rgba(0, 0, 0, 0.45)" },
      });
    }
  }
  drawTitleText(ctx, input.title, { x: 35, top: 208, maxWidth: 360, align: "left" });
  drawRoundedBar(ctx, 35, 300, 10, 40, "#a767b5");
  drawSubtitleText(ctx, input.subtitle, { x: 58, top: 302, maxWidth: 360, align: "left" });
}

function style3(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawContainBlurBackground(ctx, backdropAt(backdrops, posters, 0), {
    blurWeight: 0.2,
    baseFactor: 0.67,
    containAlpha: 0.2,
    grainSeed: 3,
    grainStrength: 4.5,
  });
  const mainImage = backdropAt(backdrops, posters, 1);
  const rotations = [22.8, 14.6, -4.8, -62.3, 36.6];
  for (const rotation of rotations) {
    drawCard(ctx, mainImage, {
      cx: 623,
      cy: 250,
      w: 364,
      h: 344,
      radius: 49,
      rotation,
      blur: 12,
      alpha: 0.65,
      shadow: false,
    });
  }
  drawCard(ctx, mainImage, {
    cx: 633,
    cy: 263,
    w: 336,
    h: 340,
    radius: 34,
    brightness: 0.95,
    shadow: { blur: 20, offsetY: 12, color: "rgba(0, 0, 0, 0.5)" },
  });
  drawCard(ctx, mainImage, {
    cx: 613,
    cy: 242,
    w: 336,
    h: 340,
    radius: 34,
    shadow: { blur: 20, offsetY: 12, color: "rgba(0, 0, 0, 0.55)" },
  });
  drawTitleText(ctx, input.title, { x: 213, top: 168, maxWidth: 420, align: "center" });
  drawSubtitleText(ctx, input.subtitle, {
    x: 213,
    top: 296,
    maxWidth: 420,
    align: "center",
  });
}

function style4(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawContainBlurBackground(ctx, backdropAt(backdrops, posters, 0), {
    blurWeight: 0.2,
    baseFactor: 0.67,
    containAlpha: 0.2,
    grainSeed: 4,
    grainStrength: 7.3,
  });
  const panelImage = backdropAt(backdrops, posters, 1);
  if (panelImage) {
    ctx.save();
    ctx.beginPath();
    ctx.moveTo(482, 0);
    ctx.lineTo(REF_W, 0);
    ctx.lineTo(REF_W, REF_H);
    ctx.lineTo(350, REF_H);
    ctx.closePath();
    ctx.clip();
    const { width: iw, height: ih } = imageSize(panelImage);
    if (iw && ih) {
      const scale = REF_H / ih;
      const w = iw * scale;
      const x = 630 - w / 2;
      ctx.drawImage(panelImage, x, 0, w, REF_H);
    }
    ctx.restore();
  }
  drawTitleText(ctx, input.title, { x: 213, top: 168, maxWidth: 420, align: "center" });
  drawSubtitleText(ctx, input.subtitle, {
    x: 213,
    top: 296,
    maxWidth: 420,
    align: "center",
  });
}

function style5(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawSoftBackground(ctx, backdropAt(backdrops, posters, 0), {
    weight: 0.5,
    colorFactor: 0.36,
    vignette: 0.7,
    grainSeed: 5,
    grainStrength: 2.4,
  });
  const pivotX = 427;
  const pivotY = 640;
  const radius = 239.5;
  const order = [0, 8, 1, 7, 2, 6, 3, 5, 4];
  for (const i of order) {
    const k = i - 4;
    const positionAngle = (k * 6.8 * Math.PI) / 180;
    const cx = pivotX + radius * Math.sin(positionAngle);
    const cy = pivotY - radius * Math.cos(positionAngle);
    drawCard(ctx, posterAt(posters, i), {
      cx,
      cy,
      w: 134,
      h: 191,
      radius: 8,
      rotation: k * 8,
      shadow: { blur: 16, offsetY: 10, color: "rgba(0, 0, 0, 0.5)" },
    });
  }
  drawStandardText(ctx, input);
}

function style6(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawSoftBackground(ctx, backdropAt(backdrops, posters, 0), {
    weight: 0.4,
    colorFactor: 0.4,
    vignette: 0.7,
    grainSeed: 6,
    grainStrength: 2.4,
  });
  const cell = 133;
  const gap = 13;
  const originX = 231;
  const originY = 27;
  const gridMap = [1, 2, 3, 4, 5, 7, 8, 9, 10];
  let index = 0;
  for (let row = 0; row < 3; row += 1) {
    for (let col = 0; col < 3; col += 1) {
      let width = cell;
      if (row === 1 && col === 1) width = 83;
      if (row === 1 && col === 2) width = 47;
      const cellX = originX + col * (cell + gap);
      const cellY = originY + row * (cell + gap);
      const cx = cellX + cell / 2;
      const cy = cellY + cell / 2;
      drawCard(ctx, posterAt(posters, gridMap[index]), {
        cx,
        cy,
        w: width,
        h: cell,
        radius: 8,
        fit: "square",
        shadow: { blur: 14, offsetY: 8, color: "rgba(0, 0, 0, 0.45)" },
      });
      index += 1;
    }
  }
  drawStandardText(ctx, input);
}

function style7(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawSoftBackground(ctx, backdropAt(backdrops, posters, 0), {
    weight: 0.4,
    colorFactor: 0.26,
    vignette: 0.6,
    grainSeed: 7,
    grainStrength: 2.4,
  });
  for (let i = 4; i >= 0; i -= 1) {
    drawCard(ctx, posterAt(posters, i), {
      cx: 427 - i * 16,
      cy: 249 + i * 16,
      w: 231,
      h: 326,
      radius: 8,
      brightness: i === 0 ? 1 : 0.9,
      shadow: { blur: 16, offsetY: 10, color: "rgba(0, 0, 0, 0.5)" },
    });
  }
  drawStandardText(ctx, input);
}

function style8(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawSoftBackground(ctx, backdropAt(backdrops, posters, 0), {
    weight: 0.35,
    colorFactor: 0.4,
    vignette: 0.7,
    grainSeed: 8,
    grainStrength: 2.4,
  });
  drawCard(ctx, posterAt(posters, 5), {
    cx: 73,
    cy: 245,
    w: 149,
    h: 223,
    radius: 8,
    brightness: 0.7,
    shadow: { blur: 14, offsetY: 8, color: "rgba(0, 0, 0, 0.45)" },
  });
  drawCard(ctx, posterAt(posters, 1), {
    cx: 780,
    cy: 245,
    w: 149,
    h: 223,
    radius: 8,
    brightness: 0.7,
    shadow: { blur: 14, offsetY: 8, color: "rgba(0, 0, 0, 0.45)" },
  });
  drawCard(ctx, posterAt(posters, 0), {
    cx: 434,
    cy: 228,
    w: 178,
    h: 252,
    radius: 8,
    shadow: { blur: 18, offsetY: 10, color: "rgba(0, 0, 0, 0.5)" },
  });
  drawStandardText(ctx, input);
}

function style9(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawSoftBackground(ctx, backdropAt(backdrops, posters, 5), {
    weight: 0.25,
    colorFactor: 0.5,
    vignette: 0.6,
    grainSeed: 9,
    grainStrength: 2.4,
  });
  const lefts = [12, 225, 438, 651];
  const tops = [45, 209];
  let index = 0;
  for (let row = 0; row < 2; row += 1) {
    for (let col = 0; col < 4; col += 1) {
      drawCard(ctx, backdropAt(backdrops, posters, row === 0 ? index : index + 3), {
        cx: lefts[col] + 100,
        cy: tops[row] + 66.5,
        w: 200,
        h: 133,
        radius: 8,
        brightness: row === 0 ? 1 : 0.8,
        shadow: { blur: 12, offsetY: 7, color: "rgba(0, 0, 0, 0.45)" },
      });
      index += 1;
    }
  }
  drawStandardText(ctx, input, "bottom");
}

function style10(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawSoftBackground(ctx, backdropAt(backdrops, posters, 0), {
    weight: 0.35,
    colorFactor: 0.32,
    vignette: 0.6,
    grainSeed: 10,
    grainStrength: 2.4,
  });
  const cards: Array<{
    poster: number;
    cx: number;
    cy: number;
    w: number;
    h: number;
    rotation: number;
    brightness: number;
  }> = [
    { poster: 4, cx: 427, cy: 138.5, w: 114, h: 162, rotation: 0, brightness: 0.5 },
    { poster: 3, cx: 596, cy: 167, w: 121, h: 167, rotation: -8.5, brightness: 0.5 },
    { poster: 5, cx: 258, cy: 167, w: 121, h: 167, rotation: 8.5, brightness: 0.5 },
    { poster: 2, cx: 664, cy: 244, w: 142, h: 206, rotation: -11, brightness: 0.75 },
    { poster: 6, cx: 190, cy: 243, w: 139, h: 203, rotation: 10, brightness: 0.75 },
    { poster: 1, cx: 597, cy: 320, w: 172, h: 246, rotation: -8, brightness: 0.9 },
    { poster: 7, cx: 257, cy: 321, w: 172, h: 246, rotation: 8, brightness: 0.9 },
    { poster: 0, cx: 427, cy: 346.5, w: 172, h: 246, rotation: 0, brightness: 1 },
  ];
  for (const card of cards) {
    drawCard(ctx, posterAt(posters, card.poster), {
      cx: card.cx,
      cy: card.cy,
      w: card.w,
      h: card.h,
      radius: 8,
      rotation: card.rotation,
      brightness: card.brightness,
      shadow: { blur: 14, offsetY: 8, color: "rgba(0, 0, 0, 0.45)" },
    });
  }
  drawStandardText(ctx, input);
}

function style11(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  const background = backdropAt(backdrops, posters, 0);
  if (background) {
    const { width: iw, height: ih } = imageSize(background);
    if (iw && ih) {
      const scale = Math.max(REF_W / iw, REF_H / ih) * 1.013;
      const dw = iw * scale;
      const dh = ih * scale;
      ctx.drawImage(background, REF_W / 2 - dw / 2, REF_H / 2 - 3.5 - dh / 2, dw, dh);
    }
  }
  const color = "#c8c3c3";
  const shadow = { color: "rgba(0, 0, 0, 0.85)", blur: 12, offsetY: 4 };
  drawTitleText(ctx, input.title, {
    x: 48,
    top: 295,
    maxWidth: 760,
    align: "left",
    color,
    shadow,
  });
  drawSubtitleText(ctx, input.subtitle, {
    x: 49,
    top: 400,
    maxWidth: 760,
    align: "left",
    color,
    shadow,
  });
  applyRadialMultiply(ctx, (rell) =>
    Math.max(0.5, 1 - 0.52 * Math.max(rell - 0.16, 0)),
  );
}

function style12(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  const background = backdropAt(backdrops, posters, 0);
  const dominant = background ? sampleDominantColor(ctx, background) : null;
  if (dominant && background) {
    const clamp = (v: number) => Math.max(0, Math.min(255, Math.round(v)));
    ctx.save();
    ctx.fillStyle = `rgb(${clamp(dominant[0] * 0.403 + 3.457 + 1.35)}, ${clamp(dominant[1] * 0.403 + 3.457 - 1.49)}, ${clamp(dominant[2] * 0.403 + 3.457 - 1.76)})`;
    ctx.fillRect(0, 0, REF_W, REF_H);
    ctx.globalCompositeOperation = "lighter";
    ctx.globalAlpha *= 0.313;
    drawCoverLayer(ctx, background, { blur: 30 });
    ctx.restore();
  } else if (background) {
    drawCoverLayer(ctx, background, { blur: 30, brightness: 0.6 });
  }
  applyRadialMultiply(ctx, (rell) =>
    Math.max(0.5, 1 - 0.5 * Math.max(rell - 0.15, 0)),
  );
  drawFilmGrain(ctx, 12, 2.7);
  const quads: Array<[number, number][]> = [
    [
      [112.6, 197.7],
      [283.9, 188.8],
      [269.5, 468.8],
      [126.8, 475.9],
    ],
    [
      [288.9, 187.4],
      [431.5, 195.2],
      [445.8, 474.9],
      [274.6, 467.6],
    ],
    [
      [436.5, 195.1],
      [608.9, 188.7],
      [594.5, 468.5],
      [450.8, 474.7],
    ],
    [
      [612.8, 189.3],
      [811.4, 197.3],
      [797.1, 476.2],
      [598.6, 467.5],
    ],
  ];
  const imageCenters: Array<[number, number]> = [
    [219.8, 331.3],
    [380.9, 332.1],
    [543.3, 331.7],
    [705.0, 332.25],
  ];
  const imageAngles = [-0.0512, 0.0512, -0.0512, 0.0512];
  for (let i = 0; i < 4; i += 1) {
    const image = posterAt(posters, i);
    if (!image) continue;
    ctx.save();
    roundedPolygonPath(ctx, quads[i], 5);
    ctx.shadowColor = "rgba(0, 0, 0, 0.55)";
    ctx.shadowBlur = 14;
    ctx.shadowOffsetY = 6;
    ctx.fillStyle = "#000";
    ctx.fill();
    ctx.restore();
    ctx.save();
    roundedPolygonPath(ctx, quads[i], 5);
    ctx.clip();
    ctx.translate(imageCenters[i][0], imageCenters[i][1]);
    ctx.rotate(imageAngles[i]);
    ctx.drawImage(image, -100, -150, 200, 300);
    ctx.restore();
  }

  // 斜向柔光扫过卡片和背景（顶部 x≈625 → 底部 x≈471）
  ctx.save();
  ctx.translate(548, 240);
  ctx.rotate(Math.atan2(480, -154.57));
  const beam = ctx.createLinearGradient(0, -70, 0, 70);
  for (let i = 0; i <= 20; i += 1) {
    const t = i / 20;
    const d = (t - 0.5) * 140;
    const alpha = 0.357 * Math.exp(-((d / 17) ** 2));
    beam.addColorStop(t, `rgba(255, 255, 255, ${alpha.toFixed(4)})`);
  }
  ctx.fillStyle = beam;
  ctx.fillRect(-420, -70, 840, 140);
  ctx.restore();

  drawStandardText(ctx, input);
}

function style13(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawFlatColorBackground(ctx, backdropAt(backdrops, posters, 0));
  const applyCardVignette = (
    x0: number,
    y0: number,
    w: number,
    h: number,
    isTop: boolean,
  ): void => {
    ctx.save();
    roundedRectPath(ctx, x0, y0, w, h, 6);
    ctx.clip();
    applyRadialMultiplyAt(ctx, 430, 230, 427, 240, (r) => {
      const rp = Math.pow(r, 1.3);
      let k = 1.0224 - 0.501 * rp;
      if (isTop) k += -0.2462 + 0.1157 * rp;
      return k;
    });
    ctx.restore();
  };
  const topLefts = [52, 201, 351, 500, 649];
  for (let i = 0; i < 5; i += 1) {
    const y0 = 40 + (i === 4 ? 4 : 0);
    drawCard(ctx, backdropAt(backdrops, posters, i + 1), {
      cx: topLefts[i] + 75,
      cy: y0 + 104,
      w: 150,
      h: 208,
      radius: 6,
      filter: "blur(1px)",
      shadow: { blur: 12, offsetY: 7, color: "rgba(0, 0, 0, 0.45)" },
    });
    applyCardVignette(topLefts[i], y0, 150, 208, true);
  }
  const bottomLefts = [123, 329, 535];
  for (let i = 0; i < 3; i += 1) {
    drawCard(ctx, backdropAt(backdrops, posters, i + 6), {
      cx: bottomLefts[i] + 100,
      cy: 190 + 136.5,
      w: 200,
      h: 273,
      radius: 6,
      shadow: { blur: 16, offsetY: 9, color: "rgba(0, 0, 0, 0.5)" },
    });
    applyCardVignette(bottomLefts[i], 190, 200, 273, false);
  }
  drawStandardText(ctx, input, "style13");
}

function style14(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawSoftBackground(ctx, backdropAt(backdrops, posters, 0), {
    weight: 0.3,
    colorFactor: 0.36,
    vignette: 0.6,
    grainSeed: 14,
    grainStrength: 2.4,
  });
  const cards: Array<{
    cx: number;
    cy: number;
    w: number;
    h: number;
    rotation: number;
    shadowBlur: number;
  }> = [
    { cx: 188, cy: 145, w: 145, h: 204, rotation: -5, shadowBlur: 18 },
    { cx: 393, cy: 117, w: 157, h: 216, rotation: 5, shadowBlur: 16 },
    { cx: 598, cy: 140, w: 140, h: 197, rotation: 5, shadowBlur: 20 },
    { cx: 256, cy: 292, w: 132, h: 184, rotation: 8, shadowBlur: 14 },
    { cx: 495, cy: 291, w: 150, h: 205, rotation: -7, shadowBlur: 18 },
  ];
  cards.forEach((card, i) => {
    drawCard(ctx, posterAt(posters, i), {
      cx: card.cx,
      cy: card.cy,
      w: card.w,
      h: card.h,
      radius: 8,
      rotation: card.rotation,
      shadow: { blur: card.shadowBlur, offsetY: 10, color: "rgba(0, 0, 0, 0.5)" },
    });
  });
  drawStandardText(ctx, input, "bottom");
}

function style15(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  const background = backdropAt(backdrops, posters, 0);
  if (background) {
    drawCoverLayer(ctx, background, { brightness: 1 });
  }
  const radius = 260;
  const image = backdropAt(backdrops, posters, 1);
  if (image) {
    ctx.save();
    ctx.beginPath();
    ctx.arc(427, 240, radius, 0, Math.PI * 2);
    ctx.closePath();
    ctx.clip();
    drawCoverLayer(ctx, image, { brightness: 1 });
    ctx.restore();
  }
  applyRadialMultiply(ctx, (rell) =>
    Math.max(0.55, 1 - 0.48 * Math.max(rell - 0.18, 0)),
  );
  drawFilmGrain(ctx, 15, 2.4);
  ctx.save();
  ctx.beginPath();
  ctx.arc(427, 240, radius, 0, Math.PI * 2);
  ctx.strokeStyle = "rgba(255, 215, 195, 0.6)";
  ctx.lineWidth = 5;
  ctx.shadowColor = "rgba(255, 150, 205, 0.8)";
  ctx.shadowBlur = 10;
  ctx.stroke();
  ctx.restore();
  drawStandardText(ctx, input, "bottom");
}

function style16(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawSoftBackground(ctx, backdropAt(backdrops, posters, 0), {
    weight: 0.35,
    colorFactor: 0.34,
    vignette: 0.6,
    grainSeed: 16,
    grainStrength: 2.4,
  });
  const centersX = [72, 190, 308, 426, 544, 662, 780];
  const centersY = [241, 235, 229, 223, 231, 241, 252];
  const rotations = [-1, -1.5, -4.5, -4.2, -3.6, -1.6, -1];
  for (let i = 0; i < 7; i += 1) {
    drawCard(ctx, posterAt(posters, i), {
      cx: centersX[i],
      cy: centersY[i],
      w: 150,
      h: 212,
      radius: 8,
      rotation: rotations[i],
      shadow: { blur: 14, offsetY: 8, color: "rgba(0, 0, 0, 0.45)" },
    });
  }
  drawStandardText(ctx, input);
}

function style17(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawBackground(ctx, backdropAt(backdrops, posters, 0), {
    blur: BG_BLUR,
    brightness: 0.78,
  });
  const cards = [
    { cx: 95, cy: 473, w: 86, h: 135, rotation: -45.4 },
    { cx: 155, cy: 419, w: 91, h: 152, rotation: -34 },
    { cx: 227, cy: 377, w: 97, h: 178, rotation: -23 },
    { cx: 309, cy: 346, w: 102, h: 200, rotation: -11.8 },
    { cx: 426.5, cy: 338, w: 160, h: 239, rotation: 0 },
    { cx: 543, cy: 346, w: 102, h: 200, rotation: 11.8 },
    { cx: 626, cy: 377, w: 97, h: 178, rotation: 23 },
    { cx: 700, cy: 419, w: 91, h: 152, rotation: 34 },
    { cx: 759, cy: 473, w: 86, h: 135, rotation: 45.4 },
  ];
  const order = [0, 8, 1, 7, 2, 6, 3, 5, 4];
  for (const i of order) {
    const card = cards[i];
    drawCard(ctx, posterAt(posters, (i + 5) % 9), {
      cx: card.cx,
      cy: card.cy,
      w: card.w,
      h: card.h,
      radius: 8,
      rotation: card.rotation,
      shadow: { blur: 16, offsetY: 10, color: "rgba(0, 0, 0, 0.5)" },
    });
  }
  drawTitleText(ctx, input.title, {
    x: 427,
    top: 80,
    maxWidth: 760,
    align: "center",
    glow: true,
  });
  drawSubtitleText(ctx, input.subtitle, {
    x: 427,
    top: 171,
    maxWidth: 760,
    align: "center",
    glow: true,
  });
}

function style18(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawBackground(ctx, backdropAt(backdrops, posters, 0), {
    blur: BG_BLUR,
    brightness: 0.78,
  });
  drawCard(ctx, posterAt(posters, 1), {
    cx: 585,
    cy: 245,
    w: 320,
    h: 320,
    radius: 26,
    rotation: -15,
    brightness: 0.9,
    shadow: { blur: 18, offsetY: 10, color: "rgba(0, 0, 0, 0.45)" },
  });
  drawCard(ctx, posterAt(posters, 2), {
    cx: 585,
    cy: 245,
    w: 320,
    h: 320,
    radius: 26,
    rotation: 15,
    brightness: 0.9,
    shadow: { blur: 18, offsetY: 10, color: "rgba(0, 0, 0, 0.45)" },
  });
  drawCard(ctx, posterAt(posters, 0), {
    cx: 585,
    cy: 245,
    w: 320,
    h: 320,
    radius: 26,
    shadow: { blur: 22, offsetY: 12, color: "rgba(0, 0, 0, 0.55)" },
  });
  drawTitleText(ctx, input.title, { x: 53, top: 200, maxWidth: 360, align: "left" });
  drawSubtitleText(ctx, input.subtitle, { x: 54, top: 270, maxWidth: 360, align: "left" });
}

function style19(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawBackground(ctx, backdropAt(backdrops, posters, 2), {
    blur: BG_BLUR,
    brightness: 0.78,
  });
  const baseX = 618;
  const baseY = 320;
  const colX = 178;
  const colY = -33;
  const rowX = -88;
  const rowY = 266;
  for (let row = -1; row <= 1; row += 1) {
    for (let col = -1; col <= 1; col += 1) {
      const cx = baseX + row * rowX + col * colX;
      const cy = baseY + row * rowY + col * colY;
      const k = (col + 1) * 3 + (row + 1);
      drawCard(ctx, posterAt(posters, (4 + k) % 9), {
        cx,
        cy,
        w: 162,
        h: 270,
        radius: 8,
        rotation: 15.6,
        shadow: { blur: 16, offsetY: 9, color: "rgba(0, 0, 0, 0.45)" },
      });
    }
  }
  drawTitleText(ctx, input.title, { x: 44, top: 209, maxWidth: 340, align: "left" });
  drawRoundedBar(ctx, 44, 283, 12, 37, "#32d6c6");
  drawSubtitleText(ctx, input.subtitle, { x: 70, top: 284, maxWidth: 300, align: "left" });
}

function style20(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawBackground(ctx, backdropAt(backdrops, posters, 0), {
    blur: BG_BLUR,
    brightness: 0.78,
  });
  for (let i = 5; i >= 0; i -= 1) {
    const scale = 1 - 0.09 * i;
    drawCard(ctx, posterAt(posters, i), {
      cx: 559.5 + i * 48,
      cy: 350,
      w: 147 * scale,
      h: 220 * scale,
      radius: 6,
      shadow: { blur: 14, offsetY: 8, color: "rgba(0, 0, 0, 0.45)" },
    });
  }
  drawTitleText(ctx, input.title, { x: 20, top: 186, maxWidth: 440, align: "left" });
  drawSubtitleText(ctx, input.subtitle, { x: 24, top: 244, maxWidth: 440, align: "left" });
}

function style21(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawBackground(ctx, backdropAt(backdrops, posters, 2), {
    blur: BG_BLUR,
    brightness: 0.78,
  });
  const centersX = [52, 159, 266, 373, 479, 587, 694, 801];
  for (let i = 0; i < 8; i += 1) {
    drawCard(ctx, posterAt(posters, i), {
      cx: centersX[i],
      cy: i === 4 ? 390 : 396,
      w: 75,
      h: 112,
      radius: 5,
      shadow: { blur: 10, offsetY: 6, color: "rgba(0, 0, 0, 0.45)" },
    });
  }
  drawTitleText(ctx, input.title, { x: 45, top: 118, maxWidth: 760, align: "left" });
  drawSubtitleText(ctx, input.subtitle, { x: 45, top: 171, maxWidth: 760, align: "left" });
}

function style22(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  drawBackground(ctx, backdropAt(backdrops, posters, 0), {
    blur: BG_BLUR,
    brightness: 0.78,
  });
  const widths = [65, 72, 80, 87, 161, 87, 80, 72, 65];
  const lefts = [43, 108, 179, 259, 347, 508, 595, 675, 747];
  const tops = [291, 274, 254, 232, 205, 232, 254, 274, 291];
  const heights = [160, 177, 197, 219, 246, 219, 197, 177, 160];
  const brightness = [0.374, 0.528, 0.685, 0.84, 1, 0.84, 0.685, 0.528, 0.374];
  for (let i = 0; i < 9; i += 1) {
    drawCard(ctx, posterAt(posters, (i + 5) % 9), {
      cx: lefts[i] + widths[i] / 2,
      cy: tops[i] + heights[i] / 2,
      w: widths[i],
      h: heights[i],
      radius: 4,
      brightness: brightness[i],
      shadow: { blur: 12, offsetY: 7, color: "rgba(0, 0, 0, 0.45)" },
    });
  }
  drawTitleText(ctx, input.title, {
    x: 427,
    top: 86,
    maxWidth: 760,
    align: "center",
    glow: true,
  });
  drawSubtitleText(ctx, input.subtitle, {
    x: 427,
    top: 148,
    maxWidth: 760,
    align: "center",
    glow: true,
  });
}

/** 把一张封面完整画到 2D context 上；调用方负责按 width/height 设置 canvas 尺寸。 */
export function renderCover(ctx: CanvasRenderingContext2D, input: CoverRenderInput): void {
  const width = Math.max(1, Math.round(input.width));
  const height = Math.max(1, Math.round(input.height));
  const posters = input.posters.filter(Boolean);
  const backdrops = (input.backdrops ?? []).filter(Boolean);

  ctx.save();
  ctx.clearRect(0, 0, width, height);
  ctx.fillStyle = "#0d0d10";
  ctx.fillRect(0, 0, width, height);
  ctx.scale(width / REF_W, height / REF_H);

  switch (input.style) {
    case "static_2":
      style2(ctx, input, posters, backdrops);
      break;
    case "static_3":
      style3(ctx, input, posters, backdrops);
      break;
    case "static_4":
      style4(ctx, input, posters, backdrops);
      break;
    case "static_5":
      style5(ctx, input, posters, backdrops);
      break;
    case "static_6":
      style6(ctx, input, posters, backdrops);
      break;
    case "static_7":
      style7(ctx, input, posters, backdrops);
      break;
    case "static_8":
      style8(ctx, input, posters, backdrops);
      break;
    case "static_9":
      style9(ctx, input, posters, backdrops);
      break;
    case "static_10":
      style10(ctx, input, posters, backdrops);
      break;
    case "static_11":
      style11(ctx, input, posters, backdrops);
      break;
    case "static_12":
      style12(ctx, input, posters, backdrops);
      break;
    case "static_13":
      style13(ctx, input, posters, backdrops);
      break;
    case "static_14":
      style14(ctx, input, posters, backdrops);
      break;
    case "static_15":
      style15(ctx, input, posters, backdrops);
      break;
    case "static_16":
      style16(ctx, input, posters, backdrops);
      break;
    case "static_17":
      style17(ctx, input, posters, backdrops);
      break;
    case "static_18":
      style18(ctx, input, posters, backdrops);
      break;
    case "static_19":
      style19(ctx, input, posters, backdrops);
      break;
    case "static_20":
      style20(ctx, input, posters, backdrops);
      break;
    case "static_21":
      style21(ctx, input, posters, backdrops);
      break;
    case "static_22":
      style22(ctx, input, posters, backdrops);
      break;
    case "static_1":
    default:
      style1(ctx, input, posters);
      break;
  }
  ctx.restore();
}
