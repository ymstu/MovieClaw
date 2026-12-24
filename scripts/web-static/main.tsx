import { StrictMode } from "react";
import { createRoot } from "react-dom/client";

import "@/vendor/liquid-glass/styles.css";
import "./styles.css";
import "./fonts.css";

import { ViewportKeyboard } from "@/components/viewport-keyboard";
import { LanguageProvider } from "@/lib/i18n/provider";
import { LOCALE_COOKIE, negotiate, resolveLocale } from "@/lib/i18n/negotiate";

import { StaticApp } from "./router";

function readCookie(name: string): string | undefined {
  const prefix = `${name}=`;
  for (const part of document.cookie.split(";")) {
    const item = part.trim();
    if (item.startsWith(prefix)) {
      try {
        return decodeURIComponent(item.slice(prefix.length));
      } catch {
        return item.slice(prefix.length);
      }
    }
  }
  return undefined;
}

const acceptLanguage = (navigator.languages?.join(",") ?? navigator.language) || undefined;
const browserLocale = negotiate(acceptLanguage);
const initialLocale = resolveLocale(readCookie(LOCALE_COOKIE), acceptLanguage ?? null);

// 聚合主题样式必须在主 CSS 之后加载：主题包 CSS 带 Tailwind v4 的 @layer
// 声明，若先于主 CSS 出现会把 base 层排到 utilities 层之后，破坏全站工具类。
const themeStylesheet = document.createElement("link");
themeStylesheet.rel = "stylesheet";
themeStylesheet.href = "/api/v1/ui/themes.css";
document.head.appendChild(themeStylesheet);

const container = document.getElementById("root");
if (container) {
  createRoot(container).render(
    <StrictMode>
      <LanguageProvider locale={initialLocale} browserLocale={browserLocale}>
        <ViewportKeyboard />
        <StaticApp />
      </LanguageProvider>
    </StrictMode>,
  );
}
