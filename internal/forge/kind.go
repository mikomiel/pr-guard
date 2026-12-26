package forge

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Forgejo is the value of forge.kind for a Forgejo server, the only kind so far.
const Forgejo = "forgejo"

var segment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// CheckKind returns nil if kind is a known kind. Its error completes a sentence
// about the key, and does not repeat kind.
func CheckKind(kind string) error {
	if kind != Forgejo {
		return errors.New(`must be "` + Forgejo + `"`)
	}
	return nil
}

// CheckRepository returns nil if name has the form of a repository name on a
// forge of this kind. Its error completes a sentence, and does not repeat name.
func CheckRepository(kind, name string) error {
	parts := strings.Split(name, "/")
	if kind != Forgejo || len(parts) != 2 || slices.ContainsFunc(parts, func(part string) bool {
		return !segment.MatchString(part) || part == "." || part == ".."
	}) {
		return errors.New("not owner/name")
	}
	return nil
}
