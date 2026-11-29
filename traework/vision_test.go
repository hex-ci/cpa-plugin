package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const imagePayloadJSON = `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":[{"type":"text","text":"这张图里有什么"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`

// withVisionFallback pins the switch for one test and restores it afterwards.
func withVisionFallback(t *testing.T, enabled bool) {
	t.Helper()
	previous := setVisionFallback(enabled)
	t.Cleanup(func() { setVisionFallback(previous) })
}

func TestHasNonTextPartDistinguishesImageAndText(t *testing.T) {
	cases := []struct {
		name    string
		content any
		want    bool
	}{
		{"nil content", nil, false},
		{"plain string", "纯文本", false},
		{"text parts only", []any{
			map[string]any{"type": "text", "text": "a"},
			map[string]any{"type": "text", "text": "b"},
		}, false},
		{"image alongside text", []any{
			map[string]any{"type": "text", "text": "看图"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}},
		}, true},
		{"audio only", []any{
			map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": "AAAA"}},
		}, true},
		{"unknown shape", map[string]any{"text": "not a part list"}, false},
		{"single text part object", map[string]any{"type": "text", "text": "单条"}, false},
		{"single image part object", map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": "https://example.com/a.png"},
		}, true},
		{"unmappable content", 42, true},
		{"bare string in part list", []any{"裸字符串"}, true},
		{"nil element in part list", []any{nil}, true},
	}
	for _, c := range cases {
		if got := hasNonTextPart(c.content); got != c.want {
			t.Errorf("%s: hasNonTextPart = %v, want %v", c.name, got, c.want)
		}
	}
}

// A single part object is off-spec, but it must not slip through as text.
func TestBuildSoloRequestRefusesSingleImagePartObject(t *testing.T) {
	withVisionFallback(t, true)
	payload := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}}]}`)
	if _, err := buildSoloRequest(payload, "deepseek-v4.1-flash"); err != errVisionUnsupported {
		t.Fatalf("err = %v, want errVisionUnsupported", err)
	}
}

func TestBuildSoloRequestRefusesImagePartsByDefault(t *testing.T) {
	withVisionFallback(t, true)
	if _, err := buildSoloRequest([]byte(imagePayloadJSON), "deepseek-v4.1-flash"); err != errVisionUnsupported {
		t.Fatalf("err = %v, want errVisionUnsupported", err)
	}
}

func TestBuildSoloRequestDropsImagePartsWhenFallbackOff(t *testing.T) {
	withVisionFallback(t, false)
	body, err := buildSoloRequest([]byte(imagePayloadJSON), "deepseek-v4.1-flash")
	if err != nil {
		t.Fatalf("buildSoloRequest: %v", err)
	}
	encoded := string(body)
	if strings.Contains(encoded, "image_url") || strings.Contains(encoded, "example.com") {
		t.Errorf("image part leaked upstream: %s", encoded)
	}
	if !strings.Contains(encoded, "这张图里有什么") {
		t.Errorf("text part missing: %s", encoded)
	}
}

func TestBuildSoloRequestKeepsTextOnlyTurnsWhenFallbackOn(t *testing.T) {
	withVisionFallback(t, true)
	payload := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":[{"type":"text","text":"你好"}]}]}`)
	body, err := buildSoloRequest(payload, "deepseek-v4.1-flash")
	if err != nil {
		t.Fatalf("a text-only turn must not be refused: %v", err)
	}
	if !strings.Contains(string(body), "你好") {
		t.Errorf("text part missing: %s", body)
	}
}

// The status is what lets the host fail over: 400 would be final, 503 is
// retryable, so the turn can be served by a vision-capable provider.
func TestExecExecuteReportsRetryableStatusForImageParts(t *testing.T) {
	withVisionFallback(t, true)
	storage := base64.StdEncoding.EncodeToString([]byte(`{"access_token":"stub-token"}`))
	payload := base64.StdEncoding.EncodeToString([]byte(imagePayloadJSON))
	request := fmt.Sprintf(`{"Model":"deepseek-v4.1-flash","StorageJSON":%q,"OriginalRequest":%q}`, storage, payload)

	out, err := handleExecExecute([]byte(request))
	if err != nil {
		t.Fatalf("handleExecExecute: %v", err)
	}
	var got envelope
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode envelope: %v (%s)", err, out)
	}
	if got.Error == nil {
		t.Fatalf("want an error envelope, got %s", out)
	}
	if got.Error.Code != "vision_unsupported" {
		t.Errorf("code = %q, want vision_unsupported", got.Error.Code)
	}
	if got.Error.HTTPStatus != 503 {
		t.Errorf("http_status = %d, want 503", got.Error.HTTPStatus)
	}
}

// The single-object shape is off-spec but accepted; its text must survive.
func TestBuildSoloRequestForwardsSingleTextPartObject(t *testing.T) {
	withVisionFallback(t, true)
	payload := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":{"type":"text","text":"单条文字"}}]}`)
	body, err := buildSoloRequest(payload, "deepseek-v4.1-flash")
	if err != nil {
		t.Fatalf("buildSoloRequest: %v", err)
	}
	if !strings.Contains(string(body), "单条文字") {
		t.Errorf("text part missing: %s", body)
	}
}

func TestExecStreamReportsRetryableStatusForImageParts(t *testing.T) {
	withVisionFallback(t, true)
	storage := base64.StdEncoding.EncodeToString([]byte(`{"access_token":"stub-token"}`))
	payload := base64.StdEncoding.EncodeToString([]byte(imagePayloadJSON))
	request := fmt.Sprintf(`{"Model":"deepseek-v4.1-flash","StorageJSON":%q,"OriginalRequest":%q,"stream_id":""}`, storage, payload)

	out, err := handleExecStream([]byte(request))
	if err != nil {
		t.Fatalf("handleExecStream: %v", err)
	}
	var got envelope
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode envelope: %v (%s)", err, out)
	}
	if got.Error == nil {
		t.Fatalf("want an error envelope, got %s", out)
	}
	if got.Error.Code != "vision_unsupported" {
		t.Errorf("code = %q, want vision_unsupported", got.Error.Code)
	}
	if got.Error.HTTPStatus != 503 {
		t.Errorf("http_status = %d, want 503", got.Error.HTTPStatus)
	}
}

func TestParseTopLevelConfigReadsVisionFallback(t *testing.T) {
	for _, key := range []string{"vision_fallback", "vision-fallback"} {
		values, err := parseTopLevelConfigScalars([]byte(key + ": false\n"))
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if values[key] != "false" {
			t.Errorf("%s = %q, want false", key, values[key])
		}
		if _, err := parseTopLevelConfigScalars([]byte(key + ": maybe\n")); err == nil {
			t.Errorf("%s: a non-boolean value must be rejected", key)
		}
	}
}
