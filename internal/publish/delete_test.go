//go:build linux || darwin

package publish

import (
	"errors"
	"net/http"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
)

func TestDeleteBranch(t *testing.T) {
	const same, other, gone = "same", "other", contract.TipAbsent
	update := func(args ...string) func(*pushFixture) {
		return func(f *pushFixture) { f.git(f.server, append([]string{"update-ref"}, args...)...) }
	}
	during := func(act func(*pushFixture)) func(*pushFixture) {
		return func(f *pushFixture) { f.advertise = func() { act(f) } }
	}
	move, remove := update("refs/heads/topic", "refs/heads/other"), update("-d", "refs/heads/topic")
	lose := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	for name, test := range map[string]struct {
		arrange func(f *pushFixture)
		now     string // The returned tip.
		err     error
		stays   bool
		pushes  int32
	}{
		"deleted":                    {func(*pushFixture) {}, gone, nil, false, 1},
		"gone before":                {remove, gone, nil, false, 0},
		"moves during the push":      {during(move), other, nil, true, 0}, // Only the lease refuses.
		"goes during the push":       {during(remove), gone, nil, false, 0},
		"the target in another case": {func(f *pushFixture) { f.d.Remote.Branch = "Topic" }, same, errTarget, true, 0},
		"a commit to push":           {func(f *pushFixture) { f.d.Commit = f.base }, "", errDelete, true, 0},
		"a ref that Git can take":    {update("refs/tags/refs/heads/topic", "refs/heads/topic"), same, ErrShadowed, true, 0},
		"the token may not write":    {func(f *pushFixture) { f.denyPush = true }, same, ErrNotDeleted, true, 0},
		"no read before":             {func(f *pushFixture) { f.down.Store(true) }, "", errRead, true, 0},
		"lost reply":                 {func(f *pushFixture) { f.receive = f.abort(func() {}) }, gone, nil, false, 1},
		"lost request":               {func(f *pushFixture) { f.receive = lose }, "", errDeleted, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPush(t)
			f.publish(f.commit("o", "other\n"), "other")
			f.publish(f.base, "topic")
			f.d.Expected = f.base
			tips := map[string]string{same: f.base, other: f.onServer("other"), gone: gone, "": ""}
			test.arrange(f)
			f.sync.Store(true)
			now, err := DeleteBranch(t.Context(), f.d)
			f.sync.Load()
			stays := f.onServer("topic") != ""
			if now != tips[test.now] || !errors.Is(err, test.err) || stays != test.stays || f.pushes.Load() != test.pushes {
				t.Errorf("got %q, %v, want %q, %v; stays %v, pushes %d", now, err, test.now, test.err, stays, f.pushes.Load())
			}
			f.private(err)
		})
	}
}
