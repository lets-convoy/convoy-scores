package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const daily = "no-way-back-daily-"

func (g *rig) clock(text string) {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", text, eastern)
	if err != nil {
		g.Fatal(err)
	}
	g.at = t
}
func (g *rig) try(day string, who, attempt int, with string) (int, string) {
	code, a := g.call("POST", "/runs", map[string]any{"board": daily + day, "player": player(who), "with": with, "attempt": attempt})
	run, _ := a["run"].(string)
	return code, run
}

// race drives four stages in real time and puts the time on the table.
func (g *rig) race(day string, who, attempt int, with, run string, value int64) (int, map[string]any) {
	for at := int64(0); at < value; at += 1000 {
		g.beat(run, at, false)
		g.wait(10)
	}
	g.beat(run, value, true)
	return g.post(daily+day, who, value, run, "with", with, "attempt", attempt)
}

func TestTries(t *testing.T) {
	g := start(t)
	g.clock("2027-01-15 12:00:00")
	const day = "2027-01-15"
	times := []int64{42000, 40000, 41000}
	for i, value := range times {
		code, run := g.try(day, 1, i+1, "Wagon")
		if code != 200 {
			t.Fatal("try", i+1, code)
		}
		if code, _ := g.try(day, 1, i+1, "Wagon"); code != 409 {
			t.Error("the same try began twice", code)
		}
		code, a := g.race(day, 1, i+1, "Wagon", run, value)
		if code != 200 || a["watched"] != true || a["best"] != float64(min(value, times[0], 40000+int64(1-min(i, 1))*2000)) {
			t.Error("try", i+1, code, a)
		}
		if code, _ := g.post(daily+day, 1, 39000, "", "with", "Wagon", "attempt", i+1); code != 422 {
			t.Error("one try gave two times", code)
		}
	}
	for _, n := range []int{4, 0, -1} {
		if code, _ := g.try(day, 1, n, "Wagon"); code != 400 {
			t.Error("try", n, code)
		}
		if code, _ := g.post(daily+day, 1, 39000, "", "with", "Wagon", "attempt", n); code != 400 {
			t.Error("a time from try", n, code)
		}
	}
	w, o := g.table(daily + day)
	if len(w) != 1 || len(o) != 0 {
		t.Fatal(w, o)
	}
	if r := w[0].(map[string]any); r["value"] != 40000.0 || r["with"] != "Wagon" || r["attempt"] != 2.0 {
		t.Error("the best time, with its vehicle and try", r)
	}
	// Taking your scores off doesn't give you more tries, and another player has their own.
	g.call("DELETE", "/scores", map[string]any{"player": player(1)})
	if code, _ := g.try(day, 1, 1, "Wagon"); code != 409 {
		t.Error("more tries after removing scores", code)
	}
	if code, _ := g.try(day, 2, 1, "Jeep"); code != 200 {
		t.Error("someone else's first try", code)
	}
}

func TestOneRunPerTry(t *testing.T) {
	g := start(t)
	g.clock("2027-01-15 12:00:00")
	const day = "2027-01-15"
	// A run can only vouch for the try it began with.
	_, one := g.try(day, 1, 1, "Van")
	if _, a := g.race(day, 1, 2, "Van", one, 40000); a["watched"] != false {
		t.Error("try 1's run vouched for try 2", a)
	}
	// The server never heard the start, because the player was offline. It's still a try, and only one.
	if code, a := g.post(daily+day, 2, 40000, "", "with", "Jeep", "attempt", 1); code != 200 || a["watched"] != false {
		t.Error("an offline try", code, a)
	}
	if code, _ := g.try(day, 2, 1, "Jeep"); code != 409 {
		t.Error("that try can't begin now", code)
	}
	// Sent twice, counted once.
	for range 2 {
		if code, a := g.post(daily+day, 3, 40000, "", "with", "Jeep", "attempt", 1, "id", "the-same-score-twice"); code != 200 || a["place"] != 1.0 {
			t.Error("a score sent twice", code, a)
		}
	}
}

func TestDays(t *testing.T) {
	g := start(t)
	g.clock("2027-01-15 23:57:00")
	for board, want := range map[string]int{
		"2027-01-15": 200, "2027-01-14": 409, "2027-01-16": 400, "2030-01-01": 400, "2026-12-31": 400, "2027-1-15": 400, "2027-02-30": 400, "": 400, "2027-01-15x": 400, "2027-01-15-1": 400,
	} {
		if code, _ := g.try(board, 1, 1, "Jeep"); code != want {
			t.Errorf("starting %q gives %d, not %d", board, code, want)
		}
	}
	if code, _ := g.call("POST", "/runs", map[string]any{"board": "no-way-back-daily", "player": player(1), "with": "Jeep", "attempt": 1}); code != 400 {
		t.Error("a table with no day", code)
	}
	// Going at midnight. It has half an hour.
	_, run := g.try("2027-01-15", 2, 1, "Jeep")
	_, slow := g.try("2027-01-15", 3, 1, "Jeep")
	if _, a := g.race("2027-01-15", 2, 1, "Jeep", run, 40000); a["watched"] != true {
		t.Error("a race over midnight", a)
	}
	if code, _ := g.try("2027-01-15", 4, 1, "Jeep"); code != 409 {
		t.Error("a race began after midnight", code)
	}
	if code, _ := g.try("2027-01-16", 4, 1, "Jeep"); code != 200 {
		t.Error("the new day", code)
	}
	g.clock("2027-01-16 00:29:50")
	if code, _ := g.post(daily+"2027-01-15", 4, 40000, "", "with", "Van", "attempt", 1); code != 200 {
		t.Error("29 minutes later", code)
	}
	g.wait(20)
	if code, a := g.post(daily+"2027-01-15", 3, 40000, slow, "with", "Jeep", "attempt", 1); code != 422 || a["error"] != "closed" {
		t.Error("half an hour later", code, a)
	}
	if w, o := g.table(daily + "2027-01-15"); len(w) != 1 || len(o) != 1 {
		t.Error("the table can still be read", w, o)
	}
	if code, _ := g.call("GET", "/scores?board="+daily+"2027-01-17", nil); code != 404 {
		t.Error("tomorrow's table", code)
	}
	// Two days a year aren't 24 hours long.
	for day, hours := range map[string]float64{"2027-03-14": 23, "2027-11-07": 25, "2028-02-29": 24, "2027-12-31": 24} {
		from, _ := time.ParseInLocation(time.DateOnly, day, eastern)
		if dayEnd(day).Sub(from).Hours() != hours || dayOf(dayEnd(day).Add(-time.Second)) != day || dayOf(dayEnd(day)) == day {
			t.Error(day, dayEnd(day))
		}
	}
}

func TestVehicles(t *testing.T) {
	g := start(t)
	g.clock("2027-01-15 12:00:00")
	const stage = "no-way-back-cottonwood"
	for i, c := range []struct {
		board, with string
		attempt     int
		want        int
	}{
		{stage, "", 0, 200}, {stage, "Van", 0, 200}, {stage, "Tank", 0, 400}, {stage, "Van", 1, 400}, {"convoy", "Van", 0, 400}, {"convoy", "", 0, 200},
		{daily + "2027-01-15", "", 1, 400}, {daily + "2027-01-15", "<b>", 1, 400},
	} {
		if code, _ := g.call("POST", "/runs", map[string]any{"board": c.board, "player": player(i), "with": c.with, "attempt": c.attempt}); code != c.want {
			t.Error("start", c, code)
		}
		if code, _ := g.post(c.board, i, 40000, "", "with", c.with, "attempt", c.attempt); code != c.want {
			t.Error("post", c, code)
		}
	}
	// A better time brings its vehicle with it. A worse one doesn't.
	g.post(stage, 1, 9000, "", "with", "Jeep")
	g.post(stage, 1, 9500, "", "with", "Pickup")
	_, o := g.table(stage)
	if r := o[0].(map[string]any); r["with"] != "Jeep" || r["value"] != 9000.0 || r["attempt"] != nil {
		t.Error(r)
	}
}

func TestDaysAreTidied(t *testing.T) {
	g := start(t)
	g.clock("2027-01-15 12:00:00")
	_, run := g.try("2027-01-15", 1, 1, "Jeep")
	g.race("2027-01-15", 1, 1, "Jeep", run, 40000)
	for i := range keepOld + 30 {
		g.s.scores.db.Exec("INSERT INTO scores (board, watched, player, value, name, at) VALUES (?, 0, ?, ?, 'ABC', 0)", daily+"2027-01-15", fmt.Sprint(i), 40000+i)
	}
	count := func(what string) (n int) { g.s.scores.db.QueryRow("SELECT count(*) FROM " + what).Scan(&n); return }
	g.clock("2027-01-16 12:00:00")
	g.run("convoy", 5)
	if count("scores") != keepOld+31 || count("tries") != 1 {
		t.Error("yesterday was tidied too soon", count("scores"), count("tries"))
	}
	g.clock("2027-01-18 12:00:00")
	g.run("convoy", 5)
	if n := count("scores WHERE watched = 0"); n != keepOld || count("scores WHERE watched = 1") != 1 || count("tries") != 0 {
		t.Error("an old day", n, count("tries"))
	}
	var worst int
	if g.s.scores.db.QueryRow("SELECT max(value) FROM scores WHERE watched = 0").Scan(&worst); worst != 40000+keepOld-1 {
		t.Error("the wrong ones went", worst)
	}
}

// A file from the server before this one: nothing is lost but the No Way Back tables, and those are copied first.
func TestOldFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "scores.db")
	db, err := sql.Open("sqlite", "file:"+file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE runs (id TEXT PRIMARY KEY, board TEXT NOT NULL, player TEXT NOT NULL, started INT NOT NULL, seen INT NOT NULL,
			value INT NOT NULL, unheard INT NOT NULL, tokens REAL NOT NULL, done INT NOT NULL, doubt TEXT NOT NULL) WITHOUT ROWID;
		CREATE TABLE scores (board TEXT NOT NULL, watched INT NOT NULL, player TEXT NOT NULL, value INT NOT NULL, name TEXT NOT NULL,
			at INT NOT NULL, hidden INT NOT NULL DEFAULT 0, PRIMARY KEY (board, watched, player)) WITHOUT ROWID;
		INSERT INTO scores VALUES ('convoy', 1, 'a', 900, 'JOE', 5, 0), ('convoy', 0, 'b', 800, 'KIT', 5, 1), ('no-way-back-cottonwood', 1, 'a', 7000, 'JOE', 5, 0);
		INSERT INTO runs VALUES ('r', 'supply-line-gorge', 'a', 1, 1, 0, 0, 0, 0, ''), ('q', 'no-way-back-cottonwood', 'a', 1, 1, 0, 0, 0, 0, '');`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	rows := func(s *sql.DB, what string) (n int) { s.QueryRow("SELECT count(*) FROM " + what).Scan(&n); return }
	for i := range 3 { // The second and third starts mustn't empty anything again.
		s, err := OpenScores(file)
		if err != nil {
			t.Fatal(err)
		}
		if rows(s.db, "scores WHERE board = 'convoy' AND used = '' AND attempt = 0") != 2 || rows(s.db, "runs WHERE board != 'no-way-back-cottonwood'") != 1 {
			t.Error("something else was lost, start", i+1)
		}
		if rows(s.db, "scores WHERE board GLOB 'no-way-*'") != i {
			t.Error("the No Way Back tables, start", i+1)
		}
		// What the server before this one writes, in case we go back to it
		if _, err := s.db.Exec("INSERT INTO scores (board, watched, player, value, name, at, hidden) VALUES ('no-way-back-cinder', 1, ?, 9000, 'NEW', 5, 0)", fmt.Sprint("n", i)); err != nil {
			t.Error(err)
		}
		if _, err := s.db.Exec("INSERT OR REPLACE INTO runs VALUES ('z', 'convoy', 'a', 1, 1, 0, 0, 0, 0, '')"); err != nil {
			t.Error(err)
		}
		s.db.Exec("DELETE FROM runs WHERE id = 'z'")
		s.Close()
	}
	old, _ := sql.Open("sqlite", "file:"+filepath.Join(dir, "scores-before-reset.db"))
	defer old.Close()
	if rows(old, "scores") != 3 || rows(old, "scores WHERE board GLOB 'no-way-*' AND value = 7000") != 1 {
		t.Error("the copy", rows(old, "scores"))
	}
	// Even when the copy can't be made, the server starts, and nothing is emptied.
	db, _ = sql.Open("sqlite", "file:"+file)
	db.Exec("PRAGMA user_version = 0")
	db.Close()
	os.Remove(filepath.Join(dir, "scores-before-reset.db"))
	os.MkdirAll(filepath.Join(dir, "scores-before-reset.db.part", "in the way"), 0o700)
	s, err := OpenScores(file)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rows(s.db, "scores WHERE board GLOB 'no-way-*'") != 3 {
		t.Error("emptied without a copy")
	}
}
