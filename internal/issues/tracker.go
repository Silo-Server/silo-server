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
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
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
	outcomeHeld        = "held"
	outcomeRetry       = "retry"
	outcomePosted      = "posted"
	outcomeRejected    = "rejected"
	outcomeOK          = "ok"
	outcomeExpired     = "cursor_expired"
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
	// serverID is the deployment's identity, which filing refs derive from.
	serverID func(context.Context) (string, error)
	// passes counts Run calls, so status reads and message reads take turns
	// going first.
	passes atomic.Uint64
}

// NewTrackerWorker creates the worker. serverID answers the deployment's
// identity (serveridentity), which outlives a database restore.
func NewTrackerWorker(trackers *Trackers, serverID func(context.Context) (string, error), logger *slog.Logger) *TrackerWorker {
	if logger == nil {
		logger = slog.Default()
	}
	return &TrackerWorker{store: trackers.store, trackers: trackers, logger: logger, now: time.Now, serverID: serverID}
}

var _ TrackerRunner = (*TrackerWorker)(nil)

// syncedSQL holds for a mirrored issue i whose status is still read back: an
// open one, or one closed in the last 30 days. Older closed issues are
// settled; a reopen in Silo makes one open again, and its pushes are due work
// either way.
const syncedSQL = `(i.tracker_state = 'sent' AND (i.status = 'open' OR i.resolved_at > now() - interval '30 days'))`

// messageDueSQL holds for a filed issue i with comments due for the tracker.
const messageDueSQL = `(i.tracker_state = 'sent' AND i.next_message_at IS NOT NULL AND i.next_message_at <= now())`

// inboundDueSQL holds for a synced issue i whose tracker (connection c)
// relays messages and that is due a read of them ($1 is the sync interval).
const inboundDueSQL = `(c.relays_messages AND ` + syncedSQL + `
	AND (i.messages_synced_at IS NULL OR i.messages_synced_at < now() - $1::interval))`

// trackerDueSQL holds for an issue i (of connection c) whose tracker work is
// due: filing or a status push, a status check, comments to send, or
// messages to read ($1 is the sync interval). HasWork and connectionHasWork
// share it, so the pass never skips a connection with work of any kind.
const trackerDueSQL = `((i.next_tracker_at IS NOT NULL AND i.next_tracker_at <= now())
	OR (` + syncedSQL + ` AND (i.last_synced_at IS NULL OR i.last_synced_at < now() - $1::interval))
	OR ` + messageDueSQL + ` OR ` + inboundDueSQL + `)`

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
		SELECT EXISTS (SELECT 1 FROM media_issues i JOIN issue_tracker_connections c ON c.id = i.tracker_connection_id
			WHERE i.tracker_connection_id = $2 AND `+trackerDueSQL+`)`,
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
	// credentials is credentialsMark, read after wire.
	credentials string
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
	// Status reads and message reads take turns going first: a status read
	// can run past the pass's end (its plugin call outlives the pass), so
	// whichever goes second may get no time, and a slow tracker must not
	// leave its messages unread pass after pass, nor its status.
	reads := []func(context.Context, *boundConnection, *TrackerPassResult){w.runSync, w.runInbound}
	if w.passes.Add(1)%2 == 0 {
		reads[0], reads[1] = reads[1], reads[0]
	}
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
		for _, read := range reads {
			read(ctx, bound, &res)
		}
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
	credentials := w.trackers.credentialsMark(ctx, c)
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
	// Keep the copy intake reads current, as RefreshDeclared does after a
	// plugin update.
	if err := w.trackers.saveDeclared(ctx, c, info); err != nil {
		w.logger.WarnContext(ctx, "issue tracker declared capabilities not saved", "connection_id", c.ID, "error", err)
	}
	return &boundConnection{conn: c, wire: wire, client: client, info: info, namespace: namespace, credentials: credentials}, nil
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
	// filingRef and filingSource are the current filing attempt's
	// idempotency key and the report whose words it sends.
	filingRef    string
	filingSource string
	filingSeq    int
	// rebase is set by a restore: read the tracker's status generation
	// before the next push.
	rebase        bool
	messageCursor string
	// messagesMark is messages_read_mark: the credentials the issue's
	// messages were last read through under.
	messagesMark string
	// notifiedReporters is set once this pass told reporters of a tracker
	// message on the issue.
	notifiedReporters bool
	// statusDue and messageDue say which work made the issue due.
	statusDue  bool
	messageDue bool
}

const claimedColumns = issueColumns + `, i.tracker_namespace, COALESCE(i.tracker_generation, 0), i.remote_status_seen,
	i.desired_status_gen, i.pushed_status_gen, i.push_attempted_status, i.push_attempted_gen,
	CASE WHEN i.push_unsettled_until > now() THEN i.push_unsettled_status ELSE '' END, i.tracker_attempts,
	i.tracker_create_attempted, i.missing_count, i.unsupported_since,
	i.filing_ref, COALESCE(i.filing_source_report_id, ''), i.filing_seq, i.tracker_generation_rebase, i.message_cursor, i.messages_read_mark,
	COALESCE(i.next_tracker_at <= now(), false), ` + messageDueSQL

func scanClaimed(row pgx.Row, token string) (claimedIssue, error) {
	c := claimedIssue{token: token}
	dest, finish := issueDest(&c.Issue)
	dest = append(dest, &c.trackerNamespace, &c.trackerGeneration, &c.remoteSeen, &c.desiredGen, &c.pushedGen,
		&c.attemptedStatus, &c.attemptedGen, &c.unsettledStatus, &c.attempts, &c.createAttempted, &c.missingCount, &c.unsupportedSince,
		&c.filingRef, &c.filingSource, &c.filingSeq, &c.rebase, &c.messageCursor, &c.messagesMark, &c.statusDue, &c.messageDue)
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
			SELECT i.id FROM media_issues i
			WHERE i.tracker_connection_id = $1
			  AND ((i.next_tracker_at IS NOT NULL AND i.next_tracker_at <= now()) OR `+messageDueSQL+`)
			  AND (i.tracker_lease_until IS NULL OR i.tracker_lease_until < now())
			  AND `+connectionStillBound("$4")+`
			  AND NOT (i.id = ANY($5::text[]))
			ORDER BY LEAST(i.next_tracker_at, CASE WHEN i.tracker_state = 'sent' THEN i.next_message_at END), i.id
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
		if err := w.process(ctx, b, c, res); err != nil && !errors.Is(err, errFenced) && !errors.Is(err, errSettlePending) {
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
	if c.statusDue {
		if err := w.statusWork(ctx, b, c, res); err != nil {
			return err
		}
	}
	if c.messageDue && c.Tracker.State == TrackerSent {
		return w.sendComments(ctx, b, c, res)
	}
	return nil
}

// statusWork files, settles or pushes the issue's status: whatever made
// next_tracker_at due.
func (w *TrackerWorker) statusWork(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) error {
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
		if !takesCategory(b.info, c.Category) {
			return w.dropExcluded(ctx, b, c, res)
		}
		return w.file(ctx, b, c, res)
	case TrackerSent:
		if c.rebase {
			// After a restore the tracker may hold newer status changes than
			// this copy: read its generation before pushing.
			return w.pullOne(ctx, b, c, res)
		}
		if c.desiredGen > c.pushedGen {
			return w.push(ctx, b, c, res)
		}
		return w.write(ctx, c, `next_tracker_at = NULL`)
	default:
		return w.write(ctx, c, `next_tracker_at = NULL`)
	}
}

// dropWithdrawnSource keeps a withdrawn report's words from being sent: an
// attempt that would resend them is settled first, and the issue files
// afresh from the report that is first now. done means the settle recorded a
// copy, dropped the issue with its last report, or must be tried again
// later, and there is nothing to file now.
func (w *TrackerWorker) dropWithdrawnSource(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) (done bool, err error) {
	if c.filingSource == "" {
		return false, nil
	}
	exists, err := w.reportExists(ctx, c.filingSource)
	if err != nil || exists {
		return false, err
	}
	if c.createAttempted {
		if done, err := w.settleAttempt(ctx, b, c, res); err != nil || done {
			return true, err
		}
	}
	c.filingRef, c.filingSource = "", ""
	return false, nil
}

// takesCategory reports whether the connection's plugin takes issues in
// category.
func takesCategory(info TrackerInfo, category string) bool {
	categories := info.Descriptor.GetCategories()
	return len(categories) == 0 || slices.Contains(categories, category)
}

// stayInSiloSQL takes an issue the tracker never got off the connection, so
// it stays in Silo and a reopen never files it.
const stayInSiloSQL = `tracker_connection_id = NULL, tracker_state = 'none', next_tracker_at = NULL, next_message_at = NULL,
	tracker_attempts = 0, tracker_create_attempted = false, ` + settledRefSQL + `,
	unsupported_since = NULL, last_tracker_error = ''`

// settledRefSQL drops a filing ref the tracker confirmed left no copy, which
// it may fence, and counts it, so the next attempt's ref (filingRef) is new.
const settledRefSQL = `filing_seq = filing_seq + CASE WHEN filing_ref <> '' THEN 1 ELSE 0 END,
	filing_ref = '', filing_source_report_id = NULL`

// dropExcluded keeps an issue in a category the tracker no longer takes in
// Silo. A create already out may have filed a copy: that is settled first,
// and a copy found is mirrored as usual.
func (w *TrackerWorker) dropExcluded(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) error {
	if c.createAttempted {
		done, err := w.settleAttempt(ctx, b, c, res)
		if err != nil || done {
			return err
		}
	}
	if err := w.write(ctx, c, stayInSiloSQL); err != nil {
		return err
	}
	return cancelQueuedComments(ctx, w.store.pool, `issue_id = $1`, c.ID)
}

// settleAttempt asks the tracker for the copy the current filing attempt
// may have left (FindIssue), for an issue whose attempt can't simply be
// retried. done means there is nothing more to do now: the copy was
// recorded, or the tracker confirmed there is none and the issue went with
// its last report. Otherwise, with a nil error, the tracker confirmed there
// is none and the attempt is cleared, so the next filing starts with a new
// filing_ref. A temporary failure backs off and answers errSettlePending.
func (w *TrackerWorker) settleAttempt(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) (done bool, err error) {
	req, err := w.createRequest(ctx, b, c)
	if err != nil {
		return false, err
	}
	callCtx, cancel := context.WithTimeout(ctx, trackerCallTimeout)
	resp, err := b.client.FindIssue(callCtx, &pluginv1.FindTrackerIssueRequest{Connection: req.GetConnection(), Issue: req.GetIssue()})
	cancel()
	if err != nil {
		return false, settlePending(w.backoff(ctx, c, "The tracker plugin didn't respond.", res))
	}
	switch resp.GetOutcome() {
	case outcomeFound:
		if strings.TrimSpace(resp.GetExternalId()) == "" {
			return false, settlePending(w.backoff(ctx, c, "The tracker plugin didn't return an issue ID.", res))
		}
		return true, w.recordSent(ctx, b, c, resp.GetExternalId(), resp.GetExternalUrl(), resp.GetStatus(), res)
	case outcomeNotFound:
		if err := w.write(ctx, c, `tracker_create_attempted = false, `+settledRefSQL); err != nil {
			return false, err
		}
		c.createAttempted, c.filingRef, c.filingSource, c.filingSeq = false, "", "", c.filingSeq+1
		// An issue whose last report went while the attempt kept it goes
		// now, rather than filing with no report.
		return w.dropOrphan(ctx, c.ID)
	default:
		return false, settlePending(w.backoffTemporary(ctx, b, c, resp, res))
	}
}

// errSettlePending means a settle couldn't finish this pass; the issue is
// backed off.
var errSettlePending = errors.New("issues: tracker settle pending")

// settlePending answers errSettlePending once the backoff is recorded, and
// the backoff's own error otherwise, so a failed write is logged.
func settlePending(backoffErr error) error {
	if backoffErr != nil {
		return backoffErr
	}
	return errSettlePending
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
	if done, err := w.dropWithdrawnSource(ctx, b, c, res); err != nil || done {
		return err
	}
	ref, source := c.filingRef, c.filingSource
	// A create already sent with this ref that got no definite answer may
	// have reached the tracker; one that isn't idempotent mustn't file again.
	unconfirmed := ref != "" && c.createAttempted
	if ref == "" {
		server, err := w.serverID(ctx)
		if err != nil {
			return fmt.Errorf("issues: read the server's identity: %w", err)
		}
		ref = filingRef(server, c.ID, c.filingSeq)
		if source, err = w.firstReport(ctx, c.ID); err != nil {
			return err
		}
		// No report left, and no attempt that may have filed a copy: the
		// issue goes rather than being filed with nobody's words.
		if source == "" {
			return w.dropIfOrphan(ctx, c.ID)
		}
	}
	// The request is built before the attempt is recorded, so a failure
	// building it never marks an attempt that wasn't sent.
	c.filingRef, c.filingSource = ref, source
	req, err := w.createRequest(ctx, b, c)
	if err != nil {
		return err
	}
	req.Issue.FilingUnconfirmed = unconfirmed
	// Fenced on every attempt, retries included, so nothing is filed once the
	// connection was turned off or pointed elsewhere after the claim, or once
	// the report whose words the request carries was withdrawn after they were
	// read. The filing_ref and its report are kept with the attempt, so a
	// retry sends the same create. A first attempt also marks the credentials
	// the tracker's copy starts under (messages_read_mark), so its messages
	// reach reporters only while those are still the connection's.
	if err := w.writeWhere(ctx, c, `$2 = '' OR EXISTS (SELECT 1 FROM media_issue_reports r WHERE r.id = $2)`,
		`tracker_create_attempted = true, filing_ref = $1, filing_source_report_id = NULLIF($2, ''), filing_held = false,
		messages_read_mark = CASE WHEN i.tracker_create_attempted THEN i.messages_read_mark ELSE $3 END`,
		ref, source, b.credentials); err != nil {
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
		// idempotent on filing_ref, kept across retries, so a copy an earlier,
		// unanswered create filed would have come back "found" instead.
		// It filed nothing, so the next try starts a new filing_ref: one the
		// tracker fenced while refusing it never blocks a later filing.
		if err := w.write(ctx, c, `tracker_state = 'unsupported', unsupported_since = $1, next_tracker_at = $2,
			tracker_create_attempted = false, `+settledRefSQL+`,
			tracker_attempts = 0, last_tracker_error = $3`,
			since, next, b.text(resp.GetMessage(), "The tracker doesn't support this title.")); err != nil {
			return err
		}
		return w.dropIfOrphan(ctx, c.ID)
	case outcomeHeld:
		// The tracker can't take it now and the host must not send it again
		// on its own: the issue fails at once for an administrator's Retry.
		// An attempt the plugin says filed nothing, and that resent no
		// unconfirmed one, is settled; an issue whose last report went while
		// it was out then goes, as after "unsupported_target".
		settled := resp.GetNothingFiled() && !unconfirmed
		if err := w.write(ctx, c, `tracker_state = CASE WHEN i.status = 'open' THEN 'failed' ELSE i.tracker_state END,
			next_tracker_at = CASE WHEN i.status = 'open' THEN NULL ELSE now() + interval '1 hour' END,
			tracker_create_attempted = CASE WHEN $2 THEN false ELSE tracker_create_attempted END, filing_held = true,
			last_tracker_error = $1`,
			b.text(resp.GetMessage(), "The tracker can't take this issue now."), settled); err != nil {
			return err
		}
		if res != nil {
			res.Failed++
		}
		if settled {
			return w.dropIfOrphan(ctx, c.ID)
		}
		return nil
	default:
		// The tracker certainly holds nothing from this attempt, so the next
		// create is a plain retry: unless this one resent an unconfirmed
		// create, whose earlier send may still have landed.
		if resp.GetOutcome() == outcomeRetry && resp.GetNothingFiled() && !unconfirmed {
			if err := w.write(ctx, c, `tracker_create_attempted = false`); err != nil {
				return err
			}
			c.createAttempted = false
			// An issue whose last report went while the attempt kept it goes
			// now, as after "unsupported_target", rather than filing with no
			// report.
			if gone, err := w.dropOrphan(ctx, c.ID); err != nil || gone {
				return err
			}
		}
		return w.backoffTemporary(ctx, b, c, resp, res)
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
		return w.backoffTemporary(ctx, b, c, resp, res)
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
	next_tracker_at = CASE WHEN i.status = 'open' THEN now() END, last_tracker_error = '',
	tracker_attempts = 0, tracker_create_attempted = false, ` + settledRefSQL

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
	// One transaction records the filing and schedules the comments queued
	// while the issue waited to be filed, so neither is left half done. The
	// create carried the source report's words, so that report's queued copy
	// (a joining report that became first) isn't sent again.
	if err := w.inLockedTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		if c.filingSource != "" {
			if err := cancelQueuedComments(ctx, tx, `issue_id = $1 AND report_id = $2`, c.ID, c.filingSource); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE media_issues i SET tracker_state = 'sent', external_id = $1, external_url = $2,
			remote_status_seen = 'open', tracker_namespace = $3, tracker_generation = $4, tracker_attempts = 0,
			tracker_create_attempted = false, unsupported_since = NULL, missing_count = 0,
			last_tracker_error = '', last_synced_at = now(), updated_at = now(),
			next_tracker_at = CASE WHEN desired_status_gen > pushed_status_gen THEN now() ELSE NULL END,
			next_message_at = `+nextMessageSQL+`
			WHERE i.id = $5`, externalID, externalURL, b.namespace, b.conn.Generation, c.ID); err != nil {
			return fmt.Errorf("issues: record filed issue: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	c.remoteSeen = StatusOpen
	if status != "" && status != StatusOpen {
		return w.applyRemote(ctx, c, status)
	}
	return nil
}

// backoff schedules a retry. A create gives up after trackerMaxAttempts and
// fails the issue for an admin to forward again; a status change for a filed
// issue keeps retrying, at most hourly, so Silo and the tracker never stay
// apart quietly. res may be nil.
func (w *TrackerWorker) backoff(ctx context.Context, c *claimedIssue, message string, res *TrackerPassResult) error {
	return w.backoffAfter(ctx, c, message, res, 0)
}

// retryAfterAnswer is a plugin answer that may ask for a pause before the
// next try.
type retryAfterAnswer interface {
	GetMessage() string
	GetRetryAfterSeconds() int32
}

// retryAfter is the pause the tracker asked for, or zero.
func retryAfter(resp retryAfterAnswer) time.Duration {
	return time.Duration(resp.GetRetryAfterSeconds()) * time.Second
}

// backoffTemporary backs off after the tracker answered with a temporary
// error, showing its message and waiting at least as long as it asked.
func (w *TrackerWorker) backoffTemporary(ctx context.Context, b *boundConnection, c *claimedIssue, resp retryAfterAnswer, res *TrackerPassResult) error {
	return w.backoffAfter(ctx, c, b.text(resp.GetMessage(), "The tracker returned a temporary error."), res, retryAfter(resp))
}

// backoffAfter is backoff waiting at least minDelay, which a tracker that
// asked for a pause (Retry-After) sets.
func (w *TrackerWorker) backoffAfter(ctx context.Context, c *claimedIssue, message string, res *TrackerPassResult, minDelay time.Duration) error {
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
			next_tracker_at = CASE WHEN i.status = 'open' THEN NULL ELSE now() + $3::interval END`,
			attempts, message, max(time.Hour, min(minDelay, 24*time.Hour)).String())
	}
	delay := time.Hour
	if attempts < 5 {
		delay = 5 * time.Minute << (attempts - 1)
	}
	delay = max(delay, min(minDelay, 24*time.Hour))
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
	_, err := w.dropOrphan(ctx, id)
	return err
}

// dropOrphan is dropIfOrphan, also saying whether the issue went.
func (w *TrackerWorker) dropOrphan(ctx context.Context, id string) (bool, error) {
	tx, err := w.store.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM media_issues WHERE id = $1 FOR UPDATE`, id); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM media_issues i WHERE i.id = $1
		AND i.external_id = '' AND NOT i.tracker_create_attempted
		AND NOT EXISTS (SELECT 1 FROM media_issue_reports r WHERE r.issue_id = i.id)`, id)
	if err != nil {
		return false, fmt.Errorf("issues: drop orphan issue: %w", err)
	}
	return tag.RowsAffected() > 0, tx.Commit(ctx)
}

func (w *TrackerWorker) detach(ctx context.Context, c *claimedIssue, reason string) error {
	return w.write(ctx, c, `tracker_state = 'detached', next_tracker_at = NULL, last_tracker_error = $1`, reason)
}

// write applies a fenced update to a claimed issue. It changes nothing, and
// answers errFenced, once another worker holds the issue or the connection
// changed generation; a caller about to call the plugin stops there.
func (w *TrackerWorker) write(ctx context.Context, c *claimedIssue, set string, args ...any) error {
	return w.writeWhere(ctx, c, "true", set, args...)
}

// writeWhere is write that also requires cond, which may use args.
func (w *TrackerWorker) writeWhere(ctx context.Context, c *claimedIssue, cond, set string, args ...any) error {
	n := len(args)
	query := `UPDATE media_issues i SET ` + set + `, updated_at = now()
		WHERE i.id = $` + strconv.Itoa(n+1) + ` AND i.tracker_lease_token = $` + strconv.Itoa(n+2) + `
		  AND EXISTS (SELECT 1 FROM issue_tracker_connections tc
		              WHERE tc.id = i.tracker_connection_id AND tc.enabled AND tc.generation = $` + strconv.Itoa(n+3) + `)
		  AND (` + cond + `)`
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
		WHERE r.issue_id = $1 AND ($3 = '' OR r.id = $3) ORDER BY r.created_at, r.id LIMIT 1`, c.ID, b.conn.ID, c.filingSource).
		Scan(&name, &email, &description, &position, &playback, &matchByEmail)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("issues: read first report: %w", err)
	}
	reporter := &pluginv1.TrackerReporter{DisplayName: name}
	if matchByEmail && b.info.Descriptor.GetMatchesReportersByEmail() {
		reporter.Email = email
	}
	version, err := w.store.withLibrary(ctx, c.Version)
	if err != nil {
		return nil, err
	}
	issue := &pluginv1.TrackerIssue{
		SiloIssueId: c.ID, TargetKind: c.Kind, Title: c.Title, Ids: c.ProviderIDs, EpisodeTitle: c.EpisodeTitle,
		EpisodeIds: c.EpisodeProviderIDs, Numbering: c.Numbering, Category: c.Category,
		Message: composeTrackerMessage(c.Issue, name, description, position, playback), Reporter: reporter,
		CreatedAt: timestamppb.New(c.CreatedAt), FilingRef: c.filingRef, Version: version.trackerVersion(),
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

// reportExists reports whether a report is still on its issue.
func (w *TrackerWorker) reportExists(ctx context.Context, reportID string) (bool, error) {
	var ok bool
	if err := w.store.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_issue_reports WHERE id = $1)`, reportID).Scan(&ok); err != nil {
		return false, fmt.Errorf("issues: check report: %w", err)
	}
	return ok, nil
}

// firstReport is the issue's earliest report, or "" when none is left.
func (w *TrackerWorker) firstReport(ctx context.Context, issueID string) (string, error) {
	var id string
	err := w.store.pool.QueryRow(ctx, `SELECT id FROM media_issue_reports WHERE issue_id = $1 ORDER BY created_at, id LIMIT 1`,
		issueID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("issues: read first report: %w", err)
	}
	return id, nil
}
