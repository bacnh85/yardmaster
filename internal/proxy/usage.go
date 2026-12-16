package proxy

import (
	"encoding/json"
	"strings"
)

// Usage captures token accounting from the stream or response body.
type Usage struct {
	In       int
	Out      int
	CacheR   int
	CacheW   int
	Estimate bool
	estBytes int
}

func (u *Usage) AddBytes(n int) { u.estBytes += n }

// Estimate returns a chars/4 fallback when the upstream never reported usage.
func (u Usage) Estimated() Usage {
	if u.In > 0 || u.Out > 0 {
		return u
	}
	return Usage{In: u.estBytes / 4, Out: 0, Estimate: true}
}

const maxUsageLineBytes = 1 << 20

// UsageTee incrementally parses SSE lines out of a raw byte stream to extract
// usage without buffering or blocking the stream.
type UsageTee struct {
	wire         string
	line         []byte
	lineOverflow bool
	usage        Usage
}

func NewUsageTee(wire string) *UsageTee {
	return &UsageTee{wire: wire}
}

func (t *UsageTee) Write(p []byte) {
	t.usage.AddBytes(len(p))
	for len(p) > 0 {
		i := indexByte(p, '\n')
		if i < 0 {
			if !t.lineOverflow {
				if len(t.line)+len(p) > maxUsageLineBytes {
					t.lineOverflow = true
					t.line = t.line[:0]
				} else {
					t.line = append(t.line, p...)
				}
			}
			return
		}
		if t.lineOverflow {
			t.lineOverflow = false
			t.line = t.line[:0]
		} else if len(t.line)+i > maxUsageLineBytes {
			t.line = t.line[:0]
		} else {
			t.line = append(t.line, p[:i]...)
			t.consumeLine()
			t.line = t.line[:0]
		}
		p = p[i+1:]
	}
}

func (t *UsageTee) consumeLine() {
	line := strings.TrimRight(string(t.line), "\r")
	if !strings.HasPrefix(line, "data:") {
		return
	}
	data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if data == "" || data == "[DONE]" {
		return
	}
	// cheap prefilter: only JSON-decode lines that can carry usage
	if !strings.Contains(data, "usage") && !strings.Contains(data, "message_start") {
		return
	}
	var m map[string]any
	if json.Unmarshal([]byte(data), &m) != nil {
		return
	}
	t.parse(m)
}

func (t *UsageTee) parse(m map[string]any) {
	if t.wire == "classifier" {
		// System One decision bodies: usage is {input_tokens, output_tokens},
		// output always free/0 — no cache fields exist on this wire
		if u, ok := m["usage"].(map[string]any); ok && u != nil {
			t.usage.In = num(u["input_tokens"])
			t.usage.Out = num(u["output_tokens"])
		}
		return
	}
	if t.wire == "anthropic" {
		switch m["type"] {
		case "message": // full non-streaming message body
			if u, ok := m["usage"].(map[string]any); ok {
				t.usage.In = num(u["input_tokens"])
				t.usage.Out = num(u["output_tokens"])
				t.usage.CacheR = num(u["cache_read_input_tokens"])
				t.usage.CacheW = num(u["cache_creation_input_tokens"])
			}
		case "message_start":
			msg, _ := m["message"].(map[string]any)
			if u, ok := msg["usage"].(map[string]any); ok {
				t.usage.In = num(u["input_tokens"])
				t.usage.CacheR = num(u["cache_read_input_tokens"])
				t.usage.CacheW = num(u["cache_creation_input_tokens"])
			}
		case "message_delta":
			if u, ok := m["usage"].(map[string]any); ok {
				if v := num(u["output_tokens"]); v > 0 {
					t.usage.Out = v
				}
				if v := num(u["input_tokens"]); v > 0 {
					t.usage.In = v
				}
				// Z.ai reports cache fields only here, not in message_start
				if v := num(u["cache_read_input_tokens"]); v > 0 {
					t.usage.CacheR = v
				}
				if v := num(u["cache_creation_input_tokens"]); v > 0 {
					t.usage.CacheW = v
				}
			}
		}
		return
	}
	if t.wire == "responses" {
		// responses fast path: usage rides response.completed/incomplete events,
		// or sits top-level on a full non-stream body
		u, _ := m["usage"].(map[string]any)
		if u == nil {
			if resp, ok := m["response"].(map[string]any); ok {
				switch m["type"] {
				case "response.completed", "response.incomplete":
					u, _ = resp["usage"].(map[string]any)
				}
			}
		}
		if u != nil {
			t.usage.In = num(u["input_tokens"])
			t.usage.Out = num(u["output_tokens"])
			if d, ok := u["input_tokens_details"].(map[string]any); ok {
				t.usage.CacheR = num(d["cached_tokens"])
			}
			// input_tokens includes cached tokens — report cache-exclusive so
			// cost = In*input + CacheR*cache_read doesn't double-count them.
			// Unconditional with a 0-clamp: a misreporting upstream (cached > input)
			// must not leave tok_in cache-inclusive and break the store invariant.
			if t.usage.CacheR > 0 {
				t.usage.In = max(0, t.usage.In-t.usage.CacheR)
			}
		}
		return
	}
	if t.wire == "gemini" {
		// gemini alt=sse chunks and full generateContent bodies alike carry
		// usageMetadata; promptTokenCount is cache-INCLUSIVE (same convention
		// as openai prompt_tokens) — report cache-exclusive for the store
		// invariant, thoughts fold into output (openai reasoning convention)
		if u, ok := m["usageMetadata"].(map[string]any); ok && u != nil {
			t.usage.In = num(u["promptTokenCount"])
			t.usage.Out = num(u["candidatesTokenCount"]) + num(u["thoughtsTokenCount"])
			t.usage.CacheR = num(u["cachedContentTokenCount"])
			if t.usage.CacheR > 0 {
				t.usage.In = max(0, t.usage.In-t.usage.CacheR)
			}
		}
		return
	}
	// openai chunk
	if u, ok := m["usage"].(map[string]any); ok && u != nil {
		applyOpenAIUsage(&t.usage, u)
	}
}

// openaiCacheRead reads cache-hit input tokens in the openai-family usage
// shapes: prompt_tokens_details.cached_tokens (OpenAI, DeepSeek), DeepSeek's
// legacy flat prompt_cache_hit_tokens, or OpenRouter-style cache_read_tokens.
func openaiCacheRead(u map[string]any) int {
	if d, ok := u["prompt_tokens_details"].(map[string]any); ok {
		if v := num(d["cached_tokens"]); v > 0 {
			return v
		}
	}
	if v := num(u["prompt_cache_hit_tokens"]); v > 0 {
		return v
	}
	if v := num(u["cache_read_tokens"]); v > 0 {
		return v
	}
	return num(u["cache_read_input_tokens"])
}

// applyOpenAIUsage fills usage from an openai chat-chunk usage object.
func applyOpenAIUsage(usage *Usage, u map[string]any) {
	if v := num(u["prompt_tokens"]); v > 0 {
		usage.In = v
	}
	if v := num(u["completion_tokens"]); v > 0 {
		usage.Out = v
	}
	usage.CacheR = openaiCacheRead(u)
	// prompt_tokens includes cached tokens (OpenAI/DeepSeek) — report
	// cache-exclusive so cost accounting doesn't double-count them. Unconditional
	// with a 0-clamp: misreported cached > prompt must not leave tok_in inclusive.
	if usage.CacheR > 0 {
		usage.In = max(0, usage.In-usage.CacheR)
	}
	usage.CacheW = num(u["cache_write_tokens"])
	if usage.CacheW == 0 {
		usage.CacheW = num(u["cache_creation_input_tokens"])
	}
}

// Usage returns the parsed usage (with estimate fallback) — call after the
// stream ends.
func (t *UsageTee) Usage() Usage {
	u := t.usage
	if u.In == 0 && u.Out == 0 {
		e := u.Estimated()
		u.In, u.Estimate = e.In, true
	}
	return u
}

// ParseUsageJSON extracts usage from a full non-stream response body.
func ParseUsageJSON(wire string, body []byte) Usage {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return Usage{Estimate: true}
	}
	t := &UsageTee{wire: wire}
	t.parse(m)
	u := t.usage
	if u.In == 0 && u.Out == 0 {
		e := Usage{estBytes: len(body)}.Estimated()
		u = Usage{In: e.In, Estimate: true}
	}
	return u
}

func num(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int64:
		return int(n)
	case int:
		return n
	}
	return 0
}

func indexByte(p []byte, c byte) int {
	for i, b := range p {
		if b == c {
			return i
		}
	}
	return -1
}
