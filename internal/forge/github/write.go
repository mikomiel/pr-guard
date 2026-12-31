package github

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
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

// Writer is a forge.Writer using its own token for writes and Client for reads.
type Writer struct {
	client *Client
	token  string
	http   *http.Client
}

var _ forge.Writer = (*Writer)(nil)

// NewWriter validates the client and write token without sending a request.
func NewWriter(c *Client, secret string) (*Writer, error) {
	if c == nil {
		return nil, errors.New("the forge client is nil")
	}
	if !token.MatchString(secret) {
		return nil, errors.New("the forge write token is empty or has a character that is not permitted")
	}
	if secret == c.token {
		return nil, errors.New("the forge write token is the same as the read token")
	}
	// HTTP/1.1 without keep-alives avoids net/http retries on reused or HTTP/2 connections.
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &Writer{client: c, token: secret, http: &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true, Protocols: &protocols, Proxy: nil},
		CheckRedirect: c.http.CheckRedirect,
		Timeout:       requestLimit,
	}}, nil
}

type pullReply struct {
	Number *int64         `json:"number"`
	Title  *string        `json:"title"`
	Body   jsontext.Value `json:"body"` // GitHub returns null for an empty body.
	Head   struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

func (p pullReply) shows(title, body string) bool {
	var got *string
	return p.Title != nil && *p.Title == title && len(p.Body) > 0 && json.Unmarshal(p.Body, &got) == nil &&
		(got == nil && body == "" || got != nil && *got == body)
}

func (w *Writer) confirmPull(ctx context.Context, what, repo string, number int64, title, body, head, base string) error {
	var got pullReply
	_, err := w.client.getWith(ctx, what, w.client.path(repo, "pulls", strconv.FormatInt(number, 10)), "", &got, func(http.Header) bool { return false })
	if title == "" && got.Title != nil {
		title = *got.Title
	}
	if err != nil || got.Number == nil || *got.Number != number || !got.shows(title, body) ||
		!strings.EqualFold(got.Base.Repo.FullName, repo) || head != "" && (got.Head.Ref != head || got.Base.Ref != base) {
		return unknown(ctx, what)
	}
	return nil
}

// CreatePull opens a pull request. See forge.Writer for the returned number.
func (w *Writer) CreatePull(ctx context.Context, repo string, pull forge.NewPull) (int64, error) {
	const what = "create pull request"
	if CheckRepository(repo) != nil || pull.Head == "" || strings.Contains(pull.Head, ":") || pull.Base == "" || pull.Title == "" || len(pull.Title) > forge.MaxTitle {
		return 0, errors.New(what + ": bad repository name, branch or title")
	}
	var created pullReply
	in := map[string]string{"head": pull.Head, "base": pull.Base, "title": pull.Title, "body": pull.Body}
	if err := w.send(ctx, what, http.MethodPost, w.client.path(repo, "pulls"), in, &created, http.StatusCreated); err != nil {
		return 0, err
	}
	if created.Number == nil || *created.Number <= 0 {
		return 0, unknown(ctx, what)
	}
	if err := w.confirmPull(ctx, what, repo, *created.Number, pull.Title, pull.Body, pull.Head, pull.Base); err != nil {
		return *created.Number, err
	}
	return *created.Number, nil
}

// EditPull sets the title and description; an empty title keeps the current title.
func (w *Writer) EditPull(ctx context.Context, repo string, number int64, title, body string) error {
	const what = "edit pull request"
	if CheckRepository(repo) != nil || number <= 0 || len(title) > forge.MaxTitle {
		return errors.New(what + ": bad repository name, number or title")
	}
	in := map[string]string{"body": body}
	if title != "" {
		in["title"] = title
	}
	if err := w.send(ctx, what, http.MethodPatch, w.client.path(repo, "pulls", strconv.FormatInt(number, 10)), in, nil, http.StatusOK); err != nil {
		return err
	}
	return w.confirmPull(ctx, what, repo, number, title, body, "", "")
}

type ghLabel struct {
	ID   int64   `json:"id"`
	Name *string `json:"name"`
}

func (c *Client) repoLabel(ctx context.Context, what, repo, name string) (ghLabel, error) {
	all, err := readPages(ctx, c, what, c.path(repo, "labels"), url.Values{}, func(l ghLabel) int64 { return l.ID })
	if err != nil {
		return ghLabel{}, err
	}
	var matches []ghLabel
	for _, l := range all {
		if l.Name == nil {
			return ghLabel{}, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
		}
		if *l.Name == name {
			matches = append(matches, l)
		}
	}
	if len(matches) == 0 {
		return ghLabel{}, fmt.Errorf("%s: %w", what, forge.MissingLabel{Name: name})
	}
	if len(matches) > 1 {
		return ghLabel{}, fmt.Errorf("%s: more than one label has this name: %w", what, forge.ErrRefused)
	}
	return matches[0], nil
}

func (w *Writer) checkPull(ctx context.Context, what, repo string, number int64, text string) (string, error) {
	if CheckRepository(repo) != nil || number <= 0 || text == "" {
		return "", errors.New(what + ": bad repository name, number or argument")
	}
	n := strconv.FormatInt(number, 10)
	_, err := w.client.getWith(ctx, what, w.client.path(repo, "pulls", n), "", &pullReply{}, func(http.Header) bool { return false })
	return n, err
}

func removable(name string) bool {
	return !strings.ContainsAny(name, "%/") && name != "." && name != ".."
}

func (w *Writer) editLabel(ctx context.Context, what, repo string, number int64, name string, add bool) error {
	n, err := w.checkPull(ctx, what, repo, number, name)
	if err != nil {
		return err
	}
	found, err := w.client.repoLabel(ctx, what, repo, name)
	if err != nil {
		return err
	}
	target := w.client.path(repo, "issues", n, "labels")
	if add {
		err = w.send(ctx, what, http.MethodPost, target, map[string][]string{"labels": {name}}, nil, http.StatusOK)
	} else if !removable(name) {
		err = fmt.Errorf("%s: the name cannot be part of a path: %w", what, forge.ErrRefused)
	} else {
		err = w.send(ctx, what, http.MethodDelete, target.JoinPath(url.PathEscape(name)), nil, nil, http.StatusOK, http.StatusNoContent)
	}
	if err != nil {
		return err
	}
	rows, err := readPages(ctx, w.client, what, target, url.Values{}, func(l ghLabel) int64 { return l.ID })
	if err != nil || slices.ContainsFunc(rows, func(l ghLabel) bool { return l.Name == nil }) ||
		slices.ContainsFunc(rows, func(l ghLabel) bool {
			return add && l.ID == found.ID && *l.Name == *found.Name || !add && (l.ID == found.ID || *l.Name == *found.Name)
		}) != add {
		return unknown(ctx, what)
	}
	return nil
}

// AddLabel adds one label of the repository.
func (w *Writer) AddLabel(ctx context.Context, repo string, number int64, name string) error {
	return w.editLabel(ctx, "add label", repo, number, name, true)
}

// RemoveLabel removes one label of the repository.
func (w *Writer) RemoveLabel(ctx context.Context, repo string, number int64, name string) error {
	return w.editLabel(ctx, "remove label", repo, number, name, false)
}

// Comment adds one comment to a pull request.
func (w *Writer) Comment(ctx context.Context, repo string, number int64, body string) error {
	const what = "add comment"
	n, err := w.checkPull(ctx, what, repo, number, body)
	if err != nil {
		return err
	}
	var created, got struct {
		ID   int64   `json:"id"`
		Body *string `json:"body"`
	}
	if err := w.send(ctx, what, http.MethodPost, w.client.path(repo, "issues", n, "comments"), map[string]string{"body": body}, &created, http.StatusCreated); err != nil {
		return err
	}
	if created.ID <= 0 {
		return unknown(ctx, what)
	}
	if _, err := w.client.get(ctx, what, w.client.path(repo, "issues", "comments", strconv.FormatInt(created.ID, 10)), "", &got); err != nil ||
		got.ID != created.ID || got.Body == nil || *got.Body != body {
		return unknown(ctx, what)
	}
	return nil
}

// unknown never wraps a read error, keeping the outcome distinct from a definite failure.
func unknown(ctx context.Context, what string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w: %w", what, forge.ErrUnknown, err)
	}
	return fmt.Errorf("%s: %w", what, forge.ErrUnknown)
}

// send performs one write request and clears the client ETag cache before sending.
func (w *Writer) send(ctx context.Context, what, method string, target *url.URL, in, out any, wantCodes ...int) error {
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
	req.Header.Set("Authorization", "Bearer "+w.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "pr-guard")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w.client.cache.clear()
	resp, err := w.http.Do(req)
	if err != nil {
		return unknown(ctx, what)
	}
	defer resp.Body.Close()
	if code := resp.StatusCode; !slices.Contains(wantCodes, code) {
		switch {
		case code == http.StatusNotFound:
			return fmt.Errorf("%s: HTTP %d: %w", what, code, forge.ErrNotFound)
		case code == http.StatusForbidden && rateLimited(resp.Header):
			return fmt.Errorf("%s: HTTP %d: %w", what, code, forge.ErrRateLimited)
		case code == http.StatusUnauthorized || code == http.StatusForbidden:
			return fmt.Errorf("%s: HTTP %d: %w", what, code, forge.ErrNotPermitted)
		case code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests:
			return fmt.Errorf("%s: HTTP %d: %w", what, code, forge.ErrRefused)
		}
		return unknown(ctx, what)
	}
	if out != nil {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		if err != nil || len(raw) > maxBody || json.Unmarshal(raw, out) != nil {
			return unknown(ctx, what)
		}
	}
	return nil
}
