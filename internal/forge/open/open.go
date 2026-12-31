// Package open makes the reader and the writer of a configured forge. No other
// package imports a driver.
package open

import (
	"errors"
	"fmt"

	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgejo"
	"github.com/mikomiel/pr-guard/internal/forge/github"
)

// Reader checks its arguments. It sends no request.
func Reader(kind, address, token string) (forge.Reader, error) {
	if kind == forge.GitHub {
		client, err := github.New(address, token)
		if err != nil {
			return nil, err // Not client: a nil pointer is not a nil Reader.
		}
		return client, nil
	}
	client, err := newClient(kind, address, token)
	if err != nil {
		return nil, err // Not client: a nil pointer is not a nil Reader.
	}
	return client, nil
}

// CheckRepository returns nil if name has the form of a repository name on a
// forge of this kind. Each driver has its own rule. Its error completes a
// sentence, and does not repeat name. It needs no connection.
func CheckRepository(kind, name string) error {
	switch kind {
	case forge.Forgejo:
		return forgejo.CheckRepository(name)
	case forge.GitHub:
		return github.CheckRepository(name)
	}
	return errors.New("of an unknown forge kind")
}

// Writer also needs the write token, which must not be the read token. It sends
// no request.
func Writer(kind, address, token, writeToken string) (forge.Writer, error) {
	if kind == forge.GitHub {
		client, err := github.New(address, token)
		if err != nil {
			return nil, err
		}
		writer, err := github.NewWriter(client, writeToken)
		if err != nil {
			return nil, err
		}
		return writer, nil
	}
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
