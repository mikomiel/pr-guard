package backend

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
)

// The Git code writes only to some forges. For another one, no workspace
// operation runs.
func TestNoWorkspaceWithoutWrites(t *testing.T) {
	old, found := workspace[contract.OpPrepare]
	t.Cleanup(func() {
		delete(workspace, contract.OpPrepare)
		if found {
			workspace[contract.OpPrepare] = old
		}
	})
	ran := false
	workspace[contract.OpPrepare] = func(context.Context, *config.Config, request) (contract.Response, error) {
		ran = true
		return unavailable, nil
	}
	for kind, want := range map[string]bool{"forgejo": true, "github": false} {
		ran = false
		cfg := &config.Config{Forge: &config.Forge{Kind: kind}}
		var out bytes.Buffer
		err := Serve(cfg, strings.NewReader(`{"version":1,"operation":"prepare","arguments":{}}`), &out, watch)
		if err != nil || ran != want || !strings.Contains(out.String(), `"reason":"backend_unavailable"`) {
			t.Errorf("%s: ran %t, %q, %v", kind, ran, out.String(), err)
		}
	}
}
