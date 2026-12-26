import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";
import React from "react";
import * as jsx from "react/jsx-runtime";
import { renderToStaticMarkup } from "react-dom/server";
import ts from "typescript";
import { appTranslator } from "../lib/i18n/translate.ts";

function load(locale, values = []) {
  const exports = {};
  let stateIndex = 0;
  const dependencies = {
    "react/jsx-runtime": jsx,
    react: {
      ...React,
      useState: (initial) => [stateIndex < values.length ? values[stateIndex++] : initial, () => {}],
      useEffect: () => {},
    },
    "next-intl": { useTranslations: () => appTranslator(locale) },
    "@/lib/api/nanshare": {
      getNanShareStatus: async () => ({ enabled: true, configured: true, account_name: "HDHive" }),
      searchRe0: async () => ({ account_name: "HDHive", resources: [] }),
    },
  };
  const source = readFileSync(new URL("../components/re0-resources.tsx", import.meta.url), "utf8");
  vm.runInNewContext(
    ts.transpileModule(source, {
      compilerOptions: { module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX },
    }).outputText,
    { exports, require: (name) => dependencies[name] ?? {} },
  );
  return exports;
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

test("Re0 resource panel switches netdisk tabs and localizes fallback", () => {
  const resources = [
    { key: "q1", title: "夸克资源", name: "夸克云盘 4K REMUX 资源", pan_type: "quark", pan_label: "夸克", is_unlocked: true },
    { key: "115-1", title: "115 资源", name: "115 云盘 4K 原盘资源", pan_type: "115", pan_label: "115", unlock_points: 3, validate_status: "valid" },
    { key: "ed2k-1", title: "ED2K 资源", name: "ED2K 资源标题", pan_type: "ed2k", pan_label: "ED2K" },
    { key: "unknown", title: "未知盘资源", name: "阿里云盘资源标题", pan_type: "aliyun", pan_label: "阿里云盘" },
    { key: "other", title: "无盘资源" },
  ];
  const zh = load("zh-Hans", ["ready", "HDHive", resources]);
  const html = renderToStaticMarkup(
    React.createElement(zh.Re0Resources, { tmdbId: 1368337, mediaType: "movie" }),
  );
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
  assert.doesNotMatch(html, /夸克云盘 4K REMUX 资源/);

  const quark = load("zh-Hans", ["ready", "HDHive", resources, "type:quark"]);
  const quarkHtml = renderToStaticMarkup(
    React.createElement(quark.Re0Resources, { tmdbId: 1368337, mediaType: "movie" }),
  );
  assert.match(quarkHtml, /aria-selected="true"[^>]*><img[^>]*src="\/pan-icons\/quark\.png"[^>]*>夸克<span[^>]*>1<\/span>/);
  assert.match(quarkHtml, /夸克云盘 4K REMUX 资源/);
  assert.doesNotMatch(quarkHtml, />夸克资源</);
  assert.match(quarkHtml, /已解锁/);
  assert.doesNotMatch(quarkHtml, /115 云盘 4K 原盘资源/);

  const en = load("en", ["ready", "HDHive", [{ key: "other", title: "Other resource" }]]);
  const enHtml = renderToStaticMarkup(
    React.createElement(en.Re0Resources, { tmdbId: 1368337, mediaType: "movie" }),
  );
  assert.match(enHtml, /aria-selected="true"[^>]*>Other storage<span[^>]*>1<\/span>/);
  assert.match(enHtml, /Other resource/);
  assert.doesNotMatch(enHtml, /[\u3400-\u9fff]/);
});
