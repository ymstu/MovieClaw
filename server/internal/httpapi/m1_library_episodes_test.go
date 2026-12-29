package httpapi

import (
	"net/http"
	"testing"
)

func TestM1LibraryEpisodesResumeEpisodeAnchor(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	const ts = "2026-01-01 00:00:00.000000"
	resumeOf := func() any {
		t.Helper()
		rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/2/items/2/episodes?season_number=1", "", nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("episodes status=%d body=%s", rec.Code, rec.Body.String())
		}
		return dataMap(t, rec)["resume_episode"]
	}

	if got := resumeOf(); got != nil {
		t.Fatalf("unwatched resume_episode=%#v, want nil", got)
	}

	if _, err := app.DB.SQL.Exec(`INSERT INTO media_episode (id, created_at, updated_at, media_item_id, season_number, episode_number, name, air_date, runtime_minutes)
VALUES (2, ?, ?, 2, 1, 2, 'E2', '2024-01-02', 45), (3, ?, ?, 2, 1, 3, 'E3', '2024-01-03', 45)`,
		ts, ts, ts, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO library_file (id, created_at, updated_at, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, container, resolution, video_codec, duration_seconds, source, state, audio_streams, subtitle_streams, external_subtitles, local_bytes)
VALUES
(3, ?, ?, 2, 2, 1, 2, '/media/acceptance/tv/Test.Show.S01E02.1080p.mkv', 1048576, 'mkv', '1080p', 'h264', 2700, 'scan', 'in_place', '[]', '[]', '[]', 1),
(4, ?, ?, 2, 2, 1, 3, '/media/acceptance/tv/Test.Show.S01E03.1080p.mkv', 1048576, 'mkv', '1080p', 'h264', 2700, 'scan', 'in_place', '[]', '[]', '[]', 1)`,
		ts, ts, ts, ts); err != nil {
		t.Fatal(err)
	}
	insertState := func(episode, position, played int, lastPlayed string) {
		t.Helper()
		if _, err := app.DB.SQL.Exec(`INSERT INTO playback_state
(created_at, updated_at, member_id, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at, favorited_at, continue_dismissed)
VALUES (?, ?, 0, 2, 1, ?, ?, ?, 1, 0, ?, NULL, 0)`, ts, ts, episode, position, played, lastPlayed); err != nil {
			t.Fatal(err)
		}
	}

	// 最近播放的第 1 集已看完 → 取往后第一个没看完且有片源的第 2 集。
	insertState(1, 0, 1, "2026-01-01 00:00:00.000000")
	if got := resumeOf(); got != float64(2) {
		t.Fatalf("after ep1 played resume_episode=%#v, want 2", got)
	}
	// 第 2 集最近播放且有续播点 → 锚点是第 2 集。
	insertState(2, 60000, 0, "2026-02-01 00:00:00.000000")
	if got := resumeOf(); got != float64(2) {
		t.Fatalf("after ep2 in progress resume_episode=%#v, want 2", got)
	}
	// 第 3 集最近播放且已看完、往后没有集 → 停在锚点本身，不回头找前面没看完的第 2 集。
	insertState(3, 0, 1, "2026-03-01 00:00:00.000000")
	if got := resumeOf(); got != float64(3) {
		t.Fatalf("after ep3 played resume_episode=%#v, want 3", got)
	}

	// 播放自己的剧集接口与库详情接口用同一份锚点规则。
	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/items/2/episodes?season_number=1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("playback episodes status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec)["resume_episode"]; got != float64(3) {
		t.Fatalf("playback resume_episode=%#v, want 3", got)
	}
}
