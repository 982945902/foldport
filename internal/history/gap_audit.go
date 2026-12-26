package history

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"foldport/internal/jev"
	"foldport/internal/textunit"
)

const (
	maxGapSourceBytes = 64 << 10
	maxGapCandidates  = 8
	maxGapLineBytes   = 180
	maxGapAppendBytes = 512
)

var (
	gapIdentifier = regexp.MustCompile("`([a-zA-Z_./][a-zA-Z0-9_./:-]{2,79})`|" +
		`\b([A-Z][A-Z0-9]+-[0-9]+|[A-Za-z_][A-Za-z0-9_/-]*\.(?:go|rs|py|ts|tsx|js|json|yaml|yml|toml|java|cpp|sql|md)|` +
		`[A-Za-z][A-Za-z0-9]*_[A-Za-z0-9_]+|(?:[A-Z][a-z0-9]+|[a-z][a-z0-9]*)[A-Z][A-Za-z0-9]+|v[0-9]+(?:\.[0-9]+){1,3})\b`)
	gapTask = regexp.MustCompile(`(?i)^(?:\[ \]|(?:todo|pending|remaining|next step|in progress|blocked)\s*:|(?:still need to|need to|please (?:fix|implement|add|update|check|verify|investigate))\s+|(?:待办|待处理|待完成|下一步|进行中|阻塞)\s*[:：]?)`)
	gapConstraint = regexp.MustCompile(`(?i)^(?:constraints?\s*:|(?:must(?: not)?|never|do not|don't|only use|avoid)\s+|(?:约束|要求)\s*[:：]|(?:必须|不得|禁止|不要|仅限))`)
	gapTerminal = regexp.MustCompile(`(?i)^(?:\[[xX]\]|(?:done|completed|fixed|resolved|implemented|obsolete|superseded|cancelled|canceled)\s*:|` +
		`(?:completed|fixed|resolved|implemented|cancelled|canceled|dropped|no longer need to|no need to)\s+|(?:已完成|已修复|已解决|已取消|已废弃|已过时)\s*[:：]?)|` +
		`\b(?:is|was|now) (?:done|complete[ds]?|fixed|resolved|obsolete|superseded|cancelled|canceled)\b|` +
		`\b(?:no longer needed|no longer applies|completed successfully|already done)\b|(?:已经完成|已完成|已修复|已解决|不再需要|已废弃|已过时|已取消)[。.!！ ]*$`)
	gapSecret = regexp.MustCompile(`(?i)\$\$SEC|https?://|file://|/Users/|/home/|@|secret|password|passwd|credential|private[ _-]?key|bearer|token|api[ _-]?key|cookie|authorization|密码|密钥|凭据|[a-f0-9]{24,}|[a-z0-9_-]{32,}`)
)

type gapFact struct{ kind, text string }

// WithSummaryAuditBatch caps remote latency across a manual batch without
// shortening the submission context or disabling local fallback.
func (p Policy) WithSummaryAuditBatch() Policy {
	if p.SummaryGapAudit && p.GapAuditJudge.ID != "" {
		p.gapAuditDeadline = time.Now().Add(1200 * time.Millisecond)
	}
	return p
}

func gapKey(text string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.Trim(text, " \t`.:：!?。！")), " "))
}

func gapIDs(line string) []string {
	var ids []string
	for _, match := range gapIdentifier.FindAllStringSubmatch(line, -1) {
		id := match[1] + match[2]
		if !gapSecret.MatchString(id) && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// Walk from recent to old so a later terminal statement can retire an earlier
// task keyed by its exact wording or by a shared explicit identifier.
func summaryGaps(source, existing string) []gapFact {
	if len(source) > maxGapSourceBytes {
		return nil
	}
	var messages []json.RawMessage
	if json.Unmarshal([]byte("["+source+"]"), &messages) != nil {
		return nil
	}
	var facts, identifiers []gapFact
	seen := make(map[string]bool)
	seenIdentifiers := make(map[string]bool)
	retired := make(map[string]bool)
	existingKey := gapKey(existing)
	for i := len(messages) - 1; i >= 0 && len(facts) < maxGapCandidates; i-- {
		item := inspect(messages[i], maxGapSourceBytes, true)
		if item.kind != "user" && item.kind != "assistant" {
			continue
		}
		lines := strings.Split(item.excerpt, "\n")
		var fence string
		for j, line := range lines {
			line = strings.TrimSpace(line)
			if fence != "" {
				if strings.HasPrefix(line, fence) {
					fence = ""
				}
				lines[j] = ""
			} else if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
				fence, lines[j] = line[:3], ""
			}
		}
		for j := len(lines) - 1; j >= 0 && len(facts) < maxGapCandidates; j-- {
			line := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(lines[j]), "-*• "))
			if line == "" || len(line) > maxGapLineBytes || gapSecret.MatchString(line) {
				continue
			}
			ids := gapIDs(line)
			if terminal := gapTerminal.FindStringIndex(line); terminal != nil {
				retired[gapKey(line[terminal[1]:])] = true
				retired[gapKey(line[:terminal[0]])] = true
				for _, id := range ids {
					retired[id] = true
				}
				continue
			}
			var kind, key string
			if prefix := gapTask.FindString(line); prefix != "" {
				kind, key = "task", gapKey(line[len(prefix):])
			} else if prefix := gapConstraint.FindString(line); prefix != "" {
				kind, key = "constraint", gapKey(line)
			}
			if key != "" && !retired[key] && !seen[key] && !strings.Contains(existingKey, key) &&
				!slices.ContainsFunc(ids, func(id string) bool { return retired[id] }) {
				facts = append(facts, gapFact{kind: kind, text: line})
				seen[key] = true
				for _, id := range ids {
					seen[id] = true
				}
			}
			for _, id := range ids {
				if len(identifiers) == maxGapCandidates {
					break
				}
				if !retired[id] && !seen[id] && !seenIdentifiers[id] && !containsGapIdentifier(existing, id) {
					identifiers = append(identifiers, gapFact{kind: "identifier", text: id})
					seenIdentifiers[id] = true
				}
			}
		}
	}
	for _, id := range identifiers {
		if len(facts) == maxGapCandidates {
			break
		}
		if !seen[id.text] {
			facts = append(facts, id)
		}
	}
	return facts
}

func containsGapIdentifier(s, id string) bool {
	isIdentifierByte := func(b byte) bool {
		return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.IndexByte("_./:-", b) >= 0
	}
	for rest := s; ; {
		i := strings.Index(rest, id)
		if i < 0 {
			return false
		}
		end := i + len(id)
		terminalPunctuation := end < len(rest) && strings.IndexByte(".:", rest[end]) >= 0 &&
			(end+1 == len(rest) || !isIdentifierByte(rest[end+1]))
		if (i == 0 || !isIdentifierByte(rest[i-1])) && (end == len(rest) || !isIdentifierByte(rest[end]) || terminalPunctuation) {
			return true
		}
		rest = rest[end:]
	}
}

func (p Policy) auditSummary(ctx context.Context, source, topic, summary string, fits func(string) bool) string {
	if ctx.Err() != nil || textunit.Len(summary) >= p.MaxSummaryChars || !fits(summary) {
		return summary
	}
	const heading = "\n\nDetails from folded history:"
	fitsAddition := func(candidate string) bool {
		return len(candidate)-len(summary) <= maxGapAppendBytes && textunit.Len(candidate) <= p.MaxSummaryChars && fits(candidate)
	}
	facts := summaryGaps(source, topic+"\n"+summary)
	facts = slices.DeleteFunc(facts, func(f gapFact) bool {
		return !fitsAddition(summary + heading + "\n- " + f.text)
	})
	if len(facts) == 0 {
		return summary
	}
	var drop map[int]bool
	if p.GapAuditJudge.ID != "" && (p.gapAuditDeadline.IsZero() || time.Now().Before(p.gapAuditDeadline)) {
		candidates := make([]jev.SummaryGap, len(facts))
		for i, f := range facts {
			candidates[i] = jev.SummaryGap{Kind: f.kind, Text: f.text}
		}
		judgeCtx := ctx
		if !p.gapAuditDeadline.IsZero() {
			var cancel context.CancelFunc
			judgeCtx, cancel = context.WithDeadline(ctx, p.gapAuditDeadline)
			defer cancel()
		}
		drop = jev.RejectSummaryGaps(judgeCtx, p.GapAuditJudge, candidates)
	}
	out := summary
	for i, fact := range facts {
		if drop[i] {
			continue
		}
		candidate := out
		if out == summary {
			candidate += heading
		}
		candidate += "\n- " + fact.text
		if fitsAddition(candidate) {
			out = candidate
		}
	}
	return out
}
