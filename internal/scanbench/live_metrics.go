package scanbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/naming"
)

type liveSQL interface {
	queryLines(ctx context.Context, sql string) ([]string, error)
	close(ctx context.Context)
}

type pgxLiveSQL struct {
	conn *pgx.Conn
}

func (p *pgxLiveSQL) queryLines(ctx context.Context, sql string) ([]string, error) {
	rows, err := p.conn.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			if v == nil {
				parts[i] = ""
			} else {
				parts[i] = fmt.Sprint(v)
			}
		}
		lines = append(lines, strings.Join(parts, "\t"))
	}
	return lines, rows.Err()
}

func (p *pgxLiveSQL) close(ctx context.Context) {
	if p.conn != nil {
		_ = p.conn.Close(ctx)
	}
}

type dockerLiveSQL struct {
	container string
}

func (d *dockerLiveSQL) queryLines(ctx context.Context, sql string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "docker", "exec", "-u", "silo", d.container, //nolint:gosec // Operator-specified container name.
		"psql", "-h", "/run/postgresql", "-U", "silo", "-d", "silo", "-At", "-F", "\t", "-c", sql)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("docker psql: %w: %s", err, strings.TrimSpace(string(out)))
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return nil, nil
	}
	return strings.Split(trimmed, "\n"), nil
}

func (d *dockerLiveSQL) close(context.Context) {}

func openLiveSQL(ctx context.Context, cfg LiveConfig) (liveSQL, error) {
	if strings.TrimSpace(cfg.DatabaseURL) != "" {
		conn, err := pgx.Connect(ctx, cfg.DatabaseURL)
		if err != nil {
			return nil, fmt.Errorf("connect live db: %w", err)
		}
		return &pgxLiveSQL{conn: conn}, nil
	}
	if strings.TrimSpace(cfg.Container) != "" {
		return &dockerLiveSQL{container: cfg.Container}, nil
	}
	return nil, errors.New("live benchmark requires either -db or -container for zero-lag queue polling")
}

func querySingleInt(ctx context.Context, db liveSQL, sql string) (int, error) {
	lines, err := db.queryLines(ctx, sql)
	if err != nil || len(lines) == 0 {
		return 0, err
	}
	v, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	return v, err
}

func queryTableTuplesLive(ctx context.Context, db liveSQL) (map[string]TupleDelta, error) {
	lines, err := db.queryLines(ctx, `SELECT relname, n_tup_ins, n_tup_upd, n_tup_del FROM pg_stat_user_tables`)
	if err != nil {
		return nil, err
	}
	out := make(map[string]TupleDelta, len(lines))
	for _, line := range lines {
		parts := strings.Split(line, "\t")
		if len(parts) != 4 {
			continue
		}
		ins, _ := strconv.ParseInt(parts[1], 10, 64)
		upd, _ := strconv.ParseInt(parts[2], 10, 64)
		del, _ := strconv.ParseInt(parts[3], 10, 64)
		out[parts[0]] = TupleDelta{Ins: ins, Upd: upd, Del: del}
	}
	return out, nil
}

// --- Lightweight cgroup + API resource sampler ---

type liveSample struct {
	t           time.Time
	cpuUSec     int64
	workingSet  int64
	unreclaim   int64
	netRX       int64
	siloRSS     int64
	heapLive    int64
	groupCPUSec map[string]float64
}

type liveSampler struct {
	container string
	client    *liveAPIClient
	cgDir     string
	pid       int

	mu      sync.Mutex
	samples []liveSample
	stopCh  chan struct{}
	doneCh  chan struct{}
}

func startLiveSampler(container string, client *liveAPIClient) *liveSampler {
	s := &liveSampler{
		container: container,
		client:    client,
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	if container != "" {
		s.resolveContainer()
	}
	go s.loop()
	return s
}

func (s *liveSampler) resolveContainer() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{.Id}} {{.State.Pid}}", s.container).Output() //nolint:gosec // Operator-specified container name.
	if err != nil {
		return
	}
	parts := strings.Fields(string(out))
	if len(parts) != 2 {
		return
	}
	cid := parts[0]
	pid, _ := strconv.Atoi(parts[1])
	cg := "/sys/fs/cgroup/system.slice/docker-" + cid + ".scope"
	if _, err := os.Stat(cg); err != nil {
		cg = "/sys/fs/cgroup/docker/" + cid
	}
	if _, err := os.Stat(cg); err == nil {
		s.cgDir = cg
		s.pid = pid
	}
}

func (s *liveSampler) loop() {
	defer close(s.doneCh)
	s.take()
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			s.take()
			return
		case <-ticker.C:
			s.take()
		}
	}
}

func (s *liveSampler) stop() {
	close(s.stopCh)
	<-s.doneCh
}

func (s *liveSampler) take() {
	sample := liveSample{t: time.Now()}
	if s.cgDir != "" {
		if kv := readKVFile(filepath.Join(s.cgDir, "cpu.stat")); kv != nil {
			sample.cpuUSec = kv["usage_usec"]
		}
		memCur := readIntFile(filepath.Join(s.cgDir, "memory.current"))
		if mstat := readKVFile(filepath.Join(s.cgDir, "memory.stat")); mstat != nil {
			sample.workingSet = max(0, memCur-mstat["inactive_file"])
			sample.unreclaim = mstat["anon"] + mstat["shmem"]
		}
		if s.pid > 0 {
			sample.netRX = readProcNetRX(s.pid)
		}
		sample.groupCPUSec = readCgroupGroupCPU(s.cgDir)
	}
	if s.client != nil && s.client.token != "" {
		var res struct {
			Attribution *struct {
				Process *struct {
					ResidentBytes int64 `json:"resident_bytes"`
					HeapLiveBytes int64 `json:"heap_live_bytes"`
				} `json:"process"`
			} `json:"attribution"`
		}
		if err := s.client.getJSON(context.Background(), "/api/v2/admin/system/resources", &res); err == nil && res.Attribution != nil && res.Attribution.Process != nil {
			sample.siloRSS = res.Attribution.Process.ResidentBytes
			sample.heapLive = res.Attribution.Process.HeapLiveBytes
		}
	}
	s.mu.Lock()
	s.samples = append(s.samples, sample)
	s.mu.Unlock()
}

func (s *liveSampler) summarize(from, to time.Time) (cpuS, peakWS, peakUnrec, peakRSS, peakHeap, netRXMiB float64, groupCPU map[string]float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var win []liveSample
	for _, sm := range s.samples {
		if !sm.t.Before(from.Add(-200*time.Millisecond)) && !sm.t.After(to.Add(200*time.Millisecond)) {
			win = append(win, sm)
		}
	}
	if len(win) < 2 {
		win = win[:0]
		for _, sm := range s.samples {
			if !sm.t.Before(from.Add(-2*time.Second)) && !sm.t.After(to.Add(2*time.Second)) {
				win = append(win, sm)
			}
		}
	}
	if len(win) == 0 {
		return
	}
	const mib = 1024.0 * 1024.0
	for _, sm := range win {
		if ws := float64(sm.workingSet) / mib; ws > peakWS {
			peakWS = ws
		}
		if un := float64(sm.unreclaim) / mib; un > peakUnrec {
			peakUnrec = un
		}
		if rss := float64(sm.siloRSS) / mib; rss > peakRSS {
			peakRSS = rss
		}
		if hp := float64(sm.heapLive) / mib; hp > peakHeap {
			peakHeap = hp
		}
	}
	if len(win) < 2 {
		return
	}
	slices.SortFunc(win, func(a, b liveSample) int { return a.t.Compare(b.t) })
	first, last := win[0], win[len(win)-1]
	if last.cpuUSec >= first.cpuUSec {
		cpuS = float64(last.cpuUSec-first.cpuUSec) / 1e6
	}
	if last.netRX >= first.netRX {
		netRXMiB = float64(last.netRX-first.netRX) / mib
	}
	groupCPU = computeGroupCPUDelta(first.groupCPUSec, last.groupCPUSec, cpuS)
	return
}

func computeGroupCPUDelta(first, last map[string]float64, totalCPUS float64) map[string]float64 {
	if len(last) == 0 {
		return nil
	}
	groupCPU := make(map[string]float64)
	var accounted float64
	for g, v := range last {
		delta := v - first[g]
		if delta > 0.05 {
			groupCPU[g] = round2(delta)
			accounted += delta
		}
	}
	if rem := totalCPUS - accounted; rem > 0.1 {
		groupCPU["short-lived/ffprobe"] = round2(rem)
	}
	return groupCPU
}

func readKVFile(path string) map[string]int64 {
	data, err := os.ReadFile(path) //nolint:gosec // Linux cgroup pseudo-filesystem path derived from container ID.
	if err != nil {
		return nil
	}
	out := make(map[string]int64)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			if v, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				out[fields[0]] = v
			}
		}
	}
	return out
}

func readIntFile(path string) int64 {
	data, err := os.ReadFile(path) //nolint:gosec // Linux cgroup pseudo-filesystem path derived from container ID.
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return v
}

func readProcNetRX(pid int) int64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/net/dev", pid))
	if err != nil {
		return 0
	}
	var total int64
	lines := strings.Split(string(data), "\n")
	for i := 2; i < len(lines); i++ {
		name, rest, ok := strings.Cut(lines[i], ":")
		if !ok || strings.TrimSpace(name) == "lo" {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) >= 9 {
			rx, _ := strconv.ParseInt(fields[0], 10, 64)
			total += rx
		}
	}
	return total
}

func readCgroupGroupCPU(cgDir string) map[string]float64 {
	data, err := os.ReadFile(filepath.Join(cgDir, "cgroup.procs")) //nolint:gosec // Linux cgroup pseudo-filesystem path.
	if err != nil {
		return nil
	}
	out := make(map[string]float64)
	for _, line := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(line)
		if err != nil || pid <= 0 {
			continue
		}
		statData, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		s := string(statData)
		lp := strings.IndexByte(s, '(')
		rp := strings.LastIndexByte(s, ')')
		if lp < 0 || rp <= lp+1 || rp+2 >= len(s) {
			continue
		}
		comm := s[lp+1 : rp]
		fields := strings.Fields(s[rp+2:])
		if len(fields) < 13 {
			continue
		}
		utime, _ := strconv.ParseInt(fields[11], 10, 64)
		stime, _ := strconv.ParseInt(fields[12], 10, 64)
		group := classifyProcessGroup(comm)
		out[group] += float64(utime+stime) / 100.0
	}
	return out
}

func classifyProcessGroup(comm string) string {
	switch {
	case comm == "silo":
		return "silo-server"
	case strings.HasPrefix(comm, "silo-plugin"):
		return "silo-plugins"
	case comm == pgMaintenanceDB:
		return pgMaintenanceDB
	case strings.HasPrefix(comm, "redis"):
		return "redis"
	case comm == defaultFFprobe || comm == defaultFFmpeg:
		return comm
	default:
		return comm
	}
}

// --- Prometheus /metrics lightweight parser ---

type promMetricsSnapshot struct {
	probeExits  int64
	probeCPUSec float64
}

var (
	reProbeExits = regexp.MustCompile(`^silo_subprocess_exits_total\{[^}]*workload="probe"[^}]*\}\s+([0-9eE.+-]+)`)
	reProbeCPU   = regexp.MustCompile(`^silo_subprocess_cpu_seconds_total\{[^}]*workload="probe"[^}]*\}\s+([0-9eE.+-]+)`)
)

func scrapePromSnapshot(ctx context.Context, metricsURL string) promMetricsSnapshot {
	if strings.TrimSpace(metricsURL) == "" {
		return promMetricsSnapshot{}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metricsURL, nil)
	if err != nil {
		return promMetricsSnapshot{}
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return promMetricsSnapshot{}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return promMetricsSnapshot{}
	}
	var snap promMetricsSnapshot
	for _, line := range strings.Split(string(body), "\n") {
		if m := reProbeExits.FindStringSubmatch(line); len(m) == 2 {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				snap.probeExits += int64(v)
			}
		} else if m := reProbeCPU.FindStringSubmatch(line); len(m) == 2 {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				snap.probeCPUSec += v
			}
		}
	}
	return snap
}

// --- HTTP API client ---

type liveAPIClient struct {
	baseURL string
	http    *http.Client
	token   string
}

func newLiveAPIClient(baseURL string) *liveAPIClient {
	return &liveAPIClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *liveAPIClient) doJSON(ctx context.Context, method, path string, reqBody, respBody any) (int, error) {
	var r io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, r)
	if err != nil {
		return 0, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("%s %s -> HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if respBody != nil && len(body) > 0 {
		if err := json.Unmarshal(body, respBody); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

func (c *liveAPIClient) getJSON(ctx context.Context, path string, respBody any) error {
	_, err := c.doJSON(ctx, http.MethodGet, path, nil, respBody)
	return err
}

func (c *liveAPIClient) postJSON(ctx context.Context, path string, reqBody, respBody any) error {
	_, err := c.doJSON(ctx, http.MethodPost, path, reqBody, respBody)
	return err
}

// --- Accuracy scoring against ground-truth titles.json ---

type manifestFile struct {
	Movies []manifestEntry `json:"movies"`
	Series []manifestEntry `json:"series"`
}

type manifestEntry struct {
	ID     json.RawMessage `json:"id"`
	Title  string          `json:"title"`
	Year   int             `json:"year"`
	Folder string          `json:"folder"`
}

func rawIDString(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	return strings.Trim(s, `"`)
}

var liveSeasonDirRe = regexp.MustCompile(`(?i)^(Season \d+|Specials)$`)

func extractFolderKey(path, kind string) string {
	parts := strings.Split(strings.ReplaceAll(path, "\\", "/"), "/")
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			clean = append(clean, p)
		}
	}
	if kind == kindMovie {
		if len(clean) >= 2 {
			return clean[len(clean)-2]
		}
		return ""
	}
	if ctx := naming.ResolvePathContext(path, "series"); ctx != nil && ctx.RootPath != "" {
		return filepath.Base(ctx.RootPath)
	}
	for i, p := range clean {
		if liveSeasonDirRe.MatchString(p) && i > 0 {
			return clean[i-1]
		}
	}
	if len(clean) >= 2 {
		return clean[len(clean)-2]
	}
	if len(clean) > 0 {
		return clean[len(clean)-1]
	}
	return ""
}

func scoreLiveAccuracy(ctx context.Context, db liveSQL, manifestPath string) (*LiveAccuracyReport, error) {
	data, err := os.ReadFile(manifestPath) //nolint:gosec // CLI manifest path supplied by operator.
	if err != nil {
		return nil, err
	}
	var mf manifestFile
	if err := json.Unmarshal(data, &mf); err != nil {
		return nil, err
	}
	wantMovies := make(map[string]string, len(mf.Movies))
	for _, m := range mf.Movies {
		if m.Folder != "" {
			wantMovies[m.Folder] = rawIDString(m.ID)
		}
	}
	wantSeries := make(map[string]string, len(mf.Series))
	for _, s := range mf.Series {
		if s.Folder != "" {
			wantSeries[s.Folder] = rawIDString(s.ID)
		}
	}

	lines, err := db.queryLines(ctx, `
		SELECT f.file_path, COALESCE(m.tmdb_id::text, ''), m.type
		FROM media_files f
		JOIN media_items m ON m.content_id = f.content_id
		WHERE f.missing_since IS NULL AND m.type IN ('movie', 'series')
	`)
	if err != nil {
		return nil, err
	}
	gotMovies := make(map[string]string)
	gotSeries := make(map[string]string)
	for _, line := range lines {
		parts := strings.Split(line, "\t")
		if len(parts) != 3 {
			continue
		}
		path, tmdb, typ := parts[0], parts[1], parts[2]
		if typ == kindMovie {
			gotMovies[extractFolderKey(path, kindMovie)] = tmdb
		} else {
			key := extractFolderKey(path, kindSeries)
			if _, exists := gotSeries[key]; !exists || tmdb != "" {
				gotSeries[key] = tmdb
			}
		}
	}

	report := &LiveAccuracyReport{}
	if len(wantMovies) > 0 {
		mAcc := scoreKindMap(gotMovies, wantMovies)
		enrichUnmatchedMovieReasons(ctx, db, wantMovies, mAcc)
		report.Movies = mAcc
	}
	if len(wantSeries) > 0 {
		report.Series = scoreKindMap(gotSeries, wantSeries)
	}
	return report, nil
}

func scoreKindMap(got, want map[string]string) *LiveAccuracyKind {
	acc := &LiveAccuracyKind{Total: len(want)}
	for _, folder := range slices.Sorted(maps.Keys(want)) {
		exp := want[folder]
		actual := got[folder]
		switch actual {
		case "":
			acc.Unmatched++
		case exp:
			acc.Correct++
		default:
			acc.Wrong++
			if len(acc.WrongExamples) < 15 {
				acc.WrongExamples = append(acc.WrongExamples, fmt.Sprintf("%s -> tmdb:%s (want %s)", folder, actual, exp))
			}
		}
	}
	if acc.Total > 0 {
		acc.CorrectPct = round2(100 * float64(acc.Correct) / float64(acc.Total))
	}
	return acc
}

func parseMovieQueueFailure(detail, fallbackKind, wantID string) (reason string, tieExpectedFirst bool) {
	reason = fallbackKind
	var parsed struct {
		Decision struct {
			Rejection     string `json:"rejection"`
			TopCandidates []struct {
				ProviderIDs map[string]string `json:"provider_ids"`
			} `json:"top_candidates"`
		} `json:"decision"`
	}
	if json.Unmarshal([]byte(detail), &parsed) != nil {
		return reason, false
	}
	if parsed.Decision.Rejection != "" {
		reason = parsed.Decision.Rejection
	}
	if reason == "ambiguous" && wantID != "" && len(parsed.Decision.TopCandidates) > 0 {
		tieExpectedFirst = parsed.Decision.TopCandidates[0].ProviderIDs[providerTMDB] == wantID
	}
	return reason, tieExpectedFirst
}

func enrichUnmatchedMovieReasons(ctx context.Context, db liveSQL, wantMovies map[string]string, acc *LiveAccuracyKind) {
	lines, err := db.queryLines(ctx, `
		SELECT COALESCE(q.failure_kind, ''), COALESCE(q.failure_detail::text, ''), f.file_path
		FROM movie_match_queue q
		JOIN media_files f ON f.id = q.media_file_id
		WHERE q.failure_kind IS NOT NULL AND q.failure_kind <> ''
	`)
	if err != nil || len(lines) == 0 {
		return
	}
	acc.UnmatchedReasons = make(map[string]int)
	for _, line := range lines {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		kind, detail, path := parts[0], parts[1], parts[2]
		folder := extractFolderKey(path, kindMovie)
		reason, tieFirst := parseMovieQueueFailure(detail, kind, wantMovies[folder])
		if tieFirst {
			acc.TieExpectedFirst++
		}
		acc.UnmatchedReasons[reason]++
	}
}

type liveProfiler struct {
	debugURL string
	dir      string
	sem      chan struct{}
	pending  sync.WaitGroup
	mu       sync.Mutex
	files    []string
}

func newLiveProfiler(debugURL, dir string) *liveProfiler {
	return &liveProfiler{
		debugURL: debugURL,
		dir:      dir,
		sem:      make(chan struct{}, 1),
	}
}

func (p *liveProfiler) schedule(runCtx, phaseCtx context.Context, label string, delay time.Duration) {
	if strings.TrimSpace(p.debugURL) == "" || strings.TrimSpace(p.dir) == "" {
		return
	}
	p.pending.Go(func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-phaseCtx.Done():
			return
		case <-runCtx.Done():
			return
		case <-timer.C:
		}
		// Go's pprof endpoint accepts only one CPU profile at a time. Skip the
		// capture if its phase already finished while waiting for the previous
		// phase's capture to release the slot.
		select {
		case p.sem <- struct{}{}:
			defer func() { <-p.sem }()
		case <-phaseCtx.Done():
			return
		case <-runCtx.Done():
			return
		}
		if phaseCtx.Err() != nil || runCtx.Err() != nil {
			return
		}
		captured := capturePprofPair(runCtx, p.debugURL, p.dir, label)
		if len(captured) > 0 {
			p.mu.Lock()
			p.files = append(p.files, captured...)
			p.mu.Unlock()
		}
	})
}

func (p *liveProfiler) wait() []string {
	p.pending.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.files)
}

func capturePprofPair(ctx context.Context, debugURL, outDir, label string) []string {
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return nil
	}
	base := strings.TrimRight(debugURL, "/")
	var saved []string
	for _, spec := range []struct {
		name string
		url  string
		file string
	}{
		{"cpu", base + "/debug/pprof/profile?seconds=15", filepath.Join(outDir, "cpu-"+label+".pb.gz")},
		{"heap", base + "/debug/pprof/heap?gc=1", filepath.Join(outDir, "heap-"+label+".pb.gz")},
	} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, spec.url, nil)
		if err != nil {
			continue
		}
		resp, err := (&http.Client{Timeout: 45 * time.Second}).Do(req)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr == nil && resp.StatusCode == http.StatusOK && len(body) > 0 {
			if os.WriteFile(spec.file, body, 0o600) == nil {
				saved = append(saved, spec.file)
			}
		}
	}
	return saved
}

func dirSizeMiB(path string) float64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return float64(total) / (1024 * 1024)
}

func measureConfigDisk(configDir string) map[string]float64 {
	out := make(map[string]float64)
	for name, rel := range map[string]string{
		"artwork":  filepath.Join("silo", "artwork"),
		"plugins":  filepath.Join("silo", "plugins"),
		"postgres": filepath.Join("postgres", "data"),
		"redis":    filepath.Join("redis", "appendonlydir"),
	} {
		full := filepath.Join(configDir, rel)
		if _, err := os.Stat(full); err == nil {
			out[name] = round1(dirSizeMiB(full))
		}
	}
	return out
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }
func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }
func round3(v float64) float64 { return float64(int64(v*1000+0.5)) / 1000 }

// FormatLiveSummary renders a readable terminal summary for a LiveReport.
func FormatLiveSummary(r *LiveReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Live Benchmark (server=%s, plugins=%s)\n", r.ServerVersion, strings.Join(r.Plugins, ", "))
	fmt.Fprintf(&b, "  Phase 1 Scan+Match:  wall=%.1fs  cpu=%.1fs (%.2f cores)  peak_unrec=%.0fMiB  silo_rss=%.0fMiB  probes=%d (%.1fs)  db_writes=%d\n",
		r.ScanAndMatch.WallS, r.ScanAndMatch.CPUSec, r.ScanAndMatch.AvgCores,
		r.ScanAndMatch.PeakUnreclaimMiB, r.ScanAndMatch.PeakSiloRSSMiB,
		r.ScanAndMatch.ProbeExits, r.ScanAndMatch.ProbeCPUSec, r.ScanAndMatch.DBTuplesWritten)
	fmt.Fprintf(&b, "      catalog: files=%d  movies=%d/%d matched  series=%d/%d matched  episodes=%d (%d owned, %d unowned)  ep_files=%d/%d linked  scan_runs=%d ok / %d failed\n",
		r.ScanSummary.MediaFiles,
		r.ScanSummary.MoviesMatched, r.ScanSummary.MoviesMatched+r.ScanSummary.MoviesUnmatched,
		r.ScanSummary.SeriesMatched, r.ScanSummary.SeriesMatched+r.ScanSummary.SeriesUnmatched,
		r.ScanSummary.EpisodesTotal, r.ScanSummary.EpisodesOwned, r.ScanSummary.EpisodesUnowned,
		r.ScanSummary.EpFilesLinked, r.ScanSummary.EpFilesTotal,
		r.ScanSummary.ScanRunsCompleted, r.ScanSummary.ScanRunsFailed)
	if r.ArtworkCache != nil {
		fmt.Fprintf(&b, "  Phase 2 Artwork:     wall=%.1fs  cpu=%.1fs (%.2f cores)  peak_unrec=%.0fMiB  net_rx=%.1fMiB",
			r.ArtworkCache.WallS, r.ArtworkCache.CPUSec, r.ArtworkCache.AvgCores,
			r.ArtworkCache.PeakUnreclaimMiB, r.ArtworkCache.NetRXMiB)
		if r.Artwork != nil {
			fmt.Fprintf(&b, "  jobs=%d ok/%d fail  disk=%.1fMiB",
				r.Artwork.NonPersonSucceeded, r.Artwork.NonPersonFailed, r.Artwork.ArtworkDiskMiB)
		}
		b.WriteByte('\n')
	}
	if r.People != nil && r.PeoplePhase != nil {
		fmt.Fprintf(&b, "  Phase 3 People:      total=%d  attempted=%d->%d (%.1f/min, est backlog %.0f min)",
			r.People.TotalPeople, r.People.AttemptedBefore, r.People.AttemptedAfter,
			r.People.ObservedPerMin, r.People.EstimatedBacklogMin)
		if r.People.DeferredNullOutcome > 0 {
			fmt.Fprintf(&b, "  deferred_null_outcome=%d", r.People.DeferredNullOutcome)
		}
		fmt.Fprintf(&b, "  cpu=%.1fs (%.2f cores)\n", r.PeoplePhase.CPUSec, r.PeoplePhase.AvgCores)
	}
	if r.NoopRescan != nil {
		fmt.Fprintf(&b, "  Phase 4 No-op Scan:  wall=%.1fs  cpu=%.1fs  probes=%d  db_writes=%d\n",
			r.NoopRescan.WallS, r.NoopRescan.CPUSec, r.NoopRescan.ProbeExits, r.NoopRescan.DBTuplesWritten)
	}
	if r.Accuracy != nil {
		if m := r.Accuracy.Movies; m != nil {
			fmt.Fprintf(&b, "  Accuracy Movies:     %d/%d correct (%.2f%%), %d wrong, %d unmatched (ties with #1 expected: %d)\n",
				m.Correct, m.Total, m.CorrectPct, m.Wrong, m.Unmatched, m.TieExpectedFirst)
		}
		if s := r.Accuracy.Series; s != nil {
			fmt.Fprintf(&b, "  Accuracy Series:     %d/%d correct (%.2f%%), %d wrong, %d unmatched\n",
				s.Correct, s.Total, s.CorrectPct, s.Wrong, s.Unmatched)
		}
	}
	if len(r.PprofFiles) > 0 {
		fmt.Fprintf(&b, "  Pprof captures:      %s\n", strings.Join(r.PprofFiles, ", "))
	}
	return b.String()
}
