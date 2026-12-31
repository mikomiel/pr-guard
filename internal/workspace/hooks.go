package workspace

import (
	"context"
	"time"

	"github.com/mikomiel/pr-guard/internal/store"
)

type hooksKey struct{}

// hooks carries test-only overrides scoped to a context. Zero fields fall back
// to the package-level vars so unconverted tests continue to work unchanged.
type hooks struct {
	step         func(string)
	mergeStep    func(string)
	newHandle    func() string
	removeRecord func(*store.Lock) error
	fetchLimit   time.Duration
	stallLimit   time.Duration
	createLimit  time.Duration
	pruneNow     func() time.Time
	pruneExpire  string
	inUseBy      func(pid int) // Each program that inUse finds.
}

func withHooks(ctx context.Context, h hooks) context.Context {
	if prev, ok := ctx.Value(hooksKey{}).(hooks); ok {
		if h.step == nil {
			h.step = prev.step
		}
		if h.mergeStep == nil {
			h.mergeStep = prev.mergeStep
		}
		if h.newHandle == nil {
			h.newHandle = prev.newHandle
		}
		if h.removeRecord == nil {
			h.removeRecord = prev.removeRecord
		}
		if h.fetchLimit == 0 {
			h.fetchLimit = prev.fetchLimit
		}
		if h.stallLimit == 0 {
			h.stallLimit = prev.stallLimit
		}
		if h.createLimit == 0 {
			h.createLimit = prev.createLimit
		}
		if h.pruneNow == nil {
			h.pruneNow = prev.pruneNow
		}
		if h.pruneExpire == "" {
			h.pruneExpire = prev.pruneExpire
		}
		if h.inUseBy == nil {
			h.inUseBy = prev.inUseBy
		}
	}
	return context.WithValue(ctx, hooksKey{}, h)
}

func ctxHooks(ctx context.Context) hooks {
	if ctx == nil {
		return hooks{}
	}
	h, _ := ctx.Value(hooksKey{}).(hooks)
	return h
}

func callStep(ctx context.Context, name string) {
	if fn := ctxHooks(ctx).step; fn != nil {
		fn(name)
		return
	}
	step(name)
}

func callMergeStep(ctx context.Context, name string) {
	if fn := ctxHooks(ctx).mergeStep; fn != nil {
		fn(name)
		return
	}
	mergeStep(name)
}

func callInUseBy(ctx context.Context, pid int) {
	if fn := ctxHooks(ctx).inUseBy; fn != nil {
		fn(pid)
	}
}

func genHandle(ctx context.Context) string {
	if fn := ctxHooks(ctx).newHandle; fn != nil {
		return fn()
	}
	return newHandle()
}

func dropRecord(ctx context.Context, l *store.Lock) error {
	if fn := ctxHooks(ctx).removeRecord; fn != nil {
		return fn(l)
	}
	return removeRecord(l)
}

func getFetchLimit(ctx context.Context) time.Duration {
	if d := ctxHooks(ctx).fetchLimit; d != 0 {
		return d
	}
	return fetchLimit
}

func getStallLimit(ctx context.Context) time.Duration {
	if d := ctxHooks(ctx).stallLimit; d != 0 {
		return d
	}
	return stallLimit
}

func getCreateLimit(ctx context.Context) time.Duration {
	if d := ctxHooks(ctx).createLimit; d != 0 {
		return d
	}
	return createLimit
}

func getPruneNow(ctx context.Context) time.Time {
	if fn := ctxHooks(ctx).pruneNow; fn != nil {
		return fn()
	}
	return pruneNow()
}

func getPruneExpire(ctx context.Context) string {
	if s := ctxHooks(ctx).pruneExpire; s != "" {
		return s
	}
	return pruneExpire
}
