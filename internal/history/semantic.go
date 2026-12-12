package history

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"foldport/internal/ompwire"
	"foldport/internal/textunit"
)

const semanticInstructions = ` Return JSON only: {"summary":"complete handoff","facts":[{"subject":"pool_size","value":"32"},{"subject":"Beta","value":"REJECTED"}]}. Prioritize the summary. Select up to two durable facts from assistant messages. Copy the exact setting name and chosen value verbatim as strings. For a discarded alternative copy its name as subject and use the literal REJECTED as value. No tool data, commands, secrets, plans, questions or guesses. Return facts: [] when uncertain.`

var rejection = regexp.MustCompile(`(?i)\b(rejected|excluded|discarded|ruled out|abandoned|dropped|decided against|not (adopted|chosen|selected)|did not (choose|adopt|use))\b|排除|弃用|淘汰|放弃|否决|舍弃|不再(?:考虑|选用|使用|采用)|(?:没有|没|未|不)(?:选用|采用|选择)`)
var negatedRejection = regexp.MustCompile(`(?i)\b(not|never|no longer)\s+(?:be(?:en)?\s+)?(?:rejected|excluded|discarded|ruled out|abandoned|dropped)\b|(?:没有|并非|不再|未|没|不)(?:被|能|应|会)?(?:排除|弃用|淘汰|放弃|否决|舍弃)`)

type proposal struct {
	kind    string
	Subject string `json:"subject"`
	Value   string `json:"value"`
	match   ompwire.Candidate
	matches int
}

// Parse optional data separately. A broken candidate cannot veto a valid
// summary, and an invalid envelope can never replace the original history.
func semanticAnswer(text, source string) (string, []proposal, error) {
	if strings.HasPrefix(text, "```json\n") && strings.HasSuffix(text, "\n```") {
		text = text[len("```json\n") : len(text)-len("\n```")]
	}
	var answer struct {
		Summary string          `json:"summary"`
		Facts   json.RawMessage `json:"facts"`
	}
	if json.Unmarshal([]byte(text), &answer) != nil || strings.TrimSpace(answer.Summary) == "" {
		return "", nil, errors.New("invalid structured summary")
	}
	summary := strings.TrimSpace(answer.Summary)
	var rows []json.RawMessage
	if len(answer.Facts) == 0 || len(answer.Facts) > 2048 || json.Unmarshal(answer.Facts, &rows) != nil || len(rows) > 2 {
		return summary, nil, nil
	}
	var proposals []proposal
	for _, row := range rows {
		var p proposal
		d := json.NewDecoder(bytes.NewReader(row))
		d.DisallowUnknownFields()
		if d.Decode(&p) != nil || textunit.Len(p.Subject) < 2 || textunit.Len(p.Subject) > 48 ||
			p.Value == "" || p.Value == p.Subject || textunit.Len(p.Value) > 64 ||
			strings.TrimSpace(p.Subject) != p.Subject || strings.TrimSpace(p.Value) != p.Value {
			continue
		}
		p.kind = "decision"
		if strings.EqualFold(p.Value, "REJECTED") {
			p.kind, p.Value = "rejected", ""
		}
		proposals = append(proposals, p)
	}
	return summary, ground(proposals, source), nil
}

func ground(proposals []proposal, source string) []proposal {
	if len(proposals) == 0 {
		return nil
	}
	var items []struct {
		Role    string          `json:"role"`
		Type    string          `json:"type"`
		Phase   string          `json:"phase"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal([]byte(source), &items) != nil {
		return nil
	}
	for i, item := range items {
		if item.Role != "assistant" || item.Type != "" && item.Type != "message" || item.Phase == "commentary" {
			continue
		}
		check := func(part int, content string) {
			for j := range proposals {
				proposals[j].locate(content, i, part)
			}
		}
		if content, ok := stringField(item.Content); ok {
			check(-1, content)
			continue
		}
		var parts []struct{ Type, Text string }
		if json.Unmarshal(item.Content, &parts) == nil {
			for j, part := range parts {
				if part.Type == "output_text" || part.Type == "text" {
					check(j, part.Text)
				}
			}
		}
	}
	verified := proposals[:0]
	for _, p := range proposals {
		if p.matches == 1 {
			verified = append(verified, p)
		}
	}
	return verified
}

// The model can mention an outcome in prose and omit it from its short list.
// Cross-check only subjects independently selected and grounded in this batch.
// Both the other summary and its own original must support the same outcome.
// These source slices belong to the worker, never the ready queue.
type semanticSpan struct {
	slot   int
	source []byte
	facts  []proposal
}

func corroborate(parts []summaryPart, spans []semanticSpan) {
	for _, target := range spans {
		part := &parts[target.slot]
		var pending []proposal
		for _, origin := range spans {
			if origin.slot == target.slot || len(part.candidates)+len(pending) >= 2 {
				continue
			}
			for _, selected := range origin.facts {
				if len(part.candidates)+len(pending) >= 2 {
					break
				}
				if containsSubject(target.facts, selected.Subject) || containsSubject(pending, selected.Subject) {
					continue
				}
				term := proposal{kind: selected.kind, Subject: selected.Subject, Value: selected.Value}
				check := term
				check.locate(part.summary, 0, -1)
				if check.matches == 1 {
					pending = append(pending, term)
				}
			}
		}
		if len(pending) != 0 {
			for _, confirmed := range ground(pending, "["+string(target.source)+"]") {
				part.candidates = append(part.candidates, confirmed.match)
			}
		}
	}
}

func containsSubject(facts []proposal, subject string) bool {
	for _, fact := range facts {
		if fact.Subject == subject {
			return true
		}
	}
	return false
}

func position(text string, at int, literal string) [2]int {
	start := textunit.Len(text[:at])
	return [2]int{start, start + textunit.Len(literal)}
}

func wholeLiteral(s string, at int, literal string) bool {
	if at < 0 || literal == "" {
		return literal == ""
	}
	word := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
	}
	end := at + len(literal)
	digit := func(c byte) bool { return c >= '0' && c <= '9' }
	if at >= 2 && digit(literal[0]) && s[at-1] == '.' && digit(s[at-2]) ||
		end+1 < len(s) && digit(literal[len(literal)-1]) && s[end] == '.' && digit(s[end+1]) {
		return false
	}
	return !(at > 0 && word(s[at-1]) && word(literal[0]) || end < len(s) && word(s[end]) && word(literal[len(literal)-1]))
}

// The provider selects terms, never sentence boundaries. Require a unique
// supporting sentence and retain qualifiers before commas and punctuation.
func (p *proposal) locate(content string, item, part int) {
	if p.matches > 1 || !strings.Contains(content, p.Subject) {
		return
	}
	start := 0
	for i, r := range content {
		end := i + utf8.RuneLen(r)
		if end < len(content) && !strings.ContainsRune("。!?！？\n", r) && !(r == '.' && strings.ContainsRune(" \t\r\n", rune(content[end]))) {
			continue
		}
		line := content[start:end]
		start = end
		if !strings.Contains(line, p.Subject) || !strings.Contains(line, p.Value) {
			continue
		}
		quote := strings.TrimSpace(line)
		at := end - len(line) + strings.Index(line, quote)
		subject, value := strings.Index(quote, p.Subject), strings.Index(quote, p.Value)
		if !wholeLiteral(quote, subject, p.Subject) || !wholeLiteral(quote, value, p.Value) ||
			textunit.Len(quote) < 8 || textunit.Len(quote) > 240 || strings.ContainsAny(quote, "\r\n\t<>?\x00？") ||
			strings.HasPrefix(quote, "如果") || strings.HasPrefix(strings.ToLower(quote), "if ") ||
			strings.Count(content[:at], "```")%2 != 0 || strings.Count(content[:at], "~~~")%2 != 0 ||
			p.kind == "rejected" && (!rejection.MatchString(quote) || negatedRejection.MatchString(quote)) {
			continue
		}
		p.matches++
		if p.matches > 1 {
			return
		}
		digest := sha256.Sum256([]byte(quote))
		p.match = ompwire.Candidate{Kind: p.kind, Item: item, Part: part, Digest: hex.EncodeToString(digest[:10]),
			Quote: position(content, at, quote), Subject: position(quote, subject, p.Subject), Value: position(quote, value, p.Value)}
	}
}
