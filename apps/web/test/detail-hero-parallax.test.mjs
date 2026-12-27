import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const css = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");
const discover = readFileSync(new URL("../components/discover-view.tsx", import.meta.url), "utf8");
const ambientBackdrop = readFileSync(new URL("../components/ambient-backdrop.tsx", import.meta.url), "utf8");
const immersiveHero = readFileSync(new URL("../components/immersive-hero.tsx", import.meta.url), "utf8");
const mediaDetail = readFileSync(new URL("../components/media-detail-view.tsx", import.meta.url), "utf8");
const libraryDetail = readFileSync(
  new URL("../components/library-item-detail-view.tsx", import.meta.url),
  "utf8",
);
const subscriptions = readFileSync(new URL("../components/subscriptions-view.tsx", import.meta.url), "utf8");

test("发现页与详情页的剧照和底部渐隐随内容一起滚动，不再做相对视差", () => {
  assert.doesNotMatch(css, /detail-hero-parallax/);
  assert.doesNotMatch(mediaDetail, /detail-hero-parallax/);
  assert.doesNotMatch(libraryDetail, /detail-hero-parallax/);
  assert.match(mediaDetail, /hero-image-fade/);
  assert.doesNotMatch(mediaDetail, /hero-blur-layer/);
  // 媒体库详情已改为豆瓣式海报模糊背景，不再有剧照渐隐层
  assert.doesNotMatch(libraryDetail, /hero-image-fade/);
  assert.doesNotMatch(libraryDetail, /hero-blur-layer/);
  // 参考 Stitch 电影详情页的 poster-seamless-mask：多段缓动曲线让剧照本身消融进氛围底。
  assert.match(css, /\.hero-image-fade\s*\{[\s\S]*?mask-image:\s*linear-gradient\([\s\S]*?#000 42%[\s\S]*?0\.82\) 58%[\s\S]*?0\.48\) 74%[\s\S]*?0\.18\) 88%[\s\S]*?0\.03\) 96%[\s\S]*?transparent 100%/);
  assert.doesNotMatch(css, /\.hero-blur-layer/);
});

test("Hero 滚动联动交给合成线程的 CSS 滚动驱动动画，避免滚回顶部晚一帧闪动", () => {
  assert.match(css, /@supports \(animation-timeline: scroll\(\)\)/);
  assert.match(css, /\.hero-scroll-scope\s*\{[^}]*timeline-scope:\s*--hero-scroll-timeline/);
  assert.match(css, /\.hero-scroll-source\s*\{[^}]*scroll-timeline:\s*--hero-scroll-timeline block/);
  for (const name of ["copy", "fade", "parallax", "ambient"]) {
    assert.match(css, new RegExp(`\\.hero-scroll-${name}\\s*\\{[^}]*animation-timeline:\\s*--hero-scroll-timeline`));
  }
  assert.match(css, /@keyframes hero-scroll-copy[\s\S]*?translate3d\(0, 39px, 0\)/);
  assert.match(css, /@keyframes hero-scroll-parallax[\s\S]*?translate3d\(0, 40vh, 0\)/);
  assert.match(css, /@keyframes hero-scroll-ambient[\s\S]*?opacity: 0\.35/);
  assert.match(discover, /hero-scroll-scope/);
  assert.match(discover, /hero-scroll-source/);
  assert.match(subscriptions, /hero-scroll-scope/);
  assert.match(subscriptions, /hero-scroll-source/);
  assert.match(immersiveHero, /hero-scroll-copy/);
  assert.match(immersiveHero, /hero-scroll-fade/);
  assert.match(immersiveHero, /hero-scroll-parallax/);
  assert.match(immersiveHero, /hero-scroll-ambient/);
  // 支持滚动驱动动画时不再往祖先写继承的 --hero-scroll（避免整页每帧重算样式）
  assert.match(immersiveHero, /CSS\.supports\("animation-timeline", "scroll\(\)"\)/);
});

test("发现页不再把同一张剧照固定铺满整窗，滚动后保留整页海报色渐变氛围底", () => {
  assert.doesNotMatch(discover, /useHeroWindowBackdrop/);
  assert.doesNotMatch(discover, /windowed=\{immersive\}/);
  assert.doesNotMatch(discover, /useHeroEdgeGradient/);
  assert.doesNotMatch(discover, /hero-blur-backdrop/);
  assert.match(discover, /useHeroAmbientGradient/);
  assert.match(
    discover,
    /const ambientBackground = useHeroAmbientGradient\(\s*!isMobile && ambient \? heroSrc \?\? undefined : undefined,\s*heroFrameEl,\s*"center",\s*\);/,
  );
  assert.match(
    discover,
    /<HeroAmbientBackdrop\s+color=\{ambient && isMobile \? tint : null\}\s+ambientBackground=\{ambientBackground\}\s+ambientImage=\{!isMobile && ambient \? heroSrc \?\? undefined : undefined\}/,
  );
  assert.match(discover, /heroFrameRef=\{setHeroFrameEl\}/);
  assert.match(discover, /rootRef=\{heroFrameRef\}/);
  // 发现页 Hero 启用同速滚动与多段渐隐遮罩；订阅首页不传该开关，保持原视差行为。
  assert.match(discover, /scrollTogether/);
  assert.match(immersiveHero, /scrollTogether\?: boolean/);
  assert.match(immersiveHero, /scrollTogether\s*\?\s*""\s*:/);
  assert.match(immersiveHero, /hero-image-fade/);
  assert.doesNotMatch(immersiveHero, /hero-blur-layer/);
  assert.match(subscriptions, /useHeroWindowBackdrop/);
  assert.match(subscriptions, /windowed=\{immersive\}/);
});

test("桌面剧照铺满当前窗口高度，底部渐隐边缘落在窗口下沿", () => {
  // 发现页与两个详情页的桌面 Hero 都按当前窗口高度铺满，遮罩 100% 正好落在窗口下沿；
  // 手机端保留各自原有的比例/高度，不受影响。
  assert.match(
    discover,
    /const SILVER_DISCOVER_HERO_HEIGHT =\s*"h-\[100dvh\] md:mt-3\.5 md:h-\[calc\(100dvh-0\.875rem\)\] md:rounded-t-2xl max-md:aspect-\[3\/4\] max-md:h-auto max-md:max-h-\[74svh\] max-md:min-h-\[440px\]"/,
  );
  assert.doesNotMatch(discover, /aspect-\[21\/9\]/);
  // 发现页详情仍保留桌面剧照层；媒体库详情改为豆瓣海报布局，不再有该层
  assert.match(
    mediaDetail,
    /detail-hero-layer pointer-events-none absolute left-\[var\(--immersive-inset,0px\)\] right-0 top-3\.5 z-0 h-\[calc\(100dvh-0\.875rem\)\] overflow-hidden rounded-t-2xl/,
  );
  assert.doesNotMatch(mediaDetail, /detail-hero-layer[^"]*inset-x-0/);
  assert.doesNotMatch(mediaDetail, /max-h-\[70vh\]/);
  assert.doesNotMatch(libraryDetail, /detail-hero-layer/);
  for (const source of [mediaDetail, libraryDetail]) {
    // 返回键/顶栏与侧栏顶部对齐保持相对位置
    assert.match(source, /<PageNav[\s\S]*?className="md:pt-3\.5 md:-mb-3\.5"/);
  }
  // 发现页 Hero 顶部同样与侧栏顶部对齐，页内标题随图片一起下移
  assert.match(discover, /top-3\.5 pl-\[calc\(var\(--immersive-inset,0px\)\+1\.5rem\)\] pt-5/);
  // 滚动内容统一裁在顶部圆角边界内：滚动时不会越过圆角露到上方留白
  assert.match(discover, /!cinema && immersiveHero \? "immersive-scroll-clip" : ""/);
  for (const source of [mediaDetail, libraryDetail]) {
    assert.match(source, /detail-ambient--immersive immersive-scroll-clip/);
  }
  assert.match(
    css,
    /@media\s*\(min-width:\s*768px\)\s*\{[\s\S]*?\.immersive-scroll-clip\s*\{\s*clip-path:\s*inset\(0\.875rem 0 0 var\(--immersive-inset, 0px\) round 1rem 1rem 0 0\);/,
  );
  // 发现页 Hero 也不再伸到侧栏底下：不再用 HeroBleed 抵掉内容区左内边距
  assert.doesNotMatch(discover, /HeroBleed/);
  assert.match(discover, /max-w-\[36rem\][^"]*pl-6/);
  assert.match(immersiveHero, /scrollTogether \? "" : "pl-\[var\(--immersive-inset,0px\)\]"/);
});

test("氛围底按大图底边与三块区域取色生成海报色多层渐变，不再是整张糊图或纯色", () => {
  assert.match(immersiveHero, /ambientBackground\?: string \| null/);
  assert.match(immersiveHero, /ambientImage\?: string \| null/);
  assert.doesNotMatch(immersiveHero, /backdropSrc/);
  assert.doesNotMatch(immersiveHero, /hero-ambient-photo/);
  assert.match(immersiveHero, /ambientLayers/);
  assert.match(immersiveHero, /style=\{\{ background, animation: "immersive-hero-ambient-in 0\.5s ease-in-out both" \}\}/);
  // Stitch 优化稿：海报同源柔焦镜像延展（翻转放大、重模糊压暗、下半部渐隐）
  assert.match(immersiveHero, /mirrorLayers/);
  assert.match(immersiveHero, /scale-125 -scale-y-125 object-cover object-center opacity-\[0\.85\] blur-\[68px\] saturate-150 brightness-\[0\.46\]/);
  // 镜像层从顶边平缓渐显，不在视口中段硬切出渐显起点（滚动时会产生横向重影带）
  assert.match(immersiveHero, /transparent_0%,rgba\(0,0,0,0\.45\)_40%,rgba\(0,0,0,0\.9\)_100%/);
  assert.doesNotMatch(immersiveHero, /transparent_50%/);
  // 暗部渐变色带：叠一层细颗粒抖动
  assert.match(immersiveHero, /hero-ambient-dither/);
  assert.match(css, /\.hero-ambient-dither\s*\{[\s\S]*?feTurbulence[\s\S]*?mix-blend-mode:\s*overlay/);
  assert.doesNotMatch(immersiveHero, /baseGradient|baseColor/);
});

test("桌面详情页氛围底复用豆瓣海报模糊配方，不再合成海报色渐变", () => {
  assert.match(mediaDetail, /import \{ AmbientBackdrop \} from "@\/components\/ambient-backdrop"/);
  assert.doesNotMatch(mediaDetail, /useHeroAmbientGradient/);
  assert.doesNotMatch(mediaDetail, /HeroAmbientBackdrop/);
  assert.doesNotMatch(mediaDetail, /desktopAmbient/);
  assert.doesNotMatch(mediaDetail, /desktopHeroEl/);
  assert.match(
    mediaDetail,
    /<AmbientBackdrop src=\{desktopHeroSrc \|\| undefined\} className="-z-10" \/>/,
  );
  // 与豆瓣详情页同一套：小海报/剧照重模糊成色场 + 三档黑罩，无合成渐变、无 dither
  assert.match(
    ambientBackdrop,
    /className="size-full scale-125 object-cover opacity-70 blur-\[64px\] saturate-150"/,
  );
  assert.match(
    ambientBackdrop,
    /rgba\(0,0,0,0\.38\)_0%,rgba\(0,0,0,0\.52\)_45%,rgba\(0,0,0,0\.78\)_100%/,
  );
  assert.match(ambientBackdrop, /immersive-hero-ambient-in 0\.5s ease-in-out both/);
  assert.doesNotMatch(css, /hero-ambient-photo/);
  assert.doesNotMatch(css, /hero-ambient-drift/);
});

test("海报色渐变氛围底从大图露出区域取色，生成径向光晕 + 纵向底色渐变", () => {
  const gradient = readFileSync(new URL("../lib/hero-ambient-gradient.ts", import.meta.url), "utf8");
  assert.match(gradient, /ambientGradientFromPixels/);
  assert.match(gradient, /radial-gradient\(\$\{ellipse\}/);
  assert.match(gradient, /linear-gradient\(180deg/);
  assert.match(gradient, /ellipse 85% 58% at 78% 48%/);
  assert.match(gradient, /ellipse 75% 55% at 18% 72%/);
  assert.match(gradient, /ellipse 90% 52% at 62% 96%/);
  assert.match(gradient, /GLOW_MID_VALUE_RATIO/);
  assert.match(gradient, /visibleRect\(width, height, containerAspect, anchor\)/);
  assert.match(gradient, /withImageWidth\(url, SAMPLE_WIDTH\)/);
  assert.match(gradient, /new ResizeObserver\(/);
  // 尺寸连续变化（侧栏展开 / 拖窗口）先防抖，等稳定后再重算一次渐变
  assert.match(gradient, /setTimeout\([\s\S]*?160\)/);
});

test("桌面沉浸详情页改为随滚动的剧照渐隐 + 整屏模糊氛围底，不再设置固定整窗背景", () => {
  // 详情页氛围底已改为豆瓣式整屏糊图（见上一条），不再用合成渐变
  assert.doesNotMatch(mediaDetail, /useHeroAmbientGradient/);
  assert.doesNotMatch(mediaDetail, /desktopAmbient/);
  assert.doesNotMatch(mediaDetail, /HeroAmbientBackdrop/);
  assert.match(
    mediaDetail,
    /<AmbientBackdrop src=\{desktopHeroSrc \|\| undefined\} className="-z-10" \/>/,
  );
  assert.doesNotMatch(mediaDetail, /useHeroEdgeGradient/);
  assert.doesNotMatch(mediaDetail, /useHeroAmbientColor/);
  assert.doesNotMatch(mediaDetail, /useHeroScrollVar/);
  assert.doesNotMatch(mediaDetail, /ref=\{rootRef\}/);
  assert.match(mediaDetail, /useDetailAmbientScroll\(scrollRef,\s*hasItem && !immersiveFrame\)/);
  assert.doesNotMatch(mediaDetail, /desktopHeroEl/);
  assert.match(mediaDetail, /hero-image-fade absolute inset-0/);
  assert.doesNotMatch(mediaDetail, /hero-blur-layer/);
  // Hero 底部压暗收轻，避免先变黑再露出氛围底、在接缝处出现一条暗带
  assert.match(mediaDetail, /transparent_45%,rgba\(0,0,0,0\.18\)_100%/);
  // 桌面银玻璃不设置固定覆盖层；手机与 Netflix 保留原链路（手机仍用纯色底）。
  assert.match(mediaDetail, /if \(!immersiveFrame && immersiveUrl\) setOverrideBackdrop\(immersiveUrl\)/);
  assert.match(mediaDetail, /useHeroEdgeColor\(panelHero \? mobileHeroSrc : undefined, heroEl\)/);
});

test("媒体库详情改用豆瓣式海报模糊背景，不再设置整窗剧照覆盖层", () => {
  assert.match(libraryDetail, /detail-ambient--poster-blur/);
  assert.match(libraryDetail, /scale-125 object-cover opacity-70 blur-\[64px\] saturate-150/);
  assert.match(libraryDetail, /bg-\[linear-gradient\(180deg,rgba\(0,0,0,0\.38\)_0%,rgba\(0,0,0,0\.52\)_45%,rgba\(0,0,0,0\.78\)_100%\)\]/);
  assert.doesNotMatch(libraryDetail, /useHeroAmbientGradient/);
  assert.doesNotMatch(libraryDetail, /HeroAmbientBackdrop/);
  assert.doesNotMatch(libraryDetail, /useHeroEdgeColor/);
  assert.doesNotMatch(libraryDetail, /useBackdrop/);
  assert.doesNotMatch(libraryDetail, /useDetailAmbientScroll/);
});
