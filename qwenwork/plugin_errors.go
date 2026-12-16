// plugin_errors.go carries structured plugin errors to the host.
//
// The host only builds a typed error (and keeps the upstream HTTP status) when
// the envelope error block carries http_status. A bare Go error degrades to
// HTTP 500 internal_server_error, so a 401/403/429 from the upstream would look
// like a hard plugin fault and could not be retried, cooled, or failed over to
// another credential.
package main

import (
	"encoding/json"
	"errors"
	"net/http"
)

// pluginError is the structured error block used both in non-streaming
// envelopes and in host.stream.emit error_detail frames.
type pluginError struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	HTTPStatus        int    `json:"http_status,omitempty"`
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty"`
	CredentialScoped  bool   `json:"credential_scoped,omitempty"`
}

func (e *pluginError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func newPluginError(code, message string, status int) *pluginError {
	return &pluginError{
		Code:       code,
		Message:    redactSecrets(message),
		HTTPStatus: status,
	}
}

// upstreamFailureDetail maps an upstream HTTP status to the host's error code
// taxonomy so retry/cooldown/credential handling behaves correctly.
func upstreamFailureDetail(status int, message string) *pluginError {
	code := "upstream_error"
	credentialScoped := false
	switch status {
	case http.StatusUnauthorized:
		code = "credential_rejected"
		credentialScoped = true
	case http.StatusForbidden:
		code = "credential_quota"
	case http.StatusTooManyRequests:
		code = "transient_rate_limit"
	}
	return &pluginError{
		Code:             code,
		Message:          redactSecrets(message),
		HTTPStatus:       status,
		CredentialScoped: credentialScoped,
	}
}

// errorEnvelopeWithStatus renders a classified failure envelope. Message text
// is redacted before it can reach logs or clients.
func errorEnvelopeWithStatus(code, message string, status int) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &pluginError{
		Code:       code,
		Message:    redactSecrets(message),
		HTTPStatus: status,
	}})
	return raw
}

// errorEnvelopeWithDetail renders a pluginError as the envelope error block.
func errorEnvelopeWithDetail(detail *pluginError) []byte {
	if detail == nil {
		return errorEnvelope("plugin_error", "plugin failure")
	}
	safe := *detail
	safe.Message = redactSecrets(safe.Message)
	// errorEnvelopeWithStatus only carries code/message/http_status. Keep the
	// full pluginError object whenever a field it cannot express
	// (retry_after_seconds or credential_scoped) is set, so the host still
	// receives those fields.
	if safe.RetryAfterSeconds == 0 && !safe.CredentialScoped {
		return errorEnvelopeWithStatus(safe.Code, safe.Message, safe.HTTPStatus)
	}
	raw, _ := json.Marshal(envelope{OK: false, Error: &safe})
	return raw
}

// asPluginError extracts a classified pluginError from an error chain. It
// returns nil for bare Go errors, which should keep the generic 500 path.
func asPluginError(err error) *pluginError {
	if err == nil {
		return nil
	}
	var detail *pluginError
	if errors.As(err, &detail) {
		return detail
	}
	return nil
}
