package workspace

import "slices"

// Roots holds the default workspace directory and optional per-repository
// workspace directory overrides.
type Roots struct {
	Default string
	Repos   map[string]string
}

// Dir returns the workspace directory for alias, falling back to Default when
// no per-repository override is set.
func (r Roots) Dir(alias string) string {
	if dir := r.Repos[alias]; dir != "" {
		return dir
	}
	return r.Default
}

// Any reports whether Default or at least one per-repository override is set.
func (r Roots) Any() bool {
	if r.Default != "" {
		return true
	}
	for _, dir := range r.Repos {
		if dir != "" {
			return true
		}
	}
	return false
}

func (r Roots) uniqueDirs() []string {
	var dirs []string
	seen := map[string]bool{}
	add := func(dir string) {
		if dir == "" || seen[dir] {
			return
		}
		seen[dir] = true
		dirs = append(dirs, dir)
	}
	add(r.Default)
	var extra []string
	for _, dir := range r.Repos {
		if dir != "" && !seen[dir] {
			seen[dir] = true
			extra = append(extra, dir)
		}
	}
	slices.Sort(extra)
	return append(dirs, extra...)
}
