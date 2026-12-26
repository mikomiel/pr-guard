//go:build !linux && !darwin

package store

import (
	"errors"
	"io/fs"
	"os"
)

var errSystem = errors.New("the state directory is not supported on this system")

func checkSystem() error { return errSystem }

func trusted(fs.FileInfo) bool { return false }

func links(fs.FileInfo) uint64 { return 0 }

func flock(*os.File) error { return errSystem }
