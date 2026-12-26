# Measured Forgejo responses

These are trimmed responses of disposable Forgejo servers, of 17.0.5 and for two files
of 15.0.15. Names, users and hosts are synthetic. Each file is a list of `forgejo`, `request`, `status`,
`body` and sometimes `headers`. Fields were removed. `event_payload` keeps only
`action` and `number`. The runner UUID in the log is zeroed. Removed rows are named
below. Counts such as `total_count` are as the server sent them. The method is in
[forgejo-check-status.md](../../../../docs/design/forgejo-check-status.md).

| File | Case | Removed rows |
| --- | --- | --- |
| `v17-cases.json` | One commit per case: queued, running, `needs`, passed, failed, skipped, another program with a job's name, canceled, before and after a rerun, waiting for approval, lost runner. Entries, combined status, and for some the run. | none |
| `v17-pull-closed.json` | Skipped jobs, what closing adds, two workflows with one name. | none |
| `v17-rerun-older-run.json` | A rerun of an older run writes the newest entry. The status rows are in the default order. The run list has the `closed` run. | statuses of other names |
| `v17-jobs-and-logs.json` | Jobs after reruns, a job log, and log errors, read at one moment. | none |
| `v15-combined-pages.json` | One page says `success`, another page of the same commit says `failure`. | none |
| `v17-combined-unknown-states.json` | The order of unknown states changes the combined result. | none |
| `v15-reviews.json` | Stale, dismissed and pending reviews, and `requested_reviewers`. | none |
