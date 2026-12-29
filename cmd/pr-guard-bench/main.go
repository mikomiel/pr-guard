//go:build linux

// Command pr-guard-bench measures the synthetic adapter over local pipes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type sample struct {
	Initialize  float64   `json:"initialize_ms,omitempty"`
	StartupList float64   `json:"startup_list_ms,omitempty"`
	FirstStatus float64   `json:"first_status_ms"`
	WarmStatus  []float64 `json:"warm_status_ms"`
	WarmList    []float64 `json:"warm_list_ms,omitempty"`
}

type memory struct {
	RSS     int `json:"rss_kib"`
	PSS     int `json:"pss_kib"`
	Private int `json:"private_kib"`
}

type report struct {
	Mode    string            `json:"mode"`
	N       int               `json:"n"`
	Burst   float64           `json:"burst_ms,omitempty"`
	Clients []sample          `json:"clients"`
	Memory  map[string]memory `json:"memory"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "adapter":
			return adapter.NewServer().Run(context.Background(), &mcp.StdioTransport{})
		case "bridge":
			return bridge()
		}
	}
	mode := flag.String("mode", "direct", "backend, direct or bridged")
	n := flag.Int("n", 1, "concurrent clients (1–50)")
	assertIdleRSS := flag.Float64("assert-idle-rss-mib", 0, "fail if idle RSS exceeds this limit in MiB (0 disables)")
	flag.Parse()
	if flag.NArg() != 0 || *n < 1 || *n > 50 || !slices.Contains([]string{"backend", "direct", "bridged"}, *mode) {
		return errors.New("expected -mode=backend|direct|bridged -n=1..50")
	}
	if *assertIdleRSS < 0 || math.IsNaN(*assertIdleRSS) || math.IsInf(*assertIdleRSS, 0) {
		return errors.New("assert-idle-rss-mib must be a finite number >= 0")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	r := report{Mode: *mode, N: *n, Clients: make([]sample, *n), Memory: make(map[string]memory)}
	if err := r.measure(ctx); err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
		return err
	}
	return r.checkIdleRSS(*assertIdleRSS)
}

func (r *report) checkIdleRSS(limitMiB float64) error {
	if limitMiB == 0 {
		return nil
	}
	role := "adapter"
	if r.Mode == "backend" {
		role = "driver"
	}
	m, ok := r.Memory[role]
	if !ok || m.RSS <= 0 {
		return fmt.Errorf("missing idle RSS measurement for %s", role)
	}
	mib := float64(m.RSS) / float64(r.N) / 1024.0
	if mib > limitMiB {
		return fmt.Errorf("idle %s RSS %.2f MiB exceeds limit %.2f MiB", role, mib, limitMiB)
	}
	return nil
}

// The driver owns both children. FDs 3 and 4 connect to the adapter.
func bridge() error {
	to, from := os.NewFile(3, "to-adapter"), os.NewFile(4, "from-adapter")
	if to == nil || from == nil {
		return errors.New("missing bridge pipes")
	}
	defer from.Close()
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(to, os.Stdin)
		done <- errors.Join(err, to.Close())
	}()
	if _, err := io.Copy(os.Stdout, from); err != nil {
		return err
	}
	// Forward EOF before waiting for the client to close its input.
	return errors.Join(os.Stdout.Close(), <-done)
}

type client struct {
	session  *mcp.ClientSession
	children []*exec.Cmd
}

// Drop the driver’s copies of the bridge pipes before the first request.
func (c *client) launch(ctx context.Context, mode string) (*mcp.IOTransport, error) {
	front := exec.CommandContext(ctx, "/proc/self/exe", "adapter")
	front.Stderr = os.Stderr
	if mode == "bridged" {
		request, write, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		defer request.Close()
		defer write.Close()
		read, response, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		defer read.Close()
		defer response.Close()
		front.Stdin, front.Stdout = request, response
		if err := front.Start(); err != nil {
			return nil, err
		}
		c.children = append(c.children, front)
		front = exec.CommandContext(ctx, "/proc/self/exe", "bridge")
		front.Stderr = os.Stderr
		front.ExtraFiles = []*os.File{write, read}
	}
	in, err := front.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := front.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := front.Start(); err != nil {
		return nil, err
	}
	c.children = append(c.children, front)
	return &mcp.IOTransport{Reader: out, Writer: in}, nil
}

func (c *client) start(ctx context.Context, mode string) error {
	transport, err := c.launch(ctx, mode)
	if err != nil {
		return err
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "bench", Version: "1"}, nil)
	c.session, err = client.Connect(ctx, transport, &mcp.ClientSessionOptions{ProtocolVersion: "2025-06-18"})
	if err == nil && c.session.InitializeResult().ProtocolVersion != "2025-06-18" {
		return errors.New("unexpected protocol")
	}
	return err
}

func (c *client) close() error {
	var err error
	if c.session != nil {
		err = c.session.Close()
	}
	for _, cmd := range c.children {
		err = errors.Join(err, cmd.Wait())
	}
	return err
}

func (c *client) list(ctx context.Context) error {
	result, err := c.session.ListTools(ctx, nil)
	if err != nil {
		return err
	}
	var names []string
	for _, tool := range result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"ci_status", "lanes", "publish_requirements", "status", "wait_event", "workflow_status"}) || result.NextCursor != "" {
		return errors.New("unexpected catalog")
	}
	return nil
}

func (c *client) status(ctx context.Context) error {
	const head = "0123456789abcdef0123456789abcdef01234567"
	if c.session == nil {
		v, err := adapter.ExampleStatus(ctx, 1)
		if err != nil {
			return err
		}
		if v.Synthetic && v.PullRequest == 1 && v.Head == head && v.Conclusion == "success" {
			return nil
		}
	} else {
		result, err := c.session.CallTool(ctx, &mcp.CallToolParams{Name: "status", Arguments: map[string]int{"pull_request": 1}})
		if err != nil {
			return err
		}
		v, _ := result.StructuredContent.(map[string]any)
		if !result.IsError && v["synthetic"] == true && v["pull_request"] == json.Number("1") && v["head"] == head && v["conclusion"] == "success" {
			return nil
		}
	}
	return errors.New("invalid example status")
}

func elapsed(start time.Time) float64 { return float64(time.Since(start)) / float64(time.Millisecond) }

// Each phase starts together and completes before the next phase begins.
func parallel(n int, f func(int) error) error {
	start := make(chan struct{})
	errs := make([]error, n)
	var group sync.WaitGroup
	for i := range n {
		group.Go(func() {
			<-start
			errs[i] = f(i)
		})
	}
	close(start)
	group.Wait()
	return errors.Join(errs...)
}

func (r *report) measure(parent context.Context) (err error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	clients := make([]client, r.N)
	defer func() {
		if err != nil {
			cancel()
		}
		err = errors.Join(err, parallel(r.N, func(i int) error { return clients[i].close() }), parent.Err())
	}()
	if r.Mode != "backend" {
		burst := time.Now()
		if err := parallel(r.N, func(i int) error {
			c, s := &clients[i], &r.Clients[i]
			start := time.Now()
			if err := c.start(ctx, r.Mode); err != nil {
				return err
			}
			s.Initialize = elapsed(start)
			if err := c.list(ctx); err != nil {
				return err
			}
			s.StartupList = elapsed(start)
			return nil
		}); err != nil {
			return err
		}
		r.Burst = elapsed(burst)
	}
	for round := range 6 {
		if err := parallel(r.N, func(i int) error {
			start := time.Now()
			err := clients[i].status(ctx)
			s := &r.Clients[i]
			if round == 0 {
				s.FirstStatus = elapsed(start)
			} else {
				s.WarmStatus = append(s.WarmStatus, elapsed(start))
			}
			return err
		}); err != nil {
			return err
		}
		if round > 0 && r.Mode != "backend" {
			if err := parallel(r.N, func(i int) error {
				start := time.Now()
				err := clients[i].list(ctx)
				s := &r.Clients[i]
				s.WarmList = append(s.WarmList, elapsed(start))
				return err
			}); err != nil {
				return err
			}
		}
	}
	if err := r.addMemory("driver", os.Getpid()); err != nil {
		return err
	}
	for _, c := range clients {
		for _, cmd := range c.children {
			if err := r.addMemory(cmd.Args[1], cmd.Process.Pid); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func (r *report) addMemory(role string, pid int) error {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
	if err != nil {
		return err
	}
	m := r.Memory[role]
	fields := map[string]*int{"Rss:": &m.RSS, "Pss:": &m.PSS, "Private_Clean:": &m.Private, "Private_Dirty:": &m.Private}
	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || fields[f[0]] == nil || f[2] != "kB" {
			continue
		}
		v, err := strconv.Atoi(f[1])
		if err != nil || v < 0 {
			return errors.New("invalid smaps_rollup value")
		}
		*fields[f[0]] += v
		delete(fields, f[0])
	}
	if len(fields) != 0 {
		return errors.New("incomplete smaps_rollup")
	}
	r.Memory[role] = m
	return nil
}
