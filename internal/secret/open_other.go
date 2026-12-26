//go:build !unix

package secret

import (
	"errors"
	"io/fs"
	"os"
)

const openFlags = os.O_RDONLY

// checkPrivate refuses every file: who can read it is not known here.
func checkPrivate(fs.FileInfo) error {
	return errors.New("a token file is not supported on this system")
}
