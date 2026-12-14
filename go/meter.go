package main

import (
	"bytes"
	"encoding/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"time"
)

type tokenUsage struct{ prompt, read, output int }

func (u *tokenUsage) parse(raw []byte) {
	if !bytes.Contains(raw, []byte(`"usage"`)) && !bytes.Contains(raw, []byte(`"usageMetadata"`)) {
		return
	}
	type counts struct {
		Input        int `json:"input_tokens"`
		Prompt       int `json:"prompt_tokens"`
		Output       int `json:"output_tokens"`
		Completion   int `json:"completion_tokens"`
		Read         int `json:"cache_read_input_tokens"`
		Write        int `json:"cache_creation_input_tokens"`
		InputDetails struct {
			Cached int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		PromptDetails struct {
			Cached int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	}
	var event struct {
		Usage   counts `json:"usage"`
		Message struct {
			Usage counts `json:"usage"`
		} `json:"message"`
		Response struct {
			Usage counts `json:"usage"`
		} `json:"response"`
		Gemini struct {
			Prompt int `json:"promptTokenCount"`
			Read   int `json:"cachedContentTokenCount"`
			Output int `json:"candidatesTokenCount"`
		} `json:"usageMetadata"`
	}
	if json.Unmarshal(raw, &event) != nil {
		return
	}
	for _, v := range []counts{event.Usage, event.Message.Usage, event.Response.Usage} {
		u.prompt = max(u.prompt, v.Input+v.Write+v.Read, v.Prompt, event.Gemini.Prompt)
		u.read = max(u.read, v.Read, v.InputDetails.Cached, v.PromptDetails.Cached, event.Gemini.Read)
		u.output = max(u.output, v.Output, v.Completion, event.Gemini.Output)
	}
}

type streamMeter struct {
	line  []byte
	usage tokenUsage
	skip  bool
}

func (m *streamMeter) feed(chunk []byte) {
	for len(chunk) > 0 {
		part, rest, done := bytes.Cut(chunk, []byte("\n"))
		chunk = rest
		if len(m.line)+len(part) > 1<<20 {
			m.skip = true
		}
		if !m.skip {
			m.line = append(m.line, part...)
		}
		if !done {
			return
		}
		if !m.skip && bytes.HasPrefix(m.line, []byte("data:")) {
			m.usage.parse(m.line[5:])
		}
		m.skip = false
		m.line = m.line[:0]
	}
}
func recordUsage(l credential, r pluginapi.ExecutorRequest, u tokenUsage) {
	if u.prompt <= 0 || u.read > u.prompt {
		return
	}
	body := r.OriginalRequest
	if len(body) == 0 {
		body = r.Payload
	}
	id, known := sessionIdentity(pluginapi.ModelRouteRequest{Metadata: r.Metadata, Headers: r.Headers, Body: body})
	routing.Lock()
	defer routing.Unlock()
	s := routing.models[l.Model]
	if s == nil || s.ready[l.GroupID] != l.KeyID {
		return
	}
	if u.output > 0 {
		s.profile.output = blend(s.profile.output, float64(u.output))
	}
	if !known {
		return
	}
	p, ok := s.pins[id]
	if !ok || p.group != l.GroupID {
		return
	}
	if p.turns == 1 {
		s.profile.prompt = blend(s.profile.prompt, float64(u.prompt))
		return
	}
	if s.stats[l.GroupID] == nil {
		s.stats[l.GroupID] = &cacheStats{}
	}
	s.stats[l.GroupID].observe(u.read, u.prompt, time.Now())
}
