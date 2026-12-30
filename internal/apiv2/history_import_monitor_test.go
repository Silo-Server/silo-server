package apiv2

import (
	"net/http"
)

func personalHistoryImportFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "personal_history_run_accepted", operationID: "createHistoryImportRun", scenario: "Durable personal acceptance identifies the account-owned monitor; submitting again is not automatically safe.", method: http.MethodPost, path: "/api/v2/history-imports/runs", body: `{"profile_id":"p-owner","source":"plex","plex_base_url":"https://plex.example.test","plex_token":"fixture-token"}`, headers: bearer(memberToken), status: http.StatusAccepted, assertHeaders: []string{"Content-Type", "Cache-Control", "Location", "Retry-After"}, schema: "#/components/schemas/HistoryImportRun"},
		{name: "personal_history_run_monitor", operationID: "getHistoryImportRun", scenario: "A running personal monitor supplies a strong validator, polling delay, and no personal cancellation command.", method: http.MethodGet, path: "/api/v2/history-imports/runs/run-3", headers: bearer(memberToken), status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control", "ETag", "Location", "Retry-After"}, schema: "#/components/schemas/HistoryImportRun"},
		{name: "personal_history_run_not_modified", operationID: "getHistoryImportRun", scenario: "An account-owned conditional monitor can return no body while retaining its polling delay and validator.", method: http.MethodGet, path: "/api/v2/history-imports/runs/run-3", headers: with(bearer(memberToken), "If-None-Match", "*"), status: http.StatusNotModified, assertHeaders: []string{"Cache-Control", "ETag", "Location", "Retry-After"}},
		{name: "personal_history_run_terminal", operationID: "getHistoryImportRun", scenario: "Terminal personal imports stop polling and expose safe diagnostic summaries.", method: http.MethodGet, path: "/api/v2/history-imports/runs/run-1", headers: bearer(memberToken), status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control", "ETag", "Location"}, schema: "#/components/schemas/HistoryImportRun"},
	}
}
