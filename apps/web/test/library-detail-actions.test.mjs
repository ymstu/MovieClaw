import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const source = readFileSync(
  new URL("../components/library-item-detail-view.tsx", import.meta.url),
  "utf8",
);

test("剧集详情页未预选分集时也显示操作按钮行，并作用在锚点集上", () => {
  // 默认不预选分集，但操作行回退到分集区同步的锚点集
  assert.match(source, /const actionSeriesEpisode = selectedSeriesEpisode \?\? anchorSeriesEpisode;/);
  assert.match(source, /onAnchorChange=\{handleAnchorEpisodeChange\}/);
  assert.match(source, /onAnchorChange\?: \(selection: SelectedEpisodeContext<F> \| null\) => void;/);
  // 按钮行按操作集（选中集或锚点集）的在位文件渲染，不再依赖手动选中分集
  assert.match(source, /const actionAvailableTrackFiles = actionTrackFiles\.filter/);
  assert.match(source, /\{actionAvailableTrackFiles\.length > 0 && \(/);
  assert.doesNotMatch(source, /\{availableTrackFiles\.length > 0 && \(isMovie \|\| selectedSeriesEpisode\)/);
  // 标题下的选中集文案与整剧简介仍只在手动选集后切换
  assert.match(source, /\{!isMovie && selectedSeriesEpisode && \(/);
  assert.match(source, /: \(selectedSeriesEpisode\?\.episode\.overview \?\? meta\?\.plot\);/);
});

test("未预选分集时横滚区落在锚点段并定位锚点卡片", () => {
  assert.match(source, /rowScrollTarget\.current = initialEpisodeFocus\(result, \{/);
  assert.match(source, /rangeContaining\(ranges, anchor\)/);
  assert.match(source, /const target = rowScrollTarget\.current;\n    if \(target == null\) return;/);
});
