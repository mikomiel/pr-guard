package secret

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// marker is in every value, path and argument of the tests. No error or print of
// a token may hold it.
const marker = "synthetic-marker"

func noMarker(t *testing.T, text string) {
	t.Helper()
	if strings.Contains(text, marker) {
		t.Errorf("shows the marker: %q", text)
	}
}

func TestTokenNeverPrints(t *testing.T) {
	value := marker
	token := Token{&value}
	if token.Reveal() != marker || (Token{}).Reveal() != "" {
		t.Fatal("Reveal")
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		for _, arg := range []any{token, &token} {
			if got := fmt.Sprintf(format, arg); got != "[token]" {
				t.Errorf("%s: %q", format, got)
			}
		}
	}
	// Here fmt does not call Format.
	hidden := struct{ t Token }{token}
	for _, format := range []string{"%p", "%v", "%+v", "%#v", "%s"} {
		noMarker(t, fmt.Sprintf(format, token))
		noMarker(t, fmt.Sprintf(format, hidden))
	}
	var out bytes.Buffer
	for _, handler := range []slog.Handler{slog.NewTextHandler(&out, nil), slog.NewJSONHandler(&out, nil)} {
		slog.New(handler).Info("read", "token", token, "pointer", &token, "nested", hidden)
	}
	raw, err := json.Marshal(map[string]any{"token": token, "pointer": &token})
	if err != nil {
		t.Fatal(err)
	}
	noMarker(t, out.String()+string(raw))
}

func TestInvalidSource(t *testing.T) {
	file := filepath.Join(t.TempDir(), marker)
	for name, s := range map[string]Source{
		"none":             {},
		"both":             {File: file, Command: []string{file}, Limit: time.Second},
		"relative file":    {File: marker},
		"relative program": {Command: []string{marker}, Limit: time.Second},
		"empty program":    {Command: []string{""}, Limit: time.Second},
		"no limit":         {Command: []string{file}},
		"negative limit":   {Command: []string{file}, Limit: -1},
	} {
		token, err := Read(context.Background(), s)
		if err == nil || token.Reveal() != "" {
			t.Errorf("%s: no error", name)
			continue
		}
		noMarker(t, err.Error())
	}
}
