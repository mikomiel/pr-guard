package publish

import (
	"context"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/hook"
)

// Write runs the text command of the repository. Without a head in in, it runs
// before the commit and leaves the time of a push. With one, only Body is set.
// The texts are not scanned.
func Write(ctx context.Context, runner hook.Runner, c hook.Check, in hook.TextInput) (hook.Texts, error) {
	reserve := pushLimit + 2*readLimit
	if in.Head != "" {
		reserve = readLimit // Only the description is left to write.
	}
	if short(ctx, reserve) {
		return hook.Texts{}, noTime("an earlier step")
	}
	var texts hook.Texts
	result, err := timed(ctx, "text command "+c.Name, reserve, func(ctx context.Context) (result hook.Result, err error) {
		texts, result, err = runner.Write(ctx, c, in)
		return result, err
	})
	switch {
	case err != nil:
		return hook.Texts{}, err
	case !result.Passed:
		return hook.Texts{}, refuse("text command %s refused: %s", c.Name, result.Text)
	// The limit of the contract counts characters, the one of a forge bytes.
	case len(texts.Title) > forge.MaxTitle:
		return hook.Texts{}, refuse("the title of text command %s is too long for the forge: at most %d bytes", c.Name, forge.MaxTitle)
	}
	return texts, nil
}

// Description returns the description for in.Head, a commit that the remote
// branch has, after the secret scan of the repository.
func Description(ctx context.Context, runner hook.Runner, c hook.Check, all []config.Check,
	repository config.Repository, in hook.TextInput) (string, error) {
	texts, err := Write(ctx, runner, c, in)
	if err == nil {
		err = scanTexts(ctx, runner, all, repository, Texts{Body: texts.Body}, readLimit)
	}
	if err != nil {
		return "", err
	}
	return texts.Body, nil
}

// Describe writes want.Body as the description of pull request number, which
// must be the one open pull request of the branches and show want.Head. Both are
// read again right before the write, so a text for an old head is not written.
// The title stays. The description is replaced, also one that a person wrote.
// An error means that the description is not confirmed.
func Describe(ctx context.Context, reader forge.Reader, writer forge.Writer, want PullWant, number int64) error {
	for read := 1; ; read++ {
		pulls, err := reader.Pulls(ctx, want.Repository, want.Branch, want.Target)
		if err != nil {
			return err
		}
		open, _ := Matching(pulls, "", "", 0)
		switch {
		case len(open) != 1 || open[0].Number != number:
			return errNotSeen
		case open[0].Head == want.Head && open[0].Body == want.Body:
			return nil
		case open[0].Head == want.Head:
			return writer.EditPull(ctx, want.Repository, number, "", want.Body)
		case read == pullReads: // The forge can need a moment after a push.
			return errNotSeen
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}
