package main

import (
	"bytes"
	"compress/flate"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math/rand"
	"net/http"
	"strings"
	"testing"
)

// Something with the shape of a race: what it was, then its stages.
func race(seed, stages, size int, squeezed bool) string {
	r, plain := rand.New(rand.NewSource(int64(seed))), []byte{}
	part := func(b []byte) { plain = append(binary.AppendUvarint(plain, uint64(len(b))), b...) }
	part(make([]byte, 20))
	for range stages {
		b := append([]byte{5}, "ridge"...)
		for range size {
			b = append(b, byte(r.Intn(256)))
		}
		part(b)
	}
	return wrap(plain, squeezed)
}
func wrap(plain []byte, squeezed bool) string {
	out := bytes.NewBufferString("NWR\x01")
	if !squeezed {
		out.WriteByte(0)
		out.Write(plain)
	} else {
		out.WriteByte(1)
		w, _ := flate.NewWriter(out, 1)
		w.Write(plain)
		w.Close()
	}
	return base64.StdEncoding.EncodeToString(out.Bytes())
}
func (g *rig) save(data string) (int, map[string]any) {
	return g.call("POST", "/replays", map[string]any{"game": "no-way-back", "data": data})
}
func plainOf(t *testing.T, a any) string {
	b, err := base64.StdEncoding.DecodeString(a.(string))
	if err != nil || b[4] != 1 {
		t.Fatal("it should come back squeezed", err)
	}
	var out bytes.Buffer
	if _, err = out.ReadFrom(flate.NewReader(bytes.NewReader(b[5:]))); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestReplay(t *testing.T) {
	g := start(t)
	for _, squeezed := range []bool{true, false} {
		code, a := g.save(race(1, 4, 9000, squeezed))
		if code != 200 || len(a["code"].(string)) != 6 {
			t.Fatal(code, a)
		}
		for _, c := range []string{a["code"].(string), strings.ToLower(a["code"].(string))} {
			code, b := g.call("GET", "/replays/"+c, nil)
			if code != 200 || b["game"] != "no-way-back" {
				t.Fatal(code, b)
			}
			raw, _ := base64.StdEncoding.DecodeString(race(1, 4, 9000, false))
			if plainOf(t, b["data"]) != string(raw[5:]) {
				t.Fatal("it came back changed")
			}
		}
	}
	// The same race twice is one replay. Another race is another.
	_, a := g.save(race(1, 4, 9000, true))
	_, b := g.save(race(1, 4, 9000, false))
	_, c := g.save(race(2, 4, 9000, true))
	if a["code"] != b["code"] || a["code"] == c["code"] {
		t.Fatal(a, b, c)
	}
	var rows, views int
	g.s.replays.db.QueryRow("SELECT COUNT(*), SUM(views) FROM replays").Scan(&rows, &views)
	if rows != 2 || views != 4 {
		t.Fatal(rows, views)
	}
	for _, c := range []string{"ZZZZZZ", "abc", "OOOOOO", "%27%20OR%201", strings.Repeat("B", 500)} {
		if code, a := g.call("GET", "/replays/"+c, nil); code != 404 || a["error"] != "no such replay" {
			t.Fatal(c, code, a)
		}
	}
}

func TestReplayShape(t *testing.T) {
	g := start(t)
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	head := append([]byte{20}, make([]byte, 20)...)
	bad := map[string]string{
		"nothing": "", "not base64": "<script>", "another file": b64("GIF89a and then some"), "no version": b64("NWR\x00\x00" + string(head)), "an odd kind": b64("NWR\x01\x07" + string(head)),
		"a broken squeeze": b64("NWR\x01\x01rubbish that isn't squeezed"), "no stages": race(1, 0, 0, true), "too many stages": race(1, 7, 10, true),
		"a part past the end":         wrap(append(head[:21:21], 200, 5, 1), true),
		"an empty part":               wrap(append(head[:21:21], 0, 0, 0), true),
		"a stage with no name":        wrap(append(head[:21:21], 3, 0, 1, 1), true),
		"a stage with an odd name":    wrap(append(head[:21:21], append([]byte{9, 8}, "<b>hi</b>"[:8]...)...), true),
		"a giant that squeezes small": wrap(append(head[:21:21], make([]byte, 20<<20)...), true),
	}
	for name, data := range bad {
		if code, a := g.save(data); code != 400 || a["error"] != "not a replay" {
			t.Error(name, code, a)
		}
	}
	if code, _ := g.call("POST", "/replays", map[string]any{"game": "chess", "data": race(1, 1, 10, true)}); code != 400 {
		t.Error("another game", code)
	}
	if code, _ := g.call("POST", "/replays", map[string]any{"game": "no-way-back", "data": race(1, 1, 10, true), "name": "Sam"}); code != 400 {
		t.Error("a name was let in", code)
	}
	if code, a := g.save(race(1, 5, 40000, true)); code != 413 {
		t.Error("too big to keep", code, a)
	}
	if code, a := g.save(strings.Repeat("A", replaySent)); code != 413 {
		t.Error("too big to read", code, a)
	}
	var rows int
	if g.s.replays.db.QueryRow("SELECT COUNT(*) FROM replays").Scan(&rows); rows != 0 {
		t.Fatal(rows, "bad ones were kept")
	}
	// Whatever is stuck on after the end is dropped
	raw, _ := base64.StdEncoding.DecodeString(race(3, 1, 100, true))
	_, a := g.save(b64(string(raw) + "a secret message"))
	_, b := g.save(race(3, 1, 100, true))
	if a["code"] == nil || a["code"] != b["code"] {
		t.Fatal(a, b)
	}
}

func TestReplayRoom(t *testing.T) {
	g := start(t)
	g.s.replays.room = 25000
	_, first := g.save(race(1, 1, 10000, true))
	g.save(race(2, 1, 10000, true))
	if code, a := g.save(race(3, 1, 10000, true)); code != 409 || a["error"] != "full" {
		t.Fatal(code, a)
	}
	// Full means no new ones. The old ones stay until nobody has watched them for a year.
	g.wait(300 * 24 * 3600)
	if code, _ := g.save(race(4, 1, 10000, true)); code != 409 {
		t.Fatal("something was thrown away early", code)
	}
	if code, _ := g.call("GET", "/replays/"+first["code"].(string), nil); code != 200 {
		t.Fatal("an old one has gone", code)
	}
	g.wait(66 * 24 * 3600) // The second is now unwatched for 366 days, and makes room
	if code, a := g.save(race(4, 1, 10000, true)); code != 200 {
		t.Fatal(code, a)
	}
}

func TestReplayYear(t *testing.T) {
	g, day := start(t), 24*3600.0
	codes := []string{}
	for i := range 3 {
		_, a := g.save(race(i, 1, 2000, true))
		codes = append(codes, a["code"].(string))
	}
	there := func(want ...string) {
		t.Helper()
		rows, _ := g.s.replays.db.Query("SELECT code FROM replays ORDER BY id")
		defer rows.Close()
		got := []string{}
		for rows.Next() {
			var c string
			rows.Scan(&c)
			got = append(got, c)
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatal(got, want)
		}
	}
	g.wait(364 * day)
	g.call("GET", "/replays/"+codes[0], nil) // Watched
	g.save(race(1, 1, 2000, true))           // Shared again
	there(codes...)
	g.wait(2 * day)
	g.call("GET", "/replays/ZZZZZZ", nil)
	g.call("GET", "/replays/"+codes[0], nil)
	there(codes[0], codes[1])
	if code, a := g.call("GET", "/replays/"+codes[2], nil); code != 404 || a["error"] != "no such replay" {
		t.Fatal(code, a)
	}
	// An old one goes even when the person asking is the first in a year
	g.wait(400 * day)
	if code, _ := g.call("GET", "/replays/"+codes[1], nil); code != 404 {
		t.Fatal(code)
	}
	there()
}

func TestReplayLimit(t *testing.T) {
	g := start(t)
	last := 0
	for i := range 12 {
		b, _ := json.Marshal(map[string]any{"game": "no-way-back", "data": race(i, 1, 100, true)})
		r, _ := http.NewRequest("POST", g.web.URL+"/replays", bytes.NewReader(b))
		r.Header.Set("Origin", site)
		r.Header.Set("X-Forwarded-For", "51.9.9.9")
		a, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		a.Body.Close()
		if last = a.StatusCode; last != 200 && i < 10 {
			t.Fatal(i, last)
		}
	}
	if last != 429 {
		t.Fatal("nothing stopped the flood", last)
	}
}
