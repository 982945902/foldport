package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"foldport/internal/promptstats"
)

type fold struct {
	Ref           string `json:"ref"`
	Topic         string `json:"topic"`
	Preview       string `json:"preview,omitempty"`
	SummaryBytes  int64  `json:"summaryBytes"`
	OriginalBytes *int64 `json:"originalBytes"`
	Original      string `json:"original"`
	State         string `json:"state,omitempty"`
}

type detail struct {
	ArchiveEntries int64  `json:"archiveEntries"`
	ImportedViews  int64  `json:"importedViews"`
	Checkpoints    int64  `json:"checkpoints"`
	JevFull        int64  `json:"jevFull"`
	JevPointer     int64  `json:"jevPointer"`
	Native         []fold `json:"native"`
	Imported       []fold `json:"imported"`
}

type promptContext struct {
	promptstats.Snapshot
	FirstAt          time.Time                `json:"firstAt"`
	Requests         int64                    `json:"requests"`
	TotalSavedTokens int64                    `json:"totalSavedTokens"`
	SideRequests     []promptstats.SideMetric `json:"sideRequests"`
}

var storageGroup = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func (d *dashboard) serveDetail(w http.ResponseWriter, r *http.Request) {
	s := d.find(r.PathValue("key"))
	if s == nil || !storageGroup.MatchString(s.Group) {
		http.NotFound(w, r)
		return
	}
	out := detail{Native: []fold{}, Imported: []fold{}}
	if s.Archive {
		path := filepath.Join(d.state, "groups", s.Group, "archive.sqlite")
		if err := readDetail(r.Context(), path, s.ID, &out); err != nil {
			log.Printf("dashboard detail: %v", err)
			http.Error(w, "archive detail unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	writeJSON(w, out)
}

func (d *dashboard) serveSteps(w http.ResponseWriter, r *http.Request) {
	s := d.find(r.PathValue("key"))
	if s == nil || !storageGroup.MatchString(s.Group) {
		http.NotFound(w, r)
		return
	}
	db, err := d.openPromptMetrics()
	var data any
	if err == nil {
		defer db.Close()
		if id := r.PathValue("id"); id != "" {
			data, err = promptstats.ReadDetail(r.Context(), db, s.Group, s.ID, id)
		} else {
			var timeline promptstats.Timeline
			timeline, err = promptstats.ReadTimeline(r.Context(), db, s.Group, s.ID)
			if err == nil {
				var recovered []recoveredUsage
				diagnostics := d.diagnose(r.Context(), s.ID, timeline.Steps, &recovered)
				data = struct {
					promptstats.Timeline
					Diagnostics map[string]diagnosis `json:"diagnostics,omitempty"`
					Recovered   []recoveredUsage     `json:"recovered,omitempty"`
				}{timeline, diagnostics, recovered}
			}
		}
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("dashboard steps: %v", err)
		http.Error(w, "context steps unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, data)
}

func (d *dashboard) serveReplay(w http.ResponseWriter, r *http.Request) {
	s := d.find(r.PathValue("key"))
	if s == nil || !storageGroup.MatchString(s.Group) {
		http.NotFound(w, r)
		return
	}
	db, err := d.openPromptMetrics()
	var body []byte
	if err == nil {
		defer db.Close()
		body, err = promptstats.ReadReplay(r.Context(), db, s.Group, s.ID, r.PathValue("id"))
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("dashboard replay: %v", err)
		http.Error(w, "context replay unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="foldport-request.json"`)
	_, _ = w.Write(body)
}

func (d *dashboard) servePromptContext(w http.ResponseWriter, r *http.Request) {
	s := d.find(r.PathValue("key"))
	if s == nil || !storageGroup.MatchString(s.Group) {
		http.NotFound(w, r)
		return
	}
	metrics, err := d.readPromptContext(r.Context(), s.Group, s.ID)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("dashboard prompt context: %v", err)
		http.Error(w, "context metrics unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, metrics)
}

func (d *dashboard) readPromptContext(ctx context.Context, group, id string) (*promptContext, error) {
	db, err := d.openPromptMetrics()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var out promptContext
	var firstAt int64
	var body []byte
	err = db.QueryRowContext(ctx, `SELECT first_at, requests, total_saved_tokens, snapshot
		FROM prompt_metrics WHERE storage_group=? AND session=?`, group, id).
		Scan(&firstAt, &out.Requests, &out.TotalSavedTokens, &body)
	switch {
	case err == nil:
		if err := json.Unmarshal(body, &out.Snapshot); err != nil {
			return nil, err
		}
		out.FirstAt = time.Unix(0, firstAt).UTC()
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	sideRequests, sideErr := promptstats.ReadSideMetrics(ctx, db, id)
	if sideErr != nil {
		return nil, sideErr
	}
	if errors.Is(err, sql.ErrNoRows) && len(sideRequests) == 0 {
		return nil, err
	}
	out.SideRequests = sideRequests
	return &out, nil
}

func readDetail(ctx context.Context, path, id string, out *detail) error {
	db, err := openReader(path)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMicro()
	err = tx.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(kind='bili-ccr'),0), coalesce(sum(kind='bili-checkpoint-state'),0)
		FROM archive_entries WHERE session=?1 AND (expires IS NULL OR expires>?2)`, id, now).
		Scan(&out.ArchiveEntries, &out.ImportedViews, &out.Checkpoints)
	if err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `SELECT coalesce(sum(e.id IS NULL),0), count(e.id)
		FROM jev_views v LEFT JOIN archive_entries e ON e.session=v.session AND e.ref=v.ref
		AND v.ref<>'' AND (e.expires IS NULL OR e.expires>?2)
		WHERE v.session=?1 AND (v.expires IS NULL OR v.expires>?2)`, id, now).
		Scan(&out.JevFull, &out.JevPointer)
	if err != nil {
		return err
	}
	out.Native, err = readFolds(ctx, tx, nativeFolds, id, now)
	if err != nil {
		return err
	}
	out.Imported, err = readFolds(ctx, tx, importedFolds, id, now)
	return err
}

const nativeFolds = `SELECT e.ref,s.topic,CASE WHEN trim(s.topic)='' THEN substr(s.summary,1,160) ELSE '' END,length(cast(s.summary AS blob)),length(cast(e.body AS blob)),e.kind,''
	FROM history_summaries s JOIN archive_entries e ON e.session=s.session AND e.ref=s.ref
	WHERE s.session=?1 AND e.kind='history_block' AND (e.expires IS NULL OR e.expires>?2)
	ORDER BY s.rowid DESC`

const importedFolds = `SELECT s.ref,coalesce(json_extract(m.body,'$.topic'),''),
	CASE WHEN trim(coalesce(json_extract(m.body,'$.topic'),''))='' THEN substr(s.body,1,160) ELSE '' END,
	length(cast(s.body AS blob)),
	length(cast(o.body AS blob)),coalesce(o.kind,''),
	CASE json_type(m.body,'$.active') WHEN 'true' THEN 'active' WHEN 'false' THEN 'inactive' ELSE '' END
	FROM archive_entries s
	LEFT JOIN archive_entries m ON m.session=s.session AND m.ref=s.ref||':metadata' AND m.kind='bili-block-record'
	LEFT JOIN archive_entries o ON o.session=s.session AND o.ref=s.ref||':full' AND o.kind IN ('bili-original','bili-reconstructed')
	AND (o.expires IS NULL OR o.expires>?2)
	WHERE s.session=?1 AND s.kind='bili-summary' AND (s.expires IS NULL OR s.expires>?2) ORDER BY s.id DESC`

func foldPreview(raw string) string {
	text := strings.Join(strings.Fields(raw), " ")
	if text == "" {
		return ""
	}
	const maxRunes = 48
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	return strings.TrimRight(string(runes[:maxRunes]), " ,;:.，；：。") + "…"
}

func readFolds(ctx context.Context, tx *sql.Tx, query, id string, now int64) ([]fold, error) {
	rows, err := tx.QueryContext(ctx, query, id, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []fold{}
	for rows.Next() {
		var f fold
		var rawPreview string
		if err := rows.Scan(&f.Ref, &f.Topic, &rawPreview, &f.SummaryBytes, &f.OriginalBytes, &f.Original, &f.State); err != nil {
			return nil, err
		}
		f.Topic = strings.TrimSpace(f.Topic)
		if f.Topic == "" {
			f.Preview = foldPreview(rawPreview)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
