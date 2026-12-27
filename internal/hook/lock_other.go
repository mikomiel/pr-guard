//go:build !unix

package hook

import (
	"errors"
	"os"
)

func lock(*os.Root, func()) (func(), error) { return nil, errors.ErrUnsupported }
