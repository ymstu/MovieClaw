import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const mediaDetail = readFileSync(
  new URL("../components/media-detail-view.tsx", import.meta.url),
  "utf8",
);
const libraryRelated = readFileSync(
  new URL("../components/library-related-rows.tsx", import.meta.url),
  "utf8",
);
const mediaRow = readFileSync(new URL("../components/media-row.tsx", import.meta.url), "utf8");
const posterCard = readFileSync(
  new URL("../components/poster-card.tsx", import.meta.url),
  "utf8",
);
const libraryDetail = readFileSync(
  new URL("../components/library-item-detail-view.tsx", import.meta.url),
  "utf8",
);
const libraryPage = readFileSync(
  new URL("../components/library-detail-view.tsx", import.meta.url),
  "utf8",
);
const castRow = readFileSync(new URL("../components/cast-row.tsx", import.meta.url), "utf8");
const pageNav = readFileSync(new URL("../components/page-nav.tsx", import.meta.url), "utf8");
const globalsCss = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");

test("详情页海报卡关闭黑色投影，避免氛围底上出现黑晕", () => {
  // 媒体库详情主海报去掉黑色投影
  assert.doesNotMatch(libraryDetail, /shadow-\[0_12px_32px_rgba\(0,0,0,0\.55\)\]/);
  // 媒体详情页：系列电影与相似推荐两行都关闭卡片投影
  assert.equal((mediaDetail.match(/noCardShadow/g) || []).length, 2);
  // 媒体库详情页：相似推荐与系列一行同样关闭（含缺片卡）
  assert.match(libraryRelated, /noCardShadow/);
  assert.match(libraryRelated, /noShadow/);
  // MediaRow 默认保留投影，仅详情页显式关闭；其余页面不受影响
  assert.match(mediaRow, /noCardShadow = false/);
  assert.match(mediaRow, /noShadow=\{noCardShadow\}/);
  // PosterCard 默认保留常驻与悬停投影；noShadow 同时去掉两者
  assert.match(posterCard, /noShadow = false/);
  assert.match(
    posterCard,
    /shadow-\[0_10px_28px_rgba\(0,0,0,0\.4\)\] group-hover\/card:shadow-\[0_22px_50px_rgba\(0,0,0,0\.6\)\]/,
  );
});

test("详情页剧照墙与演职员悬停时不再出现黑色投影", () => {
  assert.doesNotMatch(mediaDetail, /hover:shadow-\[0_16px_40px_rgba\(0,0,0,0\.55\)\]/);
  assert.doesNotMatch(castRow, /group-hover\/cast:shadow-\[0_16px_38px_rgba\(0,0,0,0\.5\)\]/);
  // 上浮与白色描边保留
  assert.match(mediaDetail, /hover:-translate-y-1 hover:ring-white\/30/);
  assert.match(castRow, /group-hover\/cast:-translate-y-1 group-hover\/cast:ring-white\/25/);
});

test("详情页文字不再叠黑色投影", () => {
  assert.match(
    globalsCss,
    /\.detail-ambient \.text-on-image,\s*\.discover-page \.text-on-image \{\s*text-shadow: none;/,
  );
  // 仅详情页/发现页关闭；其余页面的 text-on-image 投影保持不变
  assert.match(globalsCss, /\.text-on-image \{\s*text-shadow:/);
  assert.match(mediaDetail, /className=\{`detail-ambient /);
  assert.match(libraryDetail, /className=\{`detail-ambient /);
});

test("详情页滚动时不显示顶部渐变模糊雾层与返回键右侧标题", () => {
  assert.match(pageNav, /minimal\?: boolean/);
  assert.match(pageNav, /\{!minimal && \(/);
  assert.match(pageNav, /\{!minimal && !toolbar && \(/);
  assert.match(mediaDetail, /<PageNav[\s\S]*?minimal/);
  assert.match(libraryDetail, /<PageNav[\s\S]*?minimal/);
  // 单库页面同样只保留返回键与操作键，滚动不显示吸顶库名与雾层
  assert.match(libraryPage, /<PageNav[\s\S]*?minimal/);
});

test("详情页返回键渲染在滚动容器外，毛玻璃能采样整页氛围底", () => {
  for (const source of [mediaDetail, libraryDetail]) {
    const beforeScroll = source.slice(0, source.indexOf("ref={scrollRef}"));
    assert.match(beforeScroll, /<PageNav[\s\S]*?minimal/);
  }
});
