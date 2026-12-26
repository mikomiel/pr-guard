package github

import (
	"errors"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
)

// No checks would read as "none are there", so the answer is an error.
func TestStatusesUnread(t *testing.T) {
	entries, err := serve(t, nil).Statuses(t.Context(), repo, head)
	if !errors.Is(err, forge.ErrUnavailable) || entries != nil {
		t.Errorf("%v, %v", entries, err)
	}
}
