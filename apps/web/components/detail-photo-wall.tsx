"use client";

import { useTranslations } from "next-intl";
import { useCallback, useEffect, useRef, useState } from "react";

import { ChevronLeftIcon, ChevronRightIcon, PhotoIcon } from "@/components/icons";
import { ImageLightbox, type LightboxAction } from "@/components/image-lightbox";
import { PosterImage } from "@/components/poster-image";
import type { MediaImage } from "@/lib/api/discover";
import { useBackdrop } from "@/lib/backdrop";
import { useTapGuard } from "@/lib/use-tap-guard";

/**
 * 剧照与海报（Apple TV+ 式图片横滚条 + IMDb 式类型切换）：
 *   - 「剧照 / 海报」胶囊标签切换（无图的类型不渲染标签）；
 *   - 剧照 16:9、海报 2:3，等高排成一行横滚，隐藏滚动条，
 *     hover 时两侧浮现翻页钮（与发现页海报行同一套交互语言）；
 *   - 点任意缩略图 → 全屏灯箱看原图（复用 ImageLightbox：←→ 切换 + 缩略图条）。
 */
export function PhotoWall({
  title,
  backdrops,
  posters,
  heading,
}: {
  title: string;
  backdrops: MediaImage[];
  posters: MediaImage[];
  /** 段标题；缺省为「剧照与海报」，只展示剧照时可传「剧照」 */
  heading?: string;
}) {
  const t = useTranslations();
  const tabs = [
    { id: "backdrops" as const, label: t("media.detail.backdrops"), images: backdrops },
    { id: "posters" as const, label: t("media.detail.posters"), images: posters },
  ].filter((t) => t.images.length > 0);
  const [activeId, setActiveId] = useState(tabs[0].id);
  // 灯箱：记录打开时的图片下标；null = 关闭
  const [lightboxIndex, setLightboxIndex] = useState<number | null>(null);

  const active = tabs.find((t) => t.id === activeId) ?? tabs[0];
  const { uploadBackdrop } = useBackdrop();

  // 「设为背景」（仅剧照：16:9 宽幅才适合铺满视口；海报是 2:3 竖图不提供）。
  // 完全复用外观设置的上传链路：拉取 TMDB 原图（图床允许跨域）→ 压缩成 2560px
  // JPEG → POST /appearance/backdrops 入库并生效 → 全站背景与外观设置图库同步更新。
  const setAsBackdrop: LightboxAction | undefined =
    active.id === "backdrops"
      ? {
          label: t("media.detail.setBackground"),
          busyLabel: t("media.detail.settingBackground"),
          doneLabel: t("media.detail.backgroundSet"),
          icon: <PhotoIcon className="size-3.5" />,
          run: async (i: number) => {
            const image = active.images[i];
            let blob: Blob;
            try {
              // cache:no-store 绕过 HTTP 缓存：灯箱 <img> 已用 no-cors 模式加载过
              // 这张图，缓存里是不带 CORS 头的响应（CDN Vary: Origin），直接 fetch
              // 会命中污染缓存被判跨域失败——必须强制重新请求
              const resp = await fetch(image.fullUrl, { cache: "no-store" });
              if (!resp.ok) throw new Error();
              blob = await resp.blob();
            } catch {
              throw new Error(t("media.detail.backgroundFailed"));
            }
            await uploadBackdrop(
              new File([blob], "backdrop.jpg", { type: blob.type || "image/jpeg" }),
            );
          },
        }
      : undefined;

  const scrollerRef = useRef<HTMLDivElement>(null);
  const [canLeft, setCanLeft] = useState(false);
  const [canRight, setCanRight] = useState(false);
  const edgeFrame = useRef(0);

  /** 与 HScroller 同款的边缘检测：到达两端时隐藏对应方向的翻页钮。
   *  测量合并进 rAF：scroll 回调里直接读布局会强制同步布局（见 h-scroller.tsx） */
  const updateEdges = useCallback(() => {
    if (edgeFrame.current) return;
    edgeFrame.current = window.requestAnimationFrame(() => {
      edgeFrame.current = 0;
      const el = scrollerRef.current;
      if (!el) return;
      setCanLeft(el.scrollLeft > 1);
      setCanRight(el.scrollLeft + el.clientWidth < el.scrollWidth - 1);
    });
  }, []);

  useEffect(() => {
    updateEdges();
    window.addEventListener("resize", updateEdges);
    return () => {
      window.removeEventListener("resize", updateEdges);
      window.cancelAnimationFrame(edgeFrame.current);
    };
  }, [updateEdges, activeId]);

  const page = (dir: -1 | 1) => {
    const el = scrollerRef.current;
    el?.scrollBy({ left: dir * el.clientWidth * 0.85, behavior: "smooth" });
  };

  const switchTab = (id: typeof activeId) => {
    setActiveId(id);
    // 切换类型回到行首，避免带着上一类的滚动位置看新列表
    scrollerRef.current?.scrollTo({ left: 0 });
  };

  return (
    <section className="group/photos">
      <div className="mb-3 flex items-center gap-3">
        <h2 className="text-on-image text-body-lg font-semibold tracking-[-0.01em] text-[var(--text)]">
          {heading ?? t("media.detail.photos")}
        </h2>
        {tabs.length > 1 && (
          <div className="flex gap-1.5">
            {tabs.map((tab) => (
              <button
                key={tab.id}
                type="button"
                aria-pressed={tab.id === activeId}
                onClick={() => switchTab(tab.id)}
                className={`tnum rounded-full px-3 py-1 text-sub font-medium transition-colors ${
                  tab.id === activeId
                    ? "bg-white/[0.14] text-white"
                    : "text-[var(--text-muted)] hover:bg-white/[0.07] hover:text-[var(--text)]"
                }`}
              >
                {tab.label} {tab.images.length}
              </button>
            ))}
          </div>
        )}
      </div>

      <div className="relative">
        <div
          ref={scrollerRef}
          onScroll={updateEdges}
          // overscroll-x-contain：滑到行的尽头后不把剩余动量甩给外层纵向滚动
          // （同 HScroller 的处理，触屏上「滑到头带动整页跳一下」即由此而来）
          className="scroll-none -mx-1 flex gap-3 overflow-x-auto overscroll-x-contain px-1 pt-1.5 pb-1"
        >
          {active.images.map((img, i) => (
            <PhotoCard
              key={img.previewUrl}
              img={img}
              index={i}
              label={active.label}
              landscape={active.id === "backdrops"}
              title={title}
              onOpen={() => setLightboxIndex(i)}
            />
          ))}
        </div>

        <PhotoArrow dir={-1} visible={canLeft} onClick={() => page(-1)} />
        <PhotoArrow dir={1} visible={canRight} onClick={() => page(1)} />
      </div>

      {lightboxIndex !== null && (
        <ImageLightbox
          images={active.images.map((img) => img.fullUrl)}
          sizeable
          initialIndex={lightboxIndex}
          title={`${title} · ${active.label}`}
          action={setAsBackdrop}
          thumbAspect={active.id === "backdrops" ? "landscape" : "portrait"}
          onClose={() => setLightboxIndex(null)}
        />
      )}
    </section>
  );
}

/** 图片条的翻页钮：!absolute 同 MediaRow —— surface-raised 自带 relative 会盖掉 absolute */
function PhotoArrow({
  dir,
  visible,
  onClick,
}: {
  dir: -1 | 1;
  visible: boolean;
  onClick: () => void;
}) {
  const t = useTranslations();
  const Icon = dir === -1 ? ChevronLeftIcon : ChevronRightIcon;
  return (
    <button
      type="button"
      aria-label={dir === -1 ? t("media.detail.scrollLeft") : t("media.detail.scrollRight")}
      onClick={onClick}
      // 触屏隐藏箭头（同 HScroller）：本就只靠 hover 显形，触屏没有 hover
      // 会变成「看不见但能点」的隐形命中区，吃掉图片边缘的点击
      className={`surface-raised surface-flat !absolute top-1/2 z-10 flex size-9 -translate-y-1/2 items-center justify-center !rounded-full text-[var(--text)] transition-all duration-200 hover:scale-110 [@media(hover:none)]:hidden ${
        dir === -1 ? "left-2" : "right-2"
      } ${
        visible
          ? "pointer-events-auto opacity-0 group-hover/photos:opacity-100"
          : "pointer-events-none opacity-0"
      }`}
    >
      <Icon className="size-4" />
    </button>
  );
}

/** 剧照墙的单张卡：横滚行内可点（开灯箱），套 useTapGuard 防滑动误触。 */
function PhotoCard({
  img,
  index,
  label,
  landscape,
  title,
  onOpen,
}: {
  img: { previewUrl: string };
  index: number;
  label: string;
  landscape: boolean;
  title: string;
  onOpen: () => void;
}) {
  const t = useTranslations();
  const tapGuard = useTapGuard(onOpen);
  return (
    <button
      type="button"
      {...tapGuard}
      aria-label={t("media.detail.viewPhoto", { label, index: index + 1 })}
      className={`shrink-0 overflow-hidden rounded-xl bg-[var(--poster-placeholder)] ring-1 ring-white/[0.08] transition-all duration-300 ease-out hover:-translate-y-1 hover:ring-white/30 ${
        landscape ? "aspect-video h-[148px] max-md:h-[104px]" : "aspect-[2/3] h-[148px] max-md:h-[126px]"
      }`}
    >
      <PosterImage
        src={img.previewUrl}
        // 横卡 263×148 / 竖卡 99×148（手机更小），悬停放大 1.05
        width={landscape ? 264 : 99}
        zoom={1.05}
        alt={`${title} ${label}`}
        className="size-full object-cover transition-transform duration-500 ease-out hover:scale-[1.05]"
      />
    </button>
  );
}
