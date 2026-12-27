"use client";

import { useTranslations } from "next-intl";

import { useCallback, useEffect, useRef, useState } from "react";

import { ErrorBanner, Toggle } from "@/components/cloud-push-ui";
import { useToast } from "@/components/feedback";
import {
  SettingsList,
  SettingsRow,
  SettingsSection,
} from "@/components/settings-ui";
import {
  type ChannelPushConfig,
  getChannelPushConfig,
  updateChannelPushConfig,
} from "@/lib/api/channels";

/**
 * 「IM 推送」设置分区：订阅开始下载与入库完成时，通过已接入的 IM 通道推送。
 * 通道账号的绑定由原生客户端与插件管理，网页这里只保留推送事件开关。
 */
export function ImPushSection() {
  const t = useTranslations();
  const toast = useToast();
  const [config, setConfig] = useState<ChannelPushConfig | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  // 只采纳最后一次改开关的响应：连着拨两个开关时，先回来的那份不能把后一个拨回去
  const seqRef = useRef(0);

  const load = useCallback(async () => {
    setLoadError(null);
    try {
      setConfig(await getChannelPushConfig());
    } catch (e) {
      setLoadError((e as Error).message);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const toggle = async (key: keyof ChannelPushConfig, value: boolean) => {
    if (!config) return;
    const seq = ++seqRef.current;
    setError(null);
    setConfig({ ...config, [key]: value });
    try {
      const next = await updateChannelPushConfig({ ...config, [key]: value });
      if (seq === seqRef.current) {
        setConfig(next);
        toast.success(t("settings.imPush.saved"));
      }
    } catch (e) {
      setError((e as Error).message);
      void load();
    }
  };

  if (config == null) {
    return loadError ? (
      <ErrorBanner>{loadError}</ErrorBanner>
    ) : (
      <div className="space-y-2.5">
        <div className="h-[72px] animate-pulse rounded-xl bg-white/[0.04]" />
        <div className="h-[72px] animate-pulse rounded-xl bg-white/[0.04]" />
      </div>
    );
  }

  return (
    <div className="space-y-10">
      <p className="text-sub leading-6 text-[var(--text-muted)]">
        {t("settings.imPush.intro")}
      </p>
      {error && <ErrorBanner>{error}</ErrorBanner>}
      <SettingsSection
        title={t("settings.imPush.eventsTitle")}
        description={t("settings.imPush.eventsDescription")}
      >
        <SettingsList>
          <SettingsRow
            label={t("settings.imPush.pushDispatch")}
            description={t("settings.imPush.pushDispatchHint")}
          >
            <Toggle
              checked={config.push_dispatch}
              label={t("settings.imPush.pushDispatch")}
              onChange={(next) => void toggle("push_dispatch", next)}
            />
          </SettingsRow>
          <SettingsRow
            label={t("settings.imPush.pushImported")}
            description={t("settings.imPush.pushImportedHint")}
          >
            <Toggle
              checked={config.push_imported}
              label={t("settings.imPush.pushImported")}
              onChange={(next) => void toggle("push_imported", next)}
            />
          </SettingsRow>
        </SettingsList>
      </SettingsSection>
    </div>
  );
}
