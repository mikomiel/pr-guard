//go:build !unix

package config

import (
	"io/fs"
	"os"
)

const openFlags = os.O_RDONLY

// checkOwner checks nothing: on Windows, neither the owner of the file nor who
// can write it is known here.
func checkOwner(fs.FileInfo) error { return nil }
