package plugins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

// repeated is a schema an administrator can add several entries of.
func repeated(key, schema string) *pluginv1.ConfigSchema {
	return &pluginv1.ConfigSchema{Key: key, JsonSchema: schema, Repeatable: true, NameField: "token",
		AdminForm: &pluginv1.AdminFormDescriptor{Fields: []*pluginv1.AdminFormField{{Key: "token", Label: "Token", Control: pluginv1.AdminFormControl_ADMIN_FORM_CONTROL_TEXT, Required: true}}}}
}

// Retired capability metadata may be read to preserve credential protection
// on upgrade, but must not make the old package installable or runnable.
func TestRetiredRouterCredentialSchema(t *testing.T) {
	installed := &Installation{PluginID: "acme.requests", Version: "1.0.0"}
	old := packageErrorTestManifest(installed.PluginID, installed.Version)
	old.Capabilities = []*pluginv1.CapabilityDescriptor{{Type: "request_router.v1", Id: "legacy"}}
	old.GlobalConfigSchema = []*pluginv1.ConfigSchema{{Key: "app", JsonSchema: `{"type":"object","properties":{"token":{"type":"string","writeOnly":true}}}`}}
	data, err := protojson.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifestBytes(data); err == nil {
		t.Fatal("the retired router could still be installed")
	}
	previous, err := previousConfigManifest(data, installed)
	if err != nil {
		t.Fatal(err)
	}
	if removed := removedCredentialPaths(previous, "app", nil); len(removed) != 1 || removed[0][0] != "token" {
		t.Fatalf("lost credential protection on upgrade: %v", removed)
	}
}

func TestLegacyReplacementPreservesCredentialProtectionDB(t *testing.T) {
	pool := builtinGuardTestPool(t)
	ctx := t.Context()
	cipher := instanceStateTestCipher(t)
	store := NewInstallationStore(pool, cipher)
	configs := NewRuntimeConfigStore(pool, cipher)
	const credential = "synthetic-credential-value"
	const privateSchema = `{"type":"object","properties":{"token":{"type":"string","writeOnly":true}}}`
	const publicSchema = `{"type":"object","properties":{"token":{"type":"string"}}}`
	seedManifest := func(t *testing.T, installation *Installation, archived bool) {
		t.Helper()
		previous := packageErrorTestManifest(installation.PluginID, installation.Version)
		previous.HttpRoutes = []*pluginv1.HttpRouteDescriptor{{Path: "/admin/", Method: "GET", Access: "admin"}}
		previous.GlobalConfigSchema = []*pluginv1.ConfigSchema{{Key: "app", JsonSchema: privateSchema}, repeated("more", privateSchema)}
		data, err := protojson.Marshal(previous)
		if err != nil {
			t.Fatal(err)
		}
		if archived {
			_, err = pool.Exec(ctx, `INSERT INTO plugin_archives (plugin_installation_id, manifest_json, checksum, archive_bytes)
						VALUES ($1, $2, $3, 'fixture')`, installation.ID, data, previous.Checksum)
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		path := filepath.Join(t.TempDir(), "plugin")
		if err := os.WriteFile(InstalledManifestPath(path), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.Update(ctx, installation.ID, UpdateInstallationInput{InstallPath: &path}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, refusal string
		localManifest bool
		archived      bool
		repeated      bool
		saved         map[string]any
		nextSchema    string
	}{
		{name: "one of several entries loses protection", archived: true, repeated: true, saved: map[string]any{"token": credential}, nextSchema: publicSchema, refusal: `saved credential at "token"`},
		{name: "old credential loses protection", localManifest: true, saved: map[string]any{"token": credential}, nextSchema: publicSchema, refusal: `saved credential at "token"`},
		{name: "old credential keeps protection", localManifest: true, saved: map[string]any{"token": credential}, nextSchema: privateSchema},
		{name: "archived trailing slash keeps protection", archived: true, saved: map[string]any{"token": credential}, nextSchema: privateSchema},
		{name: "archived trailing slash loses protection", archived: true, saved: map[string]any{"token": credential}, nextSchema: publicSchema, refusal: `saved credential at "token"`},
		{name: "old manifest missing", saved: map[string]any{"token": credential}, nextSchema: publicSchema, refusal: "could not verify how the saved settings"},
		{name: "old manifest missing after settings cleared", saved: map[string]any{}, nextSchema: publicSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := seedResidentQueryInstallation(t, pool, true)
			installation, err := store.GetByID(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.localManifest || tc.archived {
				seedManifest(t, installation, tc.archived)
			}
			entry, next := "app", &pluginv1.ConfigSchema{Key: "app", JsonSchema: tc.nextSchema}
			if tc.repeated {
				entry, next = "more/a1", repeated("more", tc.nextSchema)
			}
			if err := configs.PutGlobalConfig(ctx, id, entry, tc.saved); err != nil {
				t.Fatal(err)
			}
			candidate := packageErrorTestManifest(installation.PluginID, "1.0.0")
			candidate.GlobalConfigSchema = []*pluginv1.ConfigSchema{next}
			binary := []byte("replacement fixture")
			candidate.Checksum = sha256Hex(binary)
			data, err := protojson.Marshal(candidate)
			if err != nil {
				t.Fatal(err)
			}
			archive, err := buildBinaryPluginArchive(data, binaryOf(binary))
			if err != nil {
				t.Fatal(err)
			}
			err = store.Update(ctx, id, UpdateInstallationInput{
				Version: &candidate.Version,
				Archive: &ArchiveInput{ManifestJSON: data, Checksum: candidate.Checksum, Bytes: archive},
			})
			wantVersion := candidate.Version
			if tc.refusal != "" {
				requirePackageError(t, err, tc.refusal)
				if strings.Contains(err.Error(), credential) {
					t.Fatal("refusal includes the saved credential")
				}
				wantVersion = installation.Version
			} else if err != nil {
				t.Fatal(err)
			}
			current, err := store.GetByID(ctx, id)
			if err != nil || current.Version != wantVersion {
				t.Fatalf("expected installation version %s, got %+v, %v", wantVersion, current, err)
			}
		})
	}
}
