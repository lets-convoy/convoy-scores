package main

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Shared replays: a game sends one and gets a short code back, and anyone with the code can watch it.
//
// The server never plays a replay. It checks that the data has the right shape and is a sensible size, and keeps it. The game
// checks every number before using it. Replays carry no names, and we keep nothing about who sent one.
//
// They live in a file of their own, so however many there are, the scores stay small and easy to copy.
const (
	replaySent   = 900 << 10            // The most text in one upload. A long race that the browser couldn't squeeze is about 600 KB
	replayPlain  = 1 << 20              // Unsqueezed
	replayStored = 160 << 10            // Squeezed. A four-stage race is about 55 KB
	replayRoom   = 500 << 20            // All of them together. When it's full, new ones are refused, and the old ones stay
	replayUnseen = 365 * 24 * time.Hour // One that nobody has watched or shared for this long is removed
	replayStages = 6
)

// Easy to read out and type: no 0 or O, no 1, I or L, and no vowels, so no code is a rude word.
const replayLetters = "23456789BCDFGHJKMNPQRSTVWXYZ"
const replayCode = 6

// Which games have replays, and the letters theirs begin with.
var replayGames = map[string]string{"no-way-back": "NWR"}

type Replays struct {
	db    *sql.DB
	now   func() time.Time
	room  int64
	mu    sync.Mutex // One is stored at a time, so the room left can't be spent twice
	unzip chan struct{}
	tidy  time.Time // When the old ones were last cleared out
}

func OpenReplays(file string) (*Replays, error) {
	db, err := sql.Open("sqlite", "file:"+file+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// seen is when it was last watched or shared. It decides when one is removed. views is only for us to look at.
	if _, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS replays (id INTEGER PRIMARY KEY, code TEXT NOT NULL UNIQUE, game TEXT NOT NULL, same BLOB NOT NULL UNIQUE, data BLOB NOT NULL,
			size INT NOT NULL, made INT NOT NULL, seen INT NOT NULL, views INT NOT NULL DEFAULT 0);
		CREATE INDEX IF NOT EXISTS replays_size ON replays (size);
		CREATE INDEX IF NOT EXISTS replays_seen ON replays (seen);`); err != nil {
		db.Close()
		return nil, err
	}
	return &Replays{db: db, now: time.Now, room: replayRoom, unzip: make(chan struct{}, 2)}, nil
}
func (r *Replays) Close() { r.db.Close() }

// Removes the replays nobody has watched or shared for a year. Once a day is plenty, so this is called whenever one is stored or asked for.
func (s *Replays) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Sub(s.tidy) < 24*time.Hour {
		return
	}
	s.tidy = now
	a, err := s.db.Exec("DELETE FROM replays WHERE seen < ?", now.Add(-replayUnseen).UnixMilli())
	if err != nil {
		log.Println("clearing old replays:", err)
	} else if n, _ := a.RowsAffected(); n > 0 {
		log.Println("removed", n, "replays nobody has watched for a year")
	}
}

var errReplay = errors.New("not a replay")

// A replay is three letters for the game, a version, whether it's squeezed, and then its parts: what the race was, and one for
// each stage. Every part starts with its length, so its shape can be checked here without knowing what's inside, and a new
// version of the game's format needs no change here.
func checkReplay(game string, b []byte) ([]byte, error) {
	mark := replayGames[game]
	if mark == "" || len(b) < 8 || string(b[:3]) != mark || b[3] < 1 || b[3] > 99 || b[4] > 1 {
		return nil, errReplay
	}
	plain := b[5:]
	if b[4] == 1 {
		var err error
		if plain, err = io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(b[5:])), replayPlain+1)); err != nil {
			return nil, errReplay
		}
	}
	if len(plain) > replayPlain {
		return nil, errReplay
	}
	parts := 0
	for left := plain; len(left) > 0; parts++ {
		n, k := binary.Uvarint(left)
		if k <= 0 || k > 4 || n < 1 || n > uint64(len(left)-k) || parts > replayStages {
			return nil, errReplay
		}
		part := left[k : k+int(n)]
		// Each stage starts with its name, in small letters
		if parts > 0 && (int(part[0]) < 1 || int(part[0]) > 48 || len(part) <= int(part[0]) || strings.Trim(string(part[1:1+part[0]]), "abcdefghijklmnopqrstuvwxyz0123456789-") != "") {
			return nil, errReplay
		}
		left = left[k+int(n):]
	}
	if parts < 2 {
		return nil, errReplay
	}
	// Squeezed again here, so it's always done well and nothing can hide behind the end
	out := bytes.NewBuffer([]byte{b[0], b[1], b[2], b[3], 1})
	w, _ := flate.NewWriter(out, flate.BestCompression)
	w.Write(plain)
	w.Close()
	return out.Bytes(), nil
}

// POST /replays keeps one, and answers with its code.
func (s *Replays) Save(limits *Limits) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !limits.Allow("replay", caller(r), 1.0/60, 10) {
			refuse(w, http.StatusTooManyRequests, "slow down")
			return
		}
		var in struct{ Game, Data string }
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, replaySent))
		d.DisallowUnknownFields()
		if err := d.Decode(&in); err != nil || d.More() {
			var big *http.MaxBytesError
			if errors.As(err, &big) {
				refuse(w, http.StatusRequestEntityTooLarge, "too big")
			} else {
				refuse(w, http.StatusBadRequest, "unreadable")
			}
			return
		}
		b, err := base64.StdEncoding.DecodeString(in.Data)
		if err == nil {
			s.unzip <- struct{}{}
			b, err = checkReplay(in.Game, b)
			<-s.unzip
		}
		if err != nil {
			refuse(w, http.StatusBadRequest, "not a replay")
			return
		}
		if len(b) > replayStored {
			refuse(w, http.StatusRequestEntityTooLarge, "too big")
			return
		}
		s.clear()
		code, status, why := s.keep(in.Game, b)
		if why != "" {
			refuse(w, status, why)
			return
		}
		reply(w, map[string]any{"code": code})
	}
}

func (s *Replays) keep(game string, b []byte) (code string, status int, why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum, now := sha256.Sum256(b), s.now().UnixMilli()
	// The very same race again gets the same code, so sending it over and over fills nothing
	switch err := s.db.QueryRow("SELECT code FROM replays WHERE same = ?", sum[:]).Scan(&code); {
	case err == nil:
		s.db.Exec("UPDATE replays SET seen = ? WHERE code = ?", now, code) // Someone is about to pass it on
		return code, 0, ""
	case !errors.Is(err, sql.ErrNoRows):
		return "", http.StatusInternalServerError, "replays"
	}
	var used int64
	if s.db.QueryRow("SELECT COALESCE(SUM(size), 0) FROM replays").Scan(&used) != nil {
		return "", http.StatusInternalServerError, "replays"
	}
	if used+int64(len(b)) > s.room {
		return "", http.StatusConflict, "full" // Not a 500, which tells the games the whole server is down
	}
	for range 5 {
		code = newCode()
		a, err := s.db.Exec("INSERT INTO replays (code, game, same, data, size, made, seen) VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (code) DO NOTHING", code, game, sum[:], b, len(b), now, now)
		if err != nil {
			break
		}
		if n, _ := a.RowsAffected(); n == 1 {
			return code, 0, ""
		}
	}
	return "", http.StatusInternalServerError, "replays"
}

func newCode() string {
	var out []byte
	for len(out) < replayCode {
		if b := int(randomBytes(1)[0]); b < 256/len(replayLetters)*len(replayLetters) { // Every letter as likely as the next
			out = append(out, replayLetters[b%len(replayLetters)])
		}
	}
	return string(out)
}

// GET /replays/{code} gives it back. Small letters are fine.
func (s *Replays) Find(limits *Limits) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !limits.Allow("replays", caller(r), 0.5, 30) {
			refuse(w, http.StatusTooManyRequests, "slow down")
			return
		}
		code := strings.ToUpper(r.PathValue("code"))
		if len(code) != replayCode || strings.Trim(code, replayLetters) != "" {
			refuse(w, http.StatusNotFound, "no such replay")
			return
		}
		s.clear()
		var game string
		var data []byte
		switch err := s.db.QueryRow("SELECT game, data FROM replays WHERE code = ?", code).Scan(&game, &data); {
		case errors.Is(err, sql.ErrNoRows):
			refuse(w, http.StatusNotFound, "no such replay")
			return
		case err != nil:
			refuse(w, http.StatusInternalServerError, "replays")
			return
		}
		s.db.Exec("UPDATE replays SET seen = ?, views = views + 1 WHERE code = ?", s.now().UnixMilli(), code)
		reply(w, map[string]any{"game": game, "data": base64.StdEncoding.EncodeToString(data)})
	}
}
