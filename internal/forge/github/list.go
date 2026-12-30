package github

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"strconv"

	"github.com/mikomiel/pr-guard/internal/forge"
)

// readList reads all pages of a list that GitHub wraps with its total. The lists
// are not in a fixed order, so a list that moved during the read (another total,
// a row twice, an early end) is read again from the start. commit is not empty
// if the reply names its commit.
func readList[T any](ctx context.Context, c *Client, what string, target *url.URL, query url.Values, key, commit string, id func(T) int64) ([]T, error) {
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
next:
	for range maxReads {
		var all []T
		var total int64
		seen := map[int64]bool{}
		for n := 1; ; n++ {
			query.Set("per_page", strconv.Itoa(pageSize))
			query.Set("page", strconv.Itoa(n))
			var reply map[string]jsontext.Value
			if _, err := c.get(ctx, what, target, query.Encode(), &reply); err != nil {
				return nil, err
			}
			var count *int64
			var rows *[]T
			var sha string
			if json.Unmarshal(reply["total_count"], &count) != nil || count == nil || *count < 0 ||
				json.Unmarshal(reply[key], &rows) != nil || rows == nil ||
				commit != "" && (json.Unmarshal(reply["sha"], &sha) != nil || sha != commit) {
				return nil, invalid
			}
			if *count > maxRows {
				return nil, fmt.Errorf("read %s: %w", what, forge.ErrTooLarge)
			}
			if n > 1 && *count != total {
				continue next
			}
			total = *count
			for _, row := range *rows {
				switch i := id(row); {
				case i <= 0:
					return nil, invalid
				case seen[i]:
					continue next
				default:
					seen[i] = true
				}
				all = append(all, row)
			}
			switch {
			case int64(len(all)) == total:
				return all, nil
			case len(*rows) == 0 || int64(len(all)) > total:
				continue next
			}
		}
	}
	return nil, fmt.Errorf("read %s: the list kept changing: %w", what, forge.ErrUnavailable)
}
