import { request } from "@/lib/http";

interface ApiEnvelope<T> {
  success: boolean;
  code: string;
  message: string;
  data: T;
}

export interface WasmPluginPermission {
  name: string;
  details: Record<string, unknown>;
  approved: boolean;
}

export interface WasmPluginView {
  id: string;
  name: string;
  publisher: string;
  description: string;
  state: string;
  enabled: boolean;
  version: string;
  api_version: number;
  active_version: string | null;
  pending_version?: string | null;
  permissions: WasmPluginPermission[];
  approved_permissions: string[];
  installed_at: string;
  updated_at: string;
  last_error: string | null;
  kv_usage: { keys: number; bytes: number };
  web_enabled: boolean;
  builtin: boolean;
  removable: boolean;
  readme?: string;
}

export interface WasmSettingsField {
  key: string;
  label: string;
  type: string;
  secret: boolean;
  required: boolean;
  options?: string[];
  minimum?: number;
  maximum?: number;
  integer?: boolean;
  item_type?: string;
  value: unknown;
  has_value: boolean;
}

export interface WasmSettingsView {
  plugin_id: string;
  fields: WasmSettingsField[];
  values: Record<string, unknown>;
}

export interface WasmLogEntry {
  id: number;
  level: string;
  message: string;
  fields: Record<string, unknown>;
  created_at: string;
}

export interface WasmAuditEntry {
  id: number;
  action: string;
  detail: Record<string, unknown>;
  created_at: string;
}

export interface WasmLogsView {
  logs: WasmLogEntry[];
  audit: WasmAuditEntry[];
}

export async function listWasmPlugins(): Promise<WasmPluginView[]> {
  const data = (
    await request<ApiEnvelope<{ items: WasmPluginView[] }>>("/wasm-plugins")
  ).data;
  return data.items ?? [];
}

export async function getWasmPlugin(id: string): Promise<WasmPluginView> {
  return (
    await request<ApiEnvelope<WasmPluginView>>(
      `/wasm-plugins/${encodeURIComponent(id)}`,
    )
  ).data;
}

export async function setWasmPluginEnabled(
  id: string,
  enabled: boolean,
): Promise<WasmPluginView> {
  return (
    await request<ApiEnvelope<WasmPluginView>>(
      `/wasm-plugins/${encodeURIComponent(id)}/enabled`,
      {
        method: "PUT",
        body: JSON.stringify({ enabled }),
      },
    )
  ).data;
}

export async function getWasmPluginSettings(
  id: string,
): Promise<WasmSettingsView> {
  return (
    await request<ApiEnvelope<WasmSettingsView>>(
      `/wasm-plugins/${encodeURIComponent(id)}/settings`,
    )
  ).data;
}

export async function updateWasmPluginSettings(
  id: string,
  values: Record<string, unknown>,
): Promise<WasmSettingsView> {
  return (
    await request<ApiEnvelope<WasmSettingsView>>(
      `/wasm-plugins/${encodeURIComponent(id)}/settings`,
      {
        method: "PUT",
        body: JSON.stringify({ values }),
      },
    )
  ).data;
}

export async function resetWasmPluginSettings(
  id: string,
): Promise<WasmSettingsView> {
  return (
    await request<ApiEnvelope<WasmSettingsView>>(
      `/wasm-plugins/${encodeURIComponent(id)}/settings/reset`,
      { method: "POST" },
    )
  ).data;
}

export async function getWasmPluginLogs(
  id: string,
  limit = 50,
): Promise<WasmLogsView> {
  return (
    await request<ApiEnvelope<WasmLogsView>>(
      `/wasm-plugins/${encodeURIComponent(id)}/logs?limit=${limit}`,
    )
  ).data;
}
