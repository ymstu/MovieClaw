import assert from "node:assert/strict";
import test from "node:test";

import {
  attentionLine,
  authModeLabel,
  channelDetails,
  channelDeviceCount,
  channelPill,
  devicePushNote,
  groupEvents,
  libraryChecked,
  myDeviceTone,
  quotaLabel,
  quotaPercent,
  quotaTone,
  relayAddBlocker,
  relayNameFromUrl,
  summarizePushTest,
  testTargetHint,
  toggleLibrary,
  uncoveredSummary,
} from "../lib/cloud-push-display.ts";

test("通道状态用后端的状态文字和对应色调，缺了用状态兜底", () => {
  assert.deepEqual(channelPill({ state: "inactive", status_text: "已停用" }), {
    tone: "neutral",
    label: "已停用",
  });
  assert.deepEqual(
    channelPill({ state: "warning", status_text: "今天的 5000 条已用完" }),
    { tone: "warn", label: "今天的 5000 条已用完" },
  );
  assert.deepEqual(channelPill({ state: "error", status_text: "" }), {
    tone: "danger",
    label: "出错了",
  });
  assert.deepEqual(channelPill({ state: "ok", status_text: "正常" }), {
    tone: "ok",
    label: "正常",
  });
});

test("通道细节：地址 · 鉴权方式 · Bundle ID，缺的段不写", () => {
  assert.equal(
    channelDetails({
      url: "https://push.home.example",
      auth_mode: "static",
      topics: ["com.yi.movieclaw"],
    }),
    "https://push.home.example\u00a0· 令牌\u00a0· com.yi.movieclaw",
  );
  assert.equal(
    channelDetails({ url: "http://192.168.1.2:8080", auth_mode: null, topics: [] }),
    "http://192.168.1.2:8080",
  );
  assert.equal(authModeLabel("issuer"), "签发方令牌");
  assert.equal(authModeLabel("none"), "无鉴权");
  assert.equal(authModeLabel(null), null);
});

test("额度条：按比例画，用过就至少 1%，最多 100%；剩不到 5% 转黄", () => {
  assert.equal(quotaPercent({ limit: 5000, used: 0 }), 0);
  assert.equal(quotaPercent({ limit: 5000, used: 3 }), 1);
  assert.equal(quotaPercent({ limit: 5000, used: 2500 }), 50);
  assert.equal(quotaPercent({ limit: 5000, used: 6000 }), 100);
  assert.equal(quotaLabel({ limit: 5000, used: 132 }), "今天已用 132 / 5000 条");
  assert.equal(quotaLabel({ limit: 5000, used: 5000 }), "今天的 5000 条已用完");
  assert.equal(quotaTone({ limit: 5000, used: 132 }), null);
  assert.equal(quotaTone({ limit: 5000, used: 4800 }), "warn");
});

test("额度缺一半时只写读数不画条，都没有就整块不显示", () => {
  // 只知道每日上限
  assert.equal(quotaPercent({ limit: 5000, used: null }), null);
  assert.equal(quotaLabel({ limit: 5000, used: null }), "每天最多 5000 条");
  assert.equal(quotaTone({ limit: 5000, used: null }), null);
  // 不限额的中继
  assert.equal(quotaPercent({ limit: null, used: 12 }), null);
  assert.equal(quotaLabel({ limit: null, used: 12 }), "今天已用 12 条");
  assert.equal(quotaPercent({ limit: 0, used: 10 }), null);
  assert.equal(quotaLabel({ limit: null, used: null }), null);
});

test("添加中继：检测结果决定能不能保存", () => {
  const base = { probedUrl: "https://push.home.example", url: "https://push.home.example", token: "", name: "书房" };
  assert.equal(relayAddBlocker({ ...base, probe: null }), "先检测中继地址");
  // 检测后又改了地址：结果作废
  assert.equal(
    relayAddBlocker({ ...base, url: "https://other.example", probe: { reachable: true, auth_mode: "none" } }),
    "先检测中继地址",
  );
  assert.ok(
    relayAddBlocker({ ...base, probe: { reachable: false, auth_mode: null, error: "超时" } }).includes(
      "连不上",
    ),
  );
  // 连上了但加不了：用服务端给的原因
  assert.equal(
    relayAddBlocker({
      ...base,
      probe: { reachable: true, auth_mode: "static", error: "中继的协议版本是 2，这个版本只支持 1" },
    }),
    "中继的协议版本是 2，这个版本只支持 1",
  );
  assert.equal(
    relayAddBlocker({ ...base, probe: { reachable: true, auth_mode: "issuer" } }),
    "这个中继需要签发方的令牌，暂不支持在这里添加",
  );
  assert.equal(
    relayAddBlocker({ ...base, probe: { reachable: true, auth_mode: "static" } }),
    "填写中继的令牌",
  );
  assert.equal(
    relayAddBlocker({ ...base, token: "mcpush_x", probe: { reachable: true, auth_mode: "static" } }),
    null,
  );
  // 不认识的鉴权方式也要令牌（中继协议第 3 节：照样带上配置的令牌）
  assert.equal(
    relayAddBlocker({ ...base, probe: { reachable: true, auth_mode: "oauth" } }),
    "填写中继的令牌",
  );
  // none 不用令牌
  assert.equal(relayAddBlocker({ ...base, probe: { reachable: true, auth_mode: "none" } }), null);
  assert.equal(
    relayAddBlocker({ ...base, name: " ", probe: { reachable: true, auth_mode: "none" } }),
    "给中继起个名字",
  );
  // 地址两端的空白不算改过
  assert.equal(
    relayAddBlocker({ ...base, url: " https://push.home.example ", probe: { reachable: true, auth_mode: "none" } }),
    null,
  );
  assert.equal(relayNameFromUrl("https://push.home.example:8443/"), "push.home.example");
  assert.equal(relayNameFromUrl("坏地址"), "");
});

test("事件按 group 分组，组与组内顺序照后端给的", () => {
  const events = [
    { key: "imported", group: "我的订阅" },
    { key: "new_device", group: "账号安全" },
    { key: "download_started", group: "我的订阅" },
  ];
  assert.deepEqual(
    groupEvents(events).map((g) => [g.group, g.items.map((e) => e.key)]),
    [
      ["我的订阅", ["imported", "download_started"]],
      ["账号安全", ["new_device"]],
    ],
  );
});

test("App 推送：通道上的设备数，0 台不写", () => {
  assert.equal(channelDeviceCount(3), "3 台设备");
  assert.equal(channelDeviceCount(0), null);
});

test("App 推送：没有缺口什么都不提示，有缺口说清几台、哪个 App", () => {
  assert.equal(uncoveredSummary([]), null);
  assert.equal(
    uncoveredSummary([{ topic: "com.friend.mc", device_count: 1 }]),
    "有 1 台设备用的是自己打包的 App（com.friend.mc），没有能推送它的通道",
  );
  assert.equal(
    uncoveredSummary([
      { topic: "com.a", device_count: 2 },
      { topic: "com.b", device_count: 1 },
    ]),
    "有 3 台设备用的是自己打包的 App（com.a、com.b），没有能推送它的通道",
  );
});

test("设备页：能收到或不是 App 什么都不写，收不到写原因并按状态上色", () => {
  assert.equal(devicePushNote(null), null);
  assert.equal(devicePushNote({ status: "ok", status_text: "能收到" }), null);
  assert.deepEqual(devicePushNote({ status: "permission_denied", status_text: "系统通知已关闭" }), {
    tone: "warn",
    text: "系统通知已关闭",
  });
  assert.equal(devicePushNote({ status: "bad_token", status_text: "" }).tone, "danger");
  assert.ok(devicePushNote({ status: "bad_token", status_text: "" }).text.includes("重新登记"));
  assert.equal(devicePushNote({ status: "not_registered", status_text: "" }).tone, "neutral");
  assert.equal(devicePushNote({ status: "no_channel", status_text: "x" }).tone, "warn");
  assert.equal(devicePushNote({ status: "unsupported_build", status_text: "" }).tone, "warn");
  assert.ok(devicePushNote({ status: "unsupported_build", status_text: "" }).text.includes("TestFlight"));
  assert.equal(myDeviceTone("ok"), "ok");
});

test("通知页：收不到的设备逐台一句，测试按钮说清发给几台", () => {
  assert.equal(
    attentionLine({ device_name: "iPad", status: "permission_denied", status_text: "系统通知已关闭，在这台设备的设置里打开" }),
    "iPad：系统通知已关闭，在这台设备的设置里打开",
  );
  assert.ok(attentionLine({ device_name: "iPad", status: "no_channel", status_text: "" }).startsWith("iPad："));
  assert.equal(testTargetHint(2), "发给你的 2 台设备");
  assert.equal(testTargetHint(0), "还没有能收到通知的设备：用 MovieClaw App 登录后会出现");
  assert.equal(testTargetHint(2, 1), "发给你的 2 台设备和 1 个 IM 账号");
  assert.equal(testTargetHint(0, 1), "发给你的 1 个 IM 账号");
});

test("测试通知回执：发出去几台，没发出去的逐台说原因", () => {
  assert.deepEqual(
    summarizePushTest({
      sent: 2,
      results: [
        { device_id: "ld-1", device_name: "iPhone", result: "ok", message: null },
        { device_id: "ld-2", device_name: "iPad", result: "ok", message: null },
      ],
    }),
    { tone: "success", message: "测试通知已发给 2 台设备，看看手机吧" },
  );
  assert.equal(
    summarizePushTest({
      sent: 2,
      results: [
        { device_id: "ld-1", device_name: "iPhone", result: "ok", message: null },
        { device_id: "im", device_name: "IM", result: "ok", message: "已交给 1 个 IM 账号发送" },
      ],
    }).message,
    "测试通知已发给 1 台设备和 IM，看看手机吧",
  );
  assert.equal(
    summarizePushTest({
      sent: 1,
      results: [{ device_id: "im", device_name: "IM", result: "ok", message: "已交给 1 个 IM 账号发送" }],
    }).message,
    "测试通知已发给 IM，去 IM 看看吧",
  );
  const partial = summarizePushTest({
    sent: 1,
    results: [
      { device_id: "ld-1", device_name: "iPhone", result: "ok", message: null },
      { device_id: "ld-2", device_name: "iPad", result: "permission_denied", message: "系统通知已关闭" },
    ],
  });
  assert.equal(partial.tone, "success");
  assert.ok(partial.message.includes("1 台") && partial.message.includes("iPad：系统通知已关闭"));
  // 已排队（通道暂时不可用、稍后自动重试）算发出去了，但要把服务端的说明带上
  const queued = summarizePushTest({
    sent: 2,
    results: [
      { device_id: "ld-1", device_name: "iPhone", result: "ok", message: "已送达苹果推送服务" },
      { device_id: "ld-3", device_name: "iPad", result: "queued", message: "通道暂时不可用，稍后自动重试" },
    ],
  });
  assert.equal(queued.tone, "success");
  assert.equal(
    queued.message,
    "测试通知已发给 2 台设备。iPad：通道暂时不可用，稍后自动重试",
  );
  const none = summarizePushTest({
    sent: 0,
    results: [{ device_id: "ld-2", device_name: "iPad", result: "no_channel", message: "" }],
  });
  assert.equal(none.tone, "error");
  assert.ok(none.message.includes("iPad：没有发出去"));
  assert.deepEqual(summarizePushTest({ sent: 0, results: [] }), {
    tone: "error",
    message: "没有能收通知的设备",
  });
});

test("媒体库有新片：null 是全部（含以后新建的），取消一个就换成明确的列表", () => {
  const visible = [1, 2, 3];
  assert.equal(libraryChecked(null, 2), true);
  assert.equal(libraryChecked([1, 3], 2), false);
  assert.deepEqual(toggleLibrary(null, visible, 2, false), { libraryIds: [1, 3], turnOff: false });
  // 勾满了就是「全部」，包括以后新建的库
  assert.deepEqual(toggleLibrary([1, 3], visible, 2, true), { libraryIds: null, turnOff: false });
  // 一个都不剩 = 关掉开关，库选择回到全部
  assert.deepEqual(toggleLibrary([3], visible, 3, false), { libraryIds: null, turnOff: true });
  // 看不见的库不算进列表
  assert.deepEqual(toggleLibrary([1, 9], visible, 2, true), { libraryIds: [1, 2], turnOff: false });
});

test("notification groups retain stable identities when translated headings coincide", () => {
  const events = [{ key: "first", group: "Same heading", group_id: "source.first" },
    { key: "second", group: "Same heading", group_id: "source.second" },
    { key: "third", group: "Same heading", group_id: "source.first" }];
  assert.deepEqual(groupEvents(events).map((g) => [g.id, g.group, g.items.map((e) => e.key)]),
    [["source.first", "Same heading", ["first", "third"]], ["source.second", "Same heading", ["second"]]]);
});

test("test notification summaries and device attention accept an explicit language", () => {
  assert.equal(testTargetHint(1, 1, "en"), "Send to 1 device and 1 IM account");
  assert.equal(attentionLine({ device_name: "Fixture", status: "bad_token", status_text: "作者原文" }, "en"), "Fixture: 作者原文");
  const result = { sent: 1, results: [{ device_id: "ld-1", device_name: "Fixture", result: "ok", message: "" }] };
  const before = structuredClone(result);
  assert.deepEqual(summarizePushTest(result, "en"), { tone: "success", message: "Test notification sent to 1 device. Check your phone" });
  assert.deepEqual(result, before);
  assert.equal(summarizePushTest({ sent: 0, results: [{ device_id: "ld-1", device_name: "Fixture", result: "failed", message: "作者原文" }] }, "en").message,
    "Test notification was not sent. Fixture: 作者原文");
});
