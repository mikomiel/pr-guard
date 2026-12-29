//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("BENCH_TEST_CLI") == "1" {
		main()
		return
	}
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
				if m, ok := r.Memory[role]; ok != want || ok && (m.PSS <= 0 || m.RSS <= 0) {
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

func TestCheckIdleRSS(t *testing.T) {
	for _, tc := range []struct {
		name    string
		r       report
		limit   float64
		wantErr string
	}{
		{"disabled", report{Mode: "direct", N: 1}, 0, ""},
		{"direct pass", report{Mode: "direct", N: 2, Memory: map[string]memory{"adapter": {RSS: 20480}}}, 10, ""},
		{"direct fail", report{Mode: "direct", N: 2, Memory: map[string]memory{"adapter": {RSS: 20481}}}, 10, "exceeds limit"},
		{"bridged uses adapter", report{Mode: "bridged", N: 1, Memory: map[string]memory{"adapter": {RSS: 10240}, "bridge": {RSS: 999999}}}, 10, ""},
		{"backend uses driver", report{Mode: "backend", N: 1, Memory: map[string]memory{"driver": {RSS: 20480}}}, 10, "exceeds limit"},
		{"missing role", report{Mode: "direct", N: 1, Memory: map[string]memory{}}, 10, "missing idle RSS"},
		{"zero rss", report{Mode: "direct", N: 1, Memory: map[string]memory{"adapter": {RSS: 0}}}, 10, "missing idle RSS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.r.checkIdleRSS(tc.limit)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("got %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestIdleRSSCLI(t *testing.T) {
	run := func(limit string) (bytes.Buffer, bytes.Buffer, error) {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-mode=direct", "-n=1", "-assert-idle-rss-mib", limit)
		cmd.Env = append(os.Environ(), "BENCH_TEST_CLI=1")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		return stdout, stderr, cmd.Run()
	}
	stdout, stderr, err := run("0.001")
	if err == nil || !strings.Contains(stderr.String(), "exceeds limit") {
		t.Fatalf("limit 0.001: err=%v stderr=%q", err, stderr.String())
	}
	var got report
	if jerr := json.Unmarshal(stdout.Bytes(), &got); jerr != nil || got.Memory["adapter"].RSS <= 0 {
		t.Fatalf("limit 0.001 stdout=%q err=%v", stdout.String(), jerr)
	}
	stdout, stderr, err = run("512")
	if err != nil || stderr.Len() != 0 {
		t.Fatalf("limit 512: err=%v stderr=%q", err, stderr.String())
	}
	got = report{}
	if jerr := json.Unmarshal(stdout.Bytes(), &got); jerr != nil || got.Memory["adapter"].RSS <= 0 {
		t.Fatalf("limit 512 stdout=%q err=%v", stdout.String(), jerr)
	}
}
