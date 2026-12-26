"use client";

import { useTranslations } from "next-intl";

import { useCallback, useEffect, useState } from "react";

import { ErrorBanner, StatusPill, Toggle } from "@/components/cloud-push-ui";
import { useToast } from "@/components/feedback";
import { SettingsList, SettingsRow, SettingsSection } from "@/components/settings-ui";
import {
  listWasmPlugins,
  setWasmPluginEnabled,
  type WasmPluginView,
} from "@/lib/api/wasm-plugins";
import type { Tone } from "@/lib/cloud-push-display";

function pluginTone(p: WasmPluginView): Tone {
  if (p.state === "failed") return "danger";
  if (!p.enabled || p.state === "disabled") return "neutral";
  if (p.state === "active") return "ok";
  return "warn";
}

/**
 * 设置 → 插件：读取 Go 侧 `/api/v1/wasm-plugins` 新契约。
 * 内置插件（含 nanshare-re0）与 WASM 插件共用列表、启停与设置表单。
 */
export function PluginsPage() {
  const t = useTranslations();
  const toast = useToast();
  const [plugins, setPlugins] = useState<WasmPluginView[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState<string | null>(null);

  const reload = useCallback(() => {
    listWasmPlugins()
      .then((items) => {
        setPlugins(items);
        setError(null);
      })
      .catch((err: unknown) =>
        setError(err instanceof Error ? err.message : t("settings.plugins.loadFailed")),
      );
  }, [t]);

  useEffect(() => {
    reload();
  }, [reload]);

  const toggle = async (p: WasmPluginView, next: boolean) => {
    setBusy(p.id);
    try {
      await setWasmPluginEnabled(p.id, next);
      toast.success(
        next ? t("settings.pluginDetail.enabled") : t("settings.pluginDetail.disabled"),
      );
      reload();
    } catch (err: unknown) {
      toast.error(
        err instanceof Error
          ? err.message
          : next
            ? t("settings.wasmPlugins.enableFailed")
            : t("settings.wasmPlugins.disableFailed"),
      );
    } finally {
      setBusy(null);
    }
  };

  const builtin = plugins?.filter((p) => p.builtin) ?? [];
  const thirdParty = plugins?.filter((p) => !p.builtin) ?? [];

  const renderSection = (title: string, items: WasmPluginView[]) => (
    <SettingsSection title={title}>
      <SettingsList>
        {items.map((p) => {
          const stateLabel =
            p.state === "failed"
              ? t("settings.wasmPlugins.statusFailed")
              : p.enabled && p.state === "active"
                ? t("settings.wasmPlugins.statusActive")
                : t("settings.wasmPlugins.statusDisabled");
          return (
            <SettingsRow
              key={p.id}
              label={p.name}
              description={
                <span className="flex flex-wrap items-center gap-x-2 gap-y-1">
                  <span>{p.description}</span>
                  <span className="text-[var(--text-faint)]">{p.id}</span>
                </span>
              }
              href={`/settings/plugins/${encodeURIComponent(p.id)}`}
            >
              <StatusPill tone={pluginTone(p)} label={stateLabel} />
              <Toggle
                checked={p.enabled}
                label={p.name}
                disabled={busy === p.id}
                onChange={(next) => void toggle(p, next)}
              />
            </SettingsRow>
          );
        })}
      </SettingsList>
    </SettingsSection>
  );

  return (
    <div className="space-y-10">
      {error && <ErrorBanner>{error}</ErrorBanner>}
      {plugins === null ? (
        !error && <p className="px-1 text-sub text-[var(--text-muted)]">{t("settings.plugins.loading")}</p>
      ) : plugins.length === 0 ? (
        <p className="px-1 text-sub text-[var(--text-muted)]">{t("settings.wasmPlugins.noPlugins")}</p>
      ) : (
        <>
          <p className="px-1 text-caption leading-5 text-[var(--text-faint)]">
            {t("settings.wasmPlugins.listHint")}
          </p>
          {builtin.length > 0 && renderSection(t("settings.wasmPlugins.builtin"), builtin)}
          {thirdParty.length > 0 && renderSection(t("settings.wasmPlugins.thirdParty"), thirdParty)}
        </>
      )}
    </div>
  );
}
