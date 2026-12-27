package forgejo

import (
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
)

func eventRow(id, kind, body, label string) string {
	row := `{"id":` + id + `,"type":"` + kind + `","body":"` + body + `","user":{"id":4}`
	if label != "" {
		row += `,"label":{"id":` + label + `}`
	}
	return row + "}"
}

func TestHistory(t *testing.T) {
	read := func(timeline, count, on string) (forge.History, error) {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			switch strings.TrimPrefix(r.URL.Path, "/sub/api/v1/repos/o/r/") {
			case "labels":
				w.Header().Set("X-Total-Count", "1")
				io.WriteString(w, "["+labelRow("5", "hold", false)+"]")
			case "issues/7/timeline":
				if r.URL.RawQuery != "" {
					t.Error("a query makes pages:", r.URL.RawQuery)
				}
				w.Header().Set("X-Total-Count", count)
				io.WriteString(w, timeline)
			case "issues/7/labels":
				io.WriteString(w, on)
			}
		})
		return c.History(t.Context(), "o/r", 7, "hold")
	}
	rows := []string{eventRow("12", "label", "", "5"), eventRow("11", "label", "1", "5"),
		eventRow("13", "label", "1", "3"), eventRow("14", "comment", "text", ""), eventRow("15", "close", "", "")}
	got, err := read("["+strings.Join(rows, ",")+"]", "5", "["+labelRow("5", "hold", false)+"]")
	want := forge.History{Present: true,
		Events:   []forge.LabelEvent{{ID: 11, User: 4, Added: true}, {ID: 12, User: 4}},
		Comments: []forge.Comment{{ID: 14, User: 4, Body: "text"}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, %v", got, err)
	}
	if got, err := read("null", "0", "[]"); err != nil || !reflect.DeepEqual(got, forge.History{}) {
		t.Fatalf("empty: %+v, %v", got, err)
	}
	for name, want := range map[string]bool{"status/hold": true, "hold": false, "50%": true, "a/../b": true} {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			switch strings.TrimPrefix(r.URL.Path, "/sub/api/v1/repos/o/r/") {
			case "labels":
				w.Header().Set("X-Total-Count", "1")
				io.WriteString(w, "["+labelRow("5", name, true)+"]")
			case "issues/7/timeline":
				w.Header().Set("X-Total-Count", "0")
				io.WriteString(w, "null")
			case "issues/7/labels":
				io.WriteString(w, "[]")
			}
		})
		if got, err := c.History(t.Context(), "o/r", 7, name); err != nil || got.Unusable != want {
			t.Fatalf("unusable %s: %+v, %v", name, got, err)
		}
	}
	// The labels are read first, so a change in between is in the timeline.
	var order []string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/sub/api/v1/repos/o/r/")
		order = append(order, path)
		if path == "labels" {
			w.Header().Set("X-Total-Count", "1")
			io.WriteString(w, "["+labelRow("5", "hold", false)+"]")
			return
		}
		w.Header().Set("X-Total-Count", "0")
		io.WriteString(w, "[]")
	})
	if _, err := c.History(t.Context(), "o/r", 7, "hold"); err != nil ||
		!slices.Equal(order, []string{"labels", "issues/7/labels", "issues/7/timeline"}) {
		t.Fatal(order, err)
	}
	row := eventRow("11", "label", "1", "5")
	for name, bad := range map[string][3]string{
		"fewer rows than the count": {"[" + row + "]", "2", "[]"},
		"a row that did not load":   {"[null]", "1", "[]"},
		"a row twice":               {"[" + row + "," + row + "]", "2", "[]"},
		"no label":                  {"[" + eventRow("11", "label", "1", "") + "]", "1", "[]"},
		"an unknown body":           {"[" + eventRow("11", "label", "2", "5") + "]", "1", "[]"},
		"no user":                   {`[{"id":11,"type":"comment","body":""}]`, "1", "[]"},
		"no text":                   {`[{"id":11,"type":"comment","user":{"id":4}}]`, "1", "[]"},
		"no labels":                 {"[]", "0", "null"},
	} {
		_, err := read(bad[0], bad[1], bad[2])
		t.Run(name, func(t *testing.T) { check(t, err, forge.ErrInvalid) })
	}
}

func TestComment(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		stored string
		want   error
	}{
		"added":          {http.StatusCreated, "note", nil},
		"other text":     {http.StatusCreated, "changed", forge.ErrUnknown},
		"refused":        {http.StatusForbidden, "note", forge.ErrNotPermitted},
		"a lost reply":   {0, "note", forge.ErrUnknown},
		"a server error": {http.StatusInternalServerError, "note", forge.ErrUnknown},
	} {
		var posts atomic.Int32 // A lost reply does not order the accesses.
		client := serve(t, func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimPrefix(r.URL.Path, "/sub/api/v1/repos/o/r/")
			switch {
			case r.Method == http.MethodPost && path == "issues/7/comments":
				posts.Add(1)
				if c.status == 0 {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(c.status)
				io.WriteString(w, `{"id":9}`)
			case path == "issues/comments/9":
				io.WriteString(w, `{"id":9,"body":`+strconv.Quote(c.stored)+`}`)
			default:
				io.WriteString(w, pullBody("T", "B"))
			}
		})
		writer, err := NewWriter(client, writeMarker)
		if err != nil {
			t.Fatal(err)
		}
		err = writer.Comment(t.Context(), "o/r", 7, "note")
		t.Run(name, func(t *testing.T) {
			if c.want != nil {
				check(t, err, c.want)
			} else if err != nil {
				t.Error(err)
			}
			if n := posts.Load(); n != 1 {
				t.Error("posts:", n)
			}
		})
	}
}

// A plain issue has the same comment path, so nothing is posted to it.
func TestCommentOnAnIssue(t *testing.T) {
	client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("a write:", r.URL.Path)
		}
		w.WriteHeader(http.StatusNotFound)
	})
	writer, err := NewWriter(client, writeMarker)
	if err != nil {
		t.Fatal(err)
	}
	check(t, writer.Comment(t.Context(), "o/r", 7, "note"), forge.ErrNotFound)
}
