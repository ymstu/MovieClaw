package httpapi

import (
	"strings"
	"testing"
)

func TestBtFormatLabelsFromReleaseTitles(t *testing.T) {
	cases := []struct {
		title string
		want  string
	}{
		{
			title: "《流浪地球2》2023.2160p.WEB-DL.H.265.DV.HDR.HFR.DDP7.1.Atmos-PandaQT.torrent",
			want:  "4K|WEB-DL|H.265|DV|HDR|HFR|Atmos|DDP",
		},
		{
			title: "《流浪地球2》[HDR+杜比视界双版本][国英多音轨+简繁英双语特效字幕].2023.V2.BluRay.2160p.DTS-HDMA5.1.DoVi.HDR.x265.10bit-DreamHD 19.56GB",
			want:  "4K|Blu-ray|x265|DV|HDR|10bit|DTS-HD MA|特效字幕",
		},
		{
			title: "《流浪地球2》[4K蓝光原盘]The.Wandering.Earth.II.2023.2160p.GBR.UHD.Blu-ray.HEVC.DTS-HD.MA5.1[Dolby Vision][国语简繁字幕].torrent",
			want:  "4K|Blu-ray|HEVC|DV|DTS-HD MA|中字|国语",
		},
		{
			title: "The.Wandering.Earth.II.2023.2160p.WEB-DL.H265.DDP5.1.Atmos-DreamHD",
			want:  "4K|WEB-DL|H.265|Atmos|DDP",
		},
		{
			title: "The.Wandering.Earth.II.2023.2160p.UHD.BluRay.x265.10bit.DV.DTS-HD.MA.5.1-QuickIO",
			want:  "4K|Blu-ray|x265|DV|10bit|DTS-HD MA",
		},
		{
			title: "Movie.2020.1080p.HDR10+.REMUX.TrueHD7.1.Atmos-Group",
			want:  "1080p|HDR10+|REMUX|TrueHD|Atmos",
		},
		{
			title: "The Wandering Earth 2019 2160p",
			want:  "4K",
		},
		{
			title: "Movie 2024 720p WEBRip AAC",
			want:  "720p|WEBRip|AAC",
		},
	}
	for _, tc := range cases {
		if got := strings.Join(btFormatLabels(tc.title), "|"); got != tc.want {
			t.Errorf("title=%q\n got=%s\nwant=%s", tc.title, got, tc.want)
		}
	}
}
