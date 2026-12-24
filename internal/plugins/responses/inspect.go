package responses

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"foldport/internal/promptstats"
)

const maxContextItems = 1024

var (
	contextName     = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)
	skillList       = regexp.MustCompile(`(?m)^[ \t]*- ([a-zA-Z0-9_.:-]+):[^\n]*|(?s:<skill name="([a-zA-Z0-9_.:-]+)">.*?</skill>)`)
	skillInvocation = regexp.MustCompile(`^\[IMPORTANT: User invoked the "([a-zA-Z0-9_.:-]+)" skill; follow its instructions\. Full skill below\.\]`)
	skillAuto       = regexp.MustCompile(`\nSkill: [^\n]*/([a-zA-Z0-9_.:-]+)/SKILL\.md\s*$`)
)

type promptInspector struct {
	capture                                                promptstats.Capture
	sources                                                map[string]string
	calls                                                  map[string]toolOrigin
	previewLeft                                            int
	role, kind                                             string
	name, content, schemasField, output, arguments, callID wireValue
}

type toolOrigin struct{ name, skill string }

func newPromptInspector(id string, previews bool, boundary string, headers http.Header) *promptInspector {
	p := &promptInspector{calls: make(map[string]toolOrigin)}
	p.capture.ID = id
	p.capture.Items = []promptstats.Item{}
	if previews {
		p.previewLeft = 32 << 10
	}
	if boundary != "" {
		p.capture.Boundary = boundary
		switch headers.Get("X-Foldport-Omp-Boundary-Type") {
		case "compaction":
			p.capture.Change = "compact"
		case "reset_boundary":
			p.capture.Change = "reset"
		}
	}
	if raw := headers.Get("X-Foldport-Omp-Tool-Sources"); len(raw) > 0 && len(raw) <= 8192 {
		if json.Unmarshal([]byte(raw), &p.sources) != nil {
			p.sources = nil
		}
	}
	return p
}

func (p *promptInspector) field(key string, v wireValue) {
	switch key {
	case "name":
		p.name = v
	case "content":
		p.content = v
	case "tools":
		p.schemasField = v
	}
}

func fingerprintItem(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:16])
}

func (p *promptInspector) add(part int, kind, label, source string, raw []byte, weight int, preview string) {
	if len(p.capture.Items) >= maxContextItems {
		p.capture.Truncated = true
		return
	}
	if !contextName.MatchString(label) {
		label = kind
	}
	n := min(len(preview), 256, p.previewLeft)
	for n > 0 && n < len(preview) && !utf8.RuneStart(preview[n]) {
		n--
	}
	p.previewLeft -= n
	item := promptstats.Item{Part: partNames[part], Kind: kind, Label: label, Source: source, Tokens: promptstats.Tokens(weight), Bytes: len(raw), Hash: fingerprintItem(raw), Preview: strings.Clone(preview[:n])}
	p.capture.Items = append(p.capture.Items, item)
}

func (p *promptInspector) source(name string) string {
	if source := p.sources[name]; contextName.MatchString(source) {
		return source
	}
	if strings.HasPrefix(name, "mcp__") {
		return "MCP (推断)"
	}
	return ""
}

func (p *promptInspector) schemas(list wireValue, namespace string, depth int) {
	list.children('[', func(_ string, v wireValue) {
		if len(p.capture.Items) >= maxContextItems {
			p.capture.Truncated = true
			return
		}
		t := readTool(v)
		name := t.name.text()
		if name == "" {
			name = t.kind.text()
		}
		source := p.source(name)
		if bytes.HasPrefix(t.description.raw, []byte(`"[Foldport] `)) {
			source = "Foldport"
		}
		if namespace != "" {
			name = namespace + "." + name
		}
		if len(t.tools.raw) > 0 && depth < 4 {
			p.schemas(t.tools, name, depth+1)
			return
		}
		var preview string
		if p.previewLeft > 0 {
			preview = t.description.text()
		}
		p.add(tools, "schema", name, source, v.raw, promptstats.Weight(v.raw), preview)
	})
}

func visibleText(v wireValue) string {
	if len(v.raw) == 0 {
		return ""
	}
	if v.raw[0] == '"' {
		return v.text()
	}
	var parts []string
	v.children('[', func(_ string, part wireValue) {
		part.children('{', func(key string, field wireValue) {
			if key == "text" {
				parts = append(parts, field.text())
			}
		})
	})
	return strings.Join(parts, "\n")
}

func (p *promptInspector) instructions(v wireValue, weight int) {
	var text string
	if p.previewLeft > 0 || bytes.Contains(v.raw, []byte("skills")) {
		text = visibleText(v)
	}
	p.add(instructions, "instructions", "instructions", "", v.raw, weight, text)
	p.skills(text, instructions)
}

func (p *promptInspector) skill(name, source, text string, part int) {
	if !contextName.MatchString(name) {
		return
	}
	raw := []byte(text)
	p.add(part, "skill", name, source, raw, promptstats.Weight(raw), text)
}

func (p *promptInspector) skills(text string, part int) {
	if part == instructions {
		for {
			_, rest, found := strings.Cut(text, "<skills>")
			if !found {
				return
			}
			catalog, tail, ok := strings.Cut(rest, "</skills>")
			if !ok {
				return
			}
			for _, match := range skillList.FindAllStringSubmatch(catalog, maxContextItems+1) {
				p.skill(match[1]+match[2], "OMP · 目录", match[0], part)
				if p.capture.Truncated {
					return
				}
			}
			text = tail
		}
	}
	if match := skillInvocation.FindStringSubmatch(text); match != nil {
		body, _, _ := strings.Cut(text, "\nUser:")
		p.skill(match[1], "OMP · 用户调用", body, part)
	} else if match := skillAuto.FindStringSubmatch(text); match != nil {
		p.skill(match[1], "OMP · 自动加载", text, part)
	}
}

func (p *promptInspector) message(v wireValue, part, weight int, role string) {
	content := p.content
	if len(v.raw) > 0 && v.raw[0] == '"' {
		content = v
	}
	lookForSkills := part == instructions && bytes.Contains(content.raw, []byte("skills")) || role == "user" && (bytes.Contains(content.raw, []byte("Skill: ")) || bytes.Contains(content.raw, []byte("User invoked")))
	var text string
	if p.previewLeft > 0 || lookForSkills {
		text = visibleText(content)
	}
	p.add(part, "message", role, "", v.raw, weight, text)
	if lookForSkills {
		p.skills(text, part)
	}
}

func (p *promptInspector) input(v wireValue, part, weight int) {
	defer func() { p.name, p.content, p.schemasField = wireValue{}, wireValue{}, wireValue{} }()
	if part == summaries || part == pointers {
		p.capture.Replacement = fingerprintItem(v.raw)
	}
	if part == tools && len(p.schemasField.raw) > 0 {
		p.schemas(p.schemasField, "", 0)
		return
	}
	if p.role != "" {
		p.message(v, part, weight, p.role)
		return
	}
	id := p.callID.text()
	switch {
	case p.kind == "function_call" || p.kind == "custom_tool_call":
		name := p.name.text()
		origin := toolOrigin{name: name}
		switch name {
		case "foldport_retrieve", "foldport_search", "search_context", "foldport_expand", "foldport_retrieve_batch", "foldport_search_batch", "search_context_batch", "foldport_shared_search", "foldport_history", "foldport_list_folds":
			p.capture.Retrieval = fingerprintItem(v.raw)
		case "read":
			if bytes.Contains(p.arguments.raw, []byte("skill://")) {
				var args struct {
					Path string `json:"path"`
				}
				if json.Unmarshal([]byte(p.arguments.text()), &args) == nil && strings.HasPrefix(args.Path, "skill://") {
					origin.skill, _, _ = strings.Cut(strings.TrimPrefix(args.Path, "skill://"), "/")
					origin.skill, _, _ = strings.Cut(origin.skill, ":")
				}
			}
		}
		if id != "" {
			p.calls[id] = origin
		}
		p.add(part, "call", name, p.source(name), v.raw, weight, "")
	case part == toolResults || part == pointers:
		origin := p.calls[id]
		delete(p.calls, id)
		name := origin.name
		if name == "" {
			name = p.name.text()
		}
		var text string
		if p.previewLeft > 0 || origin.skill != "" {
			text = visibleText(p.output)
		}
		p.add(part, "result", name, p.source(name), v.raw, weight, text)
		if origin.skill != "" && text != "" {
			p.skill(origin.skill, "OMP · skill://", text, part)
		}
	default:
		p.add(part, "other", p.kind, "", v.raw, weight, "")
	}
}
