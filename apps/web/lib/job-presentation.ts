import type { JobView } from "./api/jobs";
import { appTranslator, type AppMessageKey } from "./i18n/translate.ts";
import { requestLocale, type AppLocale } from "./i18n/negotiate.ts";
import { formatBytes } from "./format.ts";

const JOB_TYPE_LABELS: Record<string, AppMessageKey> = {
  "library.scan": "activity.jobTypes.libraryScan",
  "library.metadata.refresh": "activity.jobTypes.libraryMetadata",
  "media.metadata.refresh": "activity.jobTypes.mediaMetadata",
  "library.chapter_images": "activity.jobTypes.chapters",
  "library.skip_segments": "activity.jobTypes.skipSegments",
  "media.skip_segments": "activity.jobTypes.skipSegments",
  "reels.clips": "activity.jobTypes.reelClips",
  "library.organize": "activity.jobTypes.organize",
  "library.transfer": "activity.jobTypes.transfer",
  "library.ingest": "activity.jobTypes.ingest",
  "drive.upload": "activity.jobTypes.upload",
};

/** 任务类型的显示名：内置类型用本地文案，插件任务用服务端给的名字，都没有显示原始类型 */
export function jobTypeLabel(job: Pick<JobView, "job_type" | "job_type_label">, locale: AppLocale = requestLocale() ?? "zh-Hans"): string {
  const t = appTranslator(locale);
  return Object.hasOwn(JOB_TYPE_LABELS, job.job_type) ? t(JOB_TYPE_LABELS[job.job_type]) : job.job_type_label || job.job_type;
}

const JOB_STATUS_LABELS: Record<string, AppMessageKey> = {
  queued: "activity.jobStatus.queued",
  running: "activity.jobStatus.running",
  retry_wait: "activity.jobStatus.retryWait",
  cancelling: "activity.jobStatus.cancelling",
  waiting: "activity.jobStatus.waiting",
  blocked: "activity.jobStatus.blocked",
  succeeded: "activity.jobStatus.succeeded",
  failed: "activity.jobStatus.failed",
  cancelled: "activity.jobStatus.cancelled",
};

const JOB_PHASE_LABELS: Record<string, AppMessageKey> = {
  queued: "activity.jobPhase.queued",
  preparing: "activity.jobPhase.preparing",
  refreshing: "activity.jobPhase.refreshing",
  walking: "activity.jobPhase.walking",
  ingesting: "activity.jobPhase.ingesting",
  probing: "activity.jobPhase.probing",
  assets: "activity.jobPhase.assets",
  analyzing: "activity.jobPhase.analyzing",
  organizing: "activity.jobPhase.organizing",
  transferring: "activity.jobPhase.transferring",
  identifying: "activity.jobPhase.identifying",
  waiting_library: "activity.jobPhase.waitingLibrary",
  waiting_stable: "activity.jobPhase.waitingStable",
  finalizing: "activity.jobPhase.finalizing",
  retry_wait: "activity.jobPhase.retryWait",
  blocked: "activity.jobPhase.blocked",
  completed: "activity.jobPhase.completed",
  cancelled: "activity.jobPhase.cancelled",
};

function detailNumber(details: Record<string, unknown>, key: string): number | null {
  const value = details[key];
  return typeof value === "number" && Number.isFinite(value) ? value : null;
}

function detailString(details: Record<string, unknown>, key: string): string | null {
  const value = details[key];
  return typeof value === "string" && value ? value : null;
}

export function detailStrings(details: Record<string, unknown>, key: string): string[] {
  const value = details[key];
  if (!Array.isArray(value)) return [];
  return value.filter((item): item is string => typeof item === "string" && item.length > 0);
}

function detailCount(details: Record<string, unknown>, key: string): number {
  const value = details[key];
  if (Array.isArray(value)) return value.length;
  return typeof value === "number" && Number.isFinite(value) ? value : 0;
}

export function originLabel(job: JobView, locale: AppLocale = requestLocale() ?? "zh-Hans"): string {
  const t = appTranslator(locale);
  const origin =
    job.origin === "cli"
      ? "CLI"
      : job.origin === "plugin"
        ? t("activity.jobs.originPlugin")
        : job.origin === "scheduler" || job.origin === "system"
          ? t("activity.jobs.originSystem")
          : t("activity.jobs.originWeb");
  return job.actor_name ? `${origin} · ${job.actor_name}` : origin;
}

export function progressAmount(job: JobView, locale: AppLocale = requestLocale() ?? "zh-Hans"): string | null {
  const t = appTranslator(locale);
  const { current, total } = job.progress;
  if (current == null || total == null) return null;
  if (job.job_type === "library.ingest") {
    return `${formatBytes(current)} / ${formatBytes(total)}`;
  }
  const unit =
    job.job_type === "library.scan" || job.job_type === "library.organize" ? "files"
      : job.job_type === "media.metadata.refresh" ? "images"
        : job.job_type === "library.metadata.refresh" ? "items"
          : job.job_type === "library.transfer" ? "paths" : "other";
  return t("activity.jobs.progress", { current, total, unit });
}

/** 元数据刷新的图片记账（details.images）：新下载 / 沿用 / 收编 / 本地缩图 / 失败 / 抓帧 / 字节数 */
function imageTally(details: Record<string, unknown>) {
  const raw = details.images;
  const value = raw && typeof raw === "object" ? (raw as Record<string, unknown>) : {};
  return {
    downloaded: detailNumber(value, "downloaded") ?? 0,
    reused: detailNumber(value, "reused") ?? 0,
    // 不联网取到的图：从媒体目录收编同一张图 / 从本地更大档位缩出来（services/asset_reuse.py）
    adopted: detailNumber(value, "adopted") ?? 0,
    derived: detailNumber(value, "derived") ?? 0,
    failed: detailNumber(value, "failed") ?? 0,
    grabbed: detailNumber(value, "grabbed") ?? 0,
    bytes: detailNumber(value, "bytes") ?? 0,
  };
}

export function jobDetailItems(job: JobView, locale: AppLocale = requestLocale() ?? "zh-Hans"): Array<{ label: string; alert?: boolean }> {
  const t = appTranslator(locale);
  const details = job.progress.details;
  const items: Array<{ label: string; alert?: boolean }> = [];

  if (job.job_type === "library.scan") {
    const identified = detailNumber(details, "identified");
    const unidentified = detailNumber(details, "unidentified");
    const probed = detailNumber(details, "probed");
    const missing = detailNumber(details, "marked_missing");
    const errors = detailCount(details, "errors");
    if (identified) items.push({ label: t("activity.jobs.identified", { count: identified }) });
    if (probed) items.push({ label: t("activity.jobs.probed", { count: probed }) });
    if (unidentified) items.push({ label: t("activity.jobs.unidentified", { count: unidentified }), alert: true });
    if (missing) items.push({ label: t("activity.jobs.missing", { count: missing }), alert: true });
    if (errors) items.push({ label: t("activity.jobs.issues", { count: errors }), alert: true });
  } else if (job.job_type.includes("metadata.refresh")) {
    // 正在刷新哪部、到哪一步已写在摘要文案里（「正在刷新「XX」：下载图片 120 / 480」），
    // 这里只补失败与图片记账。失败排在前面：标签最多显示 4 个
    const failed = detailNumber(details, "failed");
    if (failed) items.push({ label: t("activity.jobs.unfinishedItems", { count: failed }), alert: true });
    const images = imageTally(details);
    if (images.failed) items.push({ label: t("activity.jobs.failedImages", { count: images.failed }), alert: true });
    if (images.downloaded) {
      items.push({ label: t("activity.jobs.downloadedImages", { count: images.downloaded, size: formatBytes(images.bytes) }) });
    }
    if (images.reused) items.push({ label: t("activity.jobs.reusedImages", { count: images.reused }) });
    if (images.adopted) items.push({ label: t("activity.jobs.adoptedImages", { count: images.adopted }) });
    if (images.derived) items.push({ label: t("activity.jobs.derivedImages", { count: images.derived }) });
    if (images.grabbed) items.push({ label: t("activity.jobs.grabbedImages", { count: images.grabbed }) });
  } else if (job.job_type === "library.organize") {
    const errors = detailCount(details, "errors");
    if (errors) items.push({ label: t("activity.jobs.issues", { count: errors }), alert: true });
  } else if (job.job_type === "library.transfer") {
    const moved = detailNumber(details, "bytes_moved");
    const totalBytes = detailNumber(details, "total_bytes");
    if (moved) items.push({ label: t("activity.jobs.movedBytes", { size: formatBytes(moved) }) });
    else if (totalBytes) items.push({ label: t("activity.jobs.totalBytes", { size: formatBytes(totalBytes) }) });
    if (details.cross_device === true) items.push({ label: t("activity.jobs.crossDevice") });
  } else if (job.job_type === "library.ingest") {
    const fileName = detailString(details, "file_name");
    if (fileName) items.push({ label: fileName });
  }

  return items.slice(0, 4);
}

export function jobStatusLabel(status: string, locale: AppLocale = requestLocale() ?? "zh-Hans"): string {
  return Object.hasOwn(JOB_STATUS_LABELS, status) ? appTranslator(locale)(JOB_STATUS_LABELS[status]) : status;
}
export function jobPhaseLabel(phase: string, locale: AppLocale = requestLocale() ?? "zh-Hans"): string {
  return Object.hasOwn(JOB_PHASE_LABELS, phase) ? appTranslator(locale)(JOB_PHASE_LABELS[phase]) : phase;
}