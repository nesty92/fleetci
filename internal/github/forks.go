package github

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Anyone may open a pull request on a public repo, and its jobs run a
// workflow the author may have changed, runs-on included. fleetci refuses
// them twice: it starts no VM for one (refusesFork), and, as GitHub gives a
// runner any queued job its labels fit, the VM refuses one its runner got in
// place of the job it was started for (forksHook).

// What Config.ForkJobs may be, besides empty: refuse on public repos.
const (
	ForksRefuse = "refuse"
	ForksAllow  = "allow"
)

// refusesFork says whether a queued job is a fork's, and not to be run. When
// GitHub doesn't say, the VM decides.
func (d *Dispatcher) refusesFork(ctx context.Context, repo string, j job) bool {
	if d.cfg.ForkJobs == ForksAllow || j.RunID <= 0 {
		return false
	}
	// A slow GitHub holds no job up for long.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if d.cfg.ForkJobs != ForksRefuse {
		r, err := d.repoInfos.get(repo, repoFor, func() (repoInfo, error) { return d.gh.repo(ctx, repo) })
		if err != nil || r.Private {
			return false
		}
	}
	run, err := d.runs.get(fmt.Sprintf("%s %d", repo, j.RunID), runFor, func() (workflowRun, error) { return d.gh.run(ctx, repo, j.RunID) })
	// A fork deleted since has no name.
	return err == nil && isReview(run.Event) && !strings.EqualFold(run.HeadRepository.FullName, repo)
}

// leave starts no more runners for a job.
func (d *Dispatcher) leave(id int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if a, ok := d.taken[id]; ok {
		a.running, a.tries = false, maxTries
	}
}

// forksHook runs before anything of the job does, its containers included,
// and gets none of the job's own environment: the runner makes it the job's
// first step, and gives it only GitHub's variables. The event is GitHub's, as
// it sent the runner the job. The runner's own node reads it: an image may
// have no other tool for JSON, and the pull request's text is a stranger's.
//
// Failing isn't enough to refuse: steps with "if: always()" would run. The
// job's process (Runner.Worker) is killed, for which the runner reports the
// job failed, with what the process wrote to its stderr as the reason, and the
// hook never returns. Cancelling the run doesn't interrupt
// it: the runner has it run always. What can't be read is refused.
func forksHook(mode string) string {
	return `case "${GITHUB_EVENT_NAME:-}" in pull_request*)
  set +e; trap '' INT TERM; says=
  for n in "$(dirname "$0")"/externals/node*/bin/node; do
    says=$("$n" -e '
      const e = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8"))
      const name = r => ((r || {}).full_name || "").toLowerCase()
      const own = name(e.repository) !== "" && name(e.pull_request.head.repo) === name(e.repository)
      console.log(own || (process.argv[2] !== "refuse" && e.repository.private === true) ? "run" : "refuse")
    ' "${GITHUB_EVENT_PATH:-}" '` + mode + `' 2>/dev/null) && break
  done
  if [ "$says" != run ]; then
    why="fleetci doesn't run jobs of pull requests from forks here (fork_jobs). Have them run on GitHub's runners."
    echo "$why"
    p=$$
    while [ "${p:-0}" -gt 1 ]; do
      if [ "$(cat "/proc/$p/comm" 2>/dev/null)" = Runner.Worker ]; then
        echo "$why" > "/proc/$p/fd/2"
        sleep 1
        kill -9 "$p"
        break
      fi
      p=$(awk '/^PPid:/ { print $2 }' "/proc/$p/status" 2>/dev/null)
    done
    while :; do sleep 60; done
  fi
  set -e; trap - INT TERM
  ;;
esac
`
}
