"use client";

import { useTranslations } from "next-intl";
import { useEffect, useMemo, useState } from "react";

import { useContext } from "react";
import { Modal } from "@/components/modal";
import { SearchKeywordContext } from "@/components/torrent-download-button";
import {
  importCloudMagnet,
  validateCloudSource,
  type CloudFileView,
  type CloudSourcePayload,
} from "@/lib/api/cloud-import";
import { listLibraries, type MediaLibrary } from "@/lib/api/libraries";
import { searchTitles, type TorrentAttrs } from "@/lib/api/search";
import { listStorageAccounts, type StorageAccount } from "@/lib/api/storage-accounts";
import type { MediaSearchItem } from "@/lib/api/discover";
import { usePermissions } from "@/lib/permissions";

export interface CloudImportSource {
  site_id?: string;
  download_url?: string | null;
  detail_url?: string | null;
  pan_type?: string | null;
  magnet_url?: string;
  share_url?: string;
  share_password?: string | null;
  nanshare_slug?: string;
  nanshare_source?: string;
  nanshare_links?: string[];
  title?: string;
  attrs?: TorrentAttrs | null;
}

/** Whether a resource row has enough information to open cloud import. */
export function canCloudImportSource(source: CloudImportSource): boolean {
  const panType = (source.pan_type ?? "").trim().toLowerCase();
  const hasSite =
    Boolean(source.site_id) &&
    (Boolean(source.download_url) ||
      (panType === "quark" && Boolean(source.detail_url)));
  return Boolean(
    source.magnet_url ||
      source.share_url ||
      (panType === "quark" && source.nanshare_slug) ||
      hasSite,
  );
}

interface Identity {
  tmdbId: number;
  kind: "movie" | "tv";
  title: string;
  year?: number;
}

function initialQueryOf(source: CloudImportSource, keyword?: string): string {
  const attrs = source.attrs;
  return (
    attrs?.titles_zh?.[0] ||
    attrs?.titles_en?.[0] ||
    keyword ||
    source.title ||
    ""
  ).trim();
}

function sourcePayloadOf(source: CloudImportSource, accountId: number): CloudSourcePayload {
  const siteDownloadURL = source.download_url || source.detail_url;
  return {
    account_id: accountId,
    ...(source.magnet_url ? { magnet_url: source.magnet_url } : {}),
    ...(source.share_url
      ? {
          share_url: source.share_url,
          ...(source.share_password ? { share_password: source.share_password } : {}),
        }
      : {}),
    ...(source.nanshare_slug
      ? {
          nanshare_slug: source.nanshare_slug,
          ...(source.nanshare_source ? { nanshare_source: source.nanshare_source } : {}),
          ...(source.nanshare_links?.length ? { nanshare_links: source.nanshare_links } : {}),
        }
      : {}),
    ...(source.site_id && siteDownloadURL
      ? { site_id: source.site_id, download_url: siteDownloadURL }
      : {}),
  };
}

function parseEpisodes(raw: string): number[] {
  const out: number[] = [];
  const seen = new Set<number>();
  for (const part of raw.split(/[,，\s]+/)) {
    const token = part.trim();
    if (!token) continue;
    const range = /^(\d+)-(\d+)$/.exec(token);
    if (range) {
      const start = Number(range[1]);
      const end = Number(range[2]);
      if (start <= 0 || end < start || end - start > 500) return [];
      for (let n = start; n <= end; n += 1) {
        if (!seen.has(n)) {
          seen.add(n);
          out.push(n);
        }
      }
      continue;
    }
    if (!/^\d+$/.test(token)) return [];
    const n = Number(token);
    if (n <= 0) return [];
    if (!seen.has(n)) {
      seen.add(n);
      out.push(n);
    }
  }
  return out;
}

export function CloudImportButton({
  source,
  keyword,
  tmdbId,
  mediaType,
  title,
  year,
  className,
  label,
  topmost = false,
}: {
  source: CloudImportSource;
  keyword?: string;
  tmdbId?: number;
  mediaType?: "movie" | "tv";
  title?: string;
  year?: number;
  className: string;
  label?: string;
  topmost?: boolean;
}) {
  const t = useTranslations();
  const { isAdmin } = usePermissions();
  const contextKeyword = useContext(SearchKeywordContext);
  const effectiveKeyword = keyword ?? contextKeyword;
  const [open, setOpen] = useState(false);
  if (!isAdmin) return null;
  if (!canCloudImportSource(source)) return null;
  return (
    <>
      <button
        type="button"
        onClick={(event) => {
          event.stopPropagation();
          setOpen(true);
        }}
        className={className}
      >
        {label ?? t("search.cloudImport.title")}
      </button>
      {open && (
        <CloudImportDialog
          source={source}
          keyword={effectiveKeyword}
          tmdbId={tmdbId}
          mediaType={mediaType}
          title={title}
          year={year}
          topmost={topmost}
          onClose={() => setOpen(false)}
        />
      )}
    </>
  );
}

export function CloudImportDialog({
  source,
  keyword,
  tmdbId,
  mediaType,
  title,
  year,
  topmost = false,
  onClose,
}: {
  source: CloudImportSource;
  keyword?: string;
  tmdbId?: number;
  mediaType?: "movie" | "tv";
  title?: string;
  year?: number;
  topmost?: boolean;
  onClose: () => void;
}) {
  const t = useTranslations();
  const [libraries, setLibraries] = useState<MediaLibrary[] | null>(null);
  const [accounts, setAccounts] = useState<StorageAccount[] | null>(null);
  const [identity, setIdentity] = useState<Identity | null>(() =>
    tmdbId && mediaType
      ? {
          tmdbId,
          kind: mediaType,
          title: title || initialQueryOf(source, keyword) || `TMDB #${tmdbId}`,
          year: year ?? source.attrs?.year ?? undefined,
        }
      : null,
  );
  const [query, setQuery] = useState(() => initialQueryOf(source, keyword));
  const [candidates, setCandidates] = useState<MediaSearchItem[] | null>(null);
  const [searching, setSearching] = useState(false);
  const [searchError, setSearchError] = useState<string | null>(null);
  const [libraryId, setLibraryId] = useState<number | "">("");
  const [accountId, setAccountId] = useState<number | "">("");
  const [saveResource, setSaveResource] = useState(false);
  const [season, setSeason] = useState(() => String(source.attrs?.seasons?.[0] ?? 1));
  const [episodes, setEpisodes] = useState(() =>
    (source.attrs?.episodes ?? []).join(","),
  );
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [sourceError, setSourceError] = useState<string | null>(null);
  const [validatingSource, setValidatingSource] = useState(false);
  const [done, setDone] = useState<CloudFileView[] | null>(null);
  const shouldValidateSource = Boolean(source.share_url || source.nanshare_slug);
  const sourceKey = JSON.stringify(sourcePayloadOf(source, 0));

  useEffect(() => {
    let cancelled = false;
    void Promise.all([
      listLibraries().catch(() => [] as MediaLibrary[]),
      listStorageAccounts().catch(() => [] as StorageAccount[]),
    ]).then(([libs, accs]) => {
      if (cancelled) return;
      setLibraries(
        libs.filter(
          (lib) =>
            (lib.source === "tmdb" || lib.source === "") && lib.viewer_access !== false,
        ),
      );
      const quark = accs.filter((acc) => acc.provider === "quark");
      setAccounts(quark);
      if (quark.length > 0) {
        setAccountId(quark.find((acc) => acc.status === "ok")?.id ?? quark[0].id);
      }
    });
    return () => {
      cancelled = true;
    };
  }, []);

  useEffect(() => {
    if (!shouldValidateSource || accountId === "") return;
    let cancelled = false;
    setValidatingSource(true);
    setSourceError(null);
    void validateCloudSource(sourcePayloadOf(source, accountId))
      .catch((e) => {
        if (!cancelled) setSourceError((e as Error).message);
      })
      .finally(() => {
        if (!cancelled) setValidatingSource(false);
      });
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [accountId, shouldValidateSource, sourceKey]);

  const runSearch = (raw?: string) => {
    const q = (raw ?? query).trim();
    if (!q || searching) return;
    setSearching(true);
    setSearchError(null);
    void searchTitles(q, { provider: "tmdb" })
      .then(({ items }) => setCandidates(items.filter((it) => it.type).slice(0, 8)))
      .catch(() => {
        setCandidates(null);
        setSearchError(t("search.cloudImport.searchFailed"));
      })
      .finally(() => setSearching(false));
  };

  useEffect(() => {
    if (identity || tmdbId) return;
    const q = initialQueryOf(source, keyword);
    if (q) runSearch(q);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const eligibleLibraries = useMemo(() => {
    if (!libraries) return [];
    if (!identity) return [];
    return libraries.filter((lib) => lib.kind === identity.kind);
  }, [libraries, identity]);

  useEffect(() => {
    if (eligibleLibraries.length === 0) {
      setLibraryId("");
      return;
    }
    if (libraryId !== "" && eligibleLibraries.some((lib) => lib.id === libraryId)) return;
    const preferred =
      eligibleLibraries.find((lib) => lib.is_virtual) ??
      eligibleLibraries.find((lib) => lib.is_default) ??
      eligibleLibraries[0];
    setLibraryId(preferred.id);
  }, [eligibleLibraries, libraryId]);

  const pickIdentity = (item: MediaSearchItem) => {
    const kind = item.type === "tv" ? "tv" : "movie";
    setIdentity({
      tmdbId: Number(item.id),
      kind,
      title: item.title,
      year: item.year ?? source.attrs?.year ?? undefined,
    });
    setCandidates(null);
    setError(null);
    if (kind === "tv" && source.attrs?.media_type !== "tv") {
      setSeason("1");
      setEpisodes("");
    }
  };

  const loading = libraries === null || accounts === null;
  const selectedAccount = accounts?.find((acc) => acc.id === accountId) ?? null;

  const submit = () => {
    if (busy) return;
    if (!identity) {
      setError(t("search.cloudImport.pickTitle"));
      return;
    }
    if (libraryId === "") {
      setError(t("search.cloudImport.noLibraries"));
      return;
    }
    if (accountId === "") {
      setError(t("search.cloudImport.noAccounts"));
      return;
    }
    let episodeList: number[] | undefined;
    let seasonNumber: number | undefined;
    if (identity.kind === "tv") {
      seasonNumber = Number(season);
      if (!Number.isInteger(seasonNumber) || seasonNumber < 0) {
        setError(t("search.cloudImport.episodesInvalid"));
        return;
      }
      if (episodes.trim() !== "") {
        episodeList = parseEpisodes(episodes);
        if (episodeList.length === 0) {
          setError(t("search.cloudImport.episodesInvalid"));
          return;
        }
      }
    }
    setBusy(true);
    setError(null);
    void importCloudMagnet(libraryId, {
      provider: "quark",
      ...sourcePayloadOf(source, accountId),
      title: identity.title,
      tmdb_id: identity.tmdbId,
      ...(identity.year ? { year: identity.year } : {}),
      ...(identity.kind === "tv"
        ? { season: seasonNumber, ...(episodeList ? { episodes: episodeList } : {}) }
        : {}),
      save_resource: saveResource,
    })
      .then((result) => setDone(result.files))
      .catch((e) => setError(t("search.cloudImport.failed", { reason: (e as Error).message })))
      .finally(() => setBusy(false));
  };

  return (
    <Modal
      open
      topmost={topmost}
      onClose={onClose}
      label={t("search.cloudImport.title")}
      width="lg"
    >
      <div className="space-y-4 p-6">
        <div>
          <h2 className="text-title font-semibold text-white">{t("search.cloudImport.title")}</h2>
          <p className="mt-1 text-caption leading-5 text-[var(--text-muted)]">
            {t("search.cloudImport.hint")}
          </p>
        </div>
        {sourceError && (
          <p
            role="alert"
            className="rounded-lg border border-red-400/25 bg-red-500/10 px-3.5 py-2.5 text-ui leading-6 text-red-200"
          >
            {sourceError}
          </p>
        )}
        {done !== null ? (
          <>
            <p className="rounded-lg border border-[var(--ok)]/25 bg-[var(--ok)]/10 px-3.5 py-3 text-ui leading-6 text-[var(--text)]">
              {t("search.cloudImport.done", { count: done.length })}
            </p>
            <p className="text-caption leading-5 text-[var(--text-muted)]">
              {saveResource
                ? t("search.cloudImport.doneHintSave")
                : t("search.cloudImport.doneHintPlay")}
            </p>
            <div className="flex justify-end">
              <button
                type="button"
                onClick={onClose}
                className="btn-accent h-9 rounded-full px-5 text-ui font-semibold"
              >
                {t("common.done")}
              </button>
            </div>
          </>
        ) : (
          <>
            {!identity && (
              <div className="space-y-2">
                <label className="block text-caption font-medium text-[var(--text-muted)]">
                  {t("search.cloudImport.titleSearch")}
                </label>
                <div className="flex items-center gap-2">
                  <input
                    type="search"
                    value={query}
                    onChange={(e) => setQuery(e.target.value)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter") runSearch();
                    }}
                    placeholder={t("search.cloudImport.titleSearchPlaceholder")}
                    className="field-shell min-w-0 flex-1 rounded-lg border border-white/[0.08] bg-black/25 px-3 py-2 text-ui text-[var(--text)] outline-none"
                  />
                  <button
                    type="button"
                    disabled={searching || !query.trim()}
                    onClick={() => runSearch()}
                    className="btn-glass shrink-0 h-9 px-4 text-ui font-medium disabled:opacity-40"
                  >
                    {searching ? t("search.cloudImport.searching") : t("common.search")}
                  </button>
                </div>
                {searchError && <p className="text-caption text-red-300">{searchError}</p>}
                {!searching && candidates && candidates.length === 0 && (
                  <p className="text-caption text-[var(--text-muted)]">
                    {t("search.cloudImport.noCandidates")}
                  </p>
                )}
                {candidates && candidates.length > 0 && (
                  <div className="grid gap-1.5">
                    {candidates.map((item) => (
                      <button
                        key={`${item.type}:${item.id}`}
                        type="button"
                        onClick={() => pickIdentity(item)}
                        className="flex items-center justify-between gap-3 rounded-lg border border-white/[0.08] bg-white/[0.03] px-3 py-2 text-left text-ui text-[var(--text)] transition-colors hover:border-[var(--accent)]/50"
                      >
                        <span className="min-w-0 truncate">
                          {item.title}
                          {item.year ? (
                            <span className="ml-2 text-caption text-[var(--text-faint)]">
                              {item.year}
                            </span>
                          ) : null}
                        </span>
                        <span className="shrink-0 rounded-md bg-white/[0.06] px-1.5 py-0.5 text-micro text-[var(--text-muted)]">
                          {t(`search.cloudImport.kind_${item.type ?? "movie"}`)}
                        </span>
                      </button>
                    ))}
                  </div>
                )}
              </div>
            )}

            {identity && (
              <div className="rounded-lg border border-white/[0.08] bg-white/[0.03] px-3.5 py-2.5">
                <p className="text-caption text-[var(--text-faint)]">
                  {t("search.cloudImport.identity")}
                </p>
                <p className="mt-0.5 flex items-center gap-2 text-ui font-medium text-[var(--text)]">
                  <span className="min-w-0 truncate">
                    {identity.title}
                    {identity.year ? (
                      <span className="ml-2 text-caption font-normal text-[var(--text-faint)]">
                        {identity.year}
                      </span>
                    ) : null}
                  </span>
                  <span className="shrink-0 rounded-md bg-white/[0.06] px-1.5 py-0.5 text-micro text-[var(--text-muted)]">
                    {t(`search.cloudImport.kind_${identity.kind}`)}
                  </span>
                  {!tmdbId && (
                    <button
                      type="button"
                      onClick={() => setIdentity(null)}
                      className="ml-auto shrink-0 text-caption text-[var(--accent-2)]"
                    >
                      {t("search.cloudImport.changeTitle")}
                    </button>
                  )}
                </p>
              </div>
            )}

            {loading && (
              <p className="text-sub text-[var(--text-muted)]">
                {t("search.cloudImport.loading")}
              </p>
            )}
            {identity && !loading && eligibleLibraries.length === 0 && (
              <p className="text-sub text-[var(--warn)]">{t("search.cloudImport.noLibraries")}</p>
            )}
            {identity && !loading && accounts.length === 0 && (
              <p className="text-sub text-[var(--warn)]">{t("search.cloudImport.noAccounts")}</p>
            )}
            {identity && !loading && eligibleLibraries.length > 0 && (
              <div>
                <label className="mb-1.5 block text-caption font-medium text-[var(--text-muted)]">
                  {t("search.cloudImport.library")}
                </label>
                <select
                  value={libraryId}
                  onChange={(e) => setLibraryId(Number(e.target.value))}
                  className="field-shell w-full rounded-lg border border-white/[0.08] bg-black/25 px-3 py-2 text-ui text-[var(--text)] outline-none"
                >
                  {eligibleLibraries.map((lib) => (
                    <option key={lib.id} value={lib.id}>
                      {lib.name}
                      {lib.is_virtual ? ` · ${t("library.form.virtualBadge")}` : ""}
                    </option>
                  ))}
                </select>
              </div>
            )}
            {identity && !loading && accounts.length > 0 && (
              <div>
                <label className="mb-1.5 block text-caption font-medium text-[var(--text-muted)]">
                  {t("search.cloudImport.account")}
                </label>
                <select
                  value={accountId}
                  onChange={(e) => setAccountId(Number(e.target.value))}
                  className="field-shell w-full rounded-lg border border-white/[0.08] bg-black/25 px-3 py-2 text-ui text-[var(--text)] outline-none"
                >
                  {accounts.map((acc) => (
                    <option key={acc.id} value={acc.id}>
                      {acc.name}
                      {acc.user_name ? ` (${acc.user_name})` : ""}
                      {acc.status !== "ok" ? ` · ${t("search.cloudImport.accountExpired")}` : ""}
                    </option>
                  ))}
                </select>
                {selectedAccount && selectedAccount.status !== "ok" && (
                  <p className="mt-1.5 text-caption leading-5 text-[var(--warn)]">
                    {t("search.cloudImport.accountExpired")}
                  </p>
                )}
              </div>
            )}
            {identity && !loading && accounts.length > 0 && (
              <label className="flex cursor-pointer items-start gap-3 rounded-lg border border-white/[0.08] bg-white/[0.03] px-3.5 py-3">
                <input
                  type="checkbox"
                  checked={saveResource}
                  onChange={(e) => setSaveResource(e.target.checked)}
                  className="mt-0.5 h-4 w-4 accent-[var(--accent)]"
                />
                <span className="min-w-0">
                  <span className="block text-ui font-medium text-[var(--text)]">
                    {t("search.cloudImport.saveResource")}
                  </span>
                  <span className="mt-0.5 block text-caption leading-5 text-[var(--text-muted)]">
                    {t("search.cloudImport.saveResourceHint")}
                  </span>
                </span>
              </label>
            )}
            {identity?.kind === "tv" && (
              <div className="space-y-1.5">
                <div className="grid gap-3 sm:grid-cols-[110px_1fr]">
                  <div>
                    <label className="mb-1.5 block text-caption font-medium text-[var(--text-muted)]">
                      {t("search.cloudImport.season")}
                    </label>
                    <input
                      type="number"
                      min={0}
                      value={season}
                      onChange={(e) => setSeason(e.target.value)}
                      className="field-shell w-full rounded-lg border border-white/[0.08] bg-black/25 px-3 py-2 text-ui text-[var(--text)] outline-none"
                    />
                  </div>
                  <div>
                    <label className="mb-1.5 block text-caption font-medium text-[var(--text-muted)]">
                      {t("search.cloudImport.episodes")}
                    </label>
                    <input
                      type="text"
                      value={episodes}
                      onChange={(e) => setEpisodes(e.target.value)}
                      placeholder={t("search.cloudImport.episodesPlaceholder")}
                      className="field-shell w-full rounded-lg border border-white/[0.08] bg-black/25 px-3 py-2 text-ui text-[var(--text)] outline-none"
                    />
                  </div>
                </div>
                <p className="text-caption leading-5 text-[var(--text-muted)]">
                  {t("search.cloudImport.episodesAutoHint")}
                </p>
              </div>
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
                disabled={busy}
                className="btn-glass h-9 px-4 text-ui font-medium disabled:opacity-40"
              >
                {t("common.cancel")}
              </button>
              <button
                type="button"
                onClick={submit}
                disabled={
                  busy ||
                  validatingSource ||
                  Boolean(sourceError) ||
                  !identity ||
                  loading ||
                  libraryId === "" ||
                  accountId === "" ||
                  eligibleLibraries.length === 0
                }
                className="btn-accent h-9 rounded-full px-5 text-ui font-semibold disabled:opacity-40"
              >
                {busy ? t("search.cloudImport.submitting") : t("search.cloudImport.submit")}
              </button>
            </div>
          </>
        )}
      </div>
    </Modal>
  );
}
