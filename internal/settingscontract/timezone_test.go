package settingscontract

import (
	"archive/zip"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestTVTimezoneMustNameAZone pins what the tv.timezone setting stores: a
// Zone or Link name of the IANA time zone database, and nothing a client
// could not render instants in. The manifest's pattern only bounds the
// name's shape, so a well-shaped name of no zone has to be refused by the
// value check.
func TestTVTimezoneMustNameAZone(t *testing.T) {
	manifest, err := Load()
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	def, ok := manifest.Lookup("tv.timezone")
	if !ok {
		t.Fatal("the manifest has no tv.timezone")
	}
	for value, want := range map[string]bool{
		`"UTC"`:                            true,
		`"Europe/Berlin"`:                  true,
		`"America/Argentina/Buenos_Aires"`: true,
		`"Etc/GMT+5"`:                      true,
		// A Link: what Chrome reports as the device's zone in India.
		`"Asia/Calcutta"`:       true,
		`"Mars/Olympus_Mons"`:   false,
		`"Local"`:               false,
		`"Factory"`:             false,
		`"localtime"`:           false,
		`"posixrules"`:          false,
		`"right/Europe/Berlin"`: false,
		`"europe/berlin"`:       false,
		`""`:                    false,
		`"../etc/passwd"`:       false,
		`"Europe/Berlin "`:      false,
		`"+02:00"`:              false,
		`null`:                  false,
		`120`:                   false,
	} {
		err := def.ValueSchema.ValidateValue(json.RawMessage(value), ObjectSchemas())
		if (err == nil) != want {
			t.Errorf("tv.timezone = %s: err = %v, want accepted = %v", value, err, want)
		}
	}
}

// TestTVTimezoneRefusalSaysWhatToEnter pins the text of a refused tv.timezone
// value: it tells the reader to enter a zone name and gives one, whatever the
// value's shape, and never quotes the manifest's pattern or the value.
func TestTVTimezoneRefusalSaysWhatToEnter(t *testing.T) {
	manifest, err := Load()
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	def, ok := manifest.Lookup("tv.timezone")
	if !ok {
		t.Fatal("the manifest has no tv.timezone")
	}
	for _, value := range []string{`"Berlin time"`, `"Mars/Olympus_Mons"`, `"+02:00"`, `""`} {
		err := def.ValueSchema.ValidateValue(json.RawMessage(value), ObjectSchemas())
		if err == nil {
			t.Fatalf("tv.timezone = %s was accepted", value)
		}
		text := err.Error()
		if !strings.Contains(text, "enter a name such as Europe/Berlin") {
			t.Errorf("tv.timezone = %s: %q does not say what to enter", value, text)
		}
		if strings.Contains(text, "^") || strings.Contains(text, "does not match") ||
			(len(value) > 2 && strings.Contains(text, strings.Trim(value, `"`))) {
			t.Errorf("tv.timezone = %s: %q quotes the pattern or the value", value, text)
		}
	}
}

// TestPatternRefusalsOutsideTimeZonesAreUnchanged pins that only time zone
// keys got the zone message: any other string with a pattern is still refused
// with its pattern.
func TestPatternRefusalsOutsideTimeZonesAreUnchanged(t *testing.T) {
	schema := &ValueSchema{Type: TypeString, Pattern: "^[a-z]+$"}
	err := schema.ValidateValue(json.RawMessage(`"A1"`), nil)
	if err == nil || err.Error() != "does not match ^[a-z]+$" {
		t.Fatalf("err = %v, want the pattern refusal", err)
	}
}

// TestTimeZoneNamesDoNotFollowTheHost pins that the accepted names are the
// server's own list, not whatever the host's zoneinfo directory loads. The
// host here has a zoneinfo directory holding a made-up zone and the three
// files that are not zones a real one can hold; Go loads all four, and none
// is a time zone name. A host with no such directory accepts the same names
// as any other: nothing is read from it.
//
// Go reads ZONEINFO once per process, so the assertions run in a process of
// their own that starts with it set; a second run in one process would still
// look in the first run's removed directory.
func TestTimeZoneNamesDoNotFollowTheHost(t *testing.T) {
	const hostEnv = "SILO_TEST_ZONEINFO_HOST"
	if host := os.Getenv(hostEnv); host != "" {
		hostZoneNamesAreRefused(t)
		return
	}
	// The smallest time zone file: one type, UTC, no transitions.
	tzif := append([]byte("TZif\x00"), make([]byte, 15)...)
	tzif = append(tzif, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 4)
	tzif = append(tzif, 0, 0, 0, 0, 0, 0, 'U', 'T', 'C', 0)
	host := t.TempDir()
	onHost := []string{"Mars/Olympus_Mons", "localtime", "posixrules", "Factory"}
	for _, name := range onHost {
		path := filepath.Join(host, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, tzif, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	child := exec.Command(os.Args[0], "-test.run=^TestTimeZoneNamesDoNotFollowTheHost$", "-test.count=1")
	child.Env = append(os.Environ(), "ZONEINFO="+host, hostEnv+"="+host)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("with the host's zoneinfo directory set: %v\n%s", err, out)
	}
}

// hostZoneNamesAreRefused runs in the process whose ZONEINFO directory holds
// only the made-up files: Go loads each of them, none is accepted, and real
// names the directory lacks are accepted all the same.
func hostZoneNamesAreRefused(t *testing.T) {
	for _, name := range []string{"Mars/Olympus_Mons", "localtime", "posixrules", "Factory"} {
		if _, err := time.LoadLocation(name); err != nil {
			t.Fatalf("the host does not load %s, so the case proves nothing: %v", name, err)
		}
		if ValidTimeZone(name) {
			t.Errorf("%s is accepted because the host's zoneinfo directory loads it", name)
		}
	}

	for _, name := range []string{"UTC", "Europe/Berlin", "Asia/Calcutta", "Etc/GMT+5"} {
		if !ValidTimeZone(name) {
			t.Errorf("%s is refused", name)
		}
	}
}

// TestTimeZoneNamesAreTheToolchains fails when the compiled list and the time
// zone database the Go toolchain ships differ in either direction: the
// toolchain has a name the list lacks (a new zone clients can already
// report), or the list has a name the toolchain lacks (a name the server
// accepts and cannot load). Either way run
// `go generate ./internal/settingscontract` with the toolchain go.mod names
// and commit timezones_gen.go.
func TestTimeZoneNamesAreTheToolchains(t *testing.T) {
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Skipf("no go command to ask for the toolchain's root: %v", err)
	}
	archive, err := zip.OpenReader(filepath.Join(strings.TrimSpace(string(goroot)), "lib", "time", "zoneinfo.zip"))
	if err != nil {
		t.Skipf("this toolchain ships no time zone database to compare with: %v", err)
	}
	defer func() { _ = archive.Close() }()
	toolchain := map[string]bool{}
	for _, file := range archive.File {
		if name := file.Name; !strings.HasSuffix(name, "/") && name != "Factory" {
			toolchain[name] = true
			if !ValidTimeZone(name) {
				t.Errorf("%s is in the toolchain's time zone database and not in timezones_gen.go", name)
			}
		}
	}
	for _, name := range timeZoneNames {
		if !toolchain[name] {
			t.Errorf("%s is in timezones_gen.go and not in the toolchain's time zone database", name)
		}
	}
}
