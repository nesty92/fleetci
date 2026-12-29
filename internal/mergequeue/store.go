package mergequeue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"
	_ "modernc.org/sqlite"
)

// store keeps a queue's state, and what came of each change and run: the
// facts later decisions on the queue's design are to rest on.
type store interface {
	load(ctx context.Context, queue string) (*state, error)
	save(ctx context.Context, queue string, st *state) error
	left(ctx context.Context, queue string, i *item, why string, now time.Time)
	ran(ctx context.Context, queue string, i *item, p *path, with string, now time.Time)
}

const schema = `
CREATE TABLE IF NOT EXISTS queues (name TEXT PRIMARY KEY, state TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS changes (
	queue TEXT NOT NULL, id TEXT NOT NULL, number INTEGER NOT NULL, head TEXT NOT NULL, by TEXT NOT NULL,
	queued INTEGER NOT NULL, ended INTEGER NOT NULL, outcome TEXT NOT NULL, why TEXT NOT NULL,
	ahead INTEGER NOT NULL, bypass INTEGER NOT NULL, files TEXT NOT NULL,
	PRIMARY KEY (queue, id));
CREATE TABLE IF NOT EXISTS runs (
	queue TEXT NOT NULL, id TEXT NOT NULL, number INTEGER NOT NULL, on_top_of TEXT NOT NULL, tip TEXT NOT NULL, tree TEXT NOT NULL,
	started INTEGER NOT NULL, ended INTEGER NOT NULL, outcome TEXT NOT NULL, stale INTEGER NOT NULL, url TEXT NOT NULL,
	branch TEXT NOT NULL, PRIMARY KEY (queue, branch, started));
`

type sqlStore struct {
	db  *sql.DB
	log hclog.Logger
}

func openStore(ctx context.Context, file string, write bool, log hclog.Logger) (*sqlStore, error) {
	v := url.Values{"_pragma": {"busy_timeout(5000)"}}
	if write {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			return nil, err
		}
		v.Add("_pragma", "journal_mode(WAL)")
		// A landing is written down before it is made.
		v.Add("_pragma", "synchronous(FULL)")
		v.Set("_txlock", "immediate")
	} else {
		if _, err := os.Stat(file); err != nil {
			return nil, err
		}
		v.Set("mode", "ro")
	}
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: file}).EscapedPath()+"?"+v.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if write {
		if _, err := db.ExecContext(ctx, schema); err != nil {
			db.Close()
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	return &sqlStore{db, log}, nil
}

func (s *sqlStore) load(ctx context.Context, queue string) (*state, error) {
	st := &state{}
	var b []byte
	err := s.db.QueryRowContext(ctx, `SELECT state FROM queues WHERE name = ?`, queue).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	} else if err != nil {
		return nil, err
	}
	return st, json.Unmarshal(b, st)
}

func (s *sqlStore) save(ctx context.Context, queue string, st *state) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO queues VALUES (?, ?) ON CONFLICT DO UPDATE SET state = excluded.state`, queue, b)
	return err
}

// left and ran only inform: a queue goes on without them.
func (s *sqlStore) left(ctx context.Context, queue string, i *item, why string, now time.Time) {
	if _, err := s.db.ExecContext(context.WithoutCancel(ctx), `INSERT INTO changes VALUES (?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		queue, i.ID, i.Number, i.Head, i.By, i.Queued.Unix(), now.Unix(), string(i.State), why, len(i.Deps), i.Bypass, strings.Join(i.Files, "\n")); err != nil {
		s.log.Warn("what came of a change isn't kept", "err", err)
	}
}

func (s *sqlStore) ran(ctx context.Context, queue string, i *item, p *path, with string, now time.Time) {
	if _, err := s.db.ExecContext(context.WithoutCancel(ctx), `INSERT INTO runs VALUES (?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		queue, i.ID, i.Number, with, p.Commit, p.Tree, p.Started.Unix(), now.Unix(), string(p.Status), p.Stale, p.URL, p.Branch); err != nil {
		s.log.Warn("what came of a run isn't kept", "err", err)
	}
}

// Report is a queue as it is, and what came of it so far.
type Report struct {
	Name  string
	Error string // of the last round
	At    time.Time
	Open  []OpenChange

	Merged, Failed, Withdrawn, Bypassed int
	Median, Slowest5                    time.Duration // from queued to merged
	Runs, Wasted                        int           // wasted: stopped, or passed for a guess that was wrong
	RunTime                             time.Duration
}

// OpenChange is a change waiting, and its runs.
type OpenChange struct {
	Number int
	Title  string
	Since  time.Time
	Runs   []string
}

// Read reports on every queue in the file.
func Read(ctx context.Context, file string) ([]Report, error) {
	s, err := openStore(ctx, file, false, hclog.NewNullLogger())
	if err != nil {
		return nil, err
	}
	defer s.db.Close()
	rows, err := s.db.QueryContext(ctx, `SELECT name FROM queues ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []Report
	for _, n := range names {
		r, err := s.report(ctx, n)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *sqlStore) report(ctx context.Context, name string) (Report, error) {
	st, err := s.load(ctx, name)
	if err != nil {
		return Report{}, err
	}
	r := Report{Name: name, Error: st.Error, At: st.At}
	number := map[string]int{}
	for _, i := range st.Items {
		number[i.ID] = i.Number
	}
	for _, i := range st.Items {
		if !i.open() {
			continue
		}
		o := OpenChange{Number: i.Number, Title: i.Title, Since: i.Queued}
		for _, p := range i.Paths {
			if p.Conflict {
				continue
			}
			with := "alone"
			if b := p.Path.Base(); len(b) > 0 {
				with = "on top of"
				for _, id := range b {
					with += fmt.Sprintf(" #%d", number[id])
				}
			}
			o.Runs = append(o.Runs, with+": "+string(p.Status))
		}
		if len(o.Runs) == 0 && len(i.Paths) > 0 {
			o.Runs = []string{"conflicts with one ahead"}
		}
		r.Open = append(r.Open, o)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT outcome, ended - queued, bypass FROM changes WHERE queue = ?`, name)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	var waits []time.Duration
	for rows.Next() {
		var outcome string
		var secs int64
		var bypass bool
		if err := rows.Scan(&outcome, &secs, &bypass); err != nil {
			return r, err
		}
		switch outcome {
		case "succeeded":
			r.Merged++
			waits = append(waits, time.Duration(secs)*time.Second)
			if bypass {
				r.Bypassed++
			}
		case "failed":
			r.Failed++
		default:
			r.Withdrawn++
		}
	}
	if err := rows.Err(); err != nil {
		return r, err
	}
	rows.Close()
	if len(waits) > 0 {
		slices.Sort(waits)
		r.Median, r.Slowest5 = waits[len(waits)/2], waits[len(waits)*95/100]
	}
	var secs int64
	err = s.db.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(outcome = 'cancelled'), 0), coalesce(sum(ended - started), 0) FROM runs WHERE queue = ?`, name).Scan(&r.Runs, &r.Wasted, &secs)
	r.RunTime = time.Duration(secs) * time.Second
	return r, err
}
