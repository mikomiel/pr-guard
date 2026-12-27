//go:build !linux && !darwin

package workspace

import (
	"context"
	"errors"
	"io/fs"
)

var errUseUnknown = errors.New("cannot see whether a program uses the files of the workspace")

// inUse cannot see the programs of this system, so no directory is free.
func inUse(context.Context, string, fs.FileInfo) (int, error) { return 0, errUseUnknown }
