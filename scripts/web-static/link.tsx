import { forwardRef, type AnchorHTMLAttributes, type MouseEvent } from "react";

import { navigate, resolveHref } from "./navigation";

type Href = string | URL | { pathname?: string; query?: Record<string, unknown>; hash?: string };

type LinkProps = Omit<AnchorHTMLAttributes<HTMLAnchorElement>, "href"> & {
  href: Href;
  replace?: boolean;
  scroll?: boolean;
  prefetch?: boolean;
};

function isExternal(href: string): boolean {
  return /^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(href) || href.startsWith("//");
}

export function useLinkStatus(): { pending: boolean } {
  return { pending: false };
}

const Link = forwardRef<HTMLAnchorElement, LinkProps>(function Link(
  { href, replace, scroll, prefetch: _prefetch, children, onClick, target, download, ...rest },
  ref,
) {
  const raw = resolveHref(href);
  const external = isExternal(raw);
  const handleClick = (event: MouseEvent<HTMLAnchorElement>) => {
    onClick?.(event);
    if (
      event.defaultPrevented ||
      external ||
      target === "_blank" ||
      download !== undefined ||
      event.button !== 0 ||
      event.metaKey ||
      event.ctrlKey ||
      event.shiftKey ||
      event.altKey
    ) {
      return;
    }
    event.preventDefault();
    navigate(raw, { replace: Boolean(replace), scroll: scroll !== false });
  };
  return (
    <a ref={ref} href={raw} target={target} download={download} {...rest} onClick={handleClick}>
      {children}
    </a>
  );
});

export default Link;
