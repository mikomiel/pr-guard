//go:build linux

package main

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && (os.Args[1] == "adapter" || os.Args[1] == "bridge") {
		if os.Args[1] == "adapter" && os.Getenv("BENCH_TEST_FAIL") == "1" {
			os.Exit(3)
		}
		main()
		return
	}
	os.Exit(m.Run())
}

func TestLayers(t *testing.T) {
	for _, mode := range []string{"backend", "direct", "bridged"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			r := report{Mode: mode, N: 2, Clients: make([]sample, 2), Memory: map[string]memory{}}
			if err := r.measure(ctx); err != nil {
				t.Fatal(err)
			}
			for role, want := range map[string]bool{"driver": true, "adapter": mode != "backend", "bridge": mode == "bridged"} {
				if m, ok := r.Memory[role]; ok != want || ok && m.PSS <= 0 {
					t.Errorf("%s memory: %+v", role, r.Memory)
				}
			}
			for _, s := range r.Clients {
				if len(s.WarmStatus) != 5 || s.StartupList < s.Initialize || r.Burst < s.StartupList {
					t.Fatalf("bad sample: %+v", s)
				}
				if mode == "backend" {
					if len(s.WarmList) != 0 || s.StartupList != 0 || r.Burst != 0 {
						t.Fatal("unexpected transport measurement")
					}
				} else if len(s.WarmList) != 5 || s.Initialize <= 0 {
					t.Fatalf("missing transport samples: %+v", s)
				}
			}
		})
	}
}

func TestBridgeForwardsEarlyEOF(t *testing.T) {
	t.Setenv("BENCH_TEST_FAIL", "1")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	r := report{Mode: "bridged", N: 1, Clients: make([]sample, 1), Memory: map[string]memory{}}
	if err := r.measure(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("expected prompt failure, got %v (%v)", err, ctx.Err())
	}
}
