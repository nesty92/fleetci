package testhistory

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure Go, so fleetci builds without cgo
)

// Job is who ran the tests, by the forge's word and never the VM's.
type Job struct {
	Forge   string // "github" or "gitlab"
	Project string // owner/repo, or the full path
	Name    string
	ID      int64
	Ref     string
	// Trusted is set for the project's own code. The zero Job isn't: what
	// isn't known counts as a fork's.
	Trusted bool
	Ended   time.Time
}

// File is the history's SQLite database. Several processes may write one.
type File string

// keepJobs is how many jobs of each name the history keeps.
const keepJobs = 200

const schema = `
CREATE TABLE IF NOT EXISTS jobs (
	id INTEGER PRIMARY KEY, forge TEXT NOT NULL, project TEXT NOT NULL, name TEXT NOT NULL, job INTEGER NOT NULL,
	ref TEXT NOT NULL, trusted INTEGER NOT NULL, ended INTEGER NOT NULL, code TEXT NOT NULL, notes TEXT NOT NULL,
	chose TEXT NOT NULL, tests INTEGER NOT NULL, skipped INTEGER NOT NULL, wrong TEXT NOT NULL,
	UNIQUE (forge, project, job));
CREATE INDEX IF NOT EXISTS jobs_by_name ON jobs (forge, project, name, id);
CREATE TABLE IF NOT EXISTS tests (
	id INTEGER PRIMARY KEY, suite TEXT NOT NULL, name TEXT NOT NULL, file TEXT NOT NULL, UNIQUE (suite, name, file));
CREATE TABLE IF NOT EXISTS results (
	job INTEGER NOT NULL, test INTEGER NOT NULL, outcome TEXT NOT NULL, ms INTEGER NOT NULL,
	PRIMARY KEY (job, test)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS evidence (
	forge TEXT NOT NULL, project TEXT NOT NULL, name TEXT NOT NULL, at INTEGER NOT NULL, data BLOB NOT NULL,
	PRIMARY KEY (forge, project, name));
`

func (f File) open(write bool) (*sql.DB, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	if write {
		if err := os.MkdirAll(filepath.Dir(string(f)), 0o755); err != nil {
			return nil, err
		}
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
		q.Add("_txlock", "immediate")
	} else {
		if _, err := os.Stat(string(f)); err != nil {
			return nil, err
		}
		q.Add("mode", "ro")
	}
	return sql.Open("sqlite", "file:"+(&url.URL{Path: string(f)}).EscapedPath()+"?"+q.Encode())
}

// Keep adds a job's results, all or none. A job kept already stays as it
// is. A job without results is kept too, to show that it left no report.
func (f File) Keep(ctx context.Context, j Job, b Batch) error {
	if j.Forge == "" || j.Project == "" || j.ID == 0 {
		return errors.New("a job without a forge, project or id")
	}
	// SQLite waits its turn for all but the change of a new file to WAL,
	// which fails at once when two make it.
	for try := 1; ; try++ {
		err := f.keep(ctx, j, b)
		var locked interface{ Code() int }
		if try == 50 || !errors.As(err, &locked) || locked.Code()&0xff != sqliteBusy {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(10+rand.IntN(90)) * time.Millisecond):
		}
	}
}

const sqliteBusy = 5 // SQLITE_BUSY

func (f File) keep(ctx context.Context, j Job, b Batch) error {
	db, err := f.open(true)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("%s: %w", f, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := tx.ExecContext(ctx, `INSERT INTO jobs (forge, project, name, job, ref, trusted, ended, code, notes, chose, tests, skipped, wrong) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		j.Forge, j.Project, j.Name, j.ID, j.Ref, j.Trusted, j.Ended.Unix(), b.Code, strings.Join(b.Notes, "\n"),
		b.Choice.Mode, b.Choice.Tests, b.Choice.Skipped, strings.Join(b.Choice.Wrong, "\n"))
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return nil
	}
	id, err := r.LastInsertId()
	if err != nil {
		return err
	}
	name, err := tx.PrepareContext(ctx, `INSERT INTO tests (suite, name, file) VALUES (?,?,?) ON CONFLICT DO UPDATE SET file = file RETURNING id`)
	if err != nil {
		return err
	}
	res, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO results (job, test, outcome, ms) VALUES (?,?,?,?)`)
	if err != nil {
		return err
	}
	for _, x := range b.Results {
		var t int64
		if err := name.QueryRowContext(ctx, x.Suite, x.Name, x.File).Scan(&t); err != nil {
			return err
		}
		if _, err := res.ExecContext(ctx, id, t, string(x.Outcome), int64(x.Seconds*1000)); err != nil {
			return err
		}
	}
	// Older jobs of the name go, and then the tests no job has.
	old := `SELECT id FROM jobs WHERE forge = ?1 AND project = ?2 AND name = ?3 ORDER BY id DESC LIMIT -1 OFFSET ?4`
	if _, err := tx.ExecContext(ctx, `DELETE FROM results WHERE job IN (`+old+`)`, j.Forge, j.Project, j.Name, keepJobs); err != nil {
		return err
	}
	gone, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id IN (`+old+`)`, j.Forge, j.Project, j.Name, keepJobs)
	if err != nil {
		return err
	}
	if n, _ := gone.RowsAffected(); n > 0 && id%50 == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tests WHERE id NOT IN (SELECT test FROM results)`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Query picks what View has. Its zero value is everything.
type Query struct {
	Project string // part of it
	Test    string // part of its suite or name
	// AsOf is an earlier View's AsOf, to see what it saw; 0 is now.
	AsOf int64
	// Forks counts the results of forks and of jobs not known.
	Forks bool
}

// View is the history of each test, as of one point.
type View struct {
	AsOf  int64
	Tests []Test
	Jobs  []Seen
}

// Test is one test of one job, by the job's name.
type Test struct {
	Forge, Project, Job, Suite, Name, File string
	Runs, Failed                           int
	// Flaky is how many versions of the code it both passed and failed on.
	Flaky int
	// Failing is how many of its last runs failed, in a row up to now.
	Failing int
	// Took is the median of its passes.
	Took time.Duration
	Last time.Time
}

// Seen is a job's name, and whether its last run left a report.
type Seen struct {
	Forge, Project, Job string
	Runs, Tests         int
	Notes               string
	// Of the runs whose tests were chosen: how many, the tests they had and
	// those skipped, or that would be. Wrong are the tests that failed though
	// they would have been skipped, each "job test".
	Chosen, Had, Skipped int
	Wrong                []string
}

// ErrForgotten says an earlier View can't be given again: jobs it had are
// deleted.
var ErrForgotten = errors.New("that far back is no longer kept")

// Read gives the history, changing nothing. The same Query with the AsOf of
// an earlier View gives that View again, or ErrForgotten.
func (f File) Read(ctx context.Context, q Query) (View, error) {
	db, err := f.open(false)
	if errors.Is(err, fs.ErrNotExist) {
		return View{}, nil
	} else if err != nil {
		return View{}, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return View{}, err
	}
	defer func() { _ = tx.Rollback() }()
	v := View{AsOf: q.AsOf}
	if v.AsOf == 0 {
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) FROM jobs`).Scan(&v.AsOf); err != nil {
			return View{}, err
		}
	} else {
		// A job kept after it may have pushed out one it had.
		var full int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM jobs GROUP BY forge, project, name HAVING count(*) >= ? AND max(id) > ?)`, keepJobs, v.AsOf).Scan(&full); err != nil {
			return View{}, err
		}
		if full > 0 {
			return View{}, ErrForgotten
		}
	}
	const pick = ` WHERE j.id <= ?1 AND instr(j.project, ?2) > 0 AND (j.trusted OR ?3)`
	jobs, err := tx.QueryContext(ctx, `SELECT forge, project, name, runs, (SELECT count(*) FROM results WHERE job = last), (SELECT notes FROM jobs WHERE id = last), chosen, had, skipped, wrong
		FROM (SELECT j.forge, j.project, j.name, count(*) AS runs, max(j.id) AS last, sum(chose != '') AS chosen, sum(j.tests) AS had, sum(j.skipped) AS skipped,
			coalesce(group_concat(CASE WHEN wrong != '' THEN wrong END, char(10)), '') AS wrong FROM jobs j`+pick+` GROUP BY 1, 2, 3) ORDER BY 1, 2, 3`, v.AsOf, q.Project, q.Forks)
	if err != nil {
		return View{}, err
	}
	defer jobs.Close()
	for jobs.Next() {
		var s Seen
		var wrong string
		if err := jobs.Scan(&s.Forge, &s.Project, &s.Job, &s.Runs, &s.Tests, &s.Notes, &s.Chosen, &s.Had, &s.Skipped, &wrong); err != nil {
			return View{}, err
		}
		if wrong != "" {
			s.Wrong = strings.Split(wrong, "\n")
		}
		v.Jobs = append(v.Jobs, s)
	}
	if err := jobs.Err(); err != nil {
		return View{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT j.forge, j.project, j.name, t.suite, t.name, t.file, r.outcome, r.ms, j.code, j.ended
		FROM results r JOIN jobs j ON j.id = r.job JOIN tests t ON t.id = r.test`+pick+` AND (instr(t.suite, ?4) > 0 OR instr(t.name, ?4) > 0)
		ORDER BY 1, 2, 3, 4, 5, 6, j.id`, v.AsOf, q.Project, q.Forks, q.Test)
	if err != nil {
		return View{}, err
	}
	defer rows.Close()
	var cur Test
	var runs []run
	end := func() {
		if len(runs) > 0 {
			v.Tests = append(v.Tests, cur.judge(runs))
		}
	}
	for rows.Next() {
		var t Test
		var r run
		var ms, ended int64
		if err := rows.Scan(&t.Forge, &t.Project, &t.Job, &t.Suite, &t.Name, &t.File, &r.outcome, &ms, &r.code, &ended); err != nil {
			return View{}, err
		}
		r.took, r.ended = time.Duration(ms)*time.Millisecond, time.Unix(ended, 0)
		if t != cur {
			end()
			cur, runs = t, nil
		}
		runs = append(runs, r)
	}
	end()
	return v, rows.Err()
}

// run is one result of a test; a test's are oldest first.
type run struct {
	outcome Outcome
	code    string
	took    time.Duration
	ended   time.Time
}

func (t Test) judge(runs []run) Test {
	passed, failed := map[string]bool{}, map[string]bool{}
	var took []time.Duration
	flaky := 0
	for _, r := range runs {
		t.Last = r.ended
		switch r.outcome {
		case Skipped:
			continue
		case Failed:
			t.Failed++
			t.Failing++
			failed[r.code] = true
		case Passed:
			t.Failing = 0
			passed[r.code] = true
			took = append(took, r.took)
		case Flaky:
			t.Failing = 0
			if r.code == "" {
				flaky++
			}
			passed[r.code], failed[r.code] = true, true
		}
		t.Runs++
	}
	for c := range failed {
		if c != "" && passed[c] {
			flaky++
		}
	}
	t.Flaky = flaky
	if len(took) > 0 {
		slices.Sort(took)
		t.Took = took[len(took)/2]
	}
	return t
}

// Worst orders tests with the most of f first, those with none left out.
func Worst[N cmp.Ordered](tests []Test, f func(Test) N) []Test {
	var zero N
	var out []Test
	for _, t := range tests {
		if f(t) > zero {
			out = append(out, t)
		}
	}
	slices.SortStableFunc(out, func(a, b Test) int { return cmp.Compare(f(b), f(a)) })
	return out
}

// KeepEvidence keeps what a job's tests need, in place of what was kept of
// the job's name before. The caller has seen that the job ran the default
// branch's own code and passed.
func (f File) KeepEvidence(ctx context.Context, j Job, data []byte) error {
	db, err := f.open(true)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, schema); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT OR REPLACE INTO evidence (forge, project, name, at, data) VALUES (?,?,?,?,?)`, j.Forge, j.Project, j.Name, j.Ended.Unix(), data)
	return err
}

// Evidence is what the tests of the job's name need, nil when none is kept
// or it is older than since.
func (f File) Evidence(ctx context.Context, j Job, since time.Time) ([]byte, error) {
	db, err := f.open(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	defer db.Close()
	var data []byte
	err = db.QueryRowContext(ctx, `SELECT data FROM evidence WHERE forge = ? AND project = ? AND name = ? AND at >= ?`, j.Forge, j.Project, j.Name, since.Unix()).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return data, err
}
