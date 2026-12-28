package library

import "testing"

func TestParseCastTVUsesAggregateCredits(t *testing.T) {
	data := map[string]any{
		"credits": map[string]any{
			"cast": []any{
				map[string]any{"id": float64(1), "name": "Regular", "character": "Lead", "order": float64(0)},
			},
		},
		"aggregate_credits": map[string]any{
			"cast": []any{
				map[string]any{
					"id": float64(1), "name": "Regular", "order": float64(0),
					"roles": []any{map[string]any{"character": "Lead", "episode_count": float64(40)}},
				},
				map[string]any{
					"id": float64(2), "name": "Guest", "order": float64(500),
					"roles": []any{
						map[string]any{"character": "Guest A", "episode_count": float64(1)},
						map[string]any{"character": "Guest B", "episode_count": float64(1)},
					},
				},
			},
		},
	}
	got := parseCast("tv", data)
	if len(got) != 2 {
		t.Fatalf("cast len=%d want 2", len(got))
	}
	if got[0]["character"] != "Lead" || got[1]["character"] != "Guest A / Guest B" {
		t.Fatalf("characters=%v", got)
	}
	if got[1]["tmdb_person_id"] != int64(2) {
		t.Fatalf("person id=%v", got[1]["tmdb_person_id"])
	}
}

func TestParseCastMovieUsesCredits(t *testing.T) {
	data := map[string]any{
		"credits": map[string]any{
			"cast": []any{
				map[string]any{"id": float64(7), "name": "Actor", "character": "Hero", "order": float64(0)},
			},
		},
	}
	got := parseCast("movie", data)
	if len(got) != 1 || got[0]["character"] != "Hero" {
		t.Fatalf("cast=%v", got)
	}
}

func TestParseCastTVFallsBackToCredits(t *testing.T) {
	data := map[string]any{
		"credits": map[string]any{
			"cast": []any{
				map[string]any{"id": float64(1), "name": "Regular", "character": "Lead", "order": float64(0)},
			},
		},
	}
	got := parseCast("tv", data)
	if len(got) != 1 || got[0]["name"] != "Regular" {
		t.Fatalf("cast=%v", got)
	}
}
