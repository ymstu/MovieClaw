"use client";

import { useLocale, useTranslations } from "next-intl";
import { useEffect, useState } from "react";

import { GlobeIcon, SearchIcon, XIcon } from "@/components/icons";
import { useToast } from "@/components/feedback";
import { Modal } from "@/components/modal";
import { CloudImportButton } from "@/components/cloud-import-dialog";
import { DownloadButton } from "@/components/torrent-download-button";
import { importLibraryShare, listLibraries, type MediaLibrary } from "@/lib/api/libraries";
import { resolveSiteDownload, type ResolvedSiteDownload } from "@/lib/api/sites";
import {
  fetchRe0ShareFiles,
  getNanShareStatus,
  searchRe0,
  type Re0Resource,
} from "@/lib/api/nanshare";
import {
  getPanSouStatus,
  searchPanSou,
  type PanSouResource,
} from "@/lib/api/pansou";
import { listStorageAccounts, type StorageAccount } from "@/lib/api/storage-accounts";
import { useSession } from "@/lib/session";
import {
  streamSearchTorrents,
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

function searchableText(value: unknown): string {
  if (value == null) return "";
  if (typeof value === "string") return value;
  if (typeof value === "number" || typeof value === "boolean") return String(value);
  if (Array.isArray(value)) return value.map(searchableText).join(" ");
  if (typeof value === "object") {
    return Object.values(value as Record<string, unknown>).map(searchableText).join(" ");
  }
  return "";
}

const RESOURCE_FILTER_TAGS = [
  { key: "uhd", labelKey: "media.re0.filterTags.uhd", matches: ["4k", "2160p"] },
  { key: "fps60", labelKey: "media.re0.filterTags.fps60", matches: ["60fps"] },
  { key: "sdr", labelKey: "media.re0.filterTags.sdr", matches: ["sdr"] },
  { key: "hdr", labelKey: "media.re0.filterTags.hdr", matches: ["hdr"] },
  { key: "dolby", labelKey: "media.re0.filterTags.dolby", matches: ["杜比", "dolby", "dv", "dovi"] },
  { key: "highBitrate", labelKey: "media.re0.filterTags.highBitrate", matches: ["高码", "bitrate"] },
] as const;

function filterQueryTokens(query: string): string[] {
  return query.trim().toLowerCase().split(/\s+/).filter(Boolean);
}

function matchesResourceQuery(text: string, query: string): boolean {
  const tokens = filterQueryTokens(query);
  if (tokens.length === 0) return true;
  const haystack = text.toLowerCase();
  return tokens.every((token) => {
    const tag = RESOURCE_FILTER_TAGS.find((candidate) =>
      candidate.matches.some((match) => match === token),
    );
    const needles = tag ? tag.matches : [token];
    return needles.some((needle) => haystack.includes(needle));
  });
}

function re0SearchText(resource: Re0Resource): string {
  return [
    resource.name,
    resource.title,
    resource.key,
    resource.pan_label,
    resource.publisher,
    resource.share_size,
    resource.publish_time,
    ...re0FormatLabels(resource),
  ]
    .filter(Boolean)
    .join(" ");
}

function panSouSearchText(resource: PanSouResource): string {
  return [
    resource.title,
    resource.name,
    resource.content,
    resource.pan_label,
    resource.source,
    resource.publish_time,
    resource.password,
    ...stringList(resource.tags),
  ]
    .filter(Boolean)
    .join(" ");
}

function siteSearchText(resource: TorrentHit): string {
  return [
    resource.title,
    resource.subtitle,
    resource.site_name,
    resource.size,
    searchableText(resource.attrs),
  ]
    .filter(Boolean)
    .join(" ");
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
  tianyi: 3,
  guangya: 4,
  ed2k: 5,
  aliyun: 6,
  baidu: 7,
  uc: 8,
  xunlei: 9,
  pikpak: 10,
  mobile: 11,
  magnet: 12,
  others: 13,
};

const PANSOU_LABEL_KEYS: Record<string, string> = {
  "115": "pan115",
  "123": "pan123",
  quark: "quark",
  baidu: "baidu",
  aliyun: "aliyun",
  cloud189: "cloud189",
  tianyi: "tianyi",
  guangya: "guangya",
  uc: "uc",
  xunlei: "xunlei",
  pikpak: "pikpak",
  mobile: "mobile",
  ed2k: "ed2k",
  magnet: "magnet",
  others: "others",
};

type Translator = ReturnType<typeof useTranslations>;

function panSouTypeLabel(t: Translator, type: string, fallback: string): string {
  const key = PANSOU_LABEL_KEYS[type];
  if (key) {
    return t(`media.pansou.panTypes.${key}` as never);
  }
  return fallback || type;
}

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
  panType?: string;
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

const PAN_ICON_ALIASES: Record<string, string> = {
  tianyi: "cloud189",
};

function PanIcon({ type }: { type: string }) {
  const src = PAN_ICON_SRC[type] ?? PAN_ICON_SRC[PAN_ICON_ALIASES[type]];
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

export interface PanSouPanGroup {
  key: string;
  type: string;
  label: string;
  resources: PanSouResource[];
}

/** 按网盘分组盘搜结果，网盘类型顺序与 Re0 一致。 */
export function groupPanSouResources(
  resources: PanSouResource[],
  labelFor: (type: string, fallback: string) => string,
  sourceLabel?: string,
): PanSouPanGroup[] {
  const groups = new Map<string, PanSouPanGroup & { order: number }>();
  for (const resource of resources) {
    const rawType = (resource.pan_type ?? "").trim();
    const type = rawType.toLowerCase();
    const rawLabel = (resource.pan_label ?? "").trim();
    const key = type ? `type:${type}` : rawLabel ? `label:${rawLabel.toLowerCase()}` : "other";
    let group = groups.get(key);
    if (!group) {
      const baseLabel = labelFor(type, rawLabel);
      group = {
        key: `pansou:${key}`,
        label: sourceLabel ? `${sourceLabel} · ${baseLabel}` : baseLabel,
        type,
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
    const siteLabel = siteNames.get(siteId) || resources[0].site_name || siteId;
    const buckets = new Map<string, { type: string; label: string; resources: TorrentHit[] }>();
    const bucketOrder: string[] = [];
    for (const resource of resources) {
      const rawType = (resource.pan_type ?? "").trim().toLowerCase();
      const rawLabel = (resource.pan_label ?? "").trim();
      const key = rawType ? `type:${rawType}` : rawLabel ? `label:${rawLabel.toLowerCase()}` : "";
      let bucket = buckets.get(key);
      if (!bucket) {
        const type = rawType || PAN_LABEL_TYPES[rawLabel.toLowerCase()] || "";
        const label = PAN_TYPE_LABELS[type] || rawLabel || rawType;
        bucket = { type, label, resources: [] };
        buckets.set(key, bucket);
        bucketOrder.push(key);
      }
      bucket.resources.push(resource);
    }
    for (const key of bucketOrder) {
      const bucket = buckets.get(key)!;
      groups.push({
        key: key ? `site:${siteId}:${key}` : `site:${siteId}`,
        siteId,
        label: key ? `${siteLabel}${bucket.label}` : siteLabel,
        panType: key ? bucket.type : undefined,
        resources: bucket.resources,
      });
    }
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

function unlockedUsersText(value: Re0Resource["unlocked_users_count"]): string | null {
  if (typeof value === "number") {
    return Number.isFinite(value) ? String(value) : null;
  }
  if (typeof value === "string" && value.trim() !== "") return value.trim();
  return null;
}

function resourceLinks(resource: Re0Resource): string[] {
  const links = stringList(resource.links);
  if (links.length > 0) return links;
  const fallback = (resource.media_url ?? "").trim();
  if (/^https?:\/\/([a-z0-9-]+\.)*(115|115cdn|anxia)\.(com|cn)\//i.test(fallback)) {
    return [fallback];
  }
  return [];
}

/** Re0 search usually omits the 115 share link; share-files returns share_code/receive_code after unlock. */
export function shareLinksFromRe0Files(
  files: { extra?: Record<string, unknown> }[],
): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  for (const file of files) {
    const extra = file.extra ?? {};
    const codeRaw = extra.share_code;
    const code =
      typeof codeRaw === "string" || typeof codeRaw === "number"
        ? String(codeRaw).trim()
        : "";
    if (!code) continue;
    const pwdRaw = extra.receive_code;
    const pwd =
      typeof pwdRaw === "string" || typeof pwdRaw === "number"
        ? String(pwdRaw).trim()
        : "";
    const link = `https://115.com/s/${code}${pwd ? `?password=${encodeURIComponent(pwd)}` : ""}`;
    if (!seen.has(link)) {
      seen.add(link);
      out.push(link);
    }
  }
  return out;
}

function Re0ResourceRow({
  resource,
  mediaType,
  tmdbId,
  canImport,
}: {
  resource: Re0Resource;
  mediaType: "movie" | "tv";
  tmdbId?: number;
  canImport: boolean;
}) {
  const t = useTranslations();
  const [importOpen, setImportOpen] = useState(false);
  const panType = (resource.pan_type ?? "").toLowerCase();
  const is115 = panType === "115";
  const isQuark = panType === "quark";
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
  const unlockedUsers = unlockedUsersText(resource.unlocked_users_count);
  return (
    <div className="flex flex-wrap items-start gap-x-4 gap-y-2 px-4 py-3">
      <div className="min-w-0 flex-1 basis-64">
        <span className="text-body font-medium text-[var(--text)]">{title}</span>
        <LabelChips labels={labels} />
        <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-caption text-[var(--text-faint)]">
          {resource.share_size && <span>{resource.share_size}</span>}
          {unlockedUsers && (
            <span>{t("media.re0.unlockedUsers", { count: unlockedUsers })}</span>
          )}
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
        {canImport && is115 && (
          <button
            type="button"
            onClick={() => setImportOpen(true)}
            className="btn-accent flex h-7 items-center rounded-full px-3 text-caption font-medium"
          >
            {t("media.re0.addToLibrary")}
          </button>
        )}
        {canImport && isQuark && resource.slug && (
          <CloudImportButton
            source={{
              nanshare_slug: resource.slug,
              nanshare_source: resource.source,
              pan_type: "quark",
              nanshare_links: stringList(resource.links),
              title,
            }}
            keyword={title}
            tmdbId={tmdbId}
            mediaType={mediaType}
            label={t("media.re0.addToLibrary")}
            className="btn-accent flex h-7 items-center rounded-full px-3 text-caption font-medium"
          />
        )}
      </div>
      {importOpen && (
        <AddToLibraryDialog
          resource={resource}
          mediaType={mediaType}
          tmdbId={tmdbId}
          onClose={() => setImportOpen(false)}
        />
      )}
    </div>
  );
}

function AddToLibraryDialog({
  resource,
  mediaType,
  tmdbId,
  onClose,
}: {
  resource: Re0Resource;
  mediaType: "movie" | "tv";
  tmdbId?: number;
  onClose: () => void;
}) {
  const t = useTranslations();
  const [libraries, setLibraries] = useState<MediaLibrary[] | null>(null);
  const [accounts, setAccounts] = useState<StorageAccount[] | null>(null);
  const [libraryId, setLibraryId] = useState<number | "">("");
  const [accountId, setAccountId] = useState<number | "">("");
  const [phase, setPhase] = useState<"idle" | "unlocking" | "importing">("idle");
  const [error, setError] = useState<string | null>(null);
  const [done, setDone] = useState<string | null>(null);
  const links = resourceLinks(resource);
  const points = Number(resource.unlock_points);
  const needsUnlock = !resource.is_unlocked;

  useEffect(() => {
    let cancelled = false;
    void Promise.all([
      listLibraries().catch(() => [] as MediaLibrary[]),
      listStorageAccounts().catch(() => [] as StorageAccount[]),
    ]).then(([libs, accs]) => {
      if (cancelled) return;
      const eligible = libs.filter(
        (lib) =>
          lib.kind === mediaType &&
          (lib.source === "tmdb" || lib.source === "") &&
          lib.viewer_access !== false,
      );
      setLibraries(eligible);
      setAccounts(accs.filter((acc) => acc.provider === "115"));
      const preferred =
        eligible.find((lib) => lib.is_virtual) ?? eligible.find((lib) => lib.is_default) ?? eligible[0];
      if (preferred) setLibraryId(preferred.id);
      if (accs.length > 0) setAccountId(accs.find((acc) => acc.status === "ok")?.id ?? accs[0].id);
    });
    return () => {
      cancelled = true;
    };
  }, [mediaType]);

  const submit = () => {
    if (phase !== "idle") return;
    if (links.length === 0 && !resource.slug) {
      setError(t("media.re0.noLinks"));
      return;
    }
    if (libraryId === "") {
      setError(t("media.re0.chooseLibrary"));
      return;
    }
    if (accountId === "") {
      setError(t("media.re0.chooseAccount"));
      return;
    }
    setError(null);
    setPhase("unlocking");
    void (async () => {
      try {
        const resolved = await fetchRe0ShareFiles({
          source: resource.source || "hdhive",
          pan_type: "115",
          links,
          slug: resource.slug,
        });
        const importLinks = links.length > 0 ? links : shareLinksFromRe0Files(resolved.files);
        if (importLinks.length === 0) {
          throw new Error(t("media.re0.noLinks"));
        }
        setPhase("importing");
        await importLibraryShare(libraryId, {
          provider: "115",
          account_id: accountId,
          links: importLinks,
          title: resource.name || resource.title || resource.key,
          tmdb_id: tmdbId,
        });
        // The import runs as a background job; do not block the dialog waiting for it.
        setDone(t("media.re0.added"));
        setPhase("idle");
      } catch (e) {
        setError(t("media.re0.addFailed", { reason: (e as Error).message }));
        setPhase("idle");
      }
    })();
  };

  const loading = libraries === null || accounts === null;
  const noLibraries = libraries !== null && libraries.length === 0;
  const noAccounts = accounts !== null && accounts.length === 0;

  return (
    <Modal open onClose={onClose} label={t("media.re0.addDialogTitle")} width="lg">
      <div className="space-y-4 p-6">
        <div>
          <h2 className="text-title font-semibold text-white">{t("media.re0.addDialogTitle")}</h2>
          <p className="mt-1 truncate text-caption text-[var(--text-muted)]">
            {resource.name || resource.title || resource.key}
          </p>
        </div>
        {done !== null ? (
          <>
            <p className="rounded-lg border border-[var(--ok)]/25 bg-[var(--ok)]/10 px-3.5 py-3 text-ui leading-6 text-[var(--text)]">
              {done}
            </p>
            <div className="flex justify-end">
              <button type="button" onClick={onClose} className="btn-accent h-9 rounded-full px-5 text-ui font-semibold">
                {t("common.done")}
              </button>
            </div>
          </>
        ) : (
          <>
            {loading && (
              <p className="text-sub text-[var(--text-muted)]">{t("media.re0.adding")}</p>
            )}
            {noLibraries && <p className="text-sub text-[var(--warn)]">{t("media.re0.noLibraries")}</p>}
            {noAccounts && <p className="text-sub text-[var(--warn)]">{t("media.re0.noAccounts")}</p>}
            {!loading && !noLibraries && (
              <div>
                <label className="mb-1.5 block text-caption font-medium text-[var(--text-muted)]">
                  {t("media.re0.selectLibrary")}
                </label>
                <select
                  value={libraryId}
                  onChange={(e) => setLibraryId(Number(e.target.value))}
                  className="field-shell w-full rounded-lg border border-white/[0.08] bg-black/25 px-3 py-2 text-ui text-[var(--text)] outline-none"
                >
                  {(libraries ?? []).map((lib) => (
                    <option key={lib.id} value={lib.id}>
                      {lib.name}
                      {lib.is_virtual ? ` · ${t("library.form.virtualBadge")}` : ""}
                    </option>
                  ))}
                </select>
              </div>
            )}
            {!loading && !noAccounts && (
              <div>
                <label className="mb-1.5 block text-caption font-medium text-[var(--text-muted)]">
                  {t("media.re0.selectAccount")}
                </label>
                <select
                  value={accountId}
                  onChange={(e) => setAccountId(Number(e.target.value))}
                  className="field-shell w-full rounded-lg border border-white/[0.08] bg-black/25 px-3 py-2 text-ui text-[var(--text)] outline-none"
                >
                  {(accounts ?? []).map((acc) => (
                    <option key={acc.id} value={acc.id}>
                      {acc.name}
                      {acc.user_name ? ` (${acc.user_name})` : ""}
                    </option>
                  ))}
                </select>
              </div>
            )}
            {needsUnlock && (
              <p className="rounded-lg border border-[var(--warn)]/30 bg-[var(--warn)]/[0.08] px-3.5 py-2.5 text-caption leading-5 text-[var(--text-muted)]">
                {Number.isFinite(points) && points > 0
                  ? t("media.re0.unlockWarning", { points })
                  : t("media.re0.unlockWarningFree")}
              </p>
            )}
            {error && (
              <p className="rounded-lg border border-red-400/25 bg-red-500/10 px-3.5 py-2.5 text-ui leading-6 text-red-200">
                {error}
              </p>
            )}
            <div className="flex justify-end gap-2">
              <button
                type="button"
                onClick={onClose}
                disabled={phase !== "idle"}
                className="btn-glass h-9 px-4 text-ui font-medium disabled:opacity-40"
              >
                {t("common.cancel")}
              </button>
              <button
                type="button"
                onClick={submit}
                disabled={phase !== "idle" || loading || noLibraries || noAccounts}
                className="btn-accent h-9 rounded-full px-5 text-ui font-semibold disabled:opacity-40"
              >
                {phase === "unlocking"
                  ? t("media.re0.unlocking")
                  : phase === "importing"
                    ? t("media.re0.importing")
                    : t("media.re0.confirmAdd")}
              </button>
            </div>
          </>
        )}
      </div>
    </Modal>
  );
}

function panSouLinks(resource: PanSouResource): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  const add = (raw?: string) => {
    const link = (raw ?? "").trim();
    if (!link || seen.has(link)) return;
    if (!/^(https?:\/\/|magnet:|ed2k:\/\/)/i.test(link)) return;
    seen.add(link);
    out.push(link);
  };
  add(resource.url);
  for (const link of stringList(resource.links)) add(link);
  return out;
}

function PanSouResourceRow({
  resource,
  keyword,
  mediaType,
  tmdbId,
}: {
  resource: PanSouResource;
  keyword?: string;
  mediaType?: "movie" | "tv";
  tmdbId?: number;
}) {
  const t = useTranslations();
  const title = resource.title || resource.name || resource.content || resource.key;
  const content = (resource.content ?? "").trim();
  const subtitle = content && content !== title ? content : "";
  const tags = stringList(resource.tags);
  const links = panSouLinks(resource);
  const quarkShareURL =
    links.find((link) => /pan\.quark\.cn\/s\//i.test(link)) ?? null;
  const published = (resource.publish_time ?? "").trim();
  const source = (resource.source ?? "").trim();
  return (
    <div className="flex flex-wrap items-start gap-x-4 gap-y-2 px-4 py-3">
      <div className="min-w-0 flex-1 basis-64">
        <span className="text-body font-medium text-[var(--text)]" title={title}>
          {title}
        </span>
        {subtitle && (
          <p className="mt-0.5 line-clamp-2 text-caption leading-5 text-[var(--text-muted)]">
            {subtitle}
          </p>
        )}
        <LabelChips labels={tags} />
        <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-caption text-[var(--text-faint)]">
          {source && <span>{source}</span>}
          {published && <span>{published}</span>}
        </div>
      </div>
      <div className="flex shrink-0 flex-wrap items-center justify-end gap-2">
        {resource.password && (
          <span className="rounded-full bg-white/[0.08] px-2 py-0.5 text-caption text-[var(--text-muted)]">
            {t("media.re0.panLinkExtra", { code: resource.password })}
          </span>
        )}
        {quarkShareURL && (
          <CloudImportButton
            source={{
              share_url: quarkShareURL,
              share_password: resource.password,
              title,
              pan_type: "quark",
            }}
            keyword={keyword}
            tmdbId={tmdbId}
            mediaType={mediaType}
            label={t("media.re0.addToLibrary")}
            className="btn-accent flex h-7 items-center rounded-full px-3 text-caption font-medium"
          />
        )}
        {links.length > 0 && (
          <a
            href={links[0]}
            target="_blank"
            rel="noreferrer"
            className="btn-accent flex h-7 items-center rounded-full px-3 text-caption font-medium"
          >
            {t("media.pansou.openLink")}
          </a>
        )}
      </div>
    </div>
  );
}

function SiteResourceRow({
  resource,
  keyword,
  mediaType,
  tmdbId,
}: {
  resource: TorrentHit;
  keyword: string;
  mediaType: "movie" | "tv";
  tmdbId?: number;
}) {
  const locale = useLocale();
  const t = useTranslations();
  const toast = useToast();
  const size = resource.size ?? (resource.size_bytes > 0 ? formatBytes(resource.size_bytes) : "");
  const published = resource.upload_time ? formatRelativeTime(resource.upload_time, locale) : "";
  const labels = stringList(resource.attrs?.site_labels);
  const panType = (resource.pan_type ?? "").trim().toLowerCase();
  const isPanResource = Boolean(panType || (resource.pan_label ?? "").trim());
  const [resolvingPanLink, setResolvingPanLink] = useState(false);
  const [panLink, setPanLink] = useState<ResolvedSiteDownload | null>(null);
  const resolvePanLink = () => {
    if (resolvingPanLink || !resource.detail_url) return;
    setResolvingPanLink(true);
    resolveSiteDownload(resource.site_id, resource.detail_url)
      .then((resolved) => setPanLink(resolved))
      .catch((error) => toast.error((error as Error).message))
      .finally(() => setResolvingPanLink(false));
  };
  return (
    <div className="flex flex-wrap items-start gap-x-4 gap-y-2 px-4 py-3">
      <div className="min-w-0 flex-1 basis-64">
        <span className="text-body font-medium text-[var(--text)]" title={resource.title}>
          {resource.title}
        </span>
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
        {isPanResource && resource.detail_url && (
          panLink ? (
            <a
              href={panLink.url}
              target="_blank"
              rel="noreferrer"
              className="btn-accent flex h-7 items-center rounded-full px-3 text-caption font-medium"
            >
              {t("media.re0.openPanLink")}
            </a>
          ) : (
            <button
              type="button"
              onClick={resolvePanLink}
              disabled={resolvingPanLink}
              className="btn-accent flex h-7 items-center rounded-full px-3 text-caption font-medium disabled:opacity-40"
            >
              {resolvingPanLink ? t("media.re0.resolvingPanLink") : t("media.re0.openPanLink")}
            </button>
          )
        )}
        {panLink?.extra && (
          <span className="text-caption text-[var(--text-muted)]">
            {t("media.re0.panLinkExtra", { code: panLink.extra })}
          </span>
        )}
        <CloudImportButton
          source={resource}
          keyword={keyword}
          tmdbId={tmdbId}
          mediaType={mediaType}
          label={t("media.re0.addToLibrary")}
          className="btn-accent flex h-7 items-center rounded-full px-3 text-caption font-medium"
        />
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
      kind: "pansou";
      key: string;
      label: string;
      type: string;
      count: number;
      resources: PanSouResource[];
    }
  | {
      kind: "site";
      key: string;
      label: string;
      siteId: string;
      panType?: string;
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
  const { session } = useSession();
  const canImport = session.role === "admin";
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
  const [pansouState, setPansouState] = useState<"disabled" | "loading" | "ready" | "failed">(
    canSearch && keywordText ? "loading" : "disabled",
  );
  const [pansouResources, setPansouResources] = useState<PanSouResource[]>([]);
  const [filterQuery, setFilterQuery] = useState("");
  const [selectedTags, setSelectedTags] = useState<string[]>([]);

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
      setPansouState("disabled");
      setPansouResources([]);
      return;
    }
    const controller = new AbortController();
    setPansouState("loading");
    setPansouResources([]);
    (async () => {
      try {
        const status = await getPanSouStatus(controller.signal);
        if (controller.signal.aborted) return;
        if (!status.enabled || !status.configured) {
          setPansouState("disabled");
          return;
        }
        const result = await searchPanSou(keywordText, controller.signal);
        if (controller.signal.aborted) return;
        setPansouResources(result.resources ?? []);
        setPansouState("ready");
      } catch {
        if (!controller.signal.aborted) setPansouState("failed");
      }
    })();
    return () => controller.abort();
  }, [canSearch, keywordText]);

  useEffect(() => {
    if (!canSearch || !keywordText) {
      setSitesState("disabled");
      setSiteItems([]);
      setSiteStatuses([]);
      return;
    }
    const controller = new AbortController();
    const upsertSiteStatus = (status: SiteSearchStatus) => {
      setSiteStatuses((prev) =>
        prev.some((site) => site.site_id === status.site_id)
          ? prev.map((site) => (site.site_id === status.site_id ? { ...site, ...status } : site))
          : [...prev, status],
      );
    };
    const also = alsoKey ? alsoKey.split("\u0000") : undefined;
    setSitesState("loading");
    setSiteItems([]);
    setSiteStatuses([]);
    streamSearchTorrents(
      {
        keyword: keywordText,
        also,
        scope: {
          label: null,
          categories: [mediaType],
          siteIds: [],
          posterMode: false,
          skipHistory: true,
        },
        includePan: true,
      },
      (event) => {
        if (controller.signal.aborted) return;
        switch (event.type) {
          case "site_result": {
            const data = event.data;
            setSiteItems((prev) => [...prev, ...data.items]);
            upsertSiteStatus({
              site_id: data.site_id,
              site_name: data.site_name,
              count: data.count,
              error: null,
              elapsed_ms: data.elapsed_ms,
            });
            break;
          }
          case "site_error": {
            const data = event.data;
            upsertSiteStatus({
              site_id: data.site_id,
              site_name: data.site_name,
              count: 0,
              error: data.error,
              elapsed_ms: data.elapsed_ms,
            });
            break;
          }
          case "done":
            setSitesState("ready");
            break;
          default:
            break;
        }
      },
      { signal: controller.signal },
    ).catch(() => {
      if (!controller.signal.aborted) setSitesState("failed");
    });
    return () => controller.abort();
  }, [canSearch, keywordText, alsoKey, mediaType]);

  if (re0State === "hidden" && sitesState === "disabled" && pansouState === "disabled") return null;

  const panGroups =
    re0State === "ready" ? groupRe0Resources(re0Resources, t("media.re0.otherPan")) : [];
  const pansouGroups =
    pansouState === "ready"
      ? groupPanSouResources(
          pansouResources,
          (type, fallback) =>
            type ? panSouTypeLabel(t, type, fallback || type) : fallback,
          t("media.pansou.source"),
        )
      : [];
  const siteGroups =
    sitesState === "disabled" ? [] : groupSiteResources(siteItems, siteStatuses);
  const tabs: ResourceTab[] = [
    ...panGroups.map((group) => ({
      kind: "pan" as const,
      key: group.key,
      label: group.label,
      type: group.type,
      count: group.resources.length,
      resources: group.resources,
    })),
    ...pansouGroups.map((group) => ({
      kind: "pansou" as const,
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
      panType: group.panType,
      count: group.resources.length,
      resources: group.resources,
    })),
  ];
  const activeTab = tabs.find((tab) => tab.key === activeKey) ?? tabs[0];
  const selectedTagQuery = RESOURCE_FILTER_TAGS.filter((tag) =>
    selectedTags.includes(tag.key),
  )
    .map((tag) => t(tag.labelKey))
    .join(" ");
  const activeQuery = [selectedTagQuery, filterQuery.trim()].filter(Boolean).join(" ");
  const queryTokens = filterQueryTokens(filterQuery);
  const panMatches =
    activeTab?.kind === "pan"
      ? activeTab.resources.filter((resource) =>
          matchesResourceQuery(re0SearchText(resource), activeQuery),
        )
      : [];
  const pansouMatches =
    activeTab?.kind === "pansou"
      ? activeTab.resources.filter((resource) =>
          matchesResourceQuery(panSouSearchText(resource), activeQuery),
        )
      : [];
  const siteMatches =
    activeTab?.kind === "site"
      ? activeTab.resources.filter((resource) =>
          matchesResourceQuery(siteSearchText(resource), activeQuery),
        )
      : [];
  const visibleCount = panMatches.length + pansouMatches.length + siteMatches.length;
  const loading =
    tabs.length === 0 &&
    ((Boolean(tmdbId) && re0State === "loading") ||
      sitesState === "loading" ||
      pansouState === "loading");
  const sitesFailed =
    sitesState === "failed" ||
    (sitesState === "ready" &&
      siteItems.length === 0 &&
      siteStatuses.length > 0 &&
      siteStatuses.every((status) => Boolean(status.error)));
  const failed =
    tabs.length === 0 &&
    (re0State === "failed" || sitesFailed || pansouState === "failed");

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
                  onClick={() => {
                    setActiveKey(tab.key);
                    setFilterQuery("");
                  }}
                  className={`flex items-center gap-1.5 rounded-full px-3.5 py-1.5 text-sub font-medium transition-colors ${
                    active
                      ? "bg-white/[0.14] text-white"
                      : "text-[var(--text-muted)] hover:bg-white/[0.07] hover:text-[var(--text)]"
                  }`}
                >
                  {tab.kind !== "site" ? (
                    <PanIcon type={tab.type} />
                  ) : tab.panType ? (
                    <PanIcon type={tab.panType} />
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
          <div className="flex flex-wrap items-center gap-2 px-1">
            <label className="flex min-h-9 w-full max-w-md flex-wrap items-center gap-1.5 rounded-full border border-white/[0.08] bg-white/[0.04] px-3 py-1.5 text-ui text-[var(--text-muted)] focus-within:border-[var(--accent)]/60">
              <SearchIcon className="size-4 shrink-0" />
              {RESOURCE_FILTER_TAGS.filter((tag) => selectedTags.includes(tag.key)).map((tag) => (
                <span
                  key={tag.key}
                  className="inline-flex h-6 shrink-0 items-center rounded-full border border-white/15 bg-white/[0.12] px-2 text-caption font-medium text-white"
                >
                  {t(tag.labelKey)}
                </span>
              ))}
              <input
                type="search"
                value={filterQuery}
                onChange={(e) => setFilterQuery(e.target.value)}
                placeholder={t("media.re0.searchPlaceholder")}
                aria-label={t("media.re0.searchLabel")}
                className="min-w-[5rem] flex-1 bg-transparent text-[var(--text)] outline-none placeholder:text-[var(--text-faint)] [&::-webkit-search-cancel-button]:hidden"
              />
              {(filterQuery || selectedTags.length > 0) && (
                <button
                  type="button"
                  aria-label={t("media.re0.clearSearch")}
                  onClick={() => {
                    setFilterQuery("");
                    setSelectedTags([]);
                  }}
                  className="grid size-5 shrink-0 place-items-center rounded-full hover:bg-white/[0.1]"
                >
                  <XIcon className="size-3" />
                </button>
              )}
            </label>
            <div
              role="group"
              aria-label={t("media.re0.quickFilters")}
              className="flex flex-wrap items-center gap-1.5"
            >
              {RESOURCE_FILTER_TAGS.map((tag) => {
                const label = t(tag.labelKey);
                const fromInput = queryTokens.some((token) =>
                  tag.matches.some((match) => match === token),
                );
                const active = selectedTags.includes(tag.key) || fromInput;
                return (
                  <button
                    key={tag.key}
                    type="button"
                    aria-pressed={active}
                    onClick={() => {
                      if (active) {
                        setSelectedTags((prev) => prev.filter((key) => key !== tag.key));
                        if (fromInput) {
                          setFilterQuery((prev) =>
                            filterQueryTokens(prev)
                              .filter((token) => !tag.matches.some((match) => match === token))
                              .join(" "),
                          );
                        }
                        return;
                      }
                      setSelectedTags((prev) => [...prev, tag.key]);
                    }}
                    className={`h-8 rounded-full border px-3 text-caption font-medium transition-colors ${
                      active
                        ? "border-white/20 bg-white/[0.15] text-white"
                        : "border-white/[0.07] bg-black/20 text-[var(--text-muted)] hover:border-white/15 hover:bg-white/[0.06] hover:text-white"
                    }`}
                  >
                    {label}
                  </button>
                );
              })}
            </div>
          </div>
          <div
            id="title-resource-list"
            role="tabpanel"
            className="css-glass divide-y divide-[var(--line)] !rounded-xl"
          >
            {visibleCount === 0 ? (
              <p className="px-4 py-8 text-center text-sub text-[var(--text-faint)]">
                {t("media.re0.noMatch")}
              </p>
            ) : activeTab.kind === "pan" ? (
              panMatches.map((resource) => (
                <Re0ResourceRow
                  key={resource.key}
                  resource={resource}
                  mediaType={mediaType}
                  tmdbId={tmdbId}
                  canImport={canImport}
                />
              ))
            ) : activeTab.kind === "pansou" ? (
              pansouMatches.map((resource) => (
                <PanSouResourceRow
                  key={resource.key}
                  resource={resource}
                  keyword={keywordText}
                  mediaType={mediaType}
                  tmdbId={tmdbId}
                />
              ))
            ) : (
              siteMatches.map((resource) => (
                <SiteResourceRow
                  key={`${resource.site_id}:${resource.torrent_id}`}
                  resource={resource}
                  keyword={keywordText}
                  mediaType={mediaType}
                  tmdbId={tmdbId}
                />
              ))
            )}
          </div>
        </div>
      )}
    </section>
  );
}
