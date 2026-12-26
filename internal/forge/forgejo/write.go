package forgejo

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/mikomiel/pr-guard/internal/forge"
)

const maxTitle = 255 // Forgejo cuts a longer title.

// Writer is a forge.Writer for the server of a Client. It reads with the token
// of the Client and writes with its own.
type Writer struct {
	client *Client
	token  string
	http   *http.Client
}

var _ forge.Writer = (*Writer)(nil)

// NewWriter checks the write token. It sends no request.
func NewWriter(c *Client, secret string) (*Writer, error) {
	if !token.MatchString(secret) {
		return nil, errors.New("the forge write token is empty or has a character that is not permitted")
	}
	if secret == c.token {
		return nil, errors.New("the forge write token is the same as the read token")
	}
	// net/http can send a request again on a reused connection and on HTTP/2.
	// This transport has neither, and no proxy.
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &Writer{client: c, token: secret, http: &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true, Protocols: &protocols},
		CheckRedirect: c.http.CheckRedirect,
		Timeout:       requestLimit,
	}}, nil
}

type pullReply struct {
	Number *int64  `json:"number"`
	Title  *string `json:"title"`
	Body   *string `json:"body"`
	Head   struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// CreatePull opens a pull request. See forge.Writer for the number.
func (w *Writer) CreatePull(ctx context.Context, repo string, pull forge.NewPull) (int64, error) {
	const what = "create pull request"
	parts, err := split(repo)
	// Forgejo reads "owner:branch" as a branch of another repository.
	if err != nil || pull.Head == "" || strings.Contains(pull.Head, ":") || pull.Base == "" || !isTitle(pull.Title) {
		return 0, errors.New(what + ": bad repository name, branch or title")
	}
	path := w.client.base.JoinPath("api/v1/repos", parts[0], parts[1], "pulls")
	in := map[string]string{"head": pull.Head, "base": pull.Base, "title": pull.Title, "body": pull.Body}
	var created pullReply
	if err := w.send(ctx, what, http.MethodPost, path, in, &created, http.StatusCreated); err != nil {
		return 0, err
	}
	if created.Number == nil || *created.Number <= 0 {
		return 0, unknown(ctx, what)
	}
	var got pullReply
	_, err = w.client.get(ctx, what, path.JoinPath(strconv.FormatInt(*created.Number, 10)), &got)
	if err != nil || !got.shows(pull.Title, pull.Body) || got.Head.Ref != pull.Head || got.Base.Ref != pull.Base {
		return *created.Number, unknown(ctx, what)
	}
	return *created.Number, nil
}

// EditPull sets the title and the description of a pull request.
func (w *Writer) EditPull(ctx context.Context, repo string, number int64, title, body string) error {
	const what = "edit pull request"
	parts, err := split(repo)
	// Forgejo ignores an empty title.
	if err != nil || number <= 0 || !isTitle(title) {
		return errors.New(what + ": bad repository name, number or title")
	}
	path := w.client.base.JoinPath("api/v1/repos", parts[0], parts[1], "pulls", strconv.FormatInt(number, 10))
	in := map[string]string{"title": title, "body": body}
	if err := w.send(ctx, what, http.MethodPatch, path, in, nil, http.StatusCreated); err != nil {
		return err
	}
	var got pullReply
	if _, err := w.client.get(ctx, what, path, &got); err != nil || !got.shows(title, body) {
		return unknown(ctx, what)
	}
	return nil
}

func isTitle(title string) bool { return title != "" && len(title) <= maxTitle }

func (p pullReply) shows(title, body string) bool {
	return p.Title != nil && *p.Title == title && p.Body != nil && *p.Body == body
}

type label struct {
	ID        int64   `json:"id"`
	Name      *string `json:"name"`
	Exclusive *bool   `json:"exclusive"`
}

// AddLabel adds one label of the repository.
func (w *Writer) AddLabel(ctx context.Context, repo string, number int64, name string) error {
	const what = "add label"
	found, path, err := w.label(ctx, what, repo, number, name)
	if err != nil {
		return err
	}
	// Forgejo removes the other labels of the scope of such a label.
	if *found.Exclusive && strings.Contains(name, "/") {
		return fmt.Errorf("%s: an exclusive label would remove other labels: %w", what, forge.ErrRefused)
	}
	in := map[string][]int64{"labels": {found.ID}}
	if err := w.send(ctx, what, http.MethodPost, path, in, nil, http.StatusOK); err != nil {
		return err
	}
	return w.confirmLabel(ctx, what, path, found.ID, true)
}

// RemoveLabel removes one label of the repository.
func (w *Writer) RemoveLabel(ctx context.Context, repo string, number int64, name string) error {
	const what = "remove label"
	found, path, err := w.label(ctx, what, repo, number, name)
	if err != nil {
		return err
	}
	// Such a part would name another path, not a label.
	// Forgejo decodes a "%" twice, and so can take the name of another label.
	if strings.Contains(name, "%") || slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool { return part == "." || part == ".." }) {
		return fmt.Errorf("%s: the name cannot be part of a path: %w", what, forge.ErrRefused)
	}
	// By name: Forgejo takes an ID as the name of a label of the repository or of
	// its organization first.
	if err := w.send(ctx, what, http.MethodDelete, path.JoinPath(url.PathEscape(name)), nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	return w.confirmLabel(ctx, what, path, found.ID, false)
}

// label finds name in the labels of the repository, without those of its
// organization. It also returns the path of the labels of the pull request.
func (w *Writer) label(ctx context.Context, what, repo string, number int64, name string) (label, *url.URL, error) {
	fail := func(err error) (label, *url.URL, error) { return label{}, nil, err }
	parts, err := split(repo)
	if err != nil || number <= 0 || name == "" {
		return fail(errors.New(what + ": bad repository name, number or label"))
	}
	// The label paths are those of issues, which also serve a plain issue.
	pull := w.client.base.JoinPath("api/v1/repos", parts[0], parts[1], "pulls", strconv.FormatInt(number, 10))
	if _, err := w.client.get(ctx, what, pull, &pullReply{}); err != nil {
		return fail(err)
	}
	list := w.client.base.JoinPath("api/v1/repos", parts[0], parts[1], "labels")
	// The list is in the order of the names, so only a repeated ID shows a move.
	// A delete and an add between two pages can still hide a label, which is then
	// a missing one: nothing is written.
	unique := func() func(label) bool {
		seen := map[int64]bool{}
		return func(l label) bool {
			ok := !seen[l.ID]
			seen[l.ID] = true
			return ok
		}
	}
	all, err := readAll(what, unique, func(page int) ([]label, string, error) {
		list.RawQuery = fmt.Sprintf("page=%d&limit=%d", page, pageSize)
		var rows []label
		header, err := w.client.get(ctx, what, list, &rows)
		if err != nil {
			return nil, "", err
		}
		if slices.ContainsFunc(rows, func(l label) bool { return l.ID <= 0 || l.Name == nil || l.Exclusive == nil }) {
			return nil, "", fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
		}
		return rows, header.Get("X-Total-Count"), nil
	})
	if err != nil {
		return fail(err)
	}
	var matches []label
	for _, l := range all {
		if *l.Name == name {
			matches = append(matches, l)
		}
	}
	switch len(matches) {
	case 0:
		return fail(fmt.Errorf("%s: %w", what, forge.MissingLabel{Name: name}))
	case 1:
		path := w.client.base.JoinPath("api/v1/repos", parts[0], parts[1], "issues", strconv.FormatInt(number, 10), "labels")
		return matches[0], path, nil
	}
	return fail(fmt.Errorf("%s: more than one label has this name: %w", what, forge.ErrRefused))
}

func (w *Writer) confirmLabel(ctx context.Context, what string, path *url.URL, id int64, want bool) error {
	var rows *[]label
	if _, err := w.client.get(ctx, what, path, &rows); err != nil || rows == nil ||
		slices.ContainsFunc(*rows, func(l label) bool { return l.ID <= 0 }) ||
		slices.ContainsFunc(*rows, func(l label) bool { return l.ID == id }) != want {
		return unknown(ctx, what)
	}
	return nil
}

// unknown does not keep the error of a read: it would say that the write has a
// definite result.
func unknown(ctx context.Context, what string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w: %w", what, forge.ErrUnknown, err)
	}
	return fmt.Errorf("%s: %w", what, forge.ErrUnknown)
}

// send makes one write. Only the status want is a success. It reads the body of
// a success into out, if out is not nil.
func (w *Writer) send(ctx context.Context, what, method string, target *url.URL, in, out any, want int) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return errors.New(what + ": the text is not valid UTF-8")
		}
		body = bytes.NewReader(raw)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return fmt.Errorf("%s: %w", what, forge.ErrUnavailable)
	}
	req.Header.Set("Authorization", "token "+w.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "pr-guard")
	resp, err := w.http.Do(req)
	if err != nil { // The text of err has the address.
		return unknown(ctx, what)
	}
	defer resp.Body.Close()
	if code := resp.StatusCode; code != want {
		var class error
		switch {
		case code == http.StatusNotFound:
			class = forge.ErrNotFound
		case code == http.StatusUnauthorized || code == http.StatusForbidden:
			class = forge.ErrNotPermitted
		// Forgejo can answer an edit with 400 after it has changed the title.
		case code >= 400 && code < 500 && (code != http.StatusBadRequest || method != http.MethodPatch):
			class = forge.ErrRefused
		default:
			return unknown(ctx, what)
		}
		return fmt.Errorf("%s: HTTP %d: %w", what, code, class)
	}
	if out != nil {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		if err != nil || len(raw) > maxBody || json.Unmarshal(raw, out) != nil {
			return unknown(ctx, what)
		}
	}
	return nil
}
