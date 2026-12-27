package jev

import (
	"errors"
	"regexp"
	"strings"
	"unicode"

	"foldport/internal/ompwire"
	"foldport/internal/provider"
	"foldport/internal/toolresult"
)

type Policy struct {
	MinToolTokens        int                `json:"min_tool_tokens"`
	MaxHeadChars         int                `json:"max_head_chars"`
	ExcludeTools         []string           `json:"exclude_tools"`
	ToolName             string             `json:"tool_name"`
	DeduplicateHistory   bool               `json:"deduplicate_history,omitempty"`
	CompactSearchHistory bool               `json:"compact_search_history,omitempty"`
	CompactJSONHistory   bool               `json:"compact_json_history,omitempty"`
	TrimScripts          bool               `json:"-"` // enable script previews independently of an output model
	Memory               *ompwire.Memory    `json:"-"`
	Feedback             *RetrievalFeedback `json:"-"` // optional, request-local output
	Judge                provider.Model     `json:"-"`
	Trim                 toolresult.Trimmer `json:"-"`
	Shake                *ShakeReplay       `json:"-"`
}

func DefaultPolicy() Policy {
	return Policy{MinToolTokens: 4000, MaxHeadChars: 96, ExcludeTools: []string{}, ToolName: "foldport_retrieve"}
}

var functionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (p Policy) Validate() error {
	if p.MinToolTokens < 1 || p.MaxHeadChars < 0 || !functionName.MatchString(p.ToolName) {
		return errors.New("Jev requires positive min_tool_tokens, nonnegative max_head_chars and a valid native function tool_name")
	}
	for _, pattern := range p.ExcludeTools {
		if pattern == "" || strings.TrimSpace(pattern) != pattern || strings.Contains(strings.TrimSuffix(pattern, "*"), "*") {
			return errors.New("Jev exclude_tools requires exact names or trailing * prefixes")
		}
	}
	return nil
}

func (p Policy) excludedByConfig(tool string) bool {
	name := strings.ToLower(tool)
	for _, pattern := range p.ExcludeTools {
		pat := strings.ToLower(pattern)
		if prefix, glob := strings.CutSuffix(pat, "*"); (glob && strings.HasPrefix(name, prefix)) || name == pat {
			return true
		}
	}
	return false
}

func (p Policy) excludes(tool string) bool {
	name := strings.ToLower(tool)
	if strings.EqualFold(p.ToolName, tool) || p.excludedByConfig(tool) {
		return true
	}
	if toolresult.IsSummarySubmission(name) {
		return true
	}
	switch strings.TrimPrefix(strings.TrimPrefix(name, "mcp__bili__"), "mcp__foldport__") {
	case "compress", "decompress", "search_context", "search_context_batch", "acp_status", "acp_cache", "acp_retire", "acp_restore", "acp_rewrite", "acp_rule", "acp_retrieve", "acp_read_original_image", "absorb", "foldport_search", "foldport_search_batch", "foldport_list_folds", "foldport_retrieve", "foldport_expand", "foldport_submit_ticket", "foldport_submit_request":
		return true
	}
	return false
}

// The kernel counts CJK 1:1 and the other UTF-16 code units at four per token.
func tokenCount(s string) int {
	var cjk, rest int
	for _, r := range s {
		switch {
		case r >= 0x4e00 && r <= 0x9fff, r >= 0x3040 && r <= 0x30ff, r >= 0xac00 && r <= 0xd7af:
			cjk++
		case r > 0xffff:
			rest += 2
		default:
			rest++
		}
	}
	return cjk + (rest+3)/4
}

// A preview is one line, bounded before allocation even for a very large log.
func head(text string, limit int) string {
	if limit == 0 {
		return ""
	}
	var b strings.Builder
	count := 0
	space := false
	for _, r := range text {
		if unicode.IsSpace(r) {
			space = count > 0
			continue
		}
		if space && count < limit {
			b.WriteByte(' ')
			count++
		}
		if count == limit {
			b.WriteRune('…')
			break
		}
		space = false
		b.WriteRune(r)
		count++
	}
	return b.String()
}

const pointerHeader = "[Foldport archived tool output: "

func pointer(ref, tool, preview string) string {
	s := pointerHeader + ref + "]\n" + tool + `({"ref":"` + ref + `"})`
	if preview != "" {
		s += "\n" + preview
	}
	return s
}
