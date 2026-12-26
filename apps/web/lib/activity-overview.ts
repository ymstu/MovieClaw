import { appTranslator } from "./i18n/translate.ts";
import { requestLocale, type AppLocale } from "./i18n/negotiate.ts";
import { formatDate } from "./i18n/format.ts";

/**
 * 活动总览（银玻璃，components/activity-overview.tsx）的纯逻辑：摘要文案、播放方式配色、
 * 7 天观看涨跌。对应原生 App 的 ActivityView.swift（摘要）、
 * NowPlayingRows.swift（播放方式）、ActivityDashboardRows.swift（7 天卡）——两端文案逐字一致。
 *
 * 不碰 React、不发请求，可以直接进 node --test。
 */

import type { PlaybackDelivery, PlaybackWatchStats } from "@/lib/api/playback";

// ---------------------------------------------------------------------------
// 页头实时摘要
// ---------------------------------------------------------------------------

export interface SummaryPart {
  text: string;
  /** 需要处理：标红加粗 */
  alert?: boolean;
}

/**
 * 大标题下的一行实时摘要：「2 项需要处理 · 1 台设备在播放 · 5 个任务进行中」；
 * 什么都没有时「一切正常 · 现在没有人在看」；有事但没人在看时末尾补「现在没有人在看」。
 */
export function activitySummaryParts(counts: {
  attention: number;
  watching: number;
  downloading: number;
  active: number;
}, locale: AppLocale = requestLocale() ?? "zh-Hans"): SummaryPart[] {
  const t = appTranslator(locale);
  const parts: SummaryPart[] = [];
  if (counts.attention > 0) parts.push({ text: t("activity.overview.attentionCount", { count: counts.attention }), alert: true });
  if (counts.watching > 0) parts.push({ text: t("activity.overview.watchingCount", { count: counts.watching }) });
  if (counts.downloading > 0) parts.push({ text: t("activity.overview.downloadingCount", { count: counts.downloading }) });
  if (counts.active > 0) parts.push({ text: t("activity.overview.activeCount", { count: counts.active }) });
  if (parts.length === 0) return [{ text: t("activity.overview.healthy") }, { text: t("activity.overview.noOneWatching") }];
  if (counts.watching === 0) parts.push({ text: t("activity.overview.noOneWatching") });
  return parts;
}

// ---------------------------------------------------------------------------
// 正在播放：播放方式
// ---------------------------------------------------------------------------

/**
 * 播放方式小标的颜色，按对服务器的负担递进：直连绿、重封装与音频转码蓝、
 * 硬件转码橙（--warn）、软件转码红、远程转码紫（负担在别的机器上，单独一色）。
 */
export function deliveryColor(delivery: PlaybackDelivery): string {
  if (delivery.mode === "direct") return "var(--ok)";
  if (delivery.mode === "remux" || delivery.mode === "audio") return "var(--info)";
  if (delivery.execution_kind != null) {
    if (delivery.execution_kind === "remote") return "#c084fc";
    return delivery.execution_kind === "software" ? "var(--danger)" : "var(--warn)";
  }
  // i18n-ignore: legacy playback delivery discriminator; retain for old API responses.
  if (delivery.label === "远程转码") return "#c084fc";
  // i18n-ignore: legacy playback delivery discriminator; retain for old API responses.
  return delivery.label === "软件转码" ? "var(--danger)" : "var(--warn)";
}

/** 转码细节「输出规格 · 在哪转」；直连没有细节 */
export function deliveryDetail(delivery: PlaybackDelivery): string | null {
  if (delivery.mode === "direct") return null;
  const detail = [delivery.target, delivery.executor].filter(Boolean).join(" · ");
  return detail || null;
}

/**
 * 客户端 · 设备名，如「Web · Safari · iPhone」：
 * - 自家客户端的「MovieClaw 」品牌前缀没有信息量，去掉；
 * - 设备名里已有某段以客户端名打头时不再重复（「Apple TV」+「Apple TV · tvOS 27.0」→
 *   「Apple TV · tvOS 27.0」，「iOS」+「iPhone · iOS 27.0」→「iPhone · iOS 27.0」）。
 */
export function deviceLabel(client: string, deviceName: string, locale: AppLocale = requestLocale() ?? "zh-Hans"): string {
  const t = appTranslator(locale);
  const name = client.startsWith("MovieClaw ") ? client.slice("MovieClaw ".length) : client;
  if (!deviceName) return name || t("activity.overview.unknownDevice");
  const repeats = deviceName
    .split(" · ")
    .some((part) => part === name || part.startsWith(`${name} `));
  if (!name || repeats) return deviceName;
  return `${name} · ${deviceName}`;
}

// ---------------------------------------------------------------------------
// 观看统计：7 天摘要卡
// ---------------------------------------------------------------------------

export interface WeeklyDelta {
  text: string;
  tone: "up" | "flat" | "down";
}

/** 较前 7 天的涨跌；上一周期不可比（服务端还没攒够日志）时不显示 */
export function weeklyDelta(stats: PlaybackWatchStats, locale: AppLocale = requestLocale() ?? "zh-Hans"): WeeklyDelta | null {
  const t = appTranslator(locale);
  if (!stats.previous_available) return null;
  const current = stats.current.watched_ms;
  const previous = stats.previous.watched_ms;
  if (previous <= 0) return current > 0 ? { text: t("activity.overview.weeklyNew"), tone: "up" } : null;
  const ratio = Math.round(((current - previous) / previous) * 100);
  if (ratio === 0) return { text: t("activity.overview.weeklyFlat"), tone: "flat" };
  return ratio > 0
    ? { text: t("activity.overview.weeklyUp", { percent: ratio }), tone: "up" }
    : { text: t("activity.overview.weeklyDown", { percent: -ratio }), tone: "down" };
}


/** "2026-09-26" → 「六」；解析不了原样返回 */
export function weekdayLabel(date: string, locale: AppLocale = requestLocale() ?? "zh-Hans"): string {
  const [year, month, day] = date.split("-").map(Number);
  if (!year || !month || !day) return date;
  return formatDate(new Date(year, month - 1, day), { weekday: locale === "zh-Hans" ? "narrow" : "short" }, locale);
}
