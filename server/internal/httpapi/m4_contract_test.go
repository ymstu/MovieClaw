package httpapi

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/contracts"
)

// expectedUnmountedOperations freezes the M4 contract: every OpenAPI operation
// outside this allowlist must be mounted on the chi router. Entries are grouped
// by why they remain unregistered (M5 deferred LLM/Agent/MCP/channels, M6,
// deferred M2 patches, auth self-service and device pairing, or removed
// features kept in the frozen spec). The 59 deferred M5 entries are annotated
// 暂缓（LLM/Agent/MCP/通道） and stay frozen until the deferred line resumes.
var expectedUnmountedOperations = map[string]bool{
	"app.addresses.add":                          true, // POST /api/v1/server/addresses
	"app.addresses.list":                         true, // GET /api/v1/server/addresses
	"app.addresses.remove":                       true, // POST /api/v1/server/addresses/remove
	"app.clients.apk":                            true, // GET /api/v1/app/clients/{product}/apk
	"app.clients.latest":                         true, // GET /api/v1/app/clients/{product}/latest
	"app.features.set":                           true, // PUT /api/v1/app/features/{key}
	"app.plugins.bundled.restore":                true, // POST /api/v1/app/plugins/{entry_id}/bundled/restore
	"app.plugins.bundled.uninstall":              true, // DELETE /api/v1/app/plugins/{entry_id}/bundled
	"app.plugins.callbacks.list":                 true, // GET /api/v1/app/plugins/callbacks
	"app.plugins.callbacks.revoke":               true, // DELETE /api/v1/app/plugins/callbacks/{key_id}
	"app.plugins.callbacks.rotate":               true, // POST /api/v1/app/plugins/callbacks/{key_id}/rotate
	"app.plugins.dead-letters.dismiss":           true, // POST /api/v1/app/plugins/dead-letters/{letter_id}/dismiss
	"app.plugins.dead-letters.replay":            true, // POST /api/v1/app/plugins/dead-letters/{letter_id}/replay
	"app.plugins.list":                           true, // GET /api/v1/app/plugins
	"app.plugins.market.icon":                    true, // GET /api/v1/app/plugins/market/{plugin_id}/icon
	"app.plugins.market.install":                 true, // POST /api/v1/app/plugins/market/{plugin_id}/install
	"app.plugins.market.list":                    true, // GET /api/v1/app/plugins/market
	"app.plugins.market.refresh":                 true, // POST /api/v1/app/plugins/market/refresh
	"app.plugins.market.screenshot":              true, // GET /api/v1/app/plugins/market/{plugin_id}/screenshots/{index}
	"app.plugins.market.show":                    true, // GET /api/v1/app/plugins/market/{plugin_id}
	"app.plugins.packages.approve":               true, // POST /api/v1/app/plugins/packages/{entry_id}/approve
	"app.plugins.packages.discard":               true, // DELETE /api/v1/app/plugins/packages/{entry_id}/pending
	"app.plugins.packages.list":                  true, // GET /api/v1/app/plugins/packages
	"app.plugins.packages.retry-dependencies":    true, // POST /api/v1/app/plugins/packages/{entry_id}/dependencies/retry
	"app.plugins.packages.rollback":              true, // POST /api/v1/app/plugins/packages/{entry_id}/rollback
	"app.plugins.packages.uninstall":             true, // DELETE /api/v1/app/plugins/packages/{entry_id}
	"app.plugins.packages.upload":                true, // POST /api/v1/app/plugins/packages
	"app.plugins.pages.list":                     true, // GET /api/v1/app/plugins/pages
	"app.plugins.safe-mode.exit":                 true, // POST /api/v1/app/plugins/safe-mode/exit
	"app.plugins.settings.show":                  true, // GET /api/v1/app/plugins/{entry_id}/settings
	"app.plugins.settings.update":                true, // PUT /api/v1/app/plugins/{entry_id}/settings
	"app.plugins.show":                           true, // GET /api/v1/app/plugins/{entry_id}
	"app.plugins.switch":                         true, // PUT /api/v1/app/plugins/{entry_id}/enabled
	"app.plugins.web.revoke":                     true, // DELETE /api/v1/app/plugins/{entry_id}/web
	"app.plugins.web.update":                     true, // PUT /api/v1/app/plugins/{entry_id}/web
	"app.port.set":                               true, // PUT /api/v1/app/port
	"app.restart":                                true, // POST /api/v1/app/restart
	"app.set":                                    true, // PUT /api/v1/app/config
	"app.update.apply":                           true, // POST /api/v1/app/update/apply
	"app.update.check":                           true, // POST /api/v1/app/update/check
	"app.update.github-token-get":                true, // GET /api/v1/app/update/github-token
	"app.update.github-token-put":                true, // PUT /api/v1/app/update/github-token
	"app.update.last-exit-dismiss":               true, // POST /api/v1/app/update/last-exit/dismiss
	"app.update.model-apply":                     true, // POST /api/v1/app/update/model/apply
	"app.update.model-check":                     true, // POST /api/v1/app/update/model/check
	"app.update.pending":                         true, // GET /api/v1/app/update/pending
	"app.update.progress":                        true, // GET /api/v1/app/update/progress
	"app.update.retention":                       true, // PUT /api/v1/app/update/retention
	"app.update.rollback":                        true, // POST /api/v1/app/update/rollback
	"app.update.rollback-options":                true, // GET /api/v1/app/update/rollback/options
	"app.update.status":                          true, // GET /api/v1/app/update/status
	"appearance.active.set":                      true, // PUT /api/v1/appearance/active
	"appearance.backdrops.delete":                true, // DELETE /api/v1/appearance/backdrops/{backdrop_id}
	"appearance.backdrops.download":              true, // GET /api/v1/appearance/backdrops/{backdrop_id}
	"appearance.backdrops.upload":                true, // POST /api/v1/appearance/backdrops
	"appearance.show":                            true, // GET /api/v1/appearance
	"auth.avatar.download":                       true, // GET /api/v1/auth/avatar
	"auth.avatar.upload":                         true, // POST /api/v1/auth/avatar
	"auth.device.authorize":                      true, // POST /api/v1/auth/device/authorize
	"auth.device.login":                          true, // POST /api/v1/auth/device/login
	"auth.device.token":                          true, // POST /api/v1/auth/device/token
	"auth.devices.approve":                       true, // POST /api/v1/auth/devices/requests/{user_code}/approve
	"auth.devices.deny":                          true, // POST /api/v1/auth/devices/requests/{user_code}/deny
	"auth.devices.request":                       true, // GET /api/v1/auth/devices/requests/{user_code}
	"auth.password.update":                       true, // PUT /api/v1/auth/password
	"auth.profile.update":                        true, // PUT /api/v1/auth/profile
	"auth.tokens.create":                         true, // POST /api/v1/auth/tokens
	"channels.accounts.unbind":                   true, // DELETE /api/v1/channels/{channel_id}/accounts/{account_id}；暂缓（LLM/Agent/MCP/通道）
	"channels.bindings.input":                    true, // POST /api/v1/channels/bindings/{binding_id}/input；暂缓（LLM/Agent/MCP/通道）
	"channels.bindings.start":                    true, // POST /api/v1/channels/bindings；暂缓（LLM/Agent/MCP/通道）
	"channels.bindings.status":                   true, // GET /api/v1/channels/bindings/{binding_id}；暂缓（LLM/Agent/MCP/通道）
	"channels.im.accounts.list":                  true, // GET /api/v1/channels/im/{channel}/accounts；暂缓（LLM/Agent/MCP/通道）
	"channels.im.accounts.unbind":                true, // DELETE /api/v1/channels/im/{channel}/accounts/{account_id}；暂缓（LLM/Agent/MCP/通道）
	"channels.im.bindings.start":                 true, // POST /api/v1/channels/im/{channel}/bindings；暂缓（LLM/Agent/MCP/通道）
	"channels.im.bindings.status":                true, // GET /api/v1/channels/im/{channel}/bindings/{challenge_id}；暂缓（LLM/Agent/MCP/通道）
	"channels.im.feishu.bind":                    true, // POST /api/v1/channels/im/feishu/bindings；暂缓（LLM/Agent/MCP/通道）
	"channels.im.push.test":                      true, // POST /api/v1/channels/im/push-test；暂缓（LLM/Agent/MCP/通道）
	"channels.list":                              true, // GET /api/v1/channels；暂缓（LLM/Agent/MCP/通道）
	"channels.weixin.accounts.list":              true, // GET /api/v1/channels/weixin/accounts；暂缓（LLM/Agent/MCP/通道）
	"channels.weixin.accounts.unbind":            true, // DELETE /api/v1/channels/weixin/accounts/{account_id}；暂缓（LLM/Agent/MCP/通道）
	"channels.weixin.bindings.start":             true, // POST /api/v1/channels/weixin/bindings；暂缓（LLM/Agent/MCP/通道）
	"channels.weixin.bindings.status":            true, // GET /api/v1/channels/weixin/bindings/{challenge_id}；暂缓（LLM/Agent/MCP/通道）
	"channels.weixin.bindings.verify":            true, // POST /api/v1/channels/weixin/bindings/{challenge_id}/verify-code；暂缓（LLM/Agent/MCP/通道）
	"cloud.disconnect":                           true, // POST /api/v1/cloud/disconnect
	"cloud.notices.dismiss":                      true, // POST /api/v1/cloud/notices/{notice_id}/dismiss
	"cloud.pairing.cancel":                       true, // DELETE /api/v1/cloud/pairing
	"cloud.pairing.start":                        true, // POST /api/v1/cloud/pairing
	"cloud.renew":                                true, // POST /api/v1/cloud/renew
	"cloud.settings.set":                         true, // PUT /api/v1/cloud/settings
	"cloud.status":                               true, // GET /api/v1/cloud
	"discover.browse-collection":                 true, // GET /api/v1/discover/collections/{collection_ref}/titles
	"discover.filter-options":                    true, // GET /api/v1/discover/filters
	"discover.filter-titles":                     true, // GET /api/v1/discover/titles
	"discover.get-person-details":                true, // GET /api/v1/discover/people/{tmdb_person_id}
	"discover.get-title-details":                 true, // GET /api/v1/discover/titles/{title_ref}
	"discover.list-collections":                  true, // GET /api/v1/discover/collections
	"discover.region.set":                        true, // PUT /api/v1/discover/region
	"discover.region.show":                       true, // GET /api/v1/discover/region
	"fs.browse":                                  true, // GET /api/v1/fs/browse
	"images.proxy":                               true, // GET /api/v1/images/proxy
	"library.items.get-transfer-status":          true, // GET /api/v1/libraries/{library_id}/item-transfer-status
	"library.items.preview-transfer":             true, // GET /api/v1/libraries/{library_id}/items/{media_item_id}/transfer-preview
	"library.items.relax":                        true, // GET /api/v1/libraries/{library_id}/relax
	"library.items.transfer":                     true, // POST /api/v1/libraries/{library_id}/items/{media_item_id}/transfers
	"library.subtitles.generate":                 true, // POST /api/v1/libraries/files/{file_id}/subtitles/generations
	"library.subtitles.preview-generation":       true, // GET /api/v1/libraries/files/{file_id}/subtitles/generation-preview
	"llm.catalog.providers":                      true, // GET /api/v1/llm/catalog/providers；暂缓（LLM/Agent/MCP/通道）
	"llm.chatgpt.authorize":                      true, // POST /api/v1/llm/chatgpt/authorize；暂缓（LLM/Agent/MCP/通道）
	"llm.chatgpt.complete":                       true, // POST /api/v1/llm/chatgpt/complete；暂缓（LLM/Agent/MCP/通道）
	"llm.defaults.show":                          true, // GET /api/v1/llm/defaults；暂缓（LLM/Agent/MCP/通道）
	"llm.defaults.update":                        true, // PUT /api/v1/llm/defaults；暂缓（LLM/Agent/MCP/通道）
	"llm.models":                                 true, // GET /api/v1/llm/models；暂缓（LLM/Agent/MCP/通道）
	"llm.models.discover":                        true, // POST /api/v1/llm/models/discover；暂缓（LLM/Agent/MCP/通道）
	"llm.presets":                                true, // GET /api/v1/llm/presets；暂缓（LLM/Agent/MCP/通道）
	"llm.providers.create":                       true, // POST /api/v1/llm/providers；暂缓（LLM/Agent/MCP/通道）
	"llm.providers.delete":                       true, // DELETE /api/v1/llm/providers/{provider_id}；暂缓（LLM/Agent/MCP/通道）
	"llm.providers.list":                         true, // GET /api/v1/llm/providers；暂缓（LLM/Agent/MCP/通道）
	"llm.providers.models":                       true, // GET /api/v1/llm/providers/{provider_id}/models；暂缓（LLM/Agent/MCP/通道）
	"llm.providers.models.refresh":               true, // POST /api/v1/llm/providers/{provider_id}/models/refresh；暂缓（LLM/Agent/MCP/通道）
	"llm.providers.models.visibility":            true, // POST /api/v1/llm/providers/{provider_id}/models/visibility；暂缓（LLM/Agent/MCP/通道）
	"llm.providers.show":                         true, // GET /api/v1/llm/providers/{provider_id}；暂缓（LLM/Agent/MCP/通道）
	"llm.providers.update":                       true, // PUT /api/v1/llm/providers/{provider_id}；暂缓（LLM/Agent/MCP/通道）
	"llm.providers.verify":                       true, // POST /api/v1/llm/providers/{provider_id}/verify；暂缓（LLM/Agent/MCP/通道）
	"llm.web-search.clear":                       true, // DELETE /api/v1/llm/web-search；暂缓（LLM/Agent/MCP/通道）
	"llm.web-search.show":                        true, // GET /api/v1/llm/web-search；暂缓（LLM/Agent/MCP/通道）
	"llm.web-search.test":                        true, // POST /api/v1/llm/web-search/test；暂缓（LLM/Agent/MCP/通道）
	"llm.web-search.update":                      true, // PUT /api/v1/llm/web-search；暂缓（LLM/Agent/MCP/通道）
	"logs.days":                                  true, // GET /api/v1/system/logs
	"logs.read":                                  true, // GET /api/v1/system/logs/{day}
	"mcp.endpoints.check":                        true, // POST /api/v1/mcp/endpoints/{endpoint_id}/check；暂缓（LLM/Agent/MCP/通道）
	"mcp.endpoints.create":                       true, // POST /api/v1/mcp/endpoints；暂缓（LLM/Agent/MCP/通道）
	"mcp.endpoints.delete":                       true, // DELETE /api/v1/mcp/endpoints/{endpoint_id}；暂缓（LLM/Agent/MCP/通道）
	"mcp.endpoints.preview":                      true, // POST /api/v1/mcp/endpoints/preview；暂缓（LLM/Agent/MCP/通道）
	"mcp.endpoints.rotate-token":                 true, // POST /api/v1/mcp/endpoints/{endpoint_id}/token；暂缓（LLM/Agent/MCP/通道）
	"mcp.endpoints.update":                       true, // PUT /api/v1/mcp/endpoints/{endpoint_id}；暂缓（LLM/Agent/MCP/通道）
	"mcp.status":                                 true, // GET /api/v1/mcp/status；暂缓（LLM/Agent/MCP/通道）
	"mcp.toggle":                                 true, // PUT /api/v1/mcp/status；暂缓（LLM/Agent/MCP/通道）
	"net.set":                                    true, // PUT /api/v1/network/config
	"net.show":                                   true, // GET /api/v1/network/config
	"net.test":                                   true, // POST /api/v1/network/test
	"notices.dismiss":                            true, // POST /api/v1/system/notices/{notice_id}/dismiss
	"notices.list":                               true, // GET /api/v1/system/notices
	"offline.exports.content":                    true, // GET /api/v1/offline/exports/{export_id}/content
	"offline.exports.create":                     true, // POST /api/v1/offline/exports
	"offline.exports.get":                        true, // GET /api/v1/offline/exports/{export_id}
	"offline.exports.release":                    true, // DELETE /api/v1/offline/exports/{export_id}
	"offline.file.content":                       true, // GET /api/v1/offline/files/{file_id}/content
	"offline.manifest":                           true, // GET /api/v1/offline/manifest
	"offline.profiles":                           true, // POST /api/v1/offline/profiles
	"people.show":                                true, // GET /api/v1/people/{tmdb_person_id}
	"session.attachments.download":               true, // GET /api/v1/sessions/{session_id}/attachments/{attachment_id}；暂缓（LLM/Agent/MCP/通道）
	"session.attachments.upload":                 true, // POST /api/v1/sessions/attachments；暂缓（LLM/Agent/MCP/通道）
	"session.compact-context":                    true, // POST /api/v1/sessions/{session_id}/compact-context；暂缓（LLM/Agent/MCP/通道）
	"session.delete":                             true, // DELETE /api/v1/sessions/{session_id}；暂缓（LLM/Agent/MCP/通道）
	"session.follow":                             true, // GET /api/v1/sessions/{session_id}/events；暂缓（LLM/Agent/MCP/通道）
	"session.fork":                               true, // POST /api/v1/sessions/{session_id}/fork；暂缓（LLM/Agent/MCP/通道）
	"session.get-transcript":                     true, // GET /api/v1/sessions/{session_id}；暂缓（LLM/Agent/MCP/通道）
	"session.handoff.prompt":                     true, // POST /api/v1/agent-handoff；暂缓（LLM/Agent/MCP/通道）
	"session.list":                               true, // GET /api/v1/sessions；暂缓（LLM/Agent/MCP/通道）
	"session.rename":                             true, // PATCH /api/v1/sessions/{session_id}；暂缓（LLM/Agent/MCP/通道）
	"session.retry":                              true, // POST /api/v1/sessions/{session_id}/retry；暂缓（LLM/Agent/MCP/通道）
	"session.start":                              true, // POST /api/v1/sessions；暂缓（LLM/Agent/MCP/通道）
	"session.stop":                               true, // POST /api/v1/sessions/{session_id}/stop；暂缓（LLM/Agent/MCP/通道）
	"skills.list":                                true, // GET /api/v1/skills；暂缓（LLM/Agent/MCP/通道）
	"system.spec":                                true, // GET /api/v1/spec
	"tips.displays.record":                       true, // POST /api/v1/tips/{tip_id}/displays
	"tips.events.donate":                         true, // POST /api/v1/tips/events/{event_id}
	"tips.invalidate":                            true, // POST /api/v1/tips/{tip_id}/invalidate
	"tips.state.reset":                           true, // DELETE /api/v1/tips/state
	"tips.state.show":                            true, // GET /api/v1/tips/state
	"ui.apps.errors.report":                      true, // POST /api/v1/ui/apps/{entry_id}/errors
	"ui.apps.file":                               true, // GET /api/v1/plugins/{entry_id}/web/{path}
	"ui.apps.list":                               true, // GET /api/v1/ui/apps
	"ui.apps.root":                               true, // GET /api/v1/plugins/{entry_id}/web
	"ui.discovery.get":                           true, // GET /api/v1/ui/discovery/{media_type}
	"ui.library.gallery":                         true, // GET /api/v1/libraries/{library_id}/gallery
	"ui.prefs.show":                              true, // GET /api/v1/ui/preferences
	"ui.prefs.update":                            true, // PUT /api/v1/ui/preferences
	"ui.themes.file":                             true, // GET /api/v1/ui/themes/{theme_id}/{path}
	"ui.themes.list":                             true, // GET /api/v1/ui/themes
	"ui.themes.stylesheet":                       true, // GET /api/v1/ui/themes.css
	"workflow.library.consolidate-roots.preview": true, // POST /api/v1/libraries/{library_id}/root-consolidation-preview
	"workflow.library.consolidate-roots.start":   true, // POST /api/v1/libraries/{library_id}/root-consolidations
	"workflow.library.transfer-items.preview":    true, // POST /api/v1/libraries/{library_id}/item-transfer-preview
	"workflow.library.transfer-items.start":      true, // POST /api/v1/libraries/{library_id}/item-transfers
}

func contractSegmentMatches(routeSeg, specSeg string) bool {
	if routeSeg == "*" {
		return true
	}
	if strings.HasPrefix(routeSeg, "{") && strings.HasSuffix(routeSeg, "}") {
		return true
	}
	if strings.Contains(specSeg, "{") {
		return true
	}
	return routeSeg == specSeg
}

func contractRouteMatches(route, specPath string) bool {
	rs := strings.Split(route, "/")
	ss := strings.Split(specPath, "/")
	for i := 0; i < len(rs) || i < len(ss); i++ {
		if i >= len(rs) || i >= len(ss) {
			return false
		}
		if rs[i] == "*" {
			return true
		}
		if !contractSegmentMatches(rs[i], ss[i]) {
			return false
		}
	}
	return true
}

// TestM4FrozenContractRoutes ensures every M4 operation is mounted, the
// remaining unmounted set matches the frozen allowlist exactly, and no removed
// route has been registered again.
func TestM4FrozenContractRoutes(t *testing.T) {
	app := newAcceptanceTestApp(t)
	var mounted []string
	err := chi.Walk(app.Router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		mounted = append(mounted, method+" "+route)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, removed := range contracts.RemovedRoutes {
		for _, m := range mounted {
			parts := strings.SplitN(m, " ", 2)
			if len(parts) != 2 {
				continue
			}
			if parts[0] == removed.Method && contractRouteMatches(parts[1], removed.Path) {
				t.Errorf("removed route is mounted again: %s %s (matches %s %s)", removed.Method, removed.Path, parts[0], parts[1])
			}
		}
	}

	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(contracts.OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	mountedSet := make(map[string]bool, len(mounted))
	for _, m := range mounted {
		mountedSet[m] = true
	}
	var unmounted []string
	seen := map[string]bool{}
	for path, item := range spec.Paths {
		for method, raw := range item {
			upper := map[string]string{"get": "GET", "post": "POST", "put": "PUT", "patch": "PATCH", "delete": "DELETE"}[method]
			if upper == "" {
				continue
			}
			var op struct {
				OperationID string `json:"operationId"`
			}
			if err := json.Unmarshal(raw, &op); err != nil {
				t.Fatal(err)
			}
			if op.OperationID == "" {
				t.Fatalf("operation without operationId: %s %s", upper, path)
			}
			if seen[op.OperationID] {
				t.Fatalf("duplicate operationId in spec: %s", op.OperationID)
			}
			seen[op.OperationID] = true
			found := false
			for m := range mountedSet {
				parts := strings.SplitN(m, " ", 2)
				if len(parts) == 2 && parts[0] == upper && contractRouteMatches(parts[1], path) {
					found = true
					break
				}
			}
			if !found {
				unmounted = append(unmounted, op.OperationID)
			}
		}
	}
	sort.Strings(unmounted)

	actual := make(map[string]bool, len(unmounted))
	for _, op := range unmounted {
		actual[op] = true
		if !expectedUnmountedOperations[op] {
			t.Errorf("OpenAPI operation is not mounted and not in the frozen allowlist: %s", op)
		}
	}
	for op := range expectedUnmountedOperations {
		if !actual[op] {
			t.Errorf("operation is now mounted; remove it from expectedUnmountedOperations: %s", op)
		}
	}
}
