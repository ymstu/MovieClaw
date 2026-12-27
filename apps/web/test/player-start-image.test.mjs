import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const playbackApi = readFileSync(new URL("../lib/api/playback.ts", import.meta.url), "utf8");
const playerPage = readFileSync(
  new URL("../components/player/player-page.tsx", import.meta.url),
  "utf8",
);
const videoPlayer = readFileSync(
  new URL("../components/player/video-player.tsx", import.meta.url),
  "utf8",
);
const css = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");
const playbackGo = readFileSync(
  new URL("../../../server/internal/httpapi/m1_playback.go", import.meta.url),
  "utf8",
);
const sharePlaybackGo = readFileSync(
  new URL("../../../server/internal/httpapi/m4_share_playback.go", import.meta.url),
  "utf8",
);

test("播放器起播前显示缩略图，缺失时退回海报", () => {
  assert.match(playbackApi, /thumb_url\?: string \| null/);
  assert.match(playbackGo, /ThumbURL\s+\*string\s+`json:"thumb_url"`/);
  assert.match(playbackGo, /ThumbURL: li\.view\.ThumbURL/);
  assert.match(sharePlaybackGo, /shareRewriteURL\(li\.view\.ThumbURL/);
  assert.match(playerPage, /startImageUrl=\{/);
  assert.match(playerPage, /info\?\.thumb_url/);
  assert.match(videoPlayer, /poster=\{startImageUrl \?\? posterUrl \?\? undefined\}/);
});

test("播放器进度条去掉脚下的黑晕与暗投影", () => {
  assert.doesNotMatch(css, /\.player-scrub-shade::before/);
  assert.doesNotMatch(css, /\.player-scrub-track\s*\{[^}]*box-shadow/);
  assert.doesNotMatch(css, /rgb\(0 0 0 \/ 0\.5\) 38%/);
});
