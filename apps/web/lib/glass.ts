import type { CSSProperties } from "react";

import type { SidebarUiPrefs } from "@/lib/api/ui";

/**
 * 液态玻璃组件的共享入口。
 *
 * vendor/liquid-glass 是从 liquidglass-oss 项目按 MIT 许可内联进来的 WebGL 组件源码
 * （见 vendor/liquid-glass/LICENSE）。这里统一导出常量与类型，方便各处引用。
 *
 * BACKDROP：所有玻璃组件都要传入的背景图 URL。着色器会按元素在视口中的位置
 * 采样这张图做折射，因此它必须与 body 的固定背景是同一张、且同源（放在 public/ 下）。
 */
export const BACKDROP = "/backdrop-neutral.jpg";

function clamp(value: number, min: number, max: number): number {
  return Math.min(max, Math.max(min, value));
}

/**
 * 由用户偏好推导侧栏毛玻璃（components/sidebar.tsx / settings-view.tsx）的
 * CSS 变量。侧栏不再挂 WebGL 画布，而是直接用浏览器原生的 backdrop-filter
 * 对侧栏背后的画面做模糊提艳，背景大图、氛围页 Hero 与滚动内容都能透出来。
 *
 * 三根滑杆的映射：
 *   - transparency（透明度 0~1）→ 底色 alpha = 0.88 × (1 - transparency)：
 *     0 = 标准玻璃（较实），1 = 玻璃完全隐去、直接透出页面；
 *   - brightness（明暗 -1~1）→ 底色 RGB：负值向黑压暗、正值向白提亮，
 *     默认 -0.36（略压暗，保证亮背景上的白字可读）；
 *   - depth（厚度 10~90，px）→ backdrop blur 半径：10→14px，28→约 25px，
 *     90 封顶 40px；越大背景越朦胧、越像厚玻璃。
 *
 * --glass-fallback 同步写为 1 - transparency：毛玻璃的描边高光与投影都乘它，
 * 透明度拉满时这些装饰跟着淡出，不留下一圈面板形状的暗晕。
 * 工作台与设置页两处侧栏共用此推导，保证观感一致。
 */
export function sidebarGlass(prefs: SidebarUiPrefs): CSSProperties {
  const transparency = clamp(prefs.transparency, 0, 1);
  const brightness = clamp(prefs.brightness, -1, 1);
  const depth = clamp(prefs.depth, 10, 90);

  const alpha = 0.88 * (1 - transparency);
  const base = [28, 30, 36] as const;
  const rgb = base.map((channel) =>
    brightness < 0
      ? Math.round(channel * (1 + brightness * 0.7))
      : Math.round(channel + (255 - channel) * brightness * 0.22),
  );
  const blur = Math.min(40, 8 + depth * 0.6);

  return {
    "--sidebar-glass-bg": `rgba(${rgb[0]}, ${rgb[1]}, ${rgb[2]}, ${alpha.toFixed(3)})`,
    "--sidebar-glass-blur": `${blur.toFixed(1)}px`,
    "--glass-fallback": (1 - transparency).toFixed(3),
  } as CSSProperties;
}
