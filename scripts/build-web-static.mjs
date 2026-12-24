#!/usr/bin/env node
// =============================================================================
// 构建 Go 运行时使用的静态前端产物（纯静态 SPA，不依赖 Node 运行时）。
//
// 现有 apps/web 是 Next.js App Router（standalone 输出），无法直接静态导出：
// 路由是服务端组件、动态路由没有 generateStaticParams，根布局依赖请求头。
// 这里不改动 apps/web 源码，而是在临时目录里装配一个薄 SPA 外壳：
//   - 复用现有组件/样式/多语言/主题运行时；
//   - 用 shim 替换 next/link、next/navigation、next/image、next/font/local；
//   - 由 Go 进程按 MOVIECLAW_WEB_DIR 托管 out/（未知页面回退 index.html）。
//
// 用法：node scripts/build-web-static.mjs [输出目录]
// 输出目录缺省 dist/web-static。
// =============================================================================
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { createRequire } from "node:module";
import { fileURLToPath, pathToFileURL } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const WEB = path.join(ROOT, "apps", "web");
const WRAPPER = path.join(ROOT, "scripts", "web-static");
const OUT = path.resolve(ROOT, process.argv[2] || "dist/web-static");

function resolveTool(name) {
  const candidates = [
    path.join(WEB, "package.json"),
    path.join(ROOT, "apps", "extension", "node_modules", "wxt", "package.json"),
  ];
  for (const rawCandidate of candidates) {
    if (!fs.existsSync(rawCandidate)) continue;
    try {
      const candidate = fs.realpathSync(rawCandidate);
      const req = createRequire(candidate);
      return req.resolve(name);
    } catch {
      // try next candidate
    }
  }
  throw new Error(`无法解析构建依赖 ${name}：请先执行 pnpm install --frozen-lockfile`);
}

if (!fs.existsSync(path.join(WEB, "node_modules"))) {
  console.error("错误：apps/web/node_modules 不存在，请先执行 pnpm install --frozen-lockfile");
  process.exit(1);
}

const esbuild = await import(pathToFileURL(resolveTool("esbuild")).href);
const vite = await import(pathToFileURL(resolveTool("vite")).href);

const tempDir = fs.mkdtempSync(path.join(os.tmpdir(), "movieclaw-web-static-"));
const tempPublic = path.join(tempDir, "public");
const cleanup = () => fs.rmSync(tempDir, { recursive: true, force: true });

try {
  console.log("==> 准备静态前端构建目录");
  fs.symlinkSync(path.join(WEB, "node_modules"), path.join(tempDir, "node_modules"), "dir");
  fs.mkdirSync(path.join(tempDir, "src"), { recursive: true });
  for (const file of [
    "main.tsx",
    "router.tsx",
    "navigation.ts",
    "link.tsx",
    "image.tsx",
    "font-local.ts",
    "fonts.css",
  ]) {
    fs.copyFileSync(path.join(WRAPPER, file), path.join(tempDir, "src", file));
  }
  fs.copyFileSync(path.join(WRAPPER, "postcss.config.mjs"), path.join(tempDir, "postcss.config.mjs"));

  // Tailwind v4 需要扫描现有组件与样式源；复制 globals.css 到临时目录并追加
  // 显式 @source，避免自动探测依赖当前工作目录。
  const globals = fs.readFileSync(path.join(WEB, "app", "globals.css"), "utf8");
  const sources = [
    path.join(WEB, "components"),
    path.join(WEB, "lib"),
    path.join(WEB, "themes"),
    path.join(WEB, "app"),
    path.join(tempDir, "src"),
  ];
  const styles = `${globals}\n\n${sources.map((dir) => `@source ${JSON.stringify(dir)};`).join("\n")}\n`;
  fs.writeFileSync(path.join(tempDir, "src", "styles.css"), styles);

  // 静态资源：现有 public + JASSUB 运行时 + 字体 + 图标 + 浏览器扩展 zip（若已构建）
  fs.cpSync(path.join(WEB, "public"), tempPublic, { recursive: true });
  fs.mkdirSync(path.join(tempPublic, "fonts"), { recursive: true });
  for (const font of ["InterVariable.woff2", "WelcomeSerif.otf"]) {
    fs.copyFileSync(
      path.join(WEB, "app", "fonts", font),
      path.join(tempPublic, "fonts", font),
    );
  }
  const favicon = path.join(WEB, "app", "favicon.ico");
  if (fs.existsSync(favicon)) fs.copyFileSync(favicon, path.join(tempPublic, "favicon.ico"));

  const webRequire = createRequire(fs.realpathSync(path.join(WEB, "package.json")));
  const jassubRoot = path.dirname(webRequire.resolve("jassub/package.json"));
  const jassubOut = path.join(tempPublic, "jassub");
  fs.mkdirSync(jassubOut, { recursive: true });
  for (const [from, to] of [
    ["dist/wasm/jassub-worker.js", "jassub-worker.js"],
    ["dist/wasm/jassub-worker.wasm", "jassub-worker.wasm"],
    ["dist/wasm/jassub-worker-modern.wasm", "jassub-worker-modern.wasm"],
    ["dist/default.woff2", "default.woff2"],
  ]) {
    fs.copyFileSync(path.join(jassubRoot, from), path.join(jassubOut, to));
  }

  // 主题运行时与根布局首帧脚本需要的常量：用 esbuild 把现有 TS 模块打成一个
  // 临时 ESM 再导入，避免在构建脚本里重复维护注册表。
  const constsOut = path.join(tempDir, "consts.mjs");
  await esbuild.build({
    stdin: {
      contents: [
        `export { THEMES, DEFAULT_THEME_ID, PHONE_THEME_QUERY } from ${JSON.stringify(path.join(WEB, "lib", "themes.ts"))};`,
        `export { THEME_CATALOG_CACHE_KEY } from ${JSON.stringify(path.join(WEB, "lib", "theme-catalog.ts"))};`,
        `export { themeImportMap } from ${JSON.stringify(path.join(WEB, "lib", "theme-runtime-map.ts"))};`,
      ].join("\n"),
      resolveDir: WEB,
      loader: "ts",
    },
    bundle: true,
    format: "esm",
    platform: "node",
    outfile: constsOut,
    logLevel: "silent",
  });
  const consts = await import(pathToFileURL(constsOut).href);

  const themeColorMap = JSON.stringify(
    Object.fromEntries(
      consts.THEMES.filter((theme) => theme.id !== consts.DEFAULT_THEME_ID).map((theme) => [
        theme.id,
        theme.themeColor,
      ]),
    ),
  );
  const noGlassThemes = JSON.stringify(
    consts.THEMES.filter((theme) => !theme.glass).map((theme) => theme.id),
  );
  const restoreBackdrop = `try{if(location.pathname.indexOf("/sessions/")===0){document.documentElement.classList.add("immersive-route")}else{var u=localStorage.getItem("movieclaw.backdrop");if(u&&u.charAt(0)==="/")document.documentElement.style.setProperty("--backdrop-image",'url("'+u+'")')}}catch(e){}`;
  const restoreTheme = `try{var p=JSON.parse(localStorage.getItem("movieclaw.ui-prefs")||"null");var c=${themeColorMap};var g=${noGlassThemes};var phone=window.matchMedia&&matchMedia(${JSON.stringify(consts.PHONE_THEME_QUERY)}).matches;var t=p?(phone?(p.theme_mobile||p.theme):(p.theme_desktop||p.theme)):null;var d=document.documentElement;if(t&&t!=="${consts.DEFAULT_THEME_ID}"){var e=null,k=JSON.parse(localStorage.getItem("${consts.THEME_CATALOG_CACHE_KEY}")||"null");if(k&&k.length)for(var i=0;i<k.length;i++)if(k[i]&&k[i].id===t&&k[i].status==="ok")e=k[i];var col=e?e.theme_color:c[t];if(e||col){d.setAttribute("data-theme",t);if(e?e.glass===false:g.indexOf(t)>=0)d.setAttribute("data-glass","off");var m=document.querySelector('meta[name="theme-color"]');if(m&&col)m.setAttribute("content",col);if(e&&e.script&&e.script.charAt(0)==="/"&&e.script.charAt(1)!=="/"&&e.script.indexOf("/ui/themes/")>0){var l=document.createElement("link");l.rel="modulepreload";l.href=e.script;document.head.appendChild(l)}}}}catch(e){}`;
  const syncViewport = `try{if((window.matchMedia("(display-mode: standalone)").matches||navigator.standalone===true)&&window.CSS&&CSS.supports("(-webkit-touch-callout: none)")){var d=document.documentElement,s=parseFloat(getComputedStyle(d).getPropertyValue("--safe-top"))||0,v=screen.height-window.innerHeight,g=v>0&&v<=s?v:0;d.style.setProperty("--vp-overshoot",g+"px");d.style.setProperty("--pwa-height",(window.innerHeight+g)+"px");d.setAttribute("data-ios-standalone","")}}catch(e){}`;

  let html = fs.readFileSync(path.join(WRAPPER, "index.html"), "utf8");
  html = html
    .replace("__IMPORT_MAP__", () => JSON.stringify(consts.themeImportMap()))
    .replace("__RESTORE_BACKDROP__", () => restoreBackdrop)
    .replace("__RESTORE_THEME__", () => restoreTheme)
    .replace("__SYNC_VIEWPORT__", () => syncViewport);
  fs.writeFileSync(path.join(tempDir, "index.html"), html);

  const viteConfig = `
export default {
  root: ${JSON.stringify(tempDir)},
  publicDir: ${JSON.stringify(tempPublic)},
  esbuild: { jsx: "automatic" },
  define: {
    "process.env": ${JSON.stringify(
      JSON.stringify({
        NODE_ENV: "production",
        NEXT_PUBLIC_API_BASE_URL: process.env.NEXT_PUBLIC_API_BASE_URL ?? "",
        NEXT_PUBLIC_APP_NAME: process.env.NEXT_PUBLIC_APP_NAME ?? "",
      }),
    )},
  },
  resolve: {
    alias: [
      { find: /^next\\/navigation$/, replacement: ${JSON.stringify(path.join(tempDir, "src", "navigation.ts"))} },
      { find: /^next\\/link$/, replacement: ${JSON.stringify(path.join(tempDir, "src", "link.tsx"))} },
      { find: /^next\\/image$/, replacement: ${JSON.stringify(path.join(tempDir, "src", "image.tsx"))} },
      { find: /^next\\/font\\/local$/, replacement: ${JSON.stringify(path.join(tempDir, "src", "font-local.ts"))} },
      { find: /^@movieclaw\\/theme-sdk$/, replacement: ${JSON.stringify(path.join(WEB, "theme-sdk", "index.ts"))} },
      { find: /^@\\//, replacement: ${JSON.stringify(path.join(WEB))} + "/" },
    ],
  },
  build: {
    outDir: ${JSON.stringify(OUT)},
    emptyOutDir: true,
    assetsDir: "assets",
    sourcemap: false,
  },
};
`;
  const configPath = path.join(tempDir, "vite.config.mjs");
  fs.writeFileSync(configPath, viteConfig);

  console.log("==> 构建静态前端（Vite）");
  await vite.build({ configFile: configPath, root: tempDir, logLevel: "info" });

  if (!fs.existsSync(path.join(OUT, "index.html"))) {
    throw new Error("静态前端构建失败：缺少 index.html");
  }
  console.log(`==> 完成：${path.relative(ROOT, OUT) || OUT}`);
} finally {
  cleanup();
}
