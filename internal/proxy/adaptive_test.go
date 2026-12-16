package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacnh85/yardmaster/internal/auth"
	"github.com/bacnh85/yardmaster/internal/config"
	"github.com/bacnh85/yardmaster/internal/provider"
)

func TestAdaptiveScores(t *testing.T) {
	now := time.Now()
	pool := adaptivePoolKey{combo: "combo/m", stream: true}
	keys := []adaptiveKey{{adaptivePoolKey: pool}, {adaptivePoolKey: pool, member: 1}}
	var scores adaptiveScores
	wantPick := func(gen uint64, candidates []adaptiveKey, want int, at time.Time) {
		t.Helper()
		if got := scores.pick(gen, pool, candidates, at); got != want {
			t.Fatalf("pick=%d want=%d", got, want)
		}
	}
	warm := func(gen uint64, at time.Time, a, b time.Duration) {
		for range adaptiveSamples {
			scores.observe(gen, keys[0], at, a)
			scores.observe(gen, keys[1], at, b)
		}
	}
	wantPick(1, keys[:1], -1, now)
	for i := range 4 {
		wantPick(1, keys, i%2, now)
	}
	warm(1, now, 2*time.Second, time.Second)
	for i := 1; i <= 20; i++ {
		want := 1
		if i == 10 {
			want = 0
		}
		wantPick(1, keys, want, now)
	}
	later := now.Add(adaptiveTTL)
	wantPick(1, keys, 0, later)
	scores.observe(1, keys[0], later, 10*time.Millisecond)
	if sample := scores.samples[keys[0]]; sample.count != 1 || sample.ewma != float64(10*time.Millisecond) {
		t.Fatalf("stale sample wasn't reset: %+v", sample)
	}
	warm(2, later, time.Second, time.Second)
	wantPick(2, keys, 0, later) // configured order wins ties
	scores.observe(1, keys[0], later.Add(time.Second), time.Hour)
	wantPick(1, keys, -1, later)
	wantPick(2, keys, 0, later)
}

func TestAdaptiveKeyIsolation(t *testing.T) {
	pool := adaptivePoolKey{combo: "combo/m", stream: true}
	p := &config.Provider{Auth: config.AuthConf{Keys: []string{"a", "b"}, KeyLabels: []string{"dup", "dup"}}}
	a := &provider.Target{Provider: p, APIKey: "a"}
	b := &provider.Target{Provider: p, APIKey: "b"}
	k := scoreKey(pool, a, "m")
	for _, other := range []adaptiveKey{
		scoreKey(pool, b, "m"),
		scoreKey(pool, a, "elsewhere"),
		scoreKey(adaptivePoolKey{combo: pool.combo}, a, "m"),
		scoreKey(adaptivePoolKey{combo: "combo/other", stream: true}, a, "m"),
	} {
		if other == k {
			t.Fatal("cross-contaminated samples")
		}
	}
	a.ComboMember++
	if k == scoreKey(pool, a, "m") {
		t.Fatal("same connection in another member shares score")
	}
}

func TestAdaptiveWarmupWithRotatingKeys(t *testing.T) {
	cfg := adaptiveFixture("http://127.0.0.1:9", "http://127.0.0.1:9")
	cfg.Routing.Rotation = "round_robin"
	cfg.Providers[0].Auth.Keys = []string{"a0", "a1"}
	cfg.Providers[1].Auth.Keys = []string{"b0", "b1"}
	p := NewProxy(provider.New(cfg), nil, nil)
	pool := adaptivePoolKey{combo: "combo/m"}
	for range 4 * adaptiveSamples {
		tgts := p.Reg.Resolve(pool.combo, []string{"*"})
		head := p.adaptiveOrder(tgts, tgts, nil, pool)[0]
		p.adaptive.observe(head.AdaptiveGen, scoreKey(pool, head, head.ModelOverride), time.Now(), time.Millisecond)
	}
	if len(p.adaptive.samples) != 4 {
		t.Fatalf("rotation starved some connections: got %d samples keys, want 4", len(p.adaptive.samples))
	}
	for _, sample := range p.adaptive.samples {
		if sample.count != adaptiveSamples {
			t.Fatalf("connection never warmed: got %d want %d", sample.count, adaptiveSamples)
		}
	}
}

func adaptiveFixture(a, b string) *config.Config {
	return &config.Config{
		Providers: []*config.Provider{
			{Name: "a", BaseURL: a, Wire: WireOpenAI, Auth: config.AuthConf{Keys: []string{"ka"}}, HeadersTimeoutS: 1},
			{Name: "b", BaseURL: b, Wire: WireOpenAI, Auth: config.AuthConf{Keys: []string{"kb"}}},
		},
		Combos: []*config.Combo{{Name: "m", Strategy: "adaptive", Members: []*config.ComboMember{
			{Provider: "a", Model: "model-a"}, {Provider: "b", Model: "model-b"},
		}}},
	}
}

func adaptiveRequest(ctx context.Context, stream bool, session string) *http.Request {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":"combo/m","stream":%t,"messages":[{"role":"user","content":"hi"}]}`, stream)))
	req.Header.Set("x-session-id", session)
	return req.WithContext(WithStartTime(ctx, time.Now()))
}

func adaptiveJSON(w http.ResponseWriter) {
	io.WriteString(w, `{"id":"m","choices":[{"index":0,"message":{"role":"assistant","content":"yes"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000000}}`)
}

const adaptiveSSE = "data: {\"id\":\"m\",\"object\":\"chat.completion.chunk\",\"model\":\"mock\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"yes\"},\"finish_reason\":null}]}\n\n"

func TestAdaptiveDispatchSafety(t *testing.T) {
	for _, tc := range []struct {
		name, outcome     string
		stream, translate bool
	}{
		{name: "429", outcome: "rate_limited"},
		{name: "empty", outcome: "transport_or_body_error"},
		{name: "envelope", outcome: "transport_or_body_error"},
		{name: "translated", outcome: "accepted_byte", translate: true},
		{name: "timeout", outcome: "timeout", stream: true},
		{name: "cancel", outcome: "client_cancel", stream: true},
		{name: "committed", outcome: "accepted_byte", stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var callsA, callsB atomic.Int32
			a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				callsA.Add(1)
				switch tc.name {
				case "429":
					w.Header().Set("Retry-After", "20")
					w.WriteHeader(429)
				case "envelope":
					io.WriteString(w, `{"code":1005,"msg":"quota"}`)
				case "timeout":
					io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					w.(http.Flusher).Flush() // headers alone must not count
					<-r.Context().Done()
				case "cancel":
					cancel()
				case "committed":
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, adaptiveSSE) // no terminal event
				}
			}))
			defer a.Close()
			b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				callsB.Add(1)
				var body struct{ Model string }
				json.NewDecoder(r.Body).Decode(&body)
				if body.Model != "model-b" {
					t.Errorf("upstream received %q", body.Model)
				}
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, adaptiveSSE+"data: [DONE]\n\n")
				} else {
					adaptiveJSON(w)
				}
			}))
			defer b.Close()
			p := NewProxy(provider.New(adaptiveFixture(a.URL, b.URL)), nil, func(model string) config.Cost {
				if model == "model-b" {
					return config.Cost{Input: 1}
				}
				return config.Cost{}
			})
			p.comboDiag = &comboDiagnostics{combo: "combo/m", events: make(chan comboAttempt, 8)}
			w := httptest.NewRecorder()
			req := adaptiveRequest(ctx, tc.stream, "")
			firstMember := 0
			if tc.translate {
				// Warm both scores so non-streaming translation uses the
				// reordered member, not the default priority head.
				tgts := p.Reg.Resolve("combo/m", []string{"*"})
				pool := adaptivePoolKey{combo: "combo/m"}
				now := time.Now()
				for range adaptiveSamples {
					p.adaptive.observe(tgts[0].AdaptiveGen, scoreKey(pool, tgts[0], "model-a"), now, time.Second)
					p.adaptive.observe(tgts[1].AdaptiveGen, scoreKey(pool, tgts[1], "model-b"), now, time.Millisecond)
				}
				p.ServeMessages(w, req)
				firstMember = 1
			} else {
				p.ServeChat(w, req)
			}
			wantA := int32(1 - firstMember)
			wantB := int32(1)
			if tc.name == "committed" || tc.name == "cancel" {
				wantB = 0
			}
			if callsA.Load() != wantA || callsB.Load() != wantB || len(p.comboDiag.events) != int(wantA+wantB) {
				t.Fatalf("upstream a=%d b=%d, observations=%d", callsA.Load(), callsB.Load(), len(p.comboDiag.events))
			}
			if got := <-p.comboDiag.events; got.outcome != tc.outcome || got.call != 1 || got.member != firstMember {
				t.Fatalf("first dispatch %+v, want %s", got, tc.outcome)
			}
			if wantB != 0 && (w.Code != 200 || w.Header().Get(hdrModel) != "model-b" || (!tc.stream && w.Header().Get(hdrCost) != "1.0000")) {
				t.Fatalf("bad fallback: %d %v %s", w.Code, w.Header(), w.Body)
			}
			if tc.name == "committed" && w.Body.String() != adaptiveSSE {
				t.Fatal("native stream bytes changed")
			}
			wantSamples := int(wantB)
			if tc.translate {
				if !strings.Contains(w.Body.String(), `"text":"yes"`) {
					t.Fatalf("expected translated Anthropic response, got %s", w.Body)
				}
				wantSamples = 2 // both were pre-warmed
			}
			if tc.name == "committed" {
				wantSamples++
			}
			if len(p.adaptive.samples) != wantSamples {
				t.Fatal("failed/canceled dispatch trained scores")
			}
		})
	}
}

func TestAdaptiveAffinityQuotaAndCooldown(t *testing.T) {
	hits := make(chan string, 8)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		json.NewDecoder(r.Body).Decode(&body)
		hits <- body.Model
		adaptiveJSON(w)
	}))
	defer up.Close()
	cfg := adaptiveFixture(up.URL, up.URL)
	cfg.Routing.Affinity = &config.Affinity{Enabled: true}
	cfg.Providers[0].SkipWhenExhausted, cfg.Providers[1].SkipWhenExhausted = true, true
	p := NewProxy(provider.New(cfg), nil, nil)
	p.comboDiag = &comboDiagnostics{combo: "combo/m", events: make(chan comboAttempt, 8)}
	targets := p.Reg.Resolve("combo/m", []string{"*"})
	pool := adaptivePoolKey{combo: "combo/m"}
	now := time.Now()
	for range adaptiveSamples {
		p.adaptive.observe(targets[0].AdaptiveGen, scoreKey(pool, targets[0], "model-a"), now, time.Second)
		p.adaptive.observe(targets[1].AdaptiveGen, scoreKey(pool, targets[1], "model-b"), now, time.Millisecond)
	}
	p.affinityPin("pin", "a", connectionLabel(targets[0]))
	request := func(session, want string) comboAttempt {
		t.Helper()
		w := httptest.NewRecorder()
		p.ServeChat(w, adaptiveRequest(context.Background(), false, session))
		if w.Code != 200 || w.Header().Get(hdrProvider) != want || len(p.comboDiag.events) != 1 {
			t.Fatalf("want only %s dispatched: status %d headers %v observations=%d", want, w.Code, w.Header(), len(p.comboDiag.events))
		}
		a := <-p.comboDiag.events
		if a.call != 1 {
			t.Fatalf("dispatch count=%d", a.call)
		}
		return a
	}
	request("pin", "a") // healthy sticky pin beats speed
	p.Cd.Mark429("a", cooldownStaticKey("ka"), "30")
	request("pin", "b") // skips do not emit an observation
	p.Cd.Reset("a", cooldownStaticKey("ka"))

	// Both targets were eligible during ranking; both are quota exhausted by
	// dispatch. Although b ranked first, the fail-open candidate must be a.
	checks := 0
	p.QuotaExhausted = func(string) bool { checks++; return checks > 2 }
	if a := request("", "a"); !a.failOpen || a.member != 0 || checks != 4 {
		t.Fatalf("wrong quota race fallback: %+v checks=%d", a, checks)
	}
	close(hits)
	var got []string
	for hit := range hits {
		got = append(got, hit)
	}
	if !slices.Equal(got, []string{"model-a", "model-b", "model-a"}) {
		t.Fatalf("wrong upstream hit sequence: %v", got)
	}
}

func TestAdaptiveSkipsCoolingOAuthAccount(t *testing.T) {
	cfg := adaptiveFixture("http://127.0.0.1:9", "http://127.0.0.1:9")
	cfg.Providers[0].Auth = config.AuthConf{Type: "oauth", OAuth: []*config.OAuthAcct{{Name: "acct", Kind: "claude-code", RefreshTok: "unused"}}}
	p := NewProxy(provider.New(cfg), nil, nil)
	p.Pool = auth.NewOAuthPool(nil)
	defer p.Pool.Close()
	p.Pool.RegisterConfig(cfg)
	p.Pool.MarkResult("a", "acct", 429, "")
	tgts := p.Reg.Resolve("combo/m", []string{"*"})
	pinned := tgts[0]
	if p.targetEligible(pinned) {
		t.Fatal("cooled OAuth account is not eligible")
	}
	for _, eligible := range []int{1, 0} {
		if eligible == 0 {
			p.Cd.Mark429("b", cooldownStaticKey("kb"), "30")
		}
		if got := p.adaptiveOrder(tgts, tgts, pinned, adaptivePoolKey{combo: "combo/m"}); &got[0] != &tgts[0] || p.adaptive.generation != 0 {
			t.Fatalf("%d eligible members must use legacy order without ranking", eligible)
		}
	}
}

func TestAdaptiveTwoMemberSlowdownRecovery(t *testing.T) {
	for _, strategy := range []string{"weighted-rr", "adaptive"} {
		t.Run(strategy, func(t *testing.T) {
			var slowed atomic.Bool
			hits := make(chan int, 2)
			up := func(member int) *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					// Make one endpoint decisively slower in each phase: b
					// before the switch, then a. No jitter-based tie break.
					slowMember := 1
					if slowed.Load() {
						slowMember = 0
					}
					if member == slowMember {
						time.Sleep(20 * time.Millisecond)
					}
					hits <- member
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, adaptiveSSE+"data: [DONE]\n\n")
				}))
			}
			a, b := up(0), up(1)
			defer a.Close()
			defer b.Close()
			cfg := adaptiveFixture(a.URL, b.URL)
			cfg.Combos[0].Strategy = strategy
			p := NewProxy(provider.New(cfg), nil, nil)
			batch := func(n int) [2]int {
				t.Helper()
				var count [2]int
				for range n {
					r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"combo/m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
					w := httptest.NewRecorder()
					p.ServeMessages(w, r) // OpenAI upstream → Anthropic stream
					if w.Code != 200 || !strings.Contains(w.Body.String(), `"text":"yes"`) || len(hits) != 1 {
						t.Fatalf("want one dispatch and a translated delta: %d %s", w.Code, w.Body)
					}
					count[<-hits]++
				}
				return count
			}
			batch(12) // both reach five usable samples
			initial := batch(20)
			slowed.Store(true) // a slows down and b recovers, without an HTTP error
			batch(60)          // enough exploration samples to detect the reversal
			recovered := batch(20)
			t.Logf("upstream hits [a b]: initial=%v after recovery=%v", initial, recovered)
			if strategy == "weighted-rr" {
				if initial != [2]int{10, 10} || recovered != initial {
					t.Fatal("weighted control did not stay balanced")
				}
			} else if initial[0] < 17 || recovered[1] < 17 {
				t.Fatal("adaptive did not switch to the faster member")
			}
		})
	}
}
