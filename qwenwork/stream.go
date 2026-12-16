// stream.go owns the upstream SSE data plane: emitting cleaned chunks back to
// the host stream (streamEmit/close), pumping the upstream SSE in a goroutine
// (pumpUpstreamStream), collecting it synchronously (collectUpstreamStream),
// and the SSE-frame helpers that re-frame, filter, and aggregate chunks.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// streamHostCall is hostCall behind a package variable so tests can capture
// stream emit/close frames without a C host bridge.
var streamHostCall = hostCall

// streamEmit pushes one chunk payload to the host stream. Returns an error if
// the host rejected it (e.g. the client already disconnected and the stream
// was closed), which the pump uses to stop reading a dead upstream.
func streamEmit(streamID string, payload []byte) error {
	if streamID == "" {
		return fmt.Errorf("no stream id")
	}
	body, _ := json.Marshal(map[string]any{"stream_id": streamID, "payload": payload})
	_, err := streamHostCall(pluginabi.MethodHostStreamEmit, body)
	return err
}

// streamEmitFailure reports a classified failure (status, retry-after, scope)
// through the host.stream.emit error fields. A mid-stream failure must travel
// in the RPC's error / error_detail fields, never inside a payload chunk: a
// chunk that merely contains an error object is delivered as a normal event,
// so the client sees HTTP 200 with an error body and the host cannot apply its
// retry/cooldown rules.
func streamEmitFailure(streamID string, detail *pluginError) {
	if detail == nil {
		return
	}
	emitStreamFailure(streamID, detail.Message, detail)
}

func emitStreamFailure(streamID, message string, detail *pluginError) {
	if streamID == "" {
		return
	}
	raw, err := streamFailureBody(streamID, message, detail)
	if err != nil {
		return
	}
	_, _ = streamHostCall(pluginabi.MethodHostStreamEmit, raw)
}

// streamFailureBody renders the host.stream.emit request for a failure. Split
// out so the wire shape is testable: a payload chunk here would be delivered
// to the client as a normal event.
func streamFailureBody(streamID, message string, detail *pluginError) ([]byte, error) {
	// Never emit raw upstream bodies that may contain Bearer/JWT.
	body := map[string]any{
		"stream_id": streamID,
		"error":     redactSecrets(message),
	}
	if detail != nil {
		safe := *detail
		safe.Message = redactSecrets(detail.Message)
		body["error_detail"] = safe
	}
	return json.Marshal(body)
}

var streamCloseOnce sync.Map // streamID -> sync.Once

func streamClose(streamID string) {
	if streamID == "" {
		return
	}
	actual, _ := streamCloseOnce.LoadOrStore(streamID, &sync.Once{})
	once := actual.(*sync.Once)
	once.Do(func() {
		body, _ := json.Marshal(map[string]any{"stream_id": streamID})
		_, _ = streamHostCall(pluginabi.MethodHostStreamClose, body)
	})
}

func streamHeaders() http.Header {
	h := http.Header{}
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	return h
}

// pumpUpstreamStream relays a stream that has already been opened and
// classified, emitting each cleaned chunk to the host stream. Opening happens
// synchronously in openUpstreamStream so failures can still set the response
// status. An emit failure (client disconnected → host closed the stream) aborts
// the pump so we stop reading a dead upstream. cancel is invoked on every exit
// so the underlying http request context is released promptly.
func pumpUpstreamStream(upstream io.Reader, stream *hostHTTPStream, cancel context.CancelFunc, streamID string, sseFramed bool, requestedModel, upstreamModel, authUID string, started time.Time, authID string) {
	// Always close the host stream exactly once on every exit path.
	closed := false
	closeOnce := func() {
		if closed {
			return
		}
		closed = true
		streamClose(streamID)
	}
	defer closeOnce()
	if cancel != nil {
		defer cancel()
	}
	if stream != nil {
		defer stream.Close()
	}
	if upstream == nil {
		detail := newPluginError("internal_error", "upstream stream unavailable", http.StatusInternalServerError)
		publishUsage(requestedModel, upstreamModel, authUID, started, usage.Detail{}, true, detail.HTTPStatus, detail.Message)
		streamEmitFailure(streamID, detail)
		return
	}
	collector := &sseUsageCollector{}
	scanner := bufio.NewScanner(upstream)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	emitted := 0
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimPrefix(line, "data:")
		bodyStr, errMsg, errStatus, ok := unwrapQwenSSEFrame(payload)
		if !ok {
			if errMsg != "" {
				status := frameErrorStatus(errStatus)
				publishUsage(requestedModel, upstreamModel, authUID, started, collector.detail(), true, status, errMsg)
				if authUID != "" && status >= 400 {
					go reconcileByUID(authUID, status, errMsg)
				}
				streamEmitFailure(streamID, upstreamFailureDetail(status, formatFrameErrorMessage(status, errMsg)))
				return
			}
			continue
		}
		collector.feed(bodyStr)
		cleaned := cleanChunkJSON(bodyStr)
		if cleaned == "" {
			continue
		}
		if sseFramed {
			cleaned = "data: " + cleaned
		}
		if err := streamEmit(streamID, []byte(cleaned)); err != nil {
			// Client disconnected / host closed stream — abort; do not report success.
			publishUsage(requestedModel, upstreamModel, authUID, started, collector.detail(), true, 0, "stream_emit: "+err.Error())
			return
		}
		emitted++
	}
	// A mid-stream read failure means the client received a truncated stream:
	// surface it as an error frame and record the attempt as failed.
	if err := scanner.Err(); err != nil {
		publishUsage(requestedModel, upstreamModel, authUID, started, collector.detail(), true, http.StatusBadGateway, err.Error())
		streamEmitFailure(streamID, newPluginError("upstream_error", "upstream stream read error: "+err.Error(), http.StatusBadGateway))
		return
	}
	if emitted == 0 {
		publishUsage(requestedModel, upstreamModel, authUID, started, collector.detail(), true, http.StatusBadGateway, "upstream returned no completion chunks")
		streamEmitFailure(streamID, newPluginError("upstream_error", "upstream returned no completion chunks", http.StatusBadGateway))
		return
	}
	publishUsage(requestedModel, upstreamModel, authUID, started, collector.detail(), false, 0, "")
	invalidateAccountCredits(authID, authUID)
}

// collectUpstreamStreamQoder is the QwenWork-flavoured synchronous fallback
// (no async stream id): open the upstream synchronously, drain the nested SSE,
// unwrap the inner OpenAI chunks, and return them as a slice. The collector,
// when non-nil, observes the unwrapped inner chunks for usage extraction.
func collectUpstreamStreamQoder(ctx context.Context, sa *storedAuth, encodedBody, modelKey string, sseFramed bool, collector *sseUsageCollector) ([]pluginapi.ExecutorStreamChunk, int, *pluginError) {
	stream, upstream, openErr := openUpstreamStream(ctx, sa, encodedBody, endpointChat, modelKey)
	if openErr != nil {
		return nil, openErr.HTTPStatus, openErr
	}
	defer stream.Close()
	chunks := make([]pluginapi.ExecutorStreamChunk, 0, 64)
	scanner := bufio.NewScanner(upstream)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimPrefix(line, "data:")
		bodyStr, errMsg, errStatus, ok := unwrapQwenSSEFrame(payload)
		if !ok {
			if errMsg != "" {
				status := frameErrorStatus(errStatus)
				return nil, status, upstreamFailureDetail(status, formatFrameErrorMessage(status, errMsg))
			}
			continue
		}
		if collector != nil {
			collector.feed(bodyStr)
		}
		cleaned := cleanChunkJSON(bodyStr)
		if cleaned == "" {
			continue
		}
		if sseFramed {
			cleaned = "data: " + cleaned
		}
		chunks = append(chunks, pluginapi.ExecutorStreamChunk{Payload: json.RawMessage(cleaned)})
	}
	if err := scanner.Err(); err != nil {
		return chunks, http.StatusBadGateway, newPluginError("upstream_error", "upstream stream read error: "+err.Error(), http.StatusBadGateway)
	}
	if len(chunks) == 0 {
		return nil, http.StatusBadGateway, newPluginError("upstream_error", "upstream returned no completion chunks", http.StatusBadGateway)
	}
	return chunks, 0, nil
}

// clientNeedsSSEFrame reports whether chunk payloads must carry their own
// "data: " SSE framing. CPA's chat-completions passthrough adds the prefix
// itself, but every cross-format response translator (claude/gemini/codex/...)
// only consumes payloads already framed as "data: " lines. The host hands the
// plugin the inbound request path in Metadata, so we frame chunks ourselves for
// any entry path other than the native OpenAI chat-completions one.
func clientNeedsSSEFrame(metadata map[string]any) bool {
	path, _ := metadata["request_path"].(string)
	switch strings.ToLower(strings.TrimSpace(path)) {
	case "/v1/chat/completions", "/v1/completions":
		return false
	default:
		return true
	}
}

// cleanChunkJSON strips only the known-problematic empty tool-call shells
// from choice deltas: a null/empty function_call and an empty tool_calls array
// (QwenWork emits these on the terminal chunk, and strict clients interpret
// them as a truncated tool call). Other empty-but-legal values are preserved:
// content:"" is a valid delta (pure tool-call chunk) and the role-only first
// chunk must survive so clients can establish the message role.
func cleanChunkJSON(s string) string {
	var obj map[string]any
	if json.Unmarshal([]byte(s), &obj) != nil {
		return s
	}
	// QwenWork emits token accounting as a dedicated terminal frame shaped
	// {"choices":[{"delta":{}}],...,"usage":{...}} with NO finish_reason. The
	// empty-delta drop below would swallow it, zeroing every streaming usage
	// record — so keep usage-bearing chunks. We still strip the upstream's
	// private telemetry siblings (raw_usage / sub_usages) that no OpenAI
	// client understands and that leak internal routing metadata.
	usageChanged := false
	if _, ok := obj["usage"].(map[string]any); ok {
		for _, noise := range []string{"raw_usage", "sub_usages"} {
			if _, present := obj[noise]; present {
				delete(obj, noise)
				usageChanged = true
			}
		}
		if usageChanged {
			out, err := json.Marshal(obj)
			if err != nil {
				return s
			}
			return string(out)
		}
		return s
	}
	changed := false
	if choices, ok := obj["choices"].([]any); ok {
		for _, c := range choices {
			choice, ok := c.(map[string]any)
			if !ok {
				continue
			}
			delta, ok := choice["delta"].(map[string]any)
			if !ok {
				continue
			}
			if v, present := delta["function_call"]; present && isEmptyValue(v) {
				delete(delta, "function_call")
				changed = true
			}
			if v, present := delta["tool_calls"]; present {
				if arr, isArr := v.([]any); isArr && len(arr) == 0 {
					delete(delta, "tool_calls")
					changed = true
				}
			}
			// Upstream often pads terminal/noop deltas with empty noise fields
			// that clients ignore but pollute wire size / some parsers.
			for _, noise := range []string{"extra_fields", "refusal", "reasoning_content"} {
				if v, present := delta[noise]; present && isEmptyValue(v) {
					delete(delta, noise)
					changed = true
				}
			}
			// Drop a fully-empty delta ONLY when the choice carries no other
			// signal (no finish_reason): e.g. {"delta":{"function_call":null}}
			// reduced to {}. A delta with role/content:"" is meaningful and
			// never reaches this branch (those fields are preserved above).
			if len(delta) == 0 {
				if fr, _ := choice["finish_reason"].(string); fr == "" {
					return ""
				}
			}
		}
	}
	if !changed {
		return s
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return s
	}
	return string(out)
}

func aggregateCompletion(r io.Reader, model string) ([]byte, error) {
	var content, reasoning, role, respModel, respID, finish string
	var created int64
	var usage map[string]any
	// tool_calls arrive as streaming deltas: each chunk carries an index plus a
	// partial call (id/type/function.name on the first delta, argument text
	// fragments afterwards). Merge by index instead of appending raw fragments
	// so the folded completion holds whole calls.
	toolCalls := map[int]map[string]any{}
	var toolOrder []int
	var scanErr error

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		data := stripDataPrefix(scanner.Text())
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if v, ok := chunk["id"].(string); ok && v != "" {
			respID = v
		}
		if v, ok := chunk["model"].(string); ok && v != "" {
			respModel = v
		}
		if v, ok := chunk["created"].(float64); ok {
			created = int64(v)
		}
		if v, ok := chunk["usage"].(map[string]any); ok {
			usage = v
		}
		choices, _ := chunk["choices"].([]any)
		for _, c := range choices {
			choice, _ := c.(map[string]any)
			if delta, ok := choice["delta"].(map[string]any); ok {
				if v, ok := delta["role"].(string); ok && v != "" {
					role = v
				}
				if v, ok := delta["content"].(string); ok {
					content += v
				}
				if v, ok := delta["reasoning_content"].(string); ok {
					reasoning += v
				}
				if tcs, ok := delta["tool_calls"].([]any); ok {
					for _, tc := range tcs {
						call, ok := tc.(map[string]any)
						if !ok {
							continue
						}
						idx := 0
						if v, ok := call["index"].(float64); ok {
							idx = int(v)
						}
						merged, seen := toolCalls[idx]
						if !seen {
							merged = map[string]any{"index": idx}
							toolCalls[idx] = merged
							toolOrder = append(toolOrder, idx)
						}
						mergeToolCallDelta(merged, call)
					}
				}
			}
			if v, ok := choice["finish_reason"].(string); ok && v != "" {
				finish = v
			}
		}
	}
	if err := scanner.Err(); err != nil {
		scanErr = err
	}
	// A mid-stream read failure means the folded completion is truncated. The
	// host discards the payload entirely when the plugin returns an error
	// (sdk/api/handlers executeWithPluginExecutor), so fail fast here instead
	// of assembling a partial completion nobody can safely consume.
	if scanErr != nil {
		return nil, fmt.Errorf("upstream stream read error: %w", scanErr)
	}

	message := map[string]any{"role": firstNonEmpty(role, "assistant"), "content": content}
	if reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	if len(toolOrder) > 0 {
		sort.Ints(toolOrder)
		calls := make([]map[string]any, 0, len(toolOrder))
		for _, idx := range toolOrder {
			calls = append(calls, toolCalls[idx])
		}
		message["tool_calls"] = calls
	}
	if created == 0 {
		created = time.Now().Unix()
	}
	result := map[string]any{
		"id":      firstNonEmpty(respID, "chatcmpl-qwenwork"),
		"object":  "chat.completion",
		"created": created,
		"model":   firstNonEmpty(respModel, model),
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": firstNonEmpty(finish, "stop"),
		}},
	}
	if usage != nil {
		result["usage"] = usage
	}
	out, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// aggregateQoderSSE folds QwenWork's nested SSE stream into a single
// OpenAI chat.completion object. The gateway emits frames shaped:
//
//	data:{"headers":{...},"body":"<json-string>","statusCodeValue":200,...}
//
// where `body` is a JSON-encoded string that itself contains an OpenAI-style
// chunk: {"choices":[{"delta":{...}}],...}. We unwrap the outer envelope,
// then aggregate the inner chunks using the same logic as aggregateCompletion.
//
// Terminal frames: data:{"body":"[DONE]"} followed by an event:finish line
// with timing metadata (ignored).
func aggregateQoderSSE(r io.Reader, model string) ([]byte, error) {
	// Unwrap the nested SSE into an inner plain-text stream of OpenAI chunks,
	// then delegate to aggregateCompletion. We materialise the inner stream
	// into memory because the gateway's SSE is short-lived (one chat call)
	// and the inner stream is at most a few hundred KB.
	var inner strings.Builder
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			// Skip event:/id:/retry:/comment lines
			continue
		}
		payload := strings.TrimPrefix(line, "data:")
		bodyStr, errMsg, errStatus, ok := unwrapQwenSSEFrame(payload)
		if !ok {
			// A business error frame inside HTTP 200 must not be folded into
			// an empty completion: the client would see a successful 200 with
			// no content instead of an error.
			if errMsg != "" {
				status := frameErrorStatus(errStatus)
				return nil, upstreamFailureDetail(status, formatFrameErrorMessage(status, errMsg))
			}
			continue
		}
		// Re-emit the inner JSON as a standard "data:<json>\n" SSE frame so
		// aggregateCompletion's parser can consume it unchanged.
		inner.WriteString("data:")
		inner.WriteString(bodyStr)
		inner.WriteString("\n\n")
	}
	if err := scanner.Err(); err != nil {
		return nil, newPluginError("upstream_error", "qoder SSE read: "+err.Error(), http.StatusBadGateway)
	}
	if inner.Len() == 0 {
		return nil, newPluginError("upstream_error", "upstream returned no completion chunks", http.StatusBadGateway)
	}
	out, err := aggregateCompletion(strings.NewReader(inner.String()), model)
	if err != nil {
		return nil, newPluginError("upstream_error", err.Error(), http.StatusBadGateway)
	}
	return out, nil
}

// mergeToolCallDelta folds one streaming tool_call fragment into the merged
// call: scalar fields (id/type) are taken when first seen, function.name is
// concatenated (upstream may split it), and function.arguments text fragments
// are appended in arrival order.
func mergeToolCallDelta(merged, delta map[string]any) {
	for _, k := range []string{"id", "type"} {
		if _, present := merged[k]; !present {
			if v, ok := delta[k].(string); ok && v != "" {
				merged[k] = v
			}
		}
	}
	dfn, _ := delta["function"].(map[string]any)
	if dfn == nil {
		return
	}
	mfn, _ := merged["function"].(map[string]any)
	if mfn == nil {
		mfn = map[string]any{}
		merged["function"] = mfn
	}
	if v, ok := dfn["name"].(string); ok && v != "" {
		cur, _ := mfn["name"].(string)
		mfn["name"] = cur + v
	}
	if v, ok := dfn["arguments"].(string); ok && v != "" {
		cur, _ := mfn["arguments"].(string)
		mfn["arguments"] = cur + v
	}
}

func stripDataPrefix(s string) string {
	s = strings.TrimSpace(s)
	for strings.HasPrefix(s, "data:") {
		s = strings.TrimSpace(strings.TrimPrefix(s, "data:"))
	}
	return s
}

// unwrapQwenSSE extracts the inner OpenAI chunk payload from one QwenWork SSE
// data frame (compatibility wrapper; callers that need the business-error
// status use unwrapQwenSSEFrame). QwenWork surfaces upstream errors as an
// envelope carrying statusCodeValue >= 400 or an inner error code, so those are
// peeled into errMsg. Returns (body, errMsg, ok); ok=false for
// keepalive/[DONE]/empty.
func unwrapQwenSSE(payload string) (string, string, bool) {
	body, errMsg, _, ok := unwrapQwenSSEFrame(payload)
	return body, errMsg, ok
}

// unwrapQwenSSEFrame is unwrapQwenSSE plus the business-error HTTP status:
// either the envelope's statusCodeValue >= 400, or the numeric code inside the
// inner error object (400/401/403). errStatus is 0 when no status is known.
// A frame is either a plain OpenAI chunk (has "choices"/"object") or an
// envelope {"body": "<chunk>"} / {"body": {...}}.
func unwrapQwenSSEFrame(payload string) (string, string, int, bool) {
	text := strings.TrimSpace(payload)
	if text == "" || text == "[DONE]" || text == "{}" {
		return "", "", 0, false
	}
	var outer map[string]any
	if err := json.Unmarshal([]byte(text), &outer); err != nil {
		return text, "", 0, true
	}
	if _, has := outer["choices"]; has {
		return text, "", 0, true
	}
	if obj, _ := outer["object"].(string); obj == "chat.completion.chunk" || obj == "chat.completion" {
		return text, "", 0, true
	}
	// Top-level business error object (no envelope).
	if msg, status := bodyCodeFailure(text, 0); msg != "" {
		return "", msg, status, false
	}
	// Error envelope: {"headers":...,"body":"<err json>","statusCodeValue":403}
	if sv, ok := outer["statusCodeValue"].(float64); ok && sv >= 400 {
		msg, status := bodyCodeFailure(fmtBodyText(outer["body"]), int(sv))
		if msg == "" {
			msg = fmt.Sprintf("upstream %d", status)
		}
		return "", msg, status, false
	}
	inner, present := outer["body"]
	if !present {
		return "", "", 0, false
	}
	switch v := inner.(type) {
	case string:
		if v == "" || v == "[DONE]" || v == "{}" || v == "null" {
			return "", "", 0, false
		}
		if msg, status := bodyCodeFailure(v, 0); msg != "" {
			return "", msg, status, false
		}
		return v, "", 0, true
	case map[string]any, []any:
		raw, err := json.Marshal(v)
		if err != nil {
			return "", "", 0, false
		}
		s := string(raw)
		if s == "{}" || s == "[]" {
			return "", "", 0, false
		}
		if msg, status := bodyCodeFailure(s, 0); msg != "" {
			return "", msg, status, false
		}
		return s, "", 0, true
	default:
		return "", "", 0, false
	}
}

// fmtBodyText renders an envelope body (string or structured) as a string.
func fmtBodyText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any, []any:
		b, err := json.Marshal(x)
		if err != nil {
			return ""
		}
		return string(b)
	default:
		return ""
	}
}

// bodyCodeFailure returns a human message and HTTP status when the payload is
// a QwenWork business-error object ({"code":"403","message":...}) — the
// "Model is not available for this user" class. fallbackStatus is the outer
// envelope status when known. Code 400/401/403 is recognized even when the
// outer statusCodeValue was 200.
func bodyCodeFailure(raw string, fallbackStatus int) (string, int) {
	var inner map[string]any
	if json.Unmarshal([]byte(raw), &inner) != nil {
		if fallbackStatus >= 400 {
			return fmt.Sprintf("upstream %d: %s", fallbackStatus, truncateRedacted(raw, 200)), fallbackStatus
		}
		return "", 0
	}
	code := ""
	switch v := inner["code"].(type) {
	case string:
		code = v
	case float64:
		code = strconv.Itoa(int(v))
	}
	if code == "400" || code == "401" || code == "403" {
		status := 0
		if n, err := strconv.Atoi(code); err == nil {
			status = n
		}
		if fallbackStatus >= 400 {
			status = fallbackStatus
		}
		if m, _ := inner["message"].(string); m != "" {
			// Redact at the parse boundary so no caller can accidentally
			// surface a raw upstream message before its own redaction.
			return redactSecrets(m), status
		}
		return "upstream " + code, status
	}
	if fallbackStatus >= 400 {
		if m, _ := inner["message"].(string); m != "" {
			return redactSecrets(m), fallbackStatus
		}
		return fmt.Sprintf("upstream %d: %s", fallbackStatus, truncateRedacted(raw, 200)), fallbackStatus
	}
	return "", 0
}

// bodyCodeMessage is the message-only compatibility wrapper.
func bodyCodeMessage(raw string, status int) string {
	msg, _ := bodyCodeFailure(raw, status)
	return msg
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// isEmptyValue reports whether v is a "zero" SSE field that should be
// stripped from outgoing chunks. Used by cleanChunkJSON to drop the legacy
// function_call shell ({"name":"","arguments":""}) some upstreams emit on
// the terminal chunk — clients that strictly validate the delta will reject
// the shell as an invalid tool call.
func isEmptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		if len(x) == 0 {
			return true
		}
		for _, val := range x {
			if !isEmptyValue(val) {
				return false
			}
		}
		return true
	}
	return false
}
