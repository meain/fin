package session

import (
	"sort"
	"time"

	t "github.com/meain/fin/internal/types"
)

// UsageGroup is token usage for one grouping key (a model, repo, tag, ...),
// broken down per model so callers can price each model separately.
type UsageGroup struct {
	Key      string
	Sessions int
	Models   map[string]t.Usage
}

// Total sums usage across all models in the group.
func (g UsageGroup) Total() t.Usage {
	var u t.Usage
	for _, m := range g.Models {
		addUsage(&u, m)
	}
	return u
}

func addUsage(dst *t.Usage, src t.Usage) {
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	dst.CacheCreationInputTokens += src.CacheCreationInputTokens
	dst.CacheReadInputTokens += src.CacheReadInputTokens
}

// usageKey identifies one assistant response. Forked sessions copy their
// parent's messages verbatim, so the same response can appear in several
// sessions; counting each key once avoids double billing.
type usageKey struct {
	ts    time.Time
	model string
	usage t.Usage
}

// AggregateUsage sums per-response token usage (including subagent
// messages) across sessions, grouped by by: "model", "repo", "tag", "day" or
// "session". Groups are returned sorted by key.
func AggregateUsage(sessions []Session, by string) []UsageGroup {
	groups := map[string]*UsageGroup{}
	seen := map[usageKey]bool{}

	for _, s := range sessions {
		touched := map[string]bool{}
		var walk func(msgs []t.Message)
		walk = func(msgs []t.Message) {
			for _, m := range msgs {
				if m.Usage != nil {
					k := usageKey{m.Timestamp, m.Model, *m.Usage}
					if !m.Timestamp.IsZero() && seen[k] {
						continue
					}
					seen[k] = true
					model := m.Model
					if model == "" {
						model = s.Model
					}
					for _, key := range usageKeys(s, m, model, by) {
						g := groups[key]
						if g == nil {
							g = &UsageGroup{Key: key, Models: map[string]t.Usage{}}
							groups[key] = g
						}
						u := g.Models[model]
						addUsage(&u, *m.Usage)
						g.Models[model] = u
						if !touched[key] {
							touched[key] = true
							g.Sessions++
						}
					}
				}
				walk(m.SubMessages)
			}
		}
		walk(s.Messages)
	}

	out := make([]UsageGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func usageKeys(s Session, m t.Message, model, by string) []string {
	switch by {
	case "repo":
		if s.Repo == "" {
			return []string{"(none)"}
		}
		return []string{s.Repo}
	case "tag":
		if len(s.Tags) == 0 {
			return []string{"(untagged)"}
		}
		return s.Tags
	case "day":
		ts := m.Timestamp
		if ts.IsZero() {
			ts = s.StartedAt
		}
		return []string{ts.Local().Format("2006-01-02")}
	case "session":
		return []string{s.ID}
	default:
		return []string{model}
	}
}
