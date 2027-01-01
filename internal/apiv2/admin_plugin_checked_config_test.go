package apiv2

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Silo-Server/silo-server/internal/plugins"
)

// A plugin that refuses settings before they are saved says where to change them.
func TestRefusedPluginConfigNamesItsFields(t *testing.T) {
	refused := &plugins.ConnectionTestError{Message: "Check the marked settings.", Fields: map[string]string{"url": "This is Sonarr, not Radarr.", "folder": "Choose a folder."}}
	problem, ok := errors.AsType[*Problem](adminPluginMutationProblem(fmt.Errorf("save: %w", refused)))
	if !ok || problem.Status != 422 || problem.Detail != refused.Message || len(problem.Errors) != 2 {
		t.Fatalf("problem = %+v", problem)
	}
	if first, second := problem.Errors[0], problem.Errors[1]; first.Location != "body.value.folder" || first.Detail != "Choose a folder." || second.Location != "body.value.url" {
		t.Errorf("errors = %+v", problem.Errors)
	}
	// Without a field, as when 4K has to be removed first, the reason stands for the entry.
	problem, ok = errors.AsType[*Problem](adminPluginMutationProblem(&plugins.ConnectionTestError{Message: "Remove 4K Radarr first."}))
	if !ok || problem.Status != 422 || len(problem.Errors) != 1 || problem.Errors[0].Location != "body.value" || problem.Errors[0].Detail != "Remove 4K Radarr first." {
		t.Errorf("problem = %+v", problem)
	}
}
