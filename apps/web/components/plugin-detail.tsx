"use client";

import { useTranslations } from "next-intl";

import type { Route } from "next";
import Link from "next/link";
import { useCallback, useEffect, useState } from "react";

import { ErrorBanner, StatusPill, Toggle } from "@/components/cloud-push-ui";
import { useToast } from "@/components/feedback";
import {
  SETTINGS_BUTTON_CLASS,
  SETTINGS_INPUT_CLASS,
  SETTINGS_PRIMARY_BUTTON_CLASS,
  SettingsList,
  SettingsRow,
  SettingsSection,
} from "@/components/settings-ui";
import {
  getWasmPlugin,
  getWasmPluginLogs,
  getWasmPluginSettings,
  resetWasmPluginSettings,
  setWasmPluginEnabled,
  updateWasmPluginSettings,
  type WasmLogsView,
  type WasmPluginView,
  type WasmSettingsField,
  type WasmSettingsView,
} from "@/lib/api/wasm-plugins";

const PAN_TYPE_KEY_ALIASES: Record<string, string> = {
  "115": "pan115",
  "123": "pan123",
};

function hasFieldOptions(field: WasmSettingsField): boolean {
  return field.type === "list" && Boolean(field.options && field.options.length > 0);
}

function fieldOptionLabel(
  t: ReturnType<typeof useTranslations>,
  option: string,
): string {
  const messageKey = `media.pansou.panTypes.${PAN_TYPE_KEY_ALIASES[option] ?? option}`;
  return t.has(messageKey as never) ? t(messageKey as never) : option;
}

function valuesFromFields(fields: WasmSettingsField[]): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const field of fields) {
    if (field.secret) {
      // 敏感字段留空 = 不修改，不回显已保存的值
      out[field.key] = "";
    } else if (field.type === "boolean") {
      out[field.key] = Boolean(field.value);
    } else if (field.type === "list") {
      if (hasFieldOptions(field)) {
        const options = field.options ?? [];
        out[field.key] = Array.isArray(field.value)
          ? field.value.map(String).filter((item) => options.includes(item))
          : [];
      } else {
        out[field.key] = Array.isArray(field.value)
          ? field.value.join("\n")
          : field.value == null
            ? ""
            : String(field.value);
      }
    } else {
      out[field.key] = field.value == null ? "" : String(field.value);
    }
  }
  return out;
}

function payloadFromValues(
  fields: WasmSettingsField[],
  values: Record<string, unknown>,
): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const field of fields) {
    const raw = values[field.key];
    if (field.secret) {
      if (typeof raw === "string" && raw.trim() !== "") out[field.key] = raw;
      continue;
    }
    if (field.type === "boolean") {
      out[field.key] = Boolean(raw);
    } else if (field.type === "number" || field.type === "integer") {
      const text = raw == null ? "" : String(raw).trim();
      const num = Number(text);
      out[field.key] = text !== "" && Number.isFinite(num) ? num : raw;
    } else if (field.type === "list") {
      if (hasFieldOptions(field)) {
        const options = field.options ?? [];
        const selected = Array.isArray(raw) ? raw.map(String) : [];
        out[field.key] = options.filter((option) => selected.includes(option));
      } else {
        out[field.key] = String(raw ?? "")
          .split(/\n|,|，/)
          .map((item) => item.trim())
          .filter(Boolean);
      }
    } else {
      out[field.key] = raw == null ? "" : String(raw);
    }
  }
  return out;
}

/** 插件详情：读取 Go 侧 wasm-plugins 详情、设置与日志，内置与 WASM 插件共用。 */
export function PluginDetailView({ id }: { id: string }) {
  const t = useTranslations();
  const toast = useToast();
  const [plugin, setPlugin] = useState<WasmPluginView | null>(null);
  const [settings, setSettings] = useState<WasmSettingsView | null>(null);
  const [logs, setLogs] = useState<WasmLogsView | null>(null);
  const [values, setValues] = useState<Record<string, unknown>>({});
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const load = useCallback(async () => {
    try {
      const [nextPlugin, nextSettings, nextLogs] = await Promise.all([
        getWasmPlugin(id),
        getWasmPluginSettings(id),
        getWasmPluginLogs(id, 30),
      ]);
      setPlugin(nextPlugin);
      setSettings(nextSettings);
      setLogs(nextLogs);
      setValues(valuesFromFields(nextSettings.fields));
      setError(null);
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : t("settings.plugins.loadFailed"));
    }
  }, [id, t]);

  useEffect(() => {
    void load();
  }, [load]);

  if (error && plugin === null) {
    return (
      <div className="space-y-4">
        <ErrorBanner>{error}</ErrorBanner>
        <Link href={"/settings/plugins" as Route} className="text-sub text-[var(--accent)]">
          {t("settings.wasmPlugins.back")}
        </Link>
      </div>
    );
  }

  if (plugin === null || settings === null) {
    return <p className="px-1 text-sub text-[var(--text-muted)]">{t("settings.plugins.loading")}</p>;
  }

  const toggleEnabled = async (next: boolean) => {
    setBusy(true);
    try {
      setPlugin(await setWasmPluginEnabled(plugin.id, next));
      toast.success(
        next ? t("settings.pluginDetail.enabled") : t("settings.pluginDetail.disabled"),
      );
    } catch (err: unknown) {
      toast.error(
        err instanceof Error
          ? err.message
          : next
            ? t("settings.wasmPlugins.enableFailed")
            : t("settings.wasmPlugins.disableFailed"),
      );
    } finally {
      setBusy(false);
    }
  };

  const saveSettings = async () => {
    setBusy(true);
    try {
      const next = await updateWasmPluginSettings(
        plugin.id,
        payloadFromValues(settings.fields, values),
      );
      setSettings(next);
      setValues(valuesFromFields(next.fields));
      setPlugin(await getWasmPlugin(plugin.id));
      toast.success(t("settings.wasmPlugins.saved"));
    } catch (err: unknown) {
      toast.error(err instanceof Error ? err.message : t("settings.wasmPlugins.saveFailed"));
    } finally {
      setBusy(false);
    }
  };

  const resetSettings = async () => {
    setBusy(true);
    try {
      const next = await resetWasmPluginSettings(plugin.id);
      setSettings(next);
      setValues(valuesFromFields(next.fields));
      toast.success(t("settings.wasmPlugins.resetDone"));
    } catch (err: unknown) {
      toast.error(err instanceof Error ? err.message : t("settings.wasmPlugins.resetFailed"));
    } finally {
      setBusy(false);
    }
  };

  const stateTone = plugin.state === "failed" ? "danger" : plugin.enabled ? "ok" : "neutral";
  const stateLabel =
    plugin.state === "failed"
      ? t("settings.wasmPlugins.statusFailed")
      : plugin.enabled
        ? t("settings.wasmPlugins.statusActive")
        : t("settings.wasmPlugins.statusDisabled");

  return (
    <div className="space-y-10">
      <div className="space-y-3">
        <Link href={"/settings/plugins" as Route} className="text-sub text-[var(--accent)]">
          {t("settings.wasmPlugins.back")}
        </Link>
        <div className="flex flex-wrap items-center gap-3">
          <h2 className="text-title font-semibold text-[var(--text)]">{plugin.name}</h2>
          <StatusPill tone={stateTone} label={stateLabel} />
        </div>
        {plugin.description && (
          <p className="text-body leading-relaxed text-[var(--text-muted)]">{plugin.description}</p>
        )}
        <p className="text-caption text-[var(--text-faint)]">
          {plugin.builtin ? t("settings.wasmPlugins.builtin") : t("settings.wasmPlugins.thirdParty")}
          {" · "}v{plugin.version}
          {" · "}
          <span className="font-mono">{plugin.id}</span>
        </p>
        <div className="flex items-center gap-3 pt-1">
          <Toggle
            checked={plugin.enabled}
            label={plugin.name}
            disabled={busy}
            onChange={(next) => void toggleEnabled(next)}
          />
          <span className="text-sub text-[var(--text-muted)]">
            {plugin.enabled ? t("settings.pluginDetail.enabled") : t("settings.pluginDetail.disabled")}
          </span>
        </div>
        {plugin.last_error && <ErrorBanner>{plugin.last_error}</ErrorBanner>}
      </div>

      <SettingsSection title={t("settings.wasmPlugins.settings")}>
        {settings.fields.length === 0 ? (
          <p className="px-1 text-sub text-[var(--text-muted)]">{t("settings.wasmPlugins.noSettings")}</p>
        ) : (
          <div className="css-glass space-y-5 !rounded-xl px-4 py-4">
            {settings.fields.map((field) => {
              const fieldId = `wasm-setting-${field.key}`;
              const raw = values[field.key];
              if (field.type === "boolean") {
                return (
                  <div key={field.key} className="flex items-center justify-between gap-4">
                    <label htmlFor={fieldId} className="text-sub font-medium text-[var(--text)]">
                      {field.label || field.key}
                    </label>
                    <Toggle
                      checked={Boolean(raw)}
                      label={field.label || field.key}
                      disabled={busy}
                      onChange={(next) => setValues((prev) => ({ ...prev, [field.key]: next }))}
                    />
                  </div>
                );
              }
              const secret = field.secret;
              const checkboxes = hasFieldOptions(field);
              const fieldLabel = (
                <>
                  {field.label || field.key}
                  {field.required ? " *" : ""}
                </>
              );
              return (
                <div key={field.key} className="space-y-1.5">
                  {checkboxes ? (
                    <span id={fieldId} className="block text-sub font-medium text-[var(--text)]">
                      {fieldLabel}
                    </span>
                  ) : (
                    <label htmlFor={fieldId} className="block text-sub font-medium text-[var(--text)]">
                      {fieldLabel}
                    </label>
                  )}
                  {checkboxes ? (
                    <div
                      role="group"
                      aria-labelledby={fieldId}
                      className="flex flex-wrap gap-x-5 gap-y-2.5 pt-1"
                    >
                      {(field.options ?? []).map((option) => {
                        const optionId = `${fieldId}-${option}`;
                        const checked = Array.isArray(raw) && raw.includes(option);
                        return (
                          <label
                            key={option}
                            htmlFor={optionId}
                            className="flex cursor-pointer items-center gap-2 text-sub text-[var(--text)]"
                          >
                            <input
                              id={optionId}
                              type="checkbox"
                              checked={checked}
                              disabled={busy}
                              onChange={(e) =>
                                setValues((prev) => {
                                  const prevValue = prev[field.key];
                                  const current = Array.isArray(prevValue)
                                    ? prevValue.map(String)
                                    : [];
                                  const next = e.target.checked
                                    ? [...current, option]
                                    : current.filter((item) => item !== option);
                                  const options = field.options ?? [];
                                  return {
                                    ...prev,
                                    [field.key]: options.filter((item) => next.includes(item)),
                                  };
                                })
                              }
                              className="size-4 shrink-0 accent-[var(--accent)]"
                            />
                            {fieldOptionLabel(t, option)}
                          </label>
                        );
                      })}
                    </div>
                  ) : field.type === "list" ? (
                    <textarea
                      id={fieldId}
                      rows={3}
                      className={`${SETTINGS_INPUT_CLASS} w-full resize-y`}
                      placeholder={t("settings.wasmPlugins.listPlaceholder")}
                      value={raw == null ? "" : String(raw)}
                      disabled={busy}
                      onChange={(e) => setValues((prev) => ({ ...prev, [field.key]: e.target.value }))}
                    />
                  ) : field.options && field.options.length > 0 ? (
                    <select
                      id={fieldId}
                      className={`${SETTINGS_INPUT_CLASS} w-full`}
                      value={raw == null ? "" : String(raw)}
                      disabled={busy}
                      onChange={(e) => setValues((prev) => ({ ...prev, [field.key]: e.target.value }))}
                    >
                      {field.options.map((option) => (
                        <option key={option} value={option}>
                          {option}
                        </option>
                      ))}
                    </select>
                  ) : (
                    <input
                      id={fieldId}
                      type={
                        secret
                          ? "password"
                          : field.type === "number" || field.type === "integer"
                            ? "number"
                            : "text"
                      }
                      autoComplete={secret ? "new-password" : "off"}
                      className={`${SETTINGS_INPUT_CLASS} w-full`}
                      min={field.minimum}
                      max={field.maximum}
                      placeholder={
                        secret
                          ? field.has_value
                            ? t("settings.wasmPlugins.secretSet")
                            : t("settings.wasmPlugins.secretUnset")
                          : undefined
                      }
                      value={raw == null ? "" : String(raw)}
                      disabled={busy}
                      onChange={(e) => setValues((prev) => ({ ...prev, [field.key]: e.target.value }))}
                    />
                  )}
                </div>
              );
            })}
            <div className="flex flex-wrap gap-3 pt-1">
              <button
                type="button"
                disabled={busy}
                className={SETTINGS_PRIMARY_BUTTON_CLASS}
                onClick={() => void saveSettings()}
              >
                {t("settings.wasmPlugins.save")}
              </button>
              <button
                type="button"
                disabled={busy}
                className={SETTINGS_BUTTON_CLASS}
                onClick={() => void resetSettings()}
              >
                {t("settings.wasmPlugins.reset")}
              </button>
            </div>
          </div>
        )}
      </SettingsSection>

      <SettingsSection title={t("settings.wasmPlugins.permissions")}>
        {plugin.permissions.length === 0 ? (
          <p className="px-1 text-sub text-[var(--text-muted)]">{t("settings.plugins.none")}</p>
        ) : (
          <SettingsList>
            {plugin.permissions.map((perm) => (
              <SettingsRow
                key={perm.name}
                label={<span className="font-mono text-sub">{perm.name}</span>}
                description={JSON.stringify(perm.details)}
              >
                <StatusPill
                  tone={perm.approved ? "ok" : "neutral"}
                  label={perm.approved ? t("settings.pluginDetail.enabled") : t("settings.wasmPlugins.statusDisabled")}
                />
              </SettingsRow>
            ))}
          </SettingsList>
        )}
      </SettingsSection>

      <SettingsSection title={t("settings.wasmPlugins.logs")}>
        <SettingsList>
          {!logs || logs.logs.length === 0 ? (
            <SettingsRow label={t("settings.wasmPlugins.noLogs")} />
          ) : (
            logs.logs.map((entry) => (
              <SettingsRow
                key={entry.id}
                label={<span className="break-words text-sub">{entry.message}</span>}
                description={`${entry.created_at} · ${entry.level}`}
              />
            ))
          )}
        </SettingsList>
      </SettingsSection>

      <SettingsSection title={t("settings.wasmPlugins.audit")}>
        <SettingsList>
          {!logs || logs.audit.length === 0 ? (
            <SettingsRow label={t("settings.wasmPlugins.noAudit")} />
          ) : (
            logs.audit.map((entry) => (
              <SettingsRow
                key={entry.id}
                label={<span className="font-mono text-sub">{entry.action}</span>}
                description={`${entry.created_at} · ${JSON.stringify(entry.detail)}`}
              />
            ))
          )}
        </SettingsList>
      </SettingsSection>
    </div>
  );
}
