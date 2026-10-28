package session

import (
	"testing"
	"time"

	t_ "github.com/meain/fin/internal/types"
)

func TestAggregateUsageDedupesForksAndSubagents(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	shared := t_.Message{Role: t_.RoleAssistant, Model: "anthropic/a", Timestamp: ts, Usage: &t_.Usage{InputTokens: 10, OutputTokens: 5}}
	sub := t_.Message{Role: t_.RoleAssistant, Model: "anthropic/b", Timestamp: ts.Add(time.Second), Usage: &t_.Usage{InputTokens: 1}}
	parent := Session{ID: "p", Repo: "r", Messages: []t_.Message{shared, {Role: t_.RoleTool, SubMessages: []t_.Message{sub}}}}
	fork := Session{ID: "f", Repo: "r", PreviousSession: "p", Messages: []t_.Message{shared}}

	groups := AggregateUsage([]Session{parent, fork}, "model")
	if len(groups) != 2 {
		t.Fatalf("groups = %d, want 2", len(groups))
	}
	if u := groups[0].Total(); u.InputTokens != 10 || u.OutputTokens != 5 {
		t.Errorf("model a usage = %+v (fork copy must not double count)", u)
	}
	if u := groups[1].Total(); u.InputTokens != 1 {
		t.Errorf("subagent usage = %+v", u)
	}

	byRepo := AggregateUsage([]Session{parent, fork}, "repo")
	if len(byRepo) != 1 || byRepo[0].Total().InputTokens != 11 {
		t.Errorf("by repo = %+v", byRepo)
	}
}
