// Package external loads local executable plugins speaking Foldport's stdio protocol.
package external

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"foldport/internal/pluginrt"
)

const protocolVersion = 1
const manifestLimit = 1 << 20

var namePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
var toolPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type manifest struct {
	API          int             `json:"api"`
	ID           string          `json:"id"`
	Command      string          `json:"command"`
	Args         []string        `json:"args,omitempty"`
	ConfigSchema json.RawMessage `json:"configSchema,omitempty"`
	Requires     []string        `json:"requires,omitempty"`
	Optional     []string        `json:"optional,omitempty"`
	Kernels      []kernelDef     `json:"kernels,omitempty"`
	Graphs       []graphDef      `json:"graphs,omitempty"`
	Tools        []toolDef       `json:"tools,omitempty"`
	Endpoints    []endpointDef   `json:"endpoints,omitempty"`
	Events       []string        `json:"events,omitempty"`
}

type kernelDef struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type graphDef struct {
	Name string `json:"name"`
	pluginrt.Graph
}

type toolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Target      string          `json:"target"`
	Approval    string          `json:"approval,omitempty"`
}

type endpointDef struct {
	Name   string `json:"name"`
	Target string `json:"target"`
}

// Load validates the installation without starting a process. Each enabled
// profile in a candidate generation gets its own activated child during Setup.
func Load(manifestPath string) (pluginrt.Plugin, error) {
	path, err := filepath.Abs(manifestPath)
	if err != nil {
		return pluginrt.Plugin{}, err
	}
	manifestInfo, err := os.Stat(path)
	if err != nil {
		return pluginrt.Plugin{}, err
	}
	if !manifestInfo.Mode().IsRegular() {
		return pluginrt.Plugin{}, errors.New("manifest must be a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return pluginrt.Plugin{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, manifestLimit+1))
	if err != nil {
		return pluginrt.Plugin{}, err
	}
	if len(data) > manifestLimit || !utf8.Valid(data) {
		return pluginrt.Plugin{}, errors.New("manifest must be UTF-8 and at most 1 MiB")
	}
	var m manifest
	if err := pluginrt.Decode(data, &m); err != nil {
		return pluginrt.Plugin{}, fmt.Errorf("manifest %s: %w", path, err)
	}
	if err := rejectDuplicateKeys(data); err != nil {
		return pluginrt.Plugin{}, fmt.Errorf("manifest %s: %w", path, err)
	}
	if err := m.validate(); err != nil {
		return pluginrt.Plugin{}, fmt.Errorf("manifest %s: %w", path, err)
	}
	dir := filepath.Dir(path)
	if !filepath.IsAbs(m.Command) {
		m.Command = filepath.Join(dir, m.Command)
	}
	info, err := os.Stat(m.Command)
	if err != nil {
		return pluginrt.Plugin{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return pluginrt.Plugin{}, fmt.Errorf("command %q must be an executable file", m.Command)
	}
	return pluginrt.Plugin{
		API: m.API, ID: m.ID, Requires: m.Requires, Optional: m.Optional, ConfigSchema: m.ConfigSchema,
		Setup: func(h pluginrt.Host, cfg json.RawMessage) error { return m.setup(h, cfg, dir) },
	}, nil
}

// encoding/json otherwise accepts shadowed keys, silently dropping declarations.
func rejectDuplicateKeys(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var value func() error
	value = func() error {
		token, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		var keys map[string]bool
		if delim == '{' {
			keys = make(map[string]bool)
		}
		for d.More() {
			if keys != nil {
				key, err := d.Token()
				if err != nil {
					return err
				}
				name := key.(string)
				if keys[name] {
					return fmt.Errorf("duplicate JSON field %q", name)
				}
				keys[name] = true
			}
			if err := value(); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	}
	return value()
}

type names map[string]bool

func (seen names) add(kind, name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("invalid %s name %q", kind, name)
	}
	if seen[name] {
		return fmt.Errorf("duplicate %s %q", kind, name)
	}
	seen[name] = true
	return nil
}

func (m manifest) validate() error {
	if m.API != protocolVersion || !namePattern.MatchString(m.ID) {
		return fmt.Errorf("invalid plugin ID %q or unsupported API %d", m.ID, m.API)
	}
	if strings.TrimSpace(m.Command) == "" || strings.ContainsRune(m.Command, 0) {
		return errors.New("command must be an executable path")
	}
	for _, arg := range m.Args {
		if strings.ContainsRune(arg, 0) {
			return errors.New("command arguments cannot contain NUL")
		}
	}
	services := names{}
	for _, list := range [][]string{m.Requires, m.Optional} {
		for _, name := range list {
			if err := services.add("service dependency", name); err != nil {
				return err
			}
		}
	}
	targets := names{}
	for _, k := range m.Kernels {
		if err := targets.add("target", k.Name); err != nil {
			return err
		}
		if strings.TrimSpace(k.Description) == "" {
			return fmt.Errorf("kernel %q requires a description", k.Name)
		}
	}
	for _, g := range m.Graphs {
		if err := targets.add("target", g.Name); err != nil {
			return err
		}
		nodes := names{}
		for _, n := range g.Nodes {
			if err := nodes.add("graph node", n.ID); err != nil {
				return err
			}
			if !namePattern.MatchString(n.Op) {
				return fmt.Errorf("graph %q node %q: invalid operation %q", g.Name, n.ID, n.Op)
			}
		}
		if !nodes[g.Output] {
			return fmt.Errorf("graph %q has unknown output %q", g.Name, g.Output)
		}
	}
	tools := names{}
	for _, t := range m.Tools {
		if err := tools.add("tool", t.Name); err != nil {
			return err
		}
		var schema struct {
			Type string `json:"type"`
		}
		if !toolPattern.MatchString(t.Name) || strings.TrimSpace(t.Description) == "" || !targets[t.Target] ||
			json.Unmarshal(t.InputSchema, &schema) != nil || schema.Type != "object" ||
			(t.Approval != "" && t.Approval != "read" && t.Approval != "write" && t.Approval != "exec") {
			return fmt.Errorf("invalid tool %q: check name, description, target, object inputSchema and approval", t.Name)
		}
	}
	endpoints := names{}
	for _, e := range m.Endpoints {
		if err := endpoints.add("endpoint", e.Name); err != nil {
			return err
		}
		if !targets[e.Target] {
			return fmt.Errorf("endpoint %q references unknown target %q", e.Name, e.Target)
		}
	}
	events := names{}
	for _, e := range m.Events {
		if err := events.add("event", e); err != nil {
			return err
		}
		switch e {
		case "profile.start", "profile.stop", "request.start", "request.end":
		default:
			return fmt.Errorf("unknown event %q", e)
		}
	}
	if len(targets) == 0 && len(events) == 0 {
		return errors.New("plugin must declare a kernel, graph or event")
	}
	return nil
}
