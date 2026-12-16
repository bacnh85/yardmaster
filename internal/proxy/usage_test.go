package proxy

import (
	"encoding/json"
	"testing"
)

// feed SSE lines into a tee and return the parsed usage
func teeUsage(t *testing.T, wire string, lines ...string) Usage {
	t.Helper()
	tee := NewUsageTee(wire)
	for _, l := range lines {
		tee.Write([]byte(l + "\n"))
	}
	return tee.usage
}

func TestUsageOpenAICacheShapes(t *testing.T) {
	cases := []struct {
		name           string
		usage          map[string]any
		wantIn, wantCR int
	}{
		{"openai+deepseek nested", map[string]any{
			"prompt_tokens": 100, "completion_tokens": 7,
			"prompt_tokens_details": map[string]any{"cached_tokens": 40}}, 60, 40},
		{"deepseek legacy flat", map[string]any{
			"prompt_tokens": 100, "completion_tokens": 7,
			"prompt_cache_hit_tokens": 40, "prompt_cache_miss_tokens": 60}, 60, 40},
		{"house/translate top-level", map[string]any{
			"prompt_tokens": 100, "completion_tokens": 7, "cache_read_tokens": 40}, 60, 40},
		{"no cache fields", map[string]any{
			"prompt_tokens": 100, "completion_tokens": 7}, 100, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := `{"id":"c","object":"chat.completion.chunk","model":"m","choices":[],"usage":` + jsonMust(tc.usage) + `}`
			u := teeUsage(t, "openai", "data: "+b, "data: [DONE]")
			if u.In != tc.wantIn || u.CacheR != tc.wantCR || u.Out != 7 {
				t.Fatalf("got in=%d cacheR=%d out=%d, want in=%d cacheR=%d out=7", u.In, u.CacheR, u.Out, tc.wantIn, tc.wantCR)
			}
		})
	}
}

func TestUsageResponsesCacheExclusive(t *testing.T) {
	u := teeUsage(t, "responses", `event: response.completed`,
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":100,"output_tokens":4,"input_tokens_details":{"cached_tokens":40}}}}`)
	if u.In != 60 || u.CacheR != 40 || u.Out != 4 {
		t.Fatalf("got in=%d cacheR=%d out=%d, want 60/40/4", u.In, u.CacheR, u.Out)
	}
}

func TestUsageAnthropicUnchanged(t *testing.T) {
	// anthropic input_tokens already excludes cache reads — no subtraction
	u := teeUsage(t, "anthropic",
		`event: message_start`,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":50,"cache_read_input_tokens":30}}}`,
		`event: message_delta`,
		`data: {"type":"message_delta","usage":{"output_tokens":4}}`)
	if u.In != 50 || u.CacheR != 30 || u.Out != 4 {
		t.Fatalf("got in=%d cacheR=%d out=%d, want 50/30/4", u.In, u.CacheR, u.Out)
	}
}

func TestParseUsageJSONOpenAI(t *testing.T) {
	body := `{"usage":{"prompt_tokens":100,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":40}}}`
	u := ParseUsageJSON("openai", []byte(body))
	if u.In != 60 || u.CacheR != 40 || u.Out != 7 {
		t.Fatalf("got in=%d cacheR=%d out=%d, want 60/40/7", u.In, u.CacheR, u.Out)
	}
}

func jsonMust(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// A misreporting upstream (cached > prompt) must not leave tok_in
// cache-INCLUSIVE — the store invariant is tok_in excludes cache_read.
func TestUsageOpenAIMisreportedCachedClamped(t *testing.T) {
	u := ParseUsageJSON("openai", []byte(`{"usage":{"prompt_tokens":100,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":300}}}`))
	if u.In != 0 || u.CacheR != 300 {
		t.Fatalf("got in=%d cacheR=%d, want 0/300 (clamped, not 100 inclusive)", u.In, u.CacheR)
	}
	u2 := teeUsage(t, "responses",
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":50,"output_tokens":4,"input_tokens_details":{"cached_tokens":80}}}}`)
	if u2.In != 0 || u2.CacheR != 80 {
		t.Fatalf("got in=%d cacheR=%d, want 0/80 (clamped, not 50 inclusive)", u2.In, u2.CacheR)
	}
}

// Z.ai shape: cache fields arrive only in message_delta, never message_start.
func TestUsageAnthropicZaiStreamCacheInDelta(t *testing.T) {
	u := teeUsage(t, "anthropic",
		`event: message_start`,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
		`event: message_delta`,
		`data: {"type":"message_delta","usage":{"input_tokens":27,"output_tokens":8,"cache_read_input_tokens":2688}}`)
	if u.In != 27 || u.CacheR != 2688 || u.Out != 8 {
		t.Fatalf("got in=%d cacheR=%d out=%d, want 27/2688/8", u.In, u.CacheR, u.Out)
	}
}

// System One decision bodies: usage is {input_tokens, output_tokens} and
// output is always free — nothing else on this wire parses as usage.
func TestUsageClassifierSystemOne(t *testing.T) {
	u := ParseUsageJSON("classifier", []byte(`{"model":"typesafe/jev-1.13.0","answers":{"q":{"type":"noul","noul":0.96}},"usage":{"input_tokens":609,"output_tokens":0}}`))
	if u.In != 609 || u.Out != 0 {
		t.Fatalf("got in=%d out=%d, want 609/0", u.In, u.Out)
	}
	if u.Estimate {
		t.Fatal("exact usage must not degrade to estimate")
	}
	// missing usage → estimate fallback (estBytes/4), never 0/0 silently
	e := ParseUsageJSON("classifier", []byte(`{"answers":{}}`))
	if !e.Estimate || e.In == 0 {
		t.Fatalf("missing usage: got %+v, want estimate>0", e)
	}
}

// Gemini wire: usageMetadata on alt=sse chunks and full generateContent
// bodies. promptTokenCount is cache-INCLUSIVE (report cache-exclusive for the
// store invariant); thoughtsTokenCount folds into output.
func TestUsageGemini(t *testing.T) {
	u := teeUsage(t, "gemini",
		`data: {"candidates":[{"content":{"parts":[{"text":"a"}]}}]}`,
		`data: {"candidates":[{"content":{"parts":[{"text":"b"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":3,"thoughtsTokenCount":2,"cachedContentTokenCount":40,"totalTokenCount":105}}`)
	if u.In != 60 || u.CacheR != 40 || u.Out != 5 {
		t.Fatalf("stream: got in=%d cacheR=%d out=%d, want 60/40/5 (cache-exclusive, thoughts folded)", u.In, u.CacheR, u.Out)
	}
	j := ParseUsageJSON("gemini", []byte(`{"candidates":[{"content":{"parts":[{"text":"x"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}`))
	if j.In != 10 || j.Out != 4 {
		t.Fatalf("non-stream: got in=%d out=%d, want 10/4", j.In, j.Out)
	}
	if j.Estimate {
		t.Fatal("exact usage must not degrade to estimate")
	}
}

func TestUsageTeeCapsOversizedLine(t *testing.T) {
	tee := NewUsageTee("openai")
	big := make([]byte, 2*1024*1024)
	for i := range big {
		big[i] = 'a'
	}
	tee.Write(big)
	if len(tee.line) > maxUsageLineBytes {
		t.Fatalf("tee.line grew to %d bytes (> %d)", len(tee.line), maxUsageLineBytes)
	}
	tee.Write([]byte("more\n"))
	tee.Write([]byte(`data: {"usage":{"prompt_tokens":12,"completion_tokens":3}}` + "\n"))
	if tee.usage.In != 12 || tee.usage.Out != 3 {
		t.Fatalf("normal line after overflow failed to parse: %+v", tee.usage)
	}
}
