"use client";

import { useRouter } from "next/navigation";
import { useEffect } from "react";

/**
 * 路由 /：旧书签、历史链接与 PWA 冷启动（start_url = /）统一 replace 到媒体库。
 * 内容首页与媒体库合并成页（Netflix 的 Billboard 在 /library 页顶），银玻璃与
 * Netflix 两个主题都落同一个入口。
 */
export default function HomePage() {
  const router = useRouter();

  useEffect(() => {
    router.replace("/library");
  }, [router]);

  return null;
}
