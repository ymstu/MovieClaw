import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";
import React from "react";
import ts from "typescript";

function loadCloudImportDialog() {
  const exports = {};
  const dependencies = {
    react: { ...React, useState: (v) => [v, () => {}], useEffect: () => {}, useMemo: (f) => f() },
    "next-intl": { useTranslations: () => (key) => key },
    "@/components/feedback": { useToast: () => ({ success() {}, error() {}, info() {} }) },
    "@/components/modal": { Modal: () => null },
    "@/components/torrent-download-button": { SearchKeywordContext: React.createContext("") },
    "@/lib/api/cloud-import": {
      importCloudMagnet: async () => ({ files: [] }),
      validateCloudSource: async () => ({ valid: true }),
    },
    "@/lib/api/libraries": { listLibraries: async () => [] },
    "@/lib/api/search": { searchTitles: async () => ({ items: [] }) },
    "@/lib/api/storage-accounts": { listStorageAccounts: async () => [] },
    "@/lib/api/discover": {},
    "@/lib/permissions": { usePermissions: () => ({ isAdmin: false }) },
  };
  const source = readFileSync(new URL("../components/cloud-import-dialog.tsx", import.meta.url), "utf8");
  vm.runInNewContext(
    ts.transpileModule(source, {
      compilerOptions: { module: ts.ModuleKind.CommonJS, jsx: ts.JsxEmit.ReactJSX },
    }).outputText,
    { exports, require: (name) => dependencies[name] ?? {}, AbortController },
  );
  return exports;
}

test("canCloudImportSource accepts magnet, quark share, site and Re0 quark sources", () => {
  const { canCloudImportSource } = loadCloudImportDialog();
  assert.equal(canCloudImportSource({ magnet_url: "magnet:?xt=urn:btih:abc" }), true);
  assert.equal(canCloudImportSource({ share_url: "https://pan.quark.cn/s/abc", share_password: "1234" }), true);
  assert.equal(
    canCloudImportSource({ nanshare_slug: "reo-slug", nanshare_source: "hdhive", pan_type: "quark" }),
    true,
  );
  assert.equal(canCloudImportSource({ pan_type: "quark", nanshare_slug: "reo-slug" }), true);
  assert.equal(
    canCloudImportSource({
      site_id: "uhdc",
      pan_type: "quark",
      detail_url: "https://www.uhdc.top/resource/detail?id=2-1",
      download_url: null,
    }),
    true,
  );
  assert.equal(
    canCloudImportSource({ site_id: "btbtla", download_url: "https://www.btbtla.com/tdown/1.html" }),
    true,
  );
  // A non-Quark site row without a direct download URL has nothing to resolve.
  assert.equal(canCloudImportSource({ site_id: "btbtla", pan_type: "115", detail_url: "https://x" }), false);
  // Re0 non-quark rows without a slug must not render Quark cloud import.
  assert.equal(canCloudImportSource({ nanshare_slug: "reo-slug", pan_type: "115" }), false);
  assert.equal(canCloudImportSource({}), false);
});
