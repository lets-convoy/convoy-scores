package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Clocks runs the online games that only send what people press. A room closes a tick 30 times a second and sends everyone
// the same inputs in the same order. It never waits, and it knows nothing about any game: an input is one number a seat.
// Every device works out the game from those. assets/rewind.js in the games has the other end, and the same clock in
// JavaScript for when this server is down: keep them in step.
const (
	tickRate     = 30
	ahead        = 45 // the furthest past the next tick an input can be asked for
	compare      = 60 // ticks between devices comparing notes
	again        = 90 // the most ticks sent again at once
	maxRooms     = 200
	maxSeats     = 8
	maxInputs    = 600                // waiting in one room
	maxTicks     = tickRate * 60 * 20 // a room closes after 20 minutes
	maxClockEach = 24                 // connections from one household
	maxTickMsg   = 256
	patience     = 8 * time.Second         // for everyone to arrive, then it starts without them
	empty        = 30 * time.Second        // kept for someone to come back to
	quiet        = 1500 * time.Millisecond // without a word, and nobody is at that seat
)

type closedTick struct {
	N    int      `json:"n"`
	In   [][2]int `json:"c,omitempty"` // seat and its new input
	Came []int    `json:"j,omitempty"`
	Went []int    `json:"g,omitempty"`
}

type asked struct{ seat, input, at int }

type seat struct {
	key  string
	out  chan []byte // nil while nobody is there
	stop context.CancelFunc

	hidden, driving bool // Looking elsewhere, and whether we've said someone is there
	heard           time.Time
	latest          int          // the tick of the newest input, so a copy that comes late by the other way is ignored
	fast            func([]byte) // the data channel, if there is one (channel.go)
}

// Says so when somebody takes their hands off a seat, or puts them back: there, looking, and heard from lately.
// The caller holds the lock.
func (r *room) settle(i int, now time.Time) {
	s := &r.seats[i]
	is := s.out != nil && !s.hidden && now.Sub(s.heard) < quiet
	if is == s.driving {
		return
	}
	s.driving = is
	if is {
		r.came = append(r.came, i)
		return
	}
	keep := r.queue[:0]
	for _, q := range r.queue {
		if q.seat != i {
			keep = append(keep, q)
		}
	}
	r.queue = keep
	for k, c := range r.came {
		if c == i {
			r.came = append(r.came[:k], r.came[k+1:]...)
			break
		}
	}
	r.went = append(r.went, i)
}

type room struct {
	mu         sync.Mutex
	name       string
	seats      []seat
	need       int
	on         bool
	saved      bool // written down for a restart, so no more ticks: the copy must not fall behind
	born, left time.Time
	n          int
	log        []json.RawMessage
	came, went []int
	queue      []asked
	notes      map[int]uint32
	done       chan struct{}
}

type Clocks struct {
	mu    sync.Mutex
	rooms map[string]*room
	each  map[string]int
	done  bool
}

func NewClocks() *Clocks { return &Clocks{rooms: map[string]*room{}, each: map[string]int{}} }

// A restart, as for an update, takes a few seconds. The rooms are written down on the way out and read on the way back,
// so a race waits and then carries on.
const keptFor = 2 * time.Minute

type keptRoom struct {
	Name    string            `json:"name"`
	Keys    []string          `json:"keys"`
	Driving []int             `json:"driving"`
	Need    int               `json:"need"`
	N       int               `json:"n"`
	Log     []json.RawMessage `json:"log"`
}

func (c *Clocks) Save(file string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var all []keptRoom
	for _, r := range c.rooms {
		r.mu.Lock()
		if r.n > 0 && r.here() > 0 {
			k := keptRoom{Name: r.name, Need: r.need, N: r.n, Log: r.log}
			for i, s := range r.seats {
				k.Keys = append(k.Keys, s.key)
				if s.driving {
					k.Driving = append(k.Driving, i)
				}
			}
			all = append(all, k)
			r.saved = true
		}
		r.mu.Unlock()
	}
	if len(all) == 0 {
		return nil
	}
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return os.WriteFile(file, b, 0o600)
}

// Load reads them back, once: the file goes. Old ones are left, since nobody is still waiting.
func (c *Clocks) Load(file string) {
	info, err := os.Stat(file)
	if err != nil {
		return
	}
	b, err := os.ReadFile(file)
	os.Remove(file)
	var all []keptRoom
	if err != nil || time.Since(info.ModTime()) > keptFor || json.Unmarshal(b, &all) != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range all {
		if len(c.rooms) >= maxRooms || len(k.Keys) > maxSeats {
			break
		}
		now := time.Now()
		// Everyone is away until they're back, so the first tick says so.
		r := &room{name: k.Name, seats: make([]seat, len(k.Keys)), need: k.Need, born: now, left: now, n: k.N, log: k.Log, went: k.Driving, notes: map[int]uint32{}, done: make(chan struct{})}
		for i, key := range k.Keys {
			r.seats[i].key = key
		}
		c.rooms[r.name] = r
		go c.run(r)
	}
}

func (c *Clocks) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.done = true
	for name, r := range c.rooms {
		delete(c.rooms, name)
		close(r.done)
	}
}

// Sends without waiting. A device too slow to take its messages has a dead line.
func (r *room) send(i int, b []byte) {
	if r.seats[i].out == nil {
		return
	}
	select {
	case r.seats[i].out <- b:
	default:
		r.seats[i].stop()
	}
}

func (r *room) all(b []byte) {
	for i := range r.seats {
		r.send(i, b)
	}
}

// The last few ticks again, over every data channel there is.
func (r *room) repeat() {
	var b []byte
	for i := range r.seats {
		if f := r.seats[i].fast; f != nil {
			if b == nil {
				b, _ = json.Marshal(r.log[max(0, len(r.log)-channelTicks):])
			}
			f(b)
		}
	}
}

// Closes one tick. The caller holds the lock.
func (r *room) close() {
	t := closedTick{N: r.n, Came: r.came, Went: r.went}
	latest := make([]*int, len(r.seats))
	keep := r.queue[:0]
	for _, q := range r.queue {
		if q.at <= r.n {
			v := q.input
			latest[q.seat] = &v
		} else {
			keep = append(keep, q)
		}
	}
	r.queue = keep
	for i, v := range latest {
		if v != nil {
			t.In = append(t.In, [2]int{i, *v})
		}
	}
	r.came, r.went = nil, nil
	b, _ := json.Marshal(t)
	r.log = append(r.log, b)
	r.n++
	r.all(b)
	r.repeat()
}

func (r *room) here() (n int) {
	for _, s := range r.seats {
		if s.out != nil {
			n++
		}
	}
	return
}

func (c *Clocks) run(r *room) {
	tick := time.NewTicker(time.Second / tickRate)
	defer tick.Stop()
	var due time.Time
	for {
		select {
		case <-r.done:
			return
		case now := <-tick.C:
			r.mu.Lock()
			if !r.on && (r.here() >= r.need || now.Sub(r.born) > patience && r.here() > 0) {
				r.on, due = true, now
				for i := range r.seats {
					r.seats[i].heard = now
				}
			}
			if r.on {
				for i := range r.seats {
					if r.seats[i].out != nil {
						r.settle(i, now)
					}
				}
			}
			// By the time that has passed, not by the ticker, which drops beats when the machine is busy
			for i := 0; r.on && !r.saved && !due.After(now) && i < tickRate && r.n < maxTicks; i++ {
				r.close()
				due = due.Add(time.Second / tickRate)
			}
			over := r.n >= maxTicks || r.here() == 0 && now.Sub(r.left) > empty
			r.mu.Unlock()
			if over {
				c.drop(r)
				return
			}
		}
	}
}

func (c *Clocks) drop(r *room) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rooms[r.name] == r {
		delete(c.rooms, r.name)
		close(r.done)
		r.mu.Lock()
		defer r.mu.Unlock()
		for i := range r.seats {
			if r.seats[i].out != nil {
				r.seats[i].stop()
			}
		}
	}
}

// Takes a seat, making the room if this is the first there. A seat belongs to whoever took it first, by their key.
func (c *Clocks) take(name string, seats, need, i int, key string, out chan []byte, stop context.CancelFunc) (*room, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return nil, "closing"
	}
	r := c.rooms[name]
	if r == nil {
		if len(c.rooms) >= maxRooms {
			return nil, "full"
		}
		now := time.Now()
		r = &room{name: name, seats: make([]seat, seats), need: need, born: now, left: now, notes: map[int]uint32{}, done: make(chan struct{})}
		c.rooms[name] = r
		go c.run(r)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if i >= len(r.seats) || r.seats[i].key != "" && r.seats[i].key != key {
		return nil, "taken"
	}
	if r.seats[i].out != nil {
		r.seats[i].stop() // The same device, back on a new line.
	}
	if r.seats[i].driving { // Start again from nothing
		r.went = append(r.went, i)
	}
	r.seats[i] = seat{key: key, out: out, stop: stop, heard: time.Now()}
	welcome, _ := json.Marshal(map[string]any{"w": map[string]any{"n": r.n, "log": append([]json.RawMessage{}, r.log...)}})
	r.send(i, welcome)
	r.settle(i, time.Now())
	return r, ""
}

func (r *room) leave(i int, out chan []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seats[i].out != out {
		return // Already back on another line.
	}
	r.seats[i].out, r.seats[i].fast, r.left = nil, nil, time.Now()
	r.settle(i, r.left)
}

// The data channel for a seat is open. It's only used while the line that asked for it is still the seat's.
func (r *room) faster(i int, out chan []byte, send func([]byte)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seats[i].out == out {
		r.seats[i].fast = send
	}
}

func (r *room) answer(i int, out chan []byte, b []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seats[i].out == out {
		r.send(i, b)
	}
}

type clockMsg struct {
	P *float64  `json:"p"` // a ping, answered at once
	I *int32    `json:"i"` // an input,
	T int       `json:"t"` // and the tick it's meant for
	H []float64 `json:"h"` // a tick and what the game looked like then
	A *int      `json:"a"` // looking elsewhere, or back
	R *int      `json:"r"` // ticks from this one again: one got lost
	O *string   `json:"o"` // an offer for a data channel
}

func (r *room) hear(i int, m clockMsg) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.seats[i].heard = now
	if m.A != nil {
		r.seats[i].hidden = *m.A != 0
	}
	r.settle(i, now)
	switch {
	case m.P != nil:
		b, _ := json.Marshal(map[string]float64{"p": *m.P})
		r.send(i, b)
	case m.R != nil:
		for k := max(0, *m.R); k < min(r.n, max(0, *m.R)+again); k++ {
			r.send(i, r.log[k])
		}
	case m.I != nil:
		if r.seats[i].hidden { // Or what's held would put them straight back in the seat.
			return
		}
		if m.T < r.seats[i].latest {
			return
		}
		r.seats[i].latest = m.T
		if len(r.queue) < maxInputs {
			r.queue = append(r.queue, asked{i, int(*m.I), min(m.T, r.n+ahead)}) // Late ones count from the next tick.
		}
	case len(m.H) == 2:
		k, h := int(m.H[0]), uint32(m.H[1])
		if k < 0 || k > r.n || k%compare != 0 {
			return
		}
		if first, ok := r.notes[k]; !ok {
			r.notes[k] = h
		} else if first != h {
			b, _ := json.Marshal(map[string]int{"d": k})
			r.all(b)
		}
		delete(r.notes, k-compare*20)
	}
}

func (c *Clocks) enter(who string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.each[who] >= maxClockEach {
		return false
	}
	c.each[who]++
	return true
}

func (c *Clocks) exit(who string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.each[who]--; c.each[who] <= 0 {
		delete(c.each, who)
	}
}

// Connect is one device's line to its room: /tick?room=&seats=&need=&seat=&key=
func (c *Clocks) Connect(s *Server) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q, who := r.URL.Query(), caller(r)
		if !s.allowed(r.Header.Get("Origin")) {
			refuse(w, http.StatusForbidden, "origin")
			return
		}
		name, key := q.Get("room"), q.Get("key")
		seats, _ := strconv.Atoi(q.Get("seats"))
		need, _ := strconv.Atoi(q.Get("need"))
		i, err := strconv.Atoi(q.Get("seat"))
		if !idShape.MatchString(name) || !idShape.MatchString(key) || seats < 1 || seats > maxSeats || need < 1 || need > seats || err != nil || i < 0 || i >= seats {
			refuse(w, http.StatusBadRequest, "room")
			return
		}
		if !s.limits.Allow("tick", who, 2, 60) || !c.enter(who) {
			refuse(w, http.StatusTooManyRequests, "slow down")
			return
		}
		defer c.exit(who)
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // The origin was checked above.
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(maxOffer + 1024) // Room for an offer. Anything else is far shorter.
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		out := make(chan []byte, 256)
		room, why := c.take(name, seats, need, i, key, out, stop)
		if why != "" {
			ws.Close(websocket.StatusPolicyViolation, why)
			return
		}
		defer room.leave(i, out)
		go func() {
			defer stop()
			for {
				select {
				case <-ctx.Done():
					return
				case b := <-out:
					end, cancel := context.WithTimeout(ctx, 10*time.Second)
					err := ws.Write(end, websocket.MessageText, b)
					cancel()
					if err != nil {
						return
					}
				}
			}
		}()
		var shut func() // closes the data channel
		defer func() {
			if shut != nil {
				shut()
			}
		}()
		// An input every frame at most, and a ping now and then.
		pace := &bucket{left: 400, most: 400, rate: 200, at: time.Now()}
		var pacing sync.Mutex
		fits := func() bool {
			pacing.Lock()
			defer pacing.Unlock()
			return pace.take(time.Now(), 1)
		}
		for {
			end, cancel := context.WithTimeout(ctx, peerQuiet)
			_, b, err := ws.Read(end)
			cancel()
			if err != nil || !fits() {
				return
			}
			var m clockMsg
			if json.Unmarshal(b, &m) != nil || m.O == nil && len(b) > maxTickMsg {
				return
			}
			if m.O == nil {
				room.hear(i, m)
				continue
			}
			if shut != nil || s.channels == nil { // One a line.
				continue
			}
			answer, stopIt, err := s.channels.Answer(*m.O, func(b []byte) {
				// Only presses come this way.
				var in clockMsg
				if len(b) <= maxTickMsg && fits() && json.Unmarshal(b, &in) == nil && in.I != nil {
					room.hear(i, clockMsg{I: in.I, T: in.T})
				}
			}, func(send func([]byte)) { room.faster(i, out, send) })
			if err != nil {
				continue
			}
			shut = stopIt
			say, _ := json.Marshal(map[string]string{"s": answer})
			room.answer(i, out, say)
		}
	}
}
