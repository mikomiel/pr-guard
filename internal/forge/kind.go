package forge

import (
	"errors"
	"regexp"
	"strings"
)

// The values of forge.kind.
const (
	Forgejo = "forgejo" // a Forgejo server
	GitHub  = "github"  // github.com
	GitLab  = "gitlab"  // a GitLab server
)

var namePart = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// IsNamePart reports whether part can stand between two slashes of a repository
// name. How many parts a name has is a rule of each driver.
func IsNamePart(part string) bool {
	return namePart.MatchString(part) && part != "." && part != ".."
}

// CheckKind returns nil if kind is a known kind. Its error completes a sentence
// about the key, and does not repeat kind.
func CheckKind(kind string) error {
	if kind != Forgejo && kind != GitHub && kind != GitLab {
		return errors.New(`must be "` + Forgejo + `", "` + GitHub + `" or "` + GitLab + `"`)
	}
	return nil
}

// CanWrite reports whether pr-guard can change something on a forge of this
// kind. The Git clone and push code is made only for such a forge.
func CanWrite(kind string) bool { return kind == Forgejo || kind == GitHub || kind == GitLab }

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
