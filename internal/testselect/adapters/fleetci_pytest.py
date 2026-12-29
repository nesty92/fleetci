"""fleetci's adapter for pytest. pytest finds, orders and runs the tests.

pytest loads it as any installed plugin, from the folder fleetci adds to
PYTHONPATH. The file "mode" beside it says what it does:

record   on the default branch: writes what each test ran, by coverage.py,
         the files it opened, and whether it did something no recording can
         follow (left a thread running, started a process, used the network).
select   on a change: gives fleetci-tests the names of the tests pytest
         found, and deselects those it answers with.
compare  as select, but every test runs: writes which of those it would have
         skipped failed.

Any trouble, and every test runs, as without it.
"""
import functools
import json
import os
import subprocess
import sys
import threading

import pytest

DIR = os.path.dirname(os.path.abspath(__file__))
WORKER = "PYTEST_XDIST_WORKER" in os.environ
# A pytest that a test starts is the test's own business.
NESTED = "FLEETCI_TESTS_PYTEST" in os.environ and not WORKER
try:
    with open(os.path.join(DIR, "mode")) as _f:
        MODE = "" if NESTED else _f.read().strip()
except OSError:
    MODE = ""

own = None  # fleetci's own coverage, when the project doesn't measure its own
cov = None  # the one that measures
current = None  # the test running
seen = {}  # test -> {"files": [...], "why": "..."}
loaded = set()  # the files opened while no test ran
top = ""  # the checkout
prefix = ""  # pytest's root in it


def _say(why):
    """Says it on stderr. Not as a warning: a project may make those errors."""
    print("fleetci: " + why, file=sys.stderr)


def _locate(config):
    """The checkout is the nearest folder up with a .git; a test's name has
    its path from there, as pytest's root may be a folder of it."""
    global top, prefix
    root = d = os.path.realpath(str(config.rootpath))
    while not os.path.exists(os.path.join(d, ".git")):
        up = os.path.dirname(d)
        if up == d:
            raise RuntimeError("no git checkout at " + root)
        d = up
    top = d
    prefix = "" if root == d else os.path.relpath(root, d).replace(os.sep, "/") + "/"


def _helper(*args, **kw):
    r = subprocess.run([os.path.join(DIR, "fleetci-tests")] + list(args), stdout=subprocess.PIPE, stderr=subprocess.PIPE, universal_newlines=True, timeout=60, **kw)
    if r.returncode != 0:
        raise RuntimeError(r.stderr.strip() or "fleetci-tests failed")
    return r.stdout


def _dump(name, what):
    file = os.path.join(DIR, "%s-%d-%s.json" % (name, os.getpid(), os.urandom(4).hex()))
    with open(file + ".new", "w") as w:
        json.dump(what, w)
    os.replace(file + ".new", file)
    return file


def _opened(p):
    """The file an open names, or None. Nothing here may fail: it would in
    the test's own open. A test may have removed the folder it is in."""
    try:
        p = os.fsdecode(p)
        return p if os.path.isabs(p) else os.path.join(os.getcwd(), p)
    except (TypeError, ValueError, OSError):  # an open descriptor's number
        return None


def _audit(event, args):
    if event == "open":
        p = _opened(args[0])
        if p is not None:
            (loaded if current is None else seen[current]["files"]).add(p)
    elif current is None:
        return
    elif event in ("subprocess.Popen", "os.fork", "os.forkpty", "os.posix_spawn", "os.exec", "os.system"):
        seen[current]["why"] = "starts another process"
    elif event == "socket.connect" and not seen[current]["why"]:
        seen[current]["why"] = "uses the network"


def _shared(f):
    """Runs f, the project's own, as everyone's: what it runs is counted as if
    on loading, as later tests may use what it leaves without running it
    again. Others' functions are left alone: coverage has cached ones too, and
    switching its context inside one breaks it."""
    file = getattr(getattr(f, "__code__", None), "co_filename", "")
    if not file or "site-packages" in file:
        return f

    @functools.wraps(f)
    def g(*a, **k):
        global current
        if current is None or cov is None or not os.path.realpath(file).startswith(top + os.sep):
            return f(*a, **k)
        was, current = current, None
        cov.switch_context("")
        try:
            return f(*a, **k)
        finally:
            current = was
            cov.switch_context(was)

    return g


def _lru_cache(maxsize=128, typed=False):
    if callable(maxsize):
        return _real_lru_cache(128, typed)(_shared(maxsize))
    return lambda f: _real_lru_cache(maxsize, typed)(_shared(f))


if MODE == "record":
    # Before the project is imported: what importing it runs and reads counts.
    sys.addaudithook(_audit)
    _real_lru_cache = functools.lru_cache
    functools.lru_cache = _lru_cache
    try:
        import coverage

        cov = own = coverage.Coverage(data_file=None, config_file=False, branch=False)
        own.start()
    except Exception:  # not installed, or one measures already
        cov = own = None


@pytest.hookimpl(hookwrapper=True, tryfirst=True)
def pytest_load_initial_conftests(early_config):
    """Before pytest-cov starts measuring, as wrappers go first. When it is to,
    its coverage serves: two at once must stop in the reverse order, which
    isn't ours to say."""
    global own, cov
    if own is not None and getattr(early_config.known_args_namespace, "cov_source", None):
        try:
            own.stop()
        except Exception as e:  # never the job's problem
            _say("coverage didn't stop: %s" % e)
        cov = own = None
    yield


def pytest_configure(config):
    global cov, own
    if not MODE or getattr(pytest, "_fleetci", None):
        return
    try:
        _locate(config)
        if MODE != "record":
            plugin = Select()
        elif not WORKER and (getattr(config.option, "numprocesses", None) or getattr(config.option, "tx", None)):
            # In parallel, the workers run the tests, and record them.
            if own is not None:
                own.stop()
                cov = own = None
            return
        else:
            if own is None:
                cov = getattr(getattr(config.pluginmanager.getplugin("_cov"), "cov_controller", None), "cov", None)
            if cov is None:
                _say("no record of the tests: coverage isn't installed")
                return
            plugin = Record()
    except Exception as e:
        _say("every test runs: %s" % e)
        return
    # Only this pytest's: one that a test runs in this process has none.
    pytest._fleetci = plugin
    os.environ["FLEETCI_TESTS_PYTEST"] = "1"
    config.pluginmanager.register(plugin, "fleetci-" + MODE)


def pytest_unconfigure(config):
    plugin = getattr(pytest, "_fleetci", None)
    if plugin is not None and config.pluginmanager.is_registered(plugin):
        pytest._fleetci = None
        os.environ.pop("FLEETCI_TESTS_PYTEST", None)


def _tracked(files):
    out = set()
    for f in files:
        r = os.path.relpath(os.path.realpath(f), top)
        if not r.startswith(".."):
            out.add(r.replace(os.sep, "/"))
    return sorted(out)


class Record:
    @pytest.hookimpl(hookwrapper=True, tryfirst=True)
    def pytest_fixture_setup(self, fixturedef, request):
        """A fixture several tests share is set up during the first of them.
        What it runs and opens is all of theirs: counted as if on loading."""
        global current
        if fixturedef.scope == "function":
            yield
            return
        was, current = current, None
        cov.switch_context("")
        yield
        current = was
        cov.switch_context(was or "")

    def pytest_runtest_logstart(self, nodeid):
        global current
        t = prefix + nodeid
        # A test run again, as a retry: what it did before counts too.
        s = seen.setdefault(t, {"files": set(), "why": "", "outcome": "passed"})
        s["threads"] = set(threading.enumerate())
        current = t
        cov.switch_context(t)

    def pytest_runtest_logreport(self, report):
        t = prefix + report.nodeid
        if t in seen and report.outcome != "passed":
            seen[t]["outcome"] = report.outcome

    def pytest_runtest_logfinish(self, nodeid):
        global current
        s = seen.get(prefix + nodeid)
        if s is None:
            return
        if any(t not in s["threads"] and t.is_alive() for t in threading.enumerate()):
            s["why"] = "leaves a thread running"
        current = None
        cov.switch_context("")

    @pytest.hookimpl(hookwrapper=True, trylast=True)
    def pytest_runtestloop(self, session):
        """Writes the record once the tests ran, inside pytest-cov's own
        wrapper, which deletes its data after them."""
        done = yield
        if done.excinfo is not None:
            return  # stopped halfway
        try:
            self.write()
        except Exception as e:  # never the job's problem
            _say("no record of the tests: %s" % e)

    def write(self):
        import coverage

        if own is not None:
            own.stop()
        out = {t: {"files": _tracked(s["files"]), "why": s["why"], "outcome": s["outcome"]} for t, s in seen.items()}
        data = coverage.CoverageData(basename=os.path.join(DIR, "coverage-%d-%s" % (os.getpid(), os.urandom(4).hex())))
        data.update(cov.get_data())
        data.close()
        _dump("run", {"root": top, "coverage": os.path.basename(data.data_filename()), "loaded": _tracked(loaded), "tests": out})
        _helper("record", "-dir", DIR, "-root", top)


class Select:
    skipped = ()

    def pytest_collection_modifyitems(self, config, items):
        if not items:
            return
        if MODE == "select" and getattr(config.option, "cov_source", None):
            _say("every test runs: the job measures its coverage, which fewer tests would lower")
            return
        try:
            names = _helper("select", "-dir", DIR, "-root", top, input="\n".join(prefix + i.nodeid for i in items))
        except Exception as e:  # never the job's problem
            _say("every test runs: %s" % e)
            return
        skip = set(names.split("\n"))
        if MODE == "compare":
            self.skipped = skip
            return
        keep = [i for i in items if prefix + i.nodeid not in skip]
        gone = [i for i in items if prefix + i.nodeid in skip]
        if not keep:  # pytest fails a run of no tests
            keep, gone = gone[:1], gone[1:]
        if gone:
            config.hook.pytest_deselected(items=gone)
            items[:] = keep
            if not WORKER:
                _say("%d of %d tests skipped: the change can't affect them" % (len(gone), len(gone) + len(keep)))

    def pytest_runtest_logreport(self, report):
        t = prefix + report.nodeid
        if t in self.skipped and report.outcome == "failed":
            try:
                _dump("wrong", [t])
            except OSError:
                pass
