// Package pricing resolves per-token model prices from LiteLLM's public
// price table, cached on disk so repeated runs stay offline.
package pricing

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/meain/fin/internal/config"
	t "github.com/meain/fin/internal/types"
)

const (
	// URL is LiteLLM's maintained price table.
	URL      = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"
	cacheTTL = 24 * time.Hour
)

// Price is the USD cost per single token for one model.
type Price struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
}

// Cost returns the USD cost of u at this price. Cache reads and writes fall
// back to the plain input price when the table has no dedicated rate.
func (p Price) Cost(u t.Usage) float64 {
	read, write := p.CacheRead, p.CacheWrite
	if read == 0 {
		read = p.Input
	}
	if write == 0 {
		write = p.Input
	}
	return float64(u.InputTokens)*p.Input +
		float64(u.OutputTokens)*p.Output +
		float64(u.CacheReadInputTokens)*read +
		float64(u.CacheCreationInputTokens)*write
}

// Table maps LiteLLM model keys to prices.
type Table map[string]Price

type rawEntry struct {
	Input      float64 `json:"input_cost_per_token"`
	Output     float64 `json:"output_cost_per_token"`
	CacheRead  float64 `json:"cache_read_input_token_cost"`
	CacheWrite float64 `json:"cache_creation_input_token_cost"`
}

// Parse decodes a LiteLLM price table, skipping entries without prices.
func Parse(data []byte) (Table, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	tbl := make(Table, len(raw))
	for k, v := range raw {
		var e rawEntry
		if json.Unmarshal(v, &e) != nil || (e.Input == 0 && e.Output == 0) {
			continue
		}
		tbl[strings.ToLower(k)] = Price{Input: e.Input, Output: e.Output, CacheRead: e.CacheRead, CacheWrite: e.CacheWrite}
	}
	return tbl, nil
}

// Lookup finds the price for a "provider/model" (or bare model) string. It
// tries the full name, the bare model, then LiteLLM's provider-prefixed keys.
func (tbl Table) Lookup(model string) (Price, bool) {
	model = strings.ToLower(model)
	candidates := []string{model}
	if prov, bare, ok := strings.Cut(model, "/"); ok {
		candidates = append(candidates, bare, prov+"/"+bare)
		if prov == "anthropic" {
			candidates = append(candidates, "claude-"+strings.TrimPrefix(bare, "claude-"))
		}
	}
	for _, c := range candidates {
		if p, ok := tbl[c]; ok {
			return p, true
		}
	}
	return Price{}, false
}

// CachePath returns where the downloaded table is stored.
func CachePath() string {
	return filepath.Join(config.HomeDir(), ".cache", "fin", "litellm_prices.json")
}

// Load returns the price table, using the on-disk cache while it is fresh and
// re-downloading otherwise. A stale cache is used if the download fails.
func Load() (Table, error) {
	path := CachePath()
	info, statErr := os.Stat(path)
	if statErr == nil && time.Since(info.ModTime()) < cacheTTL {
		if data, err := os.ReadFile(path); err == nil {
			if tbl, err := Parse(data); err == nil {
				return tbl, nil
			}
		}
	}

	data, err := download()
	if err != nil {
		if statErr == nil {
			if old, rerr := os.ReadFile(path); rerr == nil {
				if tbl, perr := Parse(old); perr == nil {
					return tbl, nil
				}
			}
		}
		return nil, err
	}
	tbl, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("parse litellm prices: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
		_ = os.WriteFile(path, data, 0o644)
	}
	return tbl, nil
}

func download() ([]byte, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(URL)
	if err != nil {
		return nil, fmt.Errorf("fetch litellm prices: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch litellm prices: HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}
