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
				if page > 1 {
					// Return page-local 0 for empty trailing page, except when count
					// represents a mismatched total (> len(page1)).
					if count == "2" {
						w.Header().Set("X-Total-Count", count)
					} else {
						w.Header().Set("X-Total-Count", "0")
					}
					io.WriteString(w, "[]")
					return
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

	// Page-local, small-server-limit, and global pagination, plus deletion shift
	// detection and size limits.
	makeTimeline := func(n int, labelID int) []string {
		var out []string
		for i := 1; i <= n; i++ {
			id := strconv.Itoa(i)
			if i == labelID {
				out = append(out, eventRow(id, "label", "1", "5"))
				continue
			}
			out = append(out, eventRow(id, "comment", "c"+id, ""))
		}
		return out
	}
	serveTimeline := func(t *testing.T, fn func(page int, w http.ResponseWriter)) *Client {
		t.Helper()
		return serve(t, func(w http.ResponseWriter, r *http.Request) {
			switch strings.TrimPrefix(r.URL.Path, "/sub/api/v1/repos/o/r/") {
			case "labels":
				w.Header().Set("X-Total-Count", "1")
				io.WriteString(w, "["+labelRow("5", "hold", false)+"]")
			case "issues/7/labels":
				io.WriteString(w, "["+labelRow("5", "hold", false)+"]")
			case "issues/7/timeline":
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				fn(page, w)
			}
		})
	}
	writeSlice := func(w http.ResponseWriter, all []string, page, size int, global bool) {
		from := (page - 1) * size
		if from >= len(all) {
			if global {
				w.Header().Set("X-Total-Count", strconv.Itoa(len(all)))
			} else {
				w.Header().Set("X-Total-Count", "0")
			}
			io.WriteString(w, "[]")
			return
		}
		part := all[from:min(from+size, len(all))]
		if global {
			w.Header().Set("X-Total-Count", strconv.Itoa(len(all)))
		} else {
			w.Header().Set("X-Total-Count", strconv.Itoa(len(part)))
		}
		io.WriteString(w, "["+strings.Join(part, ",")+"]")
	}
	t.Run("paginated_page_local", func(t *testing.T) {
		all := makeTimeline(55, 54)
		c := serveTimeline(t, func(page int, w http.ResponseWriter) {
			writeSlice(w, all, page, pageSize, false)
		})
		got, err := c.History(t.Context(), "o/r", 7, "hold")
		if err != nil || !got.Present || len(got.Events) != 1 || got.Events[0].ID != 54 || len(got.Comments) != 54 {
			t.Fatalf("page-local history: present=%v events=%+v comments=%d err=%v", got.Present, got.Events, len(got.Comments), err)
		}
	})
	t.Run("paginated_small_server_limit", func(t *testing.T) {
		all := makeTimeline(55, 54)
		c := serveTimeline(t, func(page int, w http.ResponseWriter) {
			writeSlice(w, all, page, 30, false)
		})
		got, err := c.History(t.Context(), "o/r", 7, "hold")
		if err != nil || !got.Present || len(got.Events) != 1 || got.Events[0].ID != 54 || len(got.Comments) != 54 {
			t.Fatalf("small-limit history: present=%v events=%+v comments=%d err=%v", got.Present, got.Events, len(got.Comments), err)
		}
	})
	t.Run("paginated_global_count", func(t *testing.T) {
		all := makeTimeline(55, 54)
		c := serveTimeline(t, func(page int, w http.ResponseWriter) {
			writeSlice(w, all, page, pageSize, true)
		})
		got, err := c.History(t.Context(), "o/r", 7, "hold")
		if err != nil || !got.Present || len(got.Events) != 1 || got.Events[0].ID != 54 || len(got.Comments) != 54 {
			t.Fatalf("global history: present=%v events=%+v comments=%d err=%v", got.Present, got.Events, len(got.Comments), err)
		}
	})
	// Boundary 51-entry case: comment #5 is deleted between page 1 and page 2,
	// shifting label event #51 onto page 1 (now 50 entries total) and leaving
	// page 2 empty. Re-reading page 1 catches the shift and retries cleanly.
	t.Run("deletion_shift_detected", func(t *testing.T) {
		beforeDel := makeTimeline(51, 51)
		afterDel := append(append([]string{}, beforeDel[:4]...), beforeDel[5:]...)
		calls := 0
		c := serveTimeline(t, func(page int, w http.ResponseWriter) {
			calls++
			src := afterDel
			if calls == 1 {
				src = beforeDel
			}
			writeSlice(w, src, page, pageSize, false)
		})
		got, err := c.History(t.Context(), "o/r", 7, "hold")
		if err != nil || !got.Present || len(got.Events) != 1 || got.Events[0].ID != 51 || len(got.Comments) != 49 {
			t.Fatalf("deletion shift: calls=%d present=%v events=%+v comments=%d err=%v", calls, got.Present, got.Events, len(got.Comments), err)
		}
	})
	t.Run("oversized_page", func(t *testing.T) {
		_, err := read("[]"+strings.Repeat(" ", maxBody-1), "1", "[]")
		check(t, err, forge.ErrTooLarge)
		check(t, err, forge.ErrInvalid)
	})
	t.Run("over_max_rows", func(t *testing.T) {
		_, err := read("[]", strconv.Itoa(maxRows+1), "[]")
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
