package gitlab

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	glProjectPath = "/api/v4/projects/group%2Fsubgroup%2Fproject"
	glLabelsPath  = glProjectPath + "/labels"
	glMRPath      = glProjectPath + "/merge_requests/7"
	glEventsPath  = glMRPath + "/resource_label_events"
	glNotesPath   = glMRPath + "/notes"
	glProjectJSON = `{"id":42,"path_with_namespace":"group/subgroup/project"}`
)

func glLabelJSON(id int, name string) string { return fmt.Sprintf(`{"id":%d,"name":%q}`, id, name) }
func glMRJSON(iid, pid int, labels string) string {
	return fmt.Sprintf(`{"iid":%d,"target_project_id":%d,"labels":%s}`, iid, pid, labels)
}
func glEventJSON(id int, action, label, user string) string {
	return fmt.Sprintf(`{"id":%d,"action":%q,"label":%s,"user":%s}`, id, action, label, user)
}
func glNoteJSON(id int, body string, system bool, author string) string {
	return fmt.Sprintf(`{"id":%d,"body":%q,"system":%t,"author":%s}`, id, body, system, author)
}
func histMap(labels, mr, events, notes pageReply) map[string][]pageReply {
	return map[string][]pageReply{
		glProjectPath: {{body: glProjectJSON}},
		glLabelsPath:  {labels},
		glMRPath:      {mr},
		glEventsPath:  {events},
		glNotesPath:   {notes},
	}
}

func serveHistory(t *testing.T, answers map[string][]pageReply) (*Client, *[]string) {
	t.Helper()
	var mu sync.Mutex
	used := map[string]int{}
	var order []string
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("PRIVATE-TOKEN") != secret ||
			r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "pr-guard" {
			t.Errorf("bad request %s %s %v", r.Method, r.URL.Path, r.Header)
		}
		path := r.URL.EscapedPath()
		mu.Lock()
		order = append(order, strings.TrimPrefix(path, glProjectPath))
		list := answers[path]
		idx := used[path]
		used[path]++
		mu.Unlock()
		if len(list) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		q := r.URL.Query()
		switch path {
		case glLabelsPath:
			if q.Get("include_ancestor_groups") != "true" || q.Get("per_page") != strconv.Itoa(pageSize) {
				t.Errorf("labels query = %q", r.URL.RawQuery)
			}
		case glEventsPath:
			if q.Get("per_page") != strconv.Itoa(pageSize) {
				t.Errorf("events query = %q", r.URL.RawQuery)
			}
		case glNotesPath:
			if q.Get("order_by") != "created_at" || q.Get("sort") != "asc" || q.Get("per_page") != strconv.Itoa(pageSize) {
				t.Errorf("notes query = %q", r.URL.RawQuery)
			}
		}
		rep := list[min(idx, len(list)-1)]
		for k, v := range rep.header {
			w.Header().Set(k, v)
		}
		if rep.code != 0 {
			w.WriteHeader(rep.code)
		}
		fmt.Fprint(w, rep.body)
	})
	return c, &order
}

func TestHistory(t *testing.T) {
	labels := "[" + glLabelJSON(5, "hold") + "," + glLabelJSON(6, "other") + "]"
	events := "[" + strings.Join([]string{
		glEventJSON(14, "remove", glLabelJSON(5, "hold"), `{"id":9}`),
		glEventJSON(10, "add", glLabelJSON(5, "renamed"), `{"id":4}`),
		glEventJSON(11, "add", glLabelJSON(99, "hold"), `null`),
		glEventJSON(12, "add", glLabelJSON(6, "other"), `{"id":2}`),
		glEventJSON(13, "remove", `null`, `{"id":3}`),
	}, ",") + "]"
	notes := "[" + strings.Join([]string{
		glNoteJSON(22, "second", false, `null`),
		glNoteJSON(21, "added hold", true, `{"id":4}`),
		glNoteJSON(20, "first", false, `{"id":7}`),
	}, ",") + "]"
	read := func(mrLabels, evBody, noteBody string) (forge.History, []string, error) {
		c, order := serveHistory(t, histMap(
			pageReply{body: labels}, pageReply{body: glMRJSON(7, 42, mrLabels)},
			pageReply{body: evBody}, pageReply{body: noteBody},
		))
		got, err := c.History(t.Context(), repo, 7, "hold")
		return got, *order, err
	}
	want := forge.History{
		Present:  true,
		Events:   []forge.LabelEvent{{ID: 10, User: 4, Added: true}, {ID: 11, User: 0, Added: true}, {ID: 14, User: 9, Added: false}},
		Comments: []forge.Comment{{ID: 20, User: 7, Body: "first"}, {ID: 22, User: 0, Body: "second"}},
	}
	got, order, err := read(`["hold","other"]`, events, notes)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("present=true: %+v, %v", got, err)
	}
	wantOrder := []string{"", "/labels", "/merge_requests/7", "/merge_requests/7/resource_label_events", "/merge_requests/7/notes"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("order = %v, want %v", order, wantOrder)
	}
	want.Present = false
	if got, _, err := read(`["other"]`, events, notes); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("present=false: %+v, %v", got, err)
	}
	if got, _, err := read(`[]`, `[]`, `[]`); err != nil || !reflect.DeepEqual(got, forge.History{}) {
		t.Fatalf("empty: %+v, %v", got, err)
	}
	for name, unusable := range map[string]bool{"hold": false, "a,b": true, "scope::hold": true} {
		c, _ := serveHistory(t, histMap(
			pageReply{body: "[" + glLabelJSON(5, name) + "]"},
			pageReply{body: glMRJSON(7, 42, `[]`)}, pageReply{body: `[]`}, pageReply{body: `[]`},
		))
		if got, err := c.History(t.Context(), repo, 7, name); err != nil || got.Unusable != unusable {
			t.Errorf("unusable %q: %+v, %v", name, got, err)
		}
	}
}

func TestHistoryErrorsAndMalformed(t *testing.T) {
	calls := 0
	noCall := newTestClient(t, "", func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	})
	for _, tc := range []struct {
		repo   string
		number int64
		name   string
	}{{"single", 7, "hold"}, {"group//project", 7, "hold"}, {repo, 0, "hold"}, {repo, -1, "hold"}, {repo, 7, ""}} {
		if _, err := noCall.History(t.Context(), tc.repo, tc.number, tc.name); err == nil {
			t.Errorf("bad args %+v succeeded", tc)
		} else {
			assertNoLeak(t, err, secret, "group", "single")
		}
	}
	if calls != 0 {
		t.Fatalf("bad args sent %d requests", calls)
	}

	var missing forge.MissingLabel
	cMissing, _ := serveHistory(t, histMap(pageReply{body: "[" + glLabelJSON(6, "other") + "]"}, pageReply{}, pageReply{}, pageReply{}))
	if _, err := cMissing.History(t.Context(), repo, 7, "hold"); !errors.As(err, &missing) || missing.Name != "hold" {
		t.Fatalf("missing label: %v", err)
	}
	cDup, _ := serveHistory(t, histMap(pageReply{body: "[" + glLabelJSON(5, "hold") + "," + glLabelJSON(6, "hold") + "]"}, pageReply{}, pageReply{}, pageReply{}))
	if _, err := cDup.History(t.Context(), repo, 7, "hold"); !errors.Is(err, forge.ErrRefused) {
		t.Fatalf("duplicate label: %v", err)
	}

	const leak = "server-secret-body"
	okLbl := pageReply{body: "[" + glLabelJSON(5, "hold") + "]"}
	okMR := pageReply{body: glMRJSON(7, 42, `[]`)}
	okList := pageReply{body: `[]`}
	for name, tc := range map[string]struct {
		labels, mr, events, notes pageReply
		want                      error
	}{
		"mr 404":               {okLbl, pageReply{code: 404, body: leak}, okList, okList, forge.ErrNotFound},
		"mr 401":               {okLbl, pageReply{code: 401, body: leak}, okList, okList, forge.ErrUnauthorized},
		"mr 503":               {okLbl, pageReply{code: 503, body: leak}, okList, okList, forge.ErrUnavailable},
		"label missing name":   {pageReply{body: `[{"id":5}]`}, okMR, okList, okList, forge.ErrInvalid},
		"null label row":       {pageReply{body: `[null]`}, okMR, okList, okList, forge.ErrInvalid},
		"target mismatch":      {okLbl, pageReply{body: glMRJSON(7, 99, `[]`)}, okList, okList, forge.ErrInvalid},
		"iid mismatch":         {okLbl, pageReply{body: glMRJSON(8, 42, `[]`)}, okList, okList, forge.ErrInvalid},
		"missing labels":       {okLbl, pageReply{body: `{"iid":7,"target_project_id":42}`}, okList, okList, forge.ErrInvalid},
		"null labels":          {okLbl, pageReply{body: glMRJSON(7, 42, `null`)}, okList, okList, forge.ErrInvalid},
		"unknown action":       {okLbl, okMR, pageReply{body: "[" + glEventJSON(1, "rename", glLabelJSON(5, "hold"), `{"id":1}`) + "]"}, okList, forge.ErrInvalid},
		"empty action":         {okLbl, okMR, pageReply{body: "[" + glEventJSON(1, "", glLabelJSON(5, "hold"), `{"id":1}`) + "]"}, okList, forge.ErrInvalid},
		"missing label key":    {okLbl, okMR, pageReply{body: `[{"id":1,"action":"add","user":{"id":1}}]`}, okList, forge.ErrInvalid},
		"bad label json":       {okLbl, okMR, pageReply{body: "[" + glEventJSON(1, "add", `"x"`, `{"id":1}`) + "]"}, okList, forge.ErrInvalid},
		"event label no name":  {okLbl, okMR, pageReply{body: "[" + glEventJSON(1, "add", `{"id":5}`, `{"id":1}`) + "]"}, okList, forge.ErrInvalid},
		"event label zero id":  {okLbl, okMR, pageReply{body: "[" + glEventJSON(1, "add", glLabelJSON(0, "hold"), `{"id":1}`) + "]"}, okList, forge.ErrInvalid},
		"missing user key":     {okLbl, okMR, pageReply{body: `[{"id":1,"action":"add","label":{"id":5,"name":"hold"}}]`}, okList, forge.ErrInvalid},
		"user zero id":         {okLbl, okMR, pageReply{body: "[" + glEventJSON(1, "add", glLabelJSON(5, "hold"), `{"id":0}`) + "]"}, okList, forge.ErrInvalid},
		"user negative id":     {okLbl, okMR, pageReply{body: "[" + glEventJSON(1, "add", glLabelJSON(5, "hold"), `{"id":-1}`) + "]"}, okList, forge.ErrInvalid},
		"user bad json":        {okLbl, okMR, pageReply{body: "[" + glEventJSON(1, "add", glLabelJSON(5, "hold"), `"x"`) + "]"}, okList, forge.ErrInvalid},
		"note missing body":    {okLbl, okMR, okList, pageReply{body: `[{"id":1,"system":false,"author":{"id":1}}]`}, forge.ErrInvalid},
		"note missing system":  {okLbl, okMR, okList, pageReply{body: `[{"id":1,"body":"hi","author":{"id":1}}]`}, forge.ErrInvalid},
		"note missing author":  {okLbl, okMR, okList, pageReply{body: `[{"id":1,"body":"hi","system":false}]`}, forge.ErrInvalid},
		"note author zero id":  {okLbl, okMR, okList, pageReply{body: "[" + glNoteJSON(1, "hi", false, `{"id":0}`) + "]"}, forge.ErrInvalid},
		"note author bad json": {okLbl, okMR, okList, pageReply{body: "[" + glNoteJSON(1, "hi", false, `"x"`) + "]"}, forge.ErrInvalid},
		"events oversized":     {okLbl, okMR, pageReply{body: "[]" + strings.Repeat(" ", maxBody)}, okList, forge.ErrTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := serveHistory(t, histMap(tc.labels, tc.mr, tc.events, tc.notes))
			got, err := c.History(t.Context(), repo, 7, "hold")
			if !errors.Is(err, tc.want) || !reflect.DeepEqual(got, forge.History{}) {
				t.Fatalf("got (%+v, %v), want (zero, %v)", got, err, tc.want)
			}
			assertNoLeak(t, err, leak, secret, "group", "127.0.0.1")
		})
	}
}

func TestHistoryPaginationAndLimits(t *testing.T) {
	base := histMap(pageReply{body: "[" + glLabelJSON(5, "hold") + "]"}, pageReply{body: glMRJSON(7, 42, `["hold"]`)}, pageReply{}, pageReply{})
	base[glEventsPath] = []pageReply{
		{body: "[" + glEventJSON(10, "add", glLabelJSON(5, "hold"), `{"id":1}`) + "]", header: map[string]string{"X-Total": "2", "X-Next-Page": "2"}},
		{body: "[" + glEventJSON(11, "remove", glLabelJSON(5, "hold"), `{"id":2}`) + "]", header: map[string]string{"X-Total": "2"}},
	}
	base[glNotesPath] = []pageReply{
		{body: "[" + glNoteJSON(20, "one", false, `{"id":3}`) + "]", header: map[string]string{"X-Total": "2", "X-Next-Page": "2"}},
		{body: "[" + glNoteJSON(21, "two", false, `{"id":4}`) + "]", header: map[string]string{"X-Total": "2"}},
	}
	c, _ := serveHistory(t, base)
	want := forge.History{
		Present:  true,
		Events:   []forge.LabelEvent{{ID: 10, User: 1, Added: true}, {ID: 11, User: 2, Added: false}},
		Comments: []forge.Comment{{ID: 20, User: 3, Body: "one"}, {ID: 21, User: 4, Body: "two"}},
	}
	if got, err := c.History(t.Context(), repo, 7, "hold"); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("paginated: %+v, %v", got, err)
	}

	unstable := histMap(pageReply{body: "[" + glLabelJSON(5, "hold") + "]"}, pageReply{body: glMRJSON(7, 42, `["hold"]`)}, pageReply{}, pageReply{})
	unstable[glEventsPath] = []pageReply{
		{body: "[" + glEventJSON(10, "add", glLabelJSON(5, "hold"), `{"id":1}`) + "]", header: map[string]string{"X-Next-Page": "2"}},
		{body: "[" + glEventJSON(11, "remove", glLabelJSON(5, "hold"), `{"id":2}`) + "]"},
		{body: "[" + glEventJSON(10, "add", glLabelJSON(5, "hold"), `{"id":1}`) + "]", header: map[string]string{"X-Next-Page": "2"}},
		{body: "[" + glEventJSON(12, "remove", glLabelJSON(5, "hold"), `{"id":2}`) + "]"},
		{body: "[" + glEventJSON(10, "add", glLabelJSON(5, "hold"), `{"id":1}`) + "]", header: map[string]string{"X-Next-Page": "2"}},
		{body: "[" + glEventJSON(13, "remove", glLabelJSON(5, "hold"), `{"id":2}`) + "]"},
	}
	cUnstable, _ := serveHistory(t, unstable)
	if _, err := cUnstable.History(t.Context(), repo, 7, "hold"); !errors.Is(err, forge.ErrUnavailable) {
		t.Fatalf("unstable: %v", err)
	}

	cTooMany, _ := serveHistory(t, histMap(
		pageReply{body: "[" + glLabelJSON(5, "hold") + "]"},
		pageReply{body: glMRJSON(7, 42, `["hold"]`)},
		pageReply{body: `[]`, header: map[string]string{"X-Total": "10001"}},
		pageReply{body: `[]`},
	))
	if _, err := cTooMany.History(t.Context(), repo, 7, "hold"); !errors.Is(err, forge.ErrTooLarge) {
		t.Fatalf("too many rows: %v", err)
	}
}
