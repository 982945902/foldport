package recall

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
	"foldport/internal/pluginrt"
	"foldport/internal/scoped"
)

// This lookup is optional context, not a model tool invocation. A missing
// citation is a normal miss and must not open a ticket or fall back to search.
func registerMemoryEvidence(h pluginrt.Host, a *scoped.Archive) error {
	return h.Endpoint("recall.memory_evidence", func(route pluginrt.Route) (http.Handler, error) {
		if route.Workflow != "" {
			return nil, errors.New("recall.memory_evidence does not take a workflow")
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Hints []string `json:"hints"`
				Items []struct {
					Ref   string   `json:"ref"`
					Terms []string `json:"terms"`
				} `json:"items"`
			}
			call := readMemoryRequest(w, r, &req)
			if call == nil {
				return
			}
			if len(req.Items) == 0 || len(req.Items) > 4 || len(req.Hints) > 12 {
				http.Error(w, "expected 1 to 4 citations", http.StatusBadRequest)
				return
			}
			seen := make(map[string]bool, len(req.Items))
			for _, item := range req.Items {
				if len(item.Ref) != 25 || !strings.HasPrefix(item.Ref, "fp_") || !ompwire.ValidEntryID(item.Ref) || seen[item.Ref] || len(item.Terms) == 0 || len(item.Terms) > 12 {
					http.Error(w, "invalid citation", http.StatusBadRequest)
					return
				}
				seen[item.Ref] = true
				for _, term := range item.Terms {
					if len(term) < 2 || len(term) > 64 || strings.TrimSpace(term) == "" {
						http.Error(w, "invalid citation term", http.StatusBadRequest)
						return
					}
				}
			}
			store, err := a.Store(call)
			if err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 300*time.Millisecond)
			defer cancel()
			out := make([]citation, 0, len(req.Items))
			for _, item := range req.Items {
				page, err := store.ReadPage(ctx, call.Session, item.Ref, 0, 256<<10)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil || ctx.Err() != nil {
					break
				}
				if page.UpstreamIncomplete {
					continue
				}
				if hit := matchingLine(page, item.Terms, req.Hints); hit.Line != 0 {
					out = append(out, hit)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		}), nil
	})
}

// Line numbers are relative to the decoded text. Item and part are one-based
// positions in a history block or text array, omitted for a plain original.
type citation struct {
	Ref    string `json:"ref"`
	Source string `json:"source"`
	Item   int    `json:"item,omitempty"`
	Part   int    `json:"part,omitempty"`
	Line   int    `json:"line"`
	Text   string `json:"text"`
}

var diagnostic = regexp.MustCompile(`(?i)\b(fail(?:ed|ure)?|error|pass(?:ed)?|expected|actual|assert(?:ion)?|mismatch|test\w*)\b|失败|实测|用例|断言|期望|实际|测试`)

func matchingLine(page archive.Page, terms, hints []string) citation {
	var best citation
	bestScore := 0
	visit := func(source string, item, part int, text string) {
		for line := 1; text != ""; line++ {
			var raw string
			raw, text, _ = strings.Cut(text, "\n")
			raw = strings.TrimSuffix(raw, "\r")
			if raw == "" || len(raw) > 512 || strings.HasPrefix(raw, "[Foldport ") || !utf8.ValidString(raw) {
				continue
			}
			lower := strings.ToLower(raw)
			score := 0
			for _, term := range terms {
				if strings.Contains(lower, term) {
					score++
				}
			}
			if score == 0 {
				continue
			}
			// A repeated conclusion can match every word of the note. Give
			// primary observations priority, then break ties with the question.
			score = min(score, 4)
			if source == "tool" {
				score += 5
			}
			if diagnostic.MatchString(raw) {
				score += 4
			}
			for _, hint := range hints {
				if len(hint) >= 2 && len(hint) <= 64 && strings.Contains(lower, hint) {
					score += 2
				}
			}
			if score > bestScore {
				bestScore = score
				best = citation{page.Ref, source, item, part, line, raw}
			}
		}
	}
	switch page.Kind {
	case "tool", "tool_output", "assistant", "user":
		text := page.Text
		if page.Next != 0 {
			text = text[:strings.LastIndexByte(text, '\n')+1]
		}
		source := page.Kind
		if source == "tool_output" {
			source = "tool"
		}
		visit(source, 0, 0, text)
	case "tool_parts", "history_block":
		if page.Next != 0 {
			return citation{}
		}
		parts := func(source string, item int, raw json.RawMessage) {
			var text string
			if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &text) == nil {
				visit(source, item, 0, text)
				return
			}
			var blocks []struct{ Type, Text string }
			if json.Unmarshal(raw, &blocks) == nil {
				for i, block := range blocks {
					if block.Type == "text" || block.Type == "input_text" || block.Type == "output_text" {
						visit(source, item, i+1, block.Text)
					}
				}
			}
		}
		if page.Kind == "tool_parts" {
			parts("tool", 0, []byte(page.Text))
			break
		}
		var items []struct {
			Type, Role, Phase string
			Content, Output   json.RawMessage
		}
		if json.Unmarshal([]byte(page.Text), &items) == nil {
			for i, item := range items {
				switch {
				case item.Type == "function_call_output":
					parts("tool", i+1, item.Output)
				case (item.Type == "" || item.Type == "message") && item.Role == "assistant" && item.Phase != "commentary":
					parts("assistant", i+1, item.Content)
				}
			}
		}
	}
	return best
}
