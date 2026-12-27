package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // the container has no list of time zones
)

// Some games have a new table every day, such as No Way Back's Today's race. One entry in boards.json, with a `first`
// day, stands for all of them: `no-way-back-daily` gives `no-way-back-daily-2027-01-15`. Days change at midnight in New York.
//
// Each player has a few tries a day, and each try can put one time on the table. This counts browsers, not people:
// someone who clears theirs gets more. Stopping that would take accounts.

const (
	dayGrace  = 30 * time.Minute // for a race that was going on at midnight
	clockSlop = 2 * time.Minute  // players' clocks aren't exactly right
	keepOld   = 100              // how many rows are kept once a day is over
)

var eastern = func() *time.Location {
	l, err := time.LoadLocation("America/New_York")
	if err != nil {
		panic(err)
	}
	return l
}()

func dayOf(t time.Time) string { return t.In(eastern).Format(time.DateOnly) }

// When the day after this one begins. AddDate knows that some days have 23 or 25 hours.
func dayEnd(day string) time.Time {
	t, _ := time.ParseInLocation(time.DateOnly, day, eastern)
	return t.AddDate(0, 0, 1)
}

// board finds a table by name, or answers nil. A day's table is there from that day on.
func (s *Scores) board(id string) *Board {
	if b := s.byID[id]; b != nil {
		return b
	}
	for _, b := range s.boards {
		day, ok := strings.CutPrefix(id, b.ID+"-")
		if b.First == "" || !ok {
			continue
		}
		t, err := time.Parse(time.DateOnly, day)
		if err != nil || day < b.First || day > dayOf(s.now().Add(clockSlop)) {
			return nil
		}
		one := *b
		one.ID, one.Name, one.Day = id, b.Name+", "+t.Format("January 2, 2006"), day
		return &one
	}
	return nil
}

func (b *Board) mayStart(now time.Time) bool {
	return b.Day == "" || now.Before(dayEnd(b.Day).Add(clockSlop))
}
func (b *Board) open(now time.Time) bool {
	return b.Day == "" || now.Before(dayEnd(b.Day).Add(dayGrace))
}

// What it was played with, and which try it was. Pages from before this was asked say nothing, which is fine.
func (b *Board) takes(with string, attempt int) bool {
	if with != "" && !slices.Contains(b.With, with) {
		return false
	}
	if b.Tries == 0 {
		return attempt == 0
	}
	return with != "" && attempt >= 1 && attempt <= b.Tries
}

// useTry spends one of a player's tries when a run starts. False means it was already spent.
func (s *Scores) useTry(b *Board, player string, attempt int, run string) (bool, error) {
	r, err := s.db.Exec("INSERT OR IGNORE INTO tries (board, player, attempt, run) VALUES (?, ?, ?, ?)", b.ID, player, attempt, run)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}

// tryRun says which run a try began with, and if it can still give a score: each one gives one. The start may never have
// reached us, if the player was offline, and that's fine.
func (s *Scores) tryRun(b *Board, player string, attempt int) (run string, ok bool, err error) {
	var posted bool
	err = s.db.QueryRow("SELECT run, posted FROM tries WHERE board = ? AND player = ? AND attempt = ?", b.ID, player, attempt).Scan(&run, &posted)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return run, err == nil && !posted, err
}
func (s *Scores) endTry(b *Board, player string, attempt int) error {
	_, err := s.db.Exec("INSERT INTO tries (board, player, attempt, run, posted) VALUES (?, ?, ?, '', 1) ON CONFLICT DO UPDATE SET posted = 1", b.ID, player, attempt)
	return err
}

// tidyDays clears up after days that are over. Their tables stay.
func (s *Scores) tidyDays(b *Board, now time.Time) {
	over := b.ID + "-" + dayOf(now.Add(-24*time.Hour)) // the last day that could still have something to come
	mine := b.ID + "-????-??-??"
	s.db.Exec("DELETE FROM runs WHERE board GLOB ? AND seen < ?", mine, now.Add(-24*time.Hour).UnixMilli())
	s.db.Exec("DELETE FROM tries WHERE board GLOB ? AND board < ?", mine, over)
	q, err := s.db.Query("SELECT board FROM scores WHERE board GLOB ? GROUP BY board, watched HAVING count(*) > ?", mine, keepOld)
	if err != nil {
		return
	}
	var full []string
	for q.Next() {
		var id string
		if q.Scan(&id) == nil {
			full = append(full, id)
		}
	}
	q.Close()
	for _, id := range full {
		one := *b
		one.ID = id
		if id < over {
			s.trim(&one, keepOld)
		} else {
			s.trim(&one, keepRows)
		}
	}
}

// ---------- Changes to the file, made once when the server starts ----------

func (s *Scores) update(file string) error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS tries (board TEXT NOT NULL, player TEXT NOT NULL, attempt INT NOT NULL, run TEXT NOT NULL,
		posted INT NOT NULL DEFAULT 0, PRIMARY KEY (board, player, attempt)) WITHOUT ROWID`); err != nil {
		return err
	}
	// New columns have a default and go last, so an earlier version of the server can still use the file.
	for name, kind := range map[string]string{"used": "TEXT NOT NULL DEFAULT ''", "attempt": "INT NOT NULL DEFAULT 0"} {
		var n int
		if err := s.db.QueryRow("SELECT count(*) FROM pragma_table_info('scores') WHERE name = ?", name).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := s.db.Exec("ALTER TABLE scores ADD COLUMN " + name + " " + kind); err != nil {
				return err
			}
		}
	}
	// If this goes wrong the server still has to start: it introduces players too. It tries again next time.
	if err := s.startOver(file); err != nil {
		log.Print("The No Way Back tables weren't emptied: ", err)
	}
	return nil
}

// No Way Back's stages were timed on easier roads before December 27, 2026, so its tables begin again, once. Everything
// from before is kept in a file beside this one.
func (s *Scores) startOver(file string) error {
	var version, n int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version >= 1 {
		return err
	}
	if err := s.db.QueryRow("SELECT count(*) FROM scores WHERE board GLOB 'no-way-back-*'").Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		copied := strings.TrimSuffix(file, ".db") + "-before-reset.db"
		if _, err := os.Stat(copied); errors.Is(err, os.ErrNotExist) {
			os.Remove(copied + ".part")
			if _, err := s.db.Exec("VACUUM INTO ?", copied+".part"); err != nil {
				return err
			}
			if err := os.Rename(copied+".part", copied); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	t, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer t.Rollback()
	for _, do := range []string{"DELETE FROM scores WHERE board GLOB 'no-way-back-*'", "DELETE FROM runs WHERE board GLOB 'no-way-back-*'", "PRAGMA user_version = 1"} {
		if _, err := t.Exec(do); err != nil {
			return fmt.Errorf("%s: %w", do, err)
		}
	}
	if err := t.Commit(); err != nil {
		return err
	}
	if n > 0 {
		log.Printf("Emptied the No Way Back tables: %d scores, all kept in %s-before-reset.db", n, strings.TrimSuffix(file, ".db"))
	}
	return nil
}
