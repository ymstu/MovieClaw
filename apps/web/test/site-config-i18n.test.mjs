import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";
import ts from "typescript";
import { appTranslator } from "../lib/i18n/translate.ts";
import { formatRelativeTime } from "../lib/time.ts";

const source = readFileSync(new URL("../components/site-config-section.tsx", import.meta.url), "utf8");

test("site counts use complete messages", () => {
  const en = appTranslator("en");
  const zh = appTranslator("zh-Hans");
  assert.equal(en("settings.sites.healthySummary", { count: 1 }), "1 site connected, working normally");
  assert.equal(en("settings.sites.healthySummary", { count: 2 }), "2 sites connected, all working normally");
  assert.equal(zh("settings.sites.healthySummary", { count: 1200 }), "已接入 1200 个站点，全部正常");
  assert.equal(en("settings.sites.description"), "Built-in public BT sites: enable/disable, availability checks and search categories");
});

test("sites subtitle reports healthy and failed built-in BT sites in the explicit locale", async () => {
  const React = await import("react");
  const jsx = await import("react/jsx-runtime");
  const { renderToStaticMarkup } = await import("react-dom/server");
  const exports = {};
  const dependencies = {
    react: React,
    "react/jsx-runtime": jsx,
    "next-intl": { useLocale: () => "en", useTranslations: () => appTranslator("en") },
    "@/lib/format": {},
    "@/lib/time": { formatRelativeTime },
    "@/lib/i18n/format": {},
    "@/lib/i18n/translate": { appTranslator },
  };
  vm.runInNewContext(
    ts.transpileModule(source, {
      compilerOptions: { module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX },
    }).outputText + "\nexports.SitesSectionSubtitle = SitesSectionSubtitle;",
    { exports, require: (name) => dependencies[name] ?? {}, Date },
  );
  const render = (sites) => renderToStaticMarkup(React.createElement(exports.SitesSectionSubtitle, { fallback: "fallback", sites }));
  assert.equal(render(null), "fallback");
  const healthy = render([{ site_id: "btbtla", enabled: true, status: "active" }]);
  assert.match(healthy, /1 site connected, working normally/);
  const failed = render([
    { site_id: "btbtla", enabled: true, status: "failed" },
    { site_id: "site-b", enabled: true, status: "active" },
  ]);
  assert.match(failed, /2 sites connected/);
  assert.match(failed, /1 needs attention/);
  assert.doesNotMatch(failed, /[\u3400-\u9fff]/);
});
