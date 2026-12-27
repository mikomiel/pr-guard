package forgejo

import (
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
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

// The suite has the other rules of a comment. This checks the request that it
// sends, and that the text is read back.
func TestComment(t *testing.T) {
	for stored, want := range map[string]error{"note": nil, "changed": forge.ErrUnknown} {
		w, f := newWriter(t)
		f.pull = `{"id":9,"body":"` + stored + `"}` // every read gets it
		if err := w.Comment(t.Context(), "o/r", 7, "note"); !errors.Is(err, want) {
			t.Errorf("%s: %v", stored, err)
		}
		if got := f.requests(); len(got) != 1 || !sent(got[0], `POST issues/7/comments {"body":"note"}`) {
			t.Errorf("requests %q", got)
		}
	}
}
