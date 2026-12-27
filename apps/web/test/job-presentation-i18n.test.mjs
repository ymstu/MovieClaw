import assert from "node:assert/strict";
import test from "node:test";
import { jobTypeLabel, jobStatusLabel, jobPhaseLabel, originLabel, progressAmount, jobDetailItems } from "../lib/job-presentation.ts";

function job(type = "library.scan", details = {}) {
  return {
    job_type: type, job_type_label: "原始插件名称", origin: "scheduler", actor_name: "原始发起人",
    progress: { current: 1, total: 2, details },
  };
}

test("known types, statuses and phases translate without freezing module state", () => {
  for (const locale of ["en", "zh-Hans", "en"]) {
    assert.equal(jobTypeLabel(job(), locale), locale === "en" ? "Scan media library" : "扫描媒体库");
    assert.equal(jobStatusLabel("retry_wait", locale), locale === "en" ? "Waiting to retry" : "等待重试");
    assert.equal(jobPhaseLabel("refreshing", locale), locale === "en" ? "Refreshing metadata" : "刷新元数据");
  }
  assert.equal(jobTypeLabel(job("plugin.raw"), "en"), "原始插件名称");
  assert.equal(jobTypeLabel({ job_type: "__proto__" }, "en"), "__proto__");
  assert.equal(jobStatusLabel("constructor", "en"), "constructor");
  assert.equal(jobPhaseLabel("raw-stage", "en"), "raw-stage");
});

test("progress units follow an explicit locale", () => {
  for (const [type, unit] of [["library.scan", "files"], ["media.metadata.refresh", "images"], ["library.metadata.refresh", "items"], ["library.transfer", "paths"], ["raw.type", "items"]]) {
    assert.equal(progressAmount(job(type), "en"), `1 / 2 ${unit}`);
    const single = job(type); single.progress.total = 1;
    assert.equal(progressAmount(single, "en"), `1 / 1 ${unit.slice(0, -1)}`);
  }
  const row = job("library.ingest"); row.progress.current = 1024; row.progress.total = 2048;
  assert.equal(progressAmount(row, "en"), "1.00 KB / 2.00 KB");
  row.progress.total = null;
  assert.equal(progressAmount(row, "en"), null);
});

test("detail rows keep alert priority, four-row limit and original file names", () => {
  const row = job("library.metadata.refresh", { failed: 1, images: { failed: 1, downloaded: 2, bytes: 1024, reused: 1, adopted: 1, derived: 1, grabbed: 1 } });
  const original = JSON.stringify(row);
  assert.deepEqual(jobDetailItems(row, "en"), [
    { label: "1 unfinished item", alert: true },
    { label: "1 image not downloaded", alert: true },
    { label: "2 new images downloaded · 1.00 KB" },
    { label: "1 image reused" },
  ]);
  assert.equal(JSON.stringify(row), original);
  assert.deepEqual(jobDetailItems(job("library.ingest", { file_name: "原始文件.mkv" }), "en"), [{ label: "原始文件.mkv" }]);
});

test("actor identity remains original across reader languages", () => {
  const row = job(); const original = JSON.stringify(row);
  assert.equal(originLabel(row, "en"), "Automatic · 原始发起人");
  assert.equal(originLabel(row, "zh-Hans"), "系统自动 · 原始发起人");
  assert.equal(JSON.stringify(row), original);
});
