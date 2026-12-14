package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// inferenceClient carries model traffic. It has no overall timeout because a
// stream lives as long as the model talks; a stalled upstream is bounded by
// the header timeout and by the client closing its stream.
var inferenceClient = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	ResponseHeaderTimeout: 10 * time.Minute,
	IdleConnTimeout:       90 * time.Second,
	MaxIdleConnsPerHost:   32,
}}

// The formats the executor accepts as-is. Kedaya converts between them on its
// side for groups with cross-protocol conversion, so the plugin forwards the
// client's own protocol and never translates.
var executorFormats = []string{"claude", "openai-response", "openai", "gemini"}

// upstreamModel strips the published prefix: kedaya/<m> or kd-<group>/<m>.
func upstreamModel(model string) (name string, group int64) {
	model = strings.TrimSpace(model)
	if rest, ok := strings.CutPrefix(model, stablePrefix); ok {
		return rest, 0
	}
	if rest, ok := strings.CutPrefix(model, "kd-"); ok {
		if id, name, ok := strings.Cut(rest, "/"); ok {
			if n, err := strconv.ParseInt(id, 10, 64); err == nil {
				return name, n
			}
		}
	}
	return model, 0
}

type plan struct {
	lane  credential
	model string
	http  *http.Request
}

// prepare resolves the lane serving a request and builds the upstream call.
func prepare(ctx context.Context, req pluginapi.ExecutorRequest) (plan, error) {
	cred, err := readCredential(req.StorageJSON)
	if err != nil {
		return plan{}, pluginabi.NewError("invalid_auth", "invalid Kedaya credential", http.StatusUnauthorized)
	}
	name, group := upstreamModel(req.Model)
	lane := cred
	if cred.Kind == "account" {
		// The account publishes kedaya/<m> in routed naming so clients can list
		// it; a request that reaches it without the router still runs on the
		// lane's current key.
		var ok bool
		if lane, ok = laneFor(name); !ok {
			return plan{}, pluginabi.NewError("unknown_model", "no Kedaya lane serves "+name, http.StatusNotFound)
		}
	}
	if lane.Model != name {
		return plan{}, pluginabi.NewError("unknown_model", fmt.Sprintf("this Kedaya lane serves %s, not %s", lane.Model, name), http.StatusNotFound)
	}
	// CPA can still have the pre-move auth snapshot while it reloads a lane.
	if current, ok := laneFor(name); ok {
		lane = current
	} else {
		return plan{}, pluginabi.NewError("unknown_model", "Kedaya lane is no longer active", http.StatusNotFound)
	}
	if group == 0 {
		group = lane.GroupID
	}
	if !lane.AllowedGroups.allows(group) {
		return plan{}, pluginabi.NewError("group_excluded", "Kedaya key is outside its allowed groups. Move it to an allowed group before retrying.", http.StatusServiceUnavailable)
	}
	key, ready := sessionKey(lane, group, time.Now())
	if !ready {
		return plan{}, pluginabi.NewError("group_unavailable", "No ready Kedaya binding for this group. Check groups and sync prices.", http.StatusServiceUnavailable)
	}
	lane.GroupID, lane.KeyID, lane.Secret = group, key.ID, key.Secret
	format := strings.TrimSpace(req.Format)
	var path string
	body := req.Payload
	query := url.Values{}
	switch format {
	case "claude":
		path = "/v1/messages"
	case "openai":
		path = "/v1/chat/completions"
	case "openai-response":
		path = "/v1/responses"
	case "gemini":
		path = "/v1beta/models/" + url.PathEscape(name) + ":generateContent"
		if req.Stream {
			path = "/v1beta/models/" + url.PathEscape(name) + ":streamGenerateContent"
			query.Set("alt", "sse")
		}
	default:
		return plan{}, pluginabi.NewError("unsupported_format", "Kedaya executor cannot forward format "+format, http.StatusBadRequest)
	}
	if format != "gemini" {
		if body, err = setModel(body, name); err != nil {
			return plan{}, pluginabi.NewError("invalid_request", err.Error(), http.StatusBadRequest)
		}
	}
	target := kedayaBase + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return plan{}, err
	}
	copyClientHeaders(httpReq.Header, req.Headers)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+lane.Secret)
	switch format {
	case "claude":
		httpReq.Header.Set("X-Api-Key", lane.Secret)
		if httpReq.Header.Get("Anthropic-Version") == "" {
			httpReq.Header.Set("Anthropic-Version", "2023-06-01")
		}
	case "gemini":
		httpReq.Header.Set("X-Goog-Api-Key", lane.Secret)
	}
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	return plan{lane: lane, model: name, http: httpReq}, nil
}

// copyClientHeaders forwards the protocol headers a client sets that change
// what the upstream does (API versions, betas, client identity). Credentials,
// hop-by-hop and host headers never pass.
func copyClientHeaders(dst, src http.Header) {
	for name, values := range src {
		lower := strings.ToLower(name)
		switch {
		case strings.HasPrefix(lower, "anthropic-"), strings.HasPrefix(lower, "openai-"),
			strings.HasPrefix(lower, "x-stainless-"), lower == "user-agent", lower == "x-app",
			lower == "session_id", lower == "x-session-id", lower == "x-client-request-id":
			dst[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
		}
	}
}

func setModel(body []byte, model string) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, errors.New("request body is not a JSON object")
	}
	doc["model"], _ = json.Marshal(model)
	return json.Marshal(doc)
}

// watchClient cancels ctx when CPA reports that the caller went away. A
// client that disconnects while a reasoning model is silent would otherwise
// keep Kedaya generating, and billing, until the next chunk fails to send.
// The callback scope closing (the RPC returned) is not a disconnect.
func watchClient(callbackID string, cancel context.CancelFunc, done <-chan struct{}) {
	if callbackID == "" {
		return
	}
	go func() {
		var r struct {
			Done   bool   `json:"done"`
			Reason string `json:"reason"`
		}
		if hostRPC("host.context.wait", map[string]any{"host_callback_id": callbackID}, &r) != nil {
			return
		}
		select {
		case <-done:
			return
		default:
		}
		if r.Done && (r.Reason == "canceled" || r.Reason == "deadline_exceeded") {
			log.Printf("kedaya: caller went away (%s); cancelling upstream request", r.Reason)
			cancel()
		}
	}()
}

// streamIdle is how long a stream may send nothing before the plugin gives up
// on it. Kedaya sends pings while a model thinks, so silence this long is a
// stalled connection, not a slow model.
var streamIdle = 10 * time.Minute

func execute(req pluginapi.ExecutorRequest, callbackID string) (pluginapi.ExecutorResponse, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	watchClient(callbackID, cancel, done)
	p, err := prepare(ctx, req)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	resp, err := inferenceClient.Do(p.http)
	if err != nil {
		if ctx.Err() == nil {
			coolDown(p.lane)
		}
		return pluginapi.ExecutorResponse{}, pluginabi.NewError("transport_error", "Kedaya did not answer: "+err.Error(), http.StatusBadGateway)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return pluginapi.ExecutorResponse{}, pluginabi.NewError("transport_error", "Kedaya answer was cut short", http.StatusBadGateway)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			coolDown(p.lane)
		}
		return pluginapi.ExecutorResponse{}, upstreamError(resp.StatusCode, resp.Header, raw)
	}
	var usage tokenUsage
	usage.parse(raw)
	recordUsage(p.lane, req, usage)
	if req.Format == "openai-response" {
		raw = cleanResponsesBody(raw)
	}
	return pluginapi.ExecutorResponse{
		Payload:  raw,
		Headers:  http.Header{"Content-Type": {resp.Header.Get("Content-Type")}},
		Metadata: map[string]any{"kedaya_group": p.lane.GroupID, "kedaya_key": p.lane.KeyID},
	}, nil
}

// executeStream answers once Kedaya has accepted the request, then copies the
// event stream to the client as it arrives.
func executeStream(req pluginapi.ExecutorRequest, callbackID, streamID string) (map[string]any, error) {
	if streamID == "" {
		return nil, pluginabi.NewError("invalid_request", "stream ID required", http.StatusBadRequest)
	}
	ctx, cancel := context.WithCancel(context.Background())
	streamDone := make(chan struct{})
	watchClient(callbackID, cancel, streamDone)
	p, err := prepare(ctx, req)
	if err != nil {
		close(streamDone)
		cancel()
		return nil, err
	}
	resp, err := inferenceClient.Do(p.http)
	if err != nil {
		close(streamDone)
		if ctx.Err() == nil {
			coolDown(p.lane)
		}
		cancel()
		return nil, pluginabi.NewError("transport_error", "Kedaya did not answer: "+err.Error(), http.StatusBadGateway)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		close(streamDone)
		cancel()
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			coolDown(p.lane)
		}
		return nil, upstreamError(resp.StatusCode, resp.Header, raw)
	}
	go func() {
		defer cancel()
		defer close(streamDone)
		defer resp.Body.Close()
		idle := time.AfterFunc(streamIdle, cancel)
		defer idle.Stop()
		emit := func(b []byte) bool {
			if len(b) == 0 {
				return true
			}
			if hostRPC("host.stream.emit", map[string]any{"stream_id": streamID, "payload": b}, nil) != nil {
				// The client is gone; stop paying for tokens nobody reads.
				_ = hostRPC("host.stream.close", map[string]any{"stream_id": streamID, "error": "client stream closed"}, nil)
				return false
			}
			return true
		}
		var start *startRewriter
		if req.Format == "claude" {
			start = &startRewriter{}
		}
		var meter streamMeter
		buf := make([]byte, 32<<10)
		for {
			n, readErr := resp.Body.Read(buf)
			idle.Reset(streamIdle)
			if n > 0 {
				meter.feed(buf[:n])
				chunk := append([]byte(nil), buf[:n]...)
				if start != nil {
					chunk = start.push(chunk)
				}
				if !emit(chunk) {
					return
				}
			}
			if readErr != nil && start != nil && !emit(start.flush()) {
				return
			}
			if readErr == io.EOF {
				meter.feed([]byte("\n"))
				recordUsage(p.lane, req, meter.usage)
				_ = hostRPC("host.stream.close", map[string]any{"stream_id": streamID, "error": ""}, nil)
				return
			}
			if readErr != nil {
				detail := pluginabi.NewError("upstream_error", "Kedaya stream broke: "+readErr.Error(), http.StatusBadGateway)
				_ = hostRPC("host.stream.close", map[string]any{"stream_id": streamID, "error": detail.Message, "error_detail": detail}, nil)
				return
			}
		}
	}()
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "text/event-stream"
	}
	return map[string]any{"headers": http.Header{"Content-Type": {contentType}}}, nil
}

// upstreamError keeps Kedaya's status so CPA's cooldown and retry logic sees a
// 429 as a 429 and a revoked key as a 401.
func upstreamError(status int, headers http.Header, body []byte) error {
	message := strings.TrimSpace(string(body))
	var parsed struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		var inner struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(parsed.Error, &inner) == nil && inner.Message != "" {
			message = inner.Message
		} else if parsed.Message != "" {
			message = parsed.Message
		}
	}
	if len(message) > 500 {
		message = message[:500]
	}
	code := "upstream_error"
	switch {
	case status == http.StatusUnauthorized:
		code = "reauth_required"
	case status == http.StatusTooManyRequests:
		code = "rate_limited"
	case status >= 400 && status < 500:
		code = "invalid_request"
	}
	e := pluginabi.NewError(code, "Kedaya: "+message, status)
	if seconds, err := strconv.Atoi(headers.Get("Retry-After")); err == nil && seconds > 0 {
		e.RetryAfterSeconds = seconds
	}
	return e
}
