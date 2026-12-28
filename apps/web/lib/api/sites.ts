import { request } from "@/lib/http";

/** 后端统一响应信封（见 movieclaw_api.schemas.response.ApiResponse） */
interface ApiEnvelope<T> {
  success: boolean;
  code: string;
  message: string;
  data: T;
}

async function unwrap<T>(promise: Promise<ApiEnvelope<T>>): Promise<T> {
  return (await promise).data;
}

// ---------------------------------------------------------------------------
// 内置公开 BT 站点目录
// ---------------------------------------------------------------------------

export interface AuthTypeRequirement {
  auth_type: string;
  required_fields: string[];
}

/** 目录项：一个内置公开 BT 站点（无需账号/鉴权）。 */
export interface CatalogItem {
  site_id: string;
  display_name: string;
  base_url: string;
  supported_auth_types: AuthTypeRequirement[];
}

export type SiteStatus = "active" | "failed";

/** 内置 BT 站点的启停与验证状态。 */
export interface ConfiguredSite {
  site_id: string;
  display_name: string;
  base_url: string;
  web_base_url: string;
  auth_type: string;
  enabled: boolean;
  status: SiteStatus;
  usable: boolean;
  last_verified_at: string | null;
  last_checked_at: string | null;
  last_error: string | null;
  created_at: string | null;
  updated_at: string | null;
}

export function listSiteCatalog(init?: RequestInit): Promise<CatalogItem[]> {
  return unwrap(request<ApiEnvelope<CatalogItem[]>>("/sites/catalog", init));
}

export function listConfiguredSites(init?: RequestInit): Promise<ConfiguredSite[]> {
  return unwrap(request<ApiEnvelope<ConfiguredSite[]>>("/sites", init));
}

export function getConfiguredSite(siteId: string, init?: RequestInit): Promise<ConfiguredSite> {
  return unwrap(request<ApiEnvelope<ConfiguredSite>>(`/sites/${siteId}`, init));
}

/** 启用 / 停用内置 BT 站点。 */
export function setSiteEnabled(siteId: string, enabled: boolean): Promise<ConfiguredSite> {
  return unwrap(
    request<ApiEnvelope<ConfiguredSite>>(`/sites/${siteId}/status`, {
      method: "PATCH",
      body: JSON.stringify({ enabled }),
    }),
  );
}

/** 手动重新探测一次站点可用性。 */
export function reverifySite(siteId: string): Promise<ConfiguredSite> {
  return unwrap(
    request<ApiEnvelope<ConfiguredSite>>(`/sites/${siteId}/verify`, { method: "POST" }),
  );
}

export interface ResolvedSiteDownload {
  url: string;
  extra?: string | null;
}

/** 按需解析站点资源的真实下载/网盘链接（如 UHDC 夸克网盘）。 */
export function resolveSiteDownload(
  siteId: string,
  pageUrl: string,
  init?: RequestInit,
): Promise<ResolvedSiteDownload> {
  return unwrap(
    request<ApiEnvelope<ResolvedSiteDownload>>(`/sites/${siteId}/resolve-download`, {
      ...init,
      method: "POST",
      body: JSON.stringify({ url: pageUrl }),
    }),
  );
}
