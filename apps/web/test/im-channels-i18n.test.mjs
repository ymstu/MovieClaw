import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";
import React from "react";
import * as jsx from "react/jsx-runtime";
import { renderToStaticMarkup } from "react-dom/server";
import ts from "typescript";
import { appTranslator } from "../lib/i18n/translate.ts";

function load(name, locale, options = {}) {
  const exports = {};
  const toggles = [];
  let hookIndex = 0;
  const states = options.states ?? [];
  const dependencies = {
    "react/jsx-runtime": jsx,
    react: {
      ...React,
      useState: (initial) => {
        const index = hookIndex++;
        if (!(index in states)) states[index] = initial;
        return [states[index], (value) => { states[index] = typeof value === "function" ? value(states[index]) : value; }];
      },
      useEffect: () => {},
      useCallback: (fn) => fn,
      useRef: (value) => ({ current: value }),
    },
    "next-intl": { useLocale: () => locale, useTranslations: () => appTranslator(locale) },
    "@/components/cloud-push-ui": {
      ErrorBanner: ({ children }) => React.createElement("div", { role: "alert" }, children),
      Toggle: (props) => { toggles.push(props); return React.createElement("button", { role: "switch", "aria-checked": props.checked, "aria-label": props.label }); },
    },
    "@/components/feedback": { useToast: () => ({ success: (message) => { (options.toasts ??= []).push(message); } }) },
    "@/components/settings-ui": {
      SettingsSection: ({ title, description, children }) => React.createElement("section", null, React.createElement("h2", null, title), description, children),
      SettingsList: ({ children }) => React.createElement("div", null, children),
      SettingsRow: ({ label, description, children }) => React.createElement("div", null, label, description, children),
    },
    "@/lib/api/channels": options.api ?? {},
  };
  const source = readFileSync(new URL(`../components/${name}.tsx`, import.meta.url), "utf8");
  vm.runInNewContext(ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX } }).outputText, { exports, require: (key) => dependencies[key] ?? {} });
  return { exports, toggles };
}
const render = (component, props) => renderToStaticMarkup(React.createElement(component, props));

test("IM push settings render English labels and update the selected event", async () => {
  const updates = [];
  const api = {
    getChannelPushConfig: async () => ({ push_dispatch: true, push_imported: false }),
    updateChannelPushConfig: async (config) => { updates.push(config); return config; },
  };
  const loaded = load("im-push-section", "en", { api, states: [{ push_dispatch: true, push_imported: false }, null, null] });
  const html = render(loaded.exports.ImPushSection);
  assert.doesNotMatch(html, /[\u3400-\u9fff]/);
  assert.match(html, /Push when download starts/);
  assert.match(html, /Push when imported/);
  assert.match(html, /aria-checked="true"/);
  assert.equal(loaded.toggles.length, 2);
  await loaded.toggles[1].onChange(true);
  assert.equal(JSON.stringify(updates), JSON.stringify([{ push_dispatch: true, push_imported: true }]));
});

test("IM push section renders loading placeholders before the config arrives", () => {
  const html = render(load("im-push-section", "en", { api: {} }).exports.ImPushSection);
  assert.doesNotMatch(html, /[\u3400-\u9fff]/);
  assert.match(html, /animate-pulse/);
});
