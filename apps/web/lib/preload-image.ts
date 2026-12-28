/**
 * 预加载图片到浏览器缓存（例如列表卡片对应的标题 Logo）。
 * 同一 URL 只发起一次请求，加载失败也不重试；普通预加载限制并发，避免一屏卡片同时回源
 * 挤占连接，悬停/聚焦的卡片走 urgent 立即插队。元素在完成前保留引用，避免被 GC 提前中断。
 */
const MAX_CONCURRENT = 6;
const requested = new Set<string>();
const queued = new Set<string>();
const active = new Set<string>();
const queue: string[] = [];
const inFlight = new Map<string, HTMLImageElement>();

function start(url: string): void {
  if (active.has(url)) return;
  active.add(url);
  const img = new Image();
  img.decoding = "async";
  const settle = () => {
    inFlight.delete(url);
    active.delete(url);
    pump();
  };
  img.onload = settle;
  img.onerror = settle;
  inFlight.set(url, img);
  img.src = url;
}

function pump(): void {
  while (active.size < MAX_CONCURRENT && queue.length > 0) {
    const next = queue.shift()!;
    queued.delete(next);
    start(next);
  }
}

export function preloadImageUrl(url?: string | null, opts?: { urgent?: boolean }): void {
  if (!url || typeof window === "undefined") return;
  if (requested.has(url)) {
    if (opts?.urgent && queued.delete(url)) {
      const index = queue.indexOf(url);
      if (index >= 0) queue.splice(index, 1);
      start(url);
    }
    return;
  }
  requested.add(url);
  if (opts?.urgent) {
    start(url);
    return;
  }
  queued.add(url);
  queue.push(url);
  pump();
}
