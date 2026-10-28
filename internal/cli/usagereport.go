package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/meain/fin/internal/pricing"
	"github.com/meain/fin/internal/render"
	"github.com/meain/fin/internal/session"
)

// usageRow is one line of the -usage report (also the JSON shape).
type usageRow struct {
	Key        string   `json:"key"`
	Sessions   int      `json:"sessions"`
	Input      int      `json:"input_tokens"`
	Output     int      `json:"output_tokens"`
	CacheRead  int      `json:"cache_read_tokens"`
	CacheWrite int      `json:"cache_write_tokens"`
	CostUSD    *float64 `json:"cost_usd"`                  // nil when no model in the row has a known price
	Unpriced   []string `json:"unpriced_models,omitempty"` // models missing from the price table
}

// runUsage prints aggregated token usage and estimated cost for the sessions
// matching the given filters. JSON when stdout is piped, a table on a TTY.
func runUsage(by string, forceJSON bool, sinceStr, tag, repo string, tempOnly bool) int {
	switch by {
	case "", "model", "repo", "tag", "day", "session":
	default:
		fmt.Fprintf(os.Stderr, "error: -by must be one of model, repo, tag, day, session\n")
		return 1
	}
	if by == "" {
		by = "model"
	}
	var since time.Time
	if sinceStr != "" {
		ts, err := session.ParseSince(sinceStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %s\n", err)
			return 1
		}
		since = ts
	}

	sessions, _, err := session.LoadSummaries(-1, since, tag, repo, tempOnly)
	if err != nil || len(sessions) == 0 {
		fmt.Fprintf(os.Stderr, "no sessions found\n")
		return 0
	}
	groups := session.AggregateUsage(sessions, by)
	if len(groups) == 0 {
		fmt.Fprintf(os.Stderr, "no token usage recorded in matching sessions\n")
		return 0
	}

	tbl, err := pricing.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: no pricing data (%s); showing tokens only\n", err)
	}

	rows := make([]usageRow, len(groups))
	var total usageRow
	totalUnpriced := map[string]bool{}
	for i, g := range groups {
		row := usageRow{Key: g.Key, Sessions: g.Sessions}
		var cost float64
		priced := false
		for model, u := range g.Models {
			row.Input += u.InputTokens
			row.Output += u.OutputTokens
			row.CacheRead += u.CacheReadInputTokens
			row.CacheWrite += u.CacheCreationInputTokens
			if p, ok := tbl.Lookup(model); ok {
				cost += p.Cost(u)
				priced = true
			} else {
				row.Unpriced = append(row.Unpriced, model)
				totalUnpriced[model] = true
			}
		}
		if priced {
			row.CostUSD = &cost
		}
		rows[i] = row
		total.Sessions += row.Sessions
		total.Input += row.Input
		total.Output += row.Output
		total.CacheRead += row.CacheRead
		total.CacheWrite += row.CacheWrite
		if row.CostUSD != nil {
			if total.CostUSD == nil {
				total.CostUSD = new(float64)
			}
			*total.CostUSD += *row.CostUSD
		}
	}
	for m := range totalUnpriced {
		total.Unpriced = append(total.Unpriced, m)
	}

	if forceJSON || !term.IsTerminal(int(os.Stdout.Fd())) {
		out := struct {
			By    string     `json:"by"`
			Rows  []usageRow `json:"rows"`
			Total usageRow   `json:"total"`
		}{by, rows, total}
		data, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(data))
		return 0
	}

	printUsageTable(by, rows, total)
	return 0
}

func printUsageTable(by string, rows []usageRow, total usageRow) {
	keyW := len(by)
	for _, r := range rows {
		if n := len(displayUsageKey(by, r.Key)); n > keyW {
			keyW = n
		}
	}
	if keyW < len("total") {
		keyW = len("total")
	}
	line := func(key, sess, in, out, cr, cw, cost string) {
		fmt.Printf("%-*s  %8s  %10s  %10s  %10s  %10s  %10s\n", keyW, key, sess, in, out, cr, cw, cost)
	}
	fmt.Print(render.Dim)
	line(by, "sessions", "input", "output", "cache read", "cache write", "cost")
	fmt.Print(render.Reset)
	for _, r := range rows {
		line(displayUsageKey(by, r.Key), fmt.Sprint(r.Sessions), humanTokens(r.Input), humanTokens(r.Output),
			humanTokens(r.CacheRead), humanTokens(r.CacheWrite), formatCost(r))
	}
	fmt.Print(render.Dim, strings.Repeat("─", keyW+2+8+4*12+10+2), render.Reset, "\n")
	line("total", fmt.Sprint(total.Sessions), humanTokens(total.Input), humanTokens(total.Output),
		humanTokens(total.CacheRead), humanTokens(total.CacheWrite), formatCost(total))
	if len(total.Unpriced) > 0 {
		fmt.Printf("\n%s* no price found for: %s%s\n", render.Dim, strings.Join(total.Unpriced, ", "), render.Reset)
	}
}

func displayUsageKey(by, key string) string {
	if by == "session" && len(key) > 8 {
		return key[:8]
	}
	return key
}

// formatCost renders a row's cost, flagging totals that exclude unpriced models.
func formatCost(r usageRow) string {
	if r.CostUSD == nil {
		return "?"
	}
	s := fmt.Sprintf("$%.2f", *r.CostUSD)
	if len(r.Unpriced) > 0 {
		s += "*"
	}
	return s
}

func humanTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}
