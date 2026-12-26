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
  unlocked_users_count?: number;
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
