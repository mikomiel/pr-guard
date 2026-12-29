package config

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/secret"
)

const (
	defaultSeconds = 10
	maxSeconds     = 30
	maxChecks      = 50
)

// Forge is the table [forge].
type Forge struct {
	Kind  string // a kind that package forge knows
	URL   string
	Token secret.Source // where the token is, never the token
	// WriteToken is nil if the file does not set it. Then nothing may write.
	WriteToken *secret.Source
	// HoldLabel is the label of a hold in every repository. Empty: hold is not
	// supported.
	HoldLabel string
}

func parseForge(value any) (*Forge, error) {
	table, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("key forge must be a [forge] table")
	}
	if err := knownKeys(table, " in forge", "kind", "url", "token", "write_token", "hold_label"); err != nil {
		return nil, err
	}
	for _, key := range []string{"kind", "url", "token"} {
		if table[key] == nil {
			return nil, errors.New("key forge." + key + " is missing")
		}
	}
	kind, _ := table["kind"].(string)
	if err := forge.CheckKind(kind); err != nil {
		return nil, errors.New("key forge.kind " + err.Error())
	}
	address, _ := table["url"].(string) // "" is not an address.
	if err := forge.CheckAddress(kind, address); err != nil {
		return nil, errors.New("key forge.url " + err.Error())
	}
	token, err := parseToken(table["token"], "forge.token")
	if err != nil {
		return nil, err
	}
	parsed := &Forge{Kind: kind, URL: address, Token: token}
	if value, found := table["hold_label"]; found {
		name, ok := value.(string)
		if !ok || !contract.IsName(name) || strings.TrimSpace(name) != name {
			return nil, errors.New("key forge.hold_label must be a label name without space at the start or end")
		}
		if strings.Contains(name, "%") || slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool { return part == "." || part == ".." }) {
			return nil, errors.New("key forge.hold_label must not contain % or a . or .. part")
		}
		// Ignoring it would look like holds that are read.
		if !forge.CanWrite(kind) {
			return nil, errors.New("key forge.hold_label needs a forge that pr-guard can write to")
		}
		parsed.HoldLabel = name
	}
	if value, found := table["write_token"]; found {
		write, err := parseToken(value, "forge.write_token")
		if err != nil {
			return nil, err
		}
		if sameSource(token, write) {
			return nil, errors.New("keys forge.token and forge.write_token must not name the same token")
		}
		parsed.WriteToken = &write
	}
	return parsed, nil
}

// parseDelete reads the choice about the remote branch of landed work.
func parseDelete(entry map[string]any, where string, f *Forge, next *Repository) error {
	value, found := entry["delete_landed_branch"]
	allowed, ok := value.(bool)
	switch {
	case found && !ok:
		return errors.New("key delete_landed_branch" + where + " must be true or false")
	case allowed && !forge.CanWrite(f.Kind):
		return errors.New("key delete_landed_branch" + where + " needs a forge that pr-guard can write to")
	case allowed && f.WriteToken == nil:
		return errors.New("key delete_landed_branch" + where + " needs forge.write_token")
	}
	next.DeleteLandedBranch = allowed
	return nil
}

// sameSource ignores the time limit, which does not change the token.
func sameSource(a, b secret.Source) bool {
	// Clean makes "" a ".", for both.
	return filepath.Clean(a.File) == filepath.Clean(b.File) && slices.Equal(a.Command, b.Command)
}

func parseToken(value any, name string) (secret.Source, error) {
	var none secret.Source
	table, ok := value.(map[string]any)
	if !ok {
		return none, errors.New("key " + name + " must be a table with file or command")
	}
	if err := knownKeys(table, " in "+name, "file", "command", "timeout_seconds"); err != nil {
		return none, err
	}
	file, hasFile := table["file"]
	command, hasCommand := table["command"]
	if hasFile == hasCommand {
		return none, errors.New("key " + name + " needs exactly one of file and command")
	}
	if hasFile {
		if _, found := table["timeout_seconds"]; found {
			return none, errors.New("key " + name + ".timeout_seconds needs command")
		}
		path, ok := file.(string)
		if !ok || !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
			return none, errors.New("key " + name + ".file must be an absolute path")
		}
		return secret.Source{File: path}, nil
	}
	args, ok := texts(command)
	if !ok || !isCommand(args) {
		return none, errors.New("key " + name + ".command must be a list of arguments that starts with the absolute path of a program")
	}
	source := secret.Source{Command: args, Limit: defaultSeconds * time.Second}
	if value, found := table["timeout_seconds"]; found {
		seconds, ok := value.(int64)
		if !ok || seconds < 1 || seconds > maxSeconds {
			return none, errors.New("key " + name + ".timeout_seconds must be a number from 1 to 30")
		}
		source.Limit = time.Duration(seconds) * time.Second
	}
	return source, nil
}

func isCheckList(names []string) bool {
	seen := map[string]bool{}
	for _, name := range names {
		if !contract.IsCheckName(name) || strings.TrimSpace(name) != name || seen[name] {
			return false
		}
		seen[name] = true
	}
	return len(names) >= 1 && len(names) <= maxChecks
}

// texts returns value if it is a list of strings.
func texts(value any) ([]string, bool) {
	list, ok := value.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, len(list))
	for i, item := range list {
		if out[i], ok = item.(string); !ok {
			return nil, false
		}
	}
	return out, true
}
