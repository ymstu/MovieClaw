import { useMemo, useSyncExternalStore } from "react";

export interface LocationSnapshot {
  pathname: string;
  search: string;
  hash: string;
}

type Href = string | URL | { pathname?: string; query?: Record<string, unknown>; hash?: string };

function readLocation(): LocationSnapshot {
  if (typeof window === "undefined") {
    return { pathname: "/", search: "", hash: "" };
  }
  return {
    pathname: window.location.pathname,
    search: window.location.search,
    hash: window.location.hash,
  };
}

let current = readLocation();
const listeners = new Set<() => void>();

function notify(): void {
  current = readLocation();
  for (const listener of listeners) listener();
}

if (typeof window !== "undefined") {
  window.addEventListener("popstate", notify);
}

export function subscribeLocation(listener: () => void): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

export function getLocationSnapshot(): LocationSnapshot {
  if (typeof window !== "undefined") {
    const next = readLocation();
    if (
      next.pathname !== current.pathname ||
      next.search !== current.search ||
      next.hash !== current.hash
    ) {
      current = next;
    }
  }
  return current;
}

export function useLocation(): LocationSnapshot {
  return useSyncExternalStore(subscribeLocation, getLocationSnapshot, getLocationSnapshot);
}

export function usePathname(): string {
  return useLocation().pathname;
}

export function useSearchParams(): URLSearchParams {
  const search = useLocation().search;
  return useMemo(() => new URLSearchParams(search), [search]);
}

export function useParams(): Record<string, string> {
  return {};
}

export function resolveHref(href: Href): string {
  if (typeof href === "string") return href;
  if (href instanceof URL) return href.pathname + href.search + href.hash;
  const pathname = href.pathname ?? "/";
  const query = href.query ?? {};
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) {
    if (value === undefined || value === null) continue;
    if (Array.isArray(value)) {
      for (const item of value) {
        if (item !== undefined && item !== null) params.append(key, String(item));
      }
    } else {
      params.set(key, String(value));
    }
  }
  const search = params.toString();
  return `${pathname}${search ? `?${search}` : ""}${href.hash ?? ""}`;
}

function isExternal(href: string): boolean {
  return /^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(href) || href.startsWith("//");
}

export function navigate(
  href: Href,
  options: { replace?: boolean; scroll?: boolean } = {},
): void {
  const raw = resolveHref(href);
  if (isExternal(raw)) {
    window.location.assign(raw);
    return;
  }
  const url = new URL(raw, window.location.href);
  const target = url.pathname + url.search + url.hash;
  if (options.replace) {
    window.history.replaceState(null, "", target);
  } else {
    window.history.pushState(null, "", target);
  }
  notify();
  if (options.scroll !== false) window.scrollTo(0, 0);
}

export interface AppRouter {
  push: (href: Href, options?: { scroll?: boolean }) => void;
  replace: (href: Href, options?: { scroll?: boolean }) => void;
  back: () => void;
  forward: () => void;
  refresh: () => void;
  prefetch: () => void;
}

const appRouter: AppRouter = {
  push(href, options) {
    navigate(href, { replace: false, scroll: options?.scroll });
  },
  replace(href, options) {
    navigate(href, { replace: true, scroll: options?.scroll });
  },
  back() {
    window.history.back();
  },
  forward() {
    window.history.forward();
  },
  refresh() {
    notify();
  },
  prefetch() {},
};

export function useRouter(): AppRouter {
  return appRouter;
}

export function redirect(href: Href, type?: string): void {
  if (typeof window === "undefined") return;
  const raw = resolveHref(href);
  if (type === "replace") window.location.replace(raw);
  else window.location.assign(raw);
}

export function notFound(): never {
  throw new Error("NEXT_NOT_FOUND");
}
