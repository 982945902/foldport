package eval

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type ompFidelityData struct {
	retrieveCalls       int
	searchCalls         int
	refSearchCalls      int
	submitSummaryCalls  int
	taskCheckpointCalls int
	checkpointLoops     int
	earlyRetrieveCount  int
	bySession           map[string]*ompSessionFidelity
}

type ompSessionFidelity struct {
	retrieveCalls       int
	searchCalls         int
	refSearchCalls      int
	earlyRetrieveCount  int
	checkpointLoopCount int
}

// collectOMPSessions scans recently modified OMP JSONL files within the window
// to measure retrieval, ref-search, early re-fetch, and task_checkpoint loops.
func collectOMPSessions(ompDir string, since, until time.Time) (*ompFidelityData, bool, error) {
	if ompDir == "" {
		return nil, false, nil
	}
	sessionsRoot := filepath.Join(ompDir, "sessions")
	if _, err := os.Stat(sessionsRoot); errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}

	out := &ompFidelityData{
		bySession: make(map[string]*ompSessionFidelity),
	}
	scannedAny := false
	err := filepath.WalkDir(sessionsRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().Before(since) {
			return nil
		}
		scannedAny = true
		sessionID := extractSessionIDFromFilename(d.Name())
		scanOMPSessionFile(path, sessionID, since, until, out)
		return nil
	})
	return out, scannedAny, err
}

func extractSessionIDFromFilename(name string) string {
	base := strings.TrimSuffix(name, ".jsonl")
	if idx := strings.LastIndex(base, "_"); idx >= 0 && idx+1 < len(base) {
		return base[idx+1:]
	}
	return base
}

func scanOMPSessionFile(path, sessionID string, since, until time.Time, out *ompFidelityData) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	// Track assistant turn index to measure early re-fetch (<=3 turns after fold/checkpoint)
	// and task_checkpoint loops (>=3 checkpoints within 10 assistant turns).
	turnIdx := 0
	lastFoldTurn := -100
	var checkpointTurns []int
	loopCounted := false

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 8<<20)
	for scanner.Scan() {
		line := scanner.Text()
		// Fast filter: only parse assistant message lines that might contain tool calls.
		if !strings.Contains(line, `"toolCall"`) {
			continue
		}
		if !strings.Contains(line, "foldport_") {
			// Still advance turnIdx for non-foldport assistant messages inside the window?
			// Check timestamp quickly before parsing.
			if !lineInDateRange(line, since) {
				continue
			}
			turnIdx++
			continue
		}
		var entry struct {
			Timestamp string `json:"timestamp"`
			Message   struct {
				Role    string `json:"role"`
				Content []struct {
					Type      string          `json:"type"`
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue
		}
		if entry.Message.Role != "assistant" {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, entry.Timestamp)
		if err != nil || ts.Before(since) || ts.After(until) {
			continue
		}
		turnIdx++
		sf := out.ensureSession(sessionID)

		for _, block := range entry.Message.Content {
			if block.Type != "toolCall" {
				continue
			}
			switch block.Name {
			case "foldport_retrieve":
				out.retrieveCalls++
				sf.retrieveCalls++
				if turnIdx-lastFoldTurn <= 3 {
					out.earlyRetrieveCount++
					sf.earlyRetrieveCount++
				}
			case "foldport_search":
				out.searchCalls++
				sf.searchCalls++
				var args struct {
					Ref string `json:"ref"`
				}
				if json.Unmarshal(block.Arguments, &args) == nil && strings.TrimSpace(args.Ref) != "" {
					out.refSearchCalls++
					sf.refSearchCalls++
				}
			case "foldport_submit_summary":
				out.submitSummaryCalls++
				lastFoldTurn = turnIdx
			case "foldport_task_checkpoint":
				// Branch notes neither checkpoint progress nor start an early-retrieval window.
				var args struct {
					Action string `json:"action"`
				}
				if json.Unmarshal(block.Arguments, &args) == nil {
					switch args.Action {
					case "remember", "recall", "forget":
						continue
					}
				}
				out.taskCheckpointCalls++
				lastFoldTurn = turnIdx
				checkpointTurns = append(checkpointTurns, turnIdx)
				// Sliding window of 10 assistant turns.
				for len(checkpointTurns) > 0 && turnIdx-checkpointTurns[0] > 10 {
					checkpointTurns = checkpointTurns[1:]
				}
				if len(checkpointTurns) >= 3 && !loopCounted {
					out.checkpointLoops++
					sf.checkpointLoopCount++
					loopCounted = true
				}
			}
		}
	}
}

func lineInDateRange(line string, since time.Time) bool {
	minDate := since.UTC().Add(-24 * time.Hour).Format("2006-01-02")
	idx := strings.Index(line, `"timestamp":"`)
	if idx < 0 {
		return false
	}
	start := idx + len(`"timestamp":"`)
	if start+10 > len(line) {
		return false
	}
	return line[start:start+10] >= minDate
}

func (o *ompFidelityData) ensureSession(session string) *ompSessionFidelity {
	sf := o.bySession[session]
	if sf == nil {
		sf = &ompSessionFidelity{}
		o.bySession[session] = sf
	}
	return sf
}
