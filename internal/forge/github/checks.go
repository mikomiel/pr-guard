package github

import (
	"context"
	"fmt"

	"github.com/mikomiel/pr-guard/internal/forge"
)

// Statuses cannot read the checks yet. An empty list would say that there are none.
func (c *Client) Statuses(context.Context, string, string) ([]forge.Status, error) {
	return nil, fmt.Errorf("read statuses: pr-guard cannot read checks of GitHub yet: %w", forge.ErrUnavailable)
}
