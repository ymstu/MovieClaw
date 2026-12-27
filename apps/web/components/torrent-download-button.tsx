"use client";

import { useLocale, useTranslations } from "next-intl";
import { createContext, useCallback, useContext, useEffect, useMemo, useState } from "react";

import { useToast } from "@/components/feedback";
import { categoryLabel, type TorrentCategory } from "@/lib/categories";
import {
  forgetDownloadTargetPref,
  listDownloadTargetPrefs,
  listDownloaders,
  type DownloadSubmitResult,
  type DownloadTargetPref,
} from "@/lib/api/downloaders";
import {
  DownloadTargetConfirmBar,
  DownloadTargetDialog,
  submitRememberedTarget,
  type DownloadTargetRequest,
} from "@/components/download-target-dialog";
import type { AppMessageKey } from "@/lib/i18n/translate";
import type { TorrentHit } from "@/lib/api/search";
import { usePermissions } from "@/lib/permissions";

/**
 * 当前搜索关键词：下载弹窗在种子标题识别失败时拿它检索 TMDB 候选
 * （乱码/拼音命名的种子，用户自己输入的片名才是最可靠的线索）。
 */
export const SearchKeywordContext = createContext("");

/**
 * 保存位置记忆上下文（docs/design/download-target-memory.md）。
 *
 * 整页只拉一次（最多 8 条），下载按钮按种子分类查表决定弹确认条还是完整弹窗。
 * 放 context 而不是每个按钮各拉一次：一页几十条结果，逐行请求毫无必要。
 */
export const DownloadTargetPrefContext = createContext<{
  byCategory: Map<string, DownloadTargetPref>;
  /** 记忆指向的固定目录是否已不在候选里（库被删、路径映射改了）；非 dir 恒 false */
  isStaleDir: (pref: DownloadTargetPref) => boolean;
  forget: (category: string) => Promise<void>;
  refresh: () => Promise<void>;
}>({
  byCategory: new Map(),
  isStaleDir: () => false,
  forget: async () => {},
  refresh: async () => {},
});

/** 拉取并维护当前登录者的保存位置记忆。 */
export function useDownloadTargetPrefs(enabled: boolean) {
  const [byCategory, setByCategory] = useState<Map<string, DownloadTargetPref>>(new Map());
  // 目录候选来自下载器配置（默认保存目录 + 各映射的 movieclaw 侧目录）。整页拉
  // 一次，确认条据此判断记住的目录还在不在——放到确认条里现拉会让它没法立刻出现
  const [dirs, setDirs] = useState<Set<string> | null>(null);

  const refresh = useCallback(async () => {
    if (!enabled) return;
    // 拉不到就当作没有记忆——退化成每次弹窗，是安全的一侧
    const rows = await listDownloadTargetPrefs().catch(() => [] as DownloadTargetPref[]);
    setByCategory(new Map(rows.map((r) => [r.category, r])));
  }, [enabled]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  useEffect(() => {
    if (!enabled) return;
    let cancelled = false;
    void listDownloaders()
      .then((rows) => {
        if (cancelled) return;
        const usable = rows.filter((d) => d.usable);
        const all = new Set<string>();
        for (const d of usable) {
          if (d.save_path) all.add(d.save_path.replace(/\/+$/, ""));
          for (const m of d.path_mappings ?? []) all.add(m.local.replace(/\/+$/, ""));
        }
        setDirs(all);
      })
      // 拉不到就置空集合以外的 null：宁可不判失效，也不要误报把好记忆判死
      .catch(() => setDirs(null));
    return () => {
      cancelled = true;
    };
  }, [enabled]);

  const isStaleDir = useCallback(
    (pref: DownloadTargetPref) => {
      if (pref.kind !== "dir" || !pref.save_path || dirs === null) return false;
      return !dirs.has(pref.save_path.replace(/\/+$/, ""));
    },
    [dirs],
  );

  const forget = useCallback(async (category: string) => {
    // 先本地摘掉再打请求：用户点了「不再记住」就不该再看到这条默认
    setByCategory((prev) => {
      const next = new Map(prev);
      next.delete(category);
      return next;
    });
    await forgetDownloadTargetPref(category).catch(() => undefined);
  }, []);

  return useMemo(
    () => ({ byCategory, isStaleDir, forget, refresh }),
    [byCategory, isStaleDir, forget, refresh],
  );
}

/** 下载按钮的提交状态：终态（done/exists）不可再点，error 可点重试。 */
type DownloadState = "idle" | "submitting" | "done" | "exists" | "error";

const DOWNLOAD_LABEL: Record<DownloadState, AppMessageKey> = {
  idle: "search.download.idle",
  submitting: "search.download.submitting",
  done: "search.download.done",
  exists: "search.download.exists",
  error: "search.download.error",
};

/**
 * 下载按钮：点击先弹「选择保存位置」（download-target-dialog），用户确认
 * 文件落点后由弹窗提交到默认下载器（后端带站点登录态取回 .torrent）。
 * 种子解析出实体身份（类型+片名+年份）时，弹窗提供"智能入库"选项
 * （与订阅同源的三级兜底 + 预检警示）；同时列出下载器已配置目录双视角
 * 供手选。提交结果回填在按钮文字上；失败可悬停看原因、点击重试。
 */
export function DownloadButton({
  hit,
  className,
  dialogTopmost = false,
  keyword: keywordOverride,
}: {
  hit: TorrentHit;
  className: string;
  /** 按钮长在灯箱（z-70）里时置位：保存位置弹窗**与确认条**都要抬到灯箱之上才看得见 */
  dialogTopmost?: boolean;
  /** 详情页等没有搜索上下文的地方显式传入片名，供弹窗识别 TMDB 候选 */
  keyword?: string;
}) {
  const locale = useLocale();
  const t = useTranslations();
  const { canDirectDownload } = usePermissions();
  const toast = useToast();
  const [state, setState] = useState<DownloadState>("idle");
  const [error, setError] = useState<string | null>(null);
  const [request, setRequest] = useState<DownloadTargetRequest | null>(null);
  // 命中记忆时先弹确认条；确认条里点「更改」/「不再记住」才升级成完整弹窗
  const [confirming, setConfirming] = useState<{
    request: DownloadTargetRequest;
    target: DownloadTargetPref;
  } | null>(null);
  // 记忆失效时展开弹窗要说清为什么——静默回落是原实现最让人困惑的地方
  const [fallbackReason, setFallbackReason] = useState<string | null>(null);
  const prefs = useContext(DownloadTargetPrefContext);
  const contextKeyword = useContext(SearchKeywordContext);
  const keyword = keywordOverride ?? contextKeyword;
  if (!canDirectDownload || !hit.download_url) return null;

  const settled = state === "done" || state === "exists";

  /** 提交结果统一收口：toast 文案 + 终态。 */
  function settle(result: DownloadSubmitResult) {
    setState(result.already_exists ? "exists" : "done");
    toast.success(
      result.already_exists
        ? t("search.download.existsHint")
        : t("search.download.submitted", { name: result.downloader_name, hasPath: result.save_path ? "yes" : "no", path: result.save_path ?? "" }),
    );
  }

  /** 确认条里点「确认下载」：按记忆直接提交。 */
  function confirmRemembered(req: DownloadTargetRequest, target: DownloadTargetPref) {
    setState("submitting");
    setConfirming(null);
    submitRememberedTarget(req, target)
      .then((result) => {
        if (result === null) {
          // 智能入库预检没收敛：绝不静默放进默认库，展开弹窗并说明原因
          setState("idle");
          setFallbackReason(t("search.download.confirmIdentity"));
          setRequest(req);
          return;
        }
        settle(result);
      })
      .catch((err) => {
        setState("error");
        setError(err instanceof Error ? err.message : t("search.download.submitFailed"));
        toast.error(err instanceof Error ? err.message : t("search.download.retryHint"));
      });
  }

  function openDialog(e: React.MouseEvent) {
    e.stopPropagation();
    if (state === "submitting" || settled || !hit.download_url) return;
    setError(null);
    setFallbackReason(null);
    // 实体身份三件套齐全才走自动识别（年份是防错挂的硬门槛）；不全时弹窗靠搜索词给候选
    const attrs = hit.attrs;
    const title = attrs?.titles_zh?.[0] ?? attrs?.titles_en?.[0];
    const mediaType =
      attrs?.media_type === "movie" || attrs?.media_type === "tv" ? attrs.media_type : null;
    const req: DownloadTargetRequest = {
      site_id: hit.site_id,
      download_url: hit.download_url,
      torrent_id: hit.torrent_id,
      identity:
        mediaType && title && attrs?.year != null
          ? { kind: mediaType, title, year: attrs.year }
          : null,
      subtitle: hit.subtitle || null,
      hint: keyword.trim() || null,
      // 记忆的桶键用站点声明的一级分类；站点没映射时归 other
      category: hit.category ?? "other",
    };
    const remembered = prefs.byCategory.get(req.category) ?? null;
    if (!remembered) {
      setRequest(req);
      return;
    }
    // 记忆存的是「智能入库」但这条种子没解析出身份：套不上，回落弹窗并说明
    if (remembered.kind === "smart" && !req.identity) {
      setFallbackReason(t("search.download.smartIdentity"));
      setRequest(req);
      return;
    }
    // 记住的下载器已被删除（后端解析不出名称）：目标已经不成立
    if (remembered.downloader_id != null && remembered.downloader_name === null) {
      setFallbackReason(t("search.download.downloaderUnavailable"));
      setRequest(req);
      return;
    }
    // 记住的目录已不在候选里（库被删、路径映射改了）
    if (prefs.isStaleDir(remembered)) {
      setFallbackReason(t("search.download.missingPath", { path: remembered.save_path ?? "" }));
      setRequest(req);
      return;
    }
    setConfirming({ request: req, target: remembered });
  }

  return (
    <>
      <button
        type="button"
        onClick={openDialog}
        disabled={state === "submitting"}
        title={error ?? undefined}
        className={`${className}${settled ? " cursor-default opacity-75" : ""}${
          state === "submitting" ? " cursor-wait opacity-75" : ""
        }`}
      >
        {t(DOWNLOAD_LABEL[state])}
      </button>
      {confirming && (
        <DownloadTargetConfirmBar
          request={confirming.request}
          target={confirming.target}
          // 灯箱里的下载按钮同样要把确认条抬到灯箱之上：漏了就是"点了没反应"
          // ——确认条按 z-50 渲染，被灯箱（z-70）的不透明底整条盖住
          topmost={dialogTopmost}
          onConfirm={() => confirmRemembered(confirming.request, confirming.target)}
          onChange={() => {
            setRequest(confirming.request);
            setConfirming(null);
          }}
          onForget={() => {
            const { request: req, target } = confirming;
            setConfirming(null);
            // 清除后不是"清完就没了"，而是展开完整弹窗让人重选——用户点它是因为
            // 这个默认不对，不是因为不想下载
            void prefs.forget(target.category);
            setFallbackReason(
              t("search.download.forgot", { category: categoryLabel(target.category as TorrentCategory, locale) }),
            );
            setRequest(req);
          }}
          onClose={() => setConfirming(null)}
        />
      )}
      <DownloadTargetDialog
        request={request}
        remembered={request ? (prefs.byCategory.get(request.category) ?? null) : null}
        reason={fallbackReason}
        topmost={dialogTopmost}
        onClose={() => {
          setRequest(null);
          setFallbackReason(null);
        }}
        onSubmitted={(result) => {
          setState(result.already_exists ? "exists" : "done");
          void prefs.refresh();
        }}
      />
    </>
  );
}
