package backend

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
)

// Every operation that is not a read has one time budget.
func TestWriteBudget(t *testing.T) {
	old := workspaces[contract.OpPrepare]
	t.Cleanup(func() { workspaces[contract.OpPrepare] = old })
	var left time.Duration
	workspaces[contract.OpPrepare] = func(ctx context.Context, _ *config.Config, _ request) (contract.Response, error) {
		if end, ok := ctx.Deadline(); ok {
			left = time.Until(end)
		}
		return unavailable, nil
	}
	cfg := &config.Config{Forge: &config.Forge{Kind: "forgejo"}}
	err := Serve(cfg, strings.NewReader(`{"version":1,"operation":"prepare","arguments":{}}`), io.Discard, watch)
	if err != nil || left <= config.WriteLimit-time.Minute || left > config.WriteLimit {
		t.Errorf("%v is left, %v", left, err)
	}
}

// The Git code writes only to some forges. For another one, no workspace
// operation runs.
func TestNoWorkspaceWithoutWrites(t *testing.T) {
	old := workspaces[contract.OpPrepare]
	t.Cleanup(func() { workspaces[contract.OpPrepare] = old })
	ran := false
	workspaces[contract.OpPrepare] = func(context.Context, *config.Config, request) (contract.Response, error) {
		ran = true
		return unavailable, nil
	}
	for kind, want := range map[string]bool{"forgejo": true, "github": true, "gitlab": true, "other": false} {
		ran = false
		cfg := &config.Config{Forge: &config.Forge{Kind: kind}}
		var out bytes.Buffer
		err := Serve(cfg, strings.NewReader(`{"version":1,"operation":"prepare","arguments":{}}`), &out, watch)
		if err != nil || ran != want || !strings.Contains(out.String(), `"reason":"backend_unavailable"`) {
			t.Errorf("%s: ran %t, %q, %v", kind, ran, out.String(), err)
		}
	}
}
