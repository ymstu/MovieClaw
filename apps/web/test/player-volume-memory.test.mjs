import assert from "node:assert/strict";
import test from "node:test";

import {
  DEFAULT_VOLUME,
  VOLUME_STORAGE_KEY,
  loadRememberedVolume,
  rememberVolume,
} from "../lib/player/volume-memory.ts";

/** node 环境没有 window：模拟一个内存 localStorage。 */
function withStorage(store) {
  globalThis.window = {
    localStorage: {
      getItem: (k) => (k in store ? store[k] : null),
      setItem: (k, v) => {
        store[k] = String(v);
      },
      removeItem: (k) => {
        delete store[k];
      },
    },
  };
  return () => {
    delete globalThis.window;
  };
}

test("没记过时回默认：满音量、不静音", () => {
  const restore = withStorage({});
  assert.deepEqual(loadRememberedVolume(), DEFAULT_VOLUME);
  restore();
});

test("记住音量与静音状态", () => {
  const store = {};
  const restore = withStorage(store);
  rememberVolume(0.35, true);
  assert.deepEqual(loadRememberedVolume(), { volume: 0.35, muted: true });
  rememberVolume(0.8, false);
  assert.deepEqual(loadRememberedVolume(), { volume: 0.8, muted: false });
  restore();
});

test("越界音量夹回 0~1", () => {
  const restore = withStorage({});
  rememberVolume(1.7, false);
  assert.equal(loadRememberedVolume().volume, 1);
  rememberVolume(-0.5, false);
  assert.equal(loadRememberedVolume().volume, 0);
  restore();
});

test("脏值、损坏的 JSON 都回默认", () => {
  let restore = withStorage({ [VOLUME_STORAGE_KEY]: '{"volume":2,"muted":false}' });
  assert.deepEqual(loadRememberedVolume(), DEFAULT_VOLUME);
  restore();
  restore = withStorage({ [VOLUME_STORAGE_KEY]: '{"volume":"0.5"}' });
  assert.deepEqual(loadRememberedVolume(), DEFAULT_VOLUME);
  restore();
  restore = withStorage({ [VOLUME_STORAGE_KEY]: "{not json" });
  assert.deepEqual(loadRememberedVolume(), DEFAULT_VOLUME);
  restore();
});

test("没有 window（SSR）不抛错，读写都静默", () => {
  assert.deepEqual(loadRememberedVolume(), DEFAULT_VOLUME);
  assert.doesNotThrow(() => rememberVolume(0.5, false));
});
