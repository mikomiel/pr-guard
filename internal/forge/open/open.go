// Package open makes the reader and the writer of a configured forge. No other
// package imports a driver.
package open

import (
	"fmt"

	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgejo"
)

// Reader checks its arguments. It sends no request.
func Reader(kind, address, token string) (forge.Reader, error) {
	client, err := newClient(kind, address, token)
	if err != nil {
		return nil, err // Not client: a nil pointer is not a nil Reader.
	}
	return client, nil
}

// Writer also needs the write token, which must not be the read token. It sends
// no request.
func Writer(kind, address, token, writeToken string) (forge.Writer, error) {
	client, err := newClient(kind, address, token)
	if err != nil {
		return nil, err
	}
	writer, err := forgejo.NewWriter(client, writeToken)
	if err != nil {
		return nil, err
	}
	return writer, nil
}

func newClient(kind, address, token string) (*forgejo.Client, error) {
	if err := forge.CheckKind(kind); err != nil {
		return nil, fmt.Errorf("the forge kind %w", err)
	}
	return forgejo.New(address, token)
}
