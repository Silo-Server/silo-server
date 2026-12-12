package main

import (
	"errors"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
)

func TestABSAdminErrorMarksIgnoredScanPaths(t *testing.T) {
	refusal := func(reason scantrigger.Reason) error {
		return (&handlers.APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: "refused"}).
			WithCause(&scantrigger.RequestError{Status: http.StatusBadRequest, Reason: reason})
	}
	var ae *abs.AdminError
	if !errors.As(absAdminError(refusal(scantrigger.ReasonPathIgnored)), &ae) || !ae.Ignored || ae.Status != http.StatusBadRequest {
		t.Fatalf("path_ignored: got %+v, want an ignored 400", ae)
	}
	if !errors.As(absAdminError(refusal(scantrigger.ReasonUnsupportedExtension)), &ae) || ae.Ignored {
		t.Fatalf("unsupported_extension: got %+v, want a refusal that is not ignored", ae)
	}
}
