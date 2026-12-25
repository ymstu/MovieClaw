"use client";

import { useLocale, useTranslations } from "next-intl";

import {
  useCallback,
  useEffect,
  useId,
  useLayoutEffect,
  useRef,
  useState,
} from "react";

import { ServerIcon } from "@/components/icons";
import { fetchProcessResources, type ProcessResourcesView } from "@/lib/api/resources";
import { formatBytes, formatNumber } from "@/lib/format";
import { useVisiblePolling } from "@/lib/use-visible-polling";

const POLL_INTERVAL_MS = 5_000;
/** 5 秒一次采样，保留最近 5 分钟（60 个点）的曲线。 */
const HISTORY_LIMIT = 60;
const CHART_HEIGHT = 64;
const CHART_PAD_Y = 6;

interface ResourceSample {
  cpu_percent: number;
  memory_bytes: number;
}

function useProcessResourceHistory(enabled: boolean): {
  current: ProcessResourcesView | null;
  samples: ResourceSample[];
} {
  const [current, setCurrent] = useState<ProcessResourcesView | null>(null);
  const [samples, setSamples] = useState<ResourceSample[]>([]);
  const refresh = useCallback(() => {
    if (!enabled) return;
    void fetchProcessResources()
      .then((next) => {
        setCurrent(next);
        setSamples((previous) =>
          [
            ...previous,
            { cpu_percent: next.cpu_percent, memory_bytes: next.memory_bytes },
          ].slice(-HISTORY_LIMIT),
        );
      })
      .catch(() => undefined);
  }, [enabled]);

  useVisiblePolling(refresh, enabled ? POLL_INTERVAL_MS : null, { leading: true });
  useEffect(() => {
    if (!enabled) {
      setCurrent(null);
      setSamples([]);
    }
  }, [enabled]);
  return { current, samples };
}

/** 容器宽度：曲线按真实像素画，线宽才不会被横向拉伸。 */
function useElementWidth<T extends HTMLElement>(): [React.RefObject<T | null>, number] {
  const ref = useRef<T | null>(null);
  const [width, setWidth] = useState(0);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    setWidth(el.clientWidth);
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(([entry]) => setWidth(entry.contentRect.width));
    observer.observe(el);
    return () => observer.disconnect();
  }, []);
  return [ref, width];
}

/** 平滑折线：控制点落在原数据点上，曲线不会越过数据范围。 */
function curvePath(points: [number, number][]): string {
  if (points.length === 0) return "";
  let d = `M ${points[0][0].toFixed(1)} ${points[0][1].toFixed(1)}`;
  for (let i = 0; i < points.length - 1; i += 1) {
    const [cx, cy] = points[i];
    const [nx, ny] = points[i + 1];
    d += ` Q ${cx.toFixed(1)} ${cy.toFixed(1)} ${((cx + nx) / 2).toFixed(1)} ${((cy + ny) / 2).toFixed(1)}`;
  }
  const last = points[points.length - 1];
  d += ` L ${last[0].toFixed(1)} ${last[1].toFixed(1)}`;
  return d;
}

function ResourceCurve({
  values,
  domain,
  color,
  ariaLabel,
}: {
  values: number[];
  domain: { min: number; max: number };
  color: string;
  ariaLabel: string;
}) {
  const [ref, width] = useElementWidth<HTMLDivElement>();
  const gradientId = `resource-curve-${useId().replace(/[^a-zA-Z0-9_-]/g, "")}`;
  const height = CHART_HEIGHT;
  const innerHeight = height - CHART_PAD_Y * 2;
  const span = Math.max(domain.max - domain.min, 1e-6);
  const x = (index: number) =>
    values.length <= 1 ? width / 2 : (index / (values.length - 1)) * width;
  const y = (value: number) =>
    CHART_PAD_Y + innerHeight - ((value - domain.min) / span) * innerHeight;
  const points = values.map((value, index) => [x(index), y(value)] as [number, number]);
  const line = curvePath(points);
  const lastPoint = points[points.length - 1];
  const area =
    points.length > 1
      ? `${line} L ${lastPoint[0].toFixed(1)} ${height} L ${points[0][0].toFixed(1)} ${height} Z`
      : "";

  return (
    <div ref={ref} className="mt-2" role="img" aria-label={ariaLabel}>
      {width > 0 && values.length > 0 && (
        <svg width={width} height={height} className="block overflow-visible">
          <defs>
            <linearGradient id={gradientId} x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" stopColor={color} stopOpacity={0.24} />
              <stop offset="100%" stopColor={color} stopOpacity={0} />
            </linearGradient>
          </defs>
          {[0, 0.5, 1].map((ratio) => (
            <line
              key={ratio}
              x1={0}
              x2={width}
              y1={CHART_PAD_Y + innerHeight * ratio}
              y2={CHART_PAD_Y + innerHeight * ratio}
              stroke="rgba(255,255,255,0.07)"
            />
          ))}
          {area && <path d={area} fill={`url(#${gradientId})`} />}
          {points.length > 1 && (
            <path
              d={line}
              fill="none"
              stroke={color}
              strokeWidth={1.8}
              strokeLinecap="round"
              strokeLinejoin="round"
            />
          )}
          <circle
            cx={lastPoint[0]}
            cy={lastPoint[1]}
            r={2.6}
            fill={color}
            stroke="rgba(10,12,18,0.9)"
            strokeWidth={1.2}
          />
        </svg>
      )}
    </div>
  );
}

function ResourceCard({
  title,
  value,
  ariaLabel,
  values,
  domain,
  color,
}: {
  title: string;
  value: string;
  ariaLabel: string;
  values: number[];
  domain: { min: number; max: number };
  color: string;
}) {
  return (
    <div
      className="rounded-2xl border border-white/[0.08] bg-white/[0.03] px-4 py-3.5 max-md:px-3.5"
      aria-label={ariaLabel}
    >
      <p className="text-caption font-medium text-white/55">{title}</p>
      <p className="mt-1.5 whitespace-nowrap leading-none">
        <span className="tnum text-[26px] font-bold tracking-tight text-white">{value}</span>
      </p>
      <ResourceCurve values={values} domain={domain} color={color} ariaLabel={ariaLabel} />
    </div>
  );
}

/** 活动页顶部的后端进程 CPU / 内存曲线卡片；读取失败时静默隐藏，不打断活动流。 */
export function ProcessResourceCards({
  enabled,
  className = "",
}: {
  enabled: boolean;
  className?: string;
}) {
  const t = useTranslations();
  const locale = useLocale();
  const { current, samples } = useProcessResourceHistory(enabled);
  if (!enabled || !current) return null;

  const percent = formatNumber(
    current.cpu_percent,
    { minimumFractionDigits: 1, maximumFractionDigits: 1 },
    locale,
  );
  const memoryLabel = formatBytes(current.memory_bytes);
  const cpuValues = samples.map((sample) => sample.cpu_percent);
  const memoryValues = samples.map((sample) => sample.memory_bytes);
  const memoryMin = Math.min(...memoryValues);
  const memoryMax = Math.max(...memoryValues);
  const memoryPad =
    memoryMax > memoryMin ? (memoryMax - memoryMin) * 0.15 : Math.max(memoryMax * 0.02, 1);
  const memoryDomain = {
    min: Math.max(0, memoryMin - memoryPad),
    max: memoryMax + memoryPad,
  };

  return (
    <section className={className} aria-label={t("activity.overview.resourcesLabel")}>
      <div className="mb-2 flex items-center gap-1.5 px-1">
        <ServerIcon className="size-3.5 shrink-0 text-[var(--text-faint)]" />
        <h2 className="text-body font-semibold text-[var(--text)]">
          {t("activity.overview.resourcesTitle")}
        </h2>
        <span className="text-caption text-[var(--text-faint)]">
          {t("activity.overview.resourcesWindow")}
        </span>
      </div>
      <div className="grid gap-3 sm:grid-cols-2">
        <ResourceCard
          title={t("activity.overview.cpuCardTitle")}
          value={`${percent}%`}
          ariaLabel={t("activity.overview.cpuUsage", { percent })}
          values={cpuValues}
          domain={{ min: 0, max: 100 }}
          color="var(--info)"
        />
        <ResourceCard
          title={t("activity.overview.memoryCardTitle")}
          value={memoryLabel}
          ariaLabel={t("activity.overview.memoryUsage", { size: memoryLabel })}
          values={memoryValues}
          domain={memoryDomain}
          color="var(--ok)"
        />
      </div>
    </section>
  );
}
