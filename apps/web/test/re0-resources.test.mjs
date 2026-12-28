import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";
import React from "react";
import * as jsx from "react/jsx-runtime";
import { renderToStaticMarkup } from "react-dom/server";
import ts from "typescript";
import { appTranslator } from "../lib/i18n/translate.ts";

function dependenciesFor(locale, overrides = {}) {
  const t = appTranslator(locale);
  return {
    "react/jsx-runtime": jsx,
    "next-intl": { useLocale: () => locale, useTranslations: () => t },
    "@/components/icons": {
      GlobeIcon: () => null,
      SearchIcon: () => null,
      XIcon: () => null,
    },
    "@/components/torrent-download-button": {
      DownloadButton: ({ hit, className }) =>
        hit.download_url
          ? React.createElement(
              "button",
              { type: "button", className, "data-download": hit.torrent_id },
              t("search.download.idle"),
            )
          : null,
    },
    "@/components/cloud-import-dialog": { CloudImportButton: () => null },
    "@/components/feedback": { useToast: () => ({ error: () => {}, success: () => {} }) },
    "@/lib/api/sites": { resolveSiteDownload: async () => ({ url: "", extra: null }) },
    "@/lib/format": { formatBytes: (bytes) => `${bytes} B` },
    "@/lib/time": { formatRelativeTime: () => "2026-12-27" },
    "@/lib/api/nanshare": {
      getNanShareStatus: async () => ({ enabled: true, configured: true, account_name: "HDHive" }),
      searchRe0: async () => ({ account_name: "HDHive", resources: [] }),
    },
    "@/lib/api/pansou": {
      getPanSouStatus: async () => ({ enabled: false, configured: false, cloud_types: [] }),
      searchPanSou: async () => ({ keyword: "", total: 0, resources: [] }),
    },
    "@/lib/api/search": {
      streamSearchTorrents: async () => {},
    },
    "@/lib/session": { useSession: () => ({ session: { role: "member" } }) },
    "@/lib/api/libraries": {
      listLibraries: async () => [],
      importLibraryShare: async () => ({ job_id: "j1", created: true, library_id: 1 }),
    },
    "@/lib/api/storage-accounts": { listStorageAccounts: async () => [] },
    "@/components/modal": {
      Modal: ({ children }) => React.createElement("div", { "data-modal": "true" }, children),
    },
    ...overrides,
  };
}

function load(locale, values = [], overrides = {}) {
  const exports = {};
  let stateIndex = 0;
  const dependencies = {
    ...dependenciesFor(locale, overrides),
    react: {
      ...React,
      useState: (initial) => [stateIndex < values.length ? values[stateIndex++] : initial, () => {}],
      useEffect: () => {},
    },
  };
  const source = readFileSync(new URL("../components/re0-resources.tsx", import.meta.url), "utf8");
  vm.runInNewContext(
    ts.transpileModule(source, {
      compilerOptions: { module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX },
    }).outputText,
    { exports, require: (name) => dependencies[name] ?? {}, AbortController },
  );
  return exports;
}

/** 可运行 useEffect 的极简挂载器：渲染 → 执行副作用 → 等待异步 setState → 再渲染。 */
function mountWithEffects(locale, overrides = {}) {
  const exports = {};
  const states = [];
  const setters = [];
  const effectDeps = [];
  let cursor = 0;
  let effectCursor = 0;
  let pendingEffects = [];
  const dependencies = {
    ...dependenciesFor(locale, overrides),
    react: {
      ...React,
      useState: (initial) => {
        const index = cursor++;
        if (!(index in states)) {
          states[index] = typeof initial === "function" ? initial() : initial;
        }
        if (!setters[index]) {
          setters[index] = (value) => {
            states[index] = typeof value === "function" ? value(states[index]) : value;
          };
        }
        return [states[index], setters[index]];
      },
      useEffect: (effect, deps) => {
        const index = effectCursor++;
        const previous = effectDeps[index];
        const changed =
          !previous ||
          !deps ||
          previous.length !== deps.length ||
          deps.some((value, i) => value !== previous[i]);
        if (changed) {
          effectDeps[index] = deps;
          pendingEffects.push(effect);
        }
      },
    },
  };
  const source = readFileSync(new URL("../components/re0-resources.tsx", import.meta.url), "utf8");
  vm.runInNewContext(
    ts.transpileModule(source, {
      compilerOptions: { module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX },
    }).outputText,
    { exports, require: (name) => dependencies[name] ?? {}, AbortController },
  );
  const render = (props) => {
    cursor = 0;
    effectCursor = 0;
    pendingEffects = [];
    const html = renderToStaticMarkup(React.createElement(exports.Re0Resources, props));
    return html;
  };
  const runEffects = async () => {
    for (const effect of pendingEffects) effect();
    await new Promise((resolve) => setTimeout(resolve, 0));
  };
  return { render, runEffects };
}

test("Re0 resources group by netdisk with stable order and fallback labels", () => {
  const { groupRe0Resources } = load("zh-Hans");
  const resources = [
    { key: "q1", title: "夸克 1", pan_type: "quark", pan_label: "夸克" },
    { key: "115-1", title: "115 1", pan_type: "115", pan_label: "115" },
    { key: "aliyun", title: "阿里 1", pan_type: "aliyun", pan_label: "阿里云盘" },
    { key: "q2", title: "夸克 2", pan_type: "quark", pan_label: "夸克" },
    { key: "other", title: "无盘" },
    { key: "gy", title: "光鸭 1", pan_type: "guangya", pan_label: "光鸭" },
    { key: "ty", title: "天翼 1", pan_type: "cloud189" },
  ];
  const groups = JSON.parse(
    JSON.stringify(groupRe0Resources(resources, "其他网盘")),
  );
  assert.deepEqual(
    groups.map((group) => [group.key, group.type, group.label, group.resources.map((item) => item.key)]),
    [
      ["type:115", "115", "115", ["115-1"]],
      ["type:quark", "quark", "夸克", ["q1", "q2"]],
      ["type:cloud189", "cloud189", "天翼", ["ty"]],
      ["type:guangya", "guangya", "光鸭", ["gy"]],
      ["type:aliyun", "aliyun", "阿里云盘", ["aliyun"]],
      ["other", "", "其他网盘", ["other"]],
    ],
  );
});

test("resource-site results group by site in backend order and skip empty sites", () => {
  const { groupSiteResources } = load("zh-Hans");
  const items = [
    { site_id: "uhdc", site_name: "UHDC", torrent_id: "u1", title: "UHDC 1" },
    { site_id: "btbtla", site_name: "BT影视", torrent_id: "b1", title: "BT 1" },
    { site_id: "uhdc", site_name: "UHDC", torrent_id: "u2", title: "UHDC 2" },
    { site_id: "uhdc", site_name: "UHDC", torrent_id: "q1", title: "UHDC 夸克 1", pan_type: "quark", pan_label: "夸克" },
  ];
  const statuses = [
    { site_id: "btbtla", site_name: "BT影视", count: 1, error: null, elapsed_ms: 1 },
    { site_id: "empty", site_name: "空站点", count: 0, error: null, elapsed_ms: 1 },
    { site_id: "uhdc", site_name: "UHDC", count: 3, error: null, elapsed_ms: 1 },
  ];
  const groups = JSON.parse(JSON.stringify(groupSiteResources(items, statuses)));
  assert.deepEqual(
    groups.map((group) => [group.key, group.label, group.panType ?? null, group.resources.map((item) => item.torrent_id)]),
    [
      ["site:btbtla", "BT影视", null, ["b1"]],
      ["site:uhdc", "UHDC", null, ["u1", "u2"]],
      ["site:uhdc:type:quark", "UHDC" + "夸克", "quark", ["q1"]],
    ],
  );
});

test("Re0 resource panel switches netdisk tabs and localizes fallback", () => {
  const resources = [
    { key: "q1", title: "夸克资源", name: "夸克云盘 4K REMUX 资源", pan_type: "quark", pan_label: "夸克", is_unlocked: true, unlocked_users_count: "2.3万" },
    {
      key: "115-1",
      title: "115 资源",
      name: "115 云盘 4K 原盘资源",
      pan_type: "115",
      pan_label: "115",
      unlock_points: 3,
      unlocked_users_count: 128,
      validate_status: "valid",
      video_resolution: ["4K", "REMUX"],
      resource_sources: ["Blu-ray"],
      subtitle_type: "内封",
      subtitle_language: ["中字"],
    },
    { key: "ed2k-1", title: "ED2K 资源", name: "ED2K 资源标题", pan_type: "ed2k", pan_label: "ED2K" },
    { key: "unknown", title: "未知盘资源", name: "阿里云盘资源标题", pan_type: "aliyun", pan_label: "阿里云盘" },
    { key: "other", title: "无盘资源" },
  ];
  const zh = load("zh-Hans", ["ready", resources]);
  const html = renderToStaticMarkup(
    React.createElement(zh.Re0Resources, { tmdbId: 1368337, mediaType: "movie" }),
  );
  assert.match(html, />资源<\/h2>/);
  assert.doesNotMatch(html, /来自内置资源站点|HDHive/);
  assert.match(html, /mt-1\.5 flex flex-wrap items-center gap-2/);
  assert.match(html, /role="tablist"/);
  assert.equal((html.match(/role="tab"/g) ?? []).length, 5);
  assert.match(html, /aria-selected="true"[^>]*><img[^>]*src="\/pan-icons\/115\.png"[^>]*>115<span[^>]*>1<\/span>/);
  assert.match(html, /aria-selected="false"[^>]*><img[^>]*src="\/pan-icons\/quark\.png"[^>]*>夸克<span[^>]*>1<\/span>/);
  assert.match(html, /aria-selected="false"[^>]*><svg[^>]*>.*?<\/svg>ED2K<span[^>]*>1<\/span>/);
  assert.match(html, /aria-selected="false"[^>]*>阿里云盘<span[^>]*>1<\/span>/);
  assert.match(html, /aria-selected="false"[^>]*>其他网盘<span[^>]*>1<\/span>/);
  assert.ok(html.indexOf(">115<span") < html.indexOf(">夸克<span"));
  assert.ok(html.indexOf(">夸克<span") < html.indexOf(">ED2K<span"));
  assert.ok(html.indexOf(">ED2K<span") < html.indexOf(">阿里云盘<span"));
  assert.ok(html.indexOf(">阿里云盘<span") < html.indexOf(">其他网盘<span"));
  assert.match(html, /115 云盘 4K 原盘资源/);
  assert.doesNotMatch(html, />115 资源</);
  assert.match(html, /资源有效/);
  assert.match(html, /3 积分/);
  assert.match(html, /解锁人数 128/);
  assert.doesNotMatch(html, /夸克云盘 4K REMUX 资源/);
  for (const label of ["4K", "REMUX", "Blu-ray", "内封", "中字"]) {
    assert.match(html, new RegExp(`>${label}<`));
  }
  assert.match(html, /rounded-md bg-white\/\[0\.05\] px-2 py-0\.5 text-sub/);

  const quark = load("zh-Hans", ["ready", resources, "disabled", [], [], "type:quark"]);
  const quarkHtml = renderToStaticMarkup(
    React.createElement(quark.Re0Resources, { tmdbId: 1368337, mediaType: "movie" }),
  );
  assert.match(quarkHtml, /aria-selected="true"[^>]*><img[^>]*src="\/pan-icons\/quark\.png"[^>]*>夸克<span[^>]*>1<\/span>/);
  assert.match(quarkHtml, /夸克云盘 4K REMUX 资源/);
  assert.doesNotMatch(quarkHtml, />夸克资源</);
  assert.match(quarkHtml, /已解锁/);
  assert.match(quarkHtml, /解锁人数 2\.3万/);
  assert.doesNotMatch(quarkHtml, /115 云盘 4K 原盘资源/);

  const en = load("en", ["ready", [{ key: "other", title: "Other resource" }]]);
  const enHtml = renderToStaticMarkup(
    React.createElement(en.Re0Resources, { tmdbId: 1368337, mediaType: "movie" }),
  );
  assert.match(enHtml, />Resources<\/h2>/);
  assert.match(enHtml, /aria-selected="true"[^>]*>Other storage<span[^>]*>1<\/span>/);
  assert.match(enHtml, /Other resource/);
  assert.doesNotMatch(enHtml, /[\u3400-\u9fff]/);
});

test("resource panel shows resource-site tabs alongside Re0 netdisk tabs", () => {
  const panResources = [
    { key: "q1", name: "夸克资源", pan_type: "quark", pan_label: "夸克" },
  ];
  const siteItems = [
    {
      site_id: "uhdc",
      site_name: "UHDC",
      torrent_id: "1-1",
      title: "流浪地球2 4K",
      subtitle: "2023 · 科幻",
      size: "12 GB",
      size_bytes: 0,
      seeders: 0,
      leechers: 0,
      snatched: 0,
      free: true,
      upload_time: "2026-12-26T10:00:00Z",
      detail_url: "https://www.uhdc.top/resource/detail?id=1-1",
      download_url: "https://www.uhdc.top/resource/detail?id=1-1",
      attrs: { site_labels: ["WebDL", "4K", "HEVC", "特效字幕"] },
    },
    {
      site_id: "btbtla",
      site_name: "BT影视",
      torrent_id: "2-2",
      title: "流浪地球2 1080p",
      subtitle: "BT影片标题",
      size: "8 GB",
      size_bytes: 0,
      seeders: 12,
      leechers: 0,
      snatched: 0,
      free: false,
      upload_time: null,
      detail_url: "https://www.btbtla.com/detail/2.html",
      download_url: "https://www.btbtla.com/tdown/2.html",
      attrs: { site_labels: ["4K", "WEB-DL", "HEVC"] },
    },
    {
      site_id: "uhdc",
      site_name: "UHDC",
      torrent_id: "1-2",
      title: "流浪地球2 REMUX",
      subtitle: "",
      size: "60 GB",
      size_bytes: 0,
      seeders: 0,
      leechers: 0,
      snatched: 0,
      free: false,
      upload_time: null,
      detail_url: "https://www.uhdc.top/resource/detail?id=1-2",
      download_url: "https://www.uhdc.top/resource/detail?id=1-2",
    },
  ];
  const siteStatuses = [
    { site_id: "btbtla", site_name: "BT影视", count: 1, error: null, elapsed_ms: 10 },
    { site_id: "uhdc", site_name: "UHDC", count: 2, error: null, elapsed_ms: 20 },
  ];
  const zh = load("zh-Hans", [
    "ready",
    panResources,
    "ready",
    siteItems,
    siteStatuses,
    "site:uhdc",
  ]);
  const html = renderToStaticMarkup(
    React.createElement(zh.Re0Resources, {
      tmdbId: 1368337,
      mediaType: "movie",
      keyword: "流浪地球2",
      canSearch: true,
    }),
  );
  assert.equal((html.match(/role="tab"/g) ?? []).length, 3);
  assert.ok(html.indexOf(">夸克<span") < html.indexOf(">BT影视<span"));
  assert.ok(html.indexOf(">BT影视<span") < html.indexOf(">UHDC<span"));
  assert.match(html, /aria-selected="false"[^>]*><img[^>]*src="\/site-icons\/btbtla\.png"[^>]*>BT影视<span[^>]*>1<\/span>/);
  assert.match(html, /aria-selected="true"[^>]*><img[^>]*src="\/site-icons\/uhdc\.png"[^>]*>UHDC<span[^>]*>2<\/span>/);
  assert.match(html, /流浪地球2 4K/);
  assert.match(html, /流浪地球2 REMUX/);
  assert.doesNotMatch(html, /流浪地球2 1080p/);
  assert.doesNotMatch(html, />夸克资源</);
  assert.match(html, /data-download="1-1"/);
  assert.match(html, /12 GB/);
  assert.match(html, /免费/);
  for (const label of ["WebDL", "4K", "HEVC", "特效字幕"]) {
    assert.match(html, new RegExp(`>${label}<`));
  }

  const bt = load("zh-Hans", [
    "ready",
    panResources,
    "ready",
    siteItems,
    siteStatuses,
    "site:btbtla",
  ]);
  const btHtml = renderToStaticMarkup(
    React.createElement(bt.Re0Resources, {
      tmdbId: 1368337,
      mediaType: "movie",
      keyword: "流浪地球2",
      canSearch: true,
    }),
  );
  assert.match(btHtml, /流浪地球2 1080p/);
  assert.doesNotMatch(btHtml, /BT影片标题/);
  for (const label of ["4K", "WEB-DL", "HEVC"]) {
    assert.match(btHtml, new RegExp(`>${label}<`));
  }
});

test("resource panel filters active tab resources from the search box", () => {
  const panResources = [
    { key: "q1", name: "夸克 REMUX 4K", pan_type: "quark", pan_label: "夸克", is_unlocked: true },
    { key: "q2", name: "夸克 1080p", pan_type: "quark", pan_label: "夸克", is_unlocked: true },
    { key: "115-1", name: "115 REMUX", pan_type: "115", pan_label: "115", is_unlocked: true },
  ];
  const filtered = load("zh-Hans", [
    "ready",
    panResources,
    "disabled",
    [],
    [],
    "type:quark",
    "disabled",
    [],
    "remux",
  ]);
  const filteredHtml = renderToStaticMarkup(
    React.createElement(filtered.Re0Resources, { tmdbId: 1368337, mediaType: "movie" }),
  );
  assert.match(filteredHtml, /type="search"/);
  assert.match(filteredHtml, /placeholder="搜索当前标签页的资源…"/);
  assert.match(filteredHtml, /aria-label="搜索当前标签页的资源"/);
  assert.match(filteredHtml, /aria-label="清除搜索"/);
  assert.ok(filteredHtml.indexOf('role="tablist"') < filteredHtml.indexOf('type="search"'));
  assert.ok(filteredHtml.indexOf('type="search"') < filteredHtml.indexOf('role="tabpanel"'));
  assert.match(filteredHtml, /夸克 REMUX 4K/);
  assert.doesNotMatch(filteredHtml, /夸克 1080p/);

  const empty = load("zh-Hans", [
    "ready",
    panResources,
    "disabled",
    [],
    [],
    "type:quark",
    "disabled",
    [],
    "不存在",
  ]);
  const emptyHtml = renderToStaticMarkup(
    React.createElement(empty.Re0Resources, { tmdbId: 1368337, mediaType: "movie" }),
  );
  assert.match(emptyHtml, /没有匹配的资源/);
  assert.doesNotMatch(emptyHtml, /夸克 REMUX 4K/);

  const siteItems = [
    {
      site_id: "btbtla",
      site_name: "BT影视",
      torrent_id: "b1",
      title: "流浪地球2 4K HEVC",
      subtitle: "流浪地球2",
      size: "8 GB",
      size_bytes: 0,
      seeders: 1,
      leechers: 0,
      snatched: 0,
      free: false,
      upload_time: null,
      detail_url: null,
      download_url: null,
      attrs: { site_labels: ["4K", "HEVC"] },
    },
    {
      site_id: "btbtla",
      site_name: "BT影视",
      torrent_id: "b2",
      title: "流浪地球2 1080p",
      subtitle: "流浪地球2",
      size: "4 GB",
      size_bytes: 0,
      seeders: 1,
      leechers: 0,
      snatched: 0,
      free: false,
      upload_time: null,
      detail_url: null,
      download_url: null,
      attrs: { site_labels: ["1080p"] },
    },
  ];
  const statuses = [
    { site_id: "btbtla", site_name: "BT影视", count: 2, error: null, elapsed_ms: 1 },
  ];
  const siteFiltered = load("zh-Hans", [
    "disabled",
    [],
    "ready",
    siteItems,
    statuses,
    "site:btbtla",
    "disabled",
    [],
    "hevc",
  ]);
  const siteHtml = renderToStaticMarkup(
    React.createElement(siteFiltered.Re0Resources, {
      tmdbId: 1368337,
      mediaType: "movie",
      keyword: "流浪地球2",
      canSearch: true,
    }),
  );
  assert.match(siteHtml, /流浪地球2 4K HEVC/);
  assert.doesNotMatch(siteHtml, /流浪地球2 1080p/);
  assert.doesNotMatch(siteHtml, />流浪地球2</);

  const pansouResources = [
    {
      key: "q1",
      title: "夸克资源一",
      pan_type: "quark",
      pan_label: "夸克",
      url: "https://pan.quark.cn/s/1",
      tags: ["HDR"],
      source: "t.me/demo",
    },
    {
      key: "q2",
      title: "夸克资源二",
      pan_type: "quark",
      pan_label: "夸克",
      url: "https://pan.quark.cn/s/2",
      source: "t.me/other",
    },
  ];
  const ps = load("zh-Hans", [
    "disabled",
    [],
    "disabled",
    [],
    [],
    "pansou:type:quark",
    "ready",
    pansouResources,
    "hdr",
  ]);
  const psHtml = renderToStaticMarkup(
    React.createElement(ps.Re0Resources, {
      tmdbId: 1368337,
      mediaType: "movie",
      keyword: "流浪地球2",
      canSearch: true,
    }),
  );
  assert.match(psHtml, /夸克资源一/);
  assert.doesNotMatch(psHtml, /夸克资源二/);
});

test("resource panel quick filter tags match aggregate aliases and combine with AND", () => {
  const siteItems = [
    { site_id: "uhdc", site_name: "UHDC", torrent_id: "a", title: "影片A 2160p HDR 60FPS 杜比", detail_url: null, download_url: null },
    { site_id: "uhdc", site_name: "UHDC", torrent_id: "b", title: "影片B 4K SDR", detail_url: null, download_url: null },
    { site_id: "uhdc", site_name: "UHDC", torrent_id: "c", title: "影片C 1080p DV 高码", detail_url: null, download_url: null },
    { site_id: "uhdc", site_name: "UHDC", torrent_id: "d", title: "影片D 2160p DoVi 60FPS", detail_url: null, download_url: null },
    { site_id: "uhdc", site_name: "UHDC", torrent_id: "e", title: "影片E 1080p SDR", detail_url: null, download_url: null },
  ];
  const statuses = [{ site_id: "uhdc", site_name: "UHDC", count: 5, error: null, elapsed_ms: 1 }];
  const renderWithQuery = (query, selectedTags = []) => {
    const loaded = load("zh-Hans", [
      "disabled", [], "ready", siteItems, statuses, "site:uhdc", "disabled", [], query, selectedTags,
    ]);
    return renderToStaticMarkup(
      React.createElement(loaded.Re0Resources, {
        tmdbId: 1368337,
        mediaType: "movie",
        keyword: "影片",
        canSearch: true,
      }),
    );
  };

  const all = renderWithQuery("");
  for (const label of ["4K", "60FPS", "SDR", "HDR", "杜比", "高码"]) {
    assert.match(all, new RegExp(`<button[^>]*aria-pressed="false"[^>]*>${label}</button>`));
  }
  assert.ok(all.indexOf('type="search"') < all.indexOf('role="group"'));
  assert.ok(all.indexOf('role="group"') < all.indexOf('role="tabpanel"'));
  assert.match(all, /aria-label="快捷筛选"/);

  const uhd = renderWithQuery("4K");
  assert.match(uhd, /影片A 2160p HDR 60FPS 杜比/);
  assert.match(uhd, /影片B 4K SDR/);
  assert.match(uhd, /影片D 2160p DoVi 60FPS/);
  assert.doesNotMatch(uhd, /影片C/);
  assert.doesNotMatch(uhd, /影片E/);
  assert.match(uhd, /<button[^>]*aria-pressed="true"[^>]*>4K<\/button>/);

  const dolby = renderWithQuery("杜比");
  assert.match(dolby, /影片A/);
  assert.match(dolby, /影片C/);
  assert.match(dolby, /影片D/);
  assert.doesNotMatch(dolby, /影片B/);
  assert.doesNotMatch(dolby, /影片E/);

  const combined = renderWithQuery("4K 60FPS");
  assert.match(combined, /影片A 2160p HDR 60FPS 杜比/);
  assert.match(combined, /影片D 2160p DoVi 60FPS/);
  assert.doesNotMatch(combined, /影片B/);
  assert.doesNotMatch(combined, /影片C/);
  assert.doesNotMatch(combined, /影片E/);

  const highBitrate = renderWithQuery("高码");
  assert.match(highBitrate, /影片C 1080p DV 高码/);
  assert.doesNotMatch(highBitrate, /影片A/);

  const selected = renderWithQuery("", ["uhd", "hdr"]);
  const searchBox = selected.match(/<label class="flex min-h-9[^>]*>.*?<\/label>/);
  assert.ok(searchBox, "未找到资源搜索框");
  assert.match(searchBox[0], />4K<\/span>.*>HDR<\/span>.*<input/);
  assert.match(searchBox[0], /::-webkit-search-cancel-button\]:hidden/);
  assert.equal((selected.match(/aria-label="清除搜索"/g) ?? []).length, 1);
  assert.match(selected, /<button[^>]*aria-pressed="true"[^>]*>4K<\/button>/);
  assert.match(selected, /<button[^>]*aria-pressed="true"[^>]*>HDR<\/button>/);
  assert.match(selected, /影片A 2160p HDR 60FPS 杜比/);
  assert.doesNotMatch(selected, /影片B/);
  assert.doesNotMatch(selected, /影片D/);
});

test("resource panel auto-searches built-in sites on mount without search history", async () => {
  const calls = [];
  const item = {
    site_id: "uhdc",
    site_name: "UHDC",
    torrent_id: "1-517527",
    title: "流浪地球2 4K",
    subtitle: "",
    category: "movie",
    size: "12 GB",
    size_bytes: 0,
    seeders: 0,
    leechers: 0,
    snatched: 0,
    upload_time: null,
    free: true,
    detail_url: "https://www.uhdc.top/resource/detail?id=1-517527",
    download_url: "https://www.uhdc.top/resource/detail?id=1-517527",
    attrs: null,
  };
  const mounted = mountWithEffects("zh-Hans", {
    "@/lib/api/nanshare": {
      getNanShareStatus: async () => ({ enabled: false, configured: false, account_name: "" }),
      searchRe0: async () => ({ account_name: "", resources: [] }),
    },
    "@/lib/api/search": {
      streamSearchTorrents: async (params, onEvent) => {
        calls.push(params);
        onEvent({
          type: "start",
          data: {
            keyword: params.keyword,
            also_keywords: null,
            label: null,
            categories: ["movie"],
            page: 1,
            sites: [{ site_id: "uhdc", site_name: "UHDC" }],
          },
        });
        onEvent({
          type: "site_result",
          data: { site_id: "uhdc", site_name: "UHDC", count: 1, elapsed_ms: 5, items: [item] },
        });
        onEvent({
          type: "done",
          data: {
            total: 1,
            elapsed_ms: 5,
            sites: [{ site_id: "uhdc", site_name: "UHDC", count: 1, error: null, elapsed_ms: 5 }],
          },
        });
      },
    },
  });
  const props = {
    tmdbId: 1368337,
    mediaType: "movie",
    keyword: "流浪地球2",
    also: ["The Wandering Earth II"],
    canSearch: true,
  };
  mounted.render(props);
  await mounted.runEffects();
  const html = mounted.render(props);
  assert.equal(calls.length, 1);
  assert.deepEqual(JSON.parse(JSON.stringify(calls[0])), {
    keyword: "流浪地球2",
    also: ["The Wandering Earth II"],
    scope: {
      label: null,
      categories: ["movie"],
      siteIds: [],
      posterMode: false,
      skipHistory: true,
    },
    includePan: true,
  });
  assert.match(html, />资源<\/h2>/);
  assert.match(html, /aria-selected="true"[^>]*><img[^>]*src="\/site-icons\/uhdc\.png"[^>]*>UHDC<span[^>]*>1<\/span>/);
  assert.match(html, /流浪地球2 4K/);
});

test("resource panel streams site tabs as each site returns", async () => {
  let releaseSecond;
  const secondGate = new Promise((resolve) => {
    releaseSecond = resolve;
  });
  const firstItem = {
    site_id: "uhdc",
    site_name: "UHDC",
    torrent_id: "1-1",
    title: "UHDC 磁力 4K",
    subtitle: "",
    size: "12 GB",
    size_bytes: 0,
    seeders: 0,
    leechers: 0,
    snatched: 0,
    free: false,
    upload_time: null,
    detail_url: "https://www.uhdc.top/resource/detail?id=1-1",
    download_url: "https://www.uhdc.top/resource/detail?id=1-1",
    attrs: null,
  };
  const quarkItem = {
    ...firstItem,
    site_id: "uhdc",
    site_name: "UHDC",
    pan_type: "quark",
    pan_label: "夸克",
    torrent_id: "2-1",
    title: "夸克云盘 4K",
    size: "",
    detail_url: "https://www.uhdc.top/resource/detail?id=2-1",
    download_url: null,
  };
  const secondItem = {
    ...firstItem,
    site_id: "btbtla",
    site_name: "BT影视",
    torrent_id: "3-1",
    title: "BT 1080p",
    detail_url: "https://www.btbtla.com/detail/3.html",
    download_url: "https://www.btbtla.com/tdown/3.html",
  };
  const sites = [
    { site_id: "btbtla", site_name: "BT影视" },
    { site_id: "uhdc", site_name: "UHDC" },
  ];
  const mounted = mountWithEffects("zh-Hans", {
    "@/lib/api/nanshare": {
      getNanShareStatus: async () => ({ enabled: false, configured: false, account_name: "" }),
      searchRe0: async () => ({ account_name: "", resources: [] }),
    },
    "@/lib/api/search": {
      streamSearchTorrents: async (_params, onEvent) => {
        onEvent({
          type: "start",
          data: { keyword: "流浪地球", also_keywords: null, label: null, categories: ["movie"], page: 1, sites },
        });
        onEvent({
          type: "site_result",
          data: { site_id: "uhdc", site_name: "UHDC", count: 2, elapsed_ms: 5, items: [firstItem, quarkItem] },
        });
        await secondGate;
        onEvent({
          type: "site_result",
          data: { site_id: "btbtla", site_name: "BT影视", count: 1, elapsed_ms: 20, items: [secondItem] },
        });
        onEvent({
          type: "done",
          data: {
            total: 3,
            elapsed_ms: 20,
            sites: [
              { site_id: "btbtla", site_name: "BT影视", count: 1, error: null, elapsed_ms: 20 },
              { site_id: "uhdc", site_name: "UHDC", count: 2, error: null, elapsed_ms: 5 },
            ],
          },
        });
      },
    },
  });
  const props = { tmdbId: 1368337, mediaType: "movie", keyword: "流浪地球", canSearch: true };
  mounted.render(props);
  await mounted.runEffects();
  const partial = mounted.render(props);
  assert.equal((partial.match(/role="tab"/g) ?? []).length, 2);
  assert.match(partial, /UHDC<span[^>]*>1<\/span>/);
  assert.ok(partial.includes("UHDC" + "夸克<span"));
  assert.match(partial, /UHDC 磁力 4K/);
  assert.doesNotMatch(partial, /BT 1080p/);

  releaseSecond();
  await new Promise((resolve) => setTimeout(resolve, 0));
  const finished = mounted.render(props);
  assert.equal((finished.match(/role="tab"/g) ?? []).length, 3);
  // Arrival order keeps already-shown tabs in place; later sites append instead of prepending.
  assert.ok(finished.indexOf("UHDC<span") < finished.indexOf("UHDC" + "夸克<span"));
  assert.ok(finished.indexOf("UHDC" + "夸克<span") < finished.indexOf("BT影视<span"));
  assert.match(finished, /aria-selected="true"[^>]*><img[^>]*src="\/site-icons\/uhdc\.png"[^>]*>UHDC<span[^>]*>1<\/span>/);
  assert.match(finished, /UHDC 磁力 4K/);
});

test("UHDC quark row renders a separate tab with open-link action and no download", async () => {
  const quarkItem = {
    site_id: "uhdc",
    site_name: "UHDC",
    pan_type: "quark",
    pan_label: "夸克",
    torrent_id: "2-1",
    title: "夸克云盘 4K",
    subtitle: "",
    size: "",
    size_bytes: 0,
    seeders: 0,
    leechers: 0,
    snatched: 0,
    free: false,
    upload_time: null,
    detail_url: "https://www.uhdc.top/resource/detail?id=2-1",
    download_url: null,
    attrs: null,
  };
  const mounted = mountWithEffects("zh-Hans", {
    "@/lib/api/nanshare": {
      getNanShareStatus: async () => ({ enabled: false, configured: false, account_name: "" }),
      searchRe0: async () => ({ account_name: "", resources: [] }),
    },
    "@/lib/api/search": {
      streamSearchTorrents: async (_params, onEvent) => {
        onEvent({
          type: "start",
          data: {
            keyword: "流浪地球",
            also_keywords: null,
            label: null,
            categories: ["movie"],
            page: 1,
            sites: [{ site_id: "uhdc", site_name: "UHDC" }],
          },
        });
        onEvent({
          type: "site_result",
          data: { site_id: "uhdc", site_name: "UHDC", count: 1, elapsed_ms: 3, items: [quarkItem] },
        });
        onEvent({
          type: "done",
          data: {
            total: 1,
            elapsed_ms: 3,
            sites: [{ site_id: "uhdc", site_name: "UHDC", count: 1, error: null, elapsed_ms: 3 }],
          },
        });
      },
    },
  });
  const props = { tmdbId: 1368337, mediaType: "movie", keyword: "流浪地球", canSearch: true };
  mounted.render(props);
  await mounted.runEffects();
  const html = mounted.render(props);
  assert.ok(html.includes("UHDC" + "夸克<span"));
  assert.match(html, /aria-selected="true"[^>]*><img[^>]*src="\/pan-icons\/quark\.png"[^>]*>UHDC/);
  assert.match(html, /打开夸克链接/);
  assert.doesNotMatch(html, /data-download="2-1"/);
  assert.match(html, /夸克云盘 4K/);
});


test("Re0 quark resource row exposes cloud import with resolver fields", () => {
  const resources = [
    {
      key: "q1",
      slug: "reo-slug-1",
      source: "hdhive",
      name: "夸克云盘资源",
      pan_type: "quark",
      pan_label: "夸克",
      links: ["https://example.com/unused"],
    },
  ];
  const zh = load("zh-Hans", ["ready", resources], {
    "@/lib/session": { useSession: () => ({ session: { role: "admin" } }) },
    "@/components/cloud-import-dialog": {
      CloudImportButton: ({ source, label, className }) =>
        React.createElement(
          "button",
          {
            type: "button",
            className,
            "data-cloud-import": "re0",
            "data-slug": source.nanshare_slug,
            "data-source": source.nanshare_source,
            "data-pan": source.pan_type,
            "data-links": JSON.stringify(source.nanshare_links ?? []),
          },
          label,
        ),
    },
  });
  const html = renderToStaticMarkup(
    React.createElement(zh.Re0Resources, { tmdbId: 1368337, mediaType: "movie" }),
  );
  assert.match(html, /data-cloud-import="re0"/);
  assert.match(html, /data-slug="reo-slug-1"/);
  assert.match(html, /data-source="hdhive"/);
  assert.match(html, /data-pan="quark"/);
  assert.match(html, /data-links="\[&quot;https:\/\/example\.com\/unused&quot;\]"/);
  assert.match(html, />添加到媒体库<\/button>/);
});

test("PanSou quark row exposes cloud import with share URL and password", async () => {
  const mounted = mountWithEffects("zh-Hans", {
    "@/components/cloud-import-dialog": {
      CloudImportButton: ({ source, label, keyword, tmdbId }) =>
        React.createElement(
          "button",
          {
            type: "button",
            "data-cloud-import": "pansou",
            "data-share-url": source.share_url,
            "data-password": source.share_password,
            "data-keyword": keyword,
            "data-tmdb": tmdbId,
          },
          label,
        ),
    },
    "@/lib/api/nanshare": {
      getNanShareStatus: async () => ({ enabled: false, configured: false, account_name: "" }),
      searchRe0: async () => ({ account_name: "", resources: [] }),
    },
    "@/lib/api/pansou": {
      getPanSouStatus: async () => ({ enabled: true, configured: true, cloud_types: ["quark"] }),
      searchPanSou: async (keyword) => ({
        keyword,
        total: 1,
        resources: [
          {
            key: "quark:u1",
            title: "流浪地球2 4K 夸克",
            pan_type: "quark",
            pan_label: "夸克",
            url: "https://pan.quark.cn/s/pansou123",
            password: "ps99",
            source: "t.me/demo",
          },
        ],
      }),
    },
    "@/lib/api/search": {
      streamSearchTorrents: async (_params, onEvent) => {
        onEvent({ type: "done", data: { total: 0, elapsed_ms: 1, sites: [] } });
      },
    },
  });
  const props = { tmdbId: 1368337, mediaType: "movie", keyword: "流浪地球2", canSearch: true };
  mounted.render(props);
  await mounted.runEffects();
  const html = mounted.render(props);
  assert.match(html, /data-cloud-import="pansou"/);
  assert.match(html, /data-share-url="https:\/\/pan\.quark\.cn\/s\/pansou123"/);
  assert.match(html, /data-password="ps99"/);
  assert.match(html, /data-keyword="流浪地球2"/);
  assert.match(html, /data-tmdb="1368337"/);
});

test("UHDC quark row exposes cloud import with site detail URL", async () => {
  const quarkItem = {
    site_id: "uhdc",
    site_name: "UHDC",
    pan_type: "quark",
    pan_label: "夸克",
    torrent_id: "2-1",
    title: "夸克云盘 4K",
    subtitle: "",
    size: "",
    size_bytes: 0,
    seeders: 0,
    leechers: 0,
    snatched: 0,
    free: false,
    upload_time: null,
    detail_url: "https://www.uhdc.top/resource/detail?id=2-1",
    download_url: null,
    attrs: null,
  };
  const mounted = mountWithEffects("zh-Hans", {
    "@/components/cloud-import-dialog": {
      CloudImportButton: ({ source, label }) =>
        React.createElement(
          "button",
          {
            type: "button",
            "data-cloud-import": "site",
            "data-site": source.site_id,
            "data-detail": source.detail_url,
            "data-pan": source.pan_type,
          },
          label,
        ),
    },
    "@/lib/api/nanshare": {
      getNanShareStatus: async () => ({ enabled: false, configured: false, account_name: "" }),
      searchRe0: async () => ({ account_name: "", resources: [] }),
    },
    "@/lib/api/search": {
      streamSearchTorrents: async (_params, onEvent) => {
        onEvent({
          type: "start",
          data: {
            keyword: "流浪地球",
            also_keywords: null,
            label: null,
            categories: ["movie"],
            page: 1,
            sites: [{ site_id: "uhdc", site_name: "UHDC" }],
          },
        });
        onEvent({
          type: "site_result",
          data: { site_id: "uhdc", site_name: "UHDC", count: 1, elapsed_ms: 3, items: [quarkItem] },
        });
        onEvent({
          type: "done",
          data: {
            total: 1,
            elapsed_ms: 3,
            sites: [{ site_id: "uhdc", site_name: "UHDC", count: 1, error: null, elapsed_ms: 3 }],
          },
        });
      },
    },
  });
  const props = { tmdbId: 1368337, mediaType: "movie", keyword: "流浪地球", canSearch: true };
  mounted.render(props);
  await mounted.runEffects();
  const html = mounted.render(props);
  assert.match(html, /data-cloud-import="site"/);
  assert.match(html, /data-site="uhdc"/);
  assert.match(html, /data-detail="https:\/\/www\.uhdc\.top\/resource\/detail\?id=2-1"/);
  assert.match(html, /data-pan="quark"/);
});

test("Re0 115 resource row exposes the add-to-library action for admins", () => {
  const resources = [
    { key: "115-1", name: "115 云盘 4K 原盘资源", pan_type: "115", pan_label: "115", is_unlocked: false, unlock_points: 3 },
    { key: "q1", name: "夸克云盘资源", pan_type: "quark", pan_label: "夸克" },
  ];
  const zh = load("zh-Hans", ["ready", resources], {
    "@/lib/session": { useSession: () => ({ session: { role: "admin" } }) },
  });
  const html = renderToStaticMarkup(
    React.createElement(zh.Re0Resources, { tmdbId: 1368337, mediaType: "movie" }),
  );
  assert.equal((html.match(/添加到媒体库/g) ?? []).length, 1);
  assert.match(html, /115 云盘 4K 原盘资源/);
});

test("resource-site rows use the add-to-library action style and label", () => {
  const siteItems = [
    {
      site_id: "btbtla",
      site_name: "BT影视",
      torrent_id: "2-2",
      title: "流浪地球2 1080p",
      subtitle: "",
      size: "8 GB",
      size_bytes: 0,
      seeders: 12,
      leechers: 0,
      snatched: 0,
      free: false,
      upload_time: null,
      detail_url: "https://www.btbtla.com/detail/2.html",
      download_url: "https://www.btbtla.com/tdown/2.html",
    },
  ];
  const zh = load(
    "zh-Hans",
    [
      "ready",
      [],
      "ready",
      siteItems,
      [{ site_id: "btbtla", site_name: "BT影视", count: 1, error: null, elapsed_ms: 10 }],
      "site:btbtla",
    ],
    {
      "@/components/cloud-import-dialog": {
        CloudImportButton: ({ className, label, source }) =>
          source.download_url
            ? React.createElement(
                "button",
                { type: "button", className, "data-cloud-import": source.torrent_id },
                label,
              )
            : null,
      },
    },
  );
  const html = renderToStaticMarkup(
    React.createElement(zh.Re0Resources, {
      tmdbId: 1368337,
      mediaType: "movie",
      keyword: "流浪地球2",
      canSearch: true,
    }),
  );
  assert.match(
    html,
    /class="btn-accent flex h-7 items-center rounded-full px-3 text-caption font-medium"[^>]*>添加到媒体库<\/button>/,
  );
  assert.doesNotMatch(html, /云端入库/);
});

test("PanSou results group by netdisk with stable order and localized labels", () => {
  const { groupPanSouResources } = load("zh-Hans");
  const resources = [
    { key: "b1", title: "百度网盘", pan_type: "baidu", pan_label: "百度网盘" },
    { key: "q1", title: "夸克 1", pan_type: "quark", pan_label: "夸克" },
    { key: "115-1", title: "115 1", pan_type: "115", pan_label: "115" },
    { key: "q2", title: "夸克 2", pan_type: "quark", pan_label: "夸克" },
    { key: "ty", title: "天翼", pan_type: "tianyi", pan_label: "天翼云盘" },
  ];
  const groups = JSON.parse(
    JSON.stringify(
      groupPanSouResources(
        resources,
        (type, fallback) =>
          ({
            "115": "115",
            quark: "夸克",
            baidu: "百度网盘",
            tianyi: "天翼云盘",
          })[type] ?? fallback,
        "盘搜",
      ),
    ),
  );
  assert.deepEqual(
    groups.map((group) => [group.key, group.type, group.label, group.resources.map((item) => item.key)]),
    [
      ["pansou:type:115", "115", "盘搜 · 115", ["115-1"]],
      ["pansou:type:quark", "quark", "盘搜 · 夸克", ["q1", "q2"]],
      ["pansou:type:tianyi", "tianyi", "盘搜 · 天翼云盘", ["ty"]],
      ["pansou:type:baidu", "baidu", "盘搜 · 百度网盘", ["b1"]],
    ],
  );
});

test("resource panel searches PanSou and renders grouped cloud links with password and source", async () => {
  const searches = [];
  const mounted = mountWithEffects("zh-Hans", {
    "@/lib/api/nanshare": {
      getNanShareStatus: async () => ({ enabled: false, configured: false, account_name: "" }),
      searchRe0: async () => ({ account_name: "", resources: [] }),
    },
    "@/lib/api/pansou": {
      getPanSouStatus: async () => ({ enabled: true, configured: true, cloud_types: ["quark", "tianyi"] }),
      searchPanSou: async (keyword) => {
        searches.push(keyword);
        return {
          keyword,
          total: 2,
          resources: [
            {
              key: "quark:u1",
              title: "流浪地球2 4K 夸克",
              pan_type: "quark",
              pan_label: "夸克",
              url: "https://pan.quark.cn/s/abc",
              links: ["https://pan.quark.cn/s/abc"],
              password: "1234",
              source: "t.me/demo",
              publish_time: "2026-12-20",
              tags: ["4K", "HDR"],
            },
            {
              key: "tianyi:u2",
              title: "流浪地球2 天翼",
              pan_type: "tianyi",
              pan_label: "天翼云盘",
              url: "https://cloud.189.cn/web/share?code=abc",
              source: "t.me/ty",
            },
            {
              key: "bad:u3",
              title: "不安全链接",
              pan_type: "baidu",
              url: "javascript:alert(1)",
            },
          ],
        };
      },
    },
    "@/lib/api/search": {
      streamSearchTorrents: async (_params, onEvent) => {
        onEvent({
          type: "done",
          data: { total: 0, elapsed_ms: 1, sites: [] },
        });
      },
    },
  });
  const props = { tmdbId: 1368337, mediaType: "movie", keyword: "流浪地球2", canSearch: true };
  mounted.render(props);
  await mounted.runEffects();
  const html = mounted.render(props);
  assert.deepEqual(JSON.parse(JSON.stringify(searches)), ["流浪地球2"]);
  assert.equal((html.match(/role="tab"/g) ?? []).length, 3);
  assert.match(html, /aria-selected="true"[^>]*><img[^>]*src="\/pan-icons\/quark\.png"[^>]*>盘搜 · 夸克<span[^>]*>1<\/span>/);
  assert.match(html, /aria-selected="false"[^>]*><img[^>]*src="\/pan-icons\/cloud189\.png"[^>]*>盘搜 · 天翼云盘<span[^>]*>1<\/span>/);
  assert.match(html, /aria-selected="false"[^>]*>盘搜 · 百度网盘<span[^>]*>1<\/span>/);
  assert.ok(html.indexOf(">盘搜 · 夸克<span") < html.indexOf(">盘搜 · 天翼云盘<span"));
  assert.ok(html.indexOf(">盘搜 · 天翼云盘<span") < html.indexOf(">盘搜 · 百度网盘<span"));
  assert.match(html, /流浪地球2 4K 夸克/);
  assert.match(html, /href="https:\/\/pan\.quark\.cn\/s\/abc"/);
  assert.match(html, /打开网盘链接/);
  assert.match(html, /提取码：1234/);
  assert.match(html, /t\.me\/demo/);
  assert.match(html, /2026-12-20/);
  for (const tag of ["4K", "HDR"]) {
    assert.match(html, new RegExp(`>${tag}<`));
  }
  assert.doesNotMatch(html, /流浪地球2 天翼/);
  assert.doesNotMatch(html, /javascript:alert/);

  const tianyi = mountWithEffects("zh-Hans", {
    "@/lib/api/nanshare": {
      getNanShareStatus: async () => ({ enabled: false, configured: false, account_name: "" }),
      searchRe0: async () => ({ account_name: "", resources: [] }),
    },
    "@/lib/api/pansou": {
      getPanSouStatus: async () => ({ enabled: true, configured: true, cloud_types: ["tianyi"] }),
      searchPanSou: async (keyword) => ({
        keyword,
        total: 1,
        resources: [
          {
            key: "tianyi:u2",
            title: "流浪地球2 天翼",
            pan_type: "tianyi",
            pan_label: "天翼云盘",
            url: "https://cloud.189.cn/web/share?code=abc",
            source: "t.me/ty",
          },
        ],
      }),
    },
    "@/lib/api/search": {
      streamSearchTorrents: async (_params, onEvent) => {
        onEvent({ type: "done", data: { total: 0, elapsed_ms: 1, sites: [] } });
      },
    },
  });
  tianyi.render(props);
  await tianyi.runEffects();
  const tianyiHtml = tianyi.render(props);
  assert.match(tianyiHtml, /aria-selected="true"[^>]*><img[^>]*src="\/pan-icons\/cloud189\.png"[^>]*>盘搜 · 天翼云盘<span[^>]*>1<\/span>/);
  assert.match(tianyiHtml, /流浪地球2 天翼/);
  assert.match(tianyiHtml, /href="https:\/\/cloud\.189\.cn\/web\/share\?code=abc"/);
  assert.match(tianyiHtml, /t\.me\/ty/);
  assert.doesNotMatch(tianyiHtml, /提取码：/);
});

test("resource panel localizes PanSou cloud labels in English", async () => {
  const mounted = mountWithEffects("en", {
    "@/lib/api/nanshare": {
      getNanShareStatus: async () => ({ enabled: false, configured: false, account_name: "" }),
      searchRe0: async () => ({ account_name: "", resources: [] }),
    },
    "@/lib/api/pansou": {
      getPanSouStatus: async () => ({ enabled: true, configured: true, cloud_types: ["quark"] }),
      searchPanSou: async (keyword) => ({
        keyword,
        total: 1,
        resources: [
          {
            key: "quark:u1",
            title: "The Wandering Earth II 4K",
            pan_type: "quark",
            pan_label: "夸克",
            url: "https://pan.quark.cn/s/abc",
            password: "1234",
            source: "t.me/demo",
          },
        ],
      }),
    },
    "@/lib/api/search": {
      streamSearchTorrents: async (_params, onEvent) => {
        onEvent({ type: "done", data: { total: 0, elapsed_ms: 1, sites: [] } });
      },
    },
  });
  const props = { tmdbId: 1368337, mediaType: "movie", keyword: "The Wandering Earth II", canSearch: true };
  mounted.render(props);
  await mounted.runEffects();
  const html = mounted.render(props);
  assert.match(html, /PanSou · Quark<span[^>]*>1<\/span>/);
  assert.match(html, /Open share link/);
  assert.match(html, /Code: 1234/);
  assert.match(html, /The Wandering Earth II 4K/);
  assert.doesNotMatch(html, /[\u3400-\u9fff]/);
});

test("Re0 share-files extra fields derive 115 share links", () => {
  const { shareLinksFromRe0Files } = load("zh-Hans");
  const links = shareLinksFromRe0Files([
    { extra: { share_code: "swfc8dh3h0m", receive_code: "zc39" } },
    { extra: { share_code: "swfc8dh3h0m", receive_code: "zc39" } },
    { extra: { share_code: "swabc" } },
    { extra: {} },
  ]);
  assert.deepEqual(Array.from(links), [
    "https://115.com/s/swfc8dh3h0m?password=zc39",
    "https://115.com/s/swabc",
  ]);
});
