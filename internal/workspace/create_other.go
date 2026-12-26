//go:build !unix

package workspace

import "io/fs"

// Create needs the state directory, which this system does not support.
func restrictUmask() {}

func inode(fs.FileInfo) uint64 { return 0 }
