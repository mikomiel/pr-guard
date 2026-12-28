package nextstep

import (
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	head = "0123456789abcdef0123456789abcdef01234567"
	old  = "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
)

var now = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

type facts struct {
	pull     forge.Pull
	statuses []forge.Status
	reviews  []forge.Review
	held     bool
	repo     config.Repository
}

type change func(*facts)

func entry(name, conclusion string) change {
	return func(f *facts) {
		f.statuses = append(f.statuses, forge.Status{ID: int64(len(f.statuses)) + 1, Name: name, Conclusion: conclusion})
	}
}

func review(author int64, state, commit string) change {
	return func(f *facts) {
		f.reviews = append(f.reviews, forge.Review{ID: int64(len(f.reviews)) + 1, Author: author, State: state, Commit: commit})
	}
}

func waiting(f *facts) {
	running(f)
	f.statuses[len(f.statuses)-1].Queued, f.pull.Changed = true, now.Add(-2*time.Hour)
}

func dismissed(f *facts) { f.reviews[len(f.reviews)-1].Dismissed = true }
func unknown(f *facts)   { f.statuses[len(f.statuses)-1].Unknown = true }

func hidden(f *facts) { f.statuses[len(f.statuses)-1].Running = true }

func both(changes ...change) change {
	return func(f *facts) {
		for _, c := range changes {
			c(f)
		}
	}
}

// decide starts from an open pull request whose required check passed.
func decide(changes ...change) string {
	f := facts{
		pull: forge.Pull{State: contract.StateOpen, Head: head, Conflict: forge.ConflictNone, Changed: now.Add(-time.Hour)},
		repo: config.Repository{RequiredChecks: []string{"test"}, WaitingChecks: []string{"queue"}, StartLimit: 2 * time.Hour},
	}
	entry("test", contract.ConclusionSuccess)(&f)
	both(changes...)(&f)
	return Decide(f.pull, f.statuses, f.reviews, f.held, f.repo, now)
}

var (
	conflict  change = func(f *facts) { f.pull.Conflict = forge.ConflictFound }
	computing change = func(f *facts) { f.pull.Conflict = forge.ConflictUnknown }
	draft     change = func(f *facts) { f.pull.Draft = true }
	closed    change = func(f *facts) { f.pull.State = contract.StateClosed }
	merged    change = func(f *facts) { f.pull.State = contract.StateMerged }
	noEntry   change = func(f *facts) { f.statuses = nil }
	late      change = func(f *facts) { f.statuses, f.pull.Changed = nil, now.Add(-2*time.Hour) }
	noneNeed  change = func(f *facts) { f.repo.RequiredChecks = nil }

	failed  = entry("test", contract.ConclusionFailure)
	running = entry("test", contract.ConclusionPending)
	queued  = entry("queue", contract.ConclusionPending)
	held    = change(func(f *facts) { f.held = true })
	changes = review(1, forge.ReviewChangesRequested, head)
	stale   = review(1, forge.ReviewChangesRequested, old)
	again   = review(1, forge.ReviewRequested, "")
	request = review(2, forge.ReviewRequested, "")
)

func TestRules(t *testing.T) {
	const (
		refresh = contract.NextRefresh
		fix     = contract.NextFixChecks
		address = contract.NextAddressReview
		wait    = contract.NextWait
		ask     = contract.NextAskMaintainer
	)
	approved := forge.ReviewApproved
	for name, tc := range map[string]struct {
		change change
		want   string
	}{
		"all passed":                   {both(), ask},
		"own hold":                     {held, contract.NextReleaseHold},
		"own hold, running":            {both(held, running), contract.NextReleaseHold},
		"own hold, draft":              {both(held, draft), contract.NextReleaseHold},
		"own hold, changes":            {both(held, changes), address},
		"own hold, failed":             {both(held, failed), fix},
		"own hold, conflict":           {both(held, conflict), refresh},
		"own hold, closed":             {both(held, closed), ""},
		"closed":                       {both(closed, conflict, failed), ""},
		"merged":                       {both(merged, changes), ""},
		"conflict":                     {conflict, refresh},
		"conflict unknown":             {computing, ""},
		"failed":                       {failed, fix},
		"failed, then passed":          {both(failed, entry("test", contract.ConclusionSuccess)), ask},
		"optional failed":              {entry("lint", contract.ConclusionFailure), ask},
		"running":                      {running, wait},
		"optional pending":             {entry("lint", contract.ConclusionPending), ask},
		"queued":                       {queued, wait},
		"queue done":                   {both(queued, entry("queue", contract.ConclusionSuccess)), ask},
		"canceled":                     {entry("test", contract.ConclusionCanceled), ask},
		"skipped":                      {entry("test", contract.ConclusionSkipped), ask},
		"unknown state":                {both(failed, unknown), ask},
		"new conclusion":               {entry("test", "later"), ask},
		"a person must act":            {both(running, unknown), ask},
		"queue needs a person":         {both(queued, unknown), wait},
		"draft, passed":                {draft, ""},
		"draft, canceled":              {both(draft, entry("test", contract.ConclusionCanceled)), ask},
		"canceled, one runs":           {both(entry("test", contract.ConclusionCanceled), hidden), wait},
		"unknown, one runs":            {both(failed, unknown, hidden), wait},
		"queue failed, runs":           {both(entry("queue", contract.ConclusionFailure), hidden), wait},
		"queued in time":               {both(waiting, func(f *facts) { f.pull.Changed = now }), wait},
		"queued too long":              {waiting, ask},
		"queued, no limit":             {both(waiting, func(f *facts) { f.repo.StartLimit = 0 }), wait},
		"queued, no time":              {both(waiting, func(f *facts) { f.pull.Changed = time.Time{} }), wait},
		"started, long ago":            {both(running, func(f *facts) { f.pull.Changed = now.Add(-2 * time.Hour) }), wait},
		"queued, hold":                 {both(waiting, held), contract.NextReleaseHold},
		"queued, another runs":         {both(waiting, queued), wait},
		"missing":                      {noEntry, wait},
		"missing too long":             {late, ask},
		"missing, no limit":            {both(late, func(f *facts) { f.repo.StartLimit = 0 }), wait},
		"missing, no time":             {both(late, func(f *facts) { f.pull.Changed = time.Time{} }), wait},
		"changes":                      {changes, address},
		"changes, dismissed":           {both(changes, dismissed), ask},
		"changes after a push":         {stale, address},
		"stale changes, running":       {both(stale, running), wait},
		"stale changes, queued":        {both(stale, queued), wait},
		"stale changes, missing":       {both(stale, noEntry), wait},
		"stale changes, late":          {both(stale, late), address},
		"stale changes, failed":        {both(stale, failed), fix},
		"stale changes, running, held": {both(stale, running, held), contract.NextReleaseHold},
		"stale changes, passed, held":  {both(stale, held), address},
		"asked again":                  {both(stale, again), wait},
		"asked again, head":            {both(changes, again), address},
		"another one asked":            {both(stale, request), address},
		"unknown author":               {both(review(0, forge.ReviewChangesRequested, old), review(0, forge.ReviewRequested, "")), address},
		"unknown, approved":            {both(review(0, forge.ReviewChangesRequested, head), review(0, approved, head)), address},
		"then dismissed":               {both(stale, review(1, forge.ReviewChangesRequested, head), dismissed), ask},
		"then approved":                {both(stale, review(1, approved, head)), ask},
		"approval dismissed":           {both(changes, review(1, approved, head), dismissed), ask},
		// GitHub gives a dismissed review as a comment.
		"dismissed on GitHub":  {both(changes, review(1, forge.ReviewComment, head), dismissed), ask},
		"approved on old head": {both(changes, review(1, approved, old)), address},
		"approved before":      {both(review(1, approved, head), changes), address},
		"then a comment":       {both(changes, review(1, forge.ReviewComment, head)), address},
		"other one approved":   {both(changes, review(2, approved, head)), address},
		"one of two waits":     {both(stale, again, review(3, forge.ReviewChangesRequested, old)), address},
		"request":              {request, wait},
		"approved":             {review(2, approved, head), ask},
		"nothing required":     {noneNeed, ""},
		"nothing required, ci": {both(noneNeed, running), ""},
		"none required, asked": {both(noneNeed, request), wait},

		// Every pair of rules, the first of the contract wins.
		"conflict and failed":    {both(conflict, failed), refresh},
		"conflict and changes":   {both(conflict, changes), refresh},
		"conflict and running":   {both(conflict, running, request), refresh},
		"conflict and late":      {both(conflict, late), refresh},
		"unknown and failed":     {both(computing, failed), ""},
		"unknown and changes":    {both(computing, changes), ""},
		"unknown and running":    {both(computing, running), ""},
		"failed and changes":     {both(failed, changes), fix},
		"failed and running":     {both(failed, queued), fix},
		"failed and request":     {both(failed, request), fix},
		"changes and running":    {both(changes, running), address},
		"changes and queued":     {both(changes, queued), address},
		"changes and request":    {both(changes, request), address},
		"changes and late":       {both(late, changes), address},
		"running and canceled":   {both(entry("test", contract.ConclusionCanceled), queued), wait},
		"queued and late":        {both(late, queued), wait},
		"request and late":       {both(late, request), wait},
		"queued and unknown":     {both(failed, unknown, queued), wait},
		"failed and nothing req": {both(noneNeed, failed, changes), address},
	} {
		if got := decide(tc.change); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// Every order of the required names gives the same answer.
func TestRequiredOrder(t *testing.T) {
	for _, names := range [][]string{{"test", "build"}, {"build", "test"}} {
		required := func(f *facts) { f.repo.RequiredChecks = names }
		if got := decide(required, failed, entry("build", contract.ConclusionPending)); got != contract.NextFixChecks {
			t.Errorf("%v: %q", names, got)
		}
	}
}
