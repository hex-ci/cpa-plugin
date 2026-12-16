// upstream_open.go opens a chat upstream synchronously and classifies the
// answer before any stream response is handed back to the host.
//
// Once a streaming executor has answered HTTP 200, every later failure can only
// travel as an in-band error frame, so a 401/403/429/5xx discovered after that
// point reaches the client as a normal stream event and the host can no longer
// apply its retry, credential failover, or cooldown rules. Opening here keeps
// those failures on the typed-envelope path, where the status is still ours to
// choose.
package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// maxChatStreamPeekBytes bounds how much of an HTTP 200 stream is inspected
// while looking for the first meaningful frame. Normal streams answer the first
// data line almost immediately; this only prevents an upstream that never
// sends a frame from being buffered without limit.
const maxChatStreamPeekBytes = 1 << 20

// openUpstreamStream performs one upstream attempt and, when it succeeds,
// returns the live stream plus a reader that replays from its first byte.
// Non-2xx answers and business-error frames inside an HTTP 200 stream return a
// classified *pluginError.
func openUpstreamStream(ctx context.Context, sa *storedAuth, encodedBody, chatURL, modelKey string) (*hostHTTPStream, io.Reader, *pluginError) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL, strings.NewReader(encodedBody))
	if err != nil {
		return nil, nil, newPluginError("internal_error", "request build: "+err.Error(), http.StatusInternalServerError)
	}
	if err := applyCosyHeaders(httpReq, sa, encodedBody, chatURL, modelKey, true); err != nil {
		return nil, nil, newPluginError("internal_error", "cosy: "+err.Error(), http.StatusInternalServerError)
	}
	stream, statusCode, _, err := hostHTTPDoStream(httpReq)
	if err != nil {
		return nil, nil, newPluginError("upstream_error", "http_error: "+err.Error(), http.StatusBadGateway)
	}

	if statusCode >= 400 {
		payload, _ := io.ReadAll(newHostStreamReader(stream))
		stream.Close()
		detail := upstreamFailureDetail(statusCode, formatUpstreamStatusBody(statusCode, string(payload)))
		if reconcileAfterOpenFailure(sa, statusCode, string(payload)) {
			detail.CredentialScoped = true
		}
		return nil, nil, detail
	}

	br := bufio.NewReader(newHostStreamReader(stream))
	head, frameFailure, readErr := peekChatStreamHead(br)
	if readErr != nil {
		stream.Close()
		return nil, nil, newPluginError("upstream_error", "upstream stream read error: "+readErr.Error(), http.StatusBadGateway)
	}
	if frameFailure != nil {
		if frameFailure.HTTPStatus >= http.StatusBadRequest && reconcileAfterOpenFailure(sa, frameFailure.HTTPStatus, frameFailure.Message) {
			frameFailure.CredentialScoped = true
		}
		stream.Close()
		return nil, nil, frameFailure
	}
	return stream, io.MultiReader(bytes.NewReader(head), br), nil
}

// peekChatStreamHead reads until the first content data frame so a business
// error carried inside an HTTP 200 stream (statusCodeValue >= 400, nested error
// code, or a plain non-SSE JSON error body) becomes a synchronous failure.
// Every byte consumed is returned in head and must be replayed by the caller;
// the bufio.Reader is returned via the caller's MultiReader so bytes buffered
// ahead are preserved too.
func peekChatStreamHead(br *bufio.Reader) ([]byte, *pluginError, error) {
	var head []byte
	for len(head) < maxChatStreamPeekBytes {
		line, readErr := br.ReadBytes('\n')
		if len(line) > 0 {
			head = append(head, line...)
			trimmed := strings.TrimSpace(string(line))
			switch {
			case trimmed == "":
			case strings.HasPrefix(trimmed, "data:"):
				payload := strings.TrimPrefix(trimmed, "data:")
				_, errMsg, errStatus, ok := unwrapQwenSSEFrame(payload)
				if !ok && errMsg != "" {
					status := frameErrorStatus(errStatus)
					return head, upstreamFailureDetail(status, formatFrameErrorMessage(status, errMsg)), nil
				}
				if ok {
					return head, nil, nil
				}
				// Keepalive / [DONE] / empty envelope: keep looking for the
				// first content frame.
			case strings.HasPrefix(trimmed, "{"):
				// QwenWork's agent_chat_generation endpoint always answers
				// with SSE (the request body forces stream:true even for
				// non-streaming clients), so a plain JSON body on HTTP 200 is
				// an upstream error payload, never a legitimate completion.
				// The old scanner loop skipped these lines and treated the
				// response as a successful zero-chunk stream.
				rest, _ := io.ReadAll(io.LimitReader(br, 64*1024))
				head = append(head, rest...)
				raw := strings.TrimSpace(trimmed + "\n" + string(rest))
				msg, status := bodyCodeFailure(raw, 0)
				if status < 400 {
					status = http.StatusBadGateway
				}
				if msg == "" {
					msg = raw
				}
				return head, upstreamFailureDetail(status, formatFrameErrorMessage(status, msg)), nil
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				return head, nil, readErr
			}
			return head, upstreamFailureDetail(http.StatusBadGateway, "upstream returned no completion chunks"), nil
		}
	}
	return head, nil, nil
}

func frameErrorStatus(status int) int {
	if status >= 400 {
		return status
	}
	return http.StatusBadGateway
}

func formatUpstreamStatusBody(status int, body string) string {
	return fmt.Sprintf("upstream %d: %s", status, truncateRedacted(body, 200))
}

func formatFrameErrorMessage(status int, message string) string {
	message = strings.TrimSpace(message)
	if message == "" {
		return fmt.Sprintf("upstream %d", status)
	}
	// bodyCodeFailure may already include the "upstream <n>: " fallback.
	if strings.HasPrefix(message, "upstream ") {
		return truncateRedacted(message, 200)
	}
	return fmt.Sprintf("upstream %d: %s", status, truncateRedacted(message, 200))
}

// reconcileAfterOpenFailure lets the account lifecycle react to a hard credit
// error before the failure is reported. It reports whether the whole credential
// (not just this model) should be treated as unusable.
func reconcileAfterOpenFailure(sa *storedAuth, status int, body string) bool {
	if sa == nil || sa.Account.UID == "" {
		return false
	}
	reconcileAfterExecutorError(sa.Account.UID, status, body)
	return isHardCreditError(status, body)
}
