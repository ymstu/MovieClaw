import { useEffect, type RefObject } from "react";

/**
 * 详情页滚动容器把滚动位移写进 --detail-scroll-y，供 .detail-ambient 的
 * scroll 附着渐变做平移（见 globals.css）。
 *
 * 为什么不用 background-attachment: local：经典滚动条（Windows / Linux，
 * 或 macOS 设为「始终显示滚动条」）会在右侧占一条槽位，local 附着只铺到
 * 滚动视口、铺不到槽位，卡片右缘的渐变会在槽位左缘截成直角，右上 / 右下角
 * 看起来就不是圆角。改成 scroll 附着后元素自身的 background 覆盖整个
 * border-box（含槽位）并照常被 border-radius 裁圆，这里补上随内容滚动的位移。
 *
 * rAF 合帧：一次滚动会派发多次 scroll 事件，只保留最后一帧的写入；滚动过程
 * 零 React 重渲染。ready 为 false 时滚动容器还没渲染（加载 / 失败兜底态）。
 */
export function useDetailAmbientScroll(
  ref: RefObject<HTMLDivElement | null>,
  ready: boolean,
) {
  useEffect(() => {
    if (!ready) return;
    const el = ref.current;
    if (!el) return;
    let frame = 0;
    const sync = () => {
      frame = 0;
      el.style.setProperty("--detail-scroll-y", `${el.scrollTop}px`);
    };
    const onScroll = () => {
      if (!frame) frame = window.requestAnimationFrame(sync);
    };
    sync();
    el.addEventListener("scroll", onScroll, { passive: true });
    return () => {
      el.removeEventListener("scroll", onScroll);
      if (frame) window.cancelAnimationFrame(frame);
      el.style.removeProperty("--detail-scroll-y");
    };
  }, [ref, ready]);
}
