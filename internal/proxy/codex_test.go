package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bacnh85/yardmaster/internal/auth"
	"github.com/bacnh85/yardmaster/internal/config"
	"github.com/bacnh85/yardmaster/internal/provider"
	"github.com/bacnh85/yardmaster/internal/store"
)

// codexUpstream is a Codex-backend stub: it records the exact path, headers and
// the decoded request body, then answers with Responses SSE.
type codexUpstream struct {
	path     string
	headers  http.Header
	body     map[string]any
	rawBody  string
	requests int
}

func newCodexUpstream(t *testing.T) (*codexUpstream, *httptest.Server) {
	t.Helper()
	u := &codexUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.requests++
		u.path = r.URL.Path
		u.headers = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		u.rawBody = string(raw)
		json.Unmarshal(raw, &u.body)
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		ev := func(name string, data map[string]any) {
			b, _ := json.Marshal(data)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
		}
		ev("response.output_text.delta", map[string]any{"delta": "codex-hi"})
		ev("response.output_item.added", map[string]any{"output_index": 1, "item": map[string]any{
			"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "lookup", "arguments": ""}})
		ev("response.function_call_arguments.delta", map[string]any{"item_id": "fc_1", "delta": `{"q":1}`})
		ev("response.completed", map[string]any{"response": map[string]any{
			"id": "r1", "object": "response", "status": "completed",
			"usage": map[string]any{"input_tokens": 12, "output_tokens": 3,
				"input_tokens_details": map[string]any{"cached_tokens": 4}}}})
		f.Flush()
	}))
	t.Cleanup(srv.Close)
	return u, srv
}

// codexProxy wires a proxy whose Codex provider points at the given upstream.
func codexProxy(t *testing.T, baseURL string, models ...string) *Proxy {
	t.Helper()
	if len(models) == 0 {
		models = []string{"gpt-5.6-luna"}
	}
	st, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{Providers: []*config.Provider{{
		Name: "openai-codex", Wire: "responses", BaseURL: baseURL, Models: models,
		Auth: config.AuthConf{Type: "oauth", OAuth: []*config.OAuthAcct{{
			Name: "main", Kind: "codex", AccessTok: "at-codex", AccountID: "acct-77",
			ExpiresAt: time.Now().Add(time.Hour).Unix(),
		}}},
	}}}
	pool := auth.NewOAuthPool(st)
	t.Cleanup(pool.Close)
	pool.RegisterConfig(cfg)
	p := NewProxy(provider.New(cfg), st, nil)
	p.Pool = pool
	p.Version = "1.2.3"
	return p
}

// Translated chat → Codex: include/reasoning/prompt_cache_key are added, the
// credential identity + cache-continuity headers are complete, and the usage
// still lands as chat-shaped tokens.
func TestCodexTranslatedChatRequest(t *testing.T) {
	up, srv := newCodexUpstream(t)
	p := codexProxy(t, srv.URL)
	ts := httptest.NewServer(http.HandlerFunc(p.ServeChat))
	defer ts.Close()

	req, _ := http.NewRequest("POST", ts.URL,
		strings.NewReader(`{"model":"gpt-5.6-luna","stream":true,"reasoning_effort":"high",
			"messages":[{"role":"system","content":"be terse"},{"role":"user","content":"yo"}]}`))
	req.Header.Set("x-session-id", "sess-abc")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	stream := string(body)
	for _, want := range []string{`"content":"codex-hi"`, `"prompt_tokens":12`, `"completion_tokens":3`, `"call_1"`, "[DONE]"} {
		if !strings.Contains(stream, want) {
			t.Fatalf("client stream missing %q: %s", want, stream)
		}
	}

	// exact upstream contract
	if up.path != "/responses" {
		t.Errorf("upstream path = %q, want /responses", up.path)
	}
	for k, want := range map[string]string{
		"Authorization":       "Bearer at-codex",
		"chatgpt-account-id":  "acct-77",
		"OpenAI-Beta":         "responses=experimental",
		"originator":          "codex_cli_rs",
		"session-id":          "sess-abc",
		"x-client-request-id": "sess-abc",
	} {
		if got := up.headers.Get(k); got != want {
			t.Errorf("upstream %s = %q, want %q", k, got, want)
		}
	}
	if ua := up.headers.Get("User-Agent"); !strings.HasPrefix(ua, "codex_cli_rs/") {
		t.Errorf("codex user agent lost to the attribution UA: %q", ua)
	}
	if got := up.headers.Get("Accept"); got != "text/event-stream, application/json" {
		t.Errorf("Accept = %q", got)
	}
	if up.body["store"] != false {
		t.Errorf("store must be false: %v", up.body["store"])
	}
	inc, _ := up.body["include"].([]any)
	if len(inc) != 1 || inc[0] != "reasoning.encrypted_content" {
		t.Errorf("include = %v", up.body["include"])
	}
	r, _ := up.body["reasoning"].(map[string]any)
	if r["effort"] != "high" || r["summary"] != "auto" {
		t.Errorf("reasoning = %v", up.body["reasoning"])
	}
	if up.body["prompt_cache_key"] != "sess-abc" {
		t.Errorf("prompt_cache_key = %v", up.body["prompt_cache_key"])
	}
	if up.body["instructions"] != "be terse" {
		t.Errorf("instructions = %v", up.body["instructions"])
	}
}

// Anthropic client → Codex: identical Codex opt-ins, translated through the
// chat hub.
func TestCodexTranslatedAnthropicRequest(t *testing.T) {
	up, srv := newCodexUpstream(t)
	p := codexProxy(t, srv.URL)
	ts := httptest.NewServer(http.HandlerFunc(p.ServeMessages))
	defer ts.Close()

	resp, err := http.Post(ts.URL, "application/json",
		strings.NewReader(`{"model":"gpt-5.6-luna","stream":true,"max_tokens":64,
			"system":"sys","messages":[{"role":"user","content":"yo"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	io.ReadAll(resp.Body)
	inc, _ := up.body["include"].([]any)
	if len(inc) != 1 || inc[0] != "reasoning.encrypted_content" {
		t.Fatalf("anthropic→codex include = %v", up.body["include"])
	}
	if up.body["store"] != false {
		t.Fatalf("store = %v", up.body["store"])
	}
}

// Native Responses client → Codex provider: same-wire pass-through preserves
// include/reasoning/prompt_cache_key and the encrypted reasoning items.
func TestCodexNativeResponsesPassThrough(t *testing.T) {
	up, srv := newCodexUpstream(t)
	p := codexProxy(t, srv.URL)
	ts := httptest.NewServer(http.HandlerFunc(p.ServeResponses))
	defer ts.Close()

	in := `{"model":"gpt-5.6-luna","stream":true,"store":false,
		"include":["reasoning.encrypted_content","other.thing"],
		"reasoning":{"effort":"medium","summary":"detailed"},
		"prompt_cache_key":"client-key",
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},
		         {"type":"reasoning","id":"rs_1","encrypted_content":"ENCRYPTED"}]}`
	resp, err := http.Post(ts.URL, "application/json", strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	io.ReadAll(resp.Body)

	// untouched: client-supplied values win
	inc, _ := up.body["include"].([]any)
	if len(inc) != 2 || inc[1] != "other.thing" {
		t.Fatalf("include not preserved: %v", up.body["include"])
	}
	r, _ := up.body["reasoning"].(map[string]any)
	if r["summary"] != "detailed" {
		t.Fatalf("reasoning not preserved: %v", up.body["reasoning"])
	}
	if up.body["prompt_cache_key"] != "client-key" {
		t.Fatalf("prompt_cache_key not preserved: %v", up.body["prompt_cache_key"])
	}
	// the encrypted reasoning item must survive byte-for-byte
	items, _ := up.body["input"].([]any)
	found := false
	for _, it := range items {
		m, _ := it.(map[string]any)
		if m["type"] == "reasoning" && m["encrypted_content"] == "ENCRYPTED" {
			found = true
		}
	}
	if !found {
		t.Fatalf("encrypted reasoning item dropped: %s", up.rawBody)
	}
}

// Codex cache continuity: a native Responses client whose only session hint is
// its own prompt_cache_key must get the session headers for free.
func TestCodexSessionHeadersFromPromptCacheKey(t *testing.T) {
	up, srv := newCodexUpstream(t)
	p := codexProxy(t, srv.URL)
	ts := httptest.NewServer(http.HandlerFunc(p.ServeResponses))
	defer ts.Close()
	resp, err := http.Post(ts.URL, "application/json",
		strings.NewReader(`{"model":"gpt-5.6-luna","stream":true,"prompt_cache_key":"pc-9",
			"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.ReadAll(resp.Body)
	if got := up.headers.Get("session-id"); got != "pc-9" {
		t.Fatalf("session-id = %q, want pc-9", got)
	}
	if got := up.headers.Get("x-client-request-id"); got != "pc-9" {
		t.Fatalf("x-client-request-id = %q, want pc-9", got)
	}
}

// A client that sends NO session identity at all (pi via the router: no
// x-session-id header, no prompt_cache_key, no user field) still gets a stable
// upstream routing hint, so the Codex prompt cache can land on a warm machine
// on the next turn. Without it the backend routes freely and hits collapse.
func TestCodexFallbackSessionFromInboundKey(t *testing.T) {
	up, srv := newCodexUpstream(t)
	p := codexProxy(t, srv.URL)
	// mirror the real server: InboundKey rides the request context, set by wrap
	h := func(key string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			p.ServeChat(w, r.WithContext(WithInboundKey(r.Context(), key)))
		}
	}
	ts := httptest.NewServer(h("PI Agent"))
	defer ts.Close()

	send := func(text string) {
		req, _ := http.NewRequest("POST", ts.URL,
			strings.NewReader(`{"model":"gpt-5.6-luna","stream":true,
				"messages":[{"role":"user","content":"`+text+`"}]}`))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		io.ReadAll(resp.Body)
	}
	send("ping")

	want := codexFallbackSession(WithInboundKey(context.Background(), "PI Agent"), "gpt-5.6-luna")
	if !strings.HasPrefix(want, "ym-") || len(want) != 27 {
		t.Fatalf("fallback session shape = %q", want)
	}
	if got := up.body["prompt_cache_key"]; got != want {
		t.Fatalf("prompt_cache_key = %v, want %q", got, want)
	}
	for _, h := range []string{"session-id", "x-client-request-id"} {
		if got := up.headers.Get(h); got != want {
			t.Fatalf("%s = %q, want %q", h, got, want)
		}
	}

	// Stable across turns: a second request gets the same hint.
	send("ping2")
	if got := up.body["prompt_cache_key"]; got != want {
		t.Fatalf("second turn prompt_cache_key = %v, want stable %q", got, want)
	}

	// Distinct inbound keys / models must not share a routing group.
	if other := codexFallbackSession(WithInboundKey(context.Background(), "Win11 Dev"), "gpt-5.6-luna"); other == want {
		t.Fatalf("two inbound keys collided on one routing hint: %q", want)
	}
	if codexFallbackSession(WithInboundKey(context.Background(), "PI Agent"), "gpt-6.2-sol") == want {
		t.Fatalf("two models collided on one routing hint: %q", want)
	}

	// A different inbound key on the wire yields its own hint end-to-end.
	ts2 := httptest.NewServer(h("Win11 Dev"))
	defer ts2.Close()
	req, _ := http.NewRequest("POST", ts2.URL,
		strings.NewReader(`{"model":"gpt-5.6-luna","stream":true,
			"messages":[{"role":"user","content":"ping"}]}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.ReadAll(resp.Body)
	if got := up.body["prompt_cache_key"]; got == want {
		t.Fatalf("a second inbound key reused %q instead of its own group", want)
	}
}

// Precedence guard: a client that DOES send an identity keeps it — the
// fallback may never overwrite a real conversation id.
func TestCodexFallbackSessionIgnoredWhenClientSendsIdentity(t *testing.T) {
	up, srv := newCodexUpstream(t)
	p := codexProxy(t, srv.URL)
	ts := httptest.NewServer(http.HandlerFunc(p.ServeChat))
	defer ts.Close()

	req, _ := http.NewRequest("POST", ts.URL,
		strings.NewReader(`{"model":"gpt-5.6-luna","stream":true,
			"messages":[{"role":"user","content":"ping"}]}`))
	req.Header.Set("x-session-id", "sess-abc")
	req = req.WithContext(WithInboundKey(req.Context(), "PI Agent"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.ReadAll(resp.Body)

	if got := up.body["prompt_cache_key"]; got != "sess-abc" {
		t.Fatalf("prompt_cache_key = %v, want the client's sess-abc", got)
	}
}

// Non-codex providers on the same wire must NOT receive a synthesized hint:
// prompt_cache_key stays absent when the client sent none.
func TestCodexFallbackSessionNotAppliedToPlainOpenAI(t *testing.T) {
	up, srv := newCodexUpstream(t)
	p := codexProxy(t, srv.URL)
	p.Reg.Config().Providers[0].Auth = config.AuthConf{
		Type: "static", Keys: []string{"sk-test"}, KeyLabels: []string{"OA test"},
	}
	ts := httptest.NewServer(http.HandlerFunc(p.ServeChat))
	defer ts.Close()

	req, _ := http.NewRequest("POST", ts.URL,
		strings.NewReader(`{"model":"gpt-5.6-luna","stream":true,
			"messages":[{"role":"user","content":"ping"}]}`))
	req = req.WithContext(WithInboundKey(req.Context(), "PI Agent"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.ReadAll(resp.Body)

	if got, ok := up.body["prompt_cache_key"]; ok {
		t.Fatalf("plain openai provider got a codex routing hint: %v", got)
	}
}

// A non-streaming chat client against Codex: the upstream is asked to stream
// (stream:false is a 400 there) and the SSE is folded back into one JSON
// completion with usage. This is what the dashboard playground and retest do.
func TestCodexNonStreamingChatIsFolded(t *testing.T) {
	up, srv := newCodexUpstream(t)
	p := codexProxy(t, srv.URL)
	ts := httptest.NewServer(http.HandlerFunc(p.ServeChat))
	defer ts.Close()

	resp, err := http.Post(ts.URL, "application/json",
		strings.NewReader(`{"model":"gpt-5.6-luna","stream":false,
			"messages":[{"role":"user","content":"ping"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if up.body["stream"] != true {
		t.Fatalf("upstream stream = %v, want true (Codex 400s stream:false)", up.body["stream"])
	}
	if strings.Contains(string(body), "event:") || strings.Contains(string(body), "data: ") {
		t.Fatalf("non-streaming client received SSE: %s", body)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("non-stream client body is not JSON: %v (%s)", err, body)
	}
	choices, _ := out["choices"].([]any)
	if len(choices) == 0 {
		t.Fatalf("no choices: %s", body)
	}
	msg, _ := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "codex-hi" {
		t.Fatalf("content = %v (%s)", msg["content"], body)
	}
	usage, _ := out["usage"].(map[string]any)
	if usage["prompt_tokens"] != float64(12) || usage["completion_tokens"] != float64(3) {
		t.Fatalf("usage = %v", usage)
	}
	// the fold must forward the openai-standard cached-tokens dialect: pi's
	// status bar reads ONLY prompt_tokens_details.cached_tokens, so without it
	// a real cache hit displays as CH0%.
	det, _ := usage["prompt_tokens_details"].(map[string]any)
	if det["cached_tokens"] != float64(4) {
		t.Fatalf("prompt_tokens_details.cached_tokens = %v, want 4 (usage=%v)", det["cached_tokens"], usage)
	}
	if usage["cache_read_tokens"] != float64(4) {
		t.Fatalf("cache_read_tokens = %v, want 4", usage["cache_read_tokens"])
	}
	// and the store records the hit, so the dashboard/soak query sees it
	time.Sleep(700 * time.Millisecond) // store flushes on a 500ms ticker
	rows, err := p.Store.Recent(10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].CacheRead != 4 {
		t.Fatalf("store CacheRead = %+v, want 4", rows)
	}
}

// An OpenAI *platform* provider on the same wire must NOT receive Codex-only
// fields (include/reasoning) for a translated chat request.
func TestOpenAIResponsesProviderOmitsCodexFields(t *testing.T) {
	up, srv := newCodexUpstream(t)
	st, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &config.Config{Providers: []*config.Provider{{
		Name: "openai", Wire: "responses", BaseURL: srv.URL, Models: []string{"gpt-5.5"},
		Auth: config.AuthConf{Type: "static", Keys: []string{"sk-oa"}},
	}}}
	p := NewProxy(provider.New(cfg), st, nil)
	ts := httptest.NewServer(http.HandlerFunc(p.ServeChat))
	defer ts.Close()
	resp, err := http.Post(ts.URL, "application/json",
		strings.NewReader(`{"model":"gpt-5.5","stream":false,"reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.ReadAll(resp.Body)
	if up.body["include"] != nil {
		t.Fatalf("platform Responses upstream got Codex include: %v", up.body["include"])
	}
	if up.body["reasoning"] != nil {
		t.Fatalf("platform Responses upstream got Codex reasoning: %v", up.body["reasoning"])
	}
	if got := up.headers.Get("Authorization"); got != "Bearer sk-oa" {
		t.Fatalf("static bearer: %q", got)
	}
	if up.headers.Get("chatgpt-account-id") != "" || up.headers.Get("originator") != "" {
		t.Fatalf("platform request carried Codex identity headers")
	}
	if up.path != "/responses" {
		t.Fatalf("path = %q", up.path)
	}
}

// The playground probes oauth providers through the same builder + pool. The
// Codex backend only accepts stream:true (a non-stream request is a 400), so
// the probe asks for a stream and folds the SSE back into one response.
func TestProbeOAuthAccount(t *testing.T) {
	var gotAuth, gotPath string
	var gotBody map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		json.NewDecoder(r.Body).Decode(&gotBody)
		if gotBody["stream"] != true {
			// the real backend's exact rejection — keeps this test honest
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"detail":"Stream must be set to true"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", `{"type":"response.completed","response":{"id":"r1","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"pong"}]}],"usage":{"input_tokens":3,"output_tokens":1}}}`)
	}))
	defer up.Close()
	p := codexProxy(t, up.URL)
	res, err := p.Probe(t.Context(), "openai-codex", "gpt-5.6-luna",
		[]ChatMessage{{Role: "user", Content: "ping"}}, 16, 0)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if res.Text != "pong" || res.TokIn != 3 || res.TokOut != 1 {
		t.Fatalf("probe result: %+v", res)
	}
	if gotAuth != "Bearer at-codex" {
		t.Fatalf("probe auth: %q", gotAuth)
	}
	if gotPath != "/responses" {
		t.Fatalf("probe path: %q", gotPath)
	}
	if gotBody["stream"] != true {
		t.Fatalf("probe stream: %v (Codex 400s non-streaming requests)", gotBody["stream"])
	}
	if inc, _ := gotBody["include"].([]any); len(inc) != 1 {
		t.Fatalf("probe include: %v", gotBody["include"])
	}
}

// A disabled account is never selected by the probe.
func TestProbeOAuthSkipsDisabledAccounts(t *testing.T) {
	var gotAuth string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{"output":[],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer up.Close()
	st, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &config.Config{Providers: []*config.Provider{{
		Name: "openai-codex", Wire: "responses", BaseURL: up.URL, Models: []string{"m"},
		Auth: config.AuthConf{Type: "oauth", OAuth: []*config.OAuthAcct{
			{Name: "off", Kind: "codex", AccessTok: "at-off", Disabled: true},
			{Name: "on", Kind: "codex", AccessTok: "at-on"},
		}},
	}}}
	pool := auth.NewOAuthPool(st)
	defer pool.Close()
	pool.RegisterConfig(cfg)
	p := NewProxy(provider.New(cfg), st, nil)
	p.Pool = pool
	if _, err := p.Probe(t.Context(), "openai-codex", "m", nil, 8, 0); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer at-on" {
		t.Fatalf("disabled account dispatched: %q", gotAuth)
	}
}

// extra_headers stays the final user override: it wins over the Codex identity
// headers set by buildUpstream.
func TestCodexExtraHeadersWinOverIdentity(t *testing.T) {
	up, srv := newCodexUpstream(t)
	p := codexProxy(t, srv.URL)
	p.Reg.Config().Providers[0].ExtraHeaders = map[string]string{
		"openai-beta": "responses=override",
		"x-custom":    "yes",
	}
	ts := httptest.NewServer(http.HandlerFunc(p.ServeChat))
	defer ts.Close()
	resp, err := http.Post(ts.URL, "application/json",
		strings.NewReader(`{"model":"gpt-5.6-luna","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.ReadAll(resp.Body)
	if got := up.headers.Get("openai-beta"); got != "responses=override" {
		t.Fatalf("extra_headers did not win: %q", got)
	}
	if got := up.headers.Get("x-custom"); got != "yes" {
		t.Fatalf("extra header missing: %q", got)
	}
	// the identity headers the override did not name are intact
	if got := up.headers.Get("originator"); got != "codex_cli_rs" {
		t.Fatalf("originator = %q", got)
	}
	if got := up.headers.Get("chatgpt-account-id"); got != "acct-77" {
		t.Fatalf("chatgpt-account-id = %q", got)
	}
}

// Subscription traffic must not claim pay-as-you-go spend: a Codex dispatch
// records 0 cost even when the model carries a catalog price, while the same
// model on the API-key provider still bills.
func TestCodexSubscriptionCostIsZero(t *testing.T) {
	_, srv := newCodexUpstream(t)
	p := codexProxy(t, srv.URL)
	p.Cost = func(string) config.Cost { return config.Cost{Input: 4, Output: 20} }
	ts := httptest.NewServer(http.HandlerFunc(p.ServeChat))
	defer ts.Close()
	resp, err := http.Post(ts.URL, "application/json",
		strings.NewReader(`{"model":"gpt-5.6-luna","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	time.Sleep(700 * time.Millisecond) // store flushes on a 500ms ticker
	rows, err := p.Store.Recent(10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows: %d", len(rows))
	}
	if rows[0].CostUSD != 0 {
		t.Fatalf("subscription dispatch reported %v USD", rows[0].CostUSD)
	}
	if rows[0].TokIn == 0 {
		t.Fatalf("tokens must still be counted: %+v", rows[0])
	}
}

// Native Responses clients get the same treatment: stream:false (or an absent
// stream) is forced to true upstream and folded back into one response object.
// Without the force, the passthrough branch dispatches stream:false and the
// Codex backend answers 400 "Stream must be set to true".
func TestCodexNativeResponsesNonStreamIsFolded(t *testing.T) {
	up := &codexUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.requests++
		up.path = r.URL.Path
		up.headers = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		up.rawBody = string(raw)
		json.Unmarshal(raw, &up.body)
		if up.body["stream"] != true {
			// the real backend's exact rejection
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"detail":"Stream must be set to true"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		ev := func(name string, data map[string]any) {
			b, _ := json.Marshal(data)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
		}
		ev("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "delta": "pong"})
		ev("response.completed", map[string]any{"type": "response.completed", "response": map[string]any{
			"id": "r1", "object": "response", "status": "completed",
			"output": []any{map[string]any{"type": "message", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": "pong"}}}},
			"usage": map[string]any{"input_tokens": 7, "output_tokens": 2}}})
	}))
	defer srv.Close()
	p := codexProxy(t, srv.URL)
	ts := httptest.NewServer(http.HandlerFunc(p.ServeResponses))
	defer ts.Close()

	for _, body := range []string{
		`{"model":"gpt-5.6-luna","stream":false,"input":[{"role":"user","content":"ping"}]}`,
		`{"model":"gpt-5.6-luna","input":[{"role":"user","content":"ping"}]}`, // stream omitted
	} {
		resp, err := http.Post(ts.URL, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("request %s → %d: %s", body, resp.StatusCode, out)
		}
		if up.body["stream"] != true {
			t.Fatalf("upstream stream = %v, want true", up.body["stream"])
		}
		if strings.Contains(string(out), "event:") || strings.Contains(string(out), "data:") {
			t.Fatalf("native non-stream client received SSE: %s", out)
		}
		var obj map[string]any
		if err := json.Unmarshal(out, &obj); err != nil {
			t.Fatalf("client body is not a JSON response object: %v (%s)", err, out)
		}
		if obj["status"] != "completed" || obj["object"] != "response" {
			t.Fatalf("response object = %v", obj)
		}
		usage, _ := obj["usage"].(map[string]any)
		if usage["input_tokens"] != float64(7) {
			t.Fatalf("usage missing from the folded response: %v", obj["usage"])
		}
	}
}
