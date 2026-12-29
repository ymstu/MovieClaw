import { request } from "@/lib/http";

interface ApiEnvelope<T> {
  success: boolean;
  code: string;
  message: string;
  data: T;
}

async function unwrap<T>(promise: Promise<ApiEnvelope<T>>): Promise<T> {
  return (await promise).data;
}

export type CloudFileState =
  | "pending"
  | "parsing"
  | "downloading"
  | "ready"
  | "needs_selection"
  | "failed";

export interface CloudCandidate {
  file_no: number;
  file_name: string;
  size: number;
  path?: string;
}

/** One logical cloud-backed file (movie, or one TV episode). */
export interface CloudFileView {
  id: number;
  source_id: number;
  library_id: number;
  library_file_id: number | null;
  public_token: string;
  logical_key: string;
  season: number | null;
  episode: number | null;
  display_name: string;
  state: CloudFileState;
  error_message: string | null;
  selected_file_name: string;
  remote_file_id: string;
  playback_url: string;
  job_id?: string;
  progress: number;
  task_state?: string;
  candidates?: CloudCandidate[];
  prepared_at: string | null;
  save_resource: boolean;
}

export interface CloudImportPayload {
  provider?: "quark";
  account_id: number;
  magnet_url?: string;
  share_url?: string;
  share_password?: string;
  site_id?: string;
  download_url?: string;
  nanshare_slug?: string;
  nanshare_source?: string;
  nanshare_links?: string[];
  title: string;
  tmdb_id: number;
  year?: number;
  season?: number;
  episodes?: number[];
  save_resource?: boolean;
}

export interface CloudSourcePayload {
  account_id: number;
  magnet_url?: string;
  share_url?: string;
  share_password?: string;
  site_id?: string;
  download_url?: string;
  nanshare_slug?: string;
  nanshare_source?: string;
  nanshare_links?: string[];
}

export interface CloudImportResult {
  source_id: number;
  files: CloudFileView[];
}

/** Check a cloud source is still reachable before the import is submitted. */
export function validateCloudSource(
  payload: CloudSourcePayload,
): Promise<{ valid: boolean }> {
  return unwrap(
    request<ApiEnvelope<{ valid: boolean }>>("/cloud-import/validate", {
      method: "POST",
      body: JSON.stringify(payload),
    }),
  );
}

/** Register a magnet, site or Quark share resource in a library without calling Quark. */
export function importCloudMagnet(
  libraryId: number,
  payload: CloudImportPayload,
): Promise<CloudImportResult> {
  return unwrap(
    request<ApiEnvelope<CloudImportResult>>(
      `/libraries/${libraryId}/cloud-import`,
      { method: "POST", body: JSON.stringify(payload) },
    ),
  );
}

/** State of a library file's cloud backing; rejects with 404 for normal files. */
export function getCloudFileState(fileId: number): Promise<CloudFileView> {
  return unwrap(
    request<ApiEnvelope<CloudFileView>>(`/library-files/${fileId}/cloud`),
  );
}

/** Ensure the first-play prepare job exists (admin only). */
export function prepareCloudFile(fileId: number): Promise<CloudFileView> {
  return unwrap(
    request<ApiEnvelope<CloudFileView>>(`/library-files/${fileId}/cloud-prepare`, {
      method: "POST",
    }),
  );
}

/** Remember which parsed file to download when a magnet has several candidates. */
export function selectCloudFile(
  cloudFileId: number,
  selection: { file_no: number; file_name: string; size: number },
): Promise<CloudFileView> {
  return unwrap(
    request<ApiEnvelope<CloudFileView>>(`/cloud-files/${cloudFileId}/select-file`, {
      method: "POST",
      body: JSON.stringify(selection),
    }),
  );
}
