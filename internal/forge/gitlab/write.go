package gitlab

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mikomiel/pr-guard/internal/forge"
)

const draftPrefix = "Draft: "

var (
	quickActionRe = regexp.MustCompile(`^/[A-Za-z][A-Za-z0-9_-]*(?:[ \t\v\f]|$)`)
	draftPrefixRe = regexp.MustCompile(`(?i)^\s*(\[draft\]|\(draft\)|draft:|draft\s+-)`)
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
	transport := &http.Transport{
		DisableKeepAlives: true,
		ForceAttemptHTTP2: false,
		TLSNextProto:      map[string]func(string, *tls.Conn) http.RoundTripper{},
		Protocols:         &protocols,
		Proxy:             nil,
	}
	if rt, ok := c.http.Transport.(*http.Transport); ok && rt.TLSClientConfig != nil {
		transport.TLSClientConfig = rt.TLSClientConfig.Clone()
	}
	timeout := c.http.Timeout
	if timeout == 0 {
		timeout = requestLimit
	}
	return &Writer{client: c, token: secret, http: &http.Client{
		Transport:     transport,
		CheckRedirect: c.http.CheckRedirect,
		Timeout:       timeout,
	}}, nil
}

type mrWriteRow struct {
	IID             int64          `json:"iid"`
	Draft           *bool          `json:"draft"`
	SourceBranch    string         `json:"source_branch"`
	TargetBranch    string         `json:"target_branch"`
	SourceProjectID jsontext.Value `json:"source_project_id"`
	TargetProjectID *int64         `json:"target_project_id"`
	Title           *string        `json:"title"`
	Description     jsontext.Value `json:"description"`
	Labels          *[]string      `json:"labels"`
}

func (r mrWriteRow) body() (string, bool) {
	if len(r.Description) == 0 {
		return "", false
	}
	var desc *string
	if json.Unmarshal(r.Description, &desc) != nil {
		return "", false
	}
	if desc == nil {
		return "", true
	}
	return *desc, true
}

func (r mrWriteRow) shows(title, body string) bool {
	gotBody, ok := r.body()
	return ok && r.Title != nil && *r.Title == title && textMatches(body, gotBody)
}

func (r mrWriteRow) sourceProjectID() (int64, bool) {
	if len(r.SourceProjectID) == 0 {
		return 0, false
	}
	var id *int64
	if json.Unmarshal(r.SourceProjectID, &id) != nil || id == nil || *id <= 0 {
		return 0, false
	}
	return *id, true
}

func isTitle(title string) bool { return title != "" && len(title) <= forge.MaxTitle }

func hasQuickAction(s string) bool {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	for _, line := range strings.Split(s, "\n") {
		if quickActionRe.MatchString(strings.TrimLeft(line, "\uFEFF")) {
			return true
		}
	}
	return false
}

func normalizeText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimRight(s, " \t\n")
}

func textMatches(want, got string) bool {
	return normalizeText(want) == normalizeText(got)
}

func (w *Writer) readMR(ctx context.Context, what, repo string, number int64) (int64, mrWriteRow, error) {
	pid, err := w.client.projectID(ctx, repo)
	if err != nil {
		return 0, mrWriteRow{}, err
	}
	var mr mrWriteRow
	if _, err := w.client.get(ctx, what, w.client.apiURL("projects", repo, "merge_requests", strconv.FormatInt(number, 10)), "", &mr); err != nil {
		return 0, mrWriteRow{}, err
	}
	if mr.IID != number || mr.TargetProjectID == nil || *mr.TargetProjectID != pid {
		return 0, mrWriteRow{}, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	return pid, mr, nil
}

// CreatePull opens a merge request. See forge.Writer for the returned number.
func (w *Writer) CreatePull(ctx context.Context, repo string, pull forge.NewPull) (int64, error) {
	const what = "create pull request"
	if CheckRepository(repo) != nil || pull.Head == "" || pull.Base == "" || !isTitle(pull.Title) {
		return 0, errors.New(what + ": bad repository name, branch or title")
	}
	if hasQuickAction(pull.Body) {
		return 0, fmt.Errorf("%s: quick actions are not permitted: %w", what, forge.ErrRefused)
	}
	pid, err := w.client.projectID(ctx, repo)
	if err != nil {
		return 0, err
	}
	in := map[string]string{
		"source_branch": pull.Head,
		"target_branch": pull.Base,
		"title":         pull.Title,
		"description":   pull.Body,
	}
	var created struct {
		IID *int64 `json:"iid"`
	}
	if err := w.send(ctx, what, http.MethodPost, w.client.apiURL("projects", repo, "merge_requests"), in, &created, http.StatusCreated); err != nil {
		return 0, err
	}
	if created.IID == nil || *created.IID <= 0 {
		return 0, unknown(ctx, what)
	}
	var got mrWriteRow
	_, err = w.client.get(ctx, what, w.client.apiURL("projects", repo, "merge_requests", strconv.FormatInt(*created.IID, 10)), "", &got)
	srcID, srcOK := got.sourceProjectID()
	if err != nil || got.IID != *created.IID || !srcOK || srcID != pid ||
		got.TargetProjectID == nil || *got.TargetProjectID != pid ||
		got.SourceBranch != pull.Head || got.TargetBranch != pull.Base || !got.shows(pull.Title, pull.Body) {
		return *created.IID, unknown(ctx, what)
	}
	return *created.IID, nil
}

// EditPull sets the title and description; an empty title keeps the current title.
// It preserves the merge request's current draft state in both directions.
func (w *Writer) EditPull(ctx context.Context, repo string, number int64, title, body string) error {
	const what = "edit pull request"
	if CheckRepository(repo) != nil || number <= 0 || title != "" && !isTitle(title) {
		return errors.New(what + ": bad repository name, number or title")
	}
	if hasQuickAction(body) {
		return fmt.Errorf("%s: quick actions are not permitted: %w", what, forge.ErrRefused)
	}
	pid, cur, err := w.readMR(ctx, what, repo, number)
	if err != nil {
		return err
	}
	if cur.Draft == nil || cur.Title == nil {
		return fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	in := map[string]string{"description": body}
	wantTitle := *cur.Title
	if title != "" {
		if *cur.Draft {
			if !draftPrefixRe.MatchString(title) {
				title = draftPrefix + title
			}
			if len(title) > forge.MaxTitle {
				return fmt.Errorf("%s: title exceeds %d bytes with draft prefix: %w", what, forge.MaxTitle, forge.ErrRefused)
			}
		} else if draftPrefixRe.MatchString(title) {
			return fmt.Errorf("%s: draft prefix is not permitted on a non-draft merge request: %w", what, forge.ErrRefused)
		}
		in["title"] = title
		wantTitle = title
	}
	mrURL := w.client.apiURL("projects", repo, "merge_requests", strconv.FormatInt(number, 10))
	if err := w.send(ctx, what, http.MethodPut, mrURL, in, nil, http.StatusOK); err != nil {
		return err
	}
	var got mrWriteRow
	if _, err := w.client.get(ctx, what, mrURL, "", &got); err != nil ||
		got.IID != number || got.TargetProjectID == nil || *got.TargetProjectID != pid ||
		got.Draft == nil || *got.Draft != *cur.Draft || !got.shows(wantTitle, body) {
		return unknown(ctx, what)
	}
	return nil
}

func (w *Writer) editLabel(ctx context.Context, what, repo string, number int64, name string, add bool) error {
	if CheckRepository(repo) != nil || number <= 0 || name == "" {
		return errors.New(what + ": bad repository name, number or label")
	}
	pid, _, err := w.readMR(ctx, what, repo, number)
	if err != nil {
		return err
	}
	if !usableLabel(name) {
		return fmt.Errorf("%s: label name cannot be toggled safely: %w", what, forge.ErrRefused)
	}
	found, err := w.client.repoLabel(ctx, what, repo, name)
	if err != nil {
		return err
	}
	key := "remove_labels"
	if add {
		key = "add_labels"
	}
	mrURL := w.client.apiURL("projects", repo, "merge_requests", strconv.FormatInt(number, 10))
	if err := w.send(ctx, what, http.MethodPut, mrURL, map[string]string{key: *found.Name}, nil, http.StatusOK); err != nil {
		return err
	}
	var got mrWriteRow
	if _, err := w.client.get(ctx, what, mrURL, "", &got); err != nil ||
		got.IID != number || got.TargetProjectID == nil || *got.TargetProjectID != pid ||
		got.Labels == nil || slices.Contains(*got.Labels, *found.Name) != add {
		return unknown(ctx, what)
	}
	return nil
}

// AddLabel adds one project or ancestor-group label to a merge request.
func (w *Writer) AddLabel(ctx context.Context, repo string, number int64, name string) error {
	return w.editLabel(ctx, "add label", repo, number, name, true)
}

// RemoveLabel removes one project or ancestor-group label from a merge request.
func (w *Writer) RemoveLabel(ctx context.Context, repo string, number int64, name string) error {
	return w.editLabel(ctx, "remove label", repo, number, name, false)
}

// Comment adds one non-system note to a merge request.
func (w *Writer) Comment(ctx context.Context, repo string, number int64, body string) error {
	const what = "add comment"
	if CheckRepository(repo) != nil || number <= 0 || body == "" {
		return errors.New(what + ": bad repository name, number or comment")
	}
	if _, _, err := w.readMR(ctx, what, repo, number); err != nil {
		return err
	}
	if hasQuickAction(body) {
		return fmt.Errorf("%s: quick actions are not permitted: %w", what, forge.ErrRefused)
	}
	var created, got historyNoteRow
	mrNum := strconv.FormatInt(number, 10)
	// Require 201 strictly; 202 indicates GitLab ran quick actions instead of only storing the note.
	if err := w.send(ctx, what, http.MethodPost, w.client.apiURL("projects", repo, "merge_requests", mrNum, "notes"), map[string]string{"body": body}, &created, http.StatusCreated); err != nil {
		return err
	}
	if created.ID <= 0 {
		return unknown(ctx, what)
	}
	noteURL := w.client.apiURL("projects", repo, "merge_requests", mrNum, "notes", strconv.FormatInt(created.ID, 10))
	if _, err := w.client.get(ctx, what, noteURL, "", &got); err != nil ||
		got.ID != created.ID || got.System == nil || *got.System ||
		got.Body == nil || !textMatches(body, *got.Body) {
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

// send performs one write request. Only status want counts as success.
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
	req.Header.Set("PRIVATE-TOKEN", w.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "pr-guard")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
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
		case code == http.StatusUnauthorized:
			class = forge.ErrUnauthorized
		case code == http.StatusForbidden:
			if resp.Header.Get("Retry-After") != "" {
				class = forge.ErrRateLimited
			} else {
				class = forge.ErrNotPermitted
			}
		case code == http.StatusTooManyRequests:
			class = forge.ErrRateLimited
		case code >= 400 && code < 500 && code != http.StatusRequestTimeout:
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
