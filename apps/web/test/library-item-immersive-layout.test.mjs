import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const libraryDetail = readFileSync(
  new URL("../components/library-item-detail-view.tsx", import.meta.url),
  "utf8",
);
const mediaDetail = readFileSync(
  new URL("../components/media-detail-view.tsx", import.meta.url),
  "utf8",
);
const appShell = readFileSync(new URL("../components/app-shell.tsx", import.meta.url), "utf8");
const css = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");
const externalPlayer = readFileSync(
  new URL("../components/external-player-menu.tsx", import.meta.url),
  "utf8",
);
const mediaTrackRows = readFileSync(
  new URL("../components/media-track-rows.tsx", import.meta.url),
  "utf8",
);
const zhMedia = JSON.parse(
  readFileSync(new URL("../locales/zh-Hans/media.json", import.meta.url), "utf8"),
);

test("媒体库条目详情页复用发现页详情的桌面沉浸外框，并采用豆瓣式海报布局", () => {
  // 媒体库条目详情与发现页详情共用桌面全出血沉浸外框，但内容排版按豆瓣影片
  // 详情页：左侧竖版海报 + 右侧标题/元信息/简介，整页用海报重模糊做氛围底，
  // 不再铺剧照 Hero 与剧照渐隐层。
  assert.match(libraryDetail, /DESKTOP_IMMERSIVE_FRAME/);
  assert.match(libraryDetail, /IMMERSIVE_INSET/);
  assert.doesNotMatch(libraryDetail, /useHeroScrollVar/);
  assert.match(libraryDetail, /const immersiveFrame = !cinema && !isMobile/);
  assert.match(libraryDetail, /detail-ambient--immersive/);
  assert.match(libraryDetail, /\[--content-inset:1\.5rem\]/);
  // 豆瓣式海报模糊背景与左侧海报栏
  assert.match(libraryDetail, /detail-ambient--poster-blur/);
  assert.match(libraryDetail, /const DETAIL_IMAGE_WIDTH_CLASS =\s*"w-\[calc\(148px\*16\/9\)\] shrink-0 max-md:w-\[calc\(104px\*16\/9\)\]"/);
  assert.match(libraryDetail, /min-w-0 flex-1/);
  // 不再使用剧照 Hero、页内剧照层与剧照氛围底
  assert.doesNotMatch(libraryDetail, /detail-hero-layer/);
  assert.doesNotMatch(libraryDetail, /hero-image-fade/);
  assert.doesNotMatch(libraryDetail, /HeroAmbientBackdrop/);
  assert.doesNotMatch(libraryDetail, /useHeroEdgeColor/);
  assert.doesNotMatch(libraryDetail, /useHeroAmbientGradient/);
  // 两个详情页的沉浸外框类必须一致，避免只改了一边。
  for (const snippet of ["md:h-[calc(100%+1.75rem)]"]) {
    assert.ok(libraryDetail.includes(snippet), `媒体库详情缺少 ${snippet}`);
    assert.ok(mediaDetail.includes(snippet), `发现详情缺少 ${snippet}`);
  }
});

test("媒体库条目详情页放大海报、缩小标题，类型标签移到演员下方", () => {
  assert.ok(
    libraryDetail.includes(
      'const DETAIL_IMAGE_WIDTH_CLASS =\n  "w-[calc(148px*16/9)] shrink-0 max-md:w-[calc(104px*16/9)]"',
    ),
  );
  assert.doesNotMatch(libraryDetail, /w-\[220px\] shrink-0 max-md:w-\[160px\] xl:w-\[240px\]/);
  assert.match(libraryDetail, /w-\[560px\] shrink-0 max-md:w-\[360px\] xl:w-\[640px\]/);
  assert.match(
    libraryDetail,
    /text-\[26px\] font-bold leading-\[1\.18\][^"]*max-md:text-\[20px\]/,
  );
  // 主海报去掉描边：半透明描边叠在图片占位底色上会呈现一圈黑边
  assert.doesNotMatch(libraryDetail, /w-full rounded-xl border border-white\/15 object-cover/);
  // 简介默认限制两行
  assert.match(libraryDetail, /text-white\/78 \$\{\s*expanded \? "" : "line-clamp-2"/);
  // 信息区设置 1440px 宽度上限；标签区与顶部信息区同宽
  assert.match(libraryDetail, /flex max-w-\[1440px\] items-start gap-6 pb-1 max-md:gap-4/);
  assert.doesNotMatch(libraryDetail, /max-w-7xl/);
  assert.doesNotMatch(libraryDetail, /max-w-5xl/);
  assert.match(libraryDetail, /<section className="max-w-\[1440px\]">/);
  assert.match(libraryDetail, /mt-5 max-md:mt-4/);
  // 播放 / 外部播放器 / 收藏 / 已看 按钮间距统一为 12px
  assert.match(libraryDetail, /<div className="flex flex-wrap items-center gap-3">/);
  assert.match(libraryDetail, /<div className="flex items-center gap-3">/);
  // 播放进度在按钮行下方，不再挤到按钮右侧；观看信息跟在进度条后面
  const buttonRowIndex = libraryDetail.indexOf('<div className="flex flex-wrap items-center gap-3">');
  const progressIndex = libraryDetail.indexOf('role="progressbar"');
  assert.ok(buttonRowIndex > 0 && progressIndex > buttonRowIndex);
  assert.match(libraryDetail, /<div className="mt-2\.5 mb-1\.5 flex min-w-0 items-center gap-3 max-md:w-full">/);
  const progressBlock = libraryDetail.slice(progressIndex);
  assert.ok(progressBlock.indexOf("{progressText}</p>") > progressBlock.indexOf('role="progressbar"'));
  // 年份行不再用分隔点分隔
  assert.doesNotMatch(libraryDetail, /fact\.separated/);
  assert.doesNotMatch(libraryDetail, /\{itemFacts\.length > 0 && <span aria-hidden="true">·<\/span>\}/);
  assert.match(libraryDetail, /\{itemFacts\.map\(\(fact\) => \([\s\S]*?<span key=\{fact\}>\{fact\}<\/span>/);
  // 片长与分辨率、字幕按钮共用同一左缘：年份占标签列宽度（w-10 + gap-2）
  assert.match(libraryDetail, /const itemYear = detail\.year \? String\(detail\.year\) : null;/);
  assert.match(libraryDetail, /const itemFacts = \[\s*runtimeMinutes != null/);
  assert.match(
    libraryDetail,
    /<div className="tnum mt-3\.5 flex items-center gap-2 text-ui text-white\/80 max-md:mt-2 max-md:text-sub">[\s\S]*?<span className=\{`shrink-0 \$\{locale === "zh-Hans" \? "w-10" : "w-\[72px\]"\}`\}>\s*\{itemYear\}\s*<\/span>/,
  );
  // 系列 / 合集行与片长、分辨率、字幕按钮共用同一值列左缘
  assert.match(
    libraryDetail,
    /function MetaLinkRow\([\s\S]*?const widthClass = locale === "zh-Hans" \? "w-10" : "w-\[72px\]";[\s\S]*?flex items-baseline gap-2 text-ui leading-6 text-white\/72 max-md:text-sub[\s\S]*?\$\{labelClassName \?\? widthClass\}/,
  );
  // 展开全文按钮在第二行末尾，不再单独占一行
  assert.match(libraryDetail, /float-right mt-7 flex h-7 items-center gap-1 \[shape-outside:inset\(28px_0_0_0\)\]/);
  assert.match(libraryDetail, /\{!expanded && hasOverflow && \([\s\S]*?expandPlot/);
  // 发行日期信息在简介上方，标签列不强行限宽
  const releaseDateIndex = libraryDetail.indexOf('t("library.item.releaseDate")');
  const plotIndex = libraryDetail.indexOf("<ExpandablePlot text={itemPlot}");
  assert.ok(releaseDateIndex > 0 && plotIndex > releaseDateIndex);
  assert.match(libraryDetail, /labelClassName="whitespace-nowrap"/);
  // 进度条下方视觉留白对齐上方：紧跟的发行日期行同步收紧上边距
  assert.match(libraryDetail, /marginClassName=\{hasWatchProgress \? "mt-1\.5" : "mt-2"\}/);
  // 有发行日期时简介上间距与发行日期行一致（mt-2），不再用 mt-4 拉宽下间距
  assert.match(libraryDetail, /detail\.release_date \? "mt-2" : "mt-4"/);
  // 图片右侧的按钮与左上角返回键等高
  assert.match(libraryDetail, /media-cta inline-flex h-10 shrink-0/);
  assert.match(
    libraryDetail,
    /page-nav-btn inline-flex h-10 shrink-0 items-center justify-center gap-2 rounded-full[^"]*md:size-10 max-md:h-9 max-md:pointer-coarse:h-11/,
  );
  assert.match(externalPlayer, /inline-flex h-10 shrink-0 items-center justify-center gap-2 rounded-full/);
  assert.match(externalPlayer, /md:size-10 max-md:h-9 max-md:pointer-coarse:h-11/);
  assert.match(externalPlayer, /inline-flex h-10 shrink-0 items-center overflow-hidden rounded-full/);
  const castIndex = libraryDetail.indexOf("<CastRow");
  const tagsIndex = libraryDetail.indexOf("<ExpandableTags tags={meta.genres}");
  assert.ok(castIndex > 0 && tagsIndex > castIndex, "类型标签应渲染在演职员下方");
  const beforeCast = libraryDetail.slice(0, castIndex);
  assert.doesNotMatch(beforeCast, /meta\.genres/);
  // 「标签」标题、两行折叠与顶部信息区宽度对齐
  assert.match(libraryDetail, /t\("library\.item\.tags"\)/);
  assert.match(libraryDetail, /expanded \? "" : "line-clamp-2"/);
  assert.match(libraryDetail, /t\("library\.item\.expandTags"\)/);
});

test("媒体库条目详情信息区：年份行不显示分辨率，视频与音频同排，无字幕时隐藏字幕行", () => {
  // 年份行只保留年份/片长/评分/HDR，分辨率移到轨道区的「视频」规格
  assert.doesNotMatch(libraryDetail, /itemResolutions/);
  // 音频行改为纯音频信息（如 AAC 2.0），不再铺语言芯片
  assert.equal(zhMedia.tracks.audio, "音频");
  assert.equal(zhMedia.tracks.video, "视频");
  assert.match(mediaTrackRows, /<TrackSpec label=\{t\("media\.tracks\.video"\)\} value=\{videoResolution\} \/>/);
  assert.match(mediaTrackRows, /<TrackSpec label=\{t\("media\.tracks\.audio"\)\} value=\{audioSummary\} \/>/);
  assert.match(mediaTrackRows, /const audioSummary =/);
  assert.match(mediaTrackRows, /return \[codec, channelsLabel\(best, locale\)\]\.filter\(Boolean\)\.join\(" "\)/);
  // 未检测到字幕时不渲染字幕行
  assert.match(mediaTrackRows, /\{subtitleGroups\.length > 0 && \(/);
  // 字段名与对应值的间距收紧
  assert.match(mediaTrackRows, /function TrackSpec[\s\S]*?<div className="flex items-baseline gap-2">/);
  assert.match(mediaTrackRows, /<div className="flex items-baseline gap-2">\s*<span className=\{`shrink-0 text-sub text-\[var\(--text-faint\)\]/);
});

test("海报与分集卡宽度跟剧照墙剧照一致，卡片下方显示剧情简介", () => {
  // 海报与分集卡共用同一宽度：16:9 剧照高 148px / 手机 104px 反推宽度
  assert.match(libraryDetail, /const DETAIL_IMAGE_WIDTH_CLASS =\s*"w-\[calc\(148px\*16\/9\)\] shrink-0 max-md:w-\[calc\(104px\*16\/9\)\]"/);
  assert.match(libraryDetail, /landscapeImage\s*\?\s*"w-\[560px\][^"]*"\s*:\s*DETAIL_IMAGE_WIDTH_CLASS/);
  assert.match(libraryDetail, /group\/episode relative \[--episode-still-h:148px\] max-md:\[--episode-still-h:104px\] \$\{DETAIL_IMAGE_WIDTH_CLASS\}/);
  assert.match(libraryDetail, /\{episode\.overview && \(/);
  assert.match(libraryDetail, /line-clamp-2 text-caption leading-4/);
});

test("分集卡片栏翻页钮与悬停更多按钮使用统一毛玻璃，更多按钮位于剧照右下角", () => {
  const hScroller = readFileSync(new URL("../components/h-scroller.tsx", import.meta.url), "utf8");
  const externalPlayer = readFileSync(
    new URL("../components/external-player-menu.tsx", import.meta.url),
    "utf8",
  );
  // 分集卡片行的 HScroller 开启统一毛玻璃翻页钮
  assert.match(libraryDetail, /<HScroller glassArrows className="-mx-1 gap-3 px-1 pb-1 pt-1">/);
  assert.match(hScroller, /glass\s*\?\s*"page-nav-btn border border-white\/\[0\.22\] bg-white\/\[0\.18\] text-white shadow-none backdrop-blur-md backdrop-saturate-150 hover:bg-white\/\[0\.28\]"/);
  // 悬停更多按钮：相对剧照高度定位到右下角，材质同顶栏圆钮
  assert.match(
    externalPlayer,
    /touch-reveal page-nav-btn absolute right-1\.5 top-\[calc\(var\(--episode-still-h\)-1\.75rem-0\.375rem\)\] z-10 flex size-7 items-center justify-center rounded-full border border-white\/\[0\.22\] bg-white\/\[0\.18\] text-white opacity-0 shadow-none backdrop-blur-md backdrop-saturate-150/,
  );
});

test("媒体库条目详情在演员下方显示剧照墙，本地剧照优先", () => {
  assert.match(libraryDetail, /import \{ PhotoWall \} from "@\/components\/detail-photo-wall"/);
  assert.match(libraryDetail, /detail\?\.local_backdrops/);
  // 有本地剧照时不再请求 TMDB 剧照，整面墙只显示本地图
  assert.match(libraryDetail, /localStills\.length === 0 &&/);
  assert.match(libraryDetail, /const photoStills = localStills\.length > 0 \? localStills : stills/);
  assert.match(libraryDetail, /fetchDiscoveredTitleDetails\(stillsRef/);
  assert.match(libraryDetail, /<PhotoWall[\s\S]*?backdrops=\{photoStills\}[\s\S]*?heading=\{t\("media\.detail\.backdrops"\)\}/);
  const tagsIndex = libraryDetail.indexOf("<ExpandableTags tags={meta.genres} />");
  const stillsIndex = libraryDetail.indexOf("<PhotoWall");
  const relatedIndex = libraryDetail.indexOf("<LibraryRelatedRows");
  assert.ok(tagsIndex > 0 && stillsIndex > 0 && stillsIndex < tagsIndex && relatedIndex > tagsIndex);
  // 播放按钮左右内边距收紧（px-4）
  assert.match(libraryDetail, /rounded-full bg-white px-4 text-body/);
  assert.match(libraryDetail, /max-md:w-full max-md:px-4/);
});

test("媒体库条目详情页银玻璃顶栏与发现详情同用 PageNav，只保留返回键", () => {
  assert.match(libraryDetail, /<PageNav[\s\S]*?minimal/);
  assert.match(mediaDetail, /<PageNav[\s\S]*?minimal/);
  assert.doesNotMatch(libraryDetail, /revealAfter=\{titleEl\}/);
  assert.doesNotMatch(mediaDetail, /revealAfter=\{titleEl\}/);
  assert.doesNotMatch(libraryDetail, /setTitleEl/);
  assert.doesNotMatch(mediaDetail, /setTitleEl/);
  assert.match(libraryDetail, /className="detail-lead"/);
});

test("银玻璃桌面影片详情统一铺全局模糊蒙版（发现页与媒体库条目）", () => {
  // 沉浸外框依赖 .page-scrim 把全站背景剧照模糊后透出；媒体库条目详情此前
  // 走 isHome 免蒙版分支，大图直出会与发现页详情的「模糊氛围底」不一致。
  // 桌面详情把模糊烘到 body::before 上（避免滚动时全屏 backdrop-filter 重算），
  // 蒙版层只保留压暗，视觉上仍是同一层模糊蒙版。
  const condition = appShell.match(/const desktopDetailScrim =([\s\S]*?);/);
  assert.ok(condition, "未找到 app-shell 的桌面详情蒙版条件");
  assert.match(condition[1], /!cinema/);
  assert.match(condition[1], /!isMobile/);
  assert.match(condition[1], /pathname\.startsWith\("\/media\/"\)/);
  assert.match(condition[1], /\^\\\/library\\\/\\d\+\\\/item\\\/\\d\+/);
  assert.match(appShell, /\{\(!isHome \|\| desktopDetailScrim\) && \(/);
  assert.match(css, /html\.detail-preblur \.page-scrim\s*\{\s*backdrop-filter:\s*none;/);
  assert.match(
    css,
    /html\.detail-preblur body::before\s*\{[\s\S]*?filter:\s*blur\(var\(--scrim-blur, 13px\)\);/,
  );
});

test("桌面沉浸外框关闭滚动容器上的纯黑渐变板", () => {
  assert.match(
    css,
    /@media\s*\(min-width:\s*768px\)\s*\{\s*\.detail-ambient--immersive\s*\{\s*background-image:\s*none;/,
  );
});

test("发现详情页已入库卡片使用角标渐变里偏淡的翠绿色纯色背景，并排在订阅追踪按钮左侧", () => {
  assert.doesNotMatch(mediaDetail, /bg-emerald-400\/\[0\.08\]/);
  const cardMatch = mediaDetail.match(
    /libraryLinks\.length > 0 && \(\s*<div className="inline-flex[^"]*"/,
  );
  assert.ok(cardMatch, "未找到发现详情页已入库卡片");
  assert.match(cardMatch[0], /bg-emerald-500/);
  assert.doesNotMatch(cardMatch[0], /bg-green-500|bg-transparent|bg-emerald-950|bg-gradient-to-r/);
  const libraryIndex = mediaDetail.indexOf("libraryLinks.length > 0 && (");
  const subscribeIndex = mediaDetail.indexOf("showSubscribeButton && (sub ? (");
  assert.ok(libraryIndex > 0 && subscribeIndex > 0 && libraryIndex < subscribeIndex);
});
