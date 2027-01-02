package channellogo

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// How hard the server may press a provider for logos. A guide page of a few
// hundred rows that opens cold asks for the logos of the rows on screen at
// once; these turn that into a short, spaced queue.
const (
	// maxFetches is how many logo requests run at once in all.
	maxFetches = 8
	// maxPerSource is how many run at once for one source.
	maxPerSource = 4
	// maxPerHost is how many run at once to one host and port, and
	// hostSpacing the least time between two that start there.
	maxPerHost  = 2
	hostSpacing = 100 * time.Millisecond
	// maxQueued is how many fetches may wait; one more is refused as busy
	// and asked for again later. Warming's fetches are not counted: they
	// have room of their own, warmStep.
	maxQueued = 2048
	// maxQueueWait is how long a fetch may wait to start. One that waited
	// longer is dropped, not remembered as failed. A warming fetch is not:
	// the warmer waits for it.
	maxQueueWait = 2 * time.Minute
	// fetchTimeout bounds one request, the body included.
	fetchTimeout = 10 * time.Second
)

// Retry horizons of a failed logo.
const (
	// permanentRetry is how long a logo the source does not have (404, not
	// an image, too large, a refused address, a refusal) is passed over.
	permanentRetry = 24 * time.Hour
	// transientRetry is how long one that could not be reached is passed
	// over the first time; it doubles with each failure in a row, up to
	// maxTransientRetry.
	transientRetry    = 10 * time.Minute
	maxTransientRetry = 6 * time.Hour
	// maxFailures bounds the failure record; at the bound a tenth goes.
	maxFailures = 50_000
	// maxClients bounds the clients kept, one per address policy.
	maxClients = 32
)

// Origin is where a logo address came from.
type Origin string

const (
	OriginPlaylist Origin = "playlist"
	OriginGuide    Origin = "guide"
)

// Candidate is one logo address a channel has, with where it came from:
// the source of the channel for a playlist logo, the guide source for a
// guide icon. A channel's candidates are in the order they are tried.
type Candidate struct {
	Address livetv.Secret
	// SavedAs, when set, is the name the image is kept under, which its
	// digest stands for, while its guide moves it from address to address:
	// it is fetched from Address. It is one program's own, so that no other
	// program is given what Address holds (ProgramStore).
	SavedAs livetv.Secret
	// MovedAt, when set, marks an address the image had until then. What was
	// fetched from it before is served while it is fresh, and nothing is
	// fetched for it: the candidate after it is the image as it is fetched
	// now.
	MovedAt  time.Time
	Origin   Origin
	SourceID string
	// Stamp changes whenever the source's settings change or it is
	// refreshed: its config generation and the time of its last refresh. A
	// failure is held against the source as it was when the logo failed.
	Stamp string
	// SourceOff marks the address of a source (or guide source) that is
	// turned off: only an administrator's read names it
	// (Store.AdminCandidates), and its image is served only as it is
	// stored, never fetched from the provider.
	SourceOff bool
	// AdminOnly marks an address only an administrator's read names, no
	// viewer's: its image is kept on this server's disk alone, never
	// written to the shared store.
	AdminOnly bool
}

// keeps reports whether an image fetched at fetched is still to be handed out
// for c: any is, unless c's address is one the image has left. Another
// program's image may have been fetched from that address since.
func (c Candidate) keeps(fetched, now time.Time) bool {
	return c.MovedAt.IsZero() || !fetched.After(c.MovedAt) && now.Sub(fetched) <= RefreshAfter
}

// identity is what c's digest stands for.
func (c Candidate) identity() string {
	if !c.SavedAs.IsZero() {
		return c.SavedAs.Reveal()
	}
	return c.Address.Reveal()
}

// Request is how to reach a candidate's address: the address rule of its
// source, and the source's own address with its headers. The headers go
// only to a logo on that address's scheme, host and port, the requests the
// source's administrator entered them for; a logo anywhere else gets the
// source's User-Agent and nothing more, and a redirect off the host loses
// the rest as the guard rules (livetv.GuardedClient).
type Request struct {
	Policy  livetv.AddressPolicy
	Origin  *url.URL
	Headers map[string]livetv.Secret
}

// job is one fetch of one address, shared by requests for its digest and source generation.
type job struct {
	digest    string
	candidate Candidate
	host      string
	queued    time.Time
	done      chan struct{}
	err       error
	// waiters counts the requests waiting for the job now. A job that
	// nobody waits for any more is dropped while it is still queued,
	// unless it is a background job (a refresh of a stored logo, or
	// warming).
	waiters    int
	background bool
	// warm marks a job warming queued (enqueueWarm).
	warm    bool
	started bool
	// from is where get read the image: the source (""), the shared store
	// or this server's disk (fromShared, fromDisk); storedAt, from the
	// shared store, when it was fetched.
	from     string
	storedAt time.Time
	// storedOnly is a read of what is stored for a source that is off
	// (getStored): a stored image of any age is taken.
	storedOnly bool
	// unreadable says load found the image in the shared store, or could
	// not tell, but could not read it now.
	unreadable bool
}

// Where a fetch read an image other than its source: the shared store, or
// this server's disk (an image stored before the shared store was).
const (
	fromShared = "shared"
	fromDisk   = "disk"
)

// failKey names a failure: the logo's address and the source it failed for.
// The same address named by another source is that source's to try.
type failKey struct {
	digest, source string
	// stamp is the source as it was: a source refreshed or edited has a new
	// stamp, and its failures are its own.
	stamp string
}

// failed is the record of a logo that gave none, for one source as it was
// (its stamp then).
type failed struct {
	until    time.Time
	failures int
	stamp    string
}

// fetcher runs logo fetches under the limits above.
type fetcher struct {
	requests func(ctx context.Context, c Candidate) (Request, error)
	// load, when set, answers an image's bytes from somewhere other than its
	// source and where (fromShared, fromDisk), or false to fetch it there.
	load  func(ctx context.Context, j *job) ([]byte, string, bool)
	store func(j *job, variants map[int][]byte) error
	// fetchedNow, when set, answers the variants of an image just fetched from
	// c's address for another digest.
	fetchedNow func(c Candidate) map[int][]byte
	render     func(ctx context.Context, data []byte) (map[int][]byte, error)
	now        func() time.Time
	// maxBytes bounds one image's body: its kind's MaxBytes.
	maxBytes int64
	// fetched is told of each fetch that ends, with its failure code or "".
	fetched func(digest, code string)
	// failed is told, under the fetcher's lock, of each failure recorded,
	// and succeeded of each fetch that had its image: neither may block.
	failed    func(key failKey, rec failed)
	succeeded func(key failKey)
	// inflight counts the fetches started, which run waits for at its end.
	inflight sync.WaitGroup

	clientsMu sync.Mutex
	clients   map[livetv.AddressPolicy]*http.Client

	mu        sync.Mutex
	jobs      map[string]map[fetchSource]*job
	queue     []*job
	running   map[string]bool // one writer at a time per cache digest
	perSource map[string]int
	perHost   map[string]*hostState
	failures  map[failKey]*failed
	wake      chan struct{}
	// warmQueued counts the warming jobs in the queue: they are kept out
	// of maxQueued, and bounded by warmStep.
	warmQueued int
}

type hostState struct {
	running int
	next    time.Time
}

func newFetcher() *fetcher {
	return &fetcher{
		now: time.Now, clients: map[livetv.AddressPolicy]*http.Client{},
		jobs: map[string]map[fetchSource]*job{}, running: map[string]bool{},
		perSource: map[string]int{}, perHost: map[string]*hostState{},
		failures: map[failKey]*failed{}, wake: make(chan struct{}, 1),
	}
}

// failedNow reports whether the logo of digest failed for c's source as it
// is now, and its retry horizon has not passed.
func (f *fetcher) failedNow(digest string, c Candidate) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.failures[failKey{digest, c.SourceID, c.Stamp}]
	return ok && f.now().Before(rec.until)
}

// Sharing a URL does not let one source generation decide whether
// another can fetch it. A normal refresh keeps the same authorization.
type fetchSource struct {
	origin         Origin
	id, generation string
}

func (c Candidate) fetchSource() fetchSource {
	generation, _, _ := strings.Cut(c.Stamp, "/")
	return fetchSource{c.Origin, c.SourceID, generation}
}

// A full queue can still admit a waiter for an existing fetch. Check the
// source generation in enqueue, after reading the candidate.
func (f *fetcher) fullFor(digest string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fullLocked() && len(f.jobs[digest]) == 0
}

func (f *fetcher) fullLocked() bool { return len(f.queue)-f.warmQueued >= maxQueued }

// enqueue asks for the logo of digest, or joins the fetch already asked for,
// as one more waiter unless background. It answers the job, whose done
// closes when the fetch ends, or errBusy when too many wait.
func (f *fetcher) enqueue(digest string, c Candidate, background bool) (*job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j, ok := f.jobs[digest][c.fetchSource()]; ok {
		if !background {
			j.waiters++
		}
		return j, nil
	}
	if f.fullLocked() {
		return nil, errBusy
	}
	j := &job{digest: digest, candidate: c, host: hostKey(c.Address.Reveal()), queued: time.Now(), done: make(chan struct{}), background: background}
	if !background {
		j.waiters = 1
	}
	f.addLocked(j)
	return j, nil
}

// enqueueWarm asks for the logo of digest for warming, or answers the fetch
// already asked for. Warming has room of its own in the queue, warmStep
// jobs, apart from viewers' maxQueued: past it, errBusy.
func (f *fetcher) enqueueWarm(digest string, c Candidate) (*job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j, ok := f.jobs[digest][c.fetchSource()]; ok {
		return j, nil
	}
	if f.warmQueued >= warmStep {
		return nil, errBusy
	}
	j := &job{digest: digest, candidate: c, host: hostKey(c.Address.Reveal()), queued: time.Now(), done: make(chan struct{}),
		background: true, warm: true}
	f.warmQueued++
	f.addLocked(j)
	return j, nil
}

func (f *fetcher) addLocked(j *job) {
	if f.jobs[j.digest] == nil {
		f.jobs[j.digest] = make(map[fetchSource]*job)
	}
	f.jobs[j.digest][j.candidate.fetchSource()] = j
	f.queue = append(f.queue, j)
	f.signal()
}

// cancel drops those of jobs still queued that no viewer waits for: the
// warming of a source turned off, or of every source when live channels
// are. What has started ends by itself.
func (f *fetcher) cancel(jobs []*job) {
	f.mu.Lock()
	defer f.mu.Unlock()
	drop := map[*job]bool{}
	for _, j := range jobs {
		if !j.started && j.waiters == 0 {
			drop[j] = true
		}
	}
	if len(drop) == 0 {
		return
	}
	kept := f.queue[:0]
	for _, j := range f.queue {
		if !drop[j] {
			kept = append(kept, j)
			continue
		}
		if j.warm {
			f.warmQueued--
		}
		f.finishLocked(j, errBusy)
	}
	clear(f.queue[len(kept):])
	f.queue = kept
}

// leave takes a waiter off j. A queued job nobody waits for any more is
// dropped: a fast scroll asks for many rows it has passed by the time their
// turn comes, and the rows on screen must not wait behind them.
func (f *fetcher) leave(j *job) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j.waiters--
	if j.waiters > 0 || j.background || j.started {
		return
	}
	for i, queued := range f.queue {
		if queued == j {
			f.queue = append(f.queue[:i], f.queue[i+1:]...)
			f.finishLocked(j, errBusy)
			return
		}
	}
}

// hostKey is the host and port a logo address is fetched from, the port
// filled in when it is the scheme's default, for the per-host limit.
func hostKey(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if port == "" {
		port = "80"
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		}
	}
	return host + ":" + port
}

func (f *fetcher) signal() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// run starts queued fetches as the limits allow until ctx ends.
func (f *fetcher) run(ctx context.Context) {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		wait := f.dispatch(ctx)
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			f.drain()
			// A fetch under way ends with ctx; none stores after run.
			f.inflight.Wait()
			return
		case <-f.wake:
		case <-timer.C:
		}
	}
}

// dispatch starts the queued fetches the limits allow now, those someone
// waits for first, and answers how long until one more might start. A
// fetch nobody waits for (warming, the refresh of a stored logo) takes at
// most half of each limit, so the other half is always there for a
// viewer's. Generations of one URL share a cache entry, so a later
// fetch waits until the previous writer finishes.
func (f *fetcher) dispatch(ctx context.Context) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Spacing and waiting are measured on the wall clock; f.now is the
	// clock of retry horizons.
	now := time.Now()
	wait := time.Hour
	started := map[*job]bool{}
	for _, waited := range []bool{true, false} {
		for _, j := range f.queue {
			if (j.waiters > 0) != waited || started[j] || f.running[j.digest] {
				continue
			}
			if now.Sub(j.queued) > maxQueueWait && !j.warm {
				continue
			}
			host := f.perHost[j.host]
			if host == nil {
				host = &hostState{}
				f.perHost[j.host] = host
			}
			switch {
			case len(f.running) >= maxFetches, f.perSource[j.candidate.SourceID] >= maxPerSource, host.running >= maxPerHost:
				continue
			case !waited && (len(f.running) >= maxFetches/2 || f.perSource[j.candidate.SourceID] >= maxPerSource/2 || host.running >= maxPerHost/2):
				continue
			case now.Before(host.next):
				wait = min(wait, host.next.Sub(now))
				continue
			}
			f.running[j.digest] = true
			f.perSource[j.candidate.SourceID]++
			host.running++
			host.next = now.Add(hostSpacing)
			j.started = true
			started[j] = true
			if j.warm {
				f.warmQueued--
			}
			f.inflight.Go(func() { f.fetch(ctx, j) })
		}
	}
	kept := f.queue[:0]
	for _, j := range f.queue {
		switch {
		case started[j]:
		case now.Sub(j.queued) > maxQueueWait && !j.warm:
			f.finishLocked(j, errBusy)
		default:
			kept = append(kept, j)
		}
	}
	clear(f.queue[len(kept):])
	f.queue = kept
	for name, host := range f.perHost {
		if host.running == 0 && !now.Before(host.next) {
			delete(f.perHost, name)
		}
	}
	return wait
}

// drain ends every queued fetch at shutdown.
func (f *fetcher) drain() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, j := range f.queue {
		f.finishLocked(j, errBusy)
	}
	f.queue, f.warmQueued = nil, 0
}

// closeIdle closes the idle connections of every client, at shutdown.
func (f *fetcher) closeIdle() {
	f.clientsMu.Lock()
	defer f.clientsMu.Unlock()
	for policy, c := range f.clients {
		c.CloseIdleConnections()
		delete(f.clients, policy)
	}
}

func (f *fetcher) fetch(ctx context.Context, j *job) {
	err := f.get(ctx, j)
	f.mu.Lock()
	delete(f.running, j.digest)
	if f.perSource[j.candidate.SourceID]--; f.perSource[j.candidate.SourceID] <= 0 {
		delete(f.perSource, j.candidate.SourceID)
	}
	if host := f.perHost[j.host]; host != nil {
		host.running--
	}
	f.finishLocked(j, err)
	f.mu.Unlock()
	f.signal()
}

// finishLocked ends j with err, records a failure and wakes its waiters.
func (f *fetcher) finishLocked(j *job, err error) {
	group := f.jobs[j.digest]
	if key := j.candidate.fetchSource(); group[key] == j {
		delete(group, key)
		if len(group) == 0 {
			delete(f.jobs, j.digest)
		}
	}
	j.err = err
	key := failKey{j.digest, j.candidate.SourceID, j.candidate.Stamp}
	var fail *failure
	switch {
	case err == nil:
		delete(f.failures, key)
		if f.succeeded != nil {
			f.succeeded(key)
		}
	case errors.As(err, &fail) && (fail.busy() || fail.code == codeSourceOff):
		// Held against nothing: the logo is asked for again once there is
		// room, or once its source is on.
	default:
		f.recordLocked(key, j.candidate.Stamp, err)
		if f.failed != nil {
			f.failed(key, *f.failures[key])
		}
	}
	if f.fetched != nil {
		code := ""
		if err != nil {
			code = failureCode(err)
		}
		f.fetched(j.digest, code)
	}
	close(j.done)
}

func (f *fetcher) recordLocked(key failKey, stamp string, err error) {
	now := f.now()
	rec := f.failures[key]
	if rec == nil || rec.stamp != stamp {
		if rec == nil && len(f.failures) >= maxFailures {
			f.pruneLocked(now)
		}
		rec = &failed{stamp: stamp}
		f.failures[key] = rec
	}
	rec.failures++
	var fail *failure
	if errors.As(err, &fail) && fail.permanent {
		rec.until = now.Add(permanentRetry)
		return
	}
	retry := transientRetry
	for i := 1; i < rec.failures && retry < maxTransientRetry; i++ {
		retry *= 2
	}
	rec.until = now.Add(min(retry, maxTransientRetry))
}

// pruneLocked makes room in the failure record: what has passed its horizon
// goes, and if that is not enough, a tenth of the rest, whichever the map
// gives first. A logo forgotten that way is only tried again sooner.
func (f *fetcher) pruneLocked(now time.Time) {
	for key, rec := range f.failures {
		if !now.Before(rec.until) {
			delete(f.failures, key)
		}
	}
	target := maxFailures - maxFailures/10
	for key := range f.failures {
		if len(f.failures) <= target {
			break
		}
		delete(f.failures, key)
	}
}

// get fetches one logo, makes its variants and stores them.
func (f *fetcher) get(ctx context.Context, j *job) error {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout+budgetWait+decodeTimeout)
	defer cancel()
	if j.candidate.SourceOff {
		// What is stored, of any age, and never the source.
		j.storedOnly = true
		if err := f.getStored(ctx, j); !errors.Is(err, errNotStored) {
			return err
		}
		return errSourceOff
	}
	// Foreground requests already checked the store before queueing.
	// Only warming needs a lookup here. A refresh asks the source.
	if j.warm && f.load != nil {
		if data, from, ok := f.load(ctx, j); ok {
			if variants, err := f.render(ctx, data); err == nil {
				j.from = from
				return f.keep(j, variants)
			}
			// What was stored does not render: fetched from the source.
		}
	}
	u, err := url.Parse(j.candidate.Address.Reveal())
	if err != nil || livetv.CheckURL(u) != nil {
		return permanent(codeBlocked)
	}
	req, err := f.requests(ctx, j.candidate)
	if errors.Is(err, errSourceOff) {
		return errSourceOff
	}
	if err != nil {
		// The source is gone or cannot be read now.
		return transient(codeUnreachable)
	}
	if f.fetchedNow != nil {
		if variants := f.fetchedNow(j.candidate); variants != nil {
			j.from = fromDisk
			return f.keep(j, variants)
		}
	}
	data, err := f.download(ctx, u, req)
	if err != nil {
		return err
	}
	variants, err := f.render(ctx, data)
	if err != nil {
		return err
	}
	return f.keep(j, variants)
}

// errNotStored is a stored-only read (getStored) that found nothing.
var errNotStored = errors.New("channel logo: not stored")

// getStored reads, renders and keeps an image the shared store or this
// server's disk has, never asking its source: errNotStored when neither has
// it. It is a job of its own, outside the queue: it costs no provider
// anything.
func (f *fetcher) getStored(ctx context.Context, j *job) error {
	if f.load == nil {
		return errNotStored
	}
	data, from, ok := f.load(ctx, j)
	if !ok {
		if j.unreadable || ctx.Err() != nil {
			// Held, as far as is known, but not to be had now.
			return transient(codeStoreRead)
		}
		return errNotStored
	}
	variants, err := f.render(ctx, data)
	if err != nil {
		return err
	}
	j.from = from
	return f.keep(j, variants)
}

// keep stores an image's variants.
func (f *fetcher) keep(j *job, variants map[int][]byte) error {
	if err := f.store(j, variants); err != nil {
		// Remembered as a transient failure, so a cache that cannot be
		// written does not turn every request into a new download.
		return transient(codeStorage)
	}
	return nil
}

// merge takes in failures another server recorded: each holds here unless
// this server holds a later horizon for the source as it is.
func (f *fetcher) merge(failures []SharedFailure) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, shared := range failures {
		key := failKey{shared.Digest, shared.SourceID, shared.Stamp}
		rec := f.failures[key]
		if rec != nil && !rec.until.Before(shared.RetryAt) {
			continue
		}
		if rec == nil && len(f.failures) >= maxFailures {
			f.pruneLocked(f.now())
		}
		f.failures[key] = &failed{until: shared.RetryAt, failures: shared.Failures, stamp: shared.Stamp}
	}
}

func (f *fetcher) client(policy livetv.AddressPolicy) *http.Client {
	f.clientsMu.Lock()
	defer f.clientsMu.Unlock()
	if c, ok := f.clients[policy]; ok {
		return c
	}
	if len(f.clients) >= maxClients {
		// Policies of sources edited away (a tuner's device host changes):
		// start again rather than keep their transports.
		for old, c := range f.clients {
			c.CloseIdleConnections()
			delete(f.clients, old)
		}
	}
	c := livetv.GuardedClient(policy, fetchTimeout)
	f.clients[policy] = c
	return c
}

// limit is the largest body read: the kind's, MaxLogoBytes when unset.
func (f *fetcher) limit() int64 {
	if f.maxBytes > 0 {
		return f.maxBytes
	}
	return MaxLogoBytes
}

// download reads an image's bytes, at most its kind's MaxBytes, under
// fetchTimeout.
func (f *fetcher) download(ctx context.Context, u *url.URL, r Request) ([]byte, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, permanent(codeBlocked)
	}
	setHeaders(httpReq, u, r)
	httpReq.Header.Set("Accept", "image/png,image/jpeg,image/webp,image/gif;q=0.9,*/*;q=0.1")
	resp, err := f.client(r.Policy).Do(httpReq)
	if err != nil {
		if errors.Is(livetv.RequestFailure(err), livetv.ErrBlockedAddress) {
			return nil, permanent(codeBlocked)
		}
		return nil, transient(codeUnreachable)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusGone:
		return nil, permanent(codeNotFound)
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return nil, permanent(codeDenied)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusRequestTimeout {
			return nil, permanent(codeNotFound)
		}
		return nil, transient(codeUnreachable)
	case resp.ContentLength > f.limit():
		return nil, permanent(codeTooLarge)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, f.limit()+1))
	if err != nil {
		return nil, transient(codeUnreachable)
	}
	if int64(len(data)) > f.limit() {
		return nil, permanent(codeTooLarge)
	}
	return data, nil
}

// setHeaders puts a source's headers on a logo request as Request says:
// all of them for a logo on the source's own scheme, host and port, only
// its User-Agent anywhere else. An Accept-Encoding among them is left out,
// as the source's own requests leave it: the client asks for compression
// itself and decodes only what it asked for.
func setHeaders(req *http.Request, u *url.URL, r Request) {
	sameOrigin := livetv.SameOrigin(r.Origin, u)
	for name, value := range r.Headers {
		switch canonical := http.CanonicalHeaderKey(name); {
		case canonical == "Accept-Encoding":
		case sameOrigin, canonical == "User-Agent":
			req.Header.Set(name, value.Reveal())
		}
	}
}
