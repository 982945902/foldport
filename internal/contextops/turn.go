package contextops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/history"
	"foldport/internal/jev"
	"foldport/internal/workflow"
)

type source struct {
	index int
	kind  string
	text  string
	ref   string
}

// Turn owns one request. Built-in operations can run concurrently on it.
// The request body and results must be treated as immutable by the caller.
type Turn struct {
	body            []byte
	object          map[string]json.RawMessage
	items           []json.RawMessage
	scalar          bool
	question        string
	questionIndex   int
	blocks          []blockInfo
	sources         []source
	recalled        map[string][]string // excerpts already quoted in a replayed request
	session         string
	store           *archive.Store
	ttl             time.Duration
	keepToolOutputs bool

	mu     sync.RWMutex // protects committed refs and issued results
	issued map[[sha256.Size]byte]*result
}

// PreserveToolOutputs delegates tool visibility to a native first-view policy.
// Call before starting the concurrent workflow for this request.
func (t *Turn) PreserveToolOutputs() { t.keepToolOutputs = true }

func NewTurn(body []byte, session string, store *archive.Store, ttl time.Duration) (*Turn, error) {
	t := &Turn{body: body, session: session, store: store, ttl: ttl}
	if err := json.Unmarshal(body, &t.object); err != nil {
		return nil, fmt.Errorf("decode Responses request: %w", err)
	}
	if t.object == nil {
		return nil, errors.New("expected a Responses request object")
	}
	input := t.object["input"]
	if text, ok := rawString(input); ok {
		t.scalar = true
		t.addMessage(-1, "user", []string{text})
	} else if len(input) > 0 && input[0] == '[' {
		if err := json.Unmarshal(input, &t.items); err != nil {
			return nil, err
		}
		for i, raw := range t.items {
			t.inspect(i, raw)
		}
	}
	return t, nil
}

func rawString(raw json.RawMessage) (string, bool) {
	var text string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &text) != nil {
		return "", false
	}
	return text, true
}

func (t *Turn) inspect(index int, raw json.RawMessage) {
	var item map[string]json.RawMessage
	if json.Unmarshal(raw, &item) != nil {
		return
	}
	typ, _ := rawString(item["type"])
	if typ == "function_call_output" {
		if text, ok := rawString(item["output"]); ok {
			t.sources = append(t.sources, source{index: index, kind: "tool", text: text})
		}
		return
	}
	role, _ := rawString(item["role"])
	if (item["type"] != nil && typ != "message") || (role != "user" && role != "assistant") {
		return
	}
	if text, ok := rawString(item["content"]); ok {
		if role == "assistant" && history.IsSummary(text) {
			if ref := history.SummaryRef(raw); ref != "" {
				_, summary, _ := strings.Cut(text, "\n")
				t.blocks = append(t.blocks, blockInfo{index, ref, prefix(summary, 256)})
				return
			}
		}
		t.addMessage(index, role, []string{text})
		return
	}
	var parts []json.RawMessage
	if json.Unmarshal(item["content"], &parts) != nil {
		return
	}
	var texts []string
	for _, raw := range parts {
		var part map[string]json.RawMessage
		if json.Unmarshal(raw, &part) != nil {
			continue
		}
		partType, _ := rawString(part["type"])
		if partType == "input_text" || partType == "output_text" || partType == "text" {
			if text, ok := rawString(part["text"]); ok {
				texts = append(texts, text)
			}
		}
	}
	t.addMessage(index, role, texts)
}

func (t *Turn) addMessage(index int, role string, texts []string) {
	question := texts[:0]
	for _, text := range texts {
		if role == "user" && strings.HasPrefix(text, recallHeader) && t.recognizeRecall(text) {
			continue
		}
		if text == "" {
			continue
		}
		t.sources = append(t.sources, source{index: index, kind: role, text: text})
		if role == "user" {
			question = append(question, text)
		}
	}
	if len(question) > 0 {
		t.questionIndex = index
		t.question = strings.Join(question, "\n")
	}
}

func (t *Turn) Capture(ctx context.Context) error {
	if t.store == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var originals []archive.Original
	var pending []int
	for i, s := range t.sources {
		if s.ref != "" || s.text == "" || (s.kind == "tool" && (isToolExcerpt(s.text) || jev.IsPointer(s.text))) {
			continue
		}
		originals = append(originals, archive.Original{Kind: s.kind, Text: s.text})
		pending = append(pending, i)
	}
	if len(originals) == 0 {
		return nil
	}
	refs, err := t.store.PutBatch(ctx, t.session, originals, t.ttl)
	if err != nil {
		return fmt.Errorf("archive turn: %w", err)
	}
	if len(refs) != len(pending) {
		return errors.New("archive returned an incomplete reference batch")
	}
	for _, ref := range refs {
		if ref == "" {
			return errors.New("archive returned an empty reference")
		}
	}
	for i, ref := range refs {
		t.sources[pending[i]].ref = ref
	}
	return nil
}

func prefix(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if n >= len(s) {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func suffix(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if n >= len(s) {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

// Estimate ASCII at four bytes/token and non-ASCII conservatively at two bytes/token.
func tokenEstimate(b []byte) int {
	weight := len(b)
	for _, c := range b {
		if c >= utf8.RuneSelf {
			weight++
		}
	}
	return (weight + 3) / 4
}

func (t *Turn) Facts(contextTokens int) json.RawMessage {
	type toolInfo struct {
		Index int    `json:"index"`
		Bytes int    `json:"bytes"`
		Ref   string `json:"ref,omitempty"`
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	tools := make([]toolInfo, 0)
	for _, s := range t.sources {
		if s.kind == "tool" {
			tools = append(tools, toolInfo{s.index, len(s.text), s.ref})
		}
	}
	sort.SliceStable(tools, func(i, j int) bool { return tools[i].Bytes > tools[j].Bytes })
	estimate := tokenEstimate(t.body)
	facts, _ := json.Marshal(struct {
		Question        string      `json:"question"`
		ContextTokens   int         `json:"context_tokens"`
		EstimatedTokens int         `json:"estimated_input_tokens"`
		RemainingTokens int         `json:"remaining_tokens"`
		ToolCount       int         `json:"tool_count"`
		Tools           []toolInfo  `json:"tool_outputs"`
		Blocks          []blockInfo `json:"history_blocks,omitempty"`
	}{prefix(t.question, 1024), contextTokens, estimate, max(0, contextTokens-estimate), len(tools), tools[:min(32, len(tools))], t.blocks[max(0, len(t.blocks)-16):]})
	return facts
}

// Only exact results issued by this turn can change its request. In particular,
// external DAG operations can return arbitrary JSON, including lookalike envelopes.
type result struct {
	Operation    string          `json:"operation"`
	Replacements []replacement   `json:"replacements,omitempty"`
	Hits         []archive.Hit   `json:"hits,omitempty"`
	Entries      []excerpt       `json:"entries,omitempty"`
	Expansion    *blockExpansion `json:"expansion,omitempty"`
}

type replacement struct {
	Index int    `json:"index"`
	Ref   string `json:"ref"`
	Text  string `json:"text"`
}
type excerpt struct {
	Ref     string `json:"ref"`
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	Partial bool   `json:"partial,omitempty"`
}

func (t *Turn) issue(r *result) (json.RawMessage, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.issued == nil {
		t.issued = make(map[[sha256.Size]byte]*result)
	}
	t.issued[sha256.Sum256(b)] = r
	t.mu.Unlock()
	return b, nil
}

func (t *Turn) orderedResults(inputs workflow.Inputs) []*result {
	ids := make([]string, 0, len(inputs))
	for id := range inputs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	t.mu.RLock()
	defer t.mu.RUnlock()
	var results []*result
	for _, id := range ids {
		if r := t.issued[sha256.Sum256(inputs[id])]; r != nil {
			results = append(results, r)
		}
	}
	return results
}

func decodeArgs(raw json.RawMessage, args any) error {
	if len(raw) == 0 {
		return nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return errors.New("operation args must be a JSON object")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(args)
}
