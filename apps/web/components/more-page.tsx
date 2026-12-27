"use client";

import { useLocale, useTranslations } from "next-intl";

import type { Route } from "next";
import { useRouter } from "next/navigation";
import { useEffect, useState, type ReactNode } from "react";

import { AccountSwitcherDialog } from "@/components/account-switcher-dialog";
import { AppUpdateEntry } from "@/components/app-update-entry";
import { AvatarBadge } from "@/components/avatar-badge";
import {
  ChevronRightIcon,
  GearIcon,
  LogoutIcon,
  UsersIcon,
} from "@/components/icons";
import { NoticeCenter } from "@/components/notice-center";
import { usePluginNavItems } from "@/components/sidebar";
import { signOut } from "@/lib/account-reload";
import { usePageChrome } from "@/lib/page-chrome";
import { roleLabel } from "@/lib/permissions";
import { useSession } from "@/lib/session";

/**
 * 「我的」页（路由 /my，主题 pages.my 坑位的基础实现）——银玻璃移动端液态玻璃
 * 底栏最右的头像页签（docs/design/web-themes-mobile/04-iOS-液态玻璃底栏.md §3.1）。
 *
 * 版式对齐原生 App 的「我的」页（apps/apple/MovieClaw/Features/Root/MorePage.swift），
 * iOS 设置式分组列表（inset grouped）：
 *   - 头像卡：头像 + 昵称 + `@用户名 · 角色`，整张卡可点进「个人信息」（同 iOS 设置 App
 *     顶部的账户卡），因此常用组里不再单列「个人信息」行；
 *   - 常用：待处理事项（管理员、有事才出现）/ 设置 / 应用更新（有更新才出现）；
 *   - 账号：切换账号 / 退出登录。
 *
 * Netflix 主题有自己的「我的」页（plugins/netflix/src/pages/my-page），会覆盖本页。
 */
export function MorePage() {
  const t = useTranslations();
  const locale = useLocale();
  const router = useRouter();
  const { session } = useSession();
  const [switcherOpen, setSwitcherOpen] = useState(false);
  // 手机没有侧边栏：插件网页（docs/design/plugin-web-pages.md）的入口放在这里
  const pluginItems = usePluginNavItems();

  // 手机顶栏标题「我的」（同 App：这一页是正文字号的行内标题，不是大字标题）
  const setTopBarTitle = usePageChrome()?.setTopBarTitle;
  useEffect(() => setTopBarTitle?.(t("nav.tabs.my")), [setTopBarTitle, t]);

  /**
   * 退出登录：只退当前账号，本浏览器还有别的账号时后端自动切过去，
   * 没有了才去登录页；整页跳转重置全部前端状态（与侧栏用户菜单同一套流程）。
   */
  const handleLogout = async () => {
    await signOut();
  };

  return (
    <div className="scroll-thin scroll-safe h-full overflow-y-auto">
      <div className="mx-auto w-full max-w-2xl px-4 pb-10 pt-4 md:px-6 md:pt-10">
        {/* 头像卡：整张可点进个人信息，右缘 › 表达可点（同 iOS 设置 App 的账户卡） */}
        <button
          type="button"
          onClick={() => router.push("/settings/profile" as Route)}
          aria-label={t("nav.more.profileAria", { name: session.nickname })}
          className="glass-row mb-5 w-full gap-4 rounded-2xl bg-[var(--glass-fill)] px-4 py-3.5 ring-1 ring-inset ring-[var(--line)]"
        >
          <AvatarBadge
            nickname={session.nickname}
            avatarUrl={session.avatar_url}
            className="size-14 text-title-lg"
          />
          <span className="min-w-0 flex-1 text-left">
            <span className="block truncate text-title font-semibold tracking-[-0.01em] text-[var(--text)]">
              {session.nickname}
            </span>
            <span className="mt-0.5 block truncate text-ui text-[var(--text-muted)]">
              @{session.username} · {roleLabel(session, locale)}
            </span>
          </span>
          <ChevronRightIcon className="size-4 shrink-0 text-[var(--text-faint)]" />
        </button>

        <MoreGroup label={t("nav.more.quickAccess")}>
          {/* 待处理事项与应用更新：组件自轮询，无事时整行不渲染 */}
          <NoticeCenter collapsed={false} />
          <MoreRow Icon={GearIcon} label={t("auth.menu.settings")} onClick={() => router.push("/settings" as Route)} />
          <AppUpdateEntry collapsed={false} onOpen={() => router.push("/settings/app" as Route)} />
        </MoreGroup>

        {pluginItems.length > 0 && (
          <MoreGroup label={t("nav.cinema.pluginPages")}>
            {pluginItems.map((item) => (
              <MoreRow
                key={item.id}
                Icon={item.icon}
                label={item.label}
                onClick={() => router.push(item.href as Route)}
              />
            ))}
          </MoreGroup>
        )}

        <MoreGroup label={t("nav.more.account")}>
          <MoreRow Icon={UsersIcon} label={t("auth.menu.switchAccount")} onClick={() => setSwitcherOpen(true)} />
          <MoreRow Icon={LogoutIcon} label={t("auth.menu.signOut")} danger onClick={() => void handleLogout()} />
        </MoreGroup>
      </div>

      <AccountSwitcherDialog open={switcherOpen} onClose={() => setSwitcherOpen(false)} />
    </div>
  );
}

/** 分组卡片：小节标题 + 圆角卡片，行间细分隔线（iOS inset grouped 列表） */
function MoreGroup({ label, children }: { label: string; children: ReactNode }) {
  return (
    <nav aria-label={label} className="mt-5 first:mt-0">
      <p className="group-label px-4 pb-1.5">{label}</p>
      <div className="divide-y divide-[var(--line)] overflow-hidden rounded-2xl bg-[var(--glass-fill)] ring-1 ring-inset ring-[var(--line)] [&_.glass-row]:rounded-none">
        {children}
      </div>
    </nav>
  );
}

/** 列表行：glass-row 皮肤 + 右缘 chevron 表达「点进去」的可点性。 */
function MoreRow({
  Icon,
  label,
  onClick,
  danger = false,
}: {
  Icon?: React.ComponentType<React.SVGProps<SVGSVGElement>>;
  label: string;
  onClick: () => void;
  danger?: boolean;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={`glass-row w-full px-4 py-3 text-body font-medium ${
        danger ? "!text-[var(--danger)]" : "!text-[var(--text)]"
      }`}
    >
      {Icon && (
        <Icon
          className={`size-[22px] shrink-0 ${danger ? "" : "text-[var(--text-muted)]"}`}
        />
      )}
      <span className="min-w-0 flex-1 truncate text-left">{label}</span>
      <ChevronRightIcon className="size-4 shrink-0 text-[var(--text-faint)]" />
    </button>
  );
}
