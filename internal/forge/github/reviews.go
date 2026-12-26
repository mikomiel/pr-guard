package github

import (
	"context"
	"fmt"

	"github.com/mikomiel/pr-guard/internal/forge"
)

// Reviews cannot read the reviews yet. An empty list would say that there are none.
func (c *Client) Reviews(context.Context, string, int64) ([]forge.Review, error) {
	return nil, fmt.Errorf("read reviews: pr-guard cannot read reviews of GitHub yet: %w", forge.ErrUnavailable)
}
