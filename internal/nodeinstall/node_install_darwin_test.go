//go:build darwin

package nodeinstall

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// fakeLaunchctl points launchctlPath at a script that logs its calls to
// <dir>/calls and answers bootout with bootoutStatus. print reports the job
// loaded until <dir>/gone exists, which the first print after a bootout
// creates, so the job is still shutting down at that print and gone at the
// next.
func fakeLaunchctl(t *testing.T, bootoutStatus string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	script := `#!/bin/sh
dir='` + dir + `'
echo "$*" >> "$dir/calls"
case "$1" in
print) [ -e "$dir/gone" ] && exit 113; [ -e "$dir/booted" ] && touch "$dir/gone"; exit 0 ;;
bootout) touch "$dir/booted"; exit ` + bootoutStatus + ` ;;
esac
exit 0
`
	path := filepath.Join(dir, "launchctl")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	previous := launchctlPath
	launchctlPath = path
	t.Cleanup(func() { launchctlPath = previous })
	return dir
}

// fakeDrainingLaunchctl points launchctlPath at a script whose job runs as pid
// 100 until a kill. The first print after the kill still shows pid 100; the
// next shows afterPID (none when empty), as the job an older plist keeps alive
// would. A bootout then removes the job by the second print after it.
func fakeDrainingLaunchctl(t *testing.T, afterPID string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	script := `#!/bin/sh
dir='` + dir + `'
echo "$*" >> "$dir/calls"
pidline() { [ -n "$1" ] && printf 'state = running\n\tpid = %s\n\tpid-local endpoints = {\n\t\tpid = 1\n\t}\n' "$1"; return 0; }
case "$1" in
print)
	[ -e "$dir/gone" ] && exit 113
	[ -e "$dir/booted" ] && { touch "$dir/gone"; exit 0; }
	if [ -e "$dir/killed" ]; then
		if [ -e "$dir/exited" ]; then pidline '` + afterPID + `'; else touch "$dir/exited"; pidline 100; fi
	else
		pidline 100
	fi
	exit 0 ;;
kill) touch "$dir/killed" ;;
bootout) touch "$dir/booted" ;;
esac
exit 0
`
	path := filepath.Join(dir, "launchctl")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	previous := launchctlPath
	launchctlPath = path
	t.Cleanup(func() { launchctlPath = previous })
	return dir
}

func fakeInstaller(t *testing.T) nodeInstaller {
	return nodeInstaller{paths: nodeInstallPathsIn(t.TempDir()), service: "gui/0/" + nodeLaunchdLabel, domain: "gui/0",
		out: io.Discard, drain: transcodenode.DefaultDrainTimeout}
}

func launchctlCalls(t *testing.T, dir string) string {
	t.Helper()
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(calls)
}

// stop sends the running node SIGTERM and waits for that process to exit
// before the bootout, since launchd kills a job a minute after its bootout
// whatever ExitTimeOut asks. A job an older plist restarts under a new pid
// still goes on to the bootout.
func TestStopDrainsBeforeTheBootout(t *testing.T) {
	for _, afterPID := range []string{"", "200"} {
		dir := fakeDrainingLaunchctl(t, afterPID)
		sent, err := fakeInstaller(t).stop(context.Background(), io.Discard)
		if !sent || err != nil {
			t.Fatalf("after pid %q: stop = %v, %v; want sent and no error", afterPID, sent, err)
		}
		calls := strings.Split(strings.TrimSpace(launchctlCalls(t, dir)), "\n")
		want := []string{"print", "kill SIGTERM", "print", "print", "bootout", "print", "print"}
		if len(calls) != len(want) {
			t.Fatalf("after pid %q: launchctl calls %q; want %q", afterPID, calls, want)
		}
		for i := range want {
			if !strings.HasPrefix(calls[i], want[i]) {
				t.Fatalf("after pid %q: launchctl calls %q; want %q", afterPID, calls, want)
			}
		}
	}
}

// A rollback that cannot confirm the new job stopped restores nothing and
// keeps the backups, which a node that may still run must not lose.
func TestRollbackKeepsBackupsWhenTheStopFails(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\necho \"$*\" >> '" + dir + "/calls'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "launchctl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	previous := launchctlPath
	launchctlPath = filepath.Join(dir, "launchctl")
	t.Cleanup(func() { launchctlPath = previous })
	n := fakeInstaller(t)
	if err := os.MkdirAll(filepath.Dir(n.paths.plist), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{n.paths.plist: "new plist", n.paths.env: "new env", n.paths.env + ".old": "old env"}
	for path, data := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	err := n.rollback(context.Background(), []nodeInstallSwap{{path: n.paths.env, hadOld: true, placed: true}}, []byte("old plist"), true)
	if err == nil || !strings.Contains(err.Error(), "recovery is incomplete") || !strings.Contains(err.Error(), n.paths.env+".old") {
		t.Fatalf("rollback = %v; want incomplete recovery naming the backup", err)
	}
	for path, want := range files {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q left in place", path, got, err, want)
		}
	}
	if strings.Contains(launchctlCalls(t, dir), "bootstrap") {
		t.Fatal("bootstrapped the previous job while the new one may still run")
	}
}

// --server is a plain URL: the probe and the node join paths onto it, and
// userinfo would go out as Basic auth and show in messages.
func TestValidateRefusesServerURLsWithMore(t *testing.T) {
	for _, server := range []string{"http://user:pass@localhost:8090", "http://localhost:8090/?a=b", "http://localhost:8090?", "http://localhost:8090/#x", "http://localhost:8090#"} {
		err := nodeInstallSettings{server: server, port: 8100}.validateAllButKey()
		if err == nil || !strings.Contains(err.Error(), "plain http or https URL") {
			t.Errorf("--server %q: %v; want refused", server, err)
		}
	}
}

// A retry after a run that stopped mid-swap keeps the backup that run made,
// not the unverified file it left in place.
func TestSwapInKeepsAnExistingBackup(t *testing.T) {
	dir := t.TempDir()
	write := func(name, data string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("f", "unverified")
	write("f.old", "last working")
	write("f.new", "staged")
	write("g", "current")
	write("g.new", "staged")
	swaps := []nodeInstallSwap{{path: filepath.Join(dir, "f")}, {path: filepath.Join(dir, "g")}}
	if err := swapIn(swaps); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"f": "staged", "f.old": "last working", "g": "staged", "g.old": "current"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if !swaps[0].hadOld || !swaps[1].hadOld {
		t.Fatalf("swaps = %+v, want both with a backup", swaps)
	}
}

// When an interrupted swap left silo.old behind and a retry runs from the
// installed binary (so stage skipped the binary), rollback must still restore
// silo.old before clearing the swap marker.
func TestRollbackRestoresExistingBinaryBackupWhenUnstaged(t *testing.T) {
	dir := fakeLaunchctl(t, "0")
	if err := os.WriteFile(filepath.Join(dir, "gone"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n := fakeInstaller(t)
	if err := os.MkdirAll(n.paths.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(n.paths.plist), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{
		n.paths.binary:          "unverified-v2",
		n.paths.binary + ".old": "working-v1",
		n.paths.env:             "new-env",
		n.paths.env + ".old":    "old-env",
		n.paths.swapPending():   "",
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	swaps := []nodeInstallSwap{{path: n.paths.env, hadOld: true, placed: true}}
	if err := n.rollback(context.Background(), swaps, []byte("old plist"), false); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got, err := os.ReadFile(n.paths.binary); err != nil || string(got) != "working-v1" {
		t.Fatalf("binary = %q, %v; want working-v1 restored from silo.old", got, err)
	}
	if _, err := os.Stat(n.paths.binary + ".old"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("silo.old still exists: %v", err)
	}
	if got, err := os.ReadFile(n.paths.env); err != nil || string(got) != "old-env" {
		t.Fatalf("env = %q, %v; want old-env", got, err)
	}
	if _, err := os.Stat(n.paths.swapPending()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("swap marker still exists: %v", err)
	}
}
