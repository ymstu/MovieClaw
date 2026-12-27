"use client";

import { useLocale, useTranslations } from "next-intl";
import { useEffect, useState } from "react";

import { GlobeIcon } from "@/components/icons";
import { DownloadButton } from "@/components/torrent-download-button";
import { getNanShareStatus, searchRe0, type Re0Resource } from "@/lib/api/nanshare";
import {
  searchTorrents,
  type SiteSearchStatus,
  type TorrentHit,
} from "@/lib/api/search";
import { formatBytes } from "@/lib/format";
import { formatRelativeTime } from "@/lib/time";

function stringList(value: unknown): string[] {
  if (Array.isArray(value)) {
    return value
      .filter((item): item is string => typeof item === "string" && item.trim() !== "")
      .map((item) => item.trim());
  }
  if (typeof value === "string" && value.trim() !== "") return [value.trim()];
  return [];
}

/** Re0 资源的视频格式标签：分辨率、片源、字幕类型/语言；不含网盘、发布者、时间等元信息。 */
function re0FormatLabels(resource: Re0Resource): string[] {
  const seen = new Set<string>();
  const labels: string[] = [];
  for (const label of [
    ...stringList(resource.video_resolution),
    ...stringList(resource.resource_sources),
    ...stringList(resource.subtitle_type),
    ...stringList(resource.subtitle_language),
  ]) {
    if (seen.has(label)) continue;
    seen.add(label);
    labels.push(label);
  }
  return labels;
}

function LabelChips({ labels }: { labels: string[] }) {
  if (labels.length === 0) return null;
  return (
    <div className="mt-1.5 flex flex-wrap items-center gap-2">
      {labels.map((label, index) => (
        <span
          key={`${label}-${index}`}
          className="rounded-md bg-white/[0.05] px-2 py-0.5 text-sub text-[var(--text-muted)]"
        >
          {label}
        </span>
      ))}
    </div>
  );
}

function validationInfo(
  resource: Re0Resource,
): { kind: "valid" | "invalid" | "checking" | "unknown"; raw: string } | null {
  const raw = (resource.validate_status ?? "").trim();
  if (!raw) return null;
  const value = raw.toLowerCase();
  if (["valid", "ok", "normal", "success", "available"].includes(value)) {
    return { kind: "valid", raw };
  }
  if (["invalid", "failed", "dead", "unavailable"].includes(value)) {
    return { kind: "invalid", raw };
  }
  if (["checking", "pending", "validating"].includes(value)) {
    return { kind: "checking", raw };
  }
  return { kind: "unknown", raw };
}

const PAN_TYPE_LABELS: Record<string, string> = {
  "115": "115",
  "123": "123",
  quark: "夸克",
  cloud189: "天翼",
  guangya: "光鸭",
  ed2k: "ED2K",
};

const PAN_ORDER: Record<string, number> = {
  "115": 0,
  "123": 1,
  quark: 2,
  cloud189: 3,
  guangya: 4,
  ed2k: 5,
};

const PAN_LABEL_TYPES: Record<string, string> = {
  "115": "115",
  "123": "123",
  "夸克": "quark",
  "天翼": "cloud189",
  "光鸭": "guangya",
  "ed2k": "ed2k",
};

export interface Re0PanGroup {
  key: string;
  type: string;
  label: string;
  resources: Re0Resource[];
}

export interface SiteResourceGroup {
  key: string;
  siteId: string;
  label: string;
  resources: TorrentHit[];
}

const PAN_ICON_SRC: Record<string, string> = {
  "115": "/pan-icons/115.png",
  "123": "/pan-icons/123.png",
  quark: "/pan-icons/quark.png",
  cloud189: "/pan-icons/cloud189.png",
  guangya: "/pan-icons/guangya.png",
};

const SITE_ICON_SRC: Record<string, string> = {
  uhdc: "/site-icons/uhdc.png",
  btbtla: "/site-icons/btbtla.png",
};

function SiteIcon({ siteId }: { siteId: string }) {
  const src = SITE_ICON_SRC[siteId];
  if (src) {
    return (
      <img
        src={src}
        alt=""
        aria-hidden="true"
        className="size-4 shrink-0 rounded-[4px] object-contain"
      />
    );
  }
  return <GlobeIcon className="size-4 shrink-0" />;
}

function PanIcon({ type }: { type: string }) {
  const src = PAN_ICON_SRC[type];
  if (src) {
    return (
      <img
        src={src}
        alt=""
        aria-hidden="true"
        className="size-4 shrink-0 rounded-[4px] object-contain"
      />
    );
  }
  if (type === "ed2k") {
    return (
      <svg
        viewBox="0 0 24 24"
        aria-hidden="true"
        className="size-4 shrink-0"
        fill="currentColor"
      >
        <path d="M11 15H6L13 1V9H18L11 23V15Z" />
      </svg>
    );
  }
  return null;
}

/** 按网盘分组：固定顺序 115 / 123 / 夸克 / 天翼 / 光鸭 / ED2K，未知网盘按出现顺序排在最后。 */
export function groupRe0Resources(
  resources: Re0Resource[],
  otherLabel: string,
): Re0PanGroup[] {
  const groups = new Map<string, Re0PanGroup & { type: string; order: number }>();
  for (const resource of resources) {
    const rawType = (resource.pan_type ?? "").trim();
    const type = rawType.toLowerCase();
    const rawLabel = (resource.pan_label ?? "").trim();
    const key = type ? `type:${type}` : rawLabel ? `label:${rawLabel.toLowerCase()}` : "other";
    let group = groups.get(key);
    if (!group) {
      group = {
        key,
        label: rawLabel || PAN_TYPE_LABELS[type] || rawType || otherLabel,
        type: type || PAN_LABEL_TYPES[rawLabel.toLowerCase()] || "",
        resources: [],
        order: groups.size,
      };
      groups.set(key, group);
    }
    group.resources.push(resource);
  }
  const unknownRank = Object.keys(PAN_ORDER).length;
  const rank = (group: { type: string }) =>
    PAN_ORDER[group.type] ?? (group.type ? unknownRank : unknownRank + 1);
  return Array.from(groups.values())
    .sort((a, b) => rank(a) - rank(b) || a.order - b.order)
    .map(({ key, type, label, resources: items }) => ({ key, type, label, resources: items }));
}

/** 按站点分组：保持后端返回的站点顺序，只展示有结果的站点。 */
export function groupSiteResources(
  items: TorrentHit[],
  statuses: SiteSearchStatus[] = [],
): SiteResourceGroup[] {
  const siteNames = new Map<string, string>();
  const order: string[] = [];
  const remember = (siteId: string, siteName: string) => {
    if (!siteId) return;
    if (siteName && !siteNames.has(siteId)) siteNames.set(siteId, siteName);
    if (!order.includes(siteId)) order.push(siteId);
  };
  for (const status of statuses) remember(status.site_id, status.site_name);
  for (const item of items) remember(item.site_id, item.site_name);

  const groups: SiteResourceGroup[] = [];
  for (const siteId of order) {
    const resources = items.filter((item) => item.site_id === siteId);
    if (resources.length === 0) continue;
    groups.push({
      key: `site:${siteId}`,
      siteId,
      label: siteNames.get(siteId) || resources[0].site_name || siteId,
      resources,
    });
  }
  return groups;
}

function pointsText(resource: Re0Resource): { kind: "unlocked" | "free" | "points"; points?: number } | null {
  if (resource.is_unlocked) return { kind: "unlocked" };
  const raw = resource.unlock_points;
  const points = typeof raw === "number" ? raw : Number(raw);
  if (raw == null || raw === "" || (Number.isFinite(points) && points === 0)) {
    return { kind: "free" };
  }
  if (Number.isFinite(points)) return { kind: "points", points };
  return null;
}

function Re0ResourceRow({ resource }: { resource: Re0Resource }) {
  const t = useTranslations();
  const title = resource.name || resource.title || resource.key;
  const labels = re0FormatLabels(resource);
  const validation = validationInfo(resource);
  const validationLabel =
    validation == null
      ? null
      : validation.kind === "valid"
        ? t("media.re0.valid")
        : validation.kind === "invalid"
          ? t("media.re0.invalid")
          : validation.kind === "checking"
            ? t("media.re0.checking")
            : validation.raw;
  const validationClass =
    validation == null
      ? ""
      : validation.kind === "valid"
        ? "bg-[var(--ok)]/15 text-[var(--ok)]"
        : validation.kind === "invalid"
          ? "bg-[var(--danger)]/15 text-[var(--danger)]"
          : validation.kind === "checking"
            ? "bg-[var(--warn)]/15 text-[var(--warn)]"
            : "bg-white/[0.08] text-[var(--text-muted)]";
  const points = pointsText(resource);
  const pointsLabel =
    points == null
      ? null
      : points.kind === "unlocked"
        ? t("media.re0.unlocked")
        : points.kind === "free"
          ? t("media.re0.free")
          : t("media.re0.points", { points: points.points ?? 0 });
  return (
    <div className="flex flex-wrap items-start gap-x-4 gap-y-2 px-4 py-3">
      <div className="min-w-0 flex-1 basis-64">
        <span className="text-body font-medium text-[var(--text)]">{title}</span>
        <LabelChips labels={labels} />
        <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-caption text-[var(--text-faint)]">
          {resource.share_size && <span>{resource.share_size}</span>}
          {resource.publisher && <span>{resource.publisher}</span>}
          {resource.publish_time && <span>{resource.publish_time}</span>}
        </div>
      </div>
      <div className="flex shrink-0 flex-wrap items-center justify-end gap-2">
        {validationLabel && (
          <span
            className={`rounded-full px-2 py-0.5 text-caption font-medium ${validationClass}`}
            title={resource.validate_message || undefined}
          >
            {validationLabel}
          </span>
        )}
        {pointsLabel && (
          <span
            className={`rounded-full px-2 py-0.5 text-caption font-medium ${
              resource.is_unlocked
                ? "bg-[var(--info)]/15 text-[var(--info)]"
                : "bg-[var(--warn)]/15 text-[var(--warn)]"
            }`}
          >
            {pointsLabel}
          </span>
        )}
      </div>
    </div>
  );
}

function SiteResourceRow({ resource, keyword }: { resource: TorrentHit; keyword: string }) {
  const locale = useLocale();
  const t = useTranslations();
  const size = resource.size ?? (resource.size_bytes > 0 ? formatBytes(resource.size_bytes) : "");
  const published = resource.upload_time ? formatRelativeTime(resource.upload_time, locale) : "";
  const labels = stringList(resource.attrs?.site_labels);
  return (
    <div className="flex flex-wrap items-start gap-x-4 gap-y-2 px-4 py-3">
      <div className="min-w-0 flex-1 basis-64">
        <span className="text-body font-medium text-[var(--text)]" title={resource.title}>
          {resource.title}
        </span>
        {resource.subtitle && (
          <p className="mt-0.5 line-clamp-2 text-caption leading-5 text-[var(--text-muted)]">
            {resource.subtitle}
          </p>
        )}
        <LabelChips labels={labels} />
        <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-caption text-[var(--text-faint)]">
          {size && <span>{size}</span>}
          {resource.seeders > 0 && (
            <span>{t("search.torrent.seederCount", { count: resource.seeders })}</span>
          )}
          {resource.free && <span>{t("search.torrent.free")}</span>}
          {published && <span>{published}</span>}
        </div>
      </div>
      <div className="flex shrink-0 flex-wrap items-center justify-end gap-2">
        {resource.detail_url && (
          <a
            href={resource.detail_url}
            target="_blank"
            rel="noreferrer"
            className="btn-glass flex h-7 items-center rounded-full px-3 text-caption text-[var(--text-muted)]"
          >
            {t("search.torrent.details")}
          </a>
        )}
        <DownloadButton
          hit={resource}
          keyword={keyword}
          className="btn-accent flex h-7 items-center rounded-full px-3 text-caption font-medium"
        />
      </div>
    </div>
  );
}

type ResourceTab =
  | {
      kind: "pan";
      key: string;
      label: string;
      type: string;
      count: number;
      resources: Re0Resource[];
    }
  | {
      kind: "site";
      key: string;
      label: string;
      siteId: string;
      count: number;
      resources: TorrentHit[];
    };

/**
 * 媒体详情页的资源面板：
 * - Re0（NanShare）：按网盘分类，只读展示，不解锁、不转存；
 * - 内置资源站点：按当前片名自动搜索（不写搜索历史），按站点分类展示，可直接下载。
 */
export function Re0Resources({
  tmdbId,
  mediaType,
  keyword,
  also = [],
  canSearch = false,
}: {
  tmdbId?: number;
  mediaType: "movie" | "tv";
  keyword?: string;
  also?: string[];
  canSearch?: boolean;
}) {
  const t = useTranslations();
  const keywordText = keyword?.trim() ?? "";
  const alsoKey = also.join("\u0000");
  const [re0State, setRe0State] = useState<"loading" | "ready" | "hidden" | "failed">(
    tmdbId ? "loading" : "hidden",
  );
  const [re0Resources, setRe0Resources] = useState<Re0Resource[]>([]);
  const [sitesState, setSitesState] = useState<"disabled" | "loading" | "ready" | "failed">(
    canSearch && keywordText ? "loading" : "disabled",
  );
  const [siteItems, setSiteItems] = useState<TorrentHit[]>([]);
  const [siteStatuses, setSiteStatuses] = useState<SiteSearchStatus[]>([]);
  const [activeKey, setActiveKey] = useState("");

  useEffect(() => {
    if (!tmdbId) {
      setRe0State("hidden");
      return;
    }
    const controller = new AbortController();
    setRe0State("loading");
    (async () => {
      try {
        const status = await getNanShareStatus(controller.signal);
        if (!status.enabled || !status.configured) {
          if (!controller.signal.aborted) setRe0State("hidden");
          return;
        }
        const result = await searchRe0(tmdbId, mediaType, controller.signal);
        if (controller.signal.aborted) return;
        setRe0Resources(result.resources ?? []);
        setRe0State("ready");
      } catch {
        if (!controller.signal.aborted) setRe0State("failed");
      }
    })();
    return () => controller.abort();
  }, [tmdbId, mediaType]);

  useEffect(() => {
    if (!canSearch || !keywordText) {
      setSitesState("disabled");
      setSiteItems([]);
      setSiteStatuses([]);
      return;
    }
    const controller = new AbortController();
    setSitesState("loading");
    (async () => {
      try {
        const result = await searchTorrents(
          {
            keyword: keywordText,
            also: alsoKey ? alsoKey.split("\u0000") : undefined,
            scope: {
              label: null,
              categories: [mediaType],
              siteIds: [],
              posterMode: false,
              skipHistory: true,
            },
          },
          { signal: controller.signal },
        );
        if (controller.signal.aborted) return;
        setSiteItems(result.items ?? []);
        setSiteStatuses(result.sites ?? []);
        setSitesState("ready");
      } catch {
        if (!controller.signal.aborted) setSitesState("failed");
      }
    })();
    return () => controller.abort();
  }, [canSearch, keywordText, alsoKey, mediaType]);

  if (re0State === "hidden" && sitesState === "disabled") return null;

  const panGroups =
    re0State === "ready" ? groupRe0Resources(re0Resources, t("media.re0.otherPan")) : [];
  const siteGroups = sitesState === "ready" ? groupSiteResources(siteItems, siteStatuses) : [];
  const tabs: ResourceTab[] = [
    ...panGroups.map((group) => ({
      kind: "pan" as const,
      key: group.key,
      label: group.label,
      type: group.type,
      count: group.resources.length,
      resources: group.resources,
    })),
    ...siteGroups.map((group) => ({
      kind: "site" as const,
      key: group.key,
      label: group.label,
      siteId: group.siteId,
      count: group.resources.length,
      resources: group.resources,
    })),
  ];
  const activeTab = tabs.find((tab) => tab.key === activeKey) ?? tabs[0];
  const loading =
    tabs.length === 0 &&
    ((Boolean(tmdbId) && re0State === "loading") || sitesState === "loading");
  const sitesFailed =
    sitesState === "failed" ||
    (sitesState === "ready" &&
      siteItems.length === 0 &&
      siteStatuses.length > 0 &&
      siteStatuses.every((status) => Boolean(status.error)));
  const failed = tabs.length === 0 && (re0State === "failed" || sitesFailed);

  return (
    <section className="space-y-3">
      <div className="px-1">
        <h2 className="text-body font-semibold text-[var(--text)]">{t("media.re0.title")}</h2>
      </div>
      {loading && (
        <p className="px-1 text-sub text-[var(--text-muted)]">{t("media.re0.loading")}</p>
      )}
      {failed && (
        <p className="px-1 text-sub text-[var(--danger)]">{t("media.re0.failed")}</p>
      )}
      {tabs.length === 0 && !loading && !failed && (
        <p className="px-1 text-sub text-[var(--text-muted)]">{t("media.re0.empty")}</p>
      )}
      {tabs.length > 0 && activeTab && (
        <div className="space-y-3">
          <div role="tablist" aria-label={t("media.re0.title")} className="flex flex-wrap gap-1.5 px-1">
            {tabs.map((tab) => {
              const active = tab.key === activeTab.key;
              return (
                <button
                  key={tab.key}
                  type="button"
                  role="tab"
                  aria-selected={active}
                  aria-controls="title-resource-list"
                  onClick={() => setActiveKey(tab.key)}
                  className={`flex items-center gap-1.5 rounded-full px-3.5 py-1.5 text-sub font-medium transition-colors ${
                    active
                      ? "bg-white/[0.14] text-white"
                      : "text-[var(--text-muted)] hover:bg-white/[0.07] hover:text-[var(--text)]"
                  }`}
                >
                  {tab.kind === "pan" ? (
                    <PanIcon type={tab.type} />
                  ) : (
                    <SiteIcon siteId={tab.siteId} />
                  )}
                  {tab.label}
                  <span className={`tnum ${active ? "text-white/70" : "text-[var(--text-faint)]"}`}>
                    {tab.count}
                  </span>
                </button>
              );
            })}
          </div>
          <div
            id="title-resource-list"
            role="tabpanel"
            className="css-glass divide-y divide-[var(--line)] !rounded-xl"
          >
            {activeTab.kind === "pan"
              ? activeTab.resources.map((resource) => (
                  <Re0ResourceRow key={resource.key} resource={resource} />
                ))
              : activeTab.resources.map((resource) => (
                  <SiteResourceRow
                    key={`${resource.site_id}:${resource.torrent_id}`}
                    resource={resource}
                    keyword={keywordText}
                  />
                ))}
          </div>
        </div>
      )}
    </section>
  );
}
