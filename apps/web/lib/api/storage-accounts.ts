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

export type StorageProviderID = string;
export type StorageAccountStatus = "ok" | "expired" | "error";

export interface StorageProviderField {
  key: string;
  label: string;
  type: "text" | "password" | "textarea";
  placeholder?: string;
  hint?: string;
  required: boolean;
  secret: boolean;
}

export interface StorageProvider {
  id: StorageProviderID;
  name: string;
  fields: StorageProviderField[];
  help?: string;
  qr_login?: boolean;
}

export interface StorageAccount {
  id: number;
  provider: StorageProviderID;
  provider_name?: string;
  name: string;
  user_id: string;
  user_name: string;
  status: StorageAccountStatus;
  status_message: string | null;
  last_checked_at: string | null;
  /** Quark offline-download transfer folder (empty/default when not Quark). */
  cloud_transfer_path?: string;
  /** Quark organized library folder (empty/default when not Quark). */
  cloud_organize_path?: string;
  created_at: string;
  updated_at: string;
}

export interface StorageAccountPayload {
  provider?: StorageProviderID;
  name?: string;
  credentials?: Record<string, string>;
  cloud_transfer_path?: string;
  cloud_organize_path?: string;
}

export function listStorageProviders(): Promise<StorageProvider[]> {
  return unwrap(
    request<ApiEnvelope<{ items: StorageProvider[] }>>("/storage/providers"),
  ).then((data) => data.items);
}

export function listStorageAccounts(): Promise<StorageAccount[]> {
  return unwrap(request<ApiEnvelope<{ items: StorageAccount[] }>>("/storage/accounts")).then(
    (data) => data.items,
  );
}

export function createStorageAccount(payload: StorageAccountPayload): Promise<StorageAccount> {
  return unwrap(
    request<ApiEnvelope<StorageAccount>>("/storage/accounts", {
      method: "POST",
      body: JSON.stringify(payload),
    }),
  );
}

export function updateStorageAccount(
  id: number,
  payload: StorageAccountPayload,
): Promise<StorageAccount> {
  return unwrap(
    request<ApiEnvelope<StorageAccount>>(`/storage/accounts/${id}`, {
      method: "PUT",
      body: JSON.stringify(payload),
    }),
  );
}

export function deleteStorageAccount(id: number): Promise<void> {
  return request<ApiEnvelope<unknown>>(`/storage/accounts/${id}`, {
    method: "DELETE",
  }).then(() => undefined);
}

export interface StorageQRLoginStart {
  login_id: string;
  provider: StorageProviderID;
  status: "waiting";
  qr_image: string;
  expires_in: number;
}

export interface StorageQRLoginStatus {
  login_id: string;
  provider: StorageProviderID;
  status: "waiting" | "confirmed" | "expired" | "failed";
  message: string;
  account: StorageAccount | null;
  created: boolean;
}

export function startStorageQRLogin(
  provider: StorageProviderID,
  payload: { name?: string; account_id?: number } = {},
): Promise<StorageQRLoginStart> {
  return unwrap(
    request<ApiEnvelope<StorageQRLoginStart>>(
      `/storage/providers/${encodeURIComponent(provider)}/qr-logins`,
      {
        method: "POST",
        body: JSON.stringify(payload),
      },
    ),
  );
}

export function getStorageQRLogin(
  provider: StorageProviderID,
  loginId: string,
): Promise<StorageQRLoginStatus> {
  return unwrap(
    request<ApiEnvelope<StorageQRLoginStatus>>(
      `/storage/providers/${encodeURIComponent(provider)}/qr-logins/${encodeURIComponent(loginId)}`,
    ),
  );
}

export function cancelStorageQRLogin(
  provider: StorageProviderID,
  loginId: string,
): Promise<{ cancelled: boolean }> {
  return unwrap(
    request<ApiEnvelope<{ cancelled: boolean }>>(
      `/storage/providers/${encodeURIComponent(provider)}/qr-logins/${encodeURIComponent(loginId)}`,
      { method: "DELETE" },
    ),
  );
}

export function checkStorageAccount(id: number): Promise<StorageAccount> {
  return unwrap(
    request<ApiEnvelope<StorageAccount>>(`/storage/accounts/${id}/check`, {
      method: "POST",
    }),
  );
}
