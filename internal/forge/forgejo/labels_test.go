package forgejo

import (
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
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
				q := r.URL.Query()
				page, err := strconv.Atoi(q.Get("page"))
				if q.Get("limit") != "50" || err != nil || page < 1 {
					t.Error("unexpected query:", r.URL.RawQuery)
				}
				w.Header().Set("X-Total-Count", count)
				if page > 1 {
					io.WriteString(w, "[]")
					return
				}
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
	for name, bad := range map[string]struct {
		args    [3]string
		wantErr error
	}{
		"fewer rows than the count": {[3]string{"[" + row + "]", "2", "[]"}, forge.ErrUnavailable},
		"a row that did not load":   {[3]string{"[null]", "1", "[]"}, forge.ErrInvalid},
		"a row twice":               {[3]string{"[" + row + "," + row + "]", "2", "[]"}, forge.ErrInvalid},
		"no label":                  {[3]string{"[" + eventRow("11", "label", "1", "") + "]", "1", "[]"}, forge.ErrInvalid},
		"an unknown body":           {[3]string{"[" + eventRow("11", "label", "2", "5") + "]", "1", "[]"}, forge.ErrInvalid},
		"no user":                   {[3]string{`[{"id":11,"type":"comment","body":""}]`, "1", "[]"}, forge.ErrInvalid},
		"no text":                   {[3]string{`[{"id":11,"type":"comment","user":{"id":4}}]`, "1", "[]"}, forge.ErrInvalid},
		"no labels":                 {[3]string{"[]", "0", "null"}, forge.ErrInvalid},
		"null with nonzero count":   {[3]string{"null", "1", "[]"}, forge.ErrInvalid},
	} {
		_, err := read(bad.args[0], bad.args[1], bad.args[2])
		t.Run(name, func(t *testing.T) { check(t, err, bad.wantErr) })
	}

	// Multi-page timeline (55 rows across 2 pages) and oversized page (ErrTooLarge).
	t.Run("paginated", func(t *testing.T) {
		var all []string
		for i := 1; i <= 55; i++ {
			id := strconv.Itoa(i)
			if i == 54 {
				all = append(all, eventRow(id, "label", "1", "5"))
				continue
			}
			all = append(all, eventRow(id, "comment", "c"+id, ""))
		}
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			switch strings.TrimPrefix(r.URL.Path, "/sub/api/v1/repos/o/r/") {
			case "labels":
				w.Header().Set("X-Total-Count", "1")
				io.WriteString(w, "["+labelRow("5", "hold", false)+"]")
			case "issues/7/labels":
				io.WriteString(w, "["+labelRow("5", "hold", false)+"]")
			case "issues/7/timeline":
				q := r.URL.Query()
				page, _ := strconv.Atoi(q.Get("page"))
				w.Header().Set("X-Total-Count", strconv.Itoa(len(all)))
				from := (page - 1) * pageSize
				if from >= len(all) {
					io.WriteString(w, "[]")
					return
				}
				end := min(from+pageSize, len(all))
				io.WriteString(w, "["+strings.Join(all[from:end], ",")+"]")
			}
		})
		got, err := c.History(t.Context(), "o/r", 7, "hold")
		if err != nil || !got.Present || len(got.Events) != 1 || got.Events[0].ID != 54 || len(got.Comments) != 54 {
			t.Fatalf("paginated history: present=%v events=%+v comments=%d err=%v", got.Present, got.Events, len(got.Comments), err)
		}
	})
	t.Run("oversized_page", func(t *testing.T) {
		_, err := read("[]"+strings.Repeat(" ", maxBody-1), "1", "[]")
		check(t, err, forge.ErrTooLarge)
		check(t, err, forge.ErrInvalid)
	})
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
