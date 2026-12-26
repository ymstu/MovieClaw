import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";
import React from "react";
import * as jsx from "react/jsx-runtime";
import { renderToStaticMarkup } from "react-dom/server";
import ts from "typescript";
import { appTranslator } from "../lib/i18n/translate.ts";
import { formatList } from "../lib/i18n/format.ts";
import * as display from "../lib/plugins-display.ts";

function load(name, locale, values = []) {
  const exports = {};
  let stateIndex = 0;
  const node = ({ children }) => React.createElement("div", null, children);
  const section = ({ title, description, children }) => React.createElement("section", null,
    React.createElement("h2", null, title), description, children);
  const dependencies = {
    "react/jsx-runtime": jsx,
    react: { ...React, useState: (initial) => [stateIndex < values.length ? values[stateIndex++] : initial, () => {}],
      useEffect: () => {}, useCallback: (fn) => fn, useRef: () => ({ current: null }) },
    "next-intl": { useLocale: () => locale, useTranslations: () => appTranslator(locale) },
    "next/link": { __esModule: true, default: ({ children }) => React.createElement("a", null, children) },
    "next/navigation": { useRouter: () => ({}) },
    "@/components/feedback": { useConfirm: () => () => {}, useToast: () => ({}) },
    "@/components/plugin-app-icon": { PluginAppIcon: () => null },
    "@/components/plugin-market": { PluginMarket: () => null },
    "@/components/plugin-packages-section": { PluginPackagesSection: () => null },
    "@/components/cloud-push-ui": {
      Banner: ({ title, action, children }) => React.createElement("div", null, title, action, children),
      ErrorBanner: node,
      StatusPill: ({ label }) => label,
      Toggle: ({ label, checked }) => React.createElement("input", { type: "checkbox", "aria-label": label, checked, readOnly: true }),
    },
    "@/components/settings-ui": { SettingsSection: section, SettingsList: node,
      SettingsRow: ({ label, description, children }) => React.createElement("div", null, label, description, children),
      SettingsMoreMenu: ({ label, items }) => React.createElement("div", null, label, items.map((item) => item.label).join("|")),
      SettingsTabs: ({ tabs }) => tabs.map((tab) => React.createElement("span", { key: tab.id }, tab.label)) },
    "@/components/icons": { ChevronRightIcon: () => null },
    "@/lib/plugins-display": display,
    "@/lib/api/wasm-plugins": {
      listWasmPlugins: async () => [],
      setWasmPluginEnabled: async () => null,
    },
    "@/lib/i18n/format": { formatList },
    "@/lib/cloud-push-display": { TONE_COLOR: {} },
    "@/lib/use-tab-param": { useTabParam: () => ["installed", () => {}] },
    "@/lib/plugin-apps-context": { usePluginApps: () => ({ refresh: () => {} }) },
    "@/lib/plugin-apps": { appHref: (id) => `/apps/${id}` },
  };
  const source = readFileSync(new URL(`../components/${name}.tsx`, import.meta.url), "utf8");
  vm.runInNewContext(ts.transpileModule(source, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX },
  }).outputText,
  { exports, require: (name) => dependencies[name] ?? {} });
  return exports;
}
const render = (component, props) => renderToStaticMarkup(React.createElement(component, props));

test("plugin overview SSR localizes built-in and third-party sections with wasm-plugins API", () => {
  const plugins = [
    { id: "nanshare-re0", name: "Re0 resources", description: "Read-only Re0 search", builtin: true,
      version: "1.0.0", enabled: true, state: "active", permissions: [] },
    { id: "fixture", name: "Fixture plugin", description: "Fixture description", builtin: false,
      version: "1.0.0", enabled: false, state: "disabled", permissions: [] },
  ];
  const html = render(load("plugins-section", "en", [plugins, null, null]).PluginsPage);
  assert.doesNotMatch(html, /[\u3400-\u9fff]/);
  assert.match(html, /Built-in plugins/);
  assert.match(html, /Third-party plugins/);
  assert.match(html, /nanshare-re0/);
  assert.match(html, /Fixture plugin/);
  assert.match(html, /Running/);
  assert.match(html, /Disabled/);
});

test("plugin web consent menus are localized without changing grant state or plugin names", () => {
  const page = { id: "fixture", name: "作者原名", source: "package", approved: true, nav: false, members: false, entries: [] };
  const original = structuredClone(page);
  const html = render(load("plugin-web-pages-section", "en", [[page], false]).PluginWebPagesSection, { reloadKey: 0 });
  assert.match(html, /Plugin web pages/);
  assert.match(html, /作者原名/);
  assert.match(html, /Administrators only/);
  assert.match(html, /Add to sidebar/);
  assert.match(html, /Visible to members too/);
  assert.match(html, /Revoke approval/);
  assert.deepEqual(page, original);
  const pending = render(load("plugin-web-pages-section", "en", [[{ ...page, approved: false }], false]).PluginWebPagesSection, { reloadKey: 0 });
  assert.match(pending, /Awaiting approval/);
  assert.match(pending, /Approve/);
  assert.doesNotMatch(pending, /Revoke approval/);
});
