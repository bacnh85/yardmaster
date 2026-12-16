package config

import "testing"

// Every OpenAI platform model the preset curates must carry a non-zero price:
// DefaultCosts previously held only gpt-5.5, so request accounting priced the
// whole gpt-6 / gpt-5.4 / gpt-4 lineup at $0 and the dashboard reported no
// spend for pay-as-you-go traffic.
func TestOpenAIModelsAreCosted(t *testing.T) {
	priced := []string{
		"gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol", "gpt-6.1-terra",
		"gpt-6-sol", "gpt-6-astra", "gpt-6-luna",
		"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna",
		"gpt-5.5", "gpt-5.4-pro", "gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano",
		"gpt-5.3-codex", "gpt-5.2-pro", "gpt-5.2", "gpt-5.1", "gpt-5.1",
		"gpt-5-pro", "gpt-5", "gpt-5-mini", "gpt-5-nano",
		"gpt-4.1", "gpt-4.1-mini", "gpt-4o", "gpt-4o-mini", "o3",
	}
	c := &Config{}
	for _, id := range priced {
		cost := c.CostFor(id)
		if cost.Input <= 0 || cost.Output <= 0 {
			t.Errorf("CostFor(%q) = %+v, want non-zero input+output", id, cost)
		}
		// prefixed ids must resolve too: a prefixed provider serves oa/<model>
		if got := c.CostFor("oa/" + id); got != cost {
			t.Errorf("CostFor(oa/%s) = %+v, want %+v", id, got, cost)
		}
	}
	// an unknown id still degrades to zero rather than inventing a price
	if got := c.CostFor("gpt-999-not-real"); got != (Cost{}) {
		t.Errorf("unknown model must price at zero, got %+v", got)
	}
}

func TestCostForLongestPrefixDeterministic(t *testing.T) {
	c := &Config{}
	wantGLM := *DefaultCosts["glm-5.3-flash"]
	wantGPT := *DefaultCosts["gpt-5-mini"]
	for i := 0; i < 50; i++ {
		if got := c.CostFor("glm-5.3-flash-2026"); got != wantGLM {
			t.Fatalf("iter %d CostFor(glm-5.3-flash-2026) = %+v, want %+v", i, got, wantGLM)
		}
		if got := c.CostFor("gpt-5-mini-2026"); got != wantGPT {
			t.Fatalf("iter %d CostFor(gpt-5-mini-2026) = %+v, want %+v", i, got, wantGPT)
		}
	}
}