package main

import (
	"bytes"
	"encoding/json"
)

// Two Kedaya answers make CPA (v8.1.25) record usage that Kedaya does not
// bill. The plugin is the boundary that sees both, so it evens them out here
// instead of letting OMC price numbers nobody was charged for.

// cleanResponsesBody drops prompt_cache_retention from a completed Responses
// object. Kedaya echoes the request's retention there, and CPA's usage parser
// reads that field as Codex cache detail and then trusts its own empty
// counts, recording the request as zero tokens.
func cleanResponsesBody(raw []byte) []byte {
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		return raw
	}
	if _, ok := doc["prompt_cache_retention"]; !ok {
		return raw
	}
	delete(doc, "prompt_cache_retention")
	out, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return out
}

// startRewriter zeroes the prompt-side usage of an Anthropic message_start
// event. Some Kedaya groups put an estimate there (cache writes that are never
// billed) and the billed figures in message_delta; CPA keeps a message_start
// value whenever the delta's is zero. Every Kedaya Anthropic group probed
// (10, 53, 106, 108, 127; docs/decisions.tsv) repeats the full prompt-side
// usage in message_delta, so zeros at the start lose nothing.
type startRewriter struct {
	buf    []byte
	done   bool
	events int
}

// maxLeadEvents bounds how many events may precede message_start (pings,
// comments) before the rewriter gives up and passes the stream through.
const maxLeadEvents = 8

func (r *startRewriter) push(p []byte) []byte {
	if r.done {
		return p
	}
	r.buf = append(r.buf, p...)
	var out []byte
	for !r.done {
		end := eventEnd(r.buf)
		if end < 0 {
			if len(r.buf) > 1<<20 {
				return append(out, r.flush()...)
			}
			return out
		}
		event := r.buf[:end]
		r.buf = r.buf[end:]
		r.events++
		rewritten, isStart := rewriteMessageStart(event)
		out = append(out, rewritten...)
		if isStart || r.events >= maxLeadEvents {
			r.done = true
		}
	}
	out = append(out, r.buf...)
	r.buf = nil
	return out
}

func (r *startRewriter) flush() []byte {
	out := r.buf
	r.done, r.buf = true, nil
	return out
}

func eventEnd(b []byte) int {
	lf, crlf := bytes.Index(b, []byte("\n\n")), bytes.Index(b, []byte("\r\n\r\n"))
	switch {
	case crlf >= 0 && (lf < 0 || crlf < lf):
		return crlf + 4
	case lf >= 0:
		return lf + 2
	}
	return -1
}

// rewriteMessageStart returns the event, rewritten when it is message_start,
// and whether it was. Line endings are kept as they arrived.
func rewriteMessageStart(event []byte) ([]byte, bool) {
	lines := bytes.SplitAfter(event, []byte("\n"))
	for i, line := range lines {
		body := bytes.TrimRight(line, "\r\n")
		data, ok := bytes.CutPrefix(body, []byte("data:"))
		if !ok {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(bytes.TrimSpace(data), &doc) != nil || doc["type"] != "message_start" {
			return event, false
		}
		message, _ := doc["message"].(map[string]any)
		usage, _ := message["usage"].(map[string]any)
		if usage == nil {
			return event, true
		}
		for _, k := range []string{"input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
			if _, present := usage[k]; present {
				usage[k] = 0
			}
		}
		delete(usage, "cache_creation")
		out, err := json.Marshal(doc)
		if err != nil {
			return event, true
		}
		ending := line[len(body):]
		lines[i] = append(append([]byte("data: "), out...), ending...)
		return bytes.Join(lines, nil), true
	}
	return event, false
}
