package forgejo

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgetest"
)

func TestSuite(t *testing.T) {
	forgetest.TestReader(t, suiteReader)
	forgetest.TestWriter(t, suiteWriter)
}

// states is how Forgejo says each conclusion.
var states = map[string][2]string{
	contract.ConclusionPending:  {"pending", ""},
	contract.ConclusionSuccess:  {"success", ""},
	contract.ConclusionFailure:  {"failure", ""},
	contract.ConclusionCanceled: {"failure", canceledText},
	contract.ConclusionSkipped:  {"skipped", ""},
}

func suiteReader(t *testing.T, c forgetest.Case) (forge.Reader, forgetest.Server) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c.Stall != nil {
			c.Stall()
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		fault := c.Fault
		if page > 1 && fault == forgetest.FailedPage {
			fault = forgetest.ServerError
		}
		code := map[forgetest.Fault]int{forgetest.Missing: 404, forgetest.Denied: 403, forgetest.ServerError: 500}[fault]
		switch {
		case code != 0:
			w.WriteHeader(code)
			io.WriteString(w, forgetest.Text)
		case fault == forgetest.LostRequest:
			panic(http.ErrAbortHandler)
		case fault == forgetest.Redirect:
			http.Redirect(w, r, c.Redirect, http.StatusTemporaryRedirect)
		case fault == forgetest.NoData:
			w.Header().Set("X-Total-Count", "0")
			io.WriteString(w, "null")
		case r.URL.Path == "/api/v1/repos/o/r/pulls/7":
			io.WriteString(w, `{"number":7,"state":"open","merged":false,"draft":true,"head":{"sha":"`+forgetest.Commit+`"},"base":{"ref":"main"}}`)
		case r.URL.Path != "/api/v1/repos/o/r/statuses/"+forgetest.Commit:
			w.WriteHeader(http.StatusNotFound)
		default:
			total, from := len(c.Entries), 2*(page-1)
			switch {
			case page > 1 && fault == forgetest.MissingPage:
				from = total
			case page > 1 && fault == forgetest.RepeatedPage:
				from = 0
			case page > 1 && fault == forgetest.MovingTotal:
				total = min(2*page, total)
			}
			var list []string
			for i := from; i < min(from+2, len(c.Entries)); i++ {
				e, _ := json.Marshal(c.Entries[i].Name)
				state := states[c.Entries[i].Conclusion]
				list = append(list, fmt.Sprintf(`{"id":%d,"context":%s,"status":"%s","description":"%s","target_url":"","creator":null}`,
					i+1, e, state[0], state[1]))
			}
			w.Header().Set("X-Total-Count", strconv.Itoa(total))
			io.WriteString(w, "["+strings.Join(list, ",")+"]")
		}
	}))
	t.Cleanup(server.Close)
	client, err := New(server.URL, forgetest.ReadToken)
	if err != nil {
		t.Fatal(err)
	}
	return client, forgetest.Server{Address: server.URL}
}

func suiteWriter(t *testing.T, c forgetest.Case) (forge.Writer, forgetest.Server) {
	_, f := newWriter(t)
	names := []string{forgetest.KeepLabel, forgetest.OldLabel, forgetest.NewLabel, forgetest.LateLabel} // the ID is the index + 1
	on := []int{1, 2}
	set := func() string {
		rows := make([]string, len(on))
		for i, id := range on {
			rows[i] = labelRow(strconv.Itoa(id), names[id-1], false)
		}
		return "[" + strings.Join(rows, ",") + "]"
	}
	f.set = set()
	if c.Fault != forgetest.Unreadable {
		f.change = func(method, path string, body []byte) {
			if !strings.HasPrefix(path, "issues/7/labels") {
				return
			}
			on = append(on, 4) // another client adds LateLabel
			if method == http.MethodDelete {
				name, one := strings.CutPrefix(path, "issues/7/labels/")
				on = slices.DeleteFunc(on, func(id int) bool { return !one || names[id-1] == name })
			} else {
				var in struct {
					Labels []int `json:"labels"`
				}
				if err := json.Unmarshal(body, &in); err != nil {
					t.Error(err)
				}
				if method == http.MethodPut {
					on = nil
				}
				on = append(on, in.Labels...)
			}
			f.set = set()
		}
	}
	client := serve(t, func(rw http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/pulls/") && !strings.HasSuffix(r.URL.Path, "/repos/o/r/pulls/7") {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/repos/o/r/labels") {
			f.serve(rw, r)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		var rows []string
		for i := 2 * (page - 1); i < min(2*page, len(names)); i++ {
			rows = append(rows, labelRow(strconv.Itoa(i+1), names[i], false))
		}
		rw.Header().Set("X-Total-Count", strconv.Itoa(len(names)))
		io.WriteString(rw, "["+strings.Join(rows, ",")+"]")
	})
	w, err := NewWriter(client, forgetest.WriteToken)
	if err != nil {
		t.Fatal(err)
	}
	switch c.Fault {
	case forgetest.Missing:
		f.status = http.StatusNotFound
	case forgetest.Denied:
		f.status = http.StatusForbidden
	case forgetest.Refused:
		f.status = http.StatusUnprocessableEntity
	case forgetest.ServerError:
		f.status = http.StatusInternalServerError
	case forgetest.Redirect:
		f.status, f.location = http.StatusTemporaryRedirect, c.Redirect
	case forgetest.LostRequest:
		f.loseRequest = true
	case forgetest.LostReply:
		f.loseReply = true
	case forgetest.Ignored:
		f.ignore = true
	case forgetest.Unreadable:
		f.after = map[string]string{}
	case forgetest.TitleOnly:
		f.after["POST pull"], f.after["PATCH"] = pullBody(forgetest.Title, "old"), pullBody(forgetest.Title, "old")
	case forgetest.BodyOnly:
		f.after["POST pull"], f.after["PATCH"] = pullBody("old", forgetest.Body), pullBody("old", forgetest.Body)
	}
	f.stall = c.Stall
	return w, forgetest.Server{Address: client.base.String(), Writes: func() int { return len(f.requests()) },
		Labels: func() []string {
			f.mu.Lock()
			defer f.mu.Unlock()
			var list []string
			for _, id := range on {
				list = append(list, names[id-1])
			}
			return list
		}}
}
