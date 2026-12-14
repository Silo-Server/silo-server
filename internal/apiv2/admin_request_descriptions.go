package apiv2

import (
	"context"
	"strconv"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type adminRequestDescriber interface {
	DescribeIntegration(context.Context, mediarequests.Viewer, mediarequests.Integration) (*mediarequests.IntegrationDescription, error)
}

type AdminRequestDescriptionOutput struct {
	Body mediarequests.IntegrationDescription
}

func (reg *Registry) describeAdminRequestIntegration(ctx context.Context, in *AdminRequestOptionsInput) (*AdminRequestDescriptionOutput, error) {
	svc, ok := reg.deps.AdminRequests.(adminRequestDescriber)
	if !ok {
		return nil, unavailable("request integration descriptions")
	}
	draft, p := in.integrationDraft()
	if p != nil {
		return nil, p
	}
	description, err := svc.DescribeIntegration(ctx, adminRequestViewer(ctx), draft)
	if err != nil {
		return nil, requestProblem(err)
	}
	return &AdminRequestDescriptionOutput{Body: *description}, nil
}

// A draft uses "new" for a fresh connection, or the integration ID when
// probing edits. Omitting credentials keeps them bound to the saved endpoint.
func (in *AdminRequestOptionsInput) integrationDraft() (mediarequests.Integration, *Problem) {
	b := in.Body
	var install *int
	if b.InstallationID != nil {
		id, e := strconv.Atoi(string(*b.InstallationID))
		if e != nil || id <= 0 {
			return mediarequests.Integration{}, NewProblem(TypeValidationFailed, "Invalid installation ID.")
		}
		install = &id
	}
	// An omitted base_url tests the saved address; a blank one tests none,
	// for a router that needs none.
	var baseURL string
	var p *Problem
	if b.BaseURL != nil {
		if baseURL, p = adminRequestBaseURL(*b.BaseURL); p != nil {
			return mediarequests.Integration{}, p
		}
	}
	cleared := b.BaseURL != nil && baseURL == ""
	return mediarequests.Integration{ID: string(in.ID), Name: b.Name, CapabilityID: b.CapabilityID, InstallationID: install, BaseURL: baseURL, BaseURLCleared: cleared, TestConnection: true, APIKeyRef: b.APIKey, PluginConfig: b.PluginConfig}, nil
}
