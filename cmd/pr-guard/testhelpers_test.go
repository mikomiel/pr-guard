package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"sync"
	"testing"
	"time"
)

type cachedBinary struct {
	once sync.Once
	path string
	err  error
}

var (
	buildDirMu          sync.Mutex
	buildDir            string
	builtPRGuardBin     cachedBinary
	builtExampleBackBin cachedBinary
)

func ensureBuildDir() (string, error) {
	buildDirMu.Lock()
	defer buildDirMu.Unlock()
	if buildDir != "" {
		return buildDir, nil
	}
	dir, err := os.MkdirTemp("", "pr-guard-test-bin-*")
	if err != nil {
		return "", err
	}
	buildDir = dir
	return buildDir, nil
}

func cleanupBuiltBinaries() {
	buildDirMu.Lock()
	dir := buildDir
	buildDir = ""
	buildDirMu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func buildBinary(t *testing.T, cache *cachedBinary, name, pkg string) string {
	t.Helper()
	cache.once.Do(func() {
		dir, err := ensureBuildDir()
		if err != nil {
			cache.err = err
			return
		}
		out := filepath.Join(dir, name)
		args := []string{"build"}
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, s := range info.Settings {
				if s.Key == "-race" && s.Value == "true" {
					args = append(args, "-race")
					break
				}
			}
		}
		args = append(args, "-o", out, pkg)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if combined, err := exec.CommandContext(ctx, "go", args...).CombinedOutput(); err != nil {
			cache.err = fmt.Errorf("build %s: %v\n%s", pkg, err, combined)
			return
		}
		cache.path = out
	})
	if cache.err != nil {
		t.Fatal(cache.err)
	}
	return cache.path
}

func builtPRGuard(t *testing.T) string {
	t.Helper()
	return buildBinary(t, &builtPRGuardBin, "pr-guard", ".")
}

func builtExampleBackend(t *testing.T) string {
	t.Helper()
	return buildBinary(t, &builtExampleBackBin, "backend", "../../examples/backend")
}
