//go:build unix

package publish

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/hook"
)

func TestWriteLeavesTheTimeOfAPush(t *testing.T) {
	f := newPush(t)
	all, _ := f.configured("sleep 60")
	c := hook.Check{Name: "writer", Stage: "text", Args: all[0].Command, Limit: time.Minute}
	before := hook.TextInput{Base: f.base}
	after := hook.TextInput{Base: f.base, Head: f.base}
	for name, test := range map[string]struct {
		left time.Duration
		in   hook.TextInput
		want string
	}{
		"before the commit": {pushLimit + 2*readLimit - time.Second, before, "an earlier step used it"},
		"while it runs":     {pushLimit + 2*readLimit + 200*time.Millisecond, before, "text command writer used it"},
		"after the push":    {readLimit - time.Second, after, "an earlier step used it"},
		"while it reads":    {readLimit + 200*time.Millisecond, after, "text command writer used it"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), test.left)
		_, err := Write(ctx, f.d.Hooks, c, test.in)
		cancel()
		if !errors.Is(err, ErrNoTime) || !strings.HasSuffix(err.Error(), ": "+test.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDescribe(t *testing.T) {
	want := wanted()
	want.Body = "new"
	describe := func(f *pullForge, number int64, fail error, body string) {
		f.t.Helper()
		err := Describe(f.t.Context(), f, f, want, number)
		if !errors.Is(err, fail) {
			f.t.Errorf("%v, want %v", err, fail)
		}
		if p := f.fake.PullRequests()[0]; p.Title != "Kept" || p.Body != body {
			f.t.Errorf("%+v", p)
		}
	}
	t.Run("replaces the description and keeps the title", func(t *testing.T) {
		f := newPullForge(t)
		number := f.open("Kept", "old")
		describe(f, number, nil, "new")
		// The same text again is not a write.
		f.editErr = forge.ErrRefused
		describe(f, number, nil, "new")
	})
	t.Run("waits for the forge to show the head", func(t *testing.T) {
		f := newPullForge(t)
		number := f.open("Kept", "old")
		f.lag = 2
		describe(f, number, nil, "new")
	})
	t.Run("writes nothing for an old head", func(t *testing.T) {
		f := newPullForge(t)
		number := f.open("Kept", "old")
		f.push(oldHead)
		describe(f, number, errNotSeen, "old")
	})
	t.Run("writes to no other pull request", func(t *testing.T) {
		f := newPullForge(t)
		number := f.open("Kept", "old")
		describe(f, number+1, errNotSeen, "old")
		f.open("Other", "other")
		describe(f, number, errNotSeen, "old")
	})
	t.Run("fails with the write", func(t *testing.T) {
		f := newPullForge(t)
		number := f.open("Kept", "old")
		f.editErr = forge.ErrUnknown
		describe(f, number, forge.ErrUnknown, "old")
	})
}
