//go:build darwin

package nodeinstall

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
	"github.com/Silo-Server/silo-server/internal/lantls"
	"github.com/Silo-Server/silo-server/internal/nodebuild"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepairing"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// pairConfirmTimeout bounds the wait for the server to reach the new node,
// read its capabilities and enable it. The node keeps reporting after the
// installer gives up, so a later confirmation still lands.
const pairConfirmTimeout = 3 * time.Minute

// pairPortRange is where a paired install looks for a free port.
const pairPortRange = 20

// coreURLFor is the URL to reach server at: with a pin, TLS on the same host
// and port, whatever server's scheme says (lantls.PinnedURL).
func coreURLFor(server, spki string) string {
	if spki == "" {
		return server
	}
	pinned, err := lantls.PinnedURL(server)
	if err != nil {
		return server
	}
	return pinned
}

// coreHTTPClient reaches the server without following redirects, over TLS
// pinned to spki when set.
func coreHTTPClient(spki string, timeout time.Duration) *http.Client {
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	if spki != "" {
		transport.TLSClientConfig = lantls.PinnedClientConfig(spki)
	}
	return &http.Client{Transport: transport, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// pairingRecord is a pairing this Mac redeems, or is about to, and the
// install ID it redeems with.
type pairingRecord struct {
	PairingID string `json:"pairing_id"`
	InstallID string `json:"install_id"`
}

// maxPairingRecords bounds the records a pairing file keeps: one for each
// pairing tried since the last one finished, rarely more than two.
const maxPairingRecords = 8

// pairingFile records the install ID of each pairing this Mac redeems,
// written before the redeem so a rerun after a crash reuses the ID and gets
// the same node back. Trying another pairing keeps the earlier records: when
// that one fails, a rerun of an earlier pairing still finds its ID.
type pairingFile struct {
	Pairings []pairingRecord `json:"pairings"`
	// Installed is the pairing whose node this Mac runs, set once that
	// install finished. A rerun of another pairing is not that node's.
	Installed string `json:"installed,omitempty"`
}

// installID is the install ID pairing pairingID was redeemed with, or "".
func (pf *pairingFile) installID(pairingID string) string {
	for _, r := range pf.Pairings {
		if r.PairingID == pairingID {
			return r.InstallID
		}
	}
	return ""
}

// add records a pairing, dropping the oldest past maxPairingRecords.
func (pf *pairingFile) add(r pairingRecord) {
	pf.Pairings = append(pf.Pairings, r)
	if over := len(pf.Pairings) - maxPairingRecords; over > 0 {
		pf.Pairings = pf.Pairings[over:]
	}
}

func (p nodeInstallPaths) pairing() string {
	return filepath.Join(filepath.Dir(p.lock), "node-pairing.json")
}

func (n nodeInstaller) readPairingFile() pairingFile {
	var pf pairingFile
	data, err := os.ReadFile(n.paths.pairing())
	if err == nil {
		_ = json.Unmarshal(data, &pf)
	}
	return pf
}

func (n nodeInstaller) writePairingFile(pf pairingFile) error {
	data, _ := json.Marshal(pf)
	return writeNodeFile(n.paths.pairing(), data, 0o600)
}

// pairProgress reports an install from a pairing to a person, or to the Silo
// Node app as JSON lines with --json.
type pairProgress struct {
	out  io.Writer
	json bool
}

func (p pairProgress) step(step, message string) {
	if p.json {
		line, _ := json.Marshal(map[string]string{"step": step, "message": message})
		_, _ = fmt.Fprintln(p.out, string(line))
		return
	}
	_, _ = fmt.Fprintln(p.out, message)
}

// unconfirmed tells the app that the node is installed but the server has not
// enabled it yet, with the pairing's state and failure code (nodepairing), so
// the app can say so in its own words. The returned error tells a person.
func (p pairProgress) unconfirmed(state nodecontrol.AddressState) {
	if !p.json {
		return
	}
	line, _ := json.Marshal(map[string]string{"step": "unconfirmed", "state": state.State, "reason": state.Reason,
		"message": "The node is installed, but the server has not enabled it yet."})
	_, _ = fmt.Fprintln(p.out, string(line))
}

// jsonLines turns the installer's own messages into JSON progress lines.
type jsonLines struct{ out io.Writer }

func (j jsonLines) Write(b []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if line != "" {
			pairProgress{out: j.out, json: true}.step("log", line)
		}
	}
	return len(b), nil
}

// installPairedNode installs this Mac's node from Admin's pairing text:
// check the server, claim the pairing for this install, install with the
// node key the redeem returns, and wait until the server reaches the node and
// enables it.
func installPairedNode(given nodeInstallSettings, out io.Writer) error {
	progress := pairProgress{out: out, json: given.json}
	if given.json {
		out = jsonLines{out: out}
	}
	if !nodebuild.Node {
		return errors.New("this silo build links Homebrew libraries; use the command Admin > Nodes > Add Transcode shows for a Mac, which downloads the right binary")
	}
	pairing, err := nodepairing.ParsePairingText(given.pair)
	if err != nil {
		return err
	}
	n, err := newNodeInstaller(out)
	if err != nil {
		return err
	}
	// Read the install and its pairing records under the lock, so an install
	// that finished while this one started is seen, and checked, as installed.
	unlock, err := lockNodeInstall(n.paths.lock)
	if err != nil {
		return err
	}
	defer unlock()
	stored, extra, err := n.stored()
	if err != nil {
		return err
	}
	if _, err := nodeEnvDrainTimeout(extra); err != nil {
		return err
	}
	ctx, stopSignals := nodeSignalContext()
	defer stopSignals()
	pf := n.readPairingFile()
	installID := pf.installID(pairing.ID)
	retry := installID != ""
	// The installed node is this pairing's only when its install finished;
	// otherwise it belongs to another pairing or was set up by hand.
	ownInstall := stored.server != "" && pf.Installed == pairing.ID
	if retry && ownInstall {
		// A rerun after the server confirmed the node (it can, after the
		// installer stopped waiting) has nothing left to do.
		if state, err := installedPairingState(ctx, stored); err == nil && state.State == nodepool.PairingConfirmed {
			_ = os.Remove(n.paths.pairing())
			progress.step("done", "This Mac is already a Silo transcode node for this server. Admin > Nodes shows it.")
			return nil
		}
	}
	if stored.server != "" && !ownInstall {
		if reason := replaceableInstall(ctx, stored); reason != "" {
			return existingInstallError(stored.server, reason, n.paths, given.json)
		}
	}
	progress.step("server", "Checking the Silo server at "+pairing.Core+"…")
	if err := checkServerReady(ctx, pairing.Core, pairing.SPKI); err != nil {
		return err
	}
	if err := os.MkdirAll(n.paths.dir, 0o700); err != nil {
		return err
	}
	if !retry {
		random := make([]byte, 16)
		if _, err := rand.Read(random); err != nil {
			return err
		}
		installID = hex.EncodeToString(random)
		pf.add(pairingRecord{PairingID: pairing.ID, InstallID: installID})
		if err := n.writePairingFile(pf); err != nil {
			return err
		}
	}
	port, err := n.pairPort(ctx, given.port, stored)
	if err != nil {
		return err
	}
	progress.step("redeem", "Pairing this Mac with the server…")
	key, err := redeemPairing(ctx, pairing, installID, port)
	if err != nil {
		return err
	}
	settings := nodeInstallSettings{server: pairing.Core, key: key, port: port, spki: pairing.SPKI, pairedServer: true}
	progress.step("install", "Installing the node…")
	if err := n.installLocked(ctx, settings, pairing.Core); err != nil {
		return err
	}
	pf.Installed = pairing.ID
	if err := n.writePairingFile(pf); err != nil {
		return err
	}
	progress.step("confirm", "Waiting for the server to reach this Mac…")
	state, err := waitPairingConfirmed(ctx, settings)
	if err != nil {
		return err
	}
	if state.State != nodepool.PairingConfirmed {
		progress.unconfirmed(state)
		reason := nodepairing.FailureMessage(state.Reason)
		if state.Reason == "" {
			reason = "the server has not reached this Mac yet"
		}
		return fmt.Errorf("the node is installed, but the server has not enabled it yet: %s\n"+
			"It keeps trying until the pairing expires; Admin > Nodes shows when it is ready. Running this command again continues where it stopped", reason)
	}
	_ = os.Remove(n.paths.pairing())
	progress.step("done", "This Mac is now a Silo transcode node. Admin > Nodes shows it with VideoToolbox.")
	return nil
}

// isExecutableRegular reports whether path is a regular file with any execute
// bit set, matching the Silo Node app's isInstalled check.
func isExecutableRegular(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

// shellQuoteSingle quotes s for a POSIX shell with single quotes so spaces,
// $, backticks, and embedded single quotes are passed literally.
func shellQuoteSingle(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// existingInstallError tells the caller how to clear an existing node before
// pairing again. The binary running a pairing is a temporary download that is
// removed when the command or app step exits, so Terminal gets the installed
// binary (or its interrupted-swap .old backup) single-quoted on its own line.
// In the Silo Node app (--json), the Remove menu item is only shown when the
// primary installed binary is executable; otherwise fall back to a Terminal
// command or leftover-file guidance.
func existingInstallError(server, reason string, paths nodeInstallPaths, jsonProgress bool) error {
	if isExecutableRegular(paths.binary) {
		if jsonProgress {
			return fmt.Errorf("this Mac already runs a Silo node for %s (%s). Remove it first with \"Remove Node from This Mac…\" in the Silo Node menu, then try again", server, reason)
		}
		return fmt.Errorf("this Mac already runs a Silo node for %s (%s). To add it again, run this, then paste the command again:\n  %s node uninstall", server, reason, shellQuoteSingle(paths.binary))
	}
	backup := paths.binary + ".old"
	if isExecutableRegular(backup) {
		if jsonProgress {
			return fmt.Errorf("this Mac already runs a Silo node for %s (%s), but its binary is missing. Run this in Terminal, then try again:\n  %s node uninstall", server, reason, shellQuoteSingle(backup))
		}
		return fmt.Errorf("this Mac already runs a Silo node for %s (%s). To add it again, run this, then paste the command again:\n  %s node uninstall", server, reason, shellQuoteSingle(backup))
	}
	return fmt.Errorf("this Mac has leftover Silo node files for %s (%s), with no node binary to run uninstall. Remove %s and %s, then try again", server, reason, shellQuoteSingle(paths.dir), shellQuoteSingle(paths.plist))
}

// replaceableInstall reports why an existing install cannot be replaced by a
// new pairing, or "" when it can: its key is no longer accepted, or its own
// pairing never finished. A working node, or one the server cannot be asked
// about, is kept.
func replaceableInstall(ctx context.Context, stored nodeInstallSettings) string {
	state, err := installedPairingState(ctx, stored)
	switch {
	case nodecontrol.Status(err) == http.StatusUnauthorized:
		return ""
	case nodecontrol.Status(err) == http.StatusNotFound:
		return "it was set up by hand"
	case err != nil:
		return "its server could not be asked whether it still uses it"
	case state.State == nodepool.PairingConfirmed:
		return "it is working"
	default:
		return ""
	}
}

// installedPairingState asks the server the installed node uses about the
// pairing that created it, as that node.
func installedPairingState(ctx context.Context, stored nodeInstallSettings) (nodecontrol.AddressState, error) {
	client, err := nodecontrol.NewClient(stored.server, stored.key)
	if err == nil {
		err = client.PinCoreKey(stored.spki)
	}
	if err != nil {
		return nodecontrol.AddressState{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, nodeServerReadyTimeout)
	defer cancel()
	return client.PairingState(ctx)
}

// pairPort is the port a paired install listens on: the one given, the
// install's own, or the first free one from the default.
func (n nodeInstaller) pairPort(ctx context.Context, given int, stored nodeInstallSettings) (int, error) {
	if given != 0 {
		return given, nil
	}
	loaded, err := n.loaded(ctx)
	if err != nil {
		return 0, err
	}
	if loaded && stored.port != 0 {
		return stored.port, nil
	}
	for port := defaultNodeInstallPort; port < defaultNodeInstallPort+pairPortRange; port++ {
		if !nodePortTaken(ctx, port) {
			return port, nil
		}
	}
	return 0, fmt.Errorf("no free port from %d to %d; choose one with --port", defaultNodeInstallPort, defaultNodeInstallPort+pairPortRange-1)
}

// redeemPairing trades the pairing's secret for this install's node key.
func redeemPairing(ctx context.Context, pairing nodepairing.ParsedPairing, installID string, port int) (string, error) {
	body, err := json.Marshal(map[string]any{"secret": pairing.Secret, "install_id": installID,
		"node_version": nodeVersion(buildinfo.Current()), "port": port})
	if err != nil {
		return "", err
	}
	target := strings.TrimRight(coreURLFor(pairing.Core, pairing.SPKI), "/") + "/api/v2/node-pairings/" + url.PathEscape(pairing.ID) + "/redeem"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := coreHTTPClient(pairing.SPKI, 30*time.Second).Do(req)
	if err != nil {
		return "", fmt.Errorf("could not reach the server to pair: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		NodeKey string `json:"node_key"`
		Detail  string `json:"detail"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&answer)
	if resp.StatusCode != http.StatusOK {
		if answer.Detail != "" {
			return "", errors.New(answer.Detail)
		}
		return "", fmt.Errorf("the server refused the pairing (%s)", resp.Status)
	}
	if _, err := nodepool.ParseNodeKey(answer.NodeKey); err != nil {
		return "", errors.New("the server answered the pairing without a usable node key")
	}
	return answer.NodeKey, nil
}

// errPairingGone stops the wait for a pairing the server no longer has for
// this node.
var errPairingGone = errors.New("the server no longer has this pairing; start a new pairing from Add Transcode in Admin")

// waitPairingConfirmed polls the pairing's state as the new node until the
// server confirms it, the pairing closes, or pairConfirmTimeout passes.
// Revoking the pairing deletes the node, which a server then answers with 404
// until it reloads its keys and with 401 after: either ends the wait. 401 has
// to repeat, so a server that has not loaded the key the redeem just issued
// does not end it.
func waitPairingConfirmed(ctx context.Context, settings nodeInstallSettings) (nodecontrol.AddressState, error) {
	client, err := nodecontrol.NewClient(settings.server, settings.key)
	if err == nil {
		err = client.PinCoreKey(settings.spki)
	}
	if err != nil {
		return nodecontrol.AddressState{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, pairConfirmTimeout)
	defer cancel()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	var last nodecontrol.AddressState
	refused := 0
	for {
		state, err := client.PairingState(ctx)
		status := nodecontrol.Status(err)
		if status == http.StatusUnauthorized {
			refused++
		} else {
			refused = 0
		}
		switch {
		case err == nil:
			last = state
			switch state.State {
			case nodepool.PairingConfirmed, nodepool.PairingExpired, nodepool.PairingRevoked:
				return state, nil
			}
		case status == http.StatusNotFound, refused >= 2:
			return nodecontrol.AddressState{}, errPairingGone
		}
		select {
		case <-ctx.Done():
			if errors.Is(context.Cause(ctx), context.Canceled) && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return last, errors.New("interrupted")
			}
			return last, nil
		case <-ticker.C:
		}
	}
}
