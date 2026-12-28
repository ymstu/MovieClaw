/**
 * 预加载图片到浏览器缓存（例如列表卡片对应的标题 Logo）。
 * 同一 URL 只发起一次请求，加载失败也不重试；元素在完成前保留引用，避免被 GC 提前中断。
 */
const seen = new Set<string>();
const inFlight = new Map<string, HTMLImageElement>();

export function preloadImageUrl(url?: string | null): void {
  if (!url || typeof window === "undefined" || seen.has(url)) return;
  seen.add(url);
  const img = new Image();
  img.decoding = "async";
  const settle = () => {
    inFlight.delete(url);
  };
  img.onload = settle;
  img.onerror = settle;
  inFlight.set(url, img);
  img.src = url;
}
