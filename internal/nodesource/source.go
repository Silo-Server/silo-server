package nodesource

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// openTimeout bounds one call to the core's open endpoint.
const openTimeout = 10 * time.Second

// Renewal retry pacing for a transient failure. Retries go on until the
// current grant expires.
const (
	renewRetryInitial = time.Second
	renewRetryMax     = time.Minute
)

var (
	// ErrNoGrant is a job that carries no source grant.
	ErrNoGrant = errors.New("nodesource: job carries no source grant")
	// ErrMountMismatch is a source whose file on this node's mount is
	// missing, not a regular file, or not the size the core approved: the node
	// does not see the library as the core does. See MountMismatchError.
	ErrMountMismatch = errors.New("nodesource: this node's mount does not show the source the core approved")
	// ErrMountUnresponsive is a source this node could not check because its
	// mount is not answering: the open did not return within
	// localCheckTimeout, or earlier opens that have not returned leave no
	// room for another (fspath.ErrOpensBusy). A hung network mount does this,
	// and so does macOS while it asks someone whether the node may read a
	// network volume. It says nothing about the file, and it is not an
	// ErrMountMismatch: the job runs elsewhere for now, and the node takes the
	// file again once its mount answers.
	ErrMountUnresponsive = errors.New("nodesource: this node's mount is not answering")
	// ErrClosed is a source its holder closed.
	ErrClosed = errors.New("nodesource: source closed")
	// ErrOpenerClosed is an opener that has shut down.
	ErrOpenerClosed = errors.New("nodesource: opener closed")
	// errMalformedAnswer is an open answer that does not describe a source.
	errMalformedAnswer = errors.New("nodesource: malformed open answer")
)

// OpenFunc exchanges a grant at the core's sources/open route, signed as the
// node. A refusal is a *StatusError; any other error is retried like no
// answer. nodecontrol.Client.OpenSource is the node's.
type OpenFunc func(ctx context.Context, grant string) (*OpenResponse, error)

// ReadRequest is one ranged read of a source's bytes from the core's
// PathSources route: bytes [Offset, Offset+Length) of the revision ETag
// names, under Grant.
type ReadRequest struct {
	Grant  string
	ETag   string
	Offset int64
	Length int64
}

// FetchFunc sends one ReadRequest to the core, signed as the node, with the
// grant in HeaderSourceGrant, the range, If-Match on the ETag and
// Accept-Encoding identity, through a client that uses no proxy, asks for no
// compression and follows no redirect. It returns the core's answer
// whatever its status; the caller checks it and closes the body.
// nodecontrol.Client.ReadSource is the node's.
type FetchFunc func(ctx context.Context, req ReadRequest) (*http.Response, error)

// Source is one job's approved input. It renews its grant every
// RenewInterval until it is closed or the core withdraws it; either ends its
// Context, and Err says why.
type Source interface {
	// Input is what FFmpeg opens: with local access the approved,
	// fspath-encoded catalog path where the node's path mappings place it;
	// with core access the source's loopback relay URL, which internal/fspath
	// answers for (fspath.IsRelayed).
	Input() string
	// Identity is the source revision's entity tag (Revision.ETag). It names
	// the source in logs and may key caches.
	Identity() string
	// Size is the source's size in bytes.
	Size() int64
	// ModTime is the granted modification time, as the core's stat returned
	// it. Compare it at revision precision (SameModTime).
	ModTime() time.Time
	// InputModTime is the modification time a stat of Input returns. With
	// core access it is the granted one. With local access it is this node's
	// mount's, which need not be the granted one: mounts of storage that
	// keeps no modification times each report their own.
	InputModTime() time.Time
	// Context ends when the source is closed or the core withdraws it. A job
	// derives its own context from it, so a withdrawn source stops the job.
	Context() context.Context
	// Err is why the source ended: ErrClosed after Close, ErrOpenerClosed
	// after the opener closed, a fatal *StatusError when the core refused a
	// renewal or a read, ErrGrantExpired when the grant ran out while the
	// core was unreachable; nil while it is open.
	Err() error
	// Close releases the source and stops its renewal. It is idempotent.
	Close() error
}

// MountMismatchError is ErrMountMismatch with what each side saw. The node
// answers it with 409 and this message: it is the node's mount, not the
// source, that needs fixing.
type MountMismatchError struct {
	Path        string
	CoreSize    int64
	CoreModTime time.Time
	// NodePath is where the node's path mappings place Path, or "" when no
	// mapping covers it and the node looked at Path itself.
	NodePath string
	// NodeErr is why the node could not open and stat Path (or NodePath);
	// when nil, NodeMode, NodeSize and NodeModTime are what its stat returned.
	NodeErr     error
	NodeMode    fs.FileMode
	NodeSize    int64
	NodeModTime time.Time
}

func (e *MountMismatchError) Error() string {
	core := fmt.Sprintf("the core approved %q as %d bytes modified %s", fspath.Display(e.Path), e.CoreSize,
		e.CoreModTime.UTC().Format(time.RFC3339Nano))
	fix := "mount the library at the core's paths with the same files, map this node's paths to where it mounts them, or set this node's source access to core"
	if e.NodePath != "" {
		core += fmt.Sprintf(", which this node's path mappings place at %q", fspath.Display(e.NodePath))
		fix = "check that the share is mounted there and the mapping names the right folder, or set this node's source access to core"
	}
	var node string
	switch {
	case e.NodeErr != nil:
		node = fmt.Sprintf("this node cannot open it: %v", e.NodeErr)
		if errors.Is(e.NodeErr, fs.ErrPermission) {
			fix = "let the node read it: fix the file permissions or, on a Mac, allow the node in System Settings > Privacy & Security > Files & Folders; or set this node's source access to core"
		}
	case !e.NodeMode.IsRegular():
		node = fmt.Sprintf("this node sees a %s, not a regular file", e.NodeMode.Type())
	default:
		node = fmt.Sprintf("this node sees %d bytes modified %s", e.NodeSize, e.NodeModTime.UTC().Format(time.RFC3339Nano))
	}
	return "source mount mismatch: " + core + ", but " + node + "; " + fix
}

func (e *MountMismatchError) Is(target error) bool { return target == ErrMountMismatch }

func (e *MountMismatchError) Unwrap() error { return e.NodeErr }

// CoreAccess is what an opener needs to read sources through the core.
type CoreAccess struct {
	// Fetch reads source bytes from the core.
	Fetch FetchFunc
}

// Access is how a node reads its job sources, from one reading of its
// configuration: read separately, a reload in between could pair one
// version's mode with another's mappings.
type Access struct {
	// Mode is the node's configured source access, ModeLocal or ModeCore.
	Mode string
	// PathMappings place folders of the catalog's paths elsewhere on the
	// node with local access (MapPath); nil maps nothing. Core access opens
	// no catalog path and ignores them.
	PathMappings []PathMapping
}

// Opener opens job sources on a transcode node: it exchanges each job's grant
// at the core and renews it while the job runs. With local source access it
// checks the approved path on the node's own mount; with core access it
// serves the source to FFmpeg and Go readers through a loopback relay that
// reads the bytes from the core (see relay.go).
type Opener struct {
	open   OpenFunc
	logger *slog.Logger

	// fetch is the core access; nil without it.
	fetch FetchFunc
	// access returns the node's source access; nil opens every source with
	// local access and no mappings.
	access func() Access

	renewInterval time.Duration
	retryInitial  time.Duration
	retryMax      time.Duration
	// retry paces upstream reads of core-access sources.
	retry backoff
	now   func() time.Time

	// warnedModTime is set once noteModTimeDifference has warned.
	warnedModTime atomic.Bool

	// relay is the loopback listener of core-access sources, started by the
	// first one.
	relay relayListener

	// statOpen is the StatOpenContext of the local checks' own
	// fspath.OpenLimit of maxLocalChecks; tests swap it for an open that does
	// not return.
	statOpen func(context.Context, string) (os.FileInfo, error)

	mu     sync.Mutex
	closed bool
	// leases are every live lease: local sources and relay entries.
	leases map[*lease]struct{}
	// entries are the core-access sources open now, by URL token: one per
	// source revision, shared by every job that reads it.
	entries  map[string]*relayEntry
	renewals sync.WaitGroup
}

// NewOpener returns an opener that exchanges grants through open and logs to
// logger (slog.Default when nil). It opens every source with local access and
// no path mappings until SetAccess.
func NewOpener(open OpenFunc, logger *slog.Logger) *Opener {
	if logger == nil {
		logger = slog.Default()
	}
	return &Opener{
		open:          open,
		logger:        logger.With("component", "nodesource"),
		renewInterval: RenewInterval,
		retryInitial:  renewRetryInitial,
		retryMax:      renewRetryMax,
		retry:         defaultBackoff,
		now:           time.Now,
		relay:         newRelayListener(),
		statOpen:      fspath.NewOpenLimit(maxLocalChecks).StatOpenContext,
		leases:        map[*lease]struct{}{},
		entries:       map[string]*relayEntry{},
	}
}

// EnableCoreAccess lets the opener read sources through the core whenever
// the node's Access reports ModeCore. Call it before the first Open.
func (o *Opener) EnableCoreAccess(access CoreAccess) {
	o.fetch = access.Fetch
}

// SetAccess has the opener read the node's source access through access at
// every open: its mode and, with local access, where its path mappings place
// each approved catalog path on this node (MapPath). A change applies to jobs
// opened after it while open sources keep theirs. Call it before the first
// Open.
func (o *Opener) SetAccess(access func() Access) {
	o.access = access
}

// currentAccess is the node's source access now: core access only when the
// opener can fetch through the core.
func (o *Opener) currentAccess() Access {
	if o.access == nil {
		return Access{Mode: ModeLocal}
	}
	access := o.access()
	if access.Mode == ModeCore && o.fetch == nil {
		access.Mode = ModeLocal
	}
	return access
}

// SetRenewInterval changes how often an open source renews its grant from
// RenewInterval, so a test can watch a renewal the core refuses end a job.
// Call it before the first Open.
func (o *Opener) SetRenewInterval(interval time.Duration) {
	o.renewInterval = interval
}

// Open exchanges a job's grant at the core and returns its source, renewed
// until it is closed. With local access the core's approved path must be a
// regular file of the approved size that this node can open on its mount
// (*MountMismatchError otherwise, or ErrMountUnresponsive while the mount
// does not answer); with core access the source is served on the loopback
// relay. A refusal from the core is a *StatusError; any other error is
// transient. The caller closes the source when the job ends.
func (o *Opener) Open(ctx context.Context, grant string) (Source, error) {
	grant = strings.TrimSpace(grant)
	if grant == "" {
		return nil, ErrNoGrant
	}
	if o.isClosed() {
		return nil, ErrOpenerClosed
	}
	// One reading of the access, before the exchange, serves the whole open.
	access := o.currentAccess()
	opened, err := o.exchange(ctx, grant)
	if err != nil {
		return nil, err
	}
	if access.Mode == ModeCore {
		return o.openCore(opened)
	}
	h := &handle{lease: o.newLease(opened), input: MapPath(opened.Path, access.PathMappings)}
	h.inputModTime, err = o.checkLocal(ctx, h.lease, h.input)
	if err != nil {
		h.cancel(err)
		return nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		h.cancel(ErrOpenerClosed)
		return nil, ErrOpenerClosed
	}
	o.trackLocked(h.lease)
	return h, nil
}

// newLease returns an unstarted lease of an open answer. It outlives the
// request that opened it: it ends when its holder ends it or the core
// withdraws it.
func (o *Opener) newLease(opened *OpenResponse) *lease {
	ctx, cancel := context.WithCancelCause(context.Background())
	l := &lease{
		opener:  o,
		path:    opened.Path,
		size:    opened.Size,
		modTime: time.Unix(0, opened.ModTimeUnixNano),
		etag:    opened.ETag,
		ctx:     ctx,
		cancel:  cancel,
	}
	l.setGrant(opened.Grant)
	return l
}

// trackLocked records l as live and starts its renewal. The caller holds mu
// and has checked the opener is open.
func (o *Opener) trackLocked(l *lease) {
	o.leases[l] = struct{}{}
	o.renewals.Go(l.renewLoop)
}

// Close ends every open source with ErrOpenerClosed, waits for their
// renewal loops to stop and stops the loopback relay. Open refuses
// afterwards.
func (o *Opener) Close() error {
	o.mu.Lock()
	o.closed = true
	live := make([]*lease, 0, len(o.leases))
	for l := range o.leases {
		live = append(live, l)
	}
	o.mu.Unlock()
	for _, l := range live {
		l.end(ErrOpenerClosed)
	}
	o.renewals.Wait()
	return o.relay.close()
}

// localCheckTimeout bounds checkLocal's open. A hung network mount holds the
// open, and so does macOS while it asks the user whether the node may read a
// network volume; the job is refused and runs on another node meanwhile.
const localCheckTimeout = 15 * time.Second

var errLocalCheckTimeout = fmt.Errorf("no answer within %s: the mount may be hung or, on a Mac, waiting for someone to allow the node to read it", localCheckTimeout)

// maxLocalChecks bounds the local checks' opens that have not returned. A
// check stops waiting after localCheckTimeout, but its open goes on until the
// kernel answers it, which a hung mount, or macOS waiting for someone to
// allow the node to read a network volume, can put off indefinitely. Checks
// of one file share its open while it waits (fspath), so only opens of
// different files count, however many jobs ask for one. Without a bound every
// job for another file sent to the node meanwhile would leave one more open
// behind. At the bound the node refuses jobs for other files at once
// (fspath.ErrOpensBusy, answered as ErrMountUnresponsive), and they run
// elsewhere, until an open returns.
const maxLocalChecks = 8

// checkLocal checks that this node can open l's approved path, at input
// where the node's path mappings place it, as a regular file of the size the
// core approved, and returns the modification time the mount gives it.
// Opening, not only stating, finds a file the node may see but not read
// before FFmpeg does. A mismatch is logged here with what each side saw, and
// so is a mount that is not answering (ErrMountUnresponsive).
//
// The modification time is not compared. Hosts that mount storage keeping no
// modification times each report a placeholder of their own, and network
// filesystems round times differently, so it tells two mounts apart more
// often than two files. The core checks its own file against the full
// revision at every open, renewal and read, which is what ends a job whose
// source was replaced.
func (o *Opener) checkLocal(ctx context.Context, l *lease, input string) (time.Time, error) {
	checkCtx, cancel := context.WithTimeout(ctx, localCheckTimeout)
	defer cancel()
	info, err := o.statOpen(checkCtx, input)
	if err == nil && info.Mode().IsRegular() && info.Size() == l.size {
		if !SameModTime(info.ModTime(), l.modTime) {
			o.noteModTimeDifference(ctx, l, input, info.ModTime())
		}
		return info.ModTime(), nil
	}
	if err != nil && ctx.Err() != nil {
		// The job's request ended while the open waited; that says nothing
		// about the mount.
		return time.Time{}, err
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, fspath.ErrOpensBusy) {
		if errors.Is(err, context.DeadlineExceeded) {
			err = errLocalCheckTimeout
		}
		unresponsive := fmt.Errorf("%w: %q: %w", ErrMountUnresponsive, fspath.Display(input), err)
		o.logger.WarnContext(ctx, "this node's mount is not answering; its jobs run elsewhere until it does",
			"source", l.etag, "error", unresponsive)
		return time.Time{}, unresponsive
	}
	mismatch := &MountMismatchError{Path: l.path, CoreSize: l.size, CoreModTime: l.modTime, NodeErr: err}
	if input != l.path {
		mismatch.NodePath = input
	}
	if err == nil {
		mismatch.NodeMode, mismatch.NodeSize, mismatch.NodeModTime = info.Mode(), info.Size(), info.ModTime()
	}
	o.logger.WarnContext(ctx, "this node's mount does not show the source the core approved; check that it mounts the library at the core's paths",
		"source", l.etag, "error", mismatch)
	return time.Time{}, mismatch
}

// noteModTimeDifference logs a source this node's mount dates differently
// from the core's: as a warning the first time, since it usually holds for
// the whole mount and would otherwise repeat at every job, then at debug.
func (o *Opener) noteModTimeDifference(ctx context.Context, l *lease, input string, nodeModTime time.Time) {
	level := slog.LevelDebug
	if o.warnedModTime.CompareAndSwap(false, true) {
		level = slog.LevelWarn
	}
	o.logger.Log(ctx, level, "this node's mount gives a source another modification time than the core's; reading it by path and size",
		"source", l.etag, "path", fspath.Display(input),
		"core_modified", l.modTime.UTC().Format(time.RFC3339Nano),
		"node_modified", nodeModTime.UTC().Format(time.RFC3339Nano))
}

func (o *Opener) forget(l *lease) {
	o.mu.Lock()
	delete(o.leases, l)
	o.mu.Unlock()
}

func (o *Opener) isClosed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.closed
}

// exchange calls the core's open endpoint once with grant and checks the
// answer is shaped like a source.
func (o *Opener) exchange(ctx context.Context, grant string) (*OpenResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	opened, err := o.open(ctx, grant)
	if err != nil {
		return nil, err
	}
	if opened == nil || opened.Grant == "" || opened.ETag == "" || opened.Size < 0 || !plainAbsolutePath(opened.Path) {
		return nil, errMalformedAnswer
	}
	return opened, nil
}

// lease is one approved source revision and the grant that keeps it: it
// renews the grant every renewInterval until it ends, and ends when a renewal
// fails for good. A local-access source holds one of its own; core-access
// sources of one revision share their relay entry's.
type lease struct {
	opener  *Opener
	path    string
	size    int64
	modTime time.Time
	etag    string

	grantMu sync.Mutex
	grant   string
	expires time.Time

	ctx    context.Context //nolint:containedctx // the lease's own lifetime, which sources expose
	cancel context.CancelCauseFunc
	ended  atomic.Bool
	// release runs once when the lease ends, after its context; nil forgets
	// it from the opener.
	release func()
}

// Err is why the lease ended, or nil while it lives.
func (l *lease) Err() error { return context.Cause(l.ctx) }

func (l *lease) currentGrant() (string, time.Time) {
	l.grantMu.Lock()
	defer l.grantMu.Unlock()
	return l.grant, l.expires
}

// end ends the lease once, with cause as its Err.
func (l *lease) end(cause error) {
	if !l.ended.CompareAndSwap(false, true) {
		return
	}
	l.cancel(cause)
	if l.release != nil {
		l.release()
	} else {
		l.opener.forget(l)
	}
}

// fail ends the lease with the core's lasting refusal of its source.
func (l *lease) fail(err error) {
	if l.ctx.Err() == nil {
		l.opener.logger.Warn("source withdrawn; its job's input ends", "source", l.etag, "error", err)
	}
	l.end(err)
}

// grantExpiry is when grant stops being valid, read from its payload; a
// grant whose payload cannot be read is assumed to last GrantLifetime.
func grantExpiry(grant string) time.Time {
	if claims, err := peek(grant); err == nil {
		return claims.Expires()
	}
	return time.Now().Add(GrantLifetime)
}

// setGrant swaps in grant.
func (l *lease) setGrant(grant string) {
	expires := grantExpiry(grant)
	l.grantMu.Lock()
	l.grant, l.expires = grant, expires
	l.grantMu.Unlock()
}

// offerGrant swaps in grant when it lasts longer than the current one: a job
// that opens a shared source brings a fresher grant for the same revision.
func (l *lease) offerGrant(grant string) {
	expires := grantExpiry(grant)
	l.grantMu.Lock()
	if expires.After(l.expires) {
		l.grant, l.expires = grant, expires
	}
	l.grantMu.Unlock()
}

// jitteredRenewInterval spreads grant renewals across [0.8*base, base] so
// leases opened together for a multi-file audiobook do not renew in a
// synchronized burst while still firing before the nominal renew interval.
func jitteredRenewInterval(base time.Duration) time.Duration {
	if base < 50*time.Millisecond {
		return base
	}
	spread := base / 5
	if spread <= 0 {
		return base
	}
	//nolint:gosec // G404: non-cryptographic jitter for renewal pacing
	return base - time.Duration(rand.Int64N(int64(spread)+1))
}

// renewLoop renews the grant every [0.8*renewInterval, renewInterval] while
// the lease lives, and ends it when a renewal fails for good.
func (l *lease) renewLoop() {
	timer := time.NewTimer(jitteredRenewInterval(l.opener.renewInterval))
	defer timer.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-timer.C:
		}
		if err := l.renew(); err != nil {
			l.fail(err)
			return
		}
		timer.Reset(jitteredRenewInterval(l.opener.renewInterval))
	}
}

// renew exchanges the current grant for a fresh one, retrying a transient
// failure until the current grant expires. The core keeps the revision; an
// answer about another one is a changed source.
func (l *lease) renew() error {
	delay := l.opener.retryInitial
	for {
		grant, expires := l.currentGrant()
		opened, err := l.opener.exchange(l.ctx, grant)
		if err == nil {
			if opened.ETag != l.etag || opened.Path != l.path || opened.Size != l.size ||
				!SameModTime(time.Unix(0, opened.ModTimeUnixNano), l.modTime) {
				return &StatusError{Op: "renew", Status: http.StatusPreconditionFailed}
			}
			l.offerGrant(opened.Grant)
			return nil
		}
		if l.ctx.Err() != nil {
			return context.Cause(l.ctx)
		}
		if statusErr, ok := errors.AsType[*StatusError](err); ok && statusErr.Fatal() {
			// The refusal answers the grant this attempt carried. Another
			// job may have brought a newer one meanwhile: that one decides.
			if held, _ := l.currentGrant(); held != grant {
				continue
			}
			return err
		}
		// Another job on this source may have brought a longer grant while
		// the attempt was out: judge by the one held now.
		if _, held := l.currentGrant(); held.After(expires) {
			expires = held
		}
		wait := delay
		if statusErr, ok := errors.AsType[*StatusError](err); ok && statusErr.Status == http.StatusTooManyRequests && statusErr.RetryAfter > wait {
			wait = min(statusErr.RetryAfter, l.opener.retryMax)
		}
		remaining := time.Until(expires)
		if remaining <= 0 {
			return fmt.Errorf("%w while the core was unreachable: %w", ErrGrantExpired, err)
		}
		if wait >= remaining {
			// Retain the still-valid grant until it actually expires; another
			// job sharing this source may offer a fresher grant meanwhile.
			if !sleepCtx(l.ctx, remaining) {
				return context.Cause(l.ctx)
			}
			if _, held := l.currentGrant(); held.After(expires) {
				continue
			}
			return fmt.Errorf("%w while the core was unreachable: %w", ErrGrantExpired, err)
		}
		l.opener.logger.Warn("renew source grant; retrying", "source", l.etag, "retry_in", wait, "error", err)
		if !sleepCtx(l.ctx, wait) {
			return context.Cause(l.ctx)
		}
		delay = min(delay*2, l.opener.retryMax)
	}
}

// handle is a local-access Source: the lease of its own revision, where this
// node reads it, and the modification time this node's mount gave the file
// when it opened. The lease keeps the core's path, which renewals compare.
type handle struct {
	*lease
	input        string
	inputModTime time.Time
}

func (h *handle) Input() string            { return h.input }
func (h *handle) Identity() string         { return h.etag }
func (h *handle) Size() int64              { return h.size }
func (h *handle) ModTime() time.Time       { return h.modTime }
func (h *handle) InputModTime() time.Time  { return h.inputModTime }
func (h *handle) Context() context.Context { return h.ctx }
func (h *handle) Close() error             { h.end(ErrClosed); return nil }

// sleepCtx waits d or until ctx ends, and reports whether it waited d.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
