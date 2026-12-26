import assert from "node:assert/strict";
import test from "node:test";

import {
  activitySummaryParts,
  deliveryColor,
  deliveryDetail,
  deviceLabel,
  weekdayLabel,
  weeklyDelta,
} from "../lib/activity-overview.ts";

const text = (parts) => parts.map((part) => part.text).join(" · ");

test("摘要：需要处理标红，没人在看时末尾补一句", () => {
  const parts = activitySummaryParts({ attention: 2, watching: 0, downloading: 0, active: 5 });
  assert.equal(text(parts), "2 项需要处理 · 5 个任务进行中 · 现在没有人在看");
  assert.equal(parts[0].alert, true);
  assert.equal(
    text(activitySummaryParts({ attention: 0, watching: 1, downloading: 0, active: 0 })),
    "1 台设备在播放",
  );
});

test("摘要：什么都没有时一切正常", () => {
  assert.equal(
    text(activitySummaryParts({ attention: 0, watching: 0, downloading: 0, active: 0 })),
    "一切正常 · 现在没有人在看",
  );
});

test("播放方式按对服务器的负担配色", () => {
  const d = (mode, label) => ({ mode, label, target: null, executor: null, reason: null });
  assert.equal(deliveryColor(d("direct", "直连")), "var(--ok)");
  assert.equal(deliveryColor(d("remux", "重封装")), "var(--info)");
  assert.equal(deliveryColor(d("audio", "音频转码")), "var(--info)");
  assert.equal(deliveryColor(d("transcode", "硬件转码")), "var(--warn)");
  assert.equal(deliveryColor(d("transcode", "软件转码")), "var(--danger)");
  assert.equal(deliveryColor(d("transcode", "远程转码")), "#c084fc");
});

test("转码细节只在转码时出现", () => {
  assert.equal(
    deliveryDetail({ mode: "transcode", label: "硬件转码", target: "1080p · H.264", executor: "NAS · QSV", reason: null }),
    "1080p · H.264 · NAS · QSV",
  );
  assert.equal(
    deliveryDetail({ mode: "direct", label: "直连", target: "x", executor: "y", reason: null }),
    null,
  );
  assert.equal(
    deliveryDetail({ mode: "remux", label: "重封装", target: null, executor: null, reason: null }),
    null,
  );
});

test("设备名：去掉自家品牌前缀、不重复客户端名", () => {
  assert.equal(deviceLabel("MovieClaw Web", "Safari · iPhone"), "Web · Safari · iPhone");
  assert.equal(deviceLabel("Infuse", "Apple TV"), "Infuse · Apple TV");
  // 设备名以客户端名打头时不重复
  assert.equal(deviceLabel("MovieClaw Apple TV", "Apple TV · tvOS 27.0"), "Apple TV · tvOS 27.0");
  assert.equal(deviceLabel("MovieClaw Mac", "Mac · macOS 26.0"), "Mac · macOS 26.0");
  assert.equal(deviceLabel("MovieClaw Android", "Android 16"), "Android 16");
  assert.equal(deviceLabel("MovieClaw iOS", "iPhone · iOS 27.0"), "iPhone · iOS 27.0");
  assert.equal(deviceLabel("MovieClaw Android", "Pixel 9 · Android 16"), "Pixel 9 · Android 16");
  assert.equal(
    deviceLabel("MovieClaw Android TV", "BRAVIA 4K VH2 · Android 12"),
    "Android TV · BRAVIA 4K VH2 · Android 12",
  );
  // 只是字面前缀相同不算重复
  assert.equal(deviceLabel("MovieClaw Android", "AndroidTV"), "Android · AndroidTV");
  assert.equal(deviceLabel("", ""), "未知设备");
  assert.equal(deviceLabel("Infuse", ""), "Infuse");
});

test("7 天涨跌：上一周期不可比时不显示，为 0 时报新增", () => {
  const stats = (current, previous, available = true) => ({
    previous_available: available,
    current: { watched_ms: current },
    previous: { watched_ms: previous },
  });
  assert.equal(weeklyDelta(stats(100, 100, false)), null);
  assert.deepEqual(weeklyDelta(stats(100, 0)), { text: "比前 7 天新增", tone: "up" });
  assert.deepEqual(weeklyDelta(stats(150, 100)), { text: "比前 7 天 ↑ 50%", tone: "up" });
  assert.deepEqual(weeklyDelta(stats(50, 100)), { text: "比前 7 天 ↓ 50%", tone: "down" });
  assert.deepEqual(weeklyDelta(stats(100, 100)), { text: "与前 7 天持平", tone: "flat" });
});

test("日期换成星期几", () => {
  assert.equal(weekdayLabel("2026-09-27"), "日");
  assert.equal(weekdayLabel("2026-09-26"), "六");
  assert.equal(weekdayLabel("bad"), "bad");
});

test("executor semantics determine colors even when labels change language or are customized", () => {
  const expected = { software: "var(--danger)", hardware: "var(--warn)", remote: "#c084fc" };
  for (const [execution_kind, color] of Object.entries(expected)) {
    for (const label of ["Software transcode", "Remote transcode", "原始标签", ""]) {
      assert.equal(deliveryColor({ mode: "transcode", execution_kind, label }), color);
    }
  }
});
