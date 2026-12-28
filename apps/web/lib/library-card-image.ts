"use client";

import { useCallback, useEffect, useState } from "react";

import type { LibraryItem } from "@/lib/api/libraries";

export type LibraryCardImageMode = "poster" | "thumb";

export const LIBRARY_CARD_IMAGE_STORAGE_KEY = "movieclaw.library.card-image";

export function libraryCardImageKey(libraryId: number): string {
  return `${LIBRARY_CARD_IMAGE_STORAGE_KEY}:${libraryId}`;
}

export function readLibraryCardImage(
  storage: Pick<Storage, "getItem"> | null | undefined,
  libraryId: number,
): LibraryCardImageMode {
  try {
    return storage?.getItem(libraryCardImageKey(libraryId)) === "thumb" ? "thumb" : "poster";
  } catch {
    return "poster";
  }
}

export function writeLibraryCardImage(
  storage: Pick<Storage, "setItem"> | null | undefined,
  libraryId: number,
  mode: LibraryCardImageMode,
): void {
  try {
    storage?.setItem(libraryCardImageKey(libraryId), mode);
  } catch {
    /* 隐私模式等拿不到 storage：只在本次会话生效 */
  }
}

/** 缩略图模式优先本地 thumb；没有 thumb 时回落海报，由卡片按真实比例完整显示。 */
export function resolveLibraryCardImage(
  item: Pick<LibraryItem, "poster_url" | "thumb_url" | "primary_aspect">,
  mode: LibraryCardImageMode,
): { url: string | null; aspect: number } {
  if (mode === "thumb" && item.thumb_url) {
    return { url: item.thumb_url, aspect: 16 / 9 };
  }
  return { url: item.poster_url, aspect: item.primary_aspect };
}

function readStoredCardImage(libraryId: number): LibraryCardImageMode {
  if (typeof window === "undefined") return "poster";
  try {
    return readLibraryCardImage(window.localStorage, libraryId);
  } catch {
    return "poster";
  }
}

/** 按媒体库记住卡片图片偏好：默认海报，切到缩略图后刷新/换设备保留。 */
export function useLibraryCardImageMode(
  libraryId: number,
): [LibraryCardImageMode, (next: LibraryCardImageMode) => void] {
  // 客户端子树（AuthGate 之后）挂载时直接读 storage：首帧就是用户上次选的形态，
  // 从详情页返回时不会先按默认海报排一面墙、再切成缩略图（墙高变化会被滚动
  // 恢复追成一串可见的滚动）。服务端渲染没有 localStorage，回落到海报。
  const [stored, setStored] = useState<{ libraryId: number; mode: LibraryCardImageMode }>(() => ({
    libraryId,
    mode: readStoredCardImage(libraryId),
  }));
  useEffect(() => {
    const mode = readStoredCardImage(libraryId);
    setStored((current) =>
      current.libraryId === libraryId && current.mode === mode
        ? current
        : { libraryId, mode },
    );
  }, [libraryId]);
  const update = useCallback(
    (next: LibraryCardImageMode) => {
      const storage = typeof window === "undefined" ? null : window.localStorage;
      writeLibraryCardImage(storage, libraryId, next);
      setStored({ libraryId, mode: next });
    },
    [libraryId],
  );
  return [
    stored.libraryId === libraryId ? stored.mode : readStoredCardImage(libraryId),
    update,
  ];
}
