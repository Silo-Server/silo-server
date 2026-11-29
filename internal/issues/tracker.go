package issues

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	mathrand "math/rand/v2"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// Outcomes plugins answer, as the SDK names them.
const (
	outcomeCreated     = "created"
	outcomeFound       = "found"
	outcomeNotFound    = "not_found"
	outcomeMissing     = "missing"
	outcomeDone        = "done"
	outcomeUnsupported = "unsupported_target"
)

// errFenced means a tracker result was dropped: another worker holds the
// issue, the issue is gone, or its connection changed since the pass bound it.
var errFenced = errors.New("issues: tracker result dropped; the issue or its connection changed")

const (
	// trackerLease covers one plugin call (at most 30 s) twice over, so a
	// live worker always finishes or gives up before another may claim.
	trackerLease       = 2 * time.Minute
	trackerCallTimeout = 30 * time.Second
	// trackerPassBudget keeps a pass inside the minute between runs.
	trackerPassBudget   = 50 * time.Second
	trackerMaxAttempts  = 8
	trackerSyncInterval = 5 * time.Minute
	trackerSyncBatch    = 100
	unsupportedRetry    = 24 * time.Hour
	unsupportedWindow   = 7 * 24 * time.Hour
	missingToDetach     = 2
	// pushSettleWindow is how long a status push that was never confirmed
	// may still land in the tracker after a newer push replaced it.
	pushSettleWindow = 10 * time.Minute
	// syncResultBudget bounds recording one sync call's results, however
	// slow the database is; issues it doesn't reach stay due and go first
	// next pass.
	syncResultBudget = 10 * time.Second
)

// TrackerWorker mirrors issues to their tracker connections: files new ones,
// sends status changes made in Silo, and reads status back. Every API server
// runs it; per-issue leases keep two servers off the same issue, and each
// result is fenced on the lease token and the connection's generation.
type TrackerWorker struct {
	store    *Store
	trackers *Trackers
	logger   *slog.Logger
	now      func() time.Time
}

// NewTrackerWorker creates the worker.
func NewTrackerWorker(trackers *Trackers, logger *slog.Logger) *TrackerWorker {
	if logger == nil {
		logger = slog.Default()
	}
	return &TrackerWorker{store: trackers.store, trackers: trackers, logger: logger, now: time.Now}
}

var _ TrackerRunner = (*TrackerWorker)(nil)

// syncedSQL holds for a mirrored issue i whose status is still read back: an
// open one, or one closed in the last 30 days. Older closed issues are
// settled; a reopen in Silo makes one open again, and its pushes are due work
// either way.
const syncedSQL = `(i.tracker_state = 'sent' AND (i.status = 'open' OR i.resolved_at > now() - interval '30 days'))`

// trackerDueSQL holds for an issue i whose tracker work is due, or that is
// synced and due a status check ($1 is the sync interval).
const trackerDueSQL = `((i.next_tracker_at IS NOT NULL AND i.next_tracker_at <= now())
	OR (` + syncedSQL + ` AND (i.last_synced_at IS NULL OR i.last_synced_at < now() - $1::interval)))`

// HasWork reports whether any enabled connection has due work.
func (w *TrackerWorker) HasWork(ctx context.Context) (bool, error) {
	var due bool
	err := w.store.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM media_issues i JOIN issue_tracker_connections c ON c.id = i.tracker_connection_id
			WHERE c.enabled AND `+trackerDueSQL+`)`, trackerSyncInterval.String()).Scan(&due)
	if err != nil {
		return false, fmt.Errorf("issues: check tracker work: %w", err)
	}
	return due, nil
}

// connectionHasWork reports whether one connection has due work.
func (w *TrackerWorker) connectionHasWork(ctx context.Context, connID string) (bool, error) {
	var due bool
	err := w.store.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM media_issues i WHERE i.tracker_connection_id = $2 AND `+trackerDueSQL+`)`,
		trackerSyncInterval.String(), connID).Scan(&due)
	return due, err
}

// boundConnection is a connection ready for calls in this pass.
type boundConnection struct {
	conn      Connection
	wire      *pluginv1.TrackerConnection
	client    TrackerClient
	info      TrackerInfo
	namespace string
}

// Run does one pass over every enabled connection.
func (w *TrackerWorker) Run(ctx context.Context) (TrackerPassResult, error) {
	var res TrackerPassResult
	ctx, cancel := context.WithTimeout(ctx, trackerPassBudget)
	defer cancel()
	// One connection whose credentials can't be read stops only itself.
	conns, err := w.trackers.list(ctx, func(err error) {
		w.logger.WarnContext(ctx, "issue tracker connection unreadable", "error", err)
	})
	if err != nil {
		return res, err
	}
	// Connections take turns going first, so one with a backlog doesn't
	// always leave the others the end of the pass.
	mathrand.Shuffle(len(conns), func(i, j int) { conns[i], conns[j] = conns[j], conns[i] }) //nolint:gosec // G404: only the order connections are worked in
	for _, c := range conns {
		if !c.Enabled || ctx.Err() != nil {
			continue
		}
		// Binding asks the plugin to validate, which starts it; skip a
		// connection with nothing to do.
		if busy, err := w.connectionHasWork(ctx, c.ID); err != nil || !busy {
			continue
		}
		bound, err := w.bind(ctx, c)
		if err != nil {
			w.logger.WarnContext(ctx, "issue tracker connection unusable this pass", "connection_id", c.ID, "error", err)
			continue
		}
		// Filing and pushes leave part of the pass for reading status back,
		// so a backlog of creates can't keep the sync from ever running.
		dueCtx, cancel := dueShare(ctx)
		w.runDue(dueCtx, bound, &res)
		cancel()
		w.runSync(ctx, bound, &res)
	}
	return res, nil
}

// dueShare bounds a connection's due work to most of what is left of the
// pass, keeping the rest for its sync.
func dueShare(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, time.Now().Add(time.Until(deadline)*2/3))
}

// bind resolves the plugin client and the connection's current namespace.
// Validate needs no network, so asking every pass is cheap, and it catches a
// change of address made elsewhere (a borrowed request server's).
func (w *TrackerWorker) bind(ctx context.Context, c Connection) (*boundConnection, error) {
	if w.trackers.plugins == nil {
		return nil, ErrTrackerUnavailable
	}
	info, err := w.trackers.plugins.Tracker(ctx, c.PluginID, c.CapabilityID)
	if err != nil {
		return nil, ErrTrackerUnavailable
	}
	client, err := w.trackers.plugins.Client(ctx, c.PluginID, c.CapabilityID)
	if err != nil {
		return nil, ErrTrackerUnavailable
	}
	wire, err := w.trackers.effective(ctx, c, info)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, trackerCallTimeout)
	defer cancel()
	v, err := client.Validate(callCtx, &pluginv1.ValidateTrackerConnectionRequest{Connection: wire})
	if err != nil {
		// The plugin's error can quote what it was sent.
		return nil, fmt.Errorf("validate: %s", redact(err.Error(), info, c, wire))
	}
	namespace := strings.TrimSpace(v.GetTrackerNamespace())
	// Stored on each issue it files: never one that carries a credential.
	if namespace == "" || carriesSecret(namespace, info, c, wire) || len(v.GetFieldErrors()) > 0 || v.GetFormError() != "" {
		return nil, errors.New("the tracker plugin refused the connection's settings")
	}
	return &boundConnection{conn: c, wire: wire, client: client, info: info, namespace: namespace}, nil
}

func newLeaseToken() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// connectionStillBound holds while connection $1 is on at the generation the
// pass bound (parameter gen), so nothing is claimed for a call once it was
// turned off or pointed elsewhere.
func connectionStillBound(gen string) string {
	return `EXISTS (SELECT 1 FROM issue_tracker_connections tc WHERE tc.id = $1 AND tc.enabled AND tc.generation = ` + gen + `)`
}

// claimedIssue is an issue under this worker's lease.
type claimedIssue struct {
	Issue
	token             string
	trackerNamespace  string
	trackerGeneration int64
	remoteSeen        string
	desiredGen        int64
	pushedGen         int64
	attemptedStatus   string
	attemptedGen      int64
	// unsettledStatus is a replaced, unconfirmed push still inside
	// pushSettleWindow, or empty.
	unsettledStatus  string
	attempts         int
	createAttempted  bool
	missingCount     int
	unsupportedSince *time.Time
	// connGeneration is the connection's generation when the pass bound it;
	// results are dropped once the connection changed.
	connGeneration int64
}

const claimedColumns = issueColumns + `, i.tracker_namespace, COALESCE(i.tracker_generation, 0), i.remote_status_seen,
	i.desired_status_gen, i.pushed_status_gen, i.push_attempted_status, i.push_attempted_gen,
	CASE WHEN i.push_unsettled_until > now() THEN i.push_unsettled_status ELSE '' END, i.tracker_attempts,
	i.tracker_create_attempted, i.missing_count, i.unsupported_since`

func scanClaimed(row pgx.Row, token string) (claimedIssue, error) {
	c := claimedIssue{token: token}
	dest, finish := issueDest(&c.Issue)
	dest = append(dest, &c.trackerNamespace, &c.trackerGeneration, &c.remoteSeen, &c.desiredGen, &c.pushedGen,
		&c.attemptedStatus, &c.attemptedGen, &c.unsettledStatus, &c.attempts, &c.createAttempted, &c.missingCount, &c.unsupportedSince)
	if err := row.Scan(dest...); err != nil {
		return claimedIssue{}, err
	}
	finish()
	return c, nil
}

// claimDue claims one issue of the connection whose tracker work is due,
// skipping those this pass already worked.
func (w *TrackerWorker) claimDue(ctx context.Context, b *boundConnection, worked []string) (*claimedIssue, error) {
	token := newLeaseToken()
	row := w.store.pool.QueryRow(ctx, `
		WITH next AS (
			SELECT id FROM media_issues
			WHERE tracker_connection_id = $1 AND next_tracker_at IS NOT NULL AND next_tracker_at <= now()
			  AND (tracker_lease_until IS NULL OR tracker_lease_until < now())
			  AND `+connectionStillBound("$4")+`
			  AND NOT (id = ANY($5::text[]))
			ORDER BY next_tracker_at, id
			LIMIT 1 FOR UPDATE SKIP LOCKED)
		UPDATE media_issues i SET tracker_lease_until = now() + $2::interval, tracker_lease_token = $3
		FROM next WHERE i.id = next.id
		RETURNING `+claimedColumns, b.conn.ID, trackerLease.String(), token, b.conn.Generation, worked)
	c, err := scanClaimed(row, token)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("issues: claim tracker work: %w", err)
	}
	return &c, nil
}

func (w *TrackerWorker) runDue(ctx context.Context, b *boundConnection, res *TrackerPassResult) {
	// Each issue is worked at most once a pass: one left due by a failure or
	// by a write the fence dropped (the connection changed mid-pass) waits
	// for the next pass, and the issues behind it are still worked.
	worked := []string{}
	for ctx.Err() == nil {
		c, err := w.claimDue(ctx, b, worked)
		if err != nil {
			w.logger.WarnContext(ctx, "issue tracker claim failed", "error", err)
			return
		}
		if c == nil {
			return
		}
		worked = append(worked, c.ID)
		c.connGeneration = b.conn.Generation
		if err := w.process(ctx, b, c, res); err != nil && !errors.Is(err, errFenced) {
			w.logger.WarnContext(ctx, "issue tracker work failed", "issue_id", c.ID, "error", err)
		}
	}
}

// process does an issue's due work under its lease, then releases it.
func (w *TrackerWorker) process(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) error {
	defer w.release(ctx, c)
	if moved, err := w.followNamespace(ctx, b, c); err != nil || moved {
		if moved {
			res.Detached++
		}
		return err
	}
	switch c.Tracker.State {
	case TrackerPending, TrackerUnsupported:
		if c.Status != StatusOpen {
			// Closed before the tracker took it: nothing to file, and only a
			// create whose answer was lost can have left a copy to settle.
			if !c.createAttempted {
				return w.write(ctx, c, unfiledSQL)
			}
			return w.reconcileClosed(ctx, b, c, res)
		}
		return w.file(ctx, b, c, res)
	case TrackerSent:
		if c.desiredGen > c.pushedGen {
			return w.push(ctx, b, c, res)
		}
		return w.write(ctx, c, `next_tracker_at = NULL`)
	default:
		return w.write(ctx, c, `next_tracker_at = NULL`)
	}
}

// followNamespace handles a connection that now points at another tracker
// namespace: an issue never filed anywhere follows it, as a new pending issue
// (one the old tracker couldn't take included), and any other is detached
// (moved is true) so an old id never reaches a different tracker.
func (w *TrackerWorker) followNamespace(ctx context.Context, b *boundConnection, c *claimedIssue) (moved bool, err error) {
	if c.trackerNamespace == "" || c.trackerNamespace == b.namespace {
		return false, nil
	}
	if (c.Tracker.State == TrackerPending || c.Tracker.State == TrackerUnsupported) && !c.createAttempted {
		if err := w.write(ctx, c, `tracker_namespace = $1, tracker_state = 'pending', unsupported_since = NULL, tracker_attempts = 0`,
			b.namespace); err != nil {
			return false, err
		}
		c.trackerNamespace, c.Tracker.State, c.unsupportedSince, c.attempts = b.namespace, TrackerPending, nil, 0
		return false, nil
	}
	return true, w.detach(ctx, c, "The tracker connection now points at a different tracker.")
}

// file sends CreateIssue for an open issue. The attempt is recorded before
// the call, so if its answer is lost a later close looks the copy up instead
// of forgetting it.
func (w *TrackerWorker) file(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) error {
	req, err := w.createRequest(ctx, b, c)
	if err != nil {
		return err
	}
	// Fenced on every attempt, retries included, so nothing is filed once the
	// connection was turned off or pointed elsewhere after the claim.
	if err := w.write(ctx, c, `tracker_create_attempted = true`); err != nil {
		return err
	}
	c.createAttempted = true
	callCtx, cancel := context.WithTimeout(ctx, trackerCallTimeout)
	resp, err := b.client.CreateIssue(callCtx, req)
	cancel()
	if err != nil {
		return w.backoff(ctx, c, "The tracker plugin didn't respond.", res)
	}
	switch resp.GetOutcome() {
	case outcomeCreated, outcomeFound:
		if strings.TrimSpace(resp.GetExternalId()) == "" {
			return w.backoff(ctx, c, "The tracker plugin didn't return an issue ID.", res)
		}
		res.Created++
		return w.recordSent(ctx, b, c, resp.GetExternalId(), resp.GetExternalUrl(), resp.GetStatus(), res)
	case outcomeUnsupported:
		since := w.now()
		if c.unsupportedSince != nil {
			since = *c.unsupportedSince
		}
		next := any(w.now().Add(unsupportedRetry))
		if w.now().Sub(since) >= unsupportedWindow {
			next = nil
		}
		// The tracker answered that it filed nothing. CreateIssue is
		// idempotent on silo_issue_id, so a copy an earlier, unanswered create
		// filed would have come back "found" instead.
		if err := w.write(ctx, c, `tracker_state = 'unsupported', unsupported_since = $1, next_tracker_at = $2,
			tracker_create_attempted = false, tracker_attempts = tracker_attempts + 1, last_tracker_error = $3`,
			since, next, b.text(resp.GetMessage(), "The tracker doesn't support this title.")); err != nil {
			return err
		}
		return w.dropIfOrphan(ctx, c.ID)
	default:
		return w.backoff(ctx, c, b.text(resp.GetMessage(), "The tracker returned a temporary error."), res)
	}
}

// reconcileClosed settles an earlier create whose outcome is unknown, for an
// issue closed in Silo since: find the copy, then close it there too (the
// close queued its status, so recording the copy schedules the push).
func (w *TrackerWorker) reconcileClosed(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) error {
	req, err := w.createRequest(ctx, b, c)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, trackerCallTimeout)
	resp, err := b.client.FindIssue(callCtx, &pluginv1.FindTrackerIssueRequest{Connection: req.GetConnection(), Issue: req.GetIssue()})
	cancel()
	if err != nil {
		return w.backoff(ctx, c, "The tracker plugin didn't respond.", res)
	}
	switch resp.GetOutcome() {
	case outcomeFound:
		if strings.TrimSpace(resp.GetExternalId()) == "" {
			return w.backoff(ctx, c, "The tracker plugin didn't return an issue ID.", res)
		}
		return w.recordSent(ctx, b, c, resp.GetExternalId(), resp.GetExternalUrl(), resp.GetStatus(), res)
	case outcomeNotFound:
		if err := w.write(ctx, c, unfiledSQL); err != nil {
			return err
		}
		return w.dropIfOrphan(ctx, c.ID)
	default:
		return w.backoff(ctx, c, b.text(resp.GetMessage(), "The tracker returned a temporary error."), res)
	}
}

// webLink reports whether link is an absolute http or https URL.
func webLink(link string) bool {
	u, err := url.Parse(link)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// unfiledSQL settles a closed issue the tracker holds no copy of: it is
// forgotten, unless it was reopened during the call, which queued it to be
// filed (the status change saw this worker's lease and kept the work).
const unfiledSQL = `tracker_state = CASE WHEN i.status = 'open' THEN 'pending' ELSE 'none' END,
	next_tracker_at = CASE WHEN i.status = 'open' THEN now() END,
	tracker_attempts = 0, tracker_create_attempted = false`

// recordSent stores a filed issue's external identity. The remote status
// starts as open; a create that found the issue already resolved upstream
// then applies that as a tracker change.
func (w *TrackerWorker) recordSent(ctx context.Context, b *boundConnection, c *claimedIssue, externalID, externalURL, status string, res *TrackerPassResult) error {
	// The id is shown to administrators and sent back on every call, so it
	// can't be masked: one that carries a credential isn't stored at all.
	if carriesSecret(externalID, b.info, b.conn, b.wire) {
		return w.backoff(ctx, c, "The tracker plugin returned an issue ID that contains a credential, so Silo didn't store it.", res)
	}
	// Administrators open the link: only a web link is kept, and not one
	// that carries a credential.
	if !webLink(externalURL) || carriesSecret(externalURL, b.info, b.conn, b.wire) {
		externalURL = ""
	}
	if err := w.write(ctx, c, `tracker_state = 'sent', external_id = $1, external_url = $2, remote_status_seen = 'open',
		tracker_namespace = $3, tracker_generation = $4, tracker_attempts = 0, tracker_create_attempted = false,
		unsupported_since = NULL, missing_count = 0,
		last_tracker_error = '', last_synced_at = now(),
		next_tracker_at = CASE WHEN desired_status_gen > pushed_status_gen THEN now() ELSE NULL END`,
		externalID, externalURL, b.namespace, b.conn.Generation); err != nil {
		return err
	}
	c.remoteSeen = StatusOpen
	if status != "" && status != StatusOpen {
		return w.applyRemote(ctx, c, status)
	}
	return nil
}

// push sends the issue's Silo status to the tracker. The attempted status is
// recorded first, so a pull that sees it after a lost answer takes it as this
// push landing rather than a change in the tracker. An earlier attempt with
// another status that was never confirmed may still land after this one, so
// it is kept as unsettled for pushSettleWindow.
func (w *TrackerWorker) push(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) error {
	mapped := StatusOpen
	if c.Status != StatusOpen {
		mapped = StatusResolved
	}
	gen := c.desiredGen
	if err := w.write(ctx, c, `
		push_unsettled_status = CASE WHEN push_attempted_status NOT IN ('', $1) THEN push_attempted_status ELSE push_unsettled_status END,
		push_unsettled_until = CASE WHEN push_attempted_status NOT IN ('', $1) THEN now() + $3::interval ELSE push_unsettled_until END,
		push_attempted_status = $1, push_attempted_gen = $2`, mapped, gen, pushSettleWindow.String()); err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, trackerCallTimeout)
	resp, err := b.client.SetIssueStatus(callCtx, &pluginv1.SetTrackerIssueStatusRequest{
		Connection: b.wire, ExternalId: c.Tracker.ExternalID, Status: mapped,
	})
	cancel()
	if err != nil {
		return w.backoff(ctx, c, "The tracker plugin didn't respond.", res)
	}
	switch resp.GetOutcome() {
	case outcomeDone:
	case outcomeMissing:
		return w.countMissing(ctx, c, res)
	default:
		return w.backoff(ctx, c, "The tracker plugin didn't confirm the status change.", res)
	}
	res.Pushed++
	// Acknowledge only the generation sent: a change made during the call
	// keeps the push due.
	return w.write(ctx, c, `remote_status_seen = $1, pushed_status_gen = GREATEST(pushed_status_gen, $2),
		push_attempted_status = '', push_attempted_gen = 0, tracker_attempts = 0, missing_count = 0, last_tracker_error = '',
		next_tracker_at = CASE WHEN desired_status_gen > GREATEST(pushed_status_gen, $2) THEN now() ELSE NULL END`, mapped, gen)
}

// backoff schedules a retry. A create gives up after trackerMaxAttempts and
// fails the issue for an admin to forward again; a status change for a filed
// issue keeps retrying, at most hourly, so Silo and the tracker never stay
// apart quietly. res may be nil.
func (w *TrackerWorker) backoff(ctx context.Context, c *claimedIssue, message string, res *TrackerPassResult) error {
	attempts := c.attempts + 1
	if c.Tracker.State != TrackerSent && attempts >= trackerMaxAttempts {
		if res != nil && c.Status == StatusOpen {
			res.Failed++
		}
		// Only an open issue fails, for an administrator's Retry. One closed
		// since, even during this call, may have a copy its lost create
		// filed, and Retry doesn't take closed issues: it keeps looking
		// hourly until the lookup settles it.
		return w.write(ctx, c, `tracker_attempts = $1, last_tracker_error = $2,
			tracker_state = CASE WHEN i.status = 'open' THEN 'failed' ELSE i.tracker_state END,
			next_tracker_at = CASE WHEN i.status = 'open' THEN NULL ELSE now() + interval '1 hour' END`,
			attempts, message)
	}
	delay := time.Hour
	if attempts < 5 {
		delay = 5 * time.Minute << (attempts - 1)
	}
	return w.write(ctx, c, `tracker_attempts = $1, next_tracker_at = now() + $2::interval, last_tracker_error = $3`,
		attempts, delay.String(), message)
}

func (w *TrackerWorker) countMissing(ctx context.Context, c *claimedIssue, res *TrackerPassResult) error {
	if c.missingCount+1 >= missingToDetach {
		res.Detached++
		return w.detach(ctx, c, "The issue no longer exists in the tracker.")
	}
	return w.write(ctx, c, `missing_count = missing_count + 1, last_synced_at = now(),
		next_tracker_at = CASE WHEN desired_status_gen > pushed_status_gen THEN now() + interval '5 minutes' ELSE NULL END`)
}

// dropIfOrphan deletes an issue left with no reports once the tracker has
// answered that it holds no copy: its last report went while a create was
// out, so the report trigger kept it then. The row is locked first, as the
// trigger does, so a report joining at the same time is seen.
func (w *TrackerWorker) dropIfOrphan(ctx context.Context, id string) error {
	tx, err := w.store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM media_issues WHERE id = $1 FOR UPDATE`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_issues i WHERE i.id = $1
		AND i.external_id = '' AND NOT i.tracker_create_attempted
		AND NOT EXISTS (SELECT 1 FROM media_issue_reports r WHERE r.issue_id = i.id)`, id); err != nil {
		return fmt.Errorf("issues: drop orphan issue: %w", err)
	}
	return tx.Commit(ctx)
}

func (w *TrackerWorker) detach(ctx context.Context, c *claimedIssue, reason string) error {
	return w.write(ctx, c, `tracker_state = 'detached', next_tracker_at = NULL, last_tracker_error = $1`, reason)
}

// write applies a fenced update to a claimed issue. It changes nothing, and
// answers errFenced, once another worker holds the issue or the connection
// changed generation; a caller about to call the plugin stops there.
func (w *TrackerWorker) write(ctx context.Context, c *claimedIssue, set string, args ...any) error {
	n := len(args)
	query := `UPDATE media_issues i SET ` + set + `, updated_at = now()
		WHERE i.id = $` + strconv.Itoa(n+1) + ` AND i.tracker_lease_token = $` + strconv.Itoa(n+2) + `
		  AND EXISTS (SELECT 1 FROM issue_tracker_connections tc
		              WHERE tc.id = i.tracker_connection_id AND tc.enabled AND tc.generation = $` + strconv.Itoa(n+3) + `)`
	args = append(args, c.ID, c.token, c.connGeneration)
	// The write outlives a call that used up the pass, briefly, so a
	// backoff is still recorded; the lease and generation fence it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	tag, err := w.store.pool.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("issues: write tracker result: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errFenced
	}
	return nil
}

// releaseBatch gives back a sync batch, claimed under one token, in one
// bounded write.
func (w *TrackerWorker) releaseBatch(ctx context.Context, ids []string, token string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := w.store.pool.Exec(ctx, `UPDATE media_issues SET tracker_lease_until = NULL, tracker_lease_token = ''
		WHERE id = ANY($1) AND tracker_lease_token = $2`, ids, token); err != nil {
		w.logger.WarnContext(ctx, "issue tracker lease release failed", "error", err)
	}
}

// release gives the issue back. It runs past the pass's own deadline, but
// briefly: a release that can't finish leaves the lease to run out.
func (w *TrackerWorker) release(ctx context.Context, c *claimedIssue) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := w.store.pool.Exec(ctx, `UPDATE media_issues SET tracker_lease_until = NULL, tracker_lease_token = ''
		WHERE id = $1 AND tracker_lease_token = $2`, c.ID, c.token); err != nil {
		w.logger.WarnContext(ctx, "issue tracker lease release failed", "issue_id", c.ID, "error", err)
	}
}

// --- sync -------------------------------------------------------------------

// runSync checks synced issues in rotation, the longest unchecked first, so
// every one is checked in turn however many are open, and a reopen in the
// tracker is seen within 30 days of the close.
func (w *TrackerWorker) runSync(ctx context.Context, b *boundConnection, res *TrackerPassResult) {
	if ctx.Err() != nil {
		return
	}
	token := newLeaseToken()
	rows, err := w.store.pool.Query(ctx, `
		WITH batch AS (
			SELECT i.id FROM media_issues i
			WHERE i.tracker_connection_id = $1 AND `+syncedSQL+`
			  AND (i.last_synced_at IS NULL OR i.last_synced_at < now() - $2::interval)
			  AND (i.tracker_lease_until IS NULL OR i.tracker_lease_until < now())
			  AND `+connectionStillBound("$6")+`
			ORDER BY i.last_synced_at NULLS FIRST, i.id
			LIMIT $3 FOR UPDATE SKIP LOCKED)
		UPDATE media_issues i SET tracker_lease_until = now() + $4::interval, tracker_lease_token = $5
		FROM batch WHERE i.id = batch.id
		RETURNING `+claimedColumns, b.conn.ID, trackerSyncInterval.String(), trackerSyncBatch, trackerLease.String(), token,
		b.conn.Generation)
	if err != nil {
		w.logger.WarnContext(ctx, "issue tracker sync claim failed", "error", err)
		return
	}
	var batch []claimedIssue
	for rows.Next() {
		c, err := scanClaimed(rows, token)
		if err != nil {
			rows.Close()
			w.logger.WarnContext(ctx, "issue tracker sync scan failed", "error", err)
			return
		}
		c.connGeneration = b.conn.Generation
		batch = append(batch, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		w.logger.WarnContext(ctx, "issue tracker sync claim failed", "error", err)
		return
	}
	if len(batch) == 0 {
		return
	}
	defer func() {
		ids := make([]string, len(batch))
		for i := range batch {
			ids[i] = batch[i].ID
		}
		w.releaseBatch(ctx, ids, token)
	}()
	byExternal := map[string]*claimedIssue{}
	var ids []string
	for i := range batch {
		c := &batch[i]
		if c.trackerNamespace != "" && c.trackerNamespace != b.namespace {
			// Each detach has its own short deadline; none starts once the
			// pass is over, and the rest wait for the next one.
			if ctx.Err() != nil {
				return
			}
			res.Detached++
			_ = w.detach(ctx, c, "The tracker connection now points at a different tracker.")
			continue
		}
		byExternal[c.Tracker.ExternalID] = c
		ids = append(ids, c.Tracker.ExternalID)
	}
	if len(ids) == 0 {
		return
	}
	// Once the batch is claimed, the call gets its whole deadline and its
	// answers their own budget, past the pass's end if need be: otherwise
	// due work that used most of the pass would leave a slow tracker too
	// little time to answer, on every pass. The batch lease covers both.
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), trackerCallTimeout)
	resp, err := b.client.GetIssues(callCtx, &pluginv1.GetTrackerIssuesRequest{Connection: b.wire, ExternalIds: ids})
	cancel()
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncResultBudget)
	defer cancel()
	w.recordSync(recordCtx, b, byExternal, ids, resp, err, res)
}

// recordSync records one sync call's answer for each issue it asked about,
// until ctx (the syncResultBudget) ends; each write also has its own short
// deadline.
func (w *TrackerWorker) recordSync(ctx context.Context, b *boundConnection, byExternal map[string]*claimedIssue, ids []string,
	resp *pluginv1.GetTrackerIssuesResponse, err error, res *TrackerPassResult) {
	inBudget := func() bool { return ctx.Err() == nil }
	if err != nil {
		w.logger.WarnContext(ctx, "issue tracker sync call failed", "connection_id", b.conn.ID, "error", b.text(err.Error(), ""))
		for _, id := range ids {
			if !inBudget() {
				return
			}
			_ = w.write(ctx, byExternal[id], `last_synced_at = now(), last_tracker_error = 'The tracker plugin didn''t respond.'`)
		}
		return
	}
	seen := map[string]bool{}
	for _, state := range resp.GetStates() {
		if !inBudget() {
			return
		}
		c, ok := byExternal[state.GetExternalId()]
		if !ok || seen[state.GetExternalId()] {
			continue
		}
		seen[state.GetExternalId()] = true
		switch state.GetOutcome() {
		case outcomeFound:
			res.Synced++
			if err := w.applyPulled(ctx, c, state.GetStatus()); err != nil {
				w.logger.WarnContext(ctx, "issue tracker status apply failed", "issue_id", c.ID, "error", err)
			}
		case outcomeMissing:
			_ = w.countMissing(ctx, c, res)
		default:
			_ = w.write(ctx, c, `last_synced_at = now(), last_tracker_error = $1`, b.text(state.GetMessage(), "Couldn't read the status from the tracker."))
		}
	}
	// An id the plugin left out counts as an error, as the SDK says.
	for _, id := range ids {
		if !inBudget() {
			return
		}
		if !seen[id] {
			_ = w.write(ctx, byExternal[id], `last_synced_at = now(), last_tracker_error = 'The tracker plugin didn''t return this issue''s status.'`)
		}
	}
}

// applyPulled applies a status read from the tracker. Status is
// edge-triggered: a status equal to the last one seen or set, or to a push
// whose answer was lost, is not a change in the tracker. Nor is one equal to
// an unsettled push a newer one replaced: that push landed late, and Silo's
// status is sent again.
func (w *TrackerWorker) applyPulled(ctx context.Context, c *claimedIssue, remote string) error {
	if remote != StatusOpen && remote != StatusResolved {
		return w.write(ctx, c, `last_synced_at = now()`)
	}
	if remote == c.remoteSeen {
		// A status change still waiting to be sent keeps its error visible.
		return w.write(ctx, c, `last_synced_at = now(), missing_count = 0,
			last_tracker_error = CASE WHEN desired_status_gen > pushed_status_gen THEN last_tracker_error ELSE '' END`)
	}
	if c.attemptedStatus != "" && remote == c.attemptedStatus {
		return w.write(ctx, c, `remote_status_seen = $1, pushed_status_gen = GREATEST(pushed_status_gen, push_attempted_gen),
			push_attempted_status = '', push_attempted_gen = 0, last_synced_at = now(), missing_count = 0, last_tracker_error = '',
			next_tracker_at = CASE WHEN desired_status_gen > GREATEST(pushed_status_gen, push_attempted_gen) THEN now() ELSE NULL END`, remote)
	}
	if c.unsettledStatus != "" && remote == c.unsettledStatus {
		return w.write(ctx, c, `remote_status_seen = $1, desired_status_gen = desired_status_gen + 1, next_tracker_at = now(),
			last_synced_at = now(), missing_count = 0`, remote)
	}
	return w.applyRemote(ctx, c, remote)
}

// applyRemote applies a change made in the tracker. It wins over a status
// change made in Silo that was waiting to be sent; the timeline shows both.
// The Silo status is read under the issue's lock, so a change made in Silo
// during the tracker call is either seen here or waits for this commit.
func (w *TrackerWorker) applyRemote(ctx context.Context, c *claimedIssue, remote string) error {
	tx, err := w.store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The connection is locked before the issue, the order its own edits
	// take: an edit or a pause either committed before this read, and fences
	// the result, or waits for this commit.
	var connID string
	var generation int64
	var enabled bool
	err = tx.QueryRow(ctx, `SELECT c.id, c.generation, c.enabled FROM issue_tracker_connections c
		WHERE c.id = (SELECT tracker_connection_id FROM media_issues WHERE id = $1) FOR SHARE`, c.ID).
		Scan(&connID, &generation, &enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return errFenced
	}
	if err != nil {
		return err
	}
	var token, status string
	var issueConn *string
	err = tx.QueryRow(ctx, `SELECT tracker_lease_token, status, tracker_connection_id FROM media_issues
		WHERE id = $1 FOR UPDATE`, c.ID).Scan(&token, &status, &issueConn)
	if errors.Is(err, pgx.ErrNoRows) {
		return errFenced
	}
	if err != nil {
		return err
	}
	if token != c.token || issueConn == nil || *issueConn != connID || generation != c.connGeneration || !enabled {
		return errFenced
	}
	var to string
	var from []string
	switch {
	case remote == StatusOpen && status != StatusOpen:
		to, from = StatusOpen, []string{StatusResolved, StatusDismissed}
	case remote == StatusResolved && status == StatusOpen:
		to, from = StatusResolved, []string{StatusOpen}
	}
	settle, note := `pushed_status_gen = desired_status_gen, push_attempted_status = '', push_attempted_gen = 0,
		next_tracker_at = NULL`, ""
	if to != "" {
		applied, err := w.applyTrackerStatus(ctx, tx, c.ID, from, to, remote)
		if err != nil {
			return err
		}
		if !applied {
			// Another open issue covers the same problem, so this one stays
			// closed; Silo is the system of record and sends its status back.
			settle = `desired_status_gen = desired_status_gen + 1, next_tracker_at = now()`
			note = "The tracker reopened this issue while another open issue covers the same problem, so Silo kept it closed."
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE media_issues SET `+settle+`, remote_status_seen = $2, last_synced_at = now(),
		missing_count = 0, last_tracker_error = $3, updated_at = now() WHERE id = $1`, c.ID, remote, note); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// applyTrackerStatus applies a tracker's status change in a savepoint, so a
// reopen that collides with another open issue (applied false) leaves tx
// usable.
func (w *TrackerWorker) applyTrackerStatus(ctx context.Context, tx pgx.Tx, id string, from []string, to, remote string) (bool, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = sp.Rollback(ctx) }()
	_, err = w.store.setStatusTx(ctx, sp, statusChange{IssueID: id, From: from, To: to, Actor: AuthorTracker,
		FromTracker: true, RemoteStatus: remote})
	if errors.Is(err, ErrConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, sp.Commit(ctx)
}

// --- request ----------------------------------------------------------------

func (w *TrackerWorker) createRequest(ctx context.Context, b *boundConnection, c *claimedIssue) (*pluginv1.CreateTrackerIssueRequest, error) {
	var name, email, description string
	var position *int64
	var playback *PlaybackContext
	var matchByEmail bool
	// match_by_email is read now, not from the pass's binding, so turning it
	// off stops sharing addresses from the next call on.
	err := w.store.pool.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(p.name, ''), u.username, ''), COALESCE(u.email, ''), r.description, r.position_ms, r.playback_context,
		       COALESCE((SELECT c.match_by_email FROM issue_tracker_connections c WHERE c.id = $2), false)
		FROM media_issue_reports r JOIN users u ON u.id = r.user_id
		LEFT JOIN user_profiles p ON p.user_id = r.user_id AND p.id = r.profile_id
		WHERE r.issue_id = $1 ORDER BY r.created_at, r.id LIMIT 1`, c.ID, b.conn.ID).
		Scan(&name, &email, &description, &position, &playback, &matchByEmail)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("issues: read first report: %w", err)
	}
	reporter := &pluginv1.TrackerReporter{DisplayName: name}
	if matchByEmail && b.info.Descriptor.GetMatchesReportersByEmail() {
		reporter.Email = email
	}
	issue := &pluginv1.TrackerIssue{
		SiloIssueId: c.ID, TargetKind: c.Kind, Title: c.Title, Ids: c.ProviderIDs, EpisodeTitle: c.EpisodeTitle,
		EpisodeIds: c.EpisodeProviderIDs, Numbering: c.Numbering, Category: c.Category,
		Message: composeTrackerMessage(c.Issue, name, description, position, playback), Reporter: reporter,
		CreatedAt: timestamppb.New(c.CreatedAt),
	}
	if c.Year != nil {
		issue.Year = int32Of(*c.Year)
	}
	if c.SeasonNumber != nil {
		issue.SeasonNumber = proto.Int32(int32Of(*c.SeasonNumber))
	}
	if c.EpisodeNumber != nil {
		issue.EpisodeNumber = proto.Int32(int32Of(*c.EpisodeNumber))
	}
	if c.EpisodeAirDate != nil {
		issue.EpisodeAirDate = c.EpisodeAirDate.Format("2006-01-02")
	}
	if c.Version != nil {
		issue.VersionLabel = c.Version.Label()
	}
	return &pluginv1.CreateTrackerIssueRequest{Connection: b.wire, Issue: issue}, nil
}

// text makes a message the plugin wrote fit to store and show: the
// connection's secrets masked (redact), on one line, or fallback when empty.
func (b *boundConnection) text(message, fallback string) string {
	message = strings.Join(strings.Fields(redact(message, b.info, b.conn, b.wire)), " ")
	if message == "" {
		return fallback
	}
	return message
}

// int32Of narrows a catalog number for the wire, clamping what can't fit.
func int32Of(v int) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}
