package forge

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// The values of forge.kind.
const (
	Forgejo = "forgejo" // a Forgejo server
	GitHub  = "github"  // github.com
)

var (
	segment     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	githubOwner = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
)

// CheckKind returns nil if kind is a known kind. Its error completes a sentence
// about the key, and does not repeat kind.
func CheckKind(kind string) error {
	if kind != Forgejo && kind != GitHub {
		return errors.New(`must be "` + Forgejo + `" or "` + GitHub + `"`)
	}
	return nil
}

// CanWrite reports whether pr-guard can change something on a forge of this
// kind. The Git clone and push code is made only for such a forge.
func CanWrite(kind string) bool { return kind == Forgejo }

// CheckAddress returns nil if address can be the web address of a forge of this
// kind. Its error completes a sentence, and does not repeat address.
func CheckAddress(kind, address string) error {
	u, err := ParseAddress(address)
	if kind == GitHub {
		if err != nil || !strings.EqualFold(u.Host, "github.com") || u.Path != "" && u.Path != "/" {
			return errors.New("must be https://github.com; GitHub Enterprise Server is not supported")
		}
	} else if err != nil {
		return errors.New("must be an https URL without user, query or fragment; http is only for this computer")
	}
	return nil
}

// CheckRepository returns nil if name has the form of a repository name on a
// forge of this kind. Its error completes a sentence, and does not repeat name.
func CheckRepository(kind, name string) error {
	parts := strings.Split(name, "/")
	if CheckKind(kind) != nil || len(parts) != 2 || slices.ContainsFunc(parts, func(part string) bool {
		return !segment.MatchString(part) || part == "." || part == ".."
	}) || kind == GitHub && !githubOwner.MatchString(parts[0]) {
		return errors.New("not owner/name")
	}
	return nil
}
