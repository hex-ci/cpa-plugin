package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// stubChatResponse points the plugin's direct HTTP fallback at a canned
// upstream reply. Unit tests run without a host bridge, so hostHTTPDoStream /
// hostHTTPDo fall back to sharedHTTPClient.
func stubChatResponse(t *testing.T, status int, body string) {
	t.Helper()
	old := sharedHTTPClient()
	sharedClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	t.Cleanup(func() { sharedClient = old })
}

type recordedHostCall struct {
	method string
	body   []byte
}

func recordStreamHostCalls(t *testing.T, emitErr error) *[]recordedHostCall {
	t.Helper()
	old := streamHostCall
	calls := []recordedHostCall{}
	streamHostCall = func(method string, body []byte) ([]byte, error) {
		calls = append(calls, recordedHostCall{method: method, body: append([]byte(nil), body...)})
		if method == pluginabi.MethodHostStreamEmit {
			return nil, emitErr
		}
		return nil, nil
	}
	t.Cleanup(func() { streamHostCall = old })
	return &calls
}

func streamEmitDocs(t *testing.T, calls []recordedHostCall) []map[string]any {
	t.Helper()
	var docs []map[string]any
	for _, call := range calls {
		if call.method != pluginabi.MethodHostStreamEmit {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(call.body, &doc); err != nil {
			t.Fatalf("decode stream emit: %v; raw=%s", err, call.body)
		}
		docs = append(docs, doc)
	}
	return docs
}

func streamCloseCallCount(calls []recordedHostCall) int {
	count := 0
	for _, call := range calls {
		if call.method == pluginabi.MethodHostStreamClose {
			count++
		}
	}
	return count
}

func decodeEmitPayload(t *testing.T, doc map[string]any) string {
	t.Helper()
	encoded, _ := doc["payload"].(string)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode stream payload: %v; raw=%s", err, encoded)
	}
	return string(raw)
}

func executorTestRequestRaw(t *testing.T, streamID string) []byte {
	t.Helper()
	req := executorStreamRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model:   "pro",
			Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			Metadata: map[string]any{
				"request_path": "/v1/chat/completions",
			},
			StorageJSON: []byte(`{"auth":{"accessToken":"test-access-token"},"account":{"uid":""}}`),
			Stream:      streamID != "",
		},
		StreamID: streamID,
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func decodeTestEnvelope(t *testing.T, raw []byte) envelope {
	t.Helper()
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode envelope: %v; raw=%s", err, raw)
	}
	return env
}

const (
	qwenContentHelloFrame  = `data:{"headers":{},"body":"{\"choices\":[{\"delta\":{\"content\":\"Hello\"},\"index\":0}],\"id\":\"chatcmpl-x\",\"model\":\"pro\",\"object\":\"chat.completion.chunk\"}","statusCodeValue":200}` + "\n\n"
	qwenContentWorldFrame  = `data:{"headers":{},"body":"{\"choices\":[{\"delta\":{\"content\":\" world\"},\"index\":0}],\"id\":\"chatcmpl-x\",\"model\":\"pro\",\"object\":\"chat.completion.chunk\"}","statusCodeValue":200}` + "\n\n"
	qwenDoneFrame          = `data:{"body":"[DONE]"}` + "\n\n"
	qwenBusinessErrorFrame = `data:{"headers":{"Content-Type":["application/json"]},"body":"{\"code\":\"403\",\"message\":\"Model is not available for this user\"}","statusCodeValue":403,"statusCode":"FORBIDDEN"}` + "\n\n"
)

// A streaming executor must open the upstream synchronously and hand a non-2xx
// answer to the host as a typed envelope carrying http_status, not as a
// successful stream with an in-band error chunk. No host stream emit/close may
// happen on that path.
func TestStreamExecutorSynchronouslyReturnsUpstreamStatus(t *testing.T) {
	cases := []struct {
		status   int
		wantCode string
	}{
		{http.StatusUnauthorized, "credential_rejected"},
		{http.StatusForbidden, "credential_quota"},
		{http.StatusTooManyRequests, "transient_rate_limit"},
		{http.StatusServiceUnavailable, "upstream_error"},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			stubChatResponse(t, tc.status, "Bearer status-secret-token exhausted")
			calls := recordStreamHostCalls(t, nil)

			raw, err := handleExecStream(executorTestRequestRaw(t, "stream-4xx-"+http.StatusText(tc.status)))
			if err != nil {
				t.Fatalf("handler returned bare error: %v", err)
			}
			env := decodeTestEnvelope(t, raw)
			if env.OK || env.Error == nil {
				t.Fatalf("expected failure envelope, got %+v", env)
			}
			if env.Error.HTTPStatus != tc.status {
				t.Fatalf("http_status = %d, want %d; envelope=%+v", env.Error.HTTPStatus, tc.status, env.Error)
			}
			if env.Error.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", env.Error.Code, tc.wantCode)
			}
			if strings.Contains(env.Error.Message, "status-secret-token") {
				t.Fatalf("unredacted message: %q", env.Error.Message)
			}
			if len(*calls) != 0 {
				t.Fatalf("synchronous failure emitted host stream calls: %+v", *calls)
			}
		})
	}
}

// A business-error frame inside HTTP 200 (or a plain non-SSE JSON error body)
// must become a typed failure before the stream starts, not a 200 stream with
// an error payload.
func TestStreamExecutorReturnsTypedStatusOnBusinessErrorFrame(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "sse error envelope 403",
			body:       qwenBusinessErrorFrame,
			wantStatus: http.StatusForbidden,
			wantCode:   "credential_quota",
		},
		{
			name:       "inner code 403 inside 200 envelope",
			body:       `data:{"body":"{\"code\":\"403\",\"message\":\"not enabled\"}","statusCodeValue":200}` + "\n\n",
			wantStatus: http.StatusForbidden,
			wantCode:   "credential_quota",
		},
		{
			name:       "plain json error body",
			body:       `{"code":"401","message":"invalid signature"}`,
			wantStatus: http.StatusUnauthorized,
			wantCode:   "credential_rejected",
		},
		{
			name:       "empty stream",
			body:       "",
			wantStatus: http.StatusBadGateway,
			wantCode:   "upstream_error",
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubChatResponse(t, http.StatusOK, tc.body)
			calls := recordStreamHostCalls(t, nil)

			raw, err := handleExecStream(executorTestRequestRaw(t, "stream-business-"+string(rune('a'+i))))
			if err != nil {
				t.Fatalf("handler returned bare error: %v", err)
			}
			env := decodeTestEnvelope(t, raw)
			if env.OK || env.Error == nil {
				t.Fatalf("expected failure envelope, got %+v", env)
			}
			if env.Error.HTTPStatus != tc.wantStatus {
				t.Fatalf("http_status = %d, want %d; envelope=%+v", env.Error.HTTPStatus, tc.wantStatus, env.Error)
			}
			if env.Error.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", env.Error.Code, tc.wantCode)
			}
			if len(*calls) != 0 {
				t.Fatalf("synchronous frame failure emitted host stream calls: %+v", *calls)
			}
		})
	}
}

// Non-streaming execute keeps the upstream status on the envelope so the host
// can retry, cool down, or fail over instead of collapsing everything to 500.
func TestExecuteExecutorPreservesUpstreamStatus(t *testing.T) {
	cases := []struct {
		name       string
		httpStatus int
		body       string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "401",
			httpStatus: http.StatusUnauthorized,
			body:       "Bearer status-secret-token rejected",
			wantStatus: http.StatusUnauthorized,
			wantCode:   "credential_rejected",
		},
		{
			name:       "429",
			httpStatus: http.StatusTooManyRequests,
			body:       "Bearer status-secret-token rate limited",
			wantStatus: http.StatusTooManyRequests,
			wantCode:   "transient_rate_limit",
		},
		{
			name:       "503",
			httpStatus: http.StatusServiceUnavailable,
			body:       "upstream overloaded",
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "upstream_error",
		},
		{
			name:       "business error frame inside 200",
			httpStatus: http.StatusOK,
			body:       qwenBusinessErrorFrame,
			wantStatus: http.StatusForbidden,
			wantCode:   "credential_quota",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubChatResponse(t, tc.httpStatus, tc.body)

			raw, err := handleExecExecute(executorTestRequestRaw(t, ""))
			if err != nil {
				t.Fatalf("handler returned bare error: %v", err)
			}
			env := decodeTestEnvelope(t, raw)
			if env.OK || env.Error == nil {
				t.Fatalf("expected failure envelope, got %+v", env)
			}
			if env.Error.HTTPStatus != tc.wantStatus {
				t.Fatalf("http_status = %d, want %d; envelope=%+v", env.Error.HTTPStatus, tc.wantStatus, env.Error)
			}
			if env.Error.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", env.Error.Code, tc.wantCode)
			}
			if strings.Contains(env.Error.Message, "status-secret-token") {
				t.Fatalf("unredacted message: %q", env.Error.Message)
			}
		})
	}
}

// A mid-stream failure must travel in host.stream.emit's error / error_detail
// fields, never inside a payload chunk (a payload error is delivered to the
// client as a normal event).
func TestStreamEmitFailureUsesErrorDetailField(t *testing.T) {
	sent, err := streamFailureBody("stream-1", "busy Bearer secret-token", &pluginError{
		Code:              "transient_rate_limit",
		Message:           "busy Bearer secret-token",
		HTTPStatus:        http.StatusTooManyRequests,
		RetryAfterSeconds: 30,
	})
	if err != nil {
		t.Fatalf("build body: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(sent, &body); err != nil {
		t.Fatalf("decode emit body: %v; raw=%s", err, sent)
	}
	if _, ok := body["payload"]; ok {
		t.Fatalf("failure sent as a payload chunk: %s", sent)
	}
	errorText, _ := body["error"].(string)
	if !strings.Contains(errorText, "busy") || strings.Contains(errorText, "secret-token") {
		t.Fatalf("error = %#v, want redacted busy message", body["error"])
	}
	detail, ok := body["error_detail"].(map[string]any)
	if !ok {
		t.Fatalf("error_detail missing: %s", sent)
	}
	if detail["http_status"] != float64(http.StatusTooManyRequests) {
		t.Fatalf("error_detail.http_status = %#v", detail["http_status"])
	}
	if detail["retry_after_seconds"] != float64(30) {
		t.Fatalf("error_detail.retry_after_seconds = %#v", detail["retry_after_seconds"])
	}
	if detail["code"] != "transient_rate_limit" {
		t.Fatalf("error_detail.code = %#v", detail["code"])
	}
}

func TestPumpUpstreamMidStreamErrorUsesErrorDetail(t *testing.T) {
	calls := recordStreamHostCalls(t, nil)
	upstream := strings.NewReader(qwenContentHelloFrame + qwenBusinessErrorFrame)

	pumpUpstreamStream(upstream, nil, nil, "stream-pump-mid-error", false, "pro", "pro", "", time.Now(), "")

	emits := streamEmitDocs(t, *calls)
	if len(emits) != 2 {
		t.Fatalf("emits = %d, want 2 (content + failure)", len(emits))
	}
	if _, ok := emits[0]["payload"]; !ok {
		t.Fatalf("first emit is not a content chunk: %#v", emits[0])
	}
	if _, ok := emits[0]["error"]; ok {
		t.Fatalf("first emit unexpectedly carries error: %#v", emits[0])
	}
	if _, ok := emits[1]["payload"]; ok {
		t.Fatalf("mid-stream failure sent as a payload chunk: %#v", emits[1])
	}
	detail, ok := emits[1]["error_detail"].(map[string]any)
	if !ok {
		t.Fatalf("error_detail missing: %#v", emits[1])
	}
	if detail["http_status"] != float64(http.StatusForbidden) {
		t.Fatalf("error_detail.http_status = %#v", detail["http_status"])
	}
	if detail["code"] != "credential_quota" {
		t.Fatalf("error_detail.code = %#v", detail["code"])
	}
	if closes := streamCloseCallCount(*calls); closes != 1 {
		t.Fatalf("stream closes = %d, want 1", closes)
	}
}

func TestPumpUpstreamNormalSSEEmitsEachChunk(t *testing.T) {
	calls := recordStreamHostCalls(t, nil)
	upstream := strings.NewReader(qwenContentHelloFrame + qwenContentWorldFrame + qwenDoneFrame)

	pumpUpstreamStream(upstream, nil, nil, "stream-pump-normal", false, "pro", "pro", "", time.Now(), "")

	emits := streamEmitDocs(t, *calls)
	if len(emits) != 2 {
		t.Fatalf("emits = %d, want 2 content chunks", len(emits))
	}
	if _, ok := emits[0]["error"]; ok {
		t.Fatalf("normal stream emitted error: %#v", emits[0])
	}
	firstPayload := decodeEmitPayload(t, emits[0])
	secondPayload := decodeEmitPayload(t, emits[1])
	if !strings.Contains(firstPayload, "Hello") || !strings.Contains(secondPayload, " world") {
		t.Fatalf("payloads = %q / %q", firstPayload, secondPayload)
	}
	if closes := streamCloseCallCount(*calls); closes != 1 {
		t.Fatalf("stream closes = %d, want 1", closes)
	}
}

// The synchronous collect branch uses the same peek/replay open path; the
// first content frame must not be lost to peek lookahead.
func TestStreamExecutorSyncCollectPreservesAllChunks(t *testing.T) {
	stubChatResponse(t, http.StatusOK, qwenContentHelloFrame+qwenContentWorldFrame+qwenDoneFrame)

	raw, err := handleExecStream(executorTestRequestRaw(t, ""))
	if err != nil {
		t.Fatalf("handler returned error: %v", err)
	}
	env := decodeTestEnvelope(t, raw)
	if !env.OK || env.Error != nil {
		t.Fatalf("envelope = %+v", env)
	}
	var resp streamResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("decode stream response: %v", err)
	}
	if len(resp.Chunks) != 2 {
		t.Fatalf("chunks = %d, want 2: %s", len(resp.Chunks), env.Result)
	}
	if !strings.Contains(string(resp.Chunks[0].Payload), "Hello") {
		t.Fatalf("first chunk lost content: %s", resp.Chunks[0].Payload)
	}
	if !strings.Contains(string(resp.Chunks[1].Payload), " world") {
		t.Fatalf("second chunk lost content: %s", resp.Chunks[1].Payload)
	}
}

func TestExecuteExecutorAggregatesNormalSSE(t *testing.T) {
	stubChatResponse(t, http.StatusOK, qwenContentHelloFrame+qwenContentWorldFrame+qwenDoneFrame)

	raw, err := handleExecExecute(executorTestRequestRaw(t, ""))
	if err != nil {
		t.Fatalf("handler returned error: %v", err)
	}
	env := decodeTestEnvelope(t, raw)
	if !env.OK || env.Error != nil {
		t.Fatalf("envelope = %+v", env)
	}
	var resp pluginapi.ExecutorResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("decode executor response: %v", err)
	}
	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(resp.Payload, &completion); err != nil {
		t.Fatalf("decode completion: %v", err)
	}
	if len(completion.Choices) != 1 || completion.Choices[0].Message.Content != "Hello world" {
		t.Fatalf("completion = %s", resp.Payload)
	}
}

func TestBodyCodeMessageCompatibility(t *testing.T) {
	if got := bodyCodeMessage(`{"code":"403","message":"no access"}`, 0); got != "no access" {
		t.Fatalf("bodyCodeMessage = %q", got)
	}
	if msg, status := bodyCodeFailure(`{"code":"403"}`, 0); msg != "upstream 403" || status != http.StatusForbidden {
		t.Fatalf("bodyCodeFailure = %q/%d", msg, status)
	}
}

func TestBodyCodeFailureRedactsMessageAtParseBoundary(t *testing.T) {
	msg, status := bodyCodeFailure(`{"code":"403","message":"Bearer parse-secret-token rejected"}`, 0)
	if status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", status)
	}
	if strings.Contains(msg, "parse-secret-token") {
		t.Fatalf("message leaked secret: %q", msg)
	}
	if !strings.Contains(msg, "Bearer ***") {
		t.Fatalf("message not redacted as expected: %q", msg)
	}
}
