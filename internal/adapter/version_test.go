package adapter

import (
	"runtime/debug"
	"testing"
)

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

func TestServerVersion(t *testing.T) {
	defer func() { readBuildInfo = debug.ReadBuildInfo }()
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Main: debug.Module{Version: "v1.2.3"}}, true
	}
	_, cs := connect(t, NewServer())
	if info := cs.InitializeResult().ServerInfo; info == nil || info.Version != "1.2.3" {
		t.Errorf("the server reports %+v", info)
	}
}
