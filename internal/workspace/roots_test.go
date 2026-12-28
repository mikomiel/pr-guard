//go:build linux || darwin

package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRootsHelpers(t *testing.T) {
	var empty Roots
	if empty.Any() || empty.Dir("alpha") != "" || len(empty.uniqueDirs()) != 0 {
		t.Fatalf("empty roots: Any=%t Dir=%q unique=%v", empty.Any(), empty.Dir("alpha"), empty.uniqueDirs())
	}
	r := Roots{Default: "/def", Repos: map[string]string{"beta": "/b", "alpha": "/a", "dup": "/def", "empty": ""}}
	if !r.Any() || r.Dir("alpha") != "/a" || r.Dir("other") != "/def" || r.Dir("empty") != "/def" {
		t.Fatalf("roots lookup failed: %+v", r)
	}
	if got, want := r.uniqueDirs(), []string{"/def", "/a", "/b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("uniqueDirs=%v, want %v", got, want)
	}
}

func TestPerRepositoryWorkspaceRoots(t *testing.T) {
	f := newRetire(t)
	root := filepath.Dir(f.state)
	alphaDir := filepath.Join(root, "alpha-work")
	betaDir := filepath.Join(root, "beta-work")

	alphaSetup := f.setup
	alphaSetup.WorkspaceDir = alphaDir
	alphaSetup.Remote.Alias = "alpha"
	betaSetup := f.setup
	betaSetup.WorkspaceDir = betaDir
	betaSetup.Remote.Alias = "beta"

	alpha, err := Create(t.Context(), f.git, alphaSetup, testLabel, "")
	f.do(err)
	beta, err := Create(t.Context(), f.git, betaSetup, testLabel, "")
	f.do(err)

	// Confirm the sandbox mount layout: each workspace's .git file points into
	// state_dir/clones/<alias>.git/worktrees/<handle>.
	for _, tc := range []struct {
		alias  string
		handle string
		dir    string
	}{
		{"alpha", alpha.Handle, alphaDir},
		{"beta", beta.Handle, betaDir},
	} {
		data, err := os.ReadFile(filepath.Join(tc.dir, tc.handle, ".git"))
		f.do(err)
		wantGitDir := filepath.Join(f.state, "clones", tc.alias+".git", "worktrees", tc.handle)
		if strings.TrimSpace(string(data)) != "gitdir: "+wantGitDir {
			t.Errorf("%s .git=%q, want %q", tc.alias, strings.TrimSpace(string(data)), "gitdir: "+wantGitDir)
		}
	}

	both := Roots{Repos: map[string]string{"alpha": alphaDir, "beta": betaDir}}
	onlyAlpha := Roots{Repos: map[string]string{"alpha": alphaDir}}

	lanes, err := LanesIn(f.state, both, f.setup.Principal, testLabel)
	f.do(err)
	paths := map[string]string{}
	for _, l := range lanes {
		paths[l.Handle] = l.Path
	}
	if paths[alpha.Handle] != filepath.Join(alphaDir, alpha.Handle) || paths[beta.Handle] != filepath.Join(betaDir, beta.Handle) {
		t.Fatalf("LanesIn(both) paths=%v", paths)
	}

	lanes, err = LanesIn(f.state, onlyAlpha, f.setup.Principal, testLabel)
	f.do(err)
	paths = map[string]string{}
	for _, l := range lanes {
		paths[l.Handle] = l.Path
	}
	if paths[alpha.Handle] != filepath.Join(alphaDir, alpha.Handle) || paths[beta.Handle] != "" {
		t.Fatalf("LanesIn(onlyAlpha) paths=%v", paths)
	}

	checkOps := func(roots Roots, handle, wantDir string, wantErr error) {
		t.Helper()
		view, err := LookIn(f.state, roots, f.setup.Principal, handle)
		if wantErr != nil {
			if !errors.Is(err, wantErr) {
				t.Errorf("LookIn(%s): %v, want %v", handle, err, wantErr)
			}
		} else if err != nil || view.workspaceDir != wantDir {
			t.Errorf("LookIn(%s): view=%+v err=%v", handle, view, err)
		}
		lock, path, err := OccupyIn(f.state, roots, f.setup.Principal, handle)
		if lock != nil {
			lock.Close()
		}
		if wantErr != nil {
			if !errors.Is(err, wantErr) {
				t.Errorf("OccupyIn(%s): %v, want %v", handle, err, wantErr)
			}
		} else if err != nil || path != filepath.Join(wantDir, handle) {
			t.Errorf("OccupyIn(%s): path=%q err=%v", handle, path, err)
		}
		for name, fn := range map[string]func() (*Publication, error){
			"BeginPublicationIn": func() (*Publication, error) {
				return BeginPublicationIn(f.state, roots, f.setup.Principal, testLabel, handle)
			},
			"BeginRefreshIn": func() (*Publication, error) {
				return BeginRefreshIn(f.state, roots, f.setup.Principal, testLabel, handle)
			},
			"BeginForgeWriteIn": func() (*Publication, error) {
				return BeginForgeWriteIn(f.state, roots, f.setup.Principal, testLabel, handle)
			},
		} {
			pub, err := fn()
			if pub != nil {
				pub.Close()
			}
			if wantErr != nil {
				if !errors.Is(err, wantErr) {
					t.Errorf("%s(%s): %v, want %v", name, handle, err, wantErr)
				}
			} else if err != nil || pub.View.workspaceDir != wantDir {
				t.Errorf("%s(%s): pub=%+v err=%v", name, handle, pub, err)
			}
		}
	}

	checkOps(both, alpha.Handle, alphaDir, nil)
	checkOps(both, beta.Handle, betaDir, nil)
	checkOps(onlyAlpha, alpha.Handle, alphaDir, nil)
	checkOps(onlyAlpha, beta.Handle, "", errWorkspaceDir)

	// Untrusted betaDir (symlink or group-writable) blocks beta and global sweeps
	// without breaking single-handle operations on alpha.
	for _, kind := range []string{"symlink", "writable"} {
		t.Run("untrusted-"+kind, func(t *testing.T) {
			realBeta := betaDir + "-real"
			if kind == "symlink" {
				f.do(os.Rename(betaDir, realBeta))
				f.do(os.Symlink(realBeta, betaDir))
				t.Cleanup(func() {
					os.Remove(betaDir)
					os.Rename(realBeta, betaDir)
				})
			} else {
				f.do(os.Chmod(betaDir, 0o770))
				t.Cleanup(func() { os.Chmod(betaDir, 0o700) })
			}
			checkOps(both, beta.Handle, "", errWorkspaceDir)
			checkOps(both, alpha.Handle, alphaDir, nil)
			if _, err := LanesIn(f.state, both, f.setup.Principal, testLabel); !errors.Is(err, errWorkspaceDir) {
				t.Errorf("LanesIn: %v, want %v", err, errWorkspaceDir)
			}
			if _, err := CleanIn(t.Context(), f.git, f.state, both, f.setup.Principal, CleanHooks{}); !errors.Is(err, errWorkspaceDir) {
				t.Errorf("CleanIn: %v, want %v", err, errWorkspaceDir)
			}
		})
	}

	// Land both workspaces and clean across both roots.
	f.landMerge(filepath.Join(alphaDir, alpha.Handle), "alpha.txt", "alpha landed\n")
	f.landMerge(filepath.Join(betaDir, beta.Handle), "beta.txt", "beta landed\n")
	f.releaseLease(alpha.Handle)
	f.releaseLease(beta.Handle)

	hooks := CleanHooks{
		Setup: func(alias string) (Setup, bool) {
			switch alias {
			case "alpha":
				return alphaSetup, true
			case "beta":
				return betaSetup, true
			default:
				return Setup{}, false
			}
		},
		Pulls: func(context.Context, string, string) error { return nil },
	}
	res, err := CleanIn(t.Context(), f.git, f.state, onlyAlpha, f.setup.Principal, hooks)
	f.do(err)
	if len(res.Removed) != 1 || res.Removed[0].Handle != alpha.Handle {
		t.Fatalf("CleanIn(onlyAlpha) removed=%+v, want [%s]", res.Removed, alpha.Handle)
	}
	if len(res.Kept) != 1 || res.Kept[0].Handle != beta.Handle || !res.Kept[0].Failed {
		t.Fatalf("CleanIn(onlyAlpha) kept=%+v, want failed [%s]", res.Kept, beta.Handle)
	}

	res, err = CleanIn(t.Context(), f.git, f.state, both, f.setup.Principal, hooks)
	f.do(err)
	if len(res.Removed) != 1 || res.Removed[0].Handle != beta.Handle || len(res.Kept) != 0 {
		t.Fatalf("CleanIn(both) got=%+v", res)
	}
}
