import assert from "node:assert/strict";
import test from "node:test";

import {
  COVER_RESOLUTIONS,
  COVER_STYLES,
  COVER_TONES,
  fitCoverLines,
  renderCover,
  wrapCoverText,
} from "../lib/cover-generator.ts";

function fakeContext() {
  const calls = { drawImage: 0, fillText: 0, fill: 0, stroke: 0 };
  const gradient = { addColorStop() {} };
  const ctx = {
    calls,
    font: "",
    fillStyle: "",
    strokeStyle: "",
    lineWidth: 1,
    textAlign: "left",
    textBaseline: "top",
    shadowColor: "transparent",
    shadowBlur: 0,
    shadowOffsetY: 0,
    filter: "none",
    save() {},
    restore() {},
    clearRect() {},
    fillRect() {},
    beginPath() {},
    closePath() {},
    moveTo() {},
    lineTo() {},
    arcTo() {},
    rect() {},
    clip() {},
    translate() {},
    rotate() {},
    scale() {},
    fill() {
      calls.fill += 1;
    },
    stroke() {
      calls.stroke += 1;
    },
    drawImage() {
      calls.drawImage += 1;
    },
    fillText() {
      calls.fillText += 1;
    },
    measureText(text) {
      return { width: String(text).length * 12 };
    },
    createLinearGradient() {
      return gradient;
    },
    createRadialGradient() {
      return gradient;
    },
  };
  return ctx;
}

const posters = [
  { width: 200, height: 300 },
  { width: 200, height: 300 },
  { width: 200, height: 300 },
];
const backdrops = [{ width: 1280, height: 720 }];

test("cover presets cover the expected styles, tones and 21:10 resolutions", () => {
  assert.equal(COVER_STYLES.length, 8);
  assert.equal(new Set(COVER_STYLES).size, COVER_STYLES.length);
  assert.equal(COVER_TONES.length, 7);
  assert.equal(new Set(COVER_TONES.map((tone) => tone.id)).size, COVER_TONES.length);
  assert.equal(COVER_RESOLUTIONS.length, 3);
  for (const resolution of COVER_RESOLUTIONS) {
    assert.ok(Math.abs(resolution.width / resolution.height - 2.1) < 0.01);
  }
});

test("wrapCoverText wraps Latin text on words and CJK text per character", () => {
  const measure = (text) => text.length * 10;
  const english = wrapCoverText("The Lord of the Rings Collection", 120, measure);
  assert.deepEqual(english, ["The Lord of", "the Rings", "Collection"]);

  const chinese = wrapCoverText("电影收藏馆", 30, measure);
  assert.deepEqual(chinese, ["电影收", "藏馆"]);

  assert.deepEqual(wrapCoverText("   ", 100, measure), []);
});

test("fitCoverLines shrinks the font to fit and ellipsizes overflow", () => {
  let currentSize = 20;
  const measure = (text) => text.length * currentSize * 0.6;
  const setFont = (size) => {
    currentSize = size;
  };

  const short = fitCoverLines("SHORT", 100, 1, 40, 10, setFont, measure);
  assert.equal(short.lines.length, 1);
  assert.equal(short.lines[0], "SHORT");
  assert.ok(short.size < 40);
  assert.ok(measure(short.lines[0]) <= 100);

  const long = fitCoverLines(
    "ABCDEFGHIJKLMNOPQRSTUVWXYZ",
    100,
    1,
    20,
    8,
    setFont,
    measure,
  );
  assert.equal(long.lines.length, 1);
  assert.ok(long.lines[0].endsWith("…"));
  assert.ok(measure(long.lines[0]) <= 100);
});

test("renderCover draws every style and tone without throwing", () => {
  for (const style of COVER_STYLES) {
    for (const tone of COVER_TONES) {
      const ctx = fakeContext();
      renderCover(ctx, {
        width: 1260,
        height: 600,
        style,
        tone: tone.id,
        title: "电影收藏",
        subtitle: "Movie Library",
        posters,
        backdrops,
      });
      assert.ok(ctx.calls.fillText > 0, `${style}/${tone.id} should draw text`);
      assert.ok(ctx.calls.drawImage > 0, `${style}/${tone.id} should draw images`);
    }
  }
});

test("renderCover still draws a readable cover without posters", () => {
  for (const style of COVER_STYLES) {
    const ctx = fakeContext();
    renderCover(ctx, {
      width: 630,
      height: 300,
      style,
      tone: "midnight",
      title: "空库封面",
      subtitle: "",
      posters: [],
    });
    assert.equal(ctx.calls.drawImage, 0);
    assert.ok(ctx.calls.fillText > 0, `${style} should draw title`);
  }

  const empty = fakeContext();
  renderCover(empty, {
    width: 630,
    height: 300,
    style: "shelf",
    tone: "auto",
    title: "",
    subtitle: "",
    posters: [],
  });
  assert.equal(empty.calls.fillText, 0);
});
