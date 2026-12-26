package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"foldport/internal/promptstats"
)

type dashboard struct {
	state, omp, routes, health string
	evalLog, magpieUsage       string
	mu                         sync.Mutex
	refreshing                 bool
	cached                     overview
	bindings                   map[string]bindingShard // Owned by the refresh worker.
	evidence                   evidenceLogs
	evalMu                     sync.Mutex
	evalCache                  map[string]evalCacheEntry
}

type overview struct {
	At            time.Time  `json:"at"`
	Proxy         string     `json:"proxy"`
	Generation    uint64     `json:"generation,omitempty"`
	OMPObserved   bool       `json:"ompObserved"`
	BindingsReady bool       `json:"bindingsReady"`
	Issues        []string   `json:"issues"`
	Sessions      []*session `json:"sessions"`

	ompObservedAt time.Time
}

type session struct {
	Key         string `json:"key"`
	ID          string `json:"id,omitempty"`
	Title       string `json:"title,omitempty"`
	Project     string `json:"project,omitempty"`
	Group       string `json:"group"`
	Profile     string `json:"profile,omitempty"`
	PID         int    `json:"pid,omitempty"`
	Model       string `json:"model,omitempty"`
	Native      int    `json:"native"`
	Archive     bool   `json:"archive"`
	OMP         bool   `json:"omp"`
	SavedTokens *int64 `json:"savedTokens,omitempty"`
}

const snapshotInterval = 15 * time.Second
const ompObservationMaxAge = time.Minute

// Requests share the last complete inventory while one worker refreshes it.
// A closed dashboard does not keep scanning the archive in the background.
func (d *dashboard) snapshot() overview {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.refreshing && time.Since(d.cached.At) >= snapshotInterval {
		d.refreshing = true
		go d.refresh()
	}
	if d.cached.At.IsZero() {
		return overview{Proxy: "loading", Issues: []string{}, Sessions: []*session{}}
	}
	return d.cached
}

func (d *dashboard) refresh() {
	d.mu.Lock()
	previous := d.cached
	d.mu.Unlock()
	if previous.At.IsZero() {
		previous = d.collect(nil, false, nil)
		d.publish(previous)
	}
	bindings := d.readBindings(len(previous.Sessions))
	out := d.collect(bindings, true, &previous)
	d.mu.Lock()
	d.cached = out
	d.refreshing = false
	d.mu.Unlock()
}

func (d *dashboard) publish(out overview) {
	d.mu.Lock()
	d.cached = out
	d.mu.Unlock()
}

type bindingShard struct {
	mtime time.Time
	rows  []session
}

func (d *dashboard) readBindings(capacity int) map[string]*session {
	root := filepath.Join(d.state, "sessions")
	dirs, err := os.ReadDir(root)
	if err == nil {
		shards := make(map[string]bindingShard, len(dirs))
		// Foldport publishes binding files with link or rename, which updates
		// the parent directory. Unchanged shards need only a metadata lookup.
		for _, dir := range dirs {
			name := dir.Name()
			if !dir.IsDir() || len(name) != 2 {
				continue
			}
			shard := d.bindings[name]
			if info, err := dir.Info(); err == nil && !shard.mtime.Equal(info.ModTime()) {
				shard = readBindingShard(filepath.Join(root, name), name, info.ModTime(), shard)
			}
			shards[name] = shard
		}
		d.bindings = shards
	} else if !os.IsNotExist(err) {
		log.Printf("dashboard bindings: %v", err)
	} else {
		d.bindings = nil
	}
	bindings := make(map[string]*session, capacity)
	for _, shard := range d.bindings {
		for _, row := range shard.rows {
			binding := row
			bindings[binding.Key] = &binding
		}
	}
	return bindings
}

func readBindingShard(path, name string, mtime time.Time, previous bindingShard) bindingShard {
	files, err := os.ReadDir(path)
	if err != nil {
		return previous
	}
	shard := bindingShard{mtime: mtime, rows: make([]session, 0, len(files))}
	for _, file := range files {
		key, ok := strings.CutSuffix(file.Name(), ".json")
		if !ok || len(key) != 64 || key[:2] != name {
			continue
		}
		var binding struct{ Group, Profile string }
		if readMetadata(filepath.Join(path, file.Name()), &binding) != nil {
			shard.mtime = time.Time{} // Retry this shard on the next refresh.
			continue
		}
		if storageGroup.MatchString(binding.Group) && binding.Profile != "" {
			shard.rows = append(shard.rows, session{Key: key, Group: binding.Group, Profile: binding.Profile})
		}
	}
	return shard
}

func (d *dashboard) collect(byKey map[string]*session, bindingsReady bool, previous *overview) overview {
	ctx := context.Background()
	if byKey == nil {
		byKey = make(map[string]*session)
	}
	groups, err := filepath.Glob(filepath.Join(d.state, "groups", "*", "archive.sqlite"))
	out := overview{BindingsReady: bindingsReady, Issues: []string{}, Sessions: []*session{}}
	if err != nil || len(groups) == 0 {
		out.Issues = append(out.Issues, "未找到分组归档库")
	}
	out.Proxy, out.Generation = proxyHealth(ctx, d.health)
	if !bindingsReady {
		out.Issues = append(out.Issues, "正在读取会话绑定，归档可先查看")
	}
	for _, path := range groups {
		group := filepath.Base(filepath.Dir(path))
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := archiveSessions(readCtx, path, group, byKey)
		cancel()
		if err != nil {
			log.Printf("dashboard archive %s: %v", group, err)
			out.Issues = append(out.Issues, "存储组 "+group+" 的归档状态暂时不可读")
			if previous != nil {
				for _, row := range previous.Sessions {
					if row.Group != group || !row.Archive {
						continue
					}
					s := byKey[row.Key]
					if s == nil {
						s = &session{Key: row.Key, Group: group}
						byKey[row.Key] = s
					}
					s.ID, s.Archive, s.Native = row.ID, true, row.Native
				}
			}
		}
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	metricsErr := d.readPromptTotals(readCtx, byKey)
	cancel()
	if metricsErr != nil && !errors.Is(metricsErr, os.ErrNotExist) {
		log.Printf("dashboard prompt totals: %v", metricsErr)
	}
	if d.omp != "" {
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := ompMetadata(readCtx, d.omp, byKey)
		cancel()
		if err != nil {
			log.Printf("dashboard OMP metadata: %v", err)
			out.Issues = append(out.Issues, "OMP 标题或项目索引暂时不可读")
		}
		out.setOMPObservation(byKey, previous, openOMP(ctx, byKey), time.Now())
	}
	if d.routes != "" {
		receipts, _ := filepath.Glob(filepath.Join(d.routes, "*.json"))
		for _, path := range receipts {
			var receipt struct {
				Owner, Model, Provider string
				PID                    int
			}
			if readMetadata(path, &receipt) != nil || receipt.Provider != "foldport" {
				continue
			}
			s := byKey[sessionKey(receipt.Owner)]
			if s != nil {
				s.ID, s.OMP = receipt.Owner, true
				if s.PID != 0 && s.PID == receipt.PID {
					s.Model = receipt.Model
				}
			}
		}
	}
	for _, s := range byKey {
		out.Sessions = append(out.Sessions, s)
	}
	slices.SortFunc(out.Sessions, func(a, b *session) int {
		if (a.PID != 0) != (b.PID != 0) {
			if a.PID != 0 {
				return -1
			}
			return 1
		}
		if n := strings.Compare(b.ID, a.ID); n != 0 {
			return n
		}
		return strings.Compare(a.Key, b.Key)
	})
	out.At = time.Now()
	return out
}

func sessionKey(id string) string {
	hash := sha256.Sum256([]byte(id))
	return hex.EncodeToString(hash[:])
}

func readMetadata(path string, value any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewDecoder(io.LimitReader(f, 8192)).Decode(value)
}

func openReader(path string) (*sql.DB, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&_query_only=on&_busy_timeout=1500"}
	return sql.Open("sqlite3", u.String())
}

func (d *dashboard) openPromptMetrics() (*sql.DB, error) {
	path := filepath.Join(d.state, promptstats.Filename)
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	return openReader(path)
}

func (d *dashboard) readPromptTotals(ctx context.Context, byKey map[string]*session) error {
	db, err := d.openPromptMetrics()
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT storage_group, session, total_saved_tokens FROM prompt_metrics`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var group, id string
		var total int64
		if err := rows.Scan(&group, &id, &total); err != nil {
			return err
		}
		key := sessionKey(id)
		s := byKey[key]
		if s == nil {
			s = &session{Key: key, Group: group}
			byKey[key] = s
		}
		if s.Group == group {
			s.ID, s.SavedTokens = id, &total
		}
	}
	return rows.Err()
}

func archiveSessions(ctx context.Context, path, group string, byKey map[string]*session) error {
	db, err := openReader(path)
	if err != nil {
		return err
	}
	defer db.Close()
	// Seek to the next session in the covering index instead of scanning all
	// archive entries, which are mostly rows from the same few hundred sessions.
	rows, err := db.QueryContext(ctx, `WITH RECURSIVE owners(session) AS (
		SELECT min(session) FROM archive_entries
		UNION ALL SELECT (SELECT min(e.session) FROM archive_entries e WHERE e.session>owners.session)
		FROM owners WHERE session IS NOT NULL
	) SELECT session, 0 FROM owners WHERE session IS NOT NULL
	UNION ALL SELECT s.session, count(*) FROM history_summaries s JOIN archive_entries e ON e.session=s.session AND e.ref=s.ref
	WHERE e.kind='history_block' AND (e.expires IS NULL OR e.expires>?) GROUP BY s.session`, time.Now().UnixMicro())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var folds int
		if err := rows.Scan(&id, &folds); err != nil {
			return err
		}
		key := sessionKey(id)
		s := byKey[key]
		if s == nil {
			s = &session{Key: key, Group: group}
			byKey[key] = s
		}
		if s.Group == group {
			s.ID, s.Archive = id, true
			s.Native += folds
		}
	}
	return rows.Err()
}

func ompMetadata(ctx context.Context, dir string, byKey map[string]*session) error {
	history, err := openReader(filepath.Join(dir, "history.db"))
	if err != nil {
		return err
	}
	defer history.Close()
	rows, err := history.QueryContext(ctx, `SELECT session_id, title FROM session_titles WHERE typeof(title)='text'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, title string
		if err := rows.Scan(&id, &title); err != nil {
			return err
		}
		if s := byKey[sessionKey(id)]; s != nil {
			s.ID, s.Title, s.OMP = id, title, true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	transcripts, err := openReader(filepath.Join(dir, "transcripts.db"))
	if err != nil {
		return err
	}
	defer transcripts.Close()
	files, err := transcripts.QueryContext(ctx, `SELECT session_id, cwd FROM files WHERE session_id IS NOT NULL AND cwd IS NOT NULL ORDER BY indexed`)
	if err != nil {
		return err
	}
	defer files.Close()
	for files.Next() {
		var id, cwd string
		if err := files.Scan(&id, &cwd); err != nil {
			return err
		}
		if s := byKey[sessionKey(id)]; s != nil {
			s.ID, s.Project, s.OMP = id, cwd, true
		}
	}
	return files.Err()
}

func (o *overview) setOMPObservation(byKey map[string]*session, previous *overview, observed bool, now time.Time) {
	if observed {
		o.OMPObserved, o.ompObservedAt = true, now
		return
	}
	if previous == nil || !previous.OMPObserved || now.Sub(previous.ompObservedAt) >= ompObservationMaxAge {
		o.Issues = append(o.Issues, "OMP 进程状态暂时不可读")
		return
	}
	for _, row := range previous.Sessions {
		if s := byKey[row.Key]; row.OMP && s != nil {
			s.ID, s.OMP, s.PID = row.ID, true, row.PID
		}
	}
	o.OMPObserved, o.ompObservedAt = true, previous.ompObservedAt
	o.Issues = append(o.Issues, "OMP 状态刷新失败，显示 "+o.ompObservedAt.Format("15:04:05")+" 的观测结果")
}

var sessionFile = regexp.MustCompile(`^n.*/agent/sessions/[^/]+/[^/]+_([0-9a-fA-F-]{36})\.jsonl$`)
var sessionOwnerFile = regexp.MustCompile(`^n.*/run/session-owners/([0-9a-fA-F-]{36})\.lock$`)

func openOMP(ctx context.Context, byKey map[string]*session) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var stderr strings.Builder
	// Tern launches omp/versions/<version>, so macOS reports the version as COMMAND.
	cmd := exec.CommandContext(ctx, "lsof", "-nP", "-c", "omp", "-c", `/^[0-9]+\.[0-9]+\.[0-9]+/`, "-Fpcfn")
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if ctx.Err() != nil || !ok || exit.ExitCode() != 1 || stderr.Len() != 0 {
			log.Printf("dashboard OMP lsof: %v (context: %v, stderr: %q)", err, ctx.Err(), strings.TrimSpace(stderr.String()))
			return false
		}
		// lsof exits with 1 for a selector that matches no processes.
	}
	applyOpenOMP(string(data), byKey)
	return true
}

func applyOpenOMP(fields string, byKey map[string]*session) {
	// An OMP process can close its journal while retaining the ownership lock.
	// Prefer that lock's PID if a different process has the journal open.
	owners := make(map[*session]bool)
	var pid int
	var command string
	var executable, accepted bool
	for rest := fields; rest != ""; {
		var line string
		line, rest, _ = strings.Cut(rest, "\n")
		if strings.HasPrefix(line, "p") {
			pid, _ = strconv.Atoi(line[1:])
			command, executable, accepted = "", false, false
			continue
		}
		if strings.HasPrefix(line, "c") {
			command = line[1:]
			accepted = command == "omp"
			continue
		}
		if strings.HasPrefix(line, "f") {
			executable = line == "ftxt"
			continue
		}
		if !accepted && executable && strings.HasPrefix(line, "n") && strings.HasSuffix(line, "/omp/versions/"+command) {
			accepted = true
		}
		if !accepted || pid <= 0 || !strings.HasPrefix(line, "n") {
			continue
		}
		match := sessionOwnerFile.FindStringSubmatch(line)
		owner := match != nil
		if !owner {
			match = sessionFile.FindStringSubmatch(line)
		}
		if match == nil {
			continue
		}
		if s := byKey[sessionKey(match[1])]; s != nil && (owner || !owners[s]) {
			s.ID, s.OMP, s.PID = match[1], true, pid
			if owner {
				owners[s] = true
			}
		}
	}
}

func proxyHealth(ctx context.Context, address string) (string, uint64) {
	if address == "" {
		return "disabled", 0
	}
	client := http.Client{
		Timeout:       time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "offline", 0
	}
	res, err := client.Do(req)
	if err != nil {
		return "offline", 0
	}
	defer res.Body.Close()
	var health struct{ Generation uint64 }
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&health) != nil {
		return "offline", 0
	}
	return "online", health.Generation
}

func (d *dashboard) find(key string) *session {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.cached.Sessions {
		if s.Key == key {
			return s
		}
	}
	return nil
}
