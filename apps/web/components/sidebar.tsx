"use client";

import { useTranslations } from "next-intl";

import type { Route } from "next";
import localFont from "next/font/local";
import Image from "next/image";
import { usePathname, useRouter } from "next/navigation";
import { type ComponentType, type ReactNode, type SVGProps } from "react";

import {
  ActivityIcon,
  BookmarkFillIcon,
  LibraryPlayBoxIcon,
  PanelLeftIcon,
} from "@/components/icons";
import { AppUpdateEntry } from "@/components/app-update-entry";
import { NoticeCenter } from "@/components/notice-center";
import { JobCenter } from "@/components/job-center";
import { UserMenu } from "@/components/user-menu";
import { sidebarGlass } from "@/lib/glass";
import { pluginAppIconComponent } from "@/components/plugin-app-icon";
import { activeAppNavId, appNavItems, withoutHidden } from "@/lib/plugin-apps";
import { usePluginApps } from "@/lib/plugin-apps-context";
import { applyNavOrder } from "@/lib/sidebar-nav";
import { useUiPrefs } from "@/lib/ui-prefs";
import { useIsMobile } from "@/lib/use-media-query";
import { usePermissions } from "@/lib/permissions";
import { useSearchAccess } from "@/lib/search-access";
import { exploreItems } from "@/lib/mock-data";
import { SearchCommand, type SearchSubmitOptions } from "@/components/search-command";
import type { SearchScope } from "@/lib/categories";

const ambyLogo = localFont({
  src: "../app/fonts/AmByLogo.woff2",
  variable: "--font-amby-logo",
  weight: "700",
  display: "swap",
});

const AMBY_LOGO_FONT = "var(--font-amby-logo), var(--font-inter), sans-serif";

/**
 * 工作台侧边栏。结构（自上而下，极简版式）：
 *   品牌头部（右侧搜索图标，⌘K）→ 扁平主导航 → 左下角用户信息。
 * 面板本体是 CSS 毛玻璃（.panel--sidebar）：半透明底色 + backdrop-filter 模糊提艳，
 * 直接透出并虚化侧栏背后的背景大图与氛围页 Hero，是整屏的视觉主角。
 *
 * 折叠形态（collapsed）：只留图标的窄玻璃条——品牌徽标 / 开关 / 搜索竖排在头部，
 * 主导航仅显示居中图标（title 提示文案），左下角只留头像。
 * 宽度动画由外层 app-shell 的 aside 承担，本组件只负责两种版式的内容切换。
 */
export interface SidebarProps {
  activeNav: string;
  onSelect: (id: string) => void;
  onSearch: (keyword: string, scope: SearchScope, options?: SearchSubmitOptions) => void;
  onOpenSettings: (sectionId?: string) => void;
  /** 是否处于折叠（图标窄栏）形态 */
  collapsed: boolean;
  /** 点击头部开关按钮：在展开 / 折叠间切换 */
  onToggleCollapse: () => void;
}

/** 主导航：媒体库 / 订阅 / 探索项 / 活动，合并成一列扁平列表。
 *
 *  这个数组的次序就是**内置默认顺序**：用户在「设置 → 外观 → 导航顺序」里排过
 *  的项按个人顺序在前，没排过的（包括版本升级新增的入口）按这里的次序追加在后
 *  （合并规则见 lib/sidebar-nav.ts）。设置页复用同一份清单渲染排序列表，
 *  两边的图标与文案不会各写一份。 */
export interface SidebarNavItem {
  id: string;
  label: string;
  icon: ComponentType<SVGProps<SVGSVGElement>>;
  /** 插件网页的项（docs/design/plugin-web-pages.md）：点了直接跳这个地址；内置项为空 */
  href?: string;
}

export const SIDEBAR_NAV_ITEMS = [
  { id: "library", label: "nav.main.library", icon: LibraryPlayBoxIcon },
  { id: "subscriptions", label: "nav.tabs.subscriptions", icon: BookmarkFillIcon },
  ...exploreItems,
  // 「活动」（管理员专属）在这里占一位，只为**参与排序**：它带角标、落点还随
  // 角标变，因此渲染仍交给 JobCenter（见下方 navItems.map 的分支），这里登记的
  // label/icon 只给设置页的排序列表用。id 与 app-shell 的 navIdFromPath 对齐
  // （/activity → tasks），不另立一套 id。
  { id: "tasks", label: "nav.main.activity", icon: ActivityIcon },
] as const;

/**
 * 当前用户实际可见的主导航项（未排序）。侧栏与设置页的排序列表必须用同一套
 * 可见性判定，否则会出现"设置页能排、侧栏没有"这种对不上的项。
 *
 * 插件网页的项（同意加到侧边栏的）追加在内置项后面，与内置项一起参与排序；
 * 用户「移出侧边栏」的项仍在这里（设置页要能把它放回来），侧栏渲染时再滤掉。
 */
export function useVisibleNavItems(): SidebarNavItem[] {
  const t = useTranslations();
  const { isAdmin, canSubscribe } = usePermissions();
  const { apps } = usePluginApps();
  const builtin = SIDEBAR_NAV_ITEMS.filter((item) => {
    if (item.id === "subscriptions") return canSubscribe;
    // 活动页与任务数据都是管理员专属（JobCenter 自身也有这道判断，成员侧渲染为空），
    // 这里必须同样挡掉，否则设置页会列出一条侧栏根本没有的可排序项
    if (item.id === "tasks") return isAdmin;
    return true;
  });
  const fromApps = appNavItems(apps ?? []).map((item) => ({
    id: item.id,
    label: item.label,
    href: item.href,
    icon: pluginAppIconComponent(item.icon, item.monochrome),
  }));
  return [...builtin.map((item) => ({ ...item, label: t(item.label) })), ...fromApps];
}

/**
 * 插件网页的导航项，按个人排序、去掉移出的：给没有侧边栏的地方用（手机的「我的」页）。
 */
export function usePluginNavItems(): SidebarNavItem[] {
  const { prefs } = useUiPrefs();
  const items = useVisibleNavItems();
  return withoutHidden(applyNavOrder(items, prefs.nav.order), prefs.nav.hidden).filter(
    (item) => item.href,
  );
}

export function Sidebar({
  activeNav,
  onSelect,
  onSearch,
  onOpenSettings,
  collapsed,
  onToggleCollapse,
}: SidebarProps) {
  // 移动端的搜索入口在全局顶栏上（常驻可见），侧栏里这颗就是重复的。
  // 必须条件渲染而不是 CSS 隐藏：SearchCommand 自带全局 ⌘K 监听，
  // 挂两份会让一次快捷键把面板开了又关。
  const isMobile = useIsMobile();
  // 透明度/明暗/厚度来自「设置 → 外观」的用户偏好（ui.preferences.sidebar），
  // 映射为毛玻璃的底色/模糊 CSS 变量；设置页拖动滑杆时经预览草稿实时生效。
  const { prefs } = useUiPrefs();
  const glass = sidebarGlass(prefs.sidebar);
  // 搜索入口按「任一搜索分区可用」露出（影视 / 资源 / 媒体库），不只看资源搜索开关
  const { canOpenSearch } = useSearchAccess();
  // 个人排序：prefs 已含设置页的未保存草稿，因此在设置页拖动时这里即时跟随
  const visibleNavItems = useVisibleNavItems();
  const navItems = withoutHidden(applyNavOrder(visibleNavItems, prefs.nav.order), prefs.nav.hidden);
  // 插件网页的地址外壳不认识（navIdFromPath 只认内置路由），高亮在这里按最长前缀补上
  const router = useRouter();
  const pathname = usePathname();
  const { apps } = usePluginApps();
  const currentNav = activeAppNavId(pathname, apps ?? []) ?? activeNav;
  return (
    <div className="panel--sidebar h-full" style={glass}>
      <div className="flex h-full flex-col">
        {/* 品牌头部。展开：完整字标 + 开合/搜索图标横排；折叠：独立徽标、开合、搜索竖排居中。
            开合按钮与搜索共用同一套图标按钮样式（⌘K 在两种形态下均可唤起搜索）。
            两种形态的 logo 都是「回首页」入口，等同于点击导航里的「媒体库」。 */}
        {collapsed ? (
          <div className="flex flex-col items-center gap-2 px-3 pb-3 pt-5">
            <BrandHome onSelect={onSelect}>
              {/* 界面小尺寸用细笔画版标志（标准版的粗笔画在这里显得重一档） */}
              <Image
                src="/brand/amby-mark-ui.png"
                alt="AmBy"
                width={256}
                height={256}
                priority
                className="size-6 object-contain"
              />
            </BrandHome>
            <CollapseToggle collapsed onClick={onToggleCollapse} />
            {canOpenSearch && <SearchCommand onSearch={onSearch} />}
          </div>
        ) : (
          <div className="flex items-center justify-between px-4 pb-3 pt-4">
            {/* 标志 + 字标：字标用 Emby logo 的 Nexa Bold 字体，颜色只由标志承担，比烤进图片里的字更清晰。
                比例按品牌规范：字形高约 22px ≈ 字标大写高（17px × 0.716 ≈ 12.2px）的 1.8 倍。 */}
            <BrandHome onSelect={onSelect}>
              <span className="flex items-center gap-1.5">
                <Image
                  src="/brand/amby-mark-ui.png"
                  alt=""
                  width={256}
                  height={256}
                  priority
                  className="size-[22px] object-contain"
                />
                <span
                  className={`${ambyLogo.variable} text-[17px] font-bold tracking-[-0.022em] text-[var(--text)]`}
                  style={{ fontFamily: AMBY_LOGO_FONT }}
                >
                  AmBy
                </span>
              </span>
            </BrandHome>
            <div className="flex items-center gap-1">
              {!isMobile && canOpenSearch && <SearchCommand onSearch={onSearch} />}
              <CollapseToggle collapsed={false} onClick={onToggleCollapse} />
            </div>
          </div>
        )}

        {/* 导航区：主导航。无分组标题、无图标底片的扁平列表（对齐 Codex 侧栏）；
            折叠时只留居中图标，文案降级为 title 悬浮提示。
            自带 overflow 是矮窗口下的安全阀。 */}
        <nav className="flex min-h-0 flex-1 flex-col px-3 pb-2">
          <div className="scroll-thin space-y-0.5 overflow-y-auto">
            {navItems.map((item) => {
              // 「活动」自带角标与动态落点，交给 JobCenter 渲染；它同样参与个人排序，
              // 所以位置由这里的 map 决定，而不再被钉在主导航末尾
              if (item.id === "tasks") {
                return (
                  <JobCenter key={item.id} collapsed={collapsed} active={currentNav === "tasks"} />
                );
              }
              const Icon = item.icon;
              return (
                <button
                  key={item.id}
                  type="button"
                  data-active={currentNav === item.id}
                  onClick={() => (item.href ? router.push(item.href as Route) : onSelect(item.id))}
                  title={collapsed ? item.label : undefined}
                  className={`glass-row nav-item py-2 max-md:py-2.5 ${collapsed ? "justify-center px-0" : "px-3"}`}
                >
                  {/* 图标移动端提到 22px：与顶栏图标键同标准（iOS 列表行图标的惯用比例） */}
                  <Icon className="size-[18px] shrink-0 max-md:size-[22px]" />
                  {/* 字号写在 span 上而非 button 上：globals.css 的 `button { font: inherit }`
                      是无 @layer 的普通规则，会压过 Tailwind 的 @layer utilities——写在
                      button 上的 text-ui 不生效，会退回 body 的 14px。 */}
                  {!collapsed && (
                    <span className="flex-1 text-ui font-medium">{item.label}</span>
                  )}
                </button>
              );
            })}
            {/* 待处理事项：常态零渲染，有"需要用户行动"的运行时故障才亮起 */}
            <NoticeCenter collapsed={collapsed} />
            {/* 更新入口：同样常态零渲染。刻意与待处理事项分开——"有新版可用"
                不是故障，不该混进告警队列（理由见 app-update-entry 模块注释） */}
            <AppUpdateEntry collapsed={collapsed} onOpen={() => onOpenSettings("app")} />
          </div>
        </nav>

        {/* 左下角：用户信息（无分割线，靠间距区隔）；折叠时只留头像 */}
        <div className="p-2.5 pt-1.5">
          <UserMenu onOpenSettings={onOpenSettings} collapsed={collapsed} />
        </div>
      </div>
    </div>
  );
}

/** 头部的侧栏开合按钮：与搜索触发器同款的方形图标按钮 */
/**
 * 品牌 logo 的「回首页」外壳：点击等同于选中导航里的「媒体库」，
 * 展开态包字标、折叠态包徽标，两处共用同一交互与 hover 反馈。
 */
function BrandHome({
  onSelect,
  children,
}: {
  onSelect: (id: string) => void;
  children: ReactNode;
}) {
  const t = useTranslations();
  return (
    <button
      type="button"
      onClick={() => onSelect("library")}
      aria-label={t("nav.actions.home")}
      title={t("nav.actions.home")}
      className="shrink-0 cursor-pointer transition-opacity hover:opacity-75"
    >
      {children}
    </button>
  );
}

function CollapseToggle({ collapsed, onClick }: { collapsed: boolean; onClick: () => void }) {
  const t = useTranslations();
  const label = collapsed ? t("nav.actions.expandSidebar") : t("nav.actions.collapseSidebar");
  return (
    <button
      type="button"
      onClick={onClick}
      aria-label={label}
      title={label}
      // 移动端 44px：这颗键在抽屉里就是「收起抽屉」，iOS HIG 的最小可点目标；
      // 桌面保持 32px 紧凑图标键
      className="glass-row !size-8 shrink-0 justify-center !p-0 max-md:!size-11"
    >
      <PanelLeftIcon className="size-[18px] max-md:size-[22px]" />
    </button>
  );
}
