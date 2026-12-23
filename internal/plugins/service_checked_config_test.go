package plugins

import (
	"context"
	"errors"
	"reflect"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	sdkmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

type fakeConfigurationChecksClient struct {
	lastReq *pluginv1.TestConfigurationRequest
	resp    *pluginv1.TestConfigurationResponse
}

func (f *fakeConfigurationChecksClient) TestConfiguration(_ context.Context, in *pluginv1.TestConfigurationRequest, _ ...grpc.CallOption) (*pluginv1.TestConfigurationResponse, error) {
	f.lastReq = in
	return f.resp, nil
}

// checkedConfig is an installed plugin whose "connection" entry is checked
// before it is saved, and sends its key to url.
func checkedConfig(t *testing.T, stored map[string]any, answer *pluginv1.TestConfigurationResponse, change ...func(*pluginv1.ConfigSchema)) (*Service, *fakeConfigurationChecksClient, *fakeServiceConfigStore) {
	t.Helper()
	metadata, err := structpb.NewStruct(map[string]any{sdkmanifest.ConfigurationCheckKey: true})
	if err != nil {
		t.Fatal(err)
	}
	manifest := connectionTestManifest(t, "silo.example", "1.0.0")
	manifest.Metadata = metadata
	schema := manifest.GlobalConfigSchema[0]
	schema.JsonSchema = `{"type":"object","properties":{"url":{"type":"string"},"api_key":{"type":"string","writeOnly":true},"folder":{"type":"string"}},"additionalProperties":false}`
	schema.CheckBeforeSave, schema.DestinationFields = true, []string{"url"}
	schema.AdminForm = &pluginv1.AdminFormDescriptor{Fields: []*pluginv1.AdminFormField{
		{Key: "url", Control: pluginv1.AdminFormControl_ADMIN_FORM_CONTROL_TEXT},
		{Key: "api_key", Control: pluginv1.AdminFormControl_ADMIN_FORM_CONTROL_PASSWORD, Secret: true},
		{Key: "folder", Control: pluginv1.AdminFormControl_ADMIN_FORM_CONTROL_SELECT, DynamicOptions: true},
	}}
	for _, apply := range change {
		apply(schema)
	}
	rpc := &fakeConfigurationChecksClient{resp: answer}
	service, store := connectionConfigService(t, manifest, stored)
	service.host = &fakeServiceHost{startResult: &fakePluginClient{manifest: manifest, configurationChecks: pluginhost.NewConfigurationChecksClient(rpc)}}
	return service, rpc, store
}

func checkedEntry(t *testing.T, rpc *fakeConfigurationChecksClient) map[string]any {
	t.Helper()
	if rpc.lastReq == nil || rpc.lastReq.GetEditedKey() != "connection" || len(rpc.lastReq.GetConfig()) != 1 {
		t.Fatalf("the plugin was asked %v", rpc.lastReq)
	}
	return rpc.lastReq.GetConfig()[0].GetValue().AsMap()
}

func TestSavedKeyStaysWithItsDestination(t *testing.T) {
	stored := map[string]any{"url": "http://one", "api_key": "saved", "folder": "/a"}
	for name, tc := range map[string]struct {
		submitted, want map[string]any
	}{
		"another setting":              {map[string]any{"url": "http://one", "api_key": "", "folder": "/b"}, map[string]any{"url": "http://one", "api_key": "saved", "folder": "/b"}},
		"another address":              {map[string]any{"url": "http://two", "api_key": "", "folder": "/a"}, map[string]any{"url": "http://two", "folder": "/a"}},
		"another address, key omitted": {map[string]any{"url": "http://two"}, map[string]any{"url": "http://two", "folder": "/a"}},
		"another address and key":      {map[string]any{"url": "http://two", "api_key": "new", "folder": "/a"}, map[string]any{"url": "http://two", "api_key": "new", "folder": "/a"}},
	} {
		t.Run(name, func(t *testing.T) {
			service, rpc, _ := checkedConfig(t, stored, &pluginv1.TestConfigurationResponse{Ok: true})
			if _, err := service.TestGlobalConfigWithClears(t.Context(), 7, "connection", tc.submitted, nil); err != nil {
				t.Fatal(err)
			}
			if got := checkedEntry(t, rpc); !reflect.DeepEqual(got, tc.want) || rpc.lastReq.GetBeforeSave() {
				t.Errorf("tested %v (before save %v), want %v", got, rpc.lastReq.GetBeforeSave(), tc.want)
			}
			service, rpc, store := checkedConfig(t, stored, &pluginv1.TestConfigurationResponse{Ok: true})
			if err := service.SetGlobalConfigWithClears(t.Context(), 7, "connection", tc.submitted, nil); err != nil {
				t.Fatal(err)
			}
			if got := checkedEntry(t, rpc); !reflect.DeepEqual(got, tc.want) || !rpc.lastReq.GetBeforeSave() {
				t.Errorf("checked %v (before save %v), want %v", got, rpc.lastReq.GetBeforeSave(), tc.want)
			}
			if len(store.puts) != 1 || !reflect.DeepEqual(store.puts[0].value, tc.want) {
				t.Errorf("stored %v, want %v", store.puts, tc.want)
			}
		})
	}
}

func TestRefusedConfigIsNotSaved(t *testing.T) {
	service, _, store := checkedConfig(t, nil, &pluginv1.TestConfigurationResponse{
		Message:     "Check the marked settings.",
		FieldErrors: map[string]string{"folder": "Choose a folder.", "elsewhere": "not a field"},
		OptionsByField: map[string]*pluginv1.ConfigOptionList{
			"folder": {Options: []*pluginv1.ConfigOption{{Value: "/a", Label: "A"}}}, "url": {}, "elsewhere": {},
		},
	})
	submitted := map[string]any{"url": "http://one", "api_key": "k"}
	err := service.SetGlobalConfigWithClears(t.Context(), 7, "connection", submitted, nil)
	refused, ok := errors.AsType[*ConnectionTestError](err)
	if !ok || refused.Message != "Check the marked settings." || !reflect.DeepEqual(refused.Fields, map[string]string{"folder": "Choose a folder."}) {
		t.Fatalf("err = %#v", err)
	}
	if len(store.puts) != 0 {
		t.Errorf("stored %v", store.puts)
	}
	// The choices come with a failed check too, for the fields that take them.
	_, err = service.TestGlobalConfigWithClears(t.Context(), 7, "connection", submitted, nil)
	if refused, ok = errors.AsType[*ConnectionTestError](err); !ok || !reflect.DeepEqual(refused.Options, map[string][]ConfigOption{"folder": {{Value: "/a", Label: "A"}}}) {
		t.Errorf("err = %#v", err)
	}
}
