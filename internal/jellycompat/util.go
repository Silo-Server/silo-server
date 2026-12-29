package jellycompat

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5/middleware"
)

const (
	// nativeAPIV2WrongEndpointProblemType identifies the Jellyfin compatibility
	// listener when a first-party Silo app sends a native /api/v2 request here
	// instead of the main Silo server address.
	nativeAPIV2WrongEndpointProblemType = "https://siloserver.org/docs/api/v2/problems/jellyfin_compat_endpoint"
)

type errorResponse struct {
	Error   string `json:"Error"`
	Message string `json:"Message"`
}

type apiV2ProblemResponse struct {
	Type     string `json:"type"`
	Title    string `json:"title"`
	Status   int    `json:"status"`
	Detail   string `json:"detail"`
	Instance string `json:"instance,omitempty"`
}

func handleCompatNotFound(w http.ResponseWriter, r *http.Request) {
	if !isNativeAPIV2Path(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	p := apiV2ProblemResponse{
		Type:   nativeAPIV2WrongEndpointProblemType,
		Title:  "Jellyfin compatibility address",
		Status: http.StatusNotFound,
		Detail: "This address is for Jellyfin-compatible apps. Use your main Silo server address instead.",
	}
	if reqID := middleware.GetReqID(r.Context()); reqID != "" {
		p.Instance = "urn:silo:request:" + reqID
		w.Header().Set("X-Request-ID", reqID)
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	if r.Method == http.MethodHead {
		return
	}
	data, _ := json.Marshal(p)
	_, _ = w.Write(append(data, '\n'))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeEmptyJSONArray answers a list route Silo has nothing to put in.
func writeEmptyJSONArray(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []struct{}{})
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorResponse{
		Error:   code,
		Message: message,
	})
}
