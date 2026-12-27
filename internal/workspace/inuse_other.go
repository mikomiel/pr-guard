//go:build !linux && !darwin

package workspace

import (
	"context"
	"io/fs"
)

var errUseUnknown = ErrUseUnknown

// inUse cannot see the programs of this system, so no directory is free.
func inUse(context.Context, string, fs.FileInfo) (int, error) { return 0, errUseUnknown }
