"use client";

/**
 * 媒体库静态封面生成弹窗（编辑库 → 封面 → 生成封面）。
 *
 * 参考 NanShare 的静态封面生成页：从当前库取作品海报，选择模板风格、配色、
 * 标题与分辨率，实时预览后直接应用为自定义封面。生成完全在浏览器 Canvas
 * 完成，应用时复用现有的 `POST /api/v1/libraries/{id}/cover` 上传接口，服务端
 * 不需要新增图片/字体依赖，也能直接使用系统里的中英文字体。
 *
 * 与上传封面保持同一交互语义：应用即生效，不等编辑库弹窗的「保存」。
 */

import { useTranslations } from "next-intl";
import { useCallback, useEffect, useRef, useState } from "react";

import { BrandLoader } from "@/components/brand-loader";
import { RefreshIcon, XIcon } from "@/components/icons";
import { Modal } from "@/components/modal";
import {
  listLibraryItems,
  uploadLibraryCover,
  type LibraryItem,
} from "@/lib/api/libraries";
import {
  COVER_RESOLUTIONS,
  COVER_STYLES,
  COVER_TONES,
  renderCover,
  type CoverResolutionId,
  type CoverStyleId,
  type CoverToneId,
} from "@/lib/cover-generator";
import { imageUrl } from "@/lib/image-proxy";

const INPUT_CLASS =
  "w-full rounded-xl border border-white/[0.08] bg-white/[0.04] px-3 py-2 text-ui " +
  "text-[var(--text)] outline-none focus:border-[var(--accent)]/60";
const LABEL_CLASS = "mb-1.5 block text-sub font-medium text-[var(--text-muted)]";

const MAX_POSTERS = 16;
const MAX_BACKDROPS = 4;
const ITEM_POOL_LIMIT = 200;

type SourceMode = "latest" | "random";

const STYLE_LABEL_KEYS = {
  shelf: "library.form.coverGenStyleShelf",
  grid: "library.form.coverGenStyleGrid",
  diagonal: "library.form.coverGenStyleDiagonal",
  spotlight: "library.form.coverGenStyleSpotlight",
  split: "library.form.coverGenStyleSplit",
  minimal: "library.form.coverGenStyleMinimal",
  mosaic: "library.form.coverGenStyleMosaic",
  cards: "library.form.coverGenStyleCards",
} as const satisfies Record<CoverStyleId, string>;

const TONE_LABEL_KEYS = {
  auto: "library.form.coverGenToneAuto",
  midnight: "library.form.coverGenToneMidnight",
  ember: "library.form.coverGenToneEmber",
  ocean: "library.form.coverGenToneOcean",
  forest: "library.form.coverGenToneForest",
  rose: "library.form.coverGenToneRose",
  mono: "library.form.coverGenToneMono",
} as const satisfies Record<CoverToneId, string>;

const RESOLUTION_LABEL_KEYS = {
  compact: "library.form.coverGenResolutionCompact",
  standard: "library.form.coverGenResolutionStandard",
  large: "library.form.coverGenResolutionLarge",
} as const satisfies Record<CoverResolutionId, string>;

function posterUrlOf(item: LibraryItem): string | null {
  return item.poster_url || item.thumb_url || item.backdrop_url || null;
}

function backdropUrlOf(item: LibraryItem): string | null {
  return item.backdrop_url || item.poster_url || null;
}

function loadImage(url: string): Promise<HTMLImageElement> {
  return new Promise((resolve, reject) => {
    const image = new Image();
    image.decoding = "async";
    try {
      const absolute = new URL(url, window.location.href);
      if (absolute.origin !== window.location.origin) {
        image.crossOrigin = "anonymous";
      }
    } catch {
      // 非法 URL 交给 onerror 统一处理
    }
    image.onload = () => resolve(image);
    image.onerror = () => reject(new Error("image load failed"));
    image.src = url;
  });
}

/** 固定种子的洗牌：同一个「换一批」序号结果稳定，也方便行为可复现。 */
function seededShuffle<T>(items: readonly T[], seed: number): T[] {
  const result = items.slice();
  let state = ((seed + 1) * 0x9e3779b1) >>> 0;
  const next = () => {
    state ^= state << 13;
    state >>>= 0;
    state ^= state >>> 17;
    state ^= state << 5;
    state >>>= 0;
    return state / 0x100000000;
  };
  for (let i = result.length - 1; i > 0; i -= 1) {
    const j = Math.floor(next() * (i + 1));
    [result[i], result[j]] = [result[j], result[i]];
  }
  return result;
}

export function LibraryCoverGeneratorDialog({
  open,
  libraryId,
  libraryName,
  onClose,
  onApplied,
}: {
  open: boolean;
  libraryId: number;
  /** 打开时作为默认标题 */
  libraryName: string;
  onClose: () => void;
  /** 封面已上传生效，父组件据此刷新预览与「自定义封面」状态 */
  onApplied: () => void;
}) {
  const t = useTranslations();
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const poolSeq = useRef(0);
  const imageSeq = useRef(0);

  const [source, setSource] = useState<SourceMode>("latest");
  const [style, setStyle] = useState<CoverStyleId>("shelf");
  const [tone, setTone] = useState<CoverToneId>("auto");
  const [resolutionId, setResolutionId] = useState<CoverResolutionId>("standard");
  const [title, setTitle] = useState(libraryName);
  const [subtitle, setSubtitle] = useState("");
  const [pool, setPool] = useState<LibraryItem[] | null>(null);
  const [posters, setPosters] = useState<HTMLImageElement[]>([]);
  const [backdrops, setBackdrops] = useState<HTMLImageElement[]>([]);
  const [shuffleNonce, setShuffleNonce] = useState(0);
  const [loadingPool, setLoadingPool] = useState(false);
  const [loadingImages, setLoadingImages] = useState(false);
  const [loadError, setLoadError] = useState(false);
  const [applying, setApplying] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const resolution =
    COVER_RESOLUTIONS.find((item) => item.id === resolutionId) ?? COVER_RESOLUTIONS[1];
  const busy = loadingPool || loadingImages;
  const hasPosters = posters.length > 0;
  const isEmpty = !busy && !loadError && pool !== null && pool.length === 0;
  const failedToLoad = loadError || (!busy && pool !== null && pool.length > 0 && !hasPosters);

  const reloadPool = useCallback(() => {
    const seq = ++poolSeq.current;
    setLoadingPool(true);
    setLoadError(false);
    listLibraryItems(libraryId, {
      sort: "added_at",
      order: "desc",
      limit: ITEM_POOL_LIMIT,
    })
      .then((list) => {
        if (seq !== poolSeq.current) return;
        const filtered = list.filter((item) => Boolean(posterUrlOf(item)));
        setPool(filtered);
        setLoadingImages(filtered.length > 0);
      })
      .catch(() => {
        if (seq !== poolSeq.current) return;
        setPool([]);
        setLoadingImages(false);
        setLoadError(true);
      })
      .finally(() => {
        if (seq === poolSeq.current) setLoadingPool(false);
      });
  }, [libraryId]);

  // 打开时重置为默认配置并拉取库内作品池
  useEffect(() => {
    if (!open) return;
    setSource("latest");
    setStyle("shelf");
    setTone("auto");
    setResolutionId("standard");
    setTitle(libraryName);
    setSubtitle("");
    setShuffleNonce(0);
    setPool(null);
    setPosters([]);
    setBackdrops([]);
    setLoadingImages(false);
    setLoadError(false);
    setApplying(false);
    setError(null);
    reloadPool();
    return () => {
      poolSeq.current += 1;
      imageSeq.current += 1;
    };
  }, [open, libraryId, libraryName, reloadPool]);

  // 按来源从作品池里选图，并解码成可画到 canvas 的 Image
  useEffect(() => {
    if (!open || !pool) return;
    const seq = ++imageSeq.current;
    if (pool.length === 0) {
      setPosters([]);
      setBackdrops([]);
      setLoadingImages(false);
      return;
    }
    const chosen =
      source === "random"
        ? seededShuffle(pool, shuffleNonce).slice(0, MAX_POSTERS)
        : pool.slice(0, MAX_POSTERS);
    const posterUrls = chosen.map((item) => imageUrl(posterUrlOf(item), { width: 600 }));
    const backdropUrls = chosen
      .slice(0, MAX_BACKDROPS)
      .map((item) => imageUrl(backdropUrlOf(item), { width: 1280 }));
    void Promise.all([
      Promise.allSettled(posterUrls.map(loadImage)),
      Promise.allSettled(backdropUrls.map(loadImage)),
    ]).then(([posterResults, backdropResults]) => {
      if (seq !== imageSeq.current) return;
      setPosters(
        posterResults.flatMap((result) => (result.status === "fulfilled" ? [result.value] : [])),
      );
      setBackdrops(
        backdropResults.flatMap((result) => (result.status === "fulfilled" ? [result.value] : [])),
      );
      setLoadingImages(false);
    });
    return () => {
      imageSeq.current += 1;
    };
  }, [open, pool, source, shuffleNonce]);

  // 任何参数变化都重画预览；用 rAF 合并连续输入
  useEffect(() => {
    if (!open) return;
    const canvas = canvasRef.current;
    if (!canvas) return;
    let frame = 0;
    frame = requestAnimationFrame(() => {
      const ctx = canvas.getContext("2d");
      if (!ctx) return;
      if (canvas.width !== resolution.width) canvas.width = resolution.width;
      if (canvas.height !== resolution.height) canvas.height = resolution.height;
      renderCover(ctx, {
        width: resolution.width,
        height: resolution.height,
        style,
        tone,
        title,
        subtitle,
        posters,
        backdrops,
      });
    });
    return () => cancelAnimationFrame(frame);
  }, [open, resolution.width, resolution.height, style, tone, title, subtitle, posters, backdrops]);

  const chooseSource = (mode: SourceMode) => {
    if (mode === source) return;
    setSource(mode);
    if (pool && pool.length > 0) setLoadingImages(true);
  };

  const refresh = () => {
    if (busy || applying) return;
    if (source === "latest") {
      reloadPool();
    } else {
      setLoadingImages(true);
      setShuffleNonce((n) => n + 1);
    }
  };

  const apply = () => {
    if (applying || busy || !hasPosters) return;
    const canvas = canvasRef.current;
    if (!canvas) return;
    const ctx = canvas.getContext("2d");
    if (!ctx) return;
    // 不等下一帧 rAF：以当前选项同步重画一遍再导出，避免刚改完参数就点应用拿到旧画面
    if (canvas.width !== resolution.width) canvas.width = resolution.width;
    if (canvas.height !== resolution.height) canvas.height = resolution.height;
    renderCover(ctx, {
      width: resolution.width,
      height: resolution.height,
      style,
      tone,
      title,
      subtitle,
      posters,
      backdrops,
    });
    setApplying(true);
    setError(null);
    canvas.toBlob(
      (blob) => {
        if (!blob) {
          setApplying(false);
          setError(t("library.form.coverGenEncodeFailed"));
          return;
        }
        void uploadLibraryCover(libraryId, blob)
          .then(() => {
            onApplied();
            onClose();
          })
          .catch((e) => setError((e as Error).message))
          .finally(() => setApplying(false));
      },
      "image/jpeg",
      0.92,
    );
  };

  const close = () => {
    if (!applying) onClose();
  };

  return (
    <Modal
      open={open}
      onClose={close}
      label={t("library.form.coverGenTitle")}
      width="2xl"
      topmost
      panelClassName="flex max-h-[86dvh] flex-col"
    >
      <div className="flex items-start justify-between gap-4 border-b border-white/[0.08] px-6 py-4 max-md:px-5 max-md:py-3.5">
        <div className="min-w-0">
          <h3 className="text-title-sm font-semibold text-[var(--text)]">
            {t("library.form.coverGenTitle")}
          </h3>
          <p className="mt-1 text-sub leading-5 text-[var(--text-muted)]">
            {t("library.form.coverGenIntro")}
          </p>
        </div>
        <button
          type="button"
          onClick={close}
          disabled={applying}
          aria-label={t("common.close")}
          className="grid size-8 shrink-0 place-items-center rounded-full text-[var(--text-muted)] transition hover:bg-white/[0.08] hover:text-white disabled:opacity-40"
        >
          <XIcon className="size-4" />
        </button>
      </div>

      <div className="min-h-0 flex-1 space-y-5 overflow-y-auto px-6 py-5 max-md:px-5">
        <div className="relative overflow-hidden rounded-2xl border border-white/[0.08] bg-black/40">
          <canvas
            ref={canvasRef}
            role="img"
            aria-label={t("library.form.coverGenPreview")}
            className="block aspect-[21/10] w-full"
          />
          {busy && (
            <div className="absolute inset-0 grid place-items-center bg-black/35">
              <span className="inline-flex items-center gap-2 text-sub text-white/85">
                <BrandLoader className="size-5" />
                {t("library.form.coverGenLoading")}
              </span>
            </div>
          )}
          {isEmpty && (
            <div className="absolute inset-0 grid place-items-center bg-black/60 px-6 text-center text-sub leading-6 text-white/80">
              {t("library.form.coverGenEmpty")}
            </div>
          )}
          {failedToLoad && (
            <div className="absolute inset-0 grid place-items-center bg-black/60 px-6 text-center text-sub leading-6 text-white/80">
              {t("library.form.coverGenLoadFailed")}
            </div>
          )}
        </div>

        <div className="grid gap-4 sm:grid-cols-2">
          <div>
            <label className={LABEL_CLASS} htmlFor="cover-gen-title">
              {t("library.form.coverGenTitleLabel")}
            </label>
            <input
              id="cover-gen-title"
              type="text"
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              placeholder={t("library.form.coverGenTitlePlaceholder")}
              maxLength={60}
              autoComplete="off"
              className={INPUT_CLASS}
            />
          </div>
          <div>
            <label className={LABEL_CLASS} htmlFor="cover-gen-subtitle">
              {t("library.form.coverGenSubtitleLabel")}
            </label>
            <input
              id="cover-gen-subtitle"
              type="text"
              value={subtitle}
              onChange={(e) => setSubtitle(e.target.value)}
              placeholder={t("library.form.coverGenSubtitlePlaceholder")}
              maxLength={80}
              autoComplete="off"
              className={INPUT_CLASS}
            />
          </div>
        </div>

        <div className="grid gap-4 sm:grid-cols-2">
          <div>
            <span className={LABEL_CLASS}>{t("library.form.coverGenSource")}</span>
            <div className="flex flex-wrap items-center gap-2">
              <div className="inline-flex rounded-full bg-white/[0.06] p-1">
                {(["latest", "random"] as const).map((mode) => (
                  <button
                    key={mode}
                    type="button"
                    aria-pressed={source === mode}
                    onClick={() => chooseSource(mode)}
                    className={`rounded-full px-3.5 py-1.5 text-sub font-medium transition ${
                      source === mode
                        ? "bg-white/[0.14] text-white"
                        : "text-white/60 hover:text-white/85"
                    }`}
                  >
                    {t(
                      mode === "latest"
                        ? "library.form.coverGenSourceLatest"
                        : "library.form.coverGenSourceRandom",
                    )}
                  </button>
                ))}
              </div>
              <button
                type="button"
                onClick={refresh}
                disabled={busy || applying}
                className="btn-glass h-8 px-3 text-sub font-medium disabled:opacity-40"
              >
                <RefreshIcon className="size-3.5" />
                {t("library.form.coverGenRefresh")}
              </button>
            </div>
          </div>
          <div>
            <span className={LABEL_CLASS}>{t("library.form.coverGenResolution")}</span>
            <div className="flex flex-wrap items-center gap-2">
              <div className="inline-flex rounded-full bg-white/[0.06] p-1">
                {COVER_RESOLUTIONS.map((item) => (
                  <button
                    key={item.id}
                    type="button"
                    aria-pressed={resolutionId === item.id}
                    onClick={() => setResolutionId(item.id)}
                    className={`rounded-full px-3.5 py-1.5 text-sub font-medium transition ${
                      resolutionId === item.id
                        ? "bg-white/[0.14] text-white"
                        : "text-white/60 hover:text-white/85"
                    }`}
                  >
                    {t(RESOLUTION_LABEL_KEYS[item.id])}
                  </button>
                ))}
              </div>
              <span className="text-caption tabular-nums text-[var(--text-faint)]">
                {resolution.width}×{resolution.height}
              </span>
            </div>
          </div>
        </div>

        <div>
          <span className={LABEL_CLASS}>{t("library.form.coverGenStyle")}</span>
          <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
            {COVER_STYLES.map((id) => (
              <button
                key={id}
                type="button"
                aria-pressed={style === id}
                onClick={() => setStyle(id)}
                className={`rounded-xl border px-3 py-2 text-left text-sub font-medium transition ${
                  style === id
                    ? "border-[var(--accent-2)] bg-white/[0.12] text-white"
                    : "border-white/[0.08] bg-white/[0.04] text-[var(--text-muted)] hover:border-white/20 hover:text-white"
                }`}
              >
                {t(STYLE_LABEL_KEYS[id])}
              </button>
            ))}
          </div>
        </div>

        <div>
          <span className={LABEL_CLASS}>{t("library.form.coverGenTone")}</span>
          <div className="flex flex-wrap gap-2">
            {COVER_TONES.map((item) => (
              <button
                key={item.id}
                type="button"
                aria-pressed={tone === item.id}
                onClick={() => setTone(item.id)}
                className={`inline-flex items-center gap-2 rounded-full border px-3 py-1.5 text-sub font-medium transition ${
                  tone === item.id
                    ? "border-[var(--accent-2)] bg-white/[0.12] text-white"
                    : "border-white/[0.08] bg-white/[0.04] text-[var(--text-muted)] hover:border-white/20"
                }`}
              >
                <span
                  aria-hidden="true"
                  className="size-3 rounded-full border border-white/20"
                  style={{
                    background: `linear-gradient(135deg, ${item.accent}, ${item.baseAlt})`,
                  }}
                />
                {t(TONE_LABEL_KEYS[item.id])}
              </button>
            ))}
          </div>
        </div>
      </div>

      <div className="border-t border-white/[0.08] px-6 py-4 max-md:px-5">
        {error && <p className="mb-2 text-caption leading-5 text-red-300">{error}</p>}
        <p className="mb-3 text-caption leading-5 text-[var(--text-faint)]">
          {t("library.form.coverGenHint")}
        </p>
        <div className="flex justify-end gap-2.5">
          <button
            type="button"
            onClick={close}
            disabled={applying}
            className="btn-glass h-9 px-4 text-ui font-medium disabled:opacity-40"
          >
            {t("common.cancel")}
          </button>
          <button
            type="button"
            onClick={apply}
            disabled={applying || busy || !hasPosters}
            className="btn-accent h-9 rounded-full px-5 text-ui font-semibold disabled:opacity-40"
          >
            {applying ? t("library.form.coverGenApplying") : t("library.form.coverGenApply")}
          </button>
        </div>
      </div>
    </Modal>
  );
}
