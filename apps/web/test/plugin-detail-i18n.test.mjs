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
  let index = 0;
  const node = ({ children }) => React.createElement("div", null, children);
  const section = ({ title, description, children }) => React.createElement("section", null, React.createElement("h2", null, title), description, children);
  const dependencies = {
    "react/jsx-runtime": jsx,
    react: { ...React, useEffect: () => {}, useCallback: (fn) => fn,
      useState: (initial) => [index < values.length ? values[index++] : initial, () => {}] },
    "next-intl": { useLocale: () => locale, useTranslations: () => appTranslator(locale) },
    "next/link": { __esModule: true, default: ({ children }) => React.createElement("a", null, children) },
    "next/navigation": { useRouter: () => ({}) },
    "@/components/feedback": { useToast: () => ({ success: () => {}, error: () => {} }) },
    "@/components/cloud-push-ui": {
      Banner: section,
      ErrorBanner: node,
      StatusPill: ({ label }) => React.createElement("span", null, label),
      Toggle: ({ label, checked }) => React.createElement("input", { type: "checkbox", "aria-label": label, checked, readOnly: true }),
    },
    "@/components/settings-ui": {
      SETTINGS_BUTTON_CLASS: "",
      SETTINGS_INPUT_CLASS: "",
      SETTINGS_PRIMARY_BUTTON_CLASS: "",
      SettingsList: node,
      SettingsSection: section,
      SettingsRow: ({ label, description, children }) => React.createElement("div", null, label, description, children),
    },
    "@/lib/api/wasm-plugins": {
      getWasmPlugin: async () => null,
      getWasmPluginSettings: async () => null,
      getWasmPluginLogs: async () => null,
      resetWasmPluginSettings: async () => null,
      setWasmPluginEnabled: async () => null,
      updateWasmPluginSettings: async () => null,
    },
  };
  const source = readFileSync(new URL("../components/plugin-detail.tsx", import.meta.url), "utf8");
  vm.runInNewContext(ts.transpileModule(source, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX },
  }).outputText,
  { exports, require: (name) => dependencies[name] ?? {} });
  return exports;
}
const plugin = {
  id: "nanshare-re0", name: "Re0 resources", description: "Read-only Re0 search", builtin: true,
  version: "1.0.0", enabled: true, state: "active", last_error: null,
  permissions: [{ name: "http", details: { domains: ["*"], methods: ["GET", "POST"] }, approved: true }],
};
const settings = {
  editable: true,
  fields: [
    { key: "base_url", label: "NanShare URL", type: "string", value: "http://192.168.0.108:8115", has_value: true },
    { key: "password", label: "NanShare password", type: "string", secret: true, value: "", has_value: true },
  ],
};
const logs = { logs: [], audit: [] };
const render = (component, props) => renderToStaticMarkup(React.createElement(component, props));

test("plugin detail SSR localizes settings, secret placeholder, permissions and logs", () => {
  const html = render(load("en", [plugin, settings, logs, { base_url: "http://192.168.0.108:8115", password: "" }, null, false]).PluginDetailView, { id: "nanshare-re0" });
  assert.doesNotMatch(html, /[\u3400-\u9fff]/);
  assert.match(html, /Re0 resources/);
  assert.match(html, /Plugin settings/);
  assert.match(html, /Save settings/);
  assert.match(html, /Restore defaults/);
  assert.match(html, /Set; leave blank to keep/);
  assert.match(html, /type="password"/);
  assert.match(html, /Permissions/);
  assert.match(html, /No logs yet/);
});

test("plugin detail renders list fields with options as localized checkboxes", () => {
  const pansouPlugin = { ...plugin, id: "pansou", name: "PanSou" };
  const pansouSettings = {
    editable: true,
    fields: [
      {
        key: "cloud_types",
        label: "Cloud drive types",
        type: "list",
        item_type: "string",
        options: ["115", "123", "quark", "tianyi", "xunlei"],
        value: ["quark", "tianyi", "unknown"],
        has_value: true,
      },
    ],
  };
  const html = render(
    load("en", [pansouPlugin, pansouSettings, logs, { cloud_types: ["quark", "tianyi"] }, null, false]).PluginDetailView,
    { id: "pansou" },
  );
  const optionInputs = html.match(/<input[^>]*id="wasm-setting-cloud_types-[^"]*"[^>]*>/g) || [];
  assert.equal(optionInputs.length, 5);
  assert.equal(optionInputs.filter((tag) => tag.includes('checked=""')).length, 2);
  assert.doesNotMatch(html, /<textarea/);
  assert.match(html, /Quark/);
  assert.match(html, /Tianyi Drive/);
  assert.match(html, /Xunlei Drive/);
  assert.match(html, /Cloud drive types/);
});

test("authors' names, including a Chinese process-like suffix, are retained in both languages", () => {
  const title = "作者原名（独立进程）";
  for (const locale of ["en", "zh-Hans", "en"]) {
    const value = { ...plugin, name: title };
    const html = render(load(locale, [value, settings, logs, { base_url: "", password: "" }, null, false]).PluginDetailView, { id: "nanshare-re0" });
    assert.ok(html.includes(title));
    assert.equal(value.name, title);
  }
});
