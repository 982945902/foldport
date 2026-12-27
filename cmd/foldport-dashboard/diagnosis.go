package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"sync"
	"time"

	"foldport/internal/promptstats"
)

type changeEvidence struct {
	Change   string   `json:"change"`
	First    int      `json:"first_item,omitempty"`
	From     string   `json:"from,omitempty"`
	To       string   `json:"to,omitempty"`
	Controls []string `json:"controls,omitempty"`
	Estimate int      `json:"estimated_tokens_before_item"`
}
type requestEvidence struct {
	At       time.Time      `json:"at"`
	Input    *int64         `json:"input"`
	Cached   *int64         `json:"cached"`
	Failed   bool           `json:"-"`
	Request  string         `json:"request"`
	Previous string         `json:"previous"`
	Session  string         `json:"session_hash"`
	Response string         `json:"response_hash"`
	Branch   bool           `json:"branch_changed"`
	Ingress  changeEvidence `json:"ingress"`
	Egress   changeEvidence `json:"egress"`
}
type transportEvidence struct {
	Uncached *int64 `json:"in"`
	Cached   *int64 `json:"cache_read"`
	Session  string `json:"session"`
	Response string `json:"response_id"`
	Account  string `json:"providerAccount"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Effort   string `json:"effort"`
	Up       *int64 `json:"up_bytes"`
	WS       *bool  `json:"ws"`
	Status   int    `json:"status"`
}
type diagnosis struct {
	Ingress        *changeEvidence `json:"ingress,omitempty"`
	Egress         *changeEvidence `json:"egress,omitempty"`
	Branch         bool            `json:"branchChanged,omitempty"`
	Matched        bool            `json:"matched,omitempty"`
	Up             *int64          `json:"upBytes,omitempty"`
	WS             *bool           `json:"ws,omitempty"`
	AccountChanged *bool           `json:"accountChanged,omitempty"`
	ModelChanged   *bool           `json:"modelChanged,omitempty"`
	EffortChanged  *bool           `json:"effortChanged,omitempty"`
}

// Index only complete records. Rebuild the bounded tail on rotation or truncation.
type evidenceIndex[T any] struct {
	file   os.FileInfo
	offset int64
	rows   map[string]T
	order  []string
}

func (idx *evidenceIndex[T]) refresh(ctx context.Context, path string, parse func([]byte) (string, T)) {
	f, err := os.Open(path)
	if err != nil {
		*idx = evidenceIndex[T]{}
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}
	skip := false
	if idx.file == nil || !os.SameFile(idx.file, info) || info.Size() < idx.offset {
		*idx = evidenceIndex[T]{file: info, rows: make(map[string]T), offset: max(0, info.Size()-(8<<20))}
		skip = idx.offset > 0
	}
	if idx.offset == info.Size() {
		return
	}
	if _, err = f.Seek(idx.offset, 0); err != nil {
		return
	}
	reader := bufio.NewReaderSize(f, 128<<10)
	for ctx.Err() == nil {
		line, err := reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			idx.offset += int64(len(line))
			skip = true
			continue
		}
		if err != nil {
			return
		}
		idx.offset += int64(len(line))
		if skip {
			skip = false
			continue
		}
		id, row := parse(line)
		if id == "" {
			continue
		}
		if _, ok := idx.rows[id]; !ok {
			if len(idx.order) >= 8192 {
				delete(idx.rows, idx.order[0])
				idx.order = idx.order[1:]
			}
			idx.order = append(idx.order, id)
		} else {
			var ambiguous T
			row = ambiguous
		}
		idx.rows[id] = row
	}
}
func parseTrace(line []byte) (string, requestEvidence) {
	var t requestEvidence
	if _, tail, ok := bytes.Cut(line, []byte(" record context metrics for request ")); ok && len(tail) > 24 && tail[24] == ':' {
		return "failed:" + string(tail[:24]), requestEvidence{Failed: true}
	}
	_, raw, ok := bytes.Cut(line, []byte(" foldport prefix_trace "))
	if !ok || json.Unmarshal(raw, &t) != nil || len(t.Request) != 24 {
		return "", t
	}
	return t.Request, t
}
func parseTransport(line []byte) (string, transportEvidence) {
	var t transportEvidence
	if json.Unmarshal(line, &t) != nil || t.Response == "" || t.Status != 200 || t.Session == "" {
		return "", t
	}
	id := sessionKey(t.Response)[:32]
	t.Response = ""
	if t.Account != "" {
		t.Account = sessionKey(t.Account)
	}
	return id, t
}

type evidenceLogs struct {
	sync.Mutex
	traces evidenceIndex[requestEvidence]
	usage  evidenceIndex[transportEvidence]
}

func changed(a, b string) *bool {
	if a == "" || b == "" {
		return nil
	}
	different := a != b
	return &different
}

type recoveredUsage struct {
	ID     string    `json:"id"`
	At     time.Time `json:"at"`
	Input  int64     `json:"input"`
	Cached int64     `json:"cached"`
	Change string    `json:"change,omitempty"`
	First  int       `json:"first,omitempty"`
	From   string    `json:"from,omitempty"`
	To     string    `json:"to,omitempty"`
}

// Only recover the missing link between two retained steps. Never write estimated
// fields or mutate cumulative counters from partial logs.
func (logs *evidenceLogs) missing(session string, steps []promptstats.Step) []recoveredUsage {
	if len(steps) < 2 {
		return nil
	}
	key := sessionKey(session)[:32]
	var gaps []recoveredUsage
	for i := 1; i < len(steps); i++ {
		left, right := steps[i-1], steps[i]
		next := logs.traces.rows[right.ID]
		if next.Session != key || next.Previous == "" || next.Previous == left.ID {
			continue
		}
		start := len(gaps)
		for next.Previous != left.ID {
			t := logs.traces.rows[next.Previous]
			u := logs.usage.rows[t.Response]
			if t.Session != key || !t.At.After(left.At) || !t.At.Before(next.At) || !logs.traces.rows["failed:"+t.Request].Failed ||
				u.Session != session || t.Input == nil || t.Cached == nil || u.Cached == nil || u.Uncached == nil ||
				*t.Cached < 0 || *t.Input < *t.Cached || *t.Cached != *u.Cached || *t.Input-*t.Cached != *u.Uncached {
				gaps = gaps[:start]
				break
			}
			gaps = append(gaps, recoveredUsage{t.Request, t.At, *t.Input, *t.Cached, t.Egress.Change, t.Egress.First, t.Egress.From, t.Egress.To})
			next = t
		}
	}
	return gaps
}

func (d *dashboard) diagnose(ctx context.Context, session string, steps []promptstats.Step, recovered *[]recoveredUsage) map[string]diagnosis {
	if len(steps) == 0 {
		return nil
	}
	cfg := d.evalConfig(0)
	logs := &d.evidence
	logs.Lock()
	defer logs.Unlock()
	logs.traces.refresh(ctx, cfg.LogPath, parseTrace)
	logs.usage.refresh(ctx, cfg.MagpieUsagePath, parseTransport)
	*recovered = logs.missing(session, steps)
	key := sessionKey(session)[:32]
	out := make(map[string]diagnosis)
	var previous transportEvidence
	for i, step := range steps {
		t := logs.traces.rows[step.ID]
		u := logs.usage.rows[t.Response]
		if t.Session != key || u.Session != session {
			u = transportEvidence{}
		}
		var v diagnosis
		if t.Session == key {
			if u.Session != "" {
				v.Matched = true
				v.Up = u.Up
				v.WS = u.WS
			}
			if i > 0 && t.Previous == steps[i-1].ID && t.Egress.Change != "" {
				v.Ingress = &t.Ingress
				v.Egress = &t.Egress
				v.Branch = t.Branch
				if previous.Provider != "" && u.Provider != "" {
					if previous.Model != "" && u.Model != "" {
						v.ModelChanged = changed(previous.Provider+"/"+previous.Model, u.Provider+"/"+u.Model)
					}
					v.AccountChanged = changed(previous.Account, u.Account)
					v.EffortChanged = changed(previous.Effort, u.Effort)
				}
			}
			out[step.ID] = v
		}
		previous = u
	}
	return out
}
