# Test history, and running fewer tests

Built: the history, and skipping for pytest, on GitHub and GitLab with one
machine. Not built: either on a fleet, and other tools' adapters, whose way is
proved below on small samples with hack/test-adapters-proof.

## What was measured (December 2026)

On click, flask, jinja and werkzeug, with their own suites (480 to 2,725
tests) and the real pytest adapter.

**Is it safe?** One place of the code was broken at random, then every test
run, then only those chosen. A break is missed when all chosen tests pass.

| | Breaks that fail a test | Missed | Tests run |
|---|---|---|---|
| click | 42 | 0 | 51% |
| flask | 120 | 0 | 46% |
| jinja | 61 | 0 | 43% |
| werkzeug | 24 | 0 | 48% |

Earlier versions had 470 more, none missed. In a few breaks some failing tests
were skipped while others caught it: those fail only after another test left
something behind.

**Is it worth it?** The last changes merged to each project, evidence recorded
at the parent of each:

| | Changes | Tests run, average | Changes that need all |
|---|---|---|---|
| click | 40 | 86% | 33 |
| flask | 15 (older ones don't run here) | 59% | 7 |
| jinja | 40 | 95% | 38 |
| werkzeug | 40 | 94% | 37 |

Most real changes touch what every test depends on: 90 of the 135 change a
project or dependency file, code that runs on import, or add or remove a file.
Allowing for CI files, comments and new functions, which the rule doesn't yet,
at most 45 could skip anything. And skipping half the tests of these suites, of
2 to 25 seconds, saved 12 to 15% of the time: starting and collecting remain.

**What does recording cost?** 1.2 to 2.5 times main's test time. It changed no
test's outcome in 6 setups.

**A graph of the source instead** (tree-sitter, by names; a simple one made
for this) missed 13 of 238 breaks and ran 87 to 97% of the tests.

## The rule

The language's own tool runs the tests, always. fleetci never runs, orders or
isolates a test, and nobody changes their command to a fleetci one. fleetci
decides which tests a change can't affect; a small adapter per tool turns
that into options the tool already has.

An adapter that needs to know how a tool runs tests has become a runner, and
doesn't belong here.

## The whole flow

    main, every push                        a pull request
    ----------------                        --------------
    1 run everything, usual command         4 changed files = diff from the
    2 read the reports: results, times        commit the evidence came from
    3 record what each test needs   ----->  5 skip list, by the rule below
      (the evidence)                        6 the adapter sets the tool's options
                                            7 usual command; the tool skips
                                            8 read the reports: into the history

**What a test needs**, for pytest (internal/testselect): the lines run while
a file loads split it into blocks, its functions' insides. A changed line needs
every test that ran its block. A line that runs on loading, or a block no test
was seen running, needs every test. So does what a shared fixture or a
functools cache runs. A test that starts a process, connects to a network or
leaves a thread running always runs. An event handler or async task is
credited to the test it runs in.

**The skip rule** (pure, same input gives same answer, each skip has a reason):

1. A changed file that no test is known to need: skip nothing.
2. Otherwise skip the tests whose needed files include no changed file.
3. Never skip a test that is new, failed on its last run, or is flaky.
4. Never skip all of them: pytest exits 5 and Jest 1 when nothing runs.
5. Evidence missing, too old, or from a fork; a tool or version the adapter
   doesn't know; a list too long to pass: skip nothing.
6. `main` runs everything, always.

The list says what to skip, never what to run, so a test fleetci has never
seen always runs.

## One adapter per tool

A job gets a folder (testselect.Kit): the adapters, a small helper that
decides (cmd/fleetci-tests), main's evidence and a mode. Its place on the
tool's path is all that is set. For pytest that is PYTHONPATH, where pytest
finds the adapter as it finds any installed plugin. A wrapper that drops the
variable, as tox does, leaves the job as it was.

What the job had on its path is kept. On GitLab the path is set inside the
job's container, by a pre_build_script. On GitHub fleetci can't see what a
job's own container sets, so a job with one gets nothing.

Adding a language is one adapter plus one sample project that must pass the
same five checks: a broken change is caught; fewer tests ran; a new test runs;
a new test runs even with a skip list; an unknown file skips nothing. The
report formats (JUnit XML, Go's JSON, Jest's and RSpec's JSON, TRX) are readers,
shared by all tools that write them.

## Proof, by language

Same command before and after; only environment variables and a read-only
folder were added.

| Tool | Options go through | Skips | What a test needs comes from | Flow proved |
|---|---|---|---|---|
| pytest | PYTHONPATH, a plugin | one test | coverage.py, by the plugin | yes, and on 4 real projects |
| Jest 30 | NODE_OPTIONS, a 5-line script | one file | Jest's own --findRelatedTests | yes, 5 of 5 |
| RSpec | SPEC_OPTS | one test | Ruby's Coverage + requires | yes, 5 of 5 |
| Maven | MAVEN_ARGS | one test | the JDK's jdeps | yes, 5 of 5 |
| Rust | CARGO_TARGET_*_RUNNER | one test | cargo metadata, per crate | yes, 5 of 5 |
| PHPUnit | PHP_INI_SCAN_DIR, a 1-line script | one test | its coverage XML | yes, 5 of 5 |
| Gradle | an init script | one test | jdeps, as Maven | skip and catch only |
| .NET | VSTestTestCaseFilter | one test | project references | skip and catch only |
| Vitest | NODE_OPTIONS, same script | one file | its own --changed | see below |
| node --test | NODE_OPTIONS | by name only | not tried | skip only |
| Go | nothing to set | whole package | Go's own result cache | yes, its own |

**Go needs no adapter for skipping.** Its cache reran only the broken package,
and also reran a test when only a data file it reads had changed, which no
coverage tool sees. fleetci's part is to keep that cache between jobs. A test
that reads files runs again after a fresh checkout, since Go compares file
times; a checkout kept on the cache disk avoids that. Skipping one test of one
package works with GOFLAGS=-exec, but turns the cache off.

**What the proofs ruled out**

- **Trusting a tool's own "changed only" mode blindly.** Vitest's --changed
  missed a broken change, exit 0 and no warning, when tests used require().
  With import it was right.
- **Coverage alone.** A test that only imports a file isn't linked to it, and
  an import error there breaks that test. Lines run
  on loading count for every test; following imports instead ran 100%.
- **One format per tool forever.** Jest 30 changed what its filter returns;
  the old form skipped everything. Adapters are tied to versions.

## Where it plugs in

| | Before the job | After the job |
|---|---|---|
| GitLab | `Prepare`: a volume and a pre_build_script. TestSkipTestsInRealJobs runs main's job and then a change's, which keeps its own PYTHONPATH | `Finish`. **Proved**: files readable in 0.1 s, for passed and failed jobs. At `Release` they are gone. TestCollectFromARealJob runs one |
| GitHub | the job-started hook asks, and fleetci answers while it waits; the path goes through GITHUB_ENV. A PYTHONPATH the hook can't see leaves the job alone; a step's own wins | after the runner exits. From the source it cleans only its temp folder. **Not tried on a real job** |

## The history

    batch, err := testhistory.Collect(ctx, place)  // where the VM is
    err = file.Keep(ctx, job, batch)               // where the database is
    view, err := file.Read(ctx, query)             // fleetci tests, and the selector

A batch is bounded, versioned plain data, because on a fleet the worker has
the files and the controller the database. `job` is the forge's word, never
the VM's; unknown origin counts as a fork, and forks are never evidence. The
code version is a hash of git's index: pass and fail on one tree is flaky.
Reports are untrusted and capped, and files git tracks are ignored. `Read`
repeats exactly as of an earlier point. No failure here fails a job.

## Turning it on

`skip_tests = "compare"` runs everything and records what skipping would have
missed; `fleetci tests` lists it. A test there that isn't flaky is a bug in the
rule. After enough runs without one, `"on"` skips.

Evidence is one per job name, from the last run of the default branch that
passed, and at most two weeks old. Tests that failed lately or are flaky, by
the history, always run.

Kept working by: property tests for the rule (a changed file's tests are never
skipped; an unknown file skips nothing; more changes never skip more), and the
sample projects run in CI against each tool's supported versions.

## Known limits

- **Dependencies no tool reports**: reflection, Spring, Rails autoloading,
  a service in another container. The rule can be wrong here; compare
  measures how often, and main still runs everything.
- **State kept by hand between tests**, as a module's own cache dictionary:
  a later test uses what an earlier one made, and isn't credited for it. Seen
  in jinja, where 800 of 820 failing tests were skipped and 20 caught it.
- **Data files** are seen by the pytest adapter and by Go only. For other
  tools, changing one skips nothing.
- **Jobs that measure their coverage** skip nothing: fewer tests would lower
  it. They can record.
- **`pip freeze`** in a job lists the adapter, as fleetci-pytest.
- **Projects need their coverage package** for evidence: coverage.py, and pcov
  or Xdebug for PHP. Without it nothing is skipped.
- Tests in a container the job starts itself don't get the options.
- GitLab jobs under a separate gitlab-runner with the plugin, and jobs still
  running when fleetci restarts, aren't covered at first.
