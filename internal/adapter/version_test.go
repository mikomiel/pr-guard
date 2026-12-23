package adapter

import "testing"

func TestReleaseVersion(t *testing.T) {
	for module, want := range map[string]string{
		"":                                   "dev",
		"(devel)":                            "dev",
		"v1.2.3":                             "1.2.3",
		"v0.0.0-20261222120000-0123456789ab": "0.0.0-20261222120000-0123456789ab",
	} {
		if got := releaseVersion(module); got != want {
			t.Errorf("releaseVersion(%q) = %q, want %q", module, got, want)
		}
	}
}
