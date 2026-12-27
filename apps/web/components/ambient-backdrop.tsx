"use client";

import { useEffect, useState } from "react";

/**
 * 桌面沉浸详情页的氛围底（复用豆瓣详情页的「海报模糊背景 + 暗色遮罩」配方）：
 * 把同一张剧照铺满视口、重模糊成色场，再压一层三档黑罩。
 *
 * 不再合成海报色 CSS 渐变：大面积极慢变化的深色合成渐变在 8bit 屏幕上容易出色带，
 * 而真实剧照糊出来的色场本身过渡不规则，叠在黑底上再收向近黑，不容易形成色带。
 * 换图时最多保留两层交叉淡入。
 */
export function AmbientBackdrop({
  src,
  className = "",
}: {
  /** 拿来糊的剧照地址；为空时只铺画布黑底。 */
  src?: string | null;
  className?: string;
}) {
  // 最多留两层：底下是上一张，上面是正在淡入的新图
  const [layers, setLayers] = useState<Array<{ key: string; src: string }>>(() =>
    src ? [{ key: src, src }] : [],
  );
  useEffect(() => {
    if (!src) {
      setLayers([]);
      return;
    }
    setLayers((current) =>
      current.at(-1)?.key === src ? current : [...current.slice(-1), { key: src, src }],
    );
  }, [src]);

  return (
    <div
      aria-hidden="true"
      className={`pointer-events-none absolute inset-0 overflow-hidden bg-black ${className}`}
    >
      {layers.map(({ key, src: imageSrc }) => (
        <div
          key={key}
          className="absolute inset-0"
          style={{ animation: "immersive-hero-ambient-in 0.5s ease-in-out both" }}
        >
          <img
            src={imageSrc}
            alt=""
            decoding="async"
            referrerPolicy="no-referrer"
            className="size-full scale-125 object-cover opacity-70 blur-[64px] saturate-150"
          />
        </div>
      ))}
      {/* 三档黑罩：顶部 38%，中间 52%，底部 78%，与豆瓣详情页同一套 */}
      <div className="absolute inset-0 bg-[linear-gradient(180deg,rgba(0,0,0,0.38)_0%,rgba(0,0,0,0.52)_45%,rgba(0,0,0,0.78)_100%)]" />
    </div>
  );
}
