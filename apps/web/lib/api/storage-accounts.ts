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
  created_at: string;
  updated_at: string;
}

export interface StorageAccountPayload {
  provider?: StorageProviderID;
  name?: string;
  credentials?: Record<string, string>;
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

export function checkStorageAccount(id: number): Promise<StorageAccount> {
  return unwrap(
    request<ApiEnvelope<StorageAccount>>(`/storage/accounts/${id}/check`, {
      method: "POST",
    }),
  );
}
