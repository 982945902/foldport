package projection

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"foldport/internal/history"
	"foldport/internal/ompwire"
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
	body          []byte
	object        map[string]json.RawMessage
	items         []json.RawMessage
	scalar        bool
	question      string
	questionIndex int
	blocks        []Block
	sources       []source
	recalled      map[string][]string // excerpts already quoted in a replayed request
	preserveTools bool
	callIndex     sync.Once
	callByItem    map[int]invocation

	mu     sync.RWMutex // protects issued results
	issued map[[sha256.Size]byte]*Result
}

func parse(body []byte, preserve bool) (*Turn, error) {
	t := &Turn{body: body, preserveTools: preserve}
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
				t.blocks = append(t.blocks, Block{index, ref, Prefix(summary, 256)})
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
		if role == "user" && (strings.HasPrefix(text, ompwire.BranchNotesHeader) || strings.HasPrefix(text, recallHeader) && t.recognizeRecall(text)) {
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

func Prefix(s string, n int) string {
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
	tools := make([]toolInfo, 0)
	for _, s := range t.sources {
		if s.kind == "tool" {
			tools = append(tools, toolInfo{s.index, len(s.text), s.ref})
		}
	}
	sort.SliceStable(tools, func(i, j int) bool { return tools[i].Bytes > tools[j].Bytes })
	estimate := tokenEstimate(t.body)
	facts, _ := json.Marshal(struct {
		Question        string     `json:"question"`
		ContextTokens   int        `json:"context_tokens"`
		EstimatedTokens int        `json:"estimated_input_tokens"`
		RemainingTokens int        `json:"remaining_tokens"`
		ToolCount       int        `json:"tool_count"`
		Tools           []toolInfo `json:"tool_outputs"`
		Blocks          []Block    `json:"history_blocks,omitempty"`
	}{Prefix(t.question, 1024), contextTokens, estimate, max(0, contextTokens-estimate), len(tools), tools[:min(32, len(tools))], t.blocks[max(0, len(t.blocks)-16):]})
	return facts
}

func (t *Turn) Question() string { return t.question }

func (t *Turn) Blocks(yield func(Block) bool) {
	for _, b := range t.blocks {
		if !yield(b) {
			return
		}
	}
}

type ToolOutput struct {
	Index           int
	Ref             string
	Text            string
	Name, Arguments string // Available on the opt-in NamedTools path.
}

func (t *Turn) Tools(yield func(ToolOutput) bool) {
	if t.preserveTools {
		return
	}
	for _, s := range t.sources {
		if s.kind == "tool" && s.ref != "" && !yield(ToolOutput{Index: s.index, Ref: s.ref, Text: s.text}) {
			return
		}
	}
}
func (t *Turn) QuestionRefs() []string {
	var refs []string
	for i := len(t.sources) - 1; i >= 0; i-- {
		s := t.sources[i]
		if s.index < t.questionIndex {
			break
		}
		if s.index == t.questionIndex && s.kind == "user" && s.ref != "" {
			refs = append(refs, s.ref)
		}
	}
	return refs
}

type Block struct {
	Index   int    `json:"index"`
	Ref     string `json:"ref"`
	Summary string `json:"summary"`
}
