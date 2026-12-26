import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";
import ts from "typescript";

const source = readFileSync(new URL("../components/immersive-hero.tsx", import.meta.url), "utf8");
const compiled = ts.transpileModule(source, {
  compilerOptions: {
    module: ts.ModuleKind.CommonJS,
    jsx: ts.JsxEmit.ReactJSX,
    target: ts.ScriptTarget.ES2020,
  },
}).outputText;

function fixture(scrollTop = 0, { scrollTimeline = false } = {}) {
  const props = new Map();
  const listeners = new Map();
  let cleanup;
  let rafCalls = 0;
  const scroller = {
    scrollTop,
    addEventListener: (event, handler) => listeners.set(event, handler),
    removeEventListener: (event) => listeners.delete(event),
  };
  const target = {
    style: {
      setProperty: (key, value) => props.set(key, value),
      removeProperty: (key) => props.delete(key),
    },
  };
  const exports = {};
  const context = vm.createContext({
    exports,
    ...(scrollTimeline
      ? { CSS: { supports: (name, value) => name === "animation-timeline" && value === "scroll()" } }
      : {}),
    window: {
      requestAnimationFrame: () => {
        rafCalls += 1;
        return rafCalls;
      },
      cancelAnimationFrame: () => {},
    },
    require: (name) => {
      if (name === "react") {
        return {
          useEffect: (effect) => {
            cleanup = effect();
          },
        };
      }
      if (name === "react/jsx-runtime") return { jsx: () => null, jsxs: () => null, Fragment: "fragment" };
      if (name === "@/lib/backdrop") return { useBackdrop: () => ({}) };
      if (name === "@/lib/image-proxy") {
        return { IMAGE_ASPECT: { backdrop: "backdrop" }, tmdbImageForWidth: () => undefined, withImageWidth: () => undefined };
      }
      if (name === "@/lib/image-resolution") {
        return { useElementCoverWidth: () => 0, useViewportCoverWidth: () => 0 };
      }
      if (name === "@/lib/use-tap-guard") return { useTapGuard: () => ({}) };
      return {};
    },
  });
  vm.runInContext(compiled, context);
  context.exports.useHeroScrollVar({ current: scroller }, { current: target }, true);
  return {
    props,
    listeners,
    rafCalls: () => rafCalls,
    scrollTo: (value) => {
      scroller.scrollTop = value;
      listeners.get("scroll")?.();
    },
    cleanup: () => cleanup?.(),
  };
}

test("useHeroScrollVar writes the initial scroll offset synchronously", () => {
  const f = fixture(120);
  assert.equal(f.props.get("--hero-scroll"), "120");
  assert.equal(f.rafCalls(), 0);
});

test("scroll events update --hero-scroll in the same frame without deferring to rAF", () => {
  const f = fixture(200);
  // 旧实现把写入排进 rAF，滚回顶部的那一帧视差图仍停在 200px 对应的位移，
  // 剧照层顶部会露出深色底闪一下；这里断言事件回调内立即写入。
  f.scrollTo(0);
  assert.equal(f.props.get("--hero-scroll"), "0");
  assert.equal(f.rafCalls(), 0);
  f.scrollTo(83.6);
  assert.equal(f.props.get("--hero-scroll"), "84");
});

test("browsers with scroll-driven animations skip writing the inherited variable", () => {
  const f = fixture(200, { scrollTimeline: true });
  assert.equal(f.props.get("--hero-scroll"), undefined);
  assert.equal(f.listeners.has("scroll"), false);
});

test("cleanup detaches the scroll listener", () => {
  const f = fixture(40);
  assert.ok(f.listeners.has("scroll"));
  f.cleanup();
  assert.equal(f.listeners.has("scroll"), false);
});
