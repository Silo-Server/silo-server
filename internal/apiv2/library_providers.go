package apiv2

import (
	"strconv"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

func (body LibraryProvidersSet) inputs(location string) (map[string][]handlers.ProviderChainEntryInput, *Problem) {
	levels := make(map[string][]handlers.ProviderChainEntryInput, len(body.Levels))
	for i, level := range body.Levels {
		if _, dup := levels[level.ContentLevel]; dup {
			return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: location + "[" + strconv.Itoa(i) + "].content_level", Code: codeInvalid, Detail: "content level listed more than once"})
		}
		entries := make([]handlers.ProviderChainEntryInput, 0, len(level.Entries))
		for j, e := range level.Entries {
			installation, err := intOfID(e.PluginInstallationID)
			if err != nil || installation <= 0 {
				return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
					WithErrors(ProblemError{Location: location + "[" + strconv.Itoa(i) + "].entries[" + strconv.Itoa(j) + "].plugin_installation_id", Code: codeInvalid, Detail: "expected a plugin installation identifier"})
			}
			entries = append(entries, handlers.ProviderChainEntryInput{PluginInstallationID: installation, CapabilityID: e.CapabilityID, Priority: e.Priority, Enabled: e.Enabled})
		}
		levels[level.ContentLevel] = entries
	}
	return levels, nil
}
