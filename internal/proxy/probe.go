package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/bacnh85/yardmaster/internal/config"
	"github.com/bacnh85/yardmaster/internal/provider"
	"github.com/bacnh85/yardmaster/internal/translate"
)

// ChatMessage is one playground conversation turn.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ProbeResult is the playground response for one one-shot request.
type ProbeResult struct {
	Text    string  `json:"text"`
	TokIn   int     `json:"tok_in"`
	TokOut  int     `json:"tok_out"`
	CostUSD float64 `json:"cost_usd"`
	TTFTms  float64 `json:"ttft_ms"`
	DurMs   float64 `json:"dur_ms"`
}

// Probe sends a one-shot non-streaming chat request to one provider and
// returns the assistant text + usage. keyIndex picks the static key
// (out-of-range/negative → first, matching the old always-Keys[0] behavior).
// OpenAI chat wire is the hub: buildUpstream translates it to the provider's
// wire. Non-empty messages replaces the single user message from prompt.
//
// OAuth-backed providers probe through the same request builder and pool as
// normal dispatch: keyIndex selects the enabled account (same positional rule
// as a static key). The credential is never inspected — setOAuthAuth picks the
// account-kind headers.
func (p *Proxy) Probe(ctx context.Context, name, model string, messages []ChatMessage, maxTokens, keyIndex int) (ProbeResult, error) {
	var pv *config.Provider
	for _, x := range p.Reg.Config().Providers {
		if x.Name == name {
			pv = x
			break
		}
	}
	if pv == nil {
		return ProbeResult{}, fmt.Errorf("no provider %q", name)
	}
	tgt := &provider.Target{Provider: pv, AuthType: "static"}
	if pv.Auth.Type == "oauth" {
		var accts []*config.OAuthAcct
		for _, a := range pv.Auth.OAuth {
			if !a.Disabled {
				accts = append(accts, a)
			}
		}
		if len(accts) == 0 {
			return ProbeResult{}, fmt.Errorf("provider %q has no enabled oauth account", name)
		}
		if keyIndex < 0 || keyIndex >= len(accts) {
			keyIndex = 0
		}
		tgt.AuthType, tgt.AcctName = "oauth", accts[keyIndex].Name
	} else {
		if len(pv.Auth.Keys) == 0 {
			return ProbeResult{}, fmt.Errorf("provider %q has no static API key", name)
		}
		if keyIndex < 0 || keyIndex >= len(pv.Auth.Keys) {
			keyIndex = 0
		}
		tgt.APIKey = pv.Auth.Keys[keyIndex]
	}
	if maxTokens <= 0 || maxTokens > 4096 {
		maxTokens = 256
	}
	if len(messages) == 0 {
		messages = []ChatMessage{{Role: "user", Content: "hi"}}
	}
	upModel := provider.UpstreamModel(pv, model)
	msgs := make([]any, len(messages))
	for i, m := range messages {
		msgs[i] = map[string]any{"role": m.Role, "content": m.Content}
	}
	req := map[string]any{
		"model": upModel, "stream": false, "max_tokens": maxTokens,
		"messages": msgs,
	}
	httpReq, err := p.buildUpstream(ctx, tgt, WireOpenAI, upModel, req, nil, true, "")
	if err != nil {
		return ProbeResult{}, err
	}
	start := time.Now()
	resp, err := p.do(tgt, httpReq)
	if err != nil {
		return ProbeResult{}, err
	}
	defer resp.Body.Close()
	ttft := time.Since(start) // headers received = first byte for non-streaming
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return ProbeResult{}, err
	}
	if resp.StatusCode >= 400 {
		snippet := string(body)
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return ProbeResult{}, fmt.Errorf("http %d: %s", resp.StatusCode, snippet)
	}
	// Codex streams unconditionally (stream:false is a 400 upstream): fold the
	// SSE back into the response object probeParse expects.
	if t := bytes.TrimSpace(body); acctKind(tgt) == "codex" && (bytes.HasPrefix(t, []byte("event:")) || bytes.HasPrefix(t, []byte("data:"))) {
		obj := translate.ResponsesSSEToResponse(body)
		if obj == nil {
			return ProbeResult{}, fmt.Errorf("upstream stream ended without a terminal response event")
		}
		body, _ = json.Marshal(obj)
	}
	text, usage := probeParse(pv.Wire, body)
	out := ProbeResult{
		Text: text, TokIn: usage.In, TokOut: usage.Out,
		TTFTms: float64(ttft.Milliseconds()), DurMs: float64(time.Since(start).Milliseconds()),
	}
	if p.HasCost() {
		c := p.CostFor(model)
		out.CostUSD = float64(usage.In)/1e6*c.Input + float64(usage.Out)/1e6*c.Output
	}
	return out, nil
}

// probeParse extracts assistant text + usage from a non-streaming upstream
// body in the provider's wire shape.
func probeParse(wire string, body []byte) (string, Usage) {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return "", Usage{}
	}
	switch wire {
	case WireAnthropic:
		var sb strings.Builder
		for _, c := range asAnySlice(m["content"]) {
			if cm, ok := c.(map[string]any); ok && cm["type"] == "text" {
				if s, ok := cm["text"].(string); ok {
					sb.WriteString(s)
				}
			}
		}
		return sb.String(), ParseUsageJSON(wire, body)
	case WireResponses, WireGemini:
		// normalize to the chat hub, then read the openai shape; gemini usage
		// rides the hub usage map after GeminiRespToChat (cache-exclusive)
		if wire == WireGemini {
			m = translate.GeminiRespToChat(m, "")
		} else {
			m = translate.ResponsesRespToChat(m)
		}
		b, _ := json.Marshal(m)
		return probeOpenAIText(m), ParseUsageJSON(WireOpenAI, b)
	default:
		return probeOpenAIText(m), ParseUsageJSON(wire, body)
	}
}

func probeOpenAIText(m map[string]any) string {
	choices, _ := m["choices"].([]any)
	if len(choices) == 0 {
		return ""
	}
	c, _ := choices[0].(map[string]any)
	msg, _ := c["message"].(map[string]any)
	switch t := msg["content"].(type) {
	case string:
		return t
	case []any: // content parts
		var sb strings.Builder
		for _, p := range t {
			if pm, ok := p.(map[string]any); ok {
				if s, ok := pm["text"].(string); ok {
					sb.WriteString(s)
				}
			}
		}
		return sb.String()
	}
	return ""
}

func asAnySlice(v any) []any {
	s, _ := v.([]any)
	return s
}
