package portal

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

func TestImportBindsCredentialsAndKeepsRuleOrder(t *testing.T) {
	source := mediarequests.RouterSettings{
		Advanced:    true,
		Connections: []mediarequests.Integration{{ID: "a", BaseURL: "https://original.example", APIKeyRef: "first-key"}, {ID: "b", APIKeyRef: "other-key"}},
		Routes: []mediarequests.Route{
			{ID: "one", MediaType: "movie", Name: "First", Enabled: false, HD: mediarequests.RouteDestination{IntegrationID: "a"}},
			{ID: "two", MediaType: "movie", Name: "Second", Enabled: true, HD: mediarequests.RouteDestination{IntegrationID: "b"}},
			{ID: "main", MediaType: "movie", IsFallback: true, HD: mediarequests.RouteDestination{IntegrationID: "a"}},
		},
	}
	req, err := importRequest(source)
	if err != nil || len(req.GetRoutes()) != 3 || strings.Contains(req.String(), "-key") || strings.Contains(req.String(), "original.example") {
		t.Fatal("planner received credentials or lost a route")
	}
	val, _ := structpb.NewStruct(map[string]any{"url": "https://changed.example", "api_key": "changed"})
	first, _ := structpb.NewStruct(map[string]any{"version": "first"})
	second, _ := structpb.NewStruct(map[string]any{"version": "second"})
	response := &pluginv1.PlanRequestImportResponse{
		Connections: []*pluginv1.ImportedConnection{{ConnectionId: "b", Key: "other"}, {ConnectionId: "a", Key: "main", Values: val}},
		Rules:       []*pluginv1.ImportedRule{{RouteId: "two", Values: second}, {RouteId: "one", Values: first}},
	}
	entries, rules, err := importPlan(source, response)
	if err != nil || entries["main"]["url"] != source.Connections[0].BaseURL || entries["main"]["api_key"] != "first-key" || entries["other"]["api_key"] != "other-key" {
		t.Fatal("original server and credential did not travel together")
	}
	if len(rules) != 2 || rules[0].Name != "First" || rules[0].Enabled || rules[0].Values["version"] != "first" || !rules[1].Enabled {
		t.Fatalf("rules = %+v", rules)
	}
	response.Connections[0].ConnectionId = "a"
	if _, _, err := importPlan(source, response); err == nil {
		t.Fatal("accepted duplicate connection")
	}
	response.Connections[0].ConnectionId = "b"
	response.Rules = response.Rules[:1]
	if _, _, err := importPlan(source, response); err == nil {
		t.Fatal("accepted missing rule")
	}
	source.Routes[0].UHD.IntegrationID = "another-plugin"
	if _, err := importRequest(source); err == nil {
		t.Fatal("sent a foreign destination to the plugin")
	}
}
