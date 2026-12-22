package adapter

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"runtime"
	"sync"
	"weak"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Identity labels one connection. It grants no permissions.
type Identity [sha256.Size]byte

// Target is the trusted implementation and contract version for one call.
type Target struct {
	Version int
	Backend contract.Backend
}

// Resolver selects a snapshot after validation. Calls can overlap.
type Resolver func(Identity) Target

func (resolve Resolver) dispatch(ctx context.Context, id Identity, req contract.Request) contract.Response {
	refused := contract.Response{Version: req.Version, Outcome: contract.Refused, Reason: contract.BackendUnavailable}
	if resolve == nil || req.Version != contract.Version {
		return refused
	}
	target := resolve(id)
	if target.Version != req.Version || target.Backend == nil {
		return refused
	}
	if ctx.Err() != nil {
		return contract.Response{Version: req.Version, Outcome: contract.Canceled}
	}
	return target.Backend(ctx, req)
}

// Stdio session IDs are empty. Use the actual SDK session as a weak key
// so a disconnected session can be collected even if its server stays up.
func (resolve Resolver) sessions() func(*mcp.ServerSession) contract.Backend {
	var ids sync.Map
	return func(ss *mcp.ServerSession) contract.Backend {
		if ss == nil {
			return nil
		}
		return func(ctx context.Context, req contract.Request) contract.Response {
			key := weak.Make(ss)
			value, ok := ids.Load(key)
			if !ok {
				id := Identity(sha256.Sum256([]byte(rand.Text())))
				var loaded bool
				value, loaded = ids.LoadOrStore(key, id)
				if !loaded {
					runtime.AddCleanup(ss, ids.Delete, any(key))
				}
			}
			return resolve.dispatch(ctx, value.(Identity), req)
		}
	}
}
