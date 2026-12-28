import { request } from "@/lib/http";

interface ApiEnvelope<T> {
  success: boolean;
  code: string;
  message: string;
  data: T;
}

export interface NanShareStatus {
  enabled: boolean;
  configured: boolean;
  account_name: string;
}

export interface Re0Resource {
  key: string;
  slug?: string;
  source?: string;
  title?: string;
  name?: string;
  pan_type?: string;
  pan_label?: string;
  share_size?: string;
  video_resolution?: string | string[];
  subtitle_language?: string | string[];
  subtitle_type?: string | string[];
  resource_sources?: string | string[];
  unlock_points?: number | string;
  is_unlocked?: boolean;
  validate_status?: string;
  validate_message?: string;
  media_url?: string;
  publisher?: string;
  publish_time?: string;
  is_official?: boolean;
  unlocked_users_count?: number | string;
  links?: string[];
  link_count?: number;
}

export interface Re0SearchResult {
  account_name: string;
  resources: Re0Resource[];
}

export async function getNanShareStatus(
  signal?: AbortSignal,
): Promise<NanShareStatus> {
  return (
    await request<ApiEnvelope<NanShareStatus>>("/nanshare/status", { signal })
  ).data;
}

export async function searchRe0(
  tmdbId: number,
  mediaType: "movie" | "tv",
  signal?: AbortSignal,
): Promise<Re0SearchResult> {
  return (
    await request<ApiEnvelope<Re0SearchResult>>("/nanshare/re0/search", {
      method: "POST",
      body: JSON.stringify({ tmdb_id: tmdbId, media_type: mediaType }),
      signal,
    })
  ).data;
}

export interface Re0ShareFile {
  id?: string | number;
  name: string;
  size?: number | string;
  path?: string;
  extra?: Record<string, unknown>;
}

export interface Re0ShareFilesResult {
  success: boolean;
  files: Re0ShareFile[];
}

/** Unlocks a Re0 resource when needed and returns its parsed file list. */
export async function fetchRe0ShareFiles(
  payload: { source?: string; pan_type?: string; links: string[]; slug?: string },
  signal?: AbortSignal,
): Promise<Re0ShareFilesResult> {
  return (
    await request<ApiEnvelope<Re0ShareFilesResult>>("/nanshare/re0/share-files", {
      method: "POST",
      body: JSON.stringify(payload),
      signal,
    })
  ).data;
}
