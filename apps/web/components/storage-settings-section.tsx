"use client";

import { useLocale, useTranslations } from "next-intl";
import { useCallback, useEffect, useRef, useState } from "react";

import { useConfirm } from "@/components/feedback";
import { Modal } from "@/components/modal";
import {
  SETTINGS_BUTTON_CLASS,
  SETTINGS_DANGER_BUTTON_CLASS,
  SETTINGS_INPUT_CLASS,
  SETTINGS_PRIMARY_BUTTON_CLASS,
  SettingsEmpty,
  SettingsList,
  SettingsRow,
  SettingsSection,
  SettingsTabs,
} from "@/components/settings-ui";
import {
  cancelStorageQRLogin,
  checkStorageAccount,
  createStorageAccount,
  deleteStorageAccount,
  getStorageQRLogin,
  listStorageAccounts,
  listStorageProviders,
  startStorageQRLogin,
  updateStorageAccount,
  type StorageAccount,
  type StorageProvider,
  type StorageQRLoginStart,
} from "@/lib/api/storage-accounts";
import { formatRelativeTime } from "@/lib/time";
import { useVisiblePolling } from "@/lib/use-visible-polling";

function statusTone(status: StorageAccount["status"]): string {
  if (status === "ok") return "bg-[var(--ok)]/15 text-[var(--ok)]";
  if (status === "expired") return "bg-[var(--warn)]/15 text-[var(--warn)]";
  return "bg-[var(--danger)]/15 text-[var(--danger)]";
}

/**
 * 「存储」设置分区：管理用于读取云盘分享的存储账号。
 * 存储类型由后端 provider 注册表提供，新增网盘无需修改本页面。
 */
export function StorageSettingsSection() {
  const t = useTranslations();
  const locale = useLocale();
  const confirm = useConfirm();
  const [accounts, setAccounts] = useState<StorageAccount[]>([]);
  const [providers, setProviders] = useState<StorageProvider[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [drawer, setDrawer] = useState<"add" | StorageAccount | null>(null);
  const [checking, setChecking] = useState<number | null>(null);

  const load = useCallback(async () => {
    setError(null);
    try {
      const [rows, types] = await Promise.all([listStorageAccounts(), listStorageProviders()]);
      setAccounts(rows);
      setProviders(types);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const check = async (account: StorageAccount) => {
    if (checking !== null) return;
    setChecking(account.id);
    setError(null);
    try {
      const updated = await checkStorageAccount(account.id);
      setAccounts((rows) => rows.map((row) => (row.id === updated.id ? updated : row)));
    } catch (e) {
      setError((e as Error).message);
      void load();
    } finally {
      setChecking(null);
    }
  };

  const remove = async (account: StorageAccount) => {
    const ok = await confirm({
      title: t("settings.storageAccounts.deleteTitle", { name: account.name }),
      description: t("settings.storageAccounts.deleteHint"),
      confirmLabel: t("common.delete"),
      tone: "danger",
    });
    if (!ok) return;
    try {
      await deleteStorageAccount(account.id);
      setAccounts((rows) => rows.filter((row) => row.id !== account.id));
    } catch (e) {
      setError((e as Error).message);
    }
  };

  return (
    <div className="space-y-8">
      <SettingsSection
        title={t("settings.storageAccounts.listTitle")}
        description={t("settings.storageAccounts.listDescription")}
        action={
          <button
            type="button"
            onClick={() => setDrawer("add")}
            disabled={providers.length === 0}
            className={SETTINGS_PRIMARY_BUTTON_CLASS}
          >
            {t("settings.storageAccounts.add")}
          </button>
        }
        footnote={t("settings.storageAccounts.footnote")}
      >
        {error && (
          <p className="mb-3 rounded-lg border border-red-400/25 bg-red-500/10 px-3.5 py-2.5 text-ui leading-6 text-red-200">
            {error}
          </p>
        )}
        {loading ? (
          <SettingsEmpty title={t("settings.storageAccounts.loading")} />
        ) : accounts.length === 0 ? (
          <SettingsEmpty title={t("settings.storageAccounts.empty")} />
        ) : (
          <SettingsList>
            {accounts.map((account) => (
              <SettingsRow
                key={account.id}
                label={
                  <span className="flex items-center gap-2">
                    {account.name}
                    <span className="rounded-md bg-white/[0.06] px-1.5 py-0.5 text-micro uppercase text-[var(--text-muted)]">
                      {providerLabel(t, providers, account.provider, account.provider_name)}
                    </span>
                  </span>
                }
                description={
                  <>
                    {account.user_name || account.user_id ? (
                      <span className="mr-2">{account.user_name || account.user_id}</span>
                    ) : null}
                    {account.last_checked_at
                      ? t("settings.storageAccounts.checkedAt", {
                          when: formatRelativeTime(account.last_checked_at, locale),
                        })
                      : null}
                    {account.status_message && account.status !== "ok" && (
                      <span className="ml-2 text-[var(--danger)]">{account.status_message}</span>
                    )}
                  </>
                }
              >
                <span
                  className={`rounded-full px-2 py-0.5 text-caption font-medium ${statusTone(account.status)}`}
                >
                  {account.status === "ok"
                    ? t("settings.storageAccounts.statusOk")
                    : account.status === "expired"
                      ? t("settings.storageAccounts.statusExpired")
                      : t("settings.storageAccounts.statusError")}
                </span>
                <button
                  type="button"
                  disabled={checking !== null}
                  onClick={() => void check(account)}
                  className={SETTINGS_BUTTON_CLASS}
                >
                  {checking === account.id
                    ? t("settings.storageAccounts.checking")
                    : t("settings.storageAccounts.check")}
                </button>
                <button
                  type="button"
                  onClick={() => setDrawer(account)}
                  className={SETTINGS_BUTTON_CLASS}
                >
                  {t("settings.storageAccounts.edit")}
                </button>
                <button
                  type="button"
                  onClick={() => void remove(account)}
                  className={SETTINGS_DANGER_BUTTON_CLASS}
                >
                  {t("common.delete")}
                </button>
              </SettingsRow>
            ))}
          </SettingsList>
        )}
      </SettingsSection>
      {drawer !== null && (
        <StorageAccountDialog
          account={drawer === "add" ? null : drawer}
          providers={providers}
          onClose={() => setDrawer(null)}
          onSaved={(saved) => {
            setAccounts((rows) =>
              drawer === "add"
                ? [...rows, saved]
                : rows.map((row) => (row.id === saved.id ? saved : row)),
            );
            setDrawer(null);
          }}
        />
      )}
    </div>
  );
}

type Translator = ReturnType<typeof useTranslations>;

function providerLabel(
  t: Translator,
  providers: StorageProvider[],
  id: string,
  fallback?: string,
): string {
  const suffix = id.charAt(0).toUpperCase() + id.slice(1);
  for (const key of [
    `settings.storageAccounts.provider${id}`,
    `settings.storageAccounts.provider${suffix}`,
  ]) {
    if (t.has(key as never)) return t(key as never);
  }
  return providers.find((p) => p.id === id)?.name || fallback || id;
}

function fieldLabel(t: Translator, key: string, fallback: string): string {
  const name = `settings.storageAccounts.field.${key}`;
  if (t.has(name as never)) return t(name as never);
  return fallback;
}

function StorageAccountDialog({
  account,
  providers,
  onClose,
  onSaved,
}: {
  account: StorageAccount | null;
  providers: StorageProvider[];
  onClose: () => void;
  onSaved: (account: StorageAccount) => void;
}) {
  const t = useTranslations();
  const [providerID, setProviderID] = useState(
    account?.provider ?? providers[0]?.id ?? "",
  );
  const [name, setName] = useState(account?.name ?? "");
  const [cloudTransferPath, setCloudTransferPath] = useState(
    account?.cloud_transfer_path ?? "",
  );
  const [cloudOrganizePath, setCloudOrganizePath] = useState(
    account?.cloud_organize_path ?? "",
  );
  const [values, setValues] = useState<Record<string, string>>({});
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [tab, setTab] = useState<"scan" | "cookie">(() => {
    if (account !== null) return "cookie";
    return providers[0]?.qr_login ? "scan" : "cookie";
  });
  const provider = providers.find((p) => p.id === providerID) ?? null;
  const supportsQR = provider?.qr_login === true;
  const activeTab = supportsQR ? tab : "cookie";

  const submit = () => {
    if (busy || !provider) return;
    const credentials: Record<string, string> = {};
    for (const field of provider.fields) {
      const value = (values[field.key] ?? "").trim();
      if (value !== "") credentials[field.key] = value;
    }
    for (const field of provider.fields) {
      if (account === null && field.required && !credentials[field.key]) {
        setError(
          t("settings.storageAccounts.fieldRequired", {
            field: fieldLabel(t, field.key, field.label),
          }),
        );
        return;
      }
    }
    if (account === null && Object.keys(credentials).length === 0) {
      const first = provider.fields[0];
      setError(
        t("settings.storageAccounts.fieldRequired", {
          field: first ? fieldLabel(t, first.key, first.label) : provider.name,
        }),
      );
      return;
    }
    setBusy(true);
    setError(null);
    const cloudTransfer = provider.id === "quark" ? cloudTransferPath.trim() : "";
    const cloudOrganize = provider.id === "quark" ? cloudOrganizePath.trim() : "";
    const promise =
      account === null
        ? createStorageAccount({
            provider: provider.id,
            name: name.trim(),
            credentials,
            ...(cloudTransfer ? { cloud_transfer_path: cloudTransfer } : {}),
            ...(cloudOrganize ? { cloud_organize_path: cloudOrganize } : {}),
          })
        : updateStorageAccount(account.id, {
            ...(name.trim() ? { name: name.trim() } : {}),
            ...(Object.keys(credentials).length > 0 ? { credentials } : {}),
            ...(cloudTransfer !== (account.cloud_transfer_path ?? "")
              ? { cloud_transfer_path: cloudTransfer }
              : {}),
            ...(cloudOrganize !== (account.cloud_organize_path ?? "")
              ? { cloud_organize_path: cloudOrganize }
              : {}),
          });
    void promise
      .then(onSaved)
      .catch((e) => setError((e as Error).message))
      .finally(() => setBusy(false));
  };

  const finishQR = async (saved: StorageAccount) => {
    const trimmed = name.trim();
    const transfer = cloudTransferPath.trim();
    const organize = cloudOrganizePath.trim();
    const patch: Parameters<typeof updateStorageAccount>[1] = {};
    if (trimmed && trimmed !== saved.name) patch.name = trimmed;
    if (transfer && transfer !== (saved.cloud_transfer_path ?? "")) {
      patch.cloud_transfer_path = transfer;
    }
    if (organize && organize !== (saved.cloud_organize_path ?? "")) {
      patch.cloud_organize_path = organize;
    }
    if (Object.keys(patch).length === 0) {
      onSaved(saved);
      return;
    }
    try {
      onSaved(await updateStorageAccount(saved.id, patch));
    } catch {
      onSaved(saved);
    }
  };

  return (
    <Modal open onClose={onClose} label={t("settings.storageAccounts.dialogTitle")} width="lg">
      <div className="space-y-4 p-6">
        <h2 className="text-title font-semibold text-white">
          {account === null
            ? t("settings.storageAccounts.add")
            : t("settings.storageAccounts.editTitle", { name: account.name })}
        </h2>
        {account === null && (
          <div>
            <label className="mb-1.5 block text-caption font-medium text-[var(--text-muted)]">
              {t("settings.storageAccounts.provider")}
            </label>
            <div className="flex flex-wrap gap-2" role="radiogroup">
              {providers.map((p) => (
                <button
                  key={p.id}
                  type="button"
                  role="radio"
                  aria-checked={providerID === p.id}
                  onClick={() => {
                    setProviderID(p.id);
                    setValues({});
                    setError(null);
                    setTab(p.qr_login ? "scan" : "cookie");
                  }}
                  className={
                    providerID === p.id ? SETTINGS_PRIMARY_BUTTON_CLASS : SETTINGS_BUTTON_CLASS
                  }
                >
                  {providerLabel(t, providers, p.id, p.name)}
                </button>
              ))}
            </div>
            {provider?.help && (
              <p className="mt-1.5 text-caption leading-5 text-[var(--text-faint)]">
                {provider.help}
              </p>
            )}
          </div>
        )}
        <div>
          <label className="mb-1.5 block text-caption font-medium text-[var(--text-muted)]">
            {t("settings.storageAccounts.name")}
          </label>
          <input
            type="text"
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder={t("settings.storageAccounts.namePlaceholder")}
            autoComplete="off"
            className={`${SETTINGS_INPUT_CLASS} w-full`}
          />
        </div>
        {providerID === "quark" && (
          <>
            <div>
              <label className="mb-1.5 block text-caption font-medium text-[var(--text-muted)]">
                {t("settings.storageAccounts.cloudTransferPath")}
              </label>
              <input
                type="text"
                value={cloudTransferPath}
                onChange={(e) => setCloudTransferPath(e.target.value)}
                placeholder="/MovieClaw/云下载"
                autoComplete="off"
                className={`${SETTINGS_INPUT_CLASS} w-full`}
              />
              <p className="mt-1.5 text-caption leading-5 text-[var(--text-faint)]">
                {t("settings.storageAccounts.cloudTransferPathHint")}
              </p>
            </div>
            <div>
              <label className="mb-1.5 block text-caption font-medium text-[var(--text-muted)]">
                {t("settings.storageAccounts.cloudOrganizePath")}
              </label>
              <input
                type="text"
                value={cloudOrganizePath}
                onChange={(e) => setCloudOrganizePath(e.target.value)}
                placeholder="/MovieClaw/整理"
                autoComplete="off"
                className={`${SETTINGS_INPUT_CLASS} w-full`}
              />
              <p className="mt-1.5 text-caption leading-5 text-[var(--text-faint)]">
                {t("settings.storageAccounts.cloudOrganizePathHint")}
              </p>
            </div>
          </>
        )}
        {supportsQR && (
          <SettingsTabs
            tabs={[
              {
                id: "scan" as const,
                label:
                  account === null
                    ? t("settings.drives.scanLogin")
                    : t("settings.drives.rescan"),
              },
              { id: "cookie" as const, label: t("settings.drives.cookieLogin") },
            ]}
            value={activeTab}
            onChange={setTab}
          />
        )}
        {activeTab === "scan" && provider ? (
          <>
            <StorageQRLoginPanel
              key={provider.id}
              provider={provider}
              providerName={providerLabel(t, providers, provider.id, provider.name)}
              account={account}
              name={name}
              onDone={(saved) => void finishQR(saved)}
            />
            <div className="flex justify-end gap-2">
              <button type="button" onClick={onClose} className={SETTINGS_BUTTON_CLASS}>
                {t("common.close")}
              </button>
            </div>
          </>
        ) : (
          <>
            {provider?.fields.map((field) => (
              <div key={field.key}>
                <label className="mb-1.5 block text-caption font-medium text-[var(--text-muted)]">
                  {fieldLabel(t, field.key, field.label)}
                </label>
                {field.type === "textarea" ? (
                  <textarea
                    value={values[field.key] ?? ""}
                    onChange={(e) => setValues((v) => ({ ...v, [field.key]: e.target.value }))}
                    placeholder={field.placeholder}
                    rows={4}
                    autoComplete="off"
                    className={`${SETTINGS_INPUT_CLASS} w-full resize-y font-mono text-caption`}
                  />
                ) : (
                  <input
                    type={field.secret || field.type === "password" ? "password" : "text"}
                    value={values[field.key] ?? ""}
                    onChange={(e) => setValues((v) => ({ ...v, [field.key]: e.target.value }))}
                    placeholder={field.placeholder}
                    autoComplete="off"
                    className={`${SETTINGS_INPUT_CLASS} w-full`}
                  />
                )}
                {field.hint && (
                  <p className="mt-1.5 text-caption leading-5 text-[var(--text-faint)]">
                    {field.hint}
                  </p>
                )}
              </div>
            ))}
            {error && (
              <p className="rounded-lg border border-red-400/25 bg-red-500/10 px-3.5 py-2.5 text-ui leading-6 text-red-200">
                {error}
              </p>
            )}
            <div className="flex justify-end gap-2">
              <button type="button" onClick={onClose} className={SETTINGS_BUTTON_CLASS}>
                {t("common.cancel")}
              </button>
              <button
                type="button"
                disabled={busy}
                onClick={submit}
                className={SETTINGS_PRIMARY_BUTTON_CLASS}
              >
                {busy ? t("settings.storageAccounts.saving") : t("common.save")}
              </button>
            </div>
          </>
        )}
      </div>
    </Modal>
  );
}

function StorageQRLoginPanel({
  provider,
  providerName,
  account,
  name,
  onDone,
}: {
  provider: StorageProvider;
  providerName: string;
  account: StorageAccount | null;
  name: string;
  onDone: (account: StorageAccount) => void;
}) {
  const t = useTranslations();
  const [login, setLogin] = useState<StorageQRLoginStart | null>(null);
  const [status, setStatus] = useState<"waiting" | "expired" | "failed">("waiting");
  const [message, setMessage] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const loginRef = useRef<StorageQRLoginStart | null>(null);
  const nameRef = useRef(name);
  nameRef.current = name;
  const accountIDRef = useRef(account?.id);
  accountIDRef.current = account?.id;
  const generationRef = useRef(0);
  const finishedRef = useRef(false);

  const begin = useCallback(async () => {
    const generation = ++generationRef.current;
    setBusy(true);
    setError(null);
    setStatus("waiting");
    setMessage("");
    setLogin(null);
    const previous = loginRef.current;
    loginRef.current = null;
    if (previous) {
      void cancelStorageQRLogin(provider.id, previous.login_id).catch(() => {});
    }
    try {
      const started = await startStorageQRLogin(provider.id, {
        ...(nameRef.current.trim() ? { name: nameRef.current.trim() } : {}),
        ...(accountIDRef.current ? { account_id: accountIDRef.current } : {}),
      });
      if (generation !== generationRef.current) {
        void cancelStorageQRLogin(provider.id, started.login_id).catch(() => {});
        return;
      }
      loginRef.current = started;
      setLogin(started);
    } catch (e) {
      if (generation !== generationRef.current) return;
      setLogin(null);
      setError((e as Error).message);
    } finally {
      if (generation === generationRef.current) setBusy(false);
    }
  }, [provider.id]);

  useEffect(() => {
    void begin();
    return () => {
      generationRef.current += 1;
      const current = loginRef.current;
      loginRef.current = null;
      if (current) {
        void cancelStorageQRLogin(provider.id, current.login_id).catch(() => {});
      }
    };
  }, [begin, provider.id]);

  const active = login != null && status === "waiting" && !confirmed;
  useVisiblePolling(
    () => {
      const current = loginRef.current;
      if (!current || finishedRef.current) return;
      void getStorageQRLogin(provider.id, current.login_id)
        .then((snap) => {
          if (finishedRef.current) return;
          if (snap.status === "confirmed") {
            if (snap.account) {
              finishedRef.current = true;
              loginRef.current = null;
              setConfirmed(true);
              onDone(snap.account);
              return;
            }
            setStatus("failed");
            setMessage(snap.message || "");
            return;
          }
          if (snap.status === "waiting") {
            setStatus("waiting");
            return;
          }
          setStatus(snap.status);
          setMessage(snap.message || "");
        })
        .catch(() => {
          /* 轮询失败静默重试（过期由状态自己表达） */
        });
    },
    active ? 1500 : null,
  );

  const failed = status === "expired" || status === "failed";

  return (
    <div className="space-y-4">
      {error && (
        <p className="rounded-lg border border-red-400/25 bg-red-500/10 px-3.5 py-2.5 text-ui leading-6 text-red-200">
          {error}
        </p>
      )}
      <div className="flex flex-col items-center gap-4 rounded-2xl bg-white/[0.03] px-6 py-6 text-center">
        {confirmed ? (
          <p className="text-body font-medium text-[var(--text)]">
            {t("settings.drives.scanned")}
          </p>
        ) : login == null ? (
          busy ? (
            <div className="size-[200px] animate-pulse rounded-2xl bg-white/[0.06]" />
          ) : (
            <button
              type="button"
              disabled={busy}
              onClick={() => void begin()}
              className={SETTINGS_PRIMARY_BUTTON_CLASS}
            >
              {t("settings.drives.retry")}
            </button>
          )
        ) : (
          <>
            {!failed && (
              <div className="rounded-2xl bg-white p-3">
                <img
                  src={login.qr_image}
                  alt={t("settings.drives.qrImage", { name: providerName })}
                  className="size-44"
                />
              </div>
            )}
            <div>
              <p className="text-body font-medium text-[var(--text)]">
                {failed
                  ? t("settings.drives.loginIncomplete")
                  : t("settings.drives.scanWithApp", { name: providerName })}
              </p>
              <p className="mt-1 text-sub text-[var(--text-muted)]">
                {message || (status === "waiting" ? t("settings.drives.confirmOnPhone") : "")}
              </p>
            </div>
            {failed && (
              <button
                type="button"
                disabled={busy}
                onClick={() => void begin()}
                className={SETTINGS_PRIMARY_BUTTON_CLASS}
              >
                {t("settings.drives.rescan")}
              </button>
            )}
          </>
        )}
      </div>
    </div>
  );
}
