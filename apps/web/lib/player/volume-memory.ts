/**
 * 播放器音量记忆：全局一份（不分片），与字幕样式一样记在 localStorage。
 *
 * 音量与静音一起记：上次按了静音，下次打开新片也不该突然出声。没记过、
 * 存了脏值、或拿不到 localStorage（SSR / 隐私模式）都回默认：满音量、不静音。
 */
export interface RememberedVolume {
  /** 0~1 */
  volume: number;
  muted: boolean;
}

export const VOLUME_STORAGE_KEY = "movieclaw.player.volume";
export const DEFAULT_VOLUME: RememberedVolume = { volume: 1, muted: false };

/** 上次的音量与静音状态；任何异常都回默认值，绝不让播放器起不来。 */
export function loadRememberedVolume(): RememberedVolume {
  try {
    const raw = window.localStorage.getItem(VOLUME_STORAGE_KEY);
    if (!raw) return { ...DEFAULT_VOLUME };
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== "object") return { ...DEFAULT_VOLUME };
    const { volume, muted } = parsed as { volume?: unknown; muted?: unknown };
    if (typeof volume !== "number" || !Number.isFinite(volume) || volume < 0 || volume > 1) {
      return { ...DEFAULT_VOLUME };
    }
    return { volume, muted: muted === true };
  } catch {
    return { ...DEFAULT_VOLUME };
  }
}

/** 记下当前音量与静音状态；越界值夹回 0~1。 */
export function rememberVolume(volume: number, muted: boolean): void {
  const safe = Number.isFinite(volume) ? Math.min(1, Math.max(0, volume)) : 1;
  try {
    window.localStorage.setItem(
      VOLUME_STORAGE_KEY,
      JSON.stringify({ volume: safe, muted: Boolean(muted) }),
    );
  } catch {
    // 隐私模式下写不进：本次会话内仍生效，只是不记住
  }
}
