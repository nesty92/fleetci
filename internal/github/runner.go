package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/nesty92/fleetci/internal/vmjob"
)

// runScript runs actions/runner with the just-in-time config read from
// stdin, which keeps it out of the SSH command line. The runner takes one
// job and exits. It is the version asked for (%[1]s), or with none the
// newest in the image's ~/actions-runner-<version>, or else %[3]s;
// one the image lacks is downloaded. A second line "cache" has each job
// wait at its start while fleetci gives it its cache disk (jobStartedHook).
const runScript = `set -eu
read -r jit
read -r hook || hook=
case $(uname -m) in
  x86_64) arch=x64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac
version='%[1]s'
if [ -z "$version" ]; then
  version=$(for d in "$HOME"/actions-runner-*; do
    if [ -x "$d/run.sh" ]; then echo "${d##*/actions-runner-}"; fi
  done | sort -V | tail -n 1)
  [ -n "$version" ] || version='%[3]s'
fi
dir=$HOME/actions-runner-$version
if [ ! -x "$dir/run.sh" ]; then
  mkdir -p "$dir"
  curl -fsSL --retry 5 --retry-all-errors --retry-delay 5 "https://github.com/actions/runner/releases/download/v$version/actions-runner-linux-$arch-$version.tar.gz" | tar -xz -C "$dir"
fi
cd "$dir"
# Paths workflows written for GitHub's runners name: the work directory as
# /home/runner/work and the tool cache at /opt/hostedtoolcache.
if sudo -n true 2>/dev/null; then
  if [ ! -e /home/runner ]; then
    sudo mkdir -p /home/runner && sudo chown "$(id -u):$(id -g)" /home/runner &&
    mkdir -p _work && ln -s "$dir/_work" /home/runner/work || true
  fi
  sudo mkdir -p /opt/hostedtoolcache && sudo chown "$(id -u):$(id -g)" /opt/hostedtoolcache || true
fi
if [ -w /opt/hostedtoolcache ]; then
  export RUNNER_TOOL_CACHE=/opt/hostedtoolcache AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache
fi
# actions/cache compresses with zstd only where zstd is: a job's container,
# often an image without it, falls back to gzip, one core, several times
# slower. The VM's zstd goes where the runner mounts into job containers
# (externals, at /__e), with its libraries and the loader, so that it runs
# in any of them, glibc or musl; the job-started hook puts it on the PATH.
zd=externals/fleetci-zstd
rm -rf "$zd"
if zb=$(command -v zstd 2>/dev/null) && [ -d externals ] && command -v ldd >/dev/null 2>&1; then
  ld=$(ldd "$zb" 2>/dev/null | awk '$1 ~ /^\/.*ld-linux/ { print $1 }')
  if [ -n "$ld" ] && mkdir -p "$zd/lib" "$zd/bin" && cp -L "$zb" "$zd/zstd" && cp -L "$ld" "$zd/ld.so" &&
    ldd "$zb" | awk '$3 ~ /^\// { print $3 }' | while read -r l; do cp -L "$l" "$zd/lib/"; done; then
    for w in zstd: zstdmt:-T0 unzstd:-d; do
      printf '#!/bin/sh\nexec /__e/fleetci-zstd/ld.so --library-path /__e/fleetci-zstd/lib /__e/fleetci-zstd/zstd %%s "$@"\n' "${w#*:}" > "$zd/bin/${w%%%%:*}"
      chmod 755 "$zd/bin/${w%%%%:*}"
    done
  else
    rm -rf "$zd"
  fi
fi
if [ -r /etc/os-release ]; then . /etc/os-release; fi
if [ "${ID:-}" = ubuntu ]; then export ImageOS="ubuntu${VERSION_ID%%%%.*}"; fi
cache='%[2]s'
# With a cache disk, actions/cache goes through fleetci-actions-cache (which
# fleetci copied to ~/%[5]s), which keeps the archives on the disk, in
# front of the cache server it would have used. With the user's bucket and
# no disk ("bucket"), it keeps the job's archives on the VM's own disk,
# which goes with the VM, and the bucket is the store. Without it, or if
# it doesn't start, jobs go straight on.
ac=
store=/cache/actions any=
if [ "$hook" = bucket ]; then store=$HOME/fleetci-actions-cache-store any='any '; fi
if { [ "$hook" = cache ] || [ "$hook" = bucket ]; } && [ -x "$HOME/%[5]s" ]; then
  mkdir -p _diag
  nohup setsid "$HOME/%[5]s" %[6]d "${cache:-%[7]s}" "$store" ${any}%[8]s>> _diag/fleetci-actions-cache.log 2>&1 < /dev/null &
  # The address the VM's containers reach it at too: Docker's bridge. A
  # firewall that drops what comes in lets them through to it, and only it.
  at=$(ip -4 -o addr show docker0 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n 1)
  if command -v iptables >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
    for i in docker0 br-+; do
      sudo -n iptables -I INPUT -i "$i" -p tcp --dport %[6]d -j ACCEPT 2>/dev/null || true
    done
  fi
  i=0
  while [ $i -lt 50 ]; do
    if curl -fsS -o /dev/null -m 1 "http://127.0.0.1:%[6]d/fleetci/ping" 2>/dev/null; then
      ac="http://${at:-127.0.0.1}:%[6]d/"
      break
    fi
    i=$((i+1))
    sleep 0.1
  done
fi
if [ -n "$ac$cache" ]; then
  # The runner sets ACTIONS_RESULTS_URL for each job from GitHub's answer.
  # Renaming the variable it writes (same length, UTF-16) keeps ours. A
  # runner that updates itself before its job brings an unpatched one: it
  # is patched too, within a second, before the job's message comes.
  patch() {
    if LC_ALL=C grep -qaP 'A\x00C\x00T\x00I\x00O\x00N\x00S\x00_\x00R\x00E\x00S\x00U\x00L\x00T\x00S\x00_\x00U\x00R\x00L\x00' bin/Runner.Worker.dll 2>/dev/null; then
      sed -i 's/A\x00C\x00T\x00I\x00O\x00N\x00S\x00_\x00R\x00E\x00S\x00U\x00L\x00T\x00S\x00_\x00U\x00R\x00L\x00/A\x00C\x00T\x00I\x00O\x00N\x00S\x00_\x00R\x00E\x00S\x00U\x00L\x00T\x00S\x00_\x00O\x00R\x00L\x00/g' bin/Runner.Worker.dll
    fi
  }
  patch
  (while sleep 1; do patch; done) < /dev/null > /dev/null 2>&1 &
  export ACTIONS_RESULTS_URL="${ac:-$cache}" FLEETCI_RESULTS_URL="${ac:-$cache}"
fi
: > fleetci-job-completed.sh
if [ -n "$ac" ]; then
  # The job's log ends with what its cache steps got.
  # A job whose cache steps never reached it gets the server's last words.
  cat >> fleetci-job-completed.sh <<EOF
s=\$(curl -fsS -m 3 http://127.0.0.1:%[6]d/fleetci/stats || true)
echo "\$s"
case "\$s" in *"no actions/cache calls"*) tail -n 20 "$dir/_diag/fleetci-actions-cache.log" 2>/dev/null || true;; esac
EOF
fi
%[11]sif [ -s fleetci-job-completed.sh ]; then
  export ACTIONS_RUNNER_HOOK_JOB_COMPLETED="$dir/fleetci-job-completed.sh"
fi
if ! ls /usr/lib*/libicuuc.so.* /usr/lib/*/libicuuc.so.* 2>/dev/null | grep -q .; then
  if command -v dnf >/dev/null 2>&1; then sudo dnf install -y -q libicu >/dev/null
  else sudo ./bin/installdependencies.sh >/dev/null
  fi
fi
: > fleetci-job-started.sh
%[12]sif [ -d "$zd" ]; then
  # A path that is only there in a job's container: a job on the VM itself
  # has the VM's zstd.
  echo 'if [ -n "${GITHUB_PATH:-}" ]; then echo /__e/fleetci-zstd/bin >> "$GITHUB_PATH"; fi' >> fleetci-job-started.sh
fi
if [ -n "$ac$cache" ]; then
  cat >> fleetci-job-started.sh <<'HOOK'
%[9]s
HOOK
fi
if [ "$hook" = cache ] && sudo -n true 2>/dev/null; then
  sudo mkdir -p /run/fleetci && sudo chown "$(id -u):$(id -g)" /run/fleetci
  cat >> fleetci-job-started.sh <<'HOOK'
%[4]s
HOOK
fi
# With saves that stay on the disk (the bucket's, or none), actions/cache
# keeps its folders there as folders: fleetci-actions-cache is the job's
# tar (internal/actionscache/tree.go).
if [ "$hook" = cache ] && [ -n "$ac" ] && [ -n '%[8]s' ] && sudo -n true 2>/dev/null; then
  mkdir -p "$HOME/fleetci-bin" && ln -sf "$HOME/%[5]s" "$HOME/fleetci-bin/tar"
  cat >> fleetci-job-started.sh <<'HOOK'
%[10]s
HOOK
fi
%[13]sif [ -s fleetci-job-started.sh ]; then
  export ACTIONS_RUNNER_HOOK_JOB_STARTED="$dir/fleetci-job-started.sh"
fi
exec ./run.sh --jitconfig "$jit"
`

// resultsHook runs before the job's first step wherever actions/cache has
// a cache server other than GitHub's, disk or no disk: a job's container
// doesn't get the runner's environment, only the job's, so the job's,
// through GITHUB_ENV, has the server too.
const resultsHook = `if [ -n "${FLEETCI_RESULTS_URL:-}" ] && [ -n "${GITHUB_ENV:-}" ]; then
  echo "ACTIONS_RESULTS_URL=$FLEETCI_RESULTS_URL" >> "$GITHUB_ENV"
  echo "fleetci cache: actions/cache goes to $FLEETCI_RESULTS_URL"
fi
# An unpatched runner sends actions/cache to GitHub's cache and says nothing.
if [ -n "${FLEETCI_RESULTS_URL:-}" ] &&
  LC_ALL=C grep -qaP 'A\x00C\x00T\x00I\x00O\x00N\x00S\x00_\x00R\x00E\x00S\x00U\x00L\x00T\x00S\x00_\x00U\x00R\x00L\x00' "$(dirname "$0")/bin/Runner.Worker.dll" 2>/dev/null; then
  echo "::warning::fleetci: this runner isn't patched, so actions/cache goes to GitHub's cache, not $FLEETCI_RESULTS_URL"
fi
`

// treesHook runs after jobStartedHook, once the job has its cache disk:
// the disk gets the trees' folder, and the job fleetci's tar.
const treesHook = `if mountpoint -q /cache 2>/dev/null && [ -n "${GITHUB_PATH:-}" ] &&
  sudo -n mkdir -p /cache/trees && sudo -n chown "$(id -u):$(id -g)" /cache/trees; then
  echo "$HOME/fleetci-bin" >> "$GITHUB_PATH"
fi
`

// jobStartedHook runs before the job's first step: it says which run the
// job is in, and its ref's type and protection as GitHub gave them, and waits while fleetci gives the job its cache disk
// (Dispatcher.attachCache). fleetci or the hook, whichever makes "decided"
// first, decides: the hook gives up after a minute only if fleetci has not
// begun, so fleetci never stops Docker under a job that has started.
const jobStartedHook = `d=/run/fleetci
printf '%s %s %s %s\n' "$GITHUB_REPOSITORY" "$GITHUB_RUN_ID" "${GITHUB_REF_TYPE:--}" "${GITHUB_REF_PROTECTED:--}" > "$d/job.new" && mv "$d/job.new" "$d/job"
i=0
until [ -e "$d/done" ]; do
  i=$((i+1))
  if [ $i -ge 600 ] && mkdir "$d/decided" 2>/dev/null; then
    echo "No cache disk: fleetci did not answer"
    exit 0
  fi
  if [ $i -ge 6000 ]; then
    echo "No cache disk: fleetci did not finish attaching it"
    exit 0
  fi
  sleep 0.1
done
# The actions cache (fleetci-actions-cache) runs as this user and keeps its archives on the disk.
if mountpoint -q /cache 2>/dev/null; then
  sudo -n mkdir -p /cache/actions && sudo -n chown "$(id -u):$(id -g)" /cache/actions
fi
cat "$d/done"
# The project keeps its checkout: the runner's folder for the repo, which
# holds the workspace, is the disk's, so actions/checkout finds the last
# job's repository there, cleans it and fetches only what is new. Docker
# binds the runner's work folder with what is mounted in it, for a job's
# container.
if [ -e "$d/checkout" ] && [ -n "${GITHUB_WORKSPACE:-}" ] && mountpoint -q /cache 2>/dev/null; then
  ws=$(realpath -m "$GITHUB_WORKSPACE"); repo=$(dirname "$ws")
  c=/cache/checkout/$(basename "$repo")
  if sudo -n mkdir -p "$c/$(basename "$ws")" && sudo -n chown "$(id -u):$(id -g)" "$c" "$c/$(basename "$ws")" &&
    mkdir -p "$repo" && sudo -n mount --bind "$c" "$repo"; then
    if [ -d "$ws/.git" ]; then echo "The checkout is kept on the cache disk: the last job's is there"
    else echo "The checkout is kept on the cache disk: this is its first"; fi
  else
    echo "::warning::fleetci: could not keep the checkout on the cache disk"
  fi
fi
`

// testsAskHook asks fleetci for what lets the job's test tools skip tests
// (package testjob), first thing, as the answer comes while the other hooks
// run. A job with a container of its own asks for nothing: what its image
// sets can't be seen from here, and PYTHONPATH would replace it. The runner's
// log has the job as GitHub sent it. The same goes for a PYTHONPATH the job
// has and the hook doesn't.
const testsAskHook = `t=$HOME/.fleetci/tests-ask asked=
log=$(ls -t "$(dirname "$0")"/_diag/Worker_*.log 2>/dev/null | head -n 1)
if [ -n "${GITHUB_ENV:-}" ] && [ -n "$log" ] && grep -q 'Job message:' "$log" && ! grep -qi '"jobContainer"' "$log" &&
  { [ -n "${PYTHONPATH:-}" ] || ! grep -q PYTHONPATH "$log"; }; then
  printf '%s %s %s %s\n' "$GITHUB_REPOSITORY" "$GITHUB_RUN_ID" "${GITHUB_REF_TYPE:--}" "${GITHUB_REF_PROTECTED:--}" > "$t/job.new" && mv "$t/job.new" "$t/job" && asked=1
fi
`

// testsTakeHook takes the answer, waiting ten seconds for fleetci to begin
// and thirty more for it to end. An empty one is none.
const testsTakeHook = `i=0
while [ -n "$asked" ]; do
  if [ -e "$t/done" ]; then
    if [ -s "$t/done" ]; then
      echo "PYTHONPATH=$(cat "$t/done")${PYTHONPATH:+:$PYTHONPATH}" >> "$GITHUB_ENV"
      echo "fleetci: pytest is told which tests this change can't affect"
    fi
    break
  fi
  i=$((i+1))
  if { [ $i -ge 100 ] && mkdir "$t/decided" 2>/dev/null; } || [ $i -ge 400 ]; then
    echo "fleetci: every test runs, as fleetci did not answer"
    break
  fi
  sleep 0.1
done
`

// SSHStart runs the runner on the VM over SSH and logs its output. An
// empty version is the newest in the image, or DefaultRunnerVersion.
// The cache store says where actions/cache keeps its caches, besides the
// job's cache disk. With shell, a job run with debug logging asks for a
// shell at its end (shellHook).
//
// The runner runs on the VM apart from fleetci's sessions (see vmjob):
// fleetci follows its output, and losing the connection, or fleetci
// stopping, leaves it running. A VM handed over to the next fleetci is
// followed by that one to the job's end.
//
// forks is [github]'s fork_jobs: whether the VM refuses a fork's job.
func SSHStart(version string, cs CacheStore, shell, tests bool, forks string, log hclog.Logger) StartFunc {
	var node http.Handler
	if cs.bucket != nil {
		node = cs.bucket.Handler()
	}
	return startWith(vmScript(version, cs, shell, tests, forks), node, log)
}

// vmScript is runScript for the runner version and cache store given,
// with shell, shellHook, and with tests, the hooks for skipping tests. The
// hook that refuses forks' jobs comes before any other.
func vmScript(version string, cs CacheStore, shell, tests bool, forks string) string {
	sh := ""
	if shell {
		sh = "cat >> fleetci-job-completed.sh <<'HOOK'\n" + shellHook + "HOOK\n"
	}
	first := "cat >> fleetci-job-started.sh <<'HOOK'\n" + forksHook(forks) + "HOOK\n"
	if forks == ForksAllow {
		first = ""
	}
	ask, take := "", ""
	if tests {
		ask = "rm -rf \"$HOME/.fleetci/tests-ask\" && mkdir -p \"$HOME/.fleetci/tests-ask\"\ncat >> fleetci-job-started.sh <<'HOOK'\n" + testsAskHook + "HOOK\n"
		take = "cat >> fleetci-job-started.sh <<'HOOK'\n" + testsTakeHook + "HOOK\n"
	}
	return fmt.Sprintf(runScript, version, cs.URL, DefaultRunnerVersion, jobStartedHook, actionsCachePath, actionsCachePort, githubResultsURL, cs.actionsCacheArgs(), resultsHook, treesHook, sh, first+ask, take)
}

// followTries is how many times in a row following the runner may fail
// on a VM that still answers before the runner counts as lost.
const followTries = 5

func sshStart(script string, log hclog.Logger) StartFunc {
	return startWith(script, nil, log)
}

// startWith is sshStart with nodeSvc, the node's cache service for a VM
// with a cache disk, served on the VM through the SSH connection; the
// job's saves are uploaded through it after the runner exits.
func startWith(script string, nodeSvc http.Handler, log hclog.Logger) StartFunc {
	return func(ctx context.Context, vm VM, jit string, took func(job string)) error {
		log := log.With("vm", vm.ID)
		// The machine's connection, shared with its reclaim watch: the job
		// opens sessions on it and leaves it open. A VM that dies mid-job
		// closes lost in seconds, not when TCP gives up.
		client, lost, err := vm.Conn.Client(ctx)
		if err != nil {
			return err
		}
		stdin := jit + "\n"
		switch {
		case vm.Cache:
			stdin += "cache\n"
		case nodeSvc != nil:
			// No disk, but the user's bucket: the actions cache is the way to it.
			stdin += "bucket\n"
		}
		// This job's: the closure serves every job of the node at once.
		var node http.Handler
		if vm.Cache || nodeSvc != nil {
			node = nodeSvc
			installActionsCache(ctx, client, log)
		}
		stop := func() {}
		if node != nil {
			stop = serveNode(client, node, log)
		}
		defer func() { stop() }()
		if err := vmjob.Start(ctx, client, vm.ID, script, []byte(stdin)); err != nil {
			return err
		}
		line := func(l string) {
			l = strings.TrimSpace(l)
			if l == "" {
				return
			}
			log.Info("runner: " + l)
			if job, ok := runningJob(l); ok && took != nil {
				took(job)
			}
			if r, ok := jobResult(l); ok && vm.Result != nil {
				vm.Result(r)
			}
		}
		next, failed := 1, 0
		for {
			status, n, err := vmjob.Follow(ctx, client, vm.ID, next, line)
			if err == nil && node != nil {
				flushSaves(ctx, client, log)
			}
			switch {
			case err == nil && status == 0:
				return nil
			case err == nil:
				return fmt.Errorf("runner exited: status %d", status)
			case ctx.Err() != nil:
				return ctx.Err()
			case errors.Is(err, vmjob.ErrLost), errors.Is(err, vmjob.ErrNoJob):
				return fmt.Errorf("runner exited: %w", err)
			}
			if n > next {
				failed = 0
			}
			next = n
			if failed++; failed > followTries {
				return fmt.Errorf("lost the vm: following the runner failed %d times: %w", failed, err)
			}
			// The session went, and perhaps the connection: the runner goes
			// on on the VM. A connection that is gone closes lost.
			select {
			case <-lost:
			case <-time.After(time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
			c, l, derr := vm.Conn.Client(ctx)
			if derr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("lost the vm: %w (following the runner: %v)", derr, err)
			}
			if c != client && node != nil {
				stop()
				stop = serveNode(c, node, log)
			}
			client, lost = c, l
			log.Warn("following the runner again", "err", err)
		}
	}
}

// jobResult reads the job's result from the runner's line
// "2026-11-05 00:51:40Z: Job build completed with result: Failed", which
// actions/runner writes when its job ends (Runner.Listener's
// JobDispatcher).
func jobResult(line string) (string, bool) {
	i := strings.LastIndex(line, " completed with result: ")
	if i < 0 || !strings.Contains(line[:i], ": Job ") {
		return "", false
	}
	r := strings.TrimSpace(line[i+len(" completed with result: "):])
	return r, r != ""
}

// SucceededResult says whether the runner's result is a success.
func SucceededResult(r string) bool {
	return r == "Succeeded" || r == "SucceededWithIssues"
}

// runningJob reads the job's name from the runner's line
// "2026-11-05 00:49:12Z: Running job: with-service".
func runningJob(line string) (string, bool) {
	_, job, ok := strings.Cut(line, "Running job: ")
	job = strings.TrimSpace(job)
	return job, ok && job != ""
}
