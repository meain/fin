package pricing

import (
	"math"
	"testing"

	t_ "github.com/meain/fin/internal/types"
)

const sample = `{
  "sample_spec": {"max_tokens": "x"},
  "claude-sonnet-4-5": {"input_cost_per_token": 3e-6, "output_cost_per_token": 15e-6,
    "cache_read_input_token_cost": 3e-7, "cache_creation_input_token_cost": 3.75e-6},
  "openai/gpt-4o": {"input_cost_per_token": 2.5e-6, "output_cost_per_token": 10e-6}
}`

func TestParseAndLookup(t *testing.T) {
	tbl, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := tbl["sample_spec"]; ok {
		t.Error("entry without prices should be skipped")
	}
	for _, m := range []string{"anthropic/claude-sonnet-4-5", "claude-sonnet-4-5", "openai/gpt-4o"} {
		if _, ok := tbl.Lookup(m); !ok {
			t.Errorf("lookup %q failed", m)
		}
	}
	if _, ok := tbl.Lookup("anthropic/nope"); ok {
		t.Error("unexpected hit")
	}
}

func TestCost(t *testing.T) {
	tbl, _ := Parse([]byte(sample))
	p, _ := tbl.Lookup("anthropic/claude-sonnet-4-5")
	got := p.Cost(t_.Usage{InputTokens: 1000, OutputTokens: 100, CacheReadInputTokens: 10000, CacheCreationInputTokens: 2000})
	want := 1000*3e-6 + 100*15e-6 + 10000*3e-7 + 2000*3.75e-6
	if math.Abs(got-want) > 1e-12 {
		t.Errorf("cost = %v, want %v", got, want)
	}
	// No cache rates: falls back to the input price.
	p, _ = tbl.Lookup("openai/gpt-4o")
	if got := p.Cost(t_.Usage{CacheReadInputTokens: 1000}); math.Abs(got-1000*2.5e-6) > 1e-12 {
		t.Errorf("fallback cost = %v", got)
	}
}
