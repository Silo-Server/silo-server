package issues

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/pluginsettings"
)

// Messages relayed with a tracker that declares relays_messages: comments
// administrators chose to share go out in order, and the tracker's messages
// come back onto the issue's timeline.

const (
	// maxCommentsPerClaim bounds the comments one claim sends, so one issue
	// with a backlog can't hold the pass.
	maxCommentsPerClaim = 10
	// maxCommentAttempts is how many times a comment is tried before it is
	// shown as unconfirmed and the ones after it go on.
	maxCommentAttempts = 8
	// Reading messages: pages per issue a pass, messages a page, issues a
	// pass.
	maxInboundPages = 3
	inboundPageSize = 50
	inboundBatch    = 20
	// maxTrackerMessages bounds the tracker's messages written to one issue's
	// timeline; the rest are recorded as read and not shown.
	maxTrackerMessages = 200
	// maxInboundRecords bounds the messages recorded as read for one issue,
	// shown or not; at the limit Silo stops reading the issue's messages.
	maxInboundRecords = 1000
	// maxExternalRefLen bounds ids and cursors a plugin hands back to be
	// stored.
	maxExternalRefLen = 512
)

// Outbox states of a comment queued for the tracker.
const (
	OutboxPending  = "pending"
	OutboxSent     = "sent"
	OutboxFailed   = "failed"
	OutboxCanceled = "canceled"
)

// queueForTracker queues a timeline comment (activityID) or a joining
// report (reportID) for the issue's tracker, in the source's transaction,
// when the issue mirrors to a connection that shares comments and whose
// plugin relays them, and, when onlyConn is set, that connection is onlyConn.
// The row holds no text: it is read from the source when sent, and goes with
// the source. The connection row is key-share locked, skipping one a save
// holds, so a save that turns sharing off either sees the row and cancels it
// or keeps the comment in Silo; waiting instead could deadlock with the
// save's own issue updates. A reporter's words (sharedBy, their account) are
// also counted against the account's daily writes for good (recordShare). It
// reports whether a row was queued.
func (s *Store) queueForTracker(ctx context.Context, tx pgx.Tx, issueID, activityID, reportID, onlyConn string, sharedBy int) (bool, error) {
	var activity, report any
	if activityID != "" {
		activity = activityID
	}
	if reportID != "" {
		report = reportID
	}
	tag, err := tx.Exec(ctx, `
		WITH target AS (
			SELECT i.id, i.tracker_connection_id, i.tracker_namespace, i.tracker_state
			FROM media_issues i JOIN issue_tracker_connections c ON c.id = i.tracker_connection_id
			WHERE i.id = $1 AND c.relay_comments AND c.relays_messages
			  AND i.tracker_state IN ('pending', 'sent', 'unsupported', 'failed')
			  AND ($5 = '' OR i.tracker_connection_id = $5)
			FOR KEY SHARE OF c SKIP LOCKED),
		bumped AS (
			UPDATE media_issues m SET message_seq = m.message_seq + 1,
				next_message_at = CASE WHEN target.tracker_state = 'sent' THEN now() ELSE m.next_message_at END
			FROM target WHERE m.id = target.id
			RETURNING m.message_seq)
		INSERT INTO media_issue_tracker_outbox (id, issue_id, seq, activity_id, report_id, connection_id, tracker_namespace)
		SELECT $2, target.id, bumped.message_seq, $3, $4, target.tracker_connection_id, target.tracker_namespace
		FROM target, bumped`, issueID, randomRef(), activity, report, onlyConn)
	if err != nil {
		return false, fmt.Errorf("issues: queue comment for tracker: %w", err)
	}
	queued := tag.RowsAffected() > 0
	if queued && sharedBy != 0 {
		if err := recordShare(ctx, tx, sharedBy, activityID); err != nil {
			return false, err
		}
	}
	return queued, nil
}

// recordShare counts a reporter's words queued for a tracker against their
// account's daily writes (checkDailyWrites). Withdrawing the report doesn't
// undo it: once sent, the words can't be taken back from the tracker. A
// shared comment's id is kept so it isn't counted twice while it exists.
// The account's rows older than a day count no more and are pruned here.
func recordShare(ctx context.Context, tx pgx.Tx, userID int, activityID string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM media_issue_tracker_shares WHERE user_id = $1 AND shared_at <= now() - interval '1 day'`,
		userID); err != nil {
		return fmt.Errorf("issues: prune tracker shares: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media_issue_tracker_shares (user_id, activity_id) VALUES ($1, NULLIF($2, ''))`,
		userID, activityID); err != nil {
		return fmt.Errorf("issues: record tracker share: %w", err)
	}
	return nil
}

// queuedComment is a comment waiting for the tracker, read with its source
// and whether the issue's connection still shares comments.
type queuedComment struct {
	id        string
	seq       int64
	namespace string
	attempts  int
	due       bool
	body      string
	role      string
	author    string
	createdAt time.Time
	shared    bool
}

// sendComments posts the issue's queued comments in order. A comment that
// fails temporarily holds the ones after it until it is retried, so the
// tracker sees them in order; after maxCommentAttempts it is shown as
// unconfirmed and the rest go on. Each comment is read just before it is
// sent, with the sharing switch, so one withdrawn or unshared while an
// earlier one was being sent stays in Silo.
func (w *TrackerWorker) sendComments(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) error {
	if !b.info.Descriptor.GetRelaysMessages() {
		// The plugin no longer relays: what was queued stays in Silo.
		if err := cancelQueuedComments(ctx, w.store.pool, `issue_id = $1`, c.ID); err != nil {
			return err
		}
		return w.rescheduleComments(ctx, c)
	}
queue:
	for range maxCommentsPerClaim {
		if ctx.Err() != nil {
			break
		}
		q, ok, err := w.nextComment(ctx, c.ID, b.conn.ID, b.conn.Generation)
		if err != nil {
			return err
		}
		if !ok || !q.due {
			break
		}
		if !q.shared {
			// Sharing stopped: what was queued stays in Silo.
			if err := cancelQueuedComments(ctx, w.store.pool, `issue_id = $1`, c.ID); err != nil {
				return err
			}
			break
		}
		// A comment queued for another tracker, or whose words are gone,
		// stays in Silo.
		if q.namespace != b.namespace || strings.TrimSpace(q.body) == "" {
			if err := w.writeComment(ctx, c, q.id, `state = 'canceled'`); err != nil {
				return err
			}
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, trackerCallTimeout)
		resp, err := b.client.PostMessage(callCtx, &pluginv1.PostTrackerMessageRequest{
			Connection: b.wire, ExternalId: c.Tracker.ExternalID,
			Message: &pluginv1.TrackerMessage{
				SiloMessageId: q.id, Seq: q.seq, AuthorRole: q.role, AuthorDisplayName: q.author,
				Body: q.body, CreatedAt: timestamppb.New(q.createdAt),
			},
		})
		cancel()
		outcome, message, wait := outcomeRetry, "The tracker plugin didn't respond.", time.Duration(0)
		if err == nil {
			outcome, message = resp.GetOutcome(), b.text(resp.GetMessage(), "The tracker returned a temporary error.")
			wait = retryAfter(resp)
		}
		switch outcome {
		case outcomePosted, outcomeFound:
			externalID := resp.GetExternalMessageId()
			if !storableRef(externalID, b) {
				externalID = ""
			}
			if err := w.writeComment(ctx, c, q.id, `state = 'sent', external_message_id = $1, last_error = ''`, externalID); err != nil {
				return err
			}
		case outcomeMissing:
			return w.countMissing(ctx, c, res)
		case outcomeRejected:
			if err := w.writeComment(ctx, c, q.id, `state = 'failed', last_error = $1`,
				b.text(resp.GetMessage(), "The tracker refused this comment.")); err != nil {
				return err
			}
		default:
			attempts := q.attempts + 1
			if attempts >= maxCommentAttempts {
				if err := w.writeComment(ctx, c, q.id, `state = 'failed', attempts = $1, last_error = $2`,
					attempts, "Silo couldn't confirm the tracker got this comment."); err != nil {
					return err
				}
				continue
			}
			delay := max(time.Minute<<min(attempts-1, 6), min(wait, 24*time.Hour))
			if err := w.writeComment(ctx, c, q.id, `attempts = $1, next_at = now() + $2::interval, last_error = $3`,
				attempts, delay.String(), message); err != nil {
				return err
			}
			// The comments after it wait, so the tracker sees them in order.
			break queue
		}
	}
	return w.rescheduleComments(ctx, c)
}

// nextComment reads the issue's first queued comment, with the words of its
// source as they are now and whether connection connID shares comments. It
// finds none once the connection was turned off or changed generation since
// the pass bound it: what is queued waits, as it would for a paused
// connection.
func (w *TrackerWorker) nextComment(ctx context.Context, issueID, connID string, generation int64) (queuedComment, bool, error) {
	var q queuedComment
	err := w.store.pool.QueryRow(ctx, `
		SELECT o.id, o.seq, o.tracker_namespace, o.attempts, o.next_at <= now(),
		       COALESCE(a.body, r.description, ''),
		       CASE WHEN a.author_kind = 'admin' THEN 'admin' ELSE 'reporter' END,
		       COALESCE(NULLIF(p.name, ''), u.username, ''),
		       COALESCE(a.created_at, r.created_at, o.created_at),
		       COALESCE((SELECT tc.relay_comments FROM issue_tracker_connections tc WHERE tc.id = $2), false)
		FROM media_issue_tracker_outbox o
		LEFT JOIN media_issue_activity a ON a.id = o.activity_id
		LEFT JOIN media_issue_reports r ON r.id = o.report_id
		LEFT JOIN users u ON u.id = COALESCE(a.author_user_id, r.user_id)
		LEFT JOIN user_profiles p ON p.user_id = u.id AND p.id = COALESCE(a.author_profile_id, r.profile_id)
		WHERE o.issue_id = $1 AND o.state = 'pending'
		  AND EXISTS (SELECT 1 FROM issue_tracker_connections tc WHERE tc.id = $2 AND tc.enabled AND tc.generation = $3)
		ORDER BY o.seq LIMIT 1`, issueID, connID, generation).
		Scan(&q.id, &q.seq, &q.namespace, &q.attempts, &q.due, &q.body, &q.role, &q.author, &q.createdAt, &q.shared)
	if errors.Is(err, pgx.ErrNoRows) {
		return queuedComment{}, false, nil
	}
	if err != nil {
		return queuedComment{}, false, fmt.Errorf("issues: read queued comment: %w", err)
	}
	return q, true, nil
}

// nextMessageSQL is when issue i's first queued comment is due, which holds
// the ones after it; NULL when none is queued. Read it under inLockedTx, so
// it sees a comment queued by a transaction that held the issue's lock.
const nextMessageSQL = `(SELECT o.next_at FROM media_issue_tracker_outbox o
	WHERE o.issue_id = i.id AND o.state = 'pending' ORDER BY o.seq LIMIT 1)`

// rescheduleComments makes the issue due when its first queued comment is.
func (w *TrackerWorker) rescheduleComments(ctx context.Context, c *claimedIssue) error {
	return w.inLockedTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE media_issues i SET updated_at = now(), next_message_at = `+nextMessageSQL+`
			WHERE i.id = $1`, c.ID); err != nil {
			return fmt.Errorf("issues: reschedule queued comments: %w", err)
		}
		return nil
	})
}

// inLockedTx runs fn in one transaction that first locks the claimed issue,
// fenced as write is: what fn writes commits together or not at all. The
// lock is its own statement, so fn's statements see what was committed by a
// transaction that held the lock before; a single statement that waited for
// the lock would read with a snapshot from before that commit. Like write,
// it outlives a pass that ran out of time, briefly.
func (w *TrackerWorker) inLockedTx(ctx context.Context, c *claimedIssue, fn func(context.Context, pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	tx, err := w.store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockClaimed(ctx, tx, c); err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// writeComment updates a queued comment while this worker still holds its
// issue.
func (w *TrackerWorker) writeComment(ctx context.Context, c *claimedIssue, id, set string, args ...any) error {
	n := len(args)
	query := fmt.Sprintf(`UPDATE media_issue_tracker_outbox o SET %s, updated_at = now()
		FROM media_issues i WHERE o.id = $%d AND i.id = o.issue_id AND i.tracker_lease_token = $%d`, set, n+1, n+2)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	tag, err := w.store.pool.Exec(ctx, query, append(args, id, c.token)...)
	if err != nil {
		return fmt.Errorf("issues: write queued comment: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errFenced
	}
	return nil
}

// runInbound reads the tracker's messages on synced issues in rotation, the
// longest unread first.
func (w *TrackerWorker) runInbound(ctx context.Context, b *boundConnection, res *TrackerPassResult) {
	if ctx.Err() != nil || !b.info.Descriptor.GetRelaysMessages() {
		return
	}
	token := newLeaseToken()
	rows, err := w.store.pool.Query(ctx, `
		WITH batch AS (
			SELECT i.id FROM media_issues i
			WHERE i.tracker_connection_id = $1 AND `+syncedSQL+`
			  AND (i.messages_synced_at IS NULL OR i.messages_synced_at < now() - $2::interval)
			  AND (i.tracker_lease_until IS NULL OR i.tracker_lease_until < now())
			  AND `+connectionStillBound("$6")+`
			ORDER BY i.messages_synced_at NULLS FIRST, i.id
			LIMIT $3 FOR UPDATE SKIP LOCKED)
		UPDATE media_issues i SET tracker_lease_until = now() + $4::interval, tracker_lease_token = $5
		FROM batch WHERE i.id = batch.id
		RETURNING `+claimedColumns, b.conn.ID, trackerSyncInterval.String(), inboundBatch, trackerLease.String(), token,
		b.conn.Generation)
	if err != nil {
		w.logger.WarnContext(ctx, "issue tracker message claim failed", "error", err)
		return
	}
	var batch []claimedIssue
	for rows.Next() {
		c, err := scanClaimed(rows, token)
		if err != nil {
			rows.Close()
			w.logger.WarnContext(ctx, "issue tracker message scan failed", "error", err)
			return
		}
		c.connGeneration = b.conn.Generation
		batch = append(batch, c)
	}
	rows.Close()
	if rows.Err() != nil || len(batch) == 0 {
		return
	}
	defer func() {
		ids := make([]string, len(batch))
		for i := range batch {
			ids[i] = batch[i].ID
		}
		w.releaseBatch(ctx, ids, token)
	}()
	for i := range batch {
		c := &batch[i]
		if ctx.Err() != nil {
			return
		}
		// An issue filed under another namespace detaches through its own
		// work; its old tracker's messages aren't read from the new one.
		if c.trackerNamespace != b.namespace {
			continue
		}
		w.readMessages(ctx, b, c, res)
	}
}

// readMessages reads up to maxInboundPages pages of the issue's messages
// after its cursor and writes them to its timeline. An issue that already
// recorded maxInboundRecords messages isn't read again.
func (w *TrackerWorker) readMessages(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) {
	var recorded int
	if err := w.store.pool.QueryRow(ctx, `SELECT count(*) FROM media_issue_tracker_inbound WHERE issue_id = $1`,
		c.ID).Scan(&recorded); err != nil {
		w.logger.WarnContext(ctx, "issue tracker messages not counted", "issue_id", c.ID, "error", err)
		return
	}
	if recorded >= maxInboundRecords {
		_ = w.write(ctx, c, `messages_synced_at = now()`)
		return
	}
	cursor := c.messageCursor
	for page := 0; page < maxInboundPages && ctx.Err() == nil; page++ {
		callCtx, cancel := context.WithTimeout(ctx, trackerCallTimeout)
		resp, err := b.client.GetMessages(callCtx, &pluginv1.GetTrackerMessagesRequest{
			Connection: b.wire, ExternalId: c.Tracker.ExternalID, Cursor: cursor, Limit: inboundPageSize,
		})
		cancel()
		if err != nil {
			_ = w.write(ctx, c, `messages_synced_at = now(), last_tracker_error = $1`, "The tracker plugin didn't return the issue's messages.")
			return
		}
		switch resp.GetOutcome() {
		case outcomeOK:
			next := resp.GetNextCursor()
			if !storableRef(next, b) {
				_ = w.write(ctx, c, `messages_synced_at = now(), last_tracker_error = $1`, "The tracker plugin returned a message cursor Silo can't keep.")
				return
			}
			msgs := resp.GetMessages()
			last := len(msgs) < inboundPageSize || next == "" || next == cursor
			full, err := w.recordInbound(ctx, b, c, msgs, next, last)
			if err != nil {
				if !errors.Is(err, errFenced) {
					w.logger.WarnContext(ctx, "issue tracker messages not recorded", "issue_id", c.ID, "error", err)
				}
				return
			}
			if full || last {
				return
			}
			cursor = next
		case outcomeExpired:
			resume := resp.GetResumeCursor()
			if !storableRef(resume, b) {
				resume = ""
			}
			// The messages between the cursor and the oldest the tracker
			// keeps are lost; administrators are told.
			if err := w.write(ctx, c, `message_cursor = $1, last_tracker_error = $2`, resume,
				"Some of the tracker's messages expired before Silo read them."); err != nil {
				return
			}
			cursor = resume
		case outcomeMissing:
			_ = w.countMissing(ctx, c, res)
			return
		default:
			_ = w.write(ctx, c, `messages_synced_at = now()`)
			return
		}
	}
	// Pages left for the next pass: read again soon rather than after the
	// interval.
	_ = w.write(ctx, c, `messages_synced_at = now() - $1::interval`, trackerSyncInterval.String())
}

// recordInbound writes a page of the tracker's messages to the issue's
// timeline and moves its cursor, in one transaction fenced on the issue's
// lease and its connection: a message is written once, its notice queued
// with it, and the cursor never passes a message that wasn't written. Once
// the issue has recorded maxInboundRecords messages it records no more,
// leaves the cursor, tells administrators, and reports the issue full.
//
// Messages read after the connection's settings changed, until the page that
// reads through them (last), are for administrators only: they may quote a
// credential the connection no longer has, which the mask doesn't know.
func (w *TrackerWorker) recordInbound(ctx context.Context, b *boundConnection, c *claimedIssue, msgs []*pluginv1.TrackerInboundMessage, next string, last bool) (bool, error) {
	tx, err := w.store.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	locked, err := lockClaimed(ctx, tx, c)
	if err != nil {
		return false, err
	}
	var recorded, shown int
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE activity_id IS NOT NULL)
		FROM media_issue_tracker_inbound WHERE issue_id = $1`, c.ID).Scan(&recorded, &shown); err != nil {
		return false, fmt.Errorf("issues: count tracker messages: %w", err)
	}
	wrote, capped := false, false
	readThrough := c.messagesMark == b.credentials // read through under the credentials the mask knows
	for _, m := range msgs {
		externalID := strings.TrimSpace(m.GetExternalMessageId())
		if externalID == "" || !storableRef(externalID, b) {
			continue
		}
		if recorded >= maxInboundRecords {
			break
		}
		tag, err := tx.Exec(ctx, `INSERT INTO media_issue_tracker_inbound (issue_id, external_message_id) VALUES ($1, $2)
			ON CONFLICT DO NOTHING`, c.ID, externalID)
		if err != nil {
			return false, fmt.Errorf("issues: record tracker message: %w", err)
		}
		if tag.RowsAffected() == 0 {
			continue // read before
		}
		recorded++
		// A comment Silo sent comes back as an echo. Its id alone marks it:
		// the comment's queue row is gone once its source was withdrawn, and
		// its words must not come back as the tracker's.
		if m.GetSiloMessageId() != "" {
			continue
		}
		body, kept := b.shownText(m.GetBody())
		if body == "" {
			continue
		}
		if shown >= maxTrackerMessages {
			capped = true
			continue
		}
		audience := AudienceAdmins
		if kept && locked.showMessages && m.GetReporterVisible() && readThrough {
			audience = AudienceReporters
		}
		// One notice per issue a pass, however many messages the tracker
		// sent: each notice goes to every reporter on the issue.
		notify := audience == AudienceReporters && !c.notifiedReporters
		act, err := w.store.insertActivity(ctx, tx, Activity{
			IssueID: c.ID, Kind: ActivityComment, Audience: audience, AuthorKind: AuthorTracker, AuthorName: locked.name, Body: body,
		}, notify)
		if err != nil {
			return false, err
		}
		if notify {
			c.notifiedReporters = true
		}
		if _, err := tx.Exec(ctx, `UPDATE media_issue_tracker_inbound SET activity_id = $3 WHERE issue_id = $1 AND external_message_id = $2`,
			c.ID, externalID, act.ID); err != nil {
			return false, err
		}
		shown++
		wrote = true
	}
	full := recorded >= maxInboundRecords
	note := ""
	switch {
	case full:
		note = fmt.Sprintf("Silo stopped reading the tracker's messages after %d.", maxInboundRecords)
		next = "" // the messages after the last one recorded stay unread
	case capped:
		note = fmt.Sprintf("The tracker sent more than %d messages; Silo shows the first %d.", maxTrackerMessages, maxTrackerMessages)
	}
	if _, err := tx.Exec(ctx, `UPDATE media_issues SET message_cursor = CASE WHEN $2 <> '' THEN $2 ELSE message_cursor END,
		messages_synced_at = now(), last_tracker_error = CASE WHEN $4 <> '' THEN $4 ELSE last_tracker_error END,
		messages_read_mark = CASE WHEN $5 THEN $6 ELSE messages_read_mark END,
		revision = revision + CASE WHEN $3 THEN 1 ELSE 0 END, updated_at = now() WHERE id = $1`,
		c.ID, next, wrote, note, last && !full, b.credentials); err != nil {
		return false, fmt.Errorf("issues: move message cursor: %w", err)
	}
	return full, tx.Commit(ctx)
}

// recordNote adds the tracker's note on the issue to its administrator
// timeline when it differs from the last one seen, in one transaction fenced
// on the issue's lease and its connection. Reporters never see it. An empty
// note leaves the last one in place, so the same note coming back after one
// in between is shown again only if it changed.
func (w *TrackerWorker) recordNote(ctx context.Context, b *boundConnection, c *claimedIssue, note string) error {
	body, _ := b.shownText(note)
	if body == "" {
		return nil
	}
	tx, err := w.store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	locked, err := lockClaimed(ctx, tx, c)
	if err != nil {
		return err
	}
	if body == locked.note {
		return nil
	}
	if _, err := w.store.insertActivity(ctx, tx, Activity{
		IssueID: c.ID, Kind: ActivityComment, Audience: AudienceAdmins, AuthorKind: AuthorTracker, AuthorName: locked.name, Body: body,
	}, false); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE media_issues SET tracker_note = $2, revision = revision + 1, updated_at = now() WHERE id = $1`,
		c.ID, body); err != nil {
		return fmt.Errorf("issues: record tracker note: %w", err)
	}
	return tx.Commit(ctx)
}

// lockedIssue is what a tracker's timeline write reads from a claimed issue
// and its connection.
type lockedIssue struct {
	name         string // the connection's name, shown as the author
	showMessages bool   // reporters may see the tracker's messages to them
	note         string // the last note recorded
}

// lockClaimed locks a claimed issue in tx while this worker still holds its
// lease and its connection is on and unchanged; otherwise errFenced.
func lockClaimed(ctx context.Context, tx pgx.Tx, c *claimedIssue) (lockedIssue, error) {
	var l lockedIssue
	err := tx.QueryRow(ctx, `
		SELECT tc.name, tc.show_tracker_messages, i.tracker_note
		FROM media_issues i JOIN issue_tracker_connections tc ON tc.id = i.tracker_connection_id
		WHERE i.id = $1 AND i.tracker_lease_token = $2 AND tc.enabled AND tc.generation = $3
		FOR UPDATE OF i`, c.ID, c.token, c.connGeneration).Scan(&l.name, &l.showMessages, &l.note)
	if errors.Is(err, pgx.ErrNoRows) {
		return lockedIssue{}, errFenced
	}
	return l, err
}

// withheldMessage stands in for a tracker's text that still carries one of
// the connection's credentials after masking, written in an encoding the
// mask doesn't match.
const withheldMessage = "Silo didn't keep this tracker message because it contained one of this connection's credentials."

// shownText makes a tracker's message or note fit to store and show: the
// connection's secrets masked, control characters dropped, at most
// MaxTextRunes runes, line breaks kept (unlike text). It fails closed: text
// that still carries one of the connection's secrets after masking is
// replaced by withheldMessage, and kept is false.
func (b *boundConnection) shownText(message string) (text string, kept bool) {
	text = strings.TrimSpace(pluginsettings.RedactTextLimit(message, MaxTextRunes, &b.info.Fields, b.conn.settings, sentKey(b.wire)))
	if text != "" && carriesSecret(text, b.info, b.conn, b.wire) {
		return withheldMessage, false
	}
	return text, true
}

// storableRef reports whether an id or cursor a plugin returned may be
// stored and sent back: bounded, without NUL, and carrying none of the
// connection's secrets. An empty one is storable.
func storableRef(ref string, b *boundConnection) bool {
	return len(ref) <= maxExternalRefLen && !strings.ContainsRune(ref, 0) &&
		(ref == "" || !carriesSecret(ref, b.info, b.conn, b.wire))
}
