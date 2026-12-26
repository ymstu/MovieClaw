"use client";

import { useLocale, useTranslations } from "next-intl";
import type { AppMessageKey } from "@/lib/i18n/translate";
import type { AppLocale } from "@/lib/i18n/negotiate";

import { useCallback, useEffect, useMemo, useState } from "react";

import { useToast } from "@/components/feedback";
import { Banner, ErrorBanner } from "@/components/cloud-push-ui";
import { CheckIcon, ServerIcon } from "@/components/icons";
import { SearchSection } from "@/components/search-settings";
import {
  SETTINGS_BUTTON_CLASS,
  SettingsEmpty,
  SettingsSection,
  SettingsTabs,
} from "@/components/settings-ui";
import { useTabParam } from "@/lib/use-tab-param";
import {
  type CatalogItem,
  type ConfiguredSite,
  type SiteStatus,
  listConfiguredSites,
  listSiteCatalog,
  reverifySite,
  setSiteEnabled,
} from "@/lib/api/sites";
import { formatRelativeTime } from "@/lib/time";

const TABS = [
  { id: "sites", label: "settings.sites.connectionsTab" },
  { id: "search", label: "settings.sites.searchTab" },
] as const;

type SiteTab = (typeof TABS)[number]["id"];

const STATUS_META: Record<SiteStatus, { label: AppMessageKey; color: string }> = {
  active: { label: "settings.sites.verified", color: "var(--ok)" },
  failed: { label: "settings.sites.failed", color: "var(--danger)" },
};

function fallbackItem(siteId: string): CatalogItem {
  return { site_id: siteId, display_name: siteId, base_url: "", supported_auth_types: [] };
}

export function SitesSectionSubtitle({ fallback, sites }: {
  fallback: string;
  sites: ConfiguredSite[] | null;
}) {
  const t = useTranslations();

  if (!sites || sites.length === 0) return <>{fallback}</>;
  const failed = sites.filter((s) => s.enabled && s.status === "failed").length;
  if (failed > 0) {
    return <>{t.rich("settings.sites.attentionSummary", {
      count: sites.length, failed,
      alert: (chunks) => <span className="font-medium text-[var(--danger)]">{chunks}</span>,
    })}</>;
  }
  return <>{t("settings.sites.healthySummary", { count: sites.length })}</>;
}

export function SiteConfigSection({ onSitesChange }: {
  onSitesChange?: (sites: ConfiguredSite[]) => void;
} = {}) {
  const t = useTranslations();
  const locale = useLocale() as AppLocale;
  const toast = useToast();
  const [tab, setTab] = useTabParam<SiteTab>(
    TABS.map((item) => item.id),
    "sites",
  );
  const [catalog, setCatalog] = useState<CatalogItem[]>([]);
  const [configured, setConfigured] = useState<ConfiguredSite[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [busyId, setBusyId] = useState<string | null>(null);

  useEffect(() => {
    if (!loading) onSitesChange?.(configured);
  }, [configured, loading, onSitesChange]);

  const load = useCallback(async () => {
    setError(null);
    try {
      const [cat, cfg] = await Promise.all([listSiteCatalog(), listConfiguredSites()]);
      setCatalog(cat);
      setConfigured(cfg);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const catalogMap = useMemo(() => new Map(catalog.map((c) => [c.site_id, c])), [catalog]);

  const upsert = useCallback((next: ConfiguredSite) => {
    setConfigured((prev) => {
      const idx = prev.findIndex((s) => s.site_id === next.site_id);
      if (idx === -1) return [...prev, next];
      const copy = [...prev];
      copy[idx] = next;
      return copy;
    });
  }, []);

  const ordered = useMemo(
    () =>
      [...configured].sort(
        (a, b) =>
          (a.enabled && a.status === "failed" ? 0 : 1) -
          (b.enabled && b.status === "failed" ? 0 : 1),
      ),
    [configured],
  );

  const run = useCallback(async (site: ConfiguredSite, action: () => Promise<ConfiguredSite>) => {
    setBusyId(site.site_id);
    setError(null);
    try {
      const next = await action();
      upsert(next);
      if (next.enabled && next.status === "failed") {
        toast.error(t("settings.sites.failed"));
      } else {
        toast.success(t("settings.sites.verified"));
      }
    } catch (e) {
      const message = (e as Error).message;
      setError(message);
      toast.error(message);
    } finally {
      setBusyId(null);
    }
  }, [t, toast, upsert]);

  const statusText = (site: ConfiguredSite) => {
    if (!site.enabled) return { label: t("settings.sites.disabled"), color: "#c0c4cc" };
    const meta = STATUS_META[site.status] ?? STATUS_META.failed;
    return { label: t(meta.label), color: meta.color };
  };

  return (
    <div className="space-y-6">
      <SettingsTabs tabs={TABS.map((item) => ({ ...item, label: t(item.label) }))} value={tab} onChange={setTab} />

      {tab === "search" ? (
        <SearchSection />
      ) : (
        <div className="space-y-10">
          <SettingsSection
            title={t("settings.sites.connectedTitle")}
            description={t("settings.sites.description")}
            action={
              <button
                type="button"
                onClick={() => void load()}
                disabled={loading}
                className={SETTINGS_BUTTON_CLASS}
              >
                {t("settings.sites.reverify")}
              </button>
            }
          >
            <div className="space-y-3">
              {error && <ErrorBanner>{error}</ErrorBanner>}
              {loading ? (
                <div className="space-y-px overflow-hidden rounded-xl border border-white/[0.08]">
                  <div className="h-16 animate-pulse bg-white/[0.04]" />
                  <div className="h-16 animate-pulse bg-white/[0.04]" />
                  <div className="h-16 animate-pulse bg-white/[0.04]" />
                </div>
              ) : configured.length === 0 ? (
                <SettingsEmpty
                  icon={<ServerIcon className="size-5" />}
                  title={t("settings.sites.empty")}
                  description={t("settings.sites.emptyHint")}
                />
              ) : (
                <div className="css-glass divide-y divide-[var(--line)] overflow-hidden !rounded-xl">
                  {ordered.map((site) => {
                    const item = catalogMap.get(site.site_id) ?? fallbackItem(site.site_id);
                    const status = statusText(site);
                    const busy = busyId === site.site_id;
                    const checked = site.last_checked_at ?? site.last_verified_at;
                    return (
                      <div key={site.site_id} className="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 py-3.5 sm:px-5">
                        <div className="flex min-w-0 flex-1 items-center gap-3">
                          <span className="flex size-9 shrink-0 items-center justify-center rounded-lg bg-white/[0.06] text-[var(--text-muted)]">
                            <ServerIcon className="size-4" />
                          </span>
                          <div className="min-w-0">
                            <div className="flex flex-wrap items-center gap-2">
                              <span className="truncate text-ui font-semibold text-[var(--text)]">
                                {site.display_name || item.display_name}
                              </span>
                              <span
                                className="inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-caption font-medium"
                                style={{ color: status.color, background: "rgba(255,255,255,0.06)" }}
                              >
                                <CheckIcon className="size-3" />
                                {status.label}
                              </span>
                            </div>
                            <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-caption text-[var(--text-faint)]">
                              {item.base_url && (
                                <a
                                  href={item.base_url}
                                  target="_blank"
                                  rel="noreferrer"
                                  className="truncate hover:text-[var(--text)] hover:underline"
                                >
                                  {item.base_url}
                                </a>
                              )}
                              {checked && (
                                <span className="tnum">
                                  {t("settings.sites.checked", {
                                    type: status.label,
                                    time: formatRelativeTime(checked, locale),
                                  })}
                                </span>
                              )}
                            </div>
                            {site.enabled && site.status === "failed" && site.last_error && (
                              <div className="mt-1.5">
                                <Banner tone="danger">
                                  {t(site.last_error as AppMessageKey, { code: "", error: "" })}
                                </Banner>
                              </div>
                            )}
                          </div>
                        </div>
                        <div className="flex shrink-0 items-center gap-2">
                          <button
                            type="button"
                            disabled={busy}
                            onClick={() => void run(site, () => reverifySite(site.site_id))}
                            className={SETTINGS_BUTTON_CLASS}
                          >
                            {busy ? t("settings.sites.verifying") : t("settings.sites.reverify")}
                          </button>
                          <button
                            type="button"
                            disabled={busy}
                            onClick={() => void run(site, () => setSiteEnabled(site.site_id, !site.enabled))}
                            className={SETTINGS_BUTTON_CLASS}
                          >
                            {site.enabled ? t("settings.sites.disableSite") : t("settings.sites.enableSite")}
                          </button>
                        </div>
                      </div>
                    );
                  })}
                </div>
              )}
            </div>
          </SettingsSection>
        </div>
      )}
    </div>
  );
}
