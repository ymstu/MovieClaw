package httpapi

import (
	"net/http"
	"strings"
	"testing"
)

type m2RouteAuthCase struct {
	method        string
	path          string
	template      string
	memberAllowed bool
	skipAdmin     bool
}

func TestM2RouteAuthMatrixAndSpecCoverage(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	cases := []m2RouteAuthCase{
		// Jobs.
		{"GET", "/api/v1/jobs", "/api/v1/jobs", false, false},
		{"POST", "/api/v1/jobs/dismiss-all", "/api/v1/jobs/dismiss-all", false, false},
		{"GET", "/api/v1/jobs/health", "/api/v1/jobs/health", false, false},
		{"GET", "/api/v1/jobs/stream", "/api/v1/jobs/stream", false, true},
		{"GET", "/api/v1/jobs/nope", "/api/v1/jobs/{job_id}", false, false},
		{"POST", "/api/v1/jobs/nope/cancel", "/api/v1/jobs/{job_id}/cancel", false, false},
		{"POST", "/api/v1/jobs/nope/retry", "/api/v1/jobs/{job_id}/retry", false, false},
		{"POST", "/api/v1/jobs/nope/dismiss", "/api/v1/jobs/{job_id}/dismiss", false, false},
		{"POST", "/api/v1/jobs/nope/undismiss", "/api/v1/jobs/{job_id}/undismiss", false, false},
		{"GET", "/api/v1/jobs/nope/events", "/api/v1/jobs/{job_id}/events", false, false},
		{"GET", "/api/v1/jobs/nope/wait?wait_seconds=0.1", "/api/v1/jobs/{job_id}/wait", false, false},
		// Scheduler.
		{"GET", "/api/v1/scheduled-tasks", "/api/v1/scheduled-tasks", false, false},
		{"PUT", "/api/v1/scheduled-tasks/nope", "/api/v1/scheduled-tasks/{task_key}", false, false},
		// Scrape configuration.
		{"GET", "/api/v1/scrape/config", "/api/v1/scrape/config", false, false},
		{"PUT", "/api/v1/scrape/config", "/api/v1/scrape/config", false, false},
		{"GET", "/api/v1/scrape/fanart", "/api/v1/scrape/fanart", false, false},
		{"PUT", "/api/v1/scrape/fanart", "/api/v1/scrape/fanart", false, false},
		{"GET", "/api/v1/scrape/language-options", "/api/v1/scrape/language-options", false, false},
		{"GET", "/api/v1/scrape/country-options", "/api/v1/scrape/country-options", false, false},
		{"GET", "/api/v1/scrape/storage-estimate", "/api/v1/scrape/storage-estimate", false, false},
		// Library writes, scan, organize.
		{"POST", "/api/v1/libraries", "/api/v1/libraries", false, false},
		{"PUT", "/api/v1/libraries/display-order", "/api/v1/libraries/display-order", false, false},
		{"GET", "/api/v1/libraries/routing-options", "/api/v1/libraries/routing-options", false, false},
		{"GET", "/api/v1/libraries/source-providers", "/api/v1/libraries/source-providers", false, false},
		{"PUT", "/api/v1/libraries/999999", "/api/v1/libraries/{library_id}", false, false},
		{"DELETE", "/api/v1/libraries/999999", "/api/v1/libraries/{library_id}", false, false},
		{"POST", "/api/v1/libraries/999999/default-selection", "/api/v1/libraries/{library_id}/default-selection", false, false},
		{"GET", "/api/v1/libraries/1/cover", "/api/v1/libraries/{library_id}/cover", true, false},
		{"GET", "/api/v1/libraries/showcase?ids=1", "/api/v1/libraries/showcase", true, false},
		{"POST", "/api/v1/libraries/999999/cover", "/api/v1/libraries/{library_id}/cover", false, false},
		{"DELETE", "/api/v1/libraries/999999/cover", "/api/v1/libraries/{library_id}/cover", false, false},
		{"POST", "/api/v1/libraries/999999/scan", "/api/v1/libraries/{library_id}/scan", false, false},
		{"POST", "/api/v1/libraries/999999/scan/stop", "/api/v1/libraries/{library_id}/scan/stop", false, false},
		{"POST", "/api/v1/libraries/999999/path-reconciliation-preview", "/api/v1/libraries/{library_id}/path-reconciliation-preview", false, false},
		{"POST", "/api/v1/libraries/999999/path-reconciliations", "/api/v1/libraries/{library_id}/path-reconciliations", false, false},
		{"POST", "/api/v1/libraries/999999/file-organization-preview", "/api/v1/libraries/{library_id}/file-organization-preview", false, false},
		{"POST", "/api/v1/libraries/999999/file-organizations", "/api/v1/libraries/{library_id}/file-organizations", false, false},
		// Recycle and delete.
		{"GET", "/api/v1/libraries/trashed-files", "/api/v1/libraries/trashed-files", false, false},
		{"POST", "/api/v1/libraries/trashed-files/purge", "/api/v1/libraries/trashed-files/purge", false, false},
		{"POST", "/api/v1/libraries/trashed-files/restore", "/api/v1/libraries/trashed-files/restore", false, false},
		{"GET", "/api/v1/libraries/999999/items/999999/delete-preview", "/api/v1/libraries/{library_id}/items/{media_item_id}/delete-preview", false, false},
		{"DELETE", "/api/v1/libraries/999999/items/999999", "/api/v1/libraries/{library_id}/items/{media_item_id}", false, false},
		{"DELETE", "/api/v1/libraries/999999/items/999999/files/999999", "/api/v1/libraries/{library_id}/items/{media_item_id}/files/{file_id}", false, false},
		{"POST", "/api/v1/libraries/999999/items/999999/files/999999/restore", "/api/v1/libraries/{library_id}/items/{media_item_id}/files/{file_id}/restore", false, false},
		{"POST", "/api/v1/libraries/999999/items/999999/files/999999/purge", "/api/v1/libraries/{library_id}/items/{media_item_id}/files/{file_id}/purge", false, false},
		// Identification queue (no NER).
		{"GET", "/api/v1/libraries/identification/review-cases?library_id=1", "/api/v1/libraries/identification/review-cases", false, false},
		{"GET", "/api/v1/libraries/identification/unidentified-files?library_id=1", "/api/v1/libraries/identification/unidentified-files", false, false},
		{"GET", "/api/v1/libraries/identification/ignored-files?library_id=1", "/api/v1/libraries/identification/ignored-files", false, false},
		{"POST", "/api/v1/libraries/identification/review-decisions", "/api/v1/libraries/identification/review-decisions", false, false},
		{"POST", "/api/v1/libraries/identification/unidentified-file-ignores", "/api/v1/libraries/identification/unidentified-file-ignores", false, false},
		{"POST", "/api/v1/libraries/identification/ignored-file-restorations", "/api/v1/libraries/identification/ignored-file-restorations", false, false},
		{"POST", "/api/v1/libraries/identification/file-title-assignments", "/api/v1/libraries/identification/file-title-assignments", false, false},
		{"POST", "/api/v1/libraries/identification/files/999999/title-assignment", "/api/v1/libraries/identification/files/{file_id}/title-assignment", false, false},
		{"POST", "/api/v1/libraries/identification/files/999999/ignore", "/api/v1/libraries/identification/files/{file_id}/ignore", false, false},
		{"POST", "/api/v1/libraries/identification/files/mark-as-extras", "/api/v1/libraries/identification/files/mark-as-extras", false, false},
		// Metadata refresh, re-identification and artwork.
		{"POST", "/api/v1/libraries/999999/metadata/refresh", "/api/v1/libraries/{library_id}/metadata/refresh", false, false},
		{"GET", "/api/v1/libraries/999999/metadata/refresh/progress", "/api/v1/libraries/{library_id}/metadata/refresh/progress", false, false},
		{"POST", "/api/v1/libraries/999999/metadata/refresh/stop", "/api/v1/libraries/{library_id}/metadata/refresh/stop", false, false},
		{"POST", "/api/v1/libraries/999999/items/999999/metadata/refresh", "/api/v1/libraries/{library_id}/items/{media_item_id}/metadata/refresh", false, false},
		{"POST", "/api/v1/libraries/999999/items/999999/reidentification-preview", "/api/v1/libraries/{library_id}/items/{media_item_id}/reidentification-preview", false, false},
		{"POST", "/api/v1/libraries/999999/items/999999/reidentifications", "/api/v1/libraries/{library_id}/items/{media_item_id}/reidentifications", false, false},
		{"GET", "/api/v1/libraries/999999/items/999999/artwork", "/api/v1/libraries/{library_id}/items/{media_item_id}/artwork", true, false},
		{"GET", "/api/v1/libraries/999999/items/999999/artwork/candidates", "/api/v1/libraries/{library_id}/items/{media_item_id}/artwork/candidates", false, false},
		{"POST", "/api/v1/libraries/999999/items/999999/artwork/select", "/api/v1/libraries/{library_id}/items/{media_item_id}/artwork/select", false, false},
		{"GET", "/api/v1/libraries/999999/items/999999/similar", "/api/v1/libraries/{library_id}/items/{media_item_id}/similar", true, false},
		// Item share admin.
		{"GET", "/api/v1/libraries/999999/items/999999/share", "/api/v1/libraries/{library_id}/items/{media_item_id}/share", false, false},
		{"POST", "/api/v1/libraries/999999/items/999999/share", "/api/v1/libraries/{library_id}/items/{media_item_id}/share", false, false},
		{"DELETE", "/api/v1/libraries/999999/items/999999/share", "/api/v1/libraries/{library_id}/items/{media_item_id}/share", false, false},
		// STRM pending/probe.
		{"GET", "/api/v1/library-strm/pending", "/api/v1/library-strm/pending", false, false},
		{"POST", "/api/v1/library-strm/files/999999/probe", "/api/v1/library-strm/files/{file_id}/probe", false, false},
		// Missing inventory.
		{"GET", "/api/v1/libraries/999999/missing", "/api/v1/libraries/{library_id}/missing", false, false},
		{"POST", "/api/v1/libraries/missing-record-clearances", "/api/v1/libraries/missing-record-clearances", false, false},
		// Duplicate files (list, scan, resolve, resolve-all).
		{"GET", "/api/v1/libraries/duplicate-files", "/api/v1/libraries/duplicate-files", false, false},
		{"POST", "/api/v1/libraries/duplicate-files/scan", "/api/v1/libraries/duplicate-files/scan", false, false},
		{"POST", "/api/v1/libraries/duplicate-files/resolve", "/api/v1/libraries/duplicate-files/resolve", false, false},
		{"POST", "/api/v1/libraries/duplicate-files/resolve-all", "/api/v1/libraries/duplicate-files/resolve-all", false, false},
		// Media source annotations.
		{"GET", "/api/v1/libraries/media-source-annotations/candidates?media_item_id=1&season_number=0", "/api/v1/libraries/media-source-annotations/candidates", false, false},
		{"POST", "/api/v1/libraries/media-source-annotations", "/api/v1/libraries/media-source-annotations", false, false},
		// Import watch rules and ledger.
		{"GET", "/api/v1/import-watch", "/api/v1/import-watch", false, false},
		{"POST", "/api/v1/import-watch", "/api/v1/import-watch", false, false},
		{"PUT", "/api/v1/import-watch/999999", "/api/v1/import-watch/{rule_id}", false, false},
		{"DELETE", "/api/v1/import-watch/999999", "/api/v1/import-watch/{rule_id}", false, false},
		{"GET", "/api/v1/import-watch/999999/entries", "/api/v1/import-watch/{rule_id}/entries", false, false},
		{"POST", "/api/v1/import-watch/entries/999999/claim", "/api/v1/import-watch/entries/{entry_id}/claim", false, false},
		{"POST", "/api/v1/import-watch/entries/999999/ignore", "/api/v1/import-watch/entries/{entry_id}/ignore", false, false},
		{"POST", "/api/v1/import-watch/entries/999999/restore", "/api/v1/import-watch/entries/{entry_id}/restore", false, false},
		// Member writes.
		{"POST", "/api/v1/members", "/api/v1/members", false, false},
		{"PUT", "/api/v1/members/999999", "/api/v1/members/{member_id}", false, false},
		{"DELETE", "/api/v1/members/999999", "/api/v1/members/{member_id}", false, false},
		{"PUT", "/api/v1/members/999999/status", "/api/v1/members/{member_id}/status", false, false},
		{"POST", "/api/v1/members/999999/reset-password", "/api/v1/members/{member_id}/reset-password", false, false},
		{"POST", "/api/v1/members/999999/sign-out", "/api/v1/members/{member_id}/sign-out", false, false},
		{"GET", "/api/v1/members/999999/avatar", "/api/v1/members/{member_id}/avatar", false, false},
		// Accounts and devices (member-capable routes).
		{"GET", "/api/v1/auth/accounts", "/api/v1/auth/accounts", true, false},
		{"POST", "/api/v1/auth/accounts/switch", "/api/v1/auth/accounts/switch", true, false},
		{"DELETE", "/api/v1/auth/accounts/nope", "/api/v1/auth/accounts/{username}", true, false},
		{"GET", "/api/v1/auth/devices", "/api/v1/auth/devices", true, false},
		{"POST", "/api/v1/auth/devices/cleanup", "/api/v1/auth/devices/cleanup", true, false},
		{"GET", "/api/v1/auth/devices/current", "/api/v1/auth/devices/current", true, false},
		{"DELETE", "/api/v1/auth/devices/current", "/api/v1/auth/devices/current", true, true},
		{"PATCH", "/api/v1/auth/devices/nope", "/api/v1/auth/devices/{device_id}", true, false},
		{"DELETE", "/api/v1/auth/devices/nope", "/api/v1/auth/devices/{device_id}", true, true},
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		key := tc.method + " " + tc.template
		if seen[key] {
			t.Fatalf("duplicate matrix case %s", key)
		}
		seen[key] = true
		pathOnly := strings.SplitN(tc.path, "?", 2)[0]
		got, ok := globalGuard.matchOp(tc.method, pathOnly)
		if !ok || got != tc.template {
			t.Fatalf("%s %s does not match spec template: got=%q ok=%v want=%q", tc.method, tc.path, got, ok, tc.template)
		}
		if rec := doRequest(t, app, tc.method, tc.path, "", nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("anon %s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		// Fresh member login per case avoids earlier session revocations affecting later cases.
		member := memberCookies(t, app)
		mrec := doRequest(t, app, tc.method, tc.path, "", nil, member...)
		if tc.memberAllowed {
			if mrec.Code == http.StatusUnauthorized || mrec.Code == http.StatusForbidden {
				t.Errorf("member allowed %s %s status=%d body=%s", tc.method, tc.path, mrec.Code, mrec.Body.String())
			}
		} else if mrec.Code != http.StatusForbidden {
			t.Errorf("member denied %s %s status=%d body=%s", tc.method, tc.path, mrec.Code, mrec.Body.String())
		}
		if tc.skipAdmin {
			continue
		}
		arec := doRequest(t, app, tc.method, tc.path, "", nil, admin...)
		if arec.Code == http.StatusUnauthorized || arec.Code == http.StatusForbidden {
			t.Errorf("admin %s %s status=%d body=%s", tc.method, tc.path, arec.Code, arec.Body.String())
		}
	}
}
