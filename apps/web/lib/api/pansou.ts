import { request } from "@/lib/http";

interface ApiEnvelope<T> {
  success: boolean;
  code: string;
  message: string;
  data: T;
}

export interface PanSouStatus {
  enabled: boolean;
  configured: boolean;
  cloud_types: string[];
}

export interface PanSouResource {
  key: string;
  title?: string;
  name?: string;
  content?: string;
  pan_type?: string;
  pan_label?: string;
  url?: string;
  links?: string[];
  password?: string;
  source?: string;
  publish_time?: string;
  tags?: string[];
  images?: string[];
}

export interface PanSouSearchResult {
  keyword: string;
  total: number;
  resources: PanSouResource[];
}

export async function getPanSouStatus(signal?: AbortSignal): Promise<PanSouStatus> {
  return (await request<ApiEnvelope<PanSouStatus>>("/pansou/status", { signal })).data;
}

export async function searchPanSou(
  keyword: string,
  signal?: AbortSignal,
): Promise<PanSouSearchResult> {
  return (
    await request<ApiEnvelope<PanSouSearchResult>>("/pansou/search", {
      method: "POST",
      body: JSON.stringify({ keyword }),
      signal,
    })
  ).data;
}
