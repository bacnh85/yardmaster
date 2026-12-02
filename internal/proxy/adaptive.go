package proxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bacnh85/yardmaster/internal/provider"
)

// ponytail: one short-held lock and config-bounded process-local state. Use
// the existing breakers for errors, not a second health score or probe loop.
const (
	adaptiveAlpha   = 0.25
	adaptiveSamples = 5
	adaptiveTTL     = 5 * time.Minute
	adaptiveExplore = 10
)

type adaptivePoolKey struct {
	combo  string
	stream bool
}

type adaptiveKey struct {
	adaptivePoolKey
	member    int
	model     string
	account   string
	staticKey [sha256.Size]byte
}

func scoreKey(pool adaptivePoolKey, tgt *provider.Target, upModel string) adaptiveKey {
	k := adaptiveKey{adaptivePoolKey: pool, member: tgt.ComboMember, model: upModel}
	if tgt.AuthType == "oauth" {
		k.account = tgt.AcctName
	} else {
		// Scoped/rotated target slices don't carry original key indices and
		// labels need not be unique. Never keep the raw credential in scores.
		k.staticKey = sha256.Sum256([]byte(tgt.APIKey))
	}
	return k
}

type latencySample struct {
	ewma  float64
	count int
	last  time.Time
}

type pickCycle struct{ cold, warm, explore int }

type adaptiveScores struct {
	mu         sync.Mutex
	generation uint64
	samples    map[adaptiveKey]latencySample
	cycles     map[adaptivePoolKey]pickCycle
}

// useGeneration is called with mu held. An in-flight request resolved before
// reload can finish, but can never reset the scores for a newer config.
func (s *adaptiveScores) useGeneration(gen uint64) bool {
	if gen == 0 || gen < s.generation {
		return false
	}
	if gen > s.generation {
		s.generation = gen
		s.samples = make(map[adaptiveKey]latencySample)
		s.cycles = make(map[adaptivePoolKey]pickCycle)
	}
	return true
}

func (s *adaptiveScores) observe(gen uint64, key adaptiveKey, now time.Time, elapsed time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.useGeneration(gen) {
		return
	}
	x := s.samples[key]
	// Goroutines can reach the lock out of sample order.
	if now.Before(x.last) {
		return
	}
	if x.count == 0 || now.Sub(x.last) >= adaptiveTTL {
		x = latencySample{ewma: float64(elapsed), count: 1}
	} else {
		x.ewma += adaptiveAlpha * (float64(elapsed) - x.ewma)
		x.count = min(x.count+1, adaptiveSamples)
	}
	x.last = now
	s.samples[key] = x
}

// pick returns an index into eligible (in configured order), or -1 for a
// stale configuration. Separate cursors avoid sampling the same member on
// every tenth request in a two-member combo.
func (s *adaptiveScores) pick(gen uint64, pool adaptivePoolKey, eligible []adaptiveKey, now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(eligible) < 2 || !s.useGeneration(gen) {
		return -1
	}
	cycle := s.cycles[pool]
	best := 0
	cold, fewest := -1, adaptiveSamples
	for step := range len(eligible) {
		i := (cycle.cold + step) % len(eligible)
		x := s.samples[eligible[i]]
		if now.Sub(x.last) >= adaptiveTTL {
			x.count = 0
		}
		if x.count < fewest {
			cold, fewest = i, x.count
		}
	}
	if cold >= 0 {
		// Break ties round-robin, but prefer the least sampled representative:
		// two independent round-robin loops can otherwise lock in phase and
		// never warm half of the rotating keys.
		cycle.cold = cold + 1
		s.cycles[pool] = cycle
		return cold
	}
	for i, key := range eligible {
		x := s.samples[key]
		if x.ewma < s.samples[eligible[best]].ewma {
			best = i
		}
	}
	cycle.warm++
	if cycle.warm == adaptiveExplore {
		best = cycle.explore % len(eligible)
		cycle.explore = best + 1
		cycle.warm = 0
	}
	s.cycles[pool] = cycle
	return best
}

// adaptiveOrder sees the registry's configured order before affinity moves
// individual keys. When ranking, move a whole member block (not the key we
// measured), and let the real dispatch loop re-check eligibility.
func (p *Proxy) adaptiveOrder(base, legacy []*provider.Target, pinned *provider.Target, pool adaptivePoolKey) []*provider.Target {
	gen := base[0].AdaptiveGen
	if gen == 0 || (pinned != nil && p.targetEligible(pinned)) {
		return legacy
	}
	var keys [8]adaptiveKey
	var n int
	last := -1
	for _, t := range base {
		if t.ComboMember != last && p.targetEligible(t) {
			last = t.ComboMember
			keys[n] = scoreKey(pool, t, provider.UpstreamModel(t.Provider, t.ModelOverride))
			n++
		}
	}
	if n < 2 {
		return legacy
	}
	pick := p.adaptive.pick(gen, pool, keys[:n], time.Now())
	if pick < 0 {
		return legacy
	}
	head := keys[pick].member
	if base[0].ComboMember == head {
		return base
	}
	ordered := make([]*provider.Target, 0, len(base))
	for _, t := range base {
		if t.ComboMember == head {
			ordered = append(ordered, t)
		}
	}
	for _, t := range base {
		if t.ComboMember != head {
			ordered = append(ordered, t)
		}
	}
	return ordered
}

func (p *Proxy) quotaBlocked(t *provider.Target) bool {
	return t.Provider.SkipWhenExhausted && p.QuotaExhausted != nil && p.QuotaExhausted(t.Provider.Name)
}

func (p *Proxy) targetCooling(t *provider.Target) bool {
	if t.AuthType == "oauth" {
		return p.Pool != nil && p.Pool.Cooling(t.Provider.Name, t.AcctName)
	}
	return p.Cd != nil && p.Cd.Cooling(t.Provider.Name, t.APIKey)
}

func (p *Proxy) targetEligible(t *provider.Target) bool {
	return !p.quotaBlocked(t) && !p.targetCooling(t)
}

// comboDiagnostics is opt-in for one exact combo ID, regardless of its
// strategy. One bounded channel feeds the process log without blocking serve.
type comboDiagnostics struct {
	combo   string
	events  chan comboAttempt
	dropped atomic.Uint64
}

type comboAttempt struct {
	strategy, pin, size, outcome string
	request                      string // proxy-generated correlation ID, never a session ID
	member, call                 int
	stream, failOpen             bool
	wait, elapsed                time.Duration
}

// EnableComboDiagnostics is called once at startup, before serving requests.
func (p *Proxy) EnableComboDiagnostics(combo string) {
	if combo == "" {
		return
	}
	d := &comboDiagnostics{combo: combo, events: make(chan comboAttempt, 256)}
	p.comboDiag = d
	go func() {
		for a := range d.events {
			log.Printf("combo_attempt combo=%q request=%s strategy=%s member=%d stream=%t pin=%s size=%s call=%d fail_open=%t wait_ms=%d upstream_ms=%d outcome=%s dropped=%d",
				d.combo, a.request, a.strategy, a.member, a.stream, a.pin, a.size, a.call, a.failOpen, a.wait.Milliseconds(), a.elapsed.Milliseconds(), a.outcome, d.dropped.Load())
		}
	}()
}

func (d *comboDiagnostics) emit(a comboAttempt) {
	select {
	case d.events <- a:
	default:
		d.dropped.Add(1)
	}
}

func comboSize(n int) string {
	switch {
	case n < 16<<10:
		return "small"
	case n < 128<<10:
		return "medium"
	default:
		return "large"
	}
}

func comboOutcome(req *http.Request, resp *http.Response, err error) string {
	switch {
	case req.Context().Err() != nil:
		return "client_cancel"
	case err != nil:
		// p.do cancels only its child context on its first-byte deadline.
		var netErr net.Error
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			return "timeout"
		}
		return "transport_or_body_error"
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return "accepted_byte"
	case resp.StatusCode == 429:
		return "rate_limited"
	case resp.StatusCode >= 500:
		return "upstream_5xx"
	default:
		return "other_http"
	}
}

// comboDispatch observes actual do calls, not candidate positions. Leave the
// direct path clock-free when neither ranking nor diagnostics needs timing.
func (p *Proxy) comboDispatch(tgt *provider.Target, req *http.Request, model string, pool adaptivePoolKey, diag *comboDiagnostics, attempt *comboAttempt) (*http.Response, error) {
	train := tgt.AdaptiveGen != 0 && !attempt.failOpen
	if !train && diag == nil {
		return p.do(tgt, req)
	}
	start := time.Now()
	resp, err := p.do(tgt, req)
	now := time.Now()
	outcome := comboOutcome(req, resp, err)
	if train && outcome == "accepted_byte" {
		p.adaptive.observe(tgt.AdaptiveGen, scoreKey(pool, tgt, model), now, now.Sub(start))
	}
	if diag != nil {
		attempt.call++
		attempt.member = tgt.ComboMember
		attempt.elapsed = now.Sub(start)
		attempt.outcome = outcome
		diag.emit(*attempt)
	}
	return resp, err
}
