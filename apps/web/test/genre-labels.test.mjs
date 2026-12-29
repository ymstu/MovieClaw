import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { GENRE_LABELS } from "../lib/genre-labels.ts";

const repo = new URL("../../../", import.meta.url);
test("类型墙名称保留后端电影与剧集的全部 27 个类型，Apple 与 Web 一致", () => {
  // 服务端的路由类型表是唯一事实源（Go m2_library_writes.go 的 movieGenreOrder / tvGenreOrder）
  const source = readFileSync(new URL("server/internal/httpapi/m2_library_writes.go", repo), "utf8");
  const expected = {};
  const genres = JSON.parse(readFileSync(new URL("apps/web/locales/zh-Hans/media.json", repo), "utf8")).genres;
  for (const table of ["movieGenreOrder", "tvGenreOrder"]) {
    const body = source.split(`var ${table} = []struct {`)[1].split("}\n")[0];
    for (const [, id, key] of body.matchAll(/\{(\d+), "([^"]+)"\}/g)) expected[id] = genres[key];
  }
  assert.equal(Object.keys(expected).length, 27);
  assert.deepEqual(GENRE_LABELS, expected);
  // Apple 卡面按编号取 String Catalog 的键（.mediaGenresAction ↔ media.genres.action），比对其中文
  const swift = readFileSync(new URL("apps/apple/Shared/DesignSystem/GenreCardFace.swift", repo), "utf8");
  const catalog = JSON.parse(readFileSync(new URL("apps/apple/Shared/Localizable.xcstrings", repo), "utf8")).strings;
  const apple = Object.fromEntries(
    [...swift.matchAll(/^\s*(\d+): String\(localized: \.media(Genres\w+)\),/gm)].map(([, id, symbol]) => {
      const key = `media.genres.${symbol[6].toLowerCase()}${symbol.slice(7)}`;
      return [id, catalog[key].localizations["zh-Hans"].stringUnit.value];
    }),
  );
  assert.deepEqual(apple, expected);
});
