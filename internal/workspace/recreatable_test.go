//go:build linux || darwin

package workspace

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// newRecreatable has workspaces that ignore more. list is the setting.
func newRecreatable(t *testing.T, list ...string) *retireFixture {
	t.Helper()
	f := newRetire(t)
	f.do(os.WriteFile(filepath.Join(f.seed, ".gitignore"), []byte("*.log\n.env\nnode_modules\nbuild/\n"), 0o600))
	f.put(f.seed, "mixed/a/tracked")
	f.plain(f.seed, "add", ".gitignore", "mixed")
	f.push()
	f.setup.Recreatable = list
	return f
}

// put writes files below dir. A name that ends with "/" is a directory.
func (f *retireFixture) put(dir string, names ...string) {
	f.t.Helper()
	for _, name := range names {
		full := filepath.Join(dir, name)
		if strings.HasSuffix(name, "/") {
			f.do(os.MkdirAll(full, 0o700))
			continue
		}
		f.do(os.MkdirAll(filepath.Dir(full), 0o700))
		f.do(os.WriteFile(full, []byte("x"), 0o600))
	}
}

func TestRetireRecreatable(t *testing.T) {
	t.Parallel()
	f := newRecreatable(t, "node_modules", "build/out", "only", "one.log", "mixed")
	link := func(dir, name string) { f.do(os.Symlink(f.outside, filepath.Join(dir, name))) }
	f.put(f.outside, ".env") // Nobody looks behind a link.
	for name, act := range map[string]func(dir string){
		"directory":             func(dir string) { f.put(dir, "node_modules/a/b", "node_modules/empty/") },
		"at any depth":          func(dir string) { f.put(dir, "build/x/node_modules/a", "build/node_modules/a") },
		"path":                  func(dir string) { f.put(dir, "build/out/a/b") },
		"file":                  func(dir string) { f.put(dir, "one.log") },
		"beside a tracked file": func(dir string) { f.put(dir, "mixed/a/a.log") },
		"only ignored files":    func(dir string) { f.put(dir, "only/a.log", "only/a/b.log") },
		"template":              func(dir string) { f.put(dir, "node_modules/.env.example") },
		"credential name of a directory": func(dir string) {
			f.put(dir, "node_modules/credentials/a")
		},
		"link": func(dir string) { link(dir, "node_modules") },
		"link inside": func(dir string) {
			f.put(dir, "node_modules/")
			link(dir, "node_modules/x")
		},
	} {
		handle, dir := f.lane()
		act(dir)
		got, err := f.retire(handle, nil)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		f.gone(handle, got, err)
	}

	ctx := withHooks(t.Context(), hooks{step: func(now string) { t.Error("the first look did not refuse:", now) }})
	for want, act := range map[string]func(dir string){
		`the workspace has ignored files, move or delete them "a.log", or ask the operator to list them in recreatable`: func(dir string) {
			f.put(dir, "a.log", "node_modules/a")
		},
		`delete them "build/other"`:         func(dir string) { f.put(dir, "build/out/a", "build/other") },
		`delete them "build/x/build/out/a"`: func(dir string) { f.put(dir, "build/x/build/out/a") },
		`delete them "build/output"`:        func(dir string) { f.put(dir, "build/output") },
		`delete them "build/Node_modules"`:  func(dir string) { f.put(dir, "build/Node_modules") },
		`delete them "build/"`:              func(dir string) { f.put(dir, "build/") },
		`delete them "build/pipe"`: func(dir string) {
			f.put(dir, "build/out/a")
			f.do(syscall.Mkfifo(filepath.Join(dir, "build/pipe"), 0o600))
		},
		`uncommitted changes "only/new"`: func(dir string) { f.put(dir, "only/a.log", "only/new") },
		`uncommitted changes "node_modules/a"`: func(dir string) {
			f.put(dir, "node_modules/a", "node_modules/b")
			f.plain(dir, "add", "--force", "node_modules/a")
		},
		`credential file, move or delete it "node_modules/a/cacert.pem"`: func(dir string) { f.put(dir, "node_modules/a/cacert.pem") },
		`credential file, move or delete it "node_modules/a/.env"`:       func(dir string) { f.put(dir, "node_modules/a/.env") },
		`credential file, move or delete it "node_modules/id_rsa"`: func(dir string) {
			f.put(dir, "node_modules/")
			link(dir, "node_modules/id_rsa")
		},
		`nested repository, move or delete it "node_modules/a/.git"`: func(dir string) { f.put(dir, "node_modules/a/.git/HEAD") },
		`nested repository, move or delete it "node_modules/.git"`:   func(dir string) { f.put(dir, "node_modules/.git") },
		`nested repository, move or delete it "build/.git"`:          func(dir string) { f.put(dir, "build/.git/node_modules/a") },
		`read-only, make it writable or delete it "node_modules/r"`: func(dir string) {
			f.put(dir, "node_modules/r/a")
			f.do(os.Chmod(filepath.Join(dir, "node_modules/r"), 0o500))
			t.Cleanup(func() { os.Chmod(filepath.Join(dir, "node_modules/r"), 0o700) })
		},
	} {
		handle, dir := f.lane()
		before := f.record(handle)
		act(dir)
		_, err := Retire(ctx, f.git, f.setup, testLabel, handle, "", pulls(nil))
		f.whole(handle, before, err, want)
		if !strings.Contains(want, "uncommitted") {
			_, err = Retire(ctx, f.git, f.setup, testLabel, handle, f.snapshot(dir), pulls(nil))
			f.whole(handle, before, err, want)
		}
	}

	// Without the setting, each ignored file stops the removal. To list the name
	// of a credential file does not help.
	for name, list := range map[string][]string{"node_modules/": nil, ".env": {".env"}} {
		f.setup.Recreatable = list
		handle, dir := f.lane()
		before := f.record(handle)
		f.put(dir, name)
		if name == "node_modules/" {
			f.put(dir, "node_modules/a")
		}
		_, err := Retire(ctx, f.git, f.setup, testLabel, handle, "", pulls(nil))
		f.whole(handle, before, err, fmt.Sprintf("move or delete %s %q", map[bool]string{true: "them", false: "it"}[list == nil], name))
	}
}

// The archive has the work, also a tracked file in a listed directory, but no
// ignored file.
func TestRetireRecreatableDiscard(t *testing.T) {
	t.Parallel()
	f := newRecreatable(t, "node_modules")
	handle, dir, _ := f.dirty()
	f.put(dir, "node_modules/tracked", "node_modules/ignored")
	f.plain(dir, "add", "--force", "node_modules/tracked")
	got, err := Retire(t.Context(), f.git, f.setup, testLabel, handle, f.snapshot(dir), pulls(nil))
	names, err := exec.Command("tar", "-tf", f.discarded(handle, got, err)).Output()
	f.do(err)
	if !strings.Contains(string(names), "files/node_modules/tracked\n") || strings.Contains(string(names), "node_modules/ignored") {
		t.Errorf("archive: %s", names)
	}
}

// Git names each ignored file of a directory that also has a tracked one, and not
// the directory. The rules for the directory hold there too.
func TestRetireRecreatableMixed(t *testing.T) {
	t.Parallel()
	f := newRecreatable(t, "mixed")
	for want, act := range map[string]func(dir string){
		`nested repository, move or delete it "mixed/.git"`: func(dir string) {
			f.plain(filepath.Join(dir, "mixed"), "init", "--quiet")
		},
		`read-only, make it writable or delete it "mixed"`: func(dir string) {
			f.do(os.Chmod(filepath.Join(dir, "mixed"), 0o500))
			t.Cleanup(func() { os.Chmod(filepath.Join(dir, "mixed"), 0o700) })
		},
	} {
		handle, dir := f.lane()
		before := f.record(handle)
		f.put(dir, "mixed/a/a.log")
		act(dir)
		_, err := Retire(t.Context(), f.git, f.setup, testLabel, handle, f.snapshot(dir), pulls(nil))
		f.whole(handle, before, err, want)
	}
}

// Each look applies the rule, so a file that appears later stops the removal.
func TestRetireRecreatableLate(t *testing.T) {
	t.Parallel()
	f := newRecreatable(t, "node_modules")
	for _, at := range []string{"recorded", "detached", "saved"} {
		handle, dir, snapshot := f.dirty()
		f.put(dir, "node_modules/a")
		before := f.record(handle)
		ctx := withHooks(t.Context(), hooks{step: func(now string) {
			if now != at {
				return
			}
			if at != "recorded" {
				dir = filepath.Join(f.setup.WorkspaceDir, "."+handle+".removing")
			}
			f.put(dir, "node_modules/.git")
		}})
		_, err := Retire(ctx, f.git, f.setup, testLabel, handle, snapshot, pulls(nil))
		f.whole(handle, before, err, `nested repository, move or delete it "node_modules/.git"`)
	}
}

func TestUncovered(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	closed := filepath.Join(dir, "real", "closed")
	if err := errors.Join(os.MkdirAll(closed, 0o700), os.Symlink("real", filepath.Join(dir, "link")),
		os.WriteFile(filepath.Join(dir, "real", "a"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// Git saw a directory, and now there is a link.
	if _, err := uncovered(t.Context(), root, []string{"link"}, []string{"link/"}); err != errChanged {
		t.Error("link:", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := uncovered(ctx, root, []string{"real"}, []string{"real/"}); err != context.Canceled {
		t.Error("canceled:", err)
	}
	deep := strings.Repeat(strings.Repeat("d", 200)+"/", maxPath/200+1)
	if err := root.MkdirAll("deep/"+deep, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := uncovered(t.Context(), root, []string{"deep"}, []string{"deep/"}); err == nil || !strings.HasPrefix(err.Error(), "a path is too long") {
		t.Error("deep:", err)
	}
	// Git can name a directory and also what is in it.
	found, err := uncovered(t.Context(), root, []string{"x"}, []string{"real/", "real/a", "real/closed/"})
	slices.Sort(found)
	if err != nil || !slices.Equal(found, []string{"real/a", "real/closed/"}) {
		t.Error(found, err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	if err := os.Chmod(closed, 0o300); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(closed, 0o700)
	if _, err := uncovered(t.Context(), root, []string{"real"}, []string{"real/"}); err == nil ||
		err.Error() != `cannot read the directory "real/closed"` {
		t.Error("unreadable:", err)
	}
}

func BenchmarkUncovered(b *testing.B) {
	dir := b.TempDir()
	for i := range 1000 {
		sub := filepath.Join(dir, "m", fmt.Sprint(i), "lib")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			b.Fatal(err)
		}
		for j := range 100 {
			if err := os.WriteFile(filepath.Join(sub, fmt.Sprint(j)), nil, 0o600); err != nil {
				b.Fatal(err)
			}
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer root.Close()
	for b.Loop() {
		if found, err := uncovered(b.Context(), root, []string{"m"}, []string{"m/"}); err != nil || found != nil {
			b.Fatal(found, err)
		}
	}
}

// syntheticPEM generates an in-memory self-signed X.509 certificate, its public
// key, and its private key in PEM form.
func syntheticPEM(t *testing.T) (certPEM, pubPEM, privPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "Example Root CA"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		IsCA:         true,
		KeyUsage:     x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pubPEM = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	privPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})
	return certPEM, pubPEM, privPEM
}

func TestRetireAndCleanRecreatablePublicCA(t *testing.T) {
	t.Parallel()
	certPEM, pubPEM, privPEM := syntheticPEM(t)
	bundle := append([]byte("# Issuer: CN=Example Root CA\nExample Root CA\n===============\n"), certPEM...)
	bundle = append(bundle, '\n')
	bundle = append(bundle, certPEM...)

	// Allowed: valid CA bundle and valid public key PEM inside recreatable dir.
	for name, content := range map[string][]byte{
		"node_modules/.venv/lib/python/site-packages/certifi/cacert.pem": bundle,
		"node_modules/pub/key.pem":                                       pubPEM,
	} {
		t.Run("retire/"+name, func(t *testing.T) {
			t.Parallel()
			f := newRecreatable(t, "node_modules")
			handle, dir := f.lane()
			full := filepath.Join(dir, name)
			f.do(os.MkdirAll(filepath.Dir(full), 0o700))
			f.do(os.WriteFile(full, content, 0o600))
			got, err := f.retire(handle, nil)
			f.gone(handle, got, err)
		})
	}

	// Also allowed through Clean.
	t.Run("clean/cacert", func(t *testing.T) {
		t.Parallel()
		f := newRecreatable(t, "node_modules")
		handle, dir := f.lane()
		f.landMerge(dir, "work.txt", "work\n")
		full := filepath.Join(dir, "node_modules/certifi/cacert.pem")
		f.do(os.MkdirAll(filepath.Dir(full), 0o700))
		f.do(os.WriteFile(full, bundle, 0o600))
		f.releaseLease(handle)
		res, err := f.clean(f.cleanHooks(nil, nil))
		if err != nil || len(res.Removed) != 1 || res.Removed[0].Handle != handle || len(res.Kept) != 0 {
			t.Fatalf("clean: %+v, err=%v", res, err)
		}
	})

	// Refused: private keys, mixed cert+private key, symlinks, oversized,
	// truncated/garbage PEM, other credential extensions, and nested .git.
	oversized := append(bytes.Repeat([]byte("# comment\n"), (maxPublicPEMBytes/10)+10), certPEM...)
	truncated := certPEM[:len(certPEM)-30]
	garbage := append(append([]byte{}, certPEM...), []byte("not pem data\n")...)
	mixed := append(append([]byte{}, certPEM...), privPEM...)
	headered := strings.Replace(string(certPEM), "-----BEGIN CERTIFICATE-----\n", "-----BEGIN CERTIFICATE-----\nProc-Type: 4,ENCRYPTED\n\n", 1)

	badFiles := map[string][]byte{
		"node_modules/priv.pem":            privPEM,
		"node_modules/mixed.pem":           mixed,
		"node_modules/truncated.pem":       truncated,
		"node_modules/garbage.pem":         garbage,
		"node_modules/headered.pem":        []byte(headered),
		"node_modules/oversized.pem":       oversized,
		"node_modules/empty.pem":           nil,
		"node_modules/a.key":               pubPEM,
		"node_modules/a.p12":               []byte("x"),
		"node_modules/a.pfx":               []byte("x"),
		"node_modules/.env":                []byte("A=B\n"),
		"node_modules/.env.production.pem": certPEM,
		"node_modules/.ENV.PROD.PEM":       certPEM,
	}
	for name, content := range badFiles {
		t.Run("refused/"+name, func(t *testing.T) {
			t.Parallel()
			f := newRecreatable(t, "node_modules")
			handle, dir := f.lane()
			before := f.record(handle)
			full := filepath.Join(dir, name)
			f.do(os.MkdirAll(filepath.Dir(full), 0o700))
			f.do(os.WriteFile(full, content, 0o600))
			_, err := f.retire(handle, nil)
			f.whole(handle, before, err, fmt.Sprintf(`credential file, move or delete it %q`, name))
		})
	}

	t.Run("refused/symlink", func(t *testing.T) {
		t.Parallel()
		f := newRecreatable(t, "node_modules")
		handle, dir := f.lane()
		before := f.record(handle)
		target := filepath.Join(f.outside, "cacert.pem")
		f.do(os.WriteFile(target, bundle, 0o600))
		f.do(os.MkdirAll(filepath.Join(dir, "node_modules"), 0o700))
		f.do(os.Symlink(target, filepath.Join(dir, "node_modules/cacert.pem")))
		_, err := f.retire(handle, nil)
		f.whole(handle, before, err, `credential file, move or delete it "node_modules/cacert.pem"`)
	})

	t.Run("refused/nested_git", func(t *testing.T) {
		t.Parallel()
		f := newRecreatable(t, "node_modules")
		handle, dir := f.lane()
		before := f.record(handle)
		f.put(dir, "node_modules/pkg/.git/HEAD")
		_, err := f.retire(handle, nil)
		f.whole(handle, before, err, `nested repository, move or delete it "node_modules/pkg/.git"`)
	})
}

func TestIsPublicPEMBundle(t *testing.T) {
	t.Parallel()
	certPEM, pubPEM, privPEM := syntheticPEM(t)
	cases := map[string]struct {
		raw  []byte
		want bool
	}{
		"cert":            {certPEM, true},
		"pubkey":          {pubPEM, true},
		"comments":        {append([]byte("# header\n\n"), certPEM...), true},
		"label_underline": {append([]byte("Example Root CA\n===============\n"), certPEM...), true},
		"lone_label":      {append([]byte("Example Root CA\n"), certPEM...), false},
		"short_underline": {append([]byte("Example Root CA\n==\n"), certPEM...), false},
		"private_comment": {append([]byte("# PRIVATE note\n"), certPEM...), false},
		"private_key":     {privPEM, false},
		"empty":           {nil, false},
		"only_comments":   {[]byte("# nothing here\n"), false},
		"invalid_utf8":    {append([]byte{0xff}, certPEM...), false},
		"nested_begin":    {[]byte("-----BEGIN CERTIFICATE-----\n-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----\n"), false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := isPublicPEMBundle(tc.raw); got != tc.want {
				t.Errorf("%s: got %v, want %v", name, got, tc.want)
			}
		})
	}
}
