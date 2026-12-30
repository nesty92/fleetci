# Merge queue

Built: `fleetci merge-queue`, for GitHub and GitLab. It follows
[SubmitQueue](https://github.com/uber/submitqueue)'s model (Uber's, Apache
2.0), one change at a time, and uses its Go package to choose what to test
next. Everything that goes further is listed at the end, to be decided on what
the queue records.

## The rule

The branch only moves to a commit whose content has passed CI. That is checked
again right before the push, and the push is refused by the forge unless the
branch is still where the queue saw it (it is never forced).

## How it works

1. A pull or merge request is queued by a label, set by someone who may merge.
   The forge says whether it may be merged: reviews, its own checks, conflicts.
   Drafts and forks are refused. New commits take it out.
2. Each change depends on all those ahead of it. A **path** is one guess at how
   those end, such as "the first is merged, the second isn't". SubmitQueue
   picks the likeliest paths, up to `runs` at a time.
3. For a path, the changes are merged with git in a bare clone, without a
   checkout, and pushed to a branch `fleetci-queue/...`. The project's own CI
   runs there. A conflict needs no run.
4. A change is merged when a path of it passed whose every guess came true. It
   may go before its turn when it passed for every way those ahead may end.
5. It is taken out, with a comment that links the run, when all ahead have
   ended and no path is left that can pass.

Content that passed once isn't tested again. If someone else pushes to the
branch, everything is tested again on top of that. Unlike SubmitQueue, which
applies a change anew when it lands, the commit tested is the commit merged,
unless the same content came about in another order.

On the queue's branches every test runs, whatever `skip_tests` says.

The state is kept in a file. A landing is written down before it is made, so
after a crash the queue looks at the branch to see whether it happened.

## What was checked

- 3,000 random days in memory: up to 8 changes, broken alone or in pairs,
  conflicts, calls failing before or after doing their work, crashes, others
  pushing. The branch never got content that hadn't passed, and every change
  without a fault was merged.
- Seven rules were broken on purpose, one at a time; the tests caught each.
- For real, in December 2026, on a GitHub and a GitLab project: the table below.

Seven changes queued at once, four runs at a time, on the forges' own hosted
runners, with a test of about a minute. The queue was killed (`kill -9`) and
started again halfway on GitHub, and went on with the runs it had.

| Change | GitHub | GitLab |
|---|---|---|
| Four good ones | merged | merged |
| One whose own test fails | out, with its run | out, with its run |
| One in conflict with the first | out, without a run | out, without a run |
| One that fails only with another | out; the other was merged | out; the other was merged |
| Queued to merged, half within | 2m35s | 2m46s |
| CI runs | 10, 1 stopped early | 11, 2 stopped early |

Not seen for real yet: a change merged before its turn, and someone else
pushing in between.

This is a small sample made to be hard: three of seven changes were bad. It
shows that the queue works, not what it costs in a real project.

## What it records

`/var/lib/fleetci/merge-queue.db` has two tables: `changes` (when queued and
ended, how, why, how many were ahead, which files) and `runs` (on top of what,
how long, how it ended). `fleetci merge-queue status` sums them up.

## Limits

- Merge commits only.
- One change at a time: N good changes take N runs, at the least.
- SubmitQueue spends runs on unlikely guesses too, when there is room for them.
- Its Go package promises no stable interface; the version is pinned, and only
  `internal/mergequeue/plan.go` calls it.
- One process, without a standby.

## Ideas, to decide on data

| Idea | Decide by |
|---|---|
| Test several changes in one run | how often changes fail, and how long they wait: in simulation it paid only with a long queue |
| Let the test history say who goes alone | whether it would have foretold the failures recorded |
| Skip unlikely guesses | runs that ended up unused |
| Run flaky tests again before throwing a change out | changes that failed, then passed as they were |
| Rate the risk of a change by its files | failures by files touched |
| Let unrelated changes pass each other | how often two waiting changes share no test; on click and jinja we could prove none |
| Squash merges, statuses on the request, forks | someone needing it |
