package library

import (
	"reflect"
	"testing"
)

func TestDetectCloudEpisodesParsesCommonMarkers(t *testing.T) {
	paths := []string{
		"Show/Season 1/Show.S01E02.1080p.mkv",
		"Show/Season 1/Show.S01E01.1080p.mkv",
		"Show/Season 1/Show.S01E01.sample.mkv",
		"Show/Season 1/Readme.txt",
		"Show/Season 1/Show.S01E03.720p.mkv",
	}
	season, episodes := DetectCloudEpisodes(paths, 1)
	if season != 1 || !reflect.DeepEqual(episodes, []int{1, 2, 3}) {
		t.Fatalf("season=%d episodes=%v", season, episodes)
	}

	season, episodes = DetectCloudEpisodes([]string{
		"[Group] Show - 01 [1080p].mkv",
		"[Group] Show - 02 [1080p].mkv",
	}, 1)
	if season != 1 || !reflect.DeepEqual(episodes, []int{1, 2}) {
		t.Fatalf("dash season=%d episodes=%v", season, episodes)
	}

	season, episodes = DetectCloudEpisodes([]string{
		"Show/Season 2/Show.EP01.mkv",
		"Show/Season 2/Show.EP02.mkv",
	}, 1)
	if season != 2 || !reflect.DeepEqual(episodes, []int{1, 2}) {
		t.Fatalf("season infer=%d episodes=%v", season, episodes)
	}

	season, episodes = DetectCloudEpisodes([]string{
		"Show/Season 1/第1集.mkv",
		"Show/Season 1/第2集.mkv",
	}, 1)
	if season != 1 || !reflect.DeepEqual(episodes, []int{1, 2}) {
		t.Fatalf("cn season=%d episodes=%v", season, episodes)
	}

	season, episodes = DetectCloudEpisodes([]string{"Show/01.mkv", "Show/02.mkv"}, 1)
	if season != 1 || !reflect.DeepEqual(episodes, []int{1, 2}) {
		t.Fatalf("numeric season=%d episodes=%v", season, episodes)
	}

	season, episodes = DetectCloudEpisodes([]string{"Show/S02E01.mkv", "Show/S02E02.mkv"}, 1)
	if season != 2 || !reflect.DeepEqual(episodes, []int{1, 2}) {
		t.Fatalf("single season override=%d episodes=%v", season, episodes)
	}

	if season, episodes = DetectCloudEpisodes([]string{"Show/S01E01.mkv", "Show/S02E01.mkv"}, 3); season != 0 || len(episodes) != 0 {
		t.Fatalf("ambiguous season=%d episodes=%v", season, episodes)
	}
}

func TestDetectCloudEpisodesLeadingNumberAndSeasonless(t *testing.T) {
	season, episodes := DetectCloudEpisodes([]string{
		"Share/219-4K.mkv",
		"Share/194 4k.mkv",
		"Share/191 4k改.mp4",
		"Share/2024 4k.mp4",
	}, 1)
	if season != 1 || !reflect.DeepEqual(episodes, []int{191, 194, 219}) {
		t.Fatalf("leading season=%d episodes=%v", season, episodes)
	}

	season, episodes = DetectCloudEpisodes([]string{
		"Share/001-100/S05E001.mp4",
		"Share/001-100/S05E002.mp4",
		"Share/194 4k.mp4",
		"Share/219-4K.mkv",
	}, 5)
	want := []int{1, 2, 194, 219}
	if season != 5 || !reflect.DeepEqual(episodes, want) {
		t.Fatalf("mixed season=%d episodes=%v", season, episodes)
	}
	season, episodes = DetectCloudEpisodes([]string{
		"Share/001-100/S05E001.mp4",
		"Share/194 4k.mp4",
	}, 1)
	if season != 5 || !reflect.DeepEqual(episodes, []int{1, 194}) {
		t.Fatalf("single season merge=%d episodes=%v", season, episodes)
	}
}

func TestCloudPathNumericEpisode(t *testing.T) {
	cases := []struct {
		path string
		want int
		ok   bool
	}{
		{"X 樰ф猂ㄉ行/01.mkv", 1, true},
		{"Share/194 4k.mp4", 194, true},
		{"Share/219-4K.mkv", 219, true},
		{"Share/Show.Ep01.mkv", 0, false},
		{"Share/2024 4k.mp4", 0, false},
	}
	for _, tc := range cases {
		got, ok := CloudPathNumericEpisode(tc.path)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("%q => (%d,%v) want (%d,%v)", tc.path, got, ok, tc.want, tc.ok)
		}
	}
}
