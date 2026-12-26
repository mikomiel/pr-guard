// Package backend is the built-in backend that --config selects. The adapter
// starts it as a backend program, once for each request. It is only a skeleton:
// it knows the aliases of the repositories and contacts no forge.
package backend

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
)

const maxRequest = 1 << 20 // The limit of the adapter.

type request struct {
	Version   int                `json:"version"`
	Operation contract.Operation `json:"operation"`
	Arguments jsontext.Value     `json:"arguments"`
}

type handler func(*config.Config, request) (contract.Response, error)

// The operations that the backend implements. These two maps are the only list.
var (
	reads = map[contract.Operation]handler{contract.Lanes: lanes}
	// The MCP server offers a workspace tool only for an operation in this map.
	workspace = map[contract.Operation]handler{}
)

var errRequest = errors.New("cannot read the request")

// Workspace returns the implemented workspace operations.
func Workspace() []contract.Operation { return slices.Sorted(maps.Keys(workspace)) }

// CheckConfig accepts the absolute path of a regular file. Each backend process
// reads the file with config.Load.
func CheckConfig(path string) error {
	info, err := os.Stat(path)
	if err != nil || !filepath.IsAbs(path) || !info.Mode().IsRegular() {
		return errors.New("--config needs the absolute path of a regular file")
	}
	return nil
}

// Serve answers one request of the protocol for backend programs. Without a
// configuration, every operation is refused. Its errors hold nothing from the
// request.
func Serve(cfg *config.Config, in io.Reader, out io.Writer) error {
	raw, err := io.ReadAll(io.LimitReader(in, maxRequest+1))
	var req request
	// Version 2 of encoding/json rejects repeated names and respects their case.
	if err != nil || len(raw) > maxRequest || jsonv2.Unmarshal(raw, &req) != nil {
		return errRequest
	}
	res := contract.Response{Outcome: contract.Refused, Reason: contract.BackendUnavailable}
	answer := reads[req.Operation]
	if answer == nil {
		answer = workspace[req.Operation]
	}
	if cfg != nil && req.Version == contract.Version && answer != nil {
		if res, err = answer(cfg, req); err != nil {
			return err
		}
	}
	res.Version = req.Version
	if json.NewEncoder(out).Encode(res) != nil {
		return errors.New("output failed")
	}
	return nil
}

// lanes covers every configured repository, or only the named one.
func lanes(cfg *config.Config, req request) (contract.Response, error) {
	var args struct {
		Repository string `json:"repository"`
	}
	if jsonv2.Unmarshal(req.Arguments, &args) != nil {
		return contract.Response{}, errRequest
	}
	names := []string{}
	for _, repository := range cfg.Repositories {
		names = append(names, repository.Alias)
	}
	if args.Repository != "" {
		if !slices.Contains(names, args.Repository) {
			return contract.Response{Outcome: contract.Refused, Reason: contract.NotFound, Field: "repository"}, nil
		}
		names = []string{args.Repository}
	}
	return contract.Response{Outcome: contract.OK, Data: contract.LaneList{Repositories: names, Lanes: []contract.Lane{}}}, nil
}
