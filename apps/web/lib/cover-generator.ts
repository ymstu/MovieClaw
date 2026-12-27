/**
 * 媒体库静态封面生成——纯 Canvas 2D 绘制逻辑。
 *
 * 不依赖 React / 网络 / 图片解码：调用方把已经加载好的海报图（以及可选的横版
 * 剧照）传进来，按选定风格、配色、标题和分辨率画到 canvas 上。这样同一套绘制
 * 既能用于弹窗里的实时预览，也能用于导出 JPEG 上传，还能在 node:test 里用
 * 假 context 验证每种模板都不会抛错。
 *
 * 画布比例固定 21:10，与现有媒体库封面（控制台卡片 / Jellyfin Primary 图）一致。
 */

export type CoverStyleId =
  | "shelf"
  | "grid"
  | "diagonal"
  | "spotlight"
  | "split"
  | "minimal"
  | "mosaic"
  | "cards";

export type CoverToneId =
  | "auto"
  | "midnight"
  | "ember"
  | "ocean"
  | "forest"
  | "rose"
  | "mono";

export type CoverResolutionId = "compact" | "standard" | "large";

export interface CoverResolution {
  id: CoverResolutionId;
  width: number;
  height: number;
}

export interface CoverTone {
  id: CoverToneId;
  /** 主背景色（暗部） */
  base: string;
  /** 渐变另一端 */
  baseAlt: string;
  /** 强调色：细线、光晕、色点 */
  accent: string;
  /** 主标题颜色 */
  ink: string;
  /** 副标题颜色 */
  muted: string;
}

export const COVER_STYLES: readonly CoverStyleId[] = [
  "shelf",
  "grid",
  "diagonal",
  "spotlight",
  "split",
  "minimal",
  "mosaic",
  "cards",
];

export const COVER_RESOLUTIONS: readonly CoverResolution[] = [
  { id: "compact", width: 630, height: 300 },
  { id: "standard", width: 1260, height: 600 },
  { id: "large", width: 1600, height: 762 },
];

export const COVER_TONES: readonly CoverTone[] = [
  { id: "auto", base: "#0b1020", baseAlt: "#1a2440", accent: "#f0c674", ink: "#ffffff", muted: "#cbd4e8" },
  { id: "midnight", base: "#06101f", baseAlt: "#102650", accent: "#6ea8ff", ink: "#ffffff", muted: "#b9c9e6" },
  { id: "ember", base: "#1a0b07", baseAlt: "#3d170c", accent: "#ff8a4c", ink: "#fff7f0", muted: "#e6c6b8" },
  { id: "ocean", base: "#041c20", baseAlt: "#0b3844", accent: "#4fd6c8", ink: "#f2fffd", muted: "#b6dcd7" },
  { id: "forest", base: "#07160d", baseAlt: "#113322", accent: "#8fe3a0", ink: "#f4fff6", muted: "#bfd9c6" },
  { id: "rose", base: "#1d0714", baseAlt: "#3d112c", accent: "#ff7ab6", ink: "#fff5fa", muted: "#e6bfd3" },
  { id: "mono", base: "#09090b", baseAlt: "#202027", accent: "#f4f4f5", ink: "#ffffff", muted: "#c4c4cc" },
];

export interface CoverRenderInput {
  width: number;
  height: number;
  style: CoverStyleId;
  tone: CoverToneId;
  title: string;
  subtitle: string;
  /** 竖版海报（2:3）；不足时循环复用，空数组时只画底色与标题 */
  posters: CanvasImageSource[];
  /** 横版剧照/背景；为空时回落到 posters */
  backdrops?: CanvasImageSource[];
}

const SANS_FONT =
  '"PingFang SC", "Hiragino Sans GB", "Microsoft YaHei", "Noto Sans CJK SC", "Source Han Sans SC", system-ui, -apple-system, "Segoe UI", sans-serif';

function toneOf(id: CoverToneId): CoverTone {
  return COVER_TONES.find((tone) => tone.id === id) ?? COVER_TONES[0];
}

function hexToRgba(hex: string, alpha: number): string {
  const match = /^#([0-9a-f]{6})$/i.exec(hex.trim());
  if (!match) return hex;
  const value = parseInt(match[1], 16);
  const r = (value >> 16) & 255;
  const g = (value >> 8) & 255;
  const b = value & 255;
  return `rgba(${r}, ${g}, ${b}, ${Math.max(0, Math.min(1, alpha))})`;
}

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

function drawImageCover(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource,
  x: number,
  y: number,
  w: number,
  h: number,
  radius = 0,
): void {
  ctx.save();
  if (radius > 0) {
    roundedRectPath(ctx, x, y, w, h, radius);
    ctx.clip();
  } else {
    ctx.beginPath();
    ctx.rect(x, y, w, h);
    ctx.clip();
  }
  drawImageCoverRaw(ctx, image, x, y, w, h);
  ctx.restore();
}

function drawPosterCard(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource,
  x: number,
  y: number,
  w: number,
  h: number,
  radius: number,
  shadow = true,
): void {
  ctx.save();
  if (shadow) {
    ctx.shadowColor = "rgba(0, 0, 0, 0.55)";
    ctx.shadowBlur = h * 0.09;
    ctx.shadowOffsetY = h * 0.035;
  }
  roundedRectPath(ctx, x, y, w, h, radius);
  ctx.fillStyle = "#0a0c12";
  ctx.fill();
  ctx.restore();

  drawImageCover(ctx, image, x, y, w, h, radius);

  ctx.save();
  roundedRectPath(ctx, x, y, w, h, radius);
  ctx.strokeStyle = "rgba(255, 255, 255, 0.2)";
  ctx.lineWidth = Math.max(1, Math.min(w, h) * 0.012);
  ctx.stroke();
  ctx.restore();
}

function fillToneBackground(
  ctx: CanvasRenderingContext2D,
  width: number,
  height: number,
  tone: CoverTone,
): void {
  const gradient = ctx.createLinearGradient(0, 0, width, height);
  gradient.addColorStop(0, tone.base);
  gradient.addColorStop(1, tone.baseAlt);
  ctx.fillStyle = gradient;
  ctx.fillRect(0, 0, width, height);

  const glow = ctx.createRadialGradient(
    width * 0.78,
    height * 0.16,
    0,
    width * 0.78,
    height * 0.16,
    Math.max(width, height) * 0.72,
  );
  glow.addColorStop(0, hexToRgba(tone.accent, 0.2));
  glow.addColorStop(1, hexToRgba(tone.accent, 0));
  ctx.fillStyle = glow;
  ctx.fillRect(0, 0, width, height);
}

function drawBlurredBackdrop(
  ctx: CanvasRenderingContext2D,
  image: CanvasImageSource | null,
  width: number,
  height: number,
  tone: CoverTone,
): void {
  fillToneBackground(ctx, width, height, tone);
  if (image) {
    ctx.save();
    ctx.filter = `blur(${Math.round(height * 0.06)}px) brightness(0.62) saturate(1.25)`;
    drawImageCoverRaw(ctx, image, -width * 0.05, -height * 0.05, width * 1.1, height * 1.1);
    ctx.restore();
    // 滤镜不支持的浏览器也要压暗，保证前景文字对比度
    ctx.fillStyle = hexToRgba(tone.base, 0.42);
    ctx.fillRect(0, 0, width, height);
  }
  const shade = ctx.createLinearGradient(0, 0, 0, height);
  shade.addColorStop(0, hexToRgba(tone.base, 0.18));
  shade.addColorStop(0.55, hexToRgba(tone.base, 0.32));
  shade.addColorStop(1, hexToRgba(tone.base, 0.9));
  ctx.fillStyle = shade;
  ctx.fillRect(0, 0, width, height);
}

function drawVignette(
  ctx: CanvasRenderingContext2D,
  width: number,
  height: number,
  tone: CoverTone,
  strength = 0.55,
): void {
  const vignette = ctx.createRadialGradient(
    width / 2,
    height / 2,
    Math.min(width, height) * 0.2,
    width / 2,
    height / 2,
    Math.max(width, height) * 0.68,
  );
  vignette.addColorStop(0, hexToRgba(tone.base, 0));
  vignette.addColorStop(1, hexToRgba(tone.base, strength));
  ctx.fillStyle = vignette;
  ctx.fillRect(0, 0, width, height);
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

function fitSpacedText(
  ctx: CanvasRenderingContext2D,
  text: string,
  maxWidth: number,
  maxSize: number,
  minSize: number,
  spacingRatio: number,
  weight: number,
): { text: string; size: number; width: number } {
  const cleaned = text.replace(/\s+/g, " ").trim();
  if (!cleaned) return { text: "", size: maxSize, width: 0 };
  const measureLine = (value: string, size: number) => {
    ctx.font = `${weight} ${Math.round(size)}px ${SANS_FONT}`;
    const chars = Array.from(value);
    let width = 0;
    for (const char of chars) width += ctx.measureText(char).width + size * spacingRatio;
    return Math.max(0, width - size * spacingRatio);
  };
  const high = Math.max(8, Math.round(maxSize));
  const low = Math.max(8, Math.min(high, Math.round(minSize)));
  const step = Math.max(1, Math.ceil((high - low) / 20));
  let size = low;
  for (let candidate = high; candidate >= low; candidate -= step) {
    size = candidate;
    if (measureLine(cleaned, candidate) <= maxWidth) break;
  }
  let output = cleaned;
  if (measureLine(output, size) > maxWidth) {
    while (Array.from(output).length > 1 && measureLine(output + "…", size) > maxWidth) {
      output = Array.from(output).slice(0, -1).join("");
    }
    output += "…";
  }
  return { text: output, size, width: measureLine(output, size) };
}

function drawSpacedLine(
  ctx: CanvasRenderingContext2D,
  text: string,
  x: number,
  y: number,
  size: number,
  spacingRatio: number,
  align: CanvasTextAlign,
  width: number,
): void {
  const chars = Array.from(text);
  const spacing = size * spacingRatio;
  let cursor = align === "center" ? x - width / 2 : align === "right" ? x - width : x;
  for (const char of chars) {
    ctx.fillText(char, cursor, y);
    cursor += ctx.measureText(char).width + spacing;
  }
}

interface TitleStackOptions {
  x: number;
  y: number;
  maxWidth: number;
  align?: CanvasTextAlign;
  anchor?: "top" | "middle" | "bottom";
  titleSize: number;
  titleMinSize?: number;
  titleMaxLines?: number;
  subtitleSize?: number;
  titleColor?: string;
  subtitleColor?: string;
  accent?: string;
  shadow?: boolean;
}

function drawTitleStack(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  tone: CoverTone,
  options: TitleStackOptions,
): number {
  const align = options.align ?? "left";
  const titleMaxSize = options.titleSize;
  const titleMinSize = options.titleMinSize ?? Math.max(10, titleMaxSize * 0.5);
  const maxLines = options.titleMaxLines ?? 2;
  const titleFit = fitCoverLines(
    input.title,
    options.maxWidth,
    maxLines,
    titleMaxSize,
    titleMinSize,
    (size) => {
      ctx.font = `700 ${Math.round(size)}px ${SANS_FONT}`;
    },
    (text) => ctx.measureText(text).width,
  );
  const titleLineHeight = titleFit.size * 1.14;
  const titleHeight = titleFit.lines.length * titleLineHeight;

  const subtitleText = input.subtitle.trim();
  const subtitleMaxSize = options.subtitleSize ?? titleFit.size * 0.36;
  const subtitleMinSize = Math.max(9, subtitleMaxSize * 0.55);
  const subtitleFit = subtitleText
    ? fitSpacedText(ctx, subtitleText, options.maxWidth, subtitleMaxSize, subtitleMinSize, 0.14, 500)
    : null;
  const subtitleHeight = subtitleFit ? subtitleFit.size * 1.3 : 0;
  const gap = titleHeight && subtitleFit ? subtitleFit.size * 0.65 : 0;

  const hasText = titleFit.lines.length > 0 || subtitleFit !== null;
  const accentHeight = options.accent && hasText ? Math.max(2, Math.round(input.height * 0.006)) : 0;
  const accentGap = accentHeight ? Math.max(6, input.height * 0.024) : 0;
  const total = accentHeight + accentGap + titleHeight + gap + subtitleHeight;
  if (total <= 0) return 0;

  const anchor = options.anchor ?? "top";
  let top =
    anchor === "bottom" ? options.y - total : anchor === "middle" ? options.y - total / 2 : options.y;

  ctx.save();
  if (accentHeight) {
    const accentWidth = Math.max(input.height * 0.1, 28);
    const accentX =
      align === "center"
        ? options.x - accentWidth / 2
        : align === "right"
          ? options.x - accentWidth
          : options.x;
    ctx.fillStyle = options.accent ?? tone.accent;
    roundedRectPath(ctx, accentX, top, accentWidth, accentHeight, accentHeight / 2);
    ctx.fill();
    top += accentHeight + accentGap;
  }

  if (titleFit.lines.length) {
    ctx.font = `700 ${Math.round(titleFit.size)}px ${SANS_FONT}`;
    ctx.textAlign = align;
    ctx.textBaseline = "top";
    ctx.fillStyle = options.titleColor ?? tone.ink;
    if (options.shadow) {
      ctx.shadowColor = "rgba(0, 0, 0, 0.6)";
      ctx.shadowBlur = titleFit.size * 0.35;
      ctx.shadowOffsetY = titleFit.size * 0.08;
    }
    let cursorY = top;
    for (const line of titleFit.lines) {
      ctx.fillText(line, options.x, cursorY);
      cursorY += titleLineHeight;
    }
    ctx.shadowColor = "transparent";
    ctx.shadowBlur = 0;
    ctx.shadowOffsetY = 0;
    top += titleHeight + gap;
  }

  if (subtitleFit) {
    ctx.font = `500 ${Math.round(subtitleFit.size)}px ${SANS_FONT}`;
    ctx.textAlign = "left";
    ctx.textBaseline = "top";
    ctx.fillStyle = options.subtitleColor ?? tone.muted;
    if (options.shadow) {
      ctx.shadowColor = "rgba(0, 0, 0, 0.55)";
      ctx.shadowBlur = subtitleFit.size * 0.4;
      ctx.shadowOffsetY = subtitleFit.size * 0.1;
    }
    drawSpacedLine(
      ctx,
      subtitleFit.text,
      options.x,
      top,
      subtitleFit.size,
      0.14,
      align,
      subtitleFit.width,
    );
    ctx.shadowColor = "transparent";
    ctx.shadowBlur = 0;
    ctx.shadowOffsetY = 0;
  }
  ctx.restore();
  return total;
}

function drawShelfStyle(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  tone: CoverTone,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  const W = input.width;
  const H = input.height;
  const M = H * 0.075;
  drawBlurredBackdrop(ctx, backdrops[0] ?? posters[0] ?? null, W, H, tone);

  if (posters.length) {
    const count = Math.min(5, Math.max(1, posters.length));
    let cardHeight = (count >= 3 ? 0.62 : 0.68) * H;
    const radius = H * 0.018;
    const gapRatio = 0.16;
    const fitWidth = () => {
      const cardWidth = cardHeight * (2 / 3);
      const gap = cardWidth * gapRatio;
      return count * cardWidth + (count - 1) * gap;
    };
    const available = W * 0.88;
    if (fitWidth() > available) {
      cardHeight *= available / fitWidth();
    }
    const cardWidth = cardHeight * (2 / 3);
    const gap = cardWidth * gapRatio;
    const totalWidth = count * cardWidth + (count - 1) * gap;
    const startX = (W - totalWidth) / 2;
    const top = H * 0.08 + (H * 0.66 - cardHeight) / 2;
    for (let i = 0; i < count; i += 1) {
      const image = posters[i % posters.length];
      drawPosterCard(ctx, image, startX + i * (cardWidth + gap), top, cardWidth, cardHeight, radius);
    }
  }

  const shade = ctx.createLinearGradient(0, H * 0.42, 0, H);
  shade.addColorStop(0, "rgba(0, 0, 0, 0)");
  shade.addColorStop(1, "rgba(0, 0, 0, 0.86)");
  ctx.fillStyle = shade;
  ctx.fillRect(0, H * 0.42, W, H * 0.58);

  drawTitleStack(ctx, input, tone, {
    x: M,
    y: H - M * 0.85,
    maxWidth: W * 0.62,
    align: "left",
    anchor: "bottom",
    titleSize: H * 0.125,
    titleMinSize: H * 0.06,
    titleMaxLines: 2,
    subtitleSize: H * 0.034,
    accent: tone.accent,
    shadow: true,
  });
}

function drawGridStyle(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  tone: CoverTone,
  posters: CanvasImageSource[],
): void {
  const W = input.width;
  const H = input.height;
  fillToneBackground(ctx, W, H, tone);

  if (posters.length) {
    const rows = 3;
    const tileHeight = H / rows;
    const tileWidth = tileHeight * (2 / 3);
    const cols = Math.ceil(W / tileWidth) + 1;
    const offsetX = -(tileWidth * 0.4);
    const gap = H * 0.008;
    let index = 0;
    for (let row = 0; row < rows; row += 1) {
      for (let col = 0; col < cols; col += 1) {
        const x = offsetX + col * tileWidth;
        const y = row * tileHeight;
        const image = posters[index % posters.length];
        index += 1;
        drawImageCover(ctx, image, x + gap / 2, y + gap / 2, tileWidth - gap, tileHeight - gap);
      }
    }
  }

  const overlay = ctx.createLinearGradient(0, 0, 0, H);
  overlay.addColorStop(0, hexToRgba(tone.base, 0.5));
  overlay.addColorStop(0.5, hexToRgba(tone.base, 0.62));
  overlay.addColorStop(1, hexToRgba(tone.base, 0.86));
  ctx.fillStyle = overlay;
  ctx.fillRect(0, 0, W, H);
  drawVignette(ctx, W, H, tone, 0.45);

  drawTitleStack(ctx, input, tone, {
    x: W / 2,
    y: H / 2,
    maxWidth: W * 0.72,
    align: "center",
    anchor: "middle",
    titleSize: H * 0.145,
    titleMinSize: H * 0.065,
    titleMaxLines: 2,
    subtitleSize: H * 0.036,
    accent: tone.accent,
    shadow: true,
  });
}

function drawDiagonalStyle(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  tone: CoverTone,
  posters: CanvasImageSource[],
): void {
  const W = input.width;
  const H = input.height;
  fillToneBackground(ctx, W, H, tone);

  if (posters.length) {
    ctx.save();
    ctx.translate(W / 2, H / 2);
    ctx.rotate((-10 * Math.PI) / 180);
    ctx.scale(1.28, 1.28);
    const localW = W * 1.22;
    const localH = H * 1.22;
    const rows = 3;
    const tileHeight = localH / rows;
    const tileWidth = tileHeight * (2 / 3);
    const cols = Math.ceil(localW / tileWidth) + 1;
    const gap = H * 0.007;
    const startX = -localW / 2 - tileWidth * 0.35;
    const startY = -localH / 2;
    let index = 0;
    for (let row = 0; row < rows; row += 1) {
      for (let col = 0; col < cols; col += 1) {
        const x = startX + col * tileWidth;
        const y = startY + row * tileHeight;
        const image = posters[index % posters.length];
        index += 1;
        drawImageCover(ctx, image, x + gap / 2, y + gap / 2, tileWidth - gap, tileHeight - gap);
      }
    }
    ctx.restore();
  }

  const shade = ctx.createLinearGradient(0, 0, W, H);
  shade.addColorStop(0, hexToRgba(tone.base, 0.86));
  shade.addColorStop(0.55, hexToRgba(tone.base, 0.42));
  shade.addColorStop(1, hexToRgba(tone.base, 0.78));
  ctx.fillStyle = shade;
  ctx.fillRect(0, 0, W, H);

  drawTitleStack(ctx, input, tone, {
    x: H * 0.075,
    y: H - H * 0.064,
    maxWidth: W * 0.6,
    align: "left",
    anchor: "bottom",
    titleSize: H * 0.13,
    titleMinSize: H * 0.06,
    titleMaxLines: 2,
    subtitleSize: H * 0.034,
    accent: tone.accent,
    shadow: true,
  });
}

function drawSpotlightStyle(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  tone: CoverTone,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  const W = input.width;
  const H = input.height;
  const M = H * 0.075;
  drawBlurredBackdrop(ctx, backdrops[0] ?? posters[0] ?? null, W, H, tone);

  const cardHeight = H * 0.76;
  const cardWidth = cardHeight * (2 / 3);
  const cardX = W * 0.075;
  const cardY = (H - cardHeight) / 2;

  if (posters.length) {
    ctx.save();
    roundedRectPath(ctx, cardX - H * 0.014, cardY - H * 0.014, cardWidth + H * 0.028, cardHeight + H * 0.028, H * 0.032);
    ctx.fillStyle = hexToRgba(tone.accent, 0.22);
    ctx.fill();
    ctx.restore();
    drawPosterCard(ctx, posters[0], cardX, cardY, cardWidth, cardHeight, H * 0.022);
  }

  const textX = cardX + cardWidth + W * 0.06;
  drawTitleStack(ctx, input, tone, {
    x: textX,
    y: H / 2,
    maxWidth: W - textX - M,
    align: "left",
    anchor: "middle",
    titleSize: H * 0.115,
    titleMinSize: H * 0.055,
    titleMaxLines: 3,
    subtitleSize: H * 0.032,
    accent: tone.accent,
    shadow: true,
  });
}

function drawSplitStyle(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  tone: CoverTone,
  posters: CanvasImageSource[],
): void {
  const W = input.width;
  const H = input.height;
  const M = H * 0.075;
  fillToneBackground(ctx, W, H, tone);
  const splitX = W * 0.44;

  if (posters.length) {
    const gap = H * 0.02;
    const margin = H * 0.045;
    const areaX = splitX + margin;
    const areaWidth = W - areaX - margin;
    const cellWidth = (areaWidth - gap) / 2;
    const cellHeight = (H - margin * 2 - gap) / 2;
    const radius = H * 0.016;
    for (let row = 0; row < 2; row += 1) {
      for (let col = 0; col < 2; col += 1) {
        const index = row * 2 + col;
        const x = areaX + col * (cellWidth + gap);
        const y = margin + row * (cellHeight + gap);
        drawPosterCard(
          ctx,
          posters[index % posters.length],
          x,
          y,
          cellWidth,
          cellHeight,
          radius,
          false,
        );
      }
    }
    const blend = ctx.createLinearGradient(splitX - H * 0.04, 0, splitX + H * 0.18, 0);
    blend.addColorStop(0, hexToRgba(tone.base, 1));
    blend.addColorStop(1, hexToRgba(tone.base, 0));
    ctx.fillStyle = blend;
    ctx.fillRect(splitX - H * 0.04, 0, H * 0.22, H);
  }

  ctx.fillStyle = tone.accent;
  ctx.fillRect(splitX - Math.max(1, H * 0.002), 0, Math.max(1, H * 0.004), H);

  drawTitleStack(ctx, input, tone, {
    x: M,
    y: H / 2,
    maxWidth: splitX - M * 1.7,
    align: "left",
    anchor: "middle",
    titleSize: H * 0.105,
    titleMinSize: H * 0.05,
    titleMaxLines: 3,
    subtitleSize: H * 0.03,
    accent: tone.accent,
    shadow: false,
  });
}

function drawMinimalStyle(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  tone: CoverTone,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  const W = input.width;
  const H = input.height;
  fillToneBackground(ctx, W, H, tone);
  const image = backdrops[0] ?? posters[0] ?? null;
  if (image) {
    ctx.save();
    drawImageCoverRaw(ctx, image, 0, 0, W, H);
    ctx.restore();
  }
  const shade = ctx.createLinearGradient(0, 0, 0, H);
  shade.addColorStop(0, hexToRgba(tone.base, 0.45));
  shade.addColorStop(0.5, hexToRgba(tone.base, 0.6));
  shade.addColorStop(1, hexToRgba(tone.base, 0.88));
  ctx.fillStyle = shade;
  ctx.fillRect(0, 0, W, H);
  drawVignette(ctx, W, H, tone, 0.6);

  drawTitleStack(ctx, input, tone, {
    x: W / 2,
    y: H / 2,
    maxWidth: W * 0.7,
    align: "center",
    anchor: "middle",
    titleSize: H * 0.16,
    titleMinSize: H * 0.07,
    titleMaxLines: 2,
    subtitleSize: H * 0.038,
    accent: tone.accent,
    shadow: true,
  });
}

function drawMosaicStyle(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  tone: CoverTone,
  posters: CanvasImageSource[],
): void {
  const W = input.width;
  const H = input.height;
  fillToneBackground(ctx, W, H, tone);

  if (posters.length) {
    const m = H * 0.055;
    const gap = H * 0.03;
    const radius = H * 0.02;
    const contentWidth = W - m * 2 - gap * 2;
    const leftWidth = contentWidth * 0.4;
    const middleWidth = contentWidth * 0.24;
    const rightWidth = contentWidth - leftWidth - middleWidth;
    const leftX = m;
    const middleX = leftX + leftWidth + gap;
    const rightX = middleX + middleWidth + gap;
    const middleHeight = (H - m * 2 - gap) / 2;

    drawPosterCard(ctx, posters[0], leftX, m, leftWidth, H - m * 2, radius);
    drawPosterCard(
      ctx,
      posters[1 % posters.length],
      middleX,
      m,
      middleWidth,
      middleHeight,
      radius,
    );
    drawPosterCard(
      ctx,
      posters[2 % posters.length],
      middleX,
      m + middleHeight + gap,
      middleWidth,
      middleHeight,
      radius,
    );
    drawPosterCard(
      ctx,
      posters[3 % posters.length],
      rightX,
      m,
      rightWidth,
      H - m * 2,
      radius,
    );
  }

  const shade = ctx.createLinearGradient(0, H * 0.5, 0, H);
  shade.addColorStop(0, hexToRgba(tone.base, 0));
  shade.addColorStop(1, hexToRgba(tone.base, 0.88));
  ctx.fillStyle = shade;
  ctx.fillRect(0, H * 0.5, W, H * 0.5);

  drawTitleStack(ctx, input, tone, {
    x: H * 0.085,
    y: H - H * 0.075,
    maxWidth: W * 0.6,
    align: "left",
    anchor: "bottom",
    titleSize: H * 0.11,
    titleMinSize: H * 0.055,
    titleMaxLines: 2,
    subtitleSize: H * 0.032,
    accent: tone.accent,
    shadow: true,
  });
}

function drawCardsStyle(
  ctx: CanvasRenderingContext2D,
  input: CoverRenderInput,
  tone: CoverTone,
  posters: CanvasImageSource[],
  backdrops: CanvasImageSource[],
): void {
  const W = input.width;
  const H = input.height;
  const M = H * 0.075;
  drawBlurredBackdrop(ctx, backdrops[0] ?? posters[0] ?? null, W, H, tone);

  if (posters.length) {
    const count = Math.min(5, Math.max(1, posters.length));
    const cardHeight = H * 0.58;
    const cardWidth = cardHeight * (2 / 3);
    const radius = H * 0.02;
    const centerX = W / 2;
    const centerY = H * 0.4;
    const middle = (count - 1) / 2;
    const order = Array.from({ length: count }, (_, i) => i).sort(
      (a, b) => Math.abs(b - middle) - Math.abs(a - middle),
    );
    for (const i of order) {
      const offset = i - middle;
      const angle = offset * 0.1;
      const x = centerX + offset * cardWidth * 0.78;
      const y = centerY + Math.abs(offset) * H * 0.035;
      ctx.save();
      ctx.translate(x, y);
      ctx.rotate(angle);
      drawPosterCard(
        ctx,
        posters[i % posters.length],
        -cardWidth / 2,
        -cardHeight / 2,
        cardWidth,
        cardHeight,
        radius,
      );
      ctx.restore();
    }
  }

  const shade = ctx.createLinearGradient(0, H * 0.45, 0, H);
  shade.addColorStop(0, "rgba(0, 0, 0, 0)");
  shade.addColorStop(1, "rgba(0, 0, 0, 0.86)");
  ctx.fillStyle = shade;
  ctx.fillRect(0, H * 0.45, W, H * 0.55);

  drawTitleStack(ctx, input, tone, {
    x: M,
    y: H - M * 0.85,
    maxWidth: W * 0.65,
    align: "left",
    anchor: "bottom",
    titleSize: H * 0.12,
    titleMinSize: H * 0.06,
    titleMaxLines: 2,
    subtitleSize: H * 0.034,
    accent: tone.accent,
    shadow: true,
  });
}

/** 把一张封面完整画到 2D context 上；调用方负责按 width/height 设置 canvas 尺寸。 */
export function renderCover(ctx: CanvasRenderingContext2D, input: CoverRenderInput): void {
  const width = Math.max(1, Math.round(input.width));
  const height = Math.max(1, Math.round(input.height));
  const normalized: CoverRenderInput = { ...input, width, height };
  const tone = toneOf(input.tone);
  const posters = input.posters.filter(Boolean);
  const backdrops = (input.backdrops ?? []).filter(Boolean);

  ctx.save();
  ctx.clearRect(0, 0, width, height);
  ctx.fillStyle = tone.base;
  ctx.fillRect(0, 0, width, height);

  switch (input.style) {
    case "grid":
      drawGridStyle(ctx, normalized, tone, posters);
      break;
    case "diagonal":
      drawDiagonalStyle(ctx, normalized, tone, posters);
      break;
    case "spotlight":
      drawSpotlightStyle(ctx, normalized, tone, posters, backdrops);
      break;
    case "split":
      drawSplitStyle(ctx, normalized, tone, posters);
      break;
    case "minimal":
      drawMinimalStyle(ctx, normalized, tone, posters, backdrops);
      break;
    case "mosaic":
      drawMosaicStyle(ctx, normalized, tone, posters);
      break;
    case "cards":
      drawCardsStyle(ctx, normalized, tone, posters, backdrops);
      break;
    case "shelf":
    default:
      drawShelfStyle(ctx, normalized, tone, posters, backdrops);
      break;
  }
  ctx.restore();
}
