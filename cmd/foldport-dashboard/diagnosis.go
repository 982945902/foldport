package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"sync"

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
	Request  string         `json:"request"`
	Previous string         `json:"previous"`
	Session  string         `json:"session_hash"`
	Response string         `json:"response_hash"`
	Branch   bool           `json:"branch_changed"`
	Ingress  changeEvidence `json:"ingress"`
	Egress   changeEvidence `json:"egress"`
}
type transportEvidence struct {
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
func (d *dashboard) diagnose(ctx context.Context, session string, steps []promptstats.Step) map[string]diagnosis {
	if len(steps) == 0 {
		return nil
	}
	cfg := d.evalConfig(0)
	logs := &d.evidence
	logs.Lock()
	defer logs.Unlock()
	logs.traces.refresh(ctx, cfg.LogPath, parseTrace)
	logs.usage.refresh(ctx, cfg.MagpieUsagePath, parseTransport)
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
