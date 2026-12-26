"use client";

import { useTranslations } from "next-intl";
import { useEffect, useState } from "react";

import { getNanShareStatus, searchRe0, type Re0Resource } from "@/lib/api/nanshare";

function stringList(value: unknown): string[] {
  if (Array.isArray(value)) {
    return value.filter((item): item is string => typeof item === "string" && item.trim() !== "");
  }
  if (typeof value === "string" && value.trim() !== "") return [value];
  return [];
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

const PAN_ICON_SRC: Record<string, string> = {
  "115": "/pan-icons/115.png",
  "123": "/pan-icons/123.png",
  quark: "/pan-icons/quark.png",
  cloud189: "/pan-icons/cloud189.png",
  guangya: "/pan-icons/guangya.png",
};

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
  const resolutions = stringList(resource.video_resolution);
  const sources = stringList(resource.resource_sources);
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
        <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-caption text-[var(--text-faint)]">
          {resource.share_size && <span>{resource.share_size}</span>}
          {resolutions.length > 0 && <span>{resolutions.join(" / ")}</span>}
          {sources.length > 0 && <span>{sources.join(" / ")}</span>}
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

/** 媒体详情页的 Re0 资源只读面板：按 TMDB ID 查 NanShare，不解锁、不转存。 */
export function Re0Resources({
  tmdbId,
  mediaType,
}: {
  tmdbId: number;
  mediaType: "movie" | "tv";
}) {
  const t = useTranslations();
  const [state, setState] = useState<"loading" | "ready" | "hidden" | "failed">("loading");
  const [account, setAccount] = useState("");
  const [resources, setResources] = useState<Re0Resource[]>([]);
  const [activePan, setActivePan] = useState("");

  useEffect(() => {
    const controller = new AbortController();
    setState("loading");
    (async () => {
      try {
        const status = await getNanShareStatus(controller.signal);
        if (!status.enabled || !status.configured) {
          if (!controller.signal.aborted) setState("hidden");
          return;
        }
        const result = await searchRe0(tmdbId, mediaType, controller.signal);
        if (controller.signal.aborted) return;
        setAccount(result.account_name || status.account_name);
        setResources(result.resources ?? []);
        setState("ready");
      } catch {
        if (!controller.signal.aborted) setState("failed");
      }
    })();
    return () => controller.abort();
  }, [tmdbId, mediaType]);

  if (state === "hidden") return null;

  const groups =
    state === "ready" ? groupRe0Resources(resources, t("media.re0.otherPan")) : [];
  const activeGroup = groups.find((group) => group.key === activePan) ?? groups[0];

  return (
    <section className="space-y-3">
      <div className="px-1">
        <h2 className="text-body font-semibold text-[var(--text)]">{t("media.re0.title")}</h2>
        <p className="mt-1 text-caption leading-5 text-[var(--text-faint)]">
          {t("media.re0.hint")}
          {account ? ` · ${account}` : ""}
        </p>
      </div>
      {state === "loading" && (
        <p className="px-1 text-sub text-[var(--text-muted)]">{t("media.re0.loading")}</p>
      )}
      {state === "failed" && (
        <p className="px-1 text-sub text-[var(--danger)]">{t("media.re0.failed")}</p>
      )}
      {state === "ready" && resources.length === 0 && (
        <p className="px-1 text-sub text-[var(--text-muted)]">{t("media.re0.empty")}</p>
      )}
      {state === "ready" && resources.length > 0 && activeGroup && (
        <div className="space-y-3">
          <div role="tablist" aria-label={t("media.re0.title")} className="flex flex-wrap gap-1.5 px-1">
            {groups.map((group) => {
              const active = group.key === activeGroup.key;
              return (
                <button
                  key={group.key}
                  type="button"
                  role="tab"
                  aria-selected={active}
                  aria-controls="re0-resource-list"
                  onClick={() => setActivePan(group.key)}
                  className={`flex items-center gap-1.5 rounded-full px-3.5 py-1.5 text-sub font-medium transition-colors ${
                    active
                      ? "bg-white/[0.14] text-white"
                      : "text-[var(--text-muted)] hover:bg-white/[0.07] hover:text-[var(--text)]"
                  }`}
                >
                  <PanIcon type={group.type} />
                  {group.label}
                  <span className={`tnum ${active ? "text-white/70" : "text-[var(--text-faint)]"}`}>
                    {group.resources.length}
                  </span>
                </button>
              );
            })}
          </div>
          <div
            id="re0-resource-list"
            role="tabpanel"
            className="css-glass divide-y divide-[var(--line)] !rounded-xl"
          >
            {activeGroup.resources.map((resource) => (
              <Re0ResourceRow key={resource.key} resource={resource} />
            ))}
          </div>
        </div>
      )}
    </section>
  );
}
