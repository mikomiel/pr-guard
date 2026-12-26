//go:build !unix

package hook

import "errors"

func lock(string, func()) (func(), error) { return nil, errors.ErrUnsupported }
