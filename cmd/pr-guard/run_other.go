//go:build !unix

package main

import (
	"fmt"
	"os"
)

// No workspace exists here, so there is nothing to lock.
func runLocked(_ []string, _, _, stderr *os.File) int {
	fmt.Fprintln(stderr, "pr-guard: run needs Linux or macOS")
	return 3
}
