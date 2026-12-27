import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  LIBRARY_CARD_IMAGE_STORAGE_KEY,
  libraryCardImageKey,
  readLibraryCardImage,
  resolveLibraryCardImage,
  writeLibraryCardImage,
} from "../lib/library-card-image.ts";

function memoryStorage(initial = {}) {
  const data = new Map(Object.entries(initial));
  return {
    getItem: (key) => (data.has(key) ? data.get(key) : null),
    setItem: (key, value) => data.set(key, String(value)),
    data,
  };
}

test("library card image preference defaults to poster and remembers thumb per library", () => {
  const storage = memoryStorage();
  assert.equal(readLibraryCardImage(storage, 1), "poster");
  assert.equal(libraryCardImageKey(1), `${LIBRARY_CARD_IMAGE_STORAGE_KEY}:1`);

  writeLibraryCardImage(storage, 1, "thumb");
  assert.equal(readLibraryCardImage(storage, 1), "thumb");
  assert.equal(readLibraryCardImage(storage, 2), "poster");

  writeLibraryCardImage(storage, 1, "poster");
  assert.equal(readLibraryCardImage(storage, 1), "poster");
});

test("library card image preference tolerates missing or throwing storage", () => {
  assert.equal(readLibraryCardImage(null, 1), "poster");
  const broken = {
    getItem() {
      throw new Error("blocked");
    },
    setItem() {
      throw new Error("blocked");
    },
  };
  assert.equal(readLibraryCardImage(broken, 1), "poster");
  assert.doesNotThrow(() => writeLibraryCardImage(broken, 1, "thumb"));
});

test("thumbnail mode uses local thumb with 16:9 and falls back to poster when missing", () => {
  const item = {
    poster_url: "/images/assets/1/poster.jpg?v=1",
    thumb_url: "/images/assets/1/thumb.jpg?v=2",
    primary_aspect: 2 / 3,
  };
  assert.deepEqual(resolveLibraryCardImage(item, "poster"), {
    url: item.poster_url,
    aspect: item.primary_aspect,
  });
  assert.deepEqual(resolveLibraryCardImage(item, "thumb"), {
    url: item.thumb_url,
    aspect: 16 / 9,
  });
  assert.deepEqual(resolveLibraryCardImage({ ...item, thumb_url: null }, "thumb"), {
    url: item.poster_url,
    aspect: item.primary_aspect,
  });
  assert.deepEqual(resolveLibraryCardImage({ ...item, thumb_url: undefined }, "thumb"), {
    url: item.poster_url,
    aspect: item.primary_aspect,
  });
});

test("library item detail mirrors the library card image mode", () => {
  const view = readFileSync(
    new URL("../components/library-item-detail-view.tsx", import.meta.url),
    "utf8",
  );
  assert.match(view, /useLibraryCardImageMode\(libraryId\)/);
  assert.match(view, /resolveLibraryCardImage\(detail, cardImageMode\)/);
  assert.match(view, /landscapeImage \? "aspect-video" : "aspect-\[2\/3\]"/);
});

test("library wall wires the poster/thumbnail menu toggle into the wide thumb wall", () => {
  const detail = readFileSync(new URL("../components/library-detail-view.tsx", import.meta.url), "utf8");
  assert.match(detail, /useLibraryCardImageMode\(libraryId\)/);
  assert.match(detail, /library\.detail\.cardImage/);
  assert.match(detail, /library\.detail\.posterMode/);
  assert.match(detail, /library\.detail\.thumbnailMode/);
  assert.match(detail, /cardImageToggleAvailable = !photoWall && !gallery && !showingCollections/);
  assert.match(detail, /cardImageMode === "thumb" \? \(/);
  assert.match(detail, /frameAspect=\{16 \/ 9\}[\s\S]*imageMode="thumb"/);
  assert.match(detail, /imageMode=\{cardImageMode\}/);

  // 合集视图不把内置「我的收藏」算进来
  assert.match(detail, /collections\.filter\(\(row\) => row\.kind !== "builtin"\)/);
  assert.match(detail, /<LibraryCollectionsView collections=\{viewCollections\} libraryId=\{libraryId\} \/>/);

  const wall = readFileSync(new URL("../components/poster-wall.tsx", import.meta.url), "utf8");
  assert.match(wall, /resolveLibraryCardImage\(item, imageMode\)/);
  assert.match(wall, /imageMode\?: LibraryCardImageMode/);
  assert.match(wall, /imageMode=\{imageMode\}/);
});
