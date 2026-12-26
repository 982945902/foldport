package history

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
)

type summaryReplayEdit struct {
	start, end int
	arguments  []byte
}

type summaryPair struct {
	call, result int
}

// A full OMP resend carries both the old history and the call that summarized
// it. Only edit a uniquely paired call whose full batch is represented by
// earlier, live folds that this request will actually render.
func summaryReplayEdits(body []byte, items []item, views []archive.FoldView, layer summaryLayer) []summaryReplayEdit {
	if len(views) == 0 {
		return nil
	}
	var pairs map[string]summaryPair
	for i, it := range items {
		if it.summaryCall {
			if pairs == nil {
				pairs = make(map[string]summaryPair)
			}
			pairs[it.callID] = summaryPair{call: i, result: -1}
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	for i, it := range items {
		pair, ok := pairs[it.callID]
		if !ok || i == pair.call {
			continue
		}
		if i > pair.call && pair.result < 0 && it.resultItem {
			pair.result = i
			pairs[it.callID] = pair
		} else {
			delete(pairs, it.callID)
		}
	}

	byOffer := make(map[string]archive.FoldView, len(views))
	for _, view := range views {
		if view.OfferID != "" {
			byOffer[view.OfferID] = view
		}
	}
	var edits []summaryReplayEdit
	for i, it := range items {
		if !it.summaryCall {
			continue
		}
		pair, ok := pairs[it.callID]
		if !ok || pair.result < 0 || foldedItem(views, i) || foldedItem(views, pair.result) {
			continue
		}
		result := items[pair.result]
		arguments := summaryReplayFields(body[it.start:it.end], "type", "id", "call_id", "name", "arguments", "status", "namespace")["arguments"]
		output := summaryReplayFields(body[result.start:result.end], "type", "id", "call_id", "output", "status", "is_error")
		if output.text("type") != "function_call_output" || !output.absentOr("status", `"completed"`) || !output.absentOr("is_error", "false") {
			continue
		}
		args, ok := summaryReplayText(arguments.value)
		if !ok {
			continue
		}
		if replacement := verifiedSummaryArguments(args, output.text("output"), i, byOffer, layer); replacement != nil {
			start := it.start + arguments.offset
			edits = append(edits, summaryReplayEdit{start, start + len(arguments.value), replacement})
		}
	}
	return edits
}

func foldedItem(views []archive.FoldView, index int) bool {
	_, found := slices.BinarySearchFunc(views, index, func(v archive.FoldView, i int) int {
		switch {
		case v.Past <= i:
			return -1
		case v.First > i:
			return 1
		default:
			return 0
		}
	})
	return found
}

type summaryReplayField struct {
	offset int
	value  []byte
}

type replayObject map[string]summaryReplayField

// The submitted content is omitted only when its shape is fully understood.
// Reject duplicate keys as well as extensions that may carry extra evidence.
func summaryReplayFields(raw []byte, allowed ...string) replayObject {
	fields := make(replayObject, len(allowed))
	valid := ompwire.Children(raw, '{', func(key string, offset int, value []byte) {
		if _, seen := fields[key]; seen || !slices.Contains(allowed, key) {
			fields = nil
		}
		if fields != nil {
			fields[key] = summaryReplayField{offset, value}
		}
	})
	if !valid {
		return nil
	}
	return fields
}

func summaryReplayText(raw []byte) (string, bool) {
	text, textual := stringField(raw)
	// encoding/json replaces malformed UTF-8 and unpaired surrogates. Keep
	// those values intact even if their decoded text looks like the fold.
	return text, textual && !strings.ContainsRune(text, utf8.RuneError)
}

func (fields replayObject) text(key string) string {
	text, ok := summaryReplayText(fields[key].value)
	if !ok {
		return ""
	}
	return text
}

func (fields replayObject) absentOr(key, literal string) bool {
	field, present := fields[key]
	return !present || string(field.value) == literal
}

func verifiedSummaryArguments(args, receipt string, call int, views map[string]archive.FoldView, layer summaryLayer) []byte {
	var submissions, results []json.RawMessage
	argArray := summaryReplayFields([]byte(strings.Trim(args, " \t\r\n")), "summaries")["summaries"].value
	resultArray := summaryReplayFields([]byte(strings.Trim(receipt, " \t\r\n")), "results")["results"].value
	if json.Unmarshal(argArray, &submissions) != nil || len(submissions) == 0 || len(submissions) > archive.MaxFoldOfferBatch ||
		json.Unmarshal(resultArray, &results) != nil || len(submissions) != len(results) {
		return nil
	}
	type submittedOffer struct {
		OfferID string `json:"offer_id"`
		Summary string `json:"summary"`
	}
	compact := struct {
		Summaries []submittedOffer `json:"summaries"`
	}{Summaries: make([]submittedOffer, len(submissions))}
	for i, raw := range submissions {
		arg := summaryReplayFields(raw, "offer_id", "topic", "summary")
		result := summaryReplayFields(results[i], "offer_id", "ref")
		offer := arg.text("offer_id")
		view, ok := views[offer]
		if !ok || view.Past > call || result.text("offer_id") != offer || result.text("ref") != view.Ref ||
			!view.MatchesSummary(strings.TrimSpace(arg.text("summary"))) || strings.TrimSpace(arg.text("topic")) != view.Topic {
			return nil
		}
		if topic, present := arg["topic"]; present {
			if _, ok := summaryReplayText(topic.value); !ok {
				return nil
			}
		}
		compact.Summaries[i] = submittedOffer{OfferID: offer, Summary: "[Summary already present in fold " + view.Ref + ".]"}
		if short := layer[view.First]; short.FullRef != "" {
			compact.Summaries[i].Summary = "[Full summary via foldport_retrieve: " + short.FullRef + "]"
		}
	}
	encoded, _ := json.Marshal(compact)
	replacement, _ := json.Marshal(string(encoded))
	return replacement
}
