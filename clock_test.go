package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func dial(t *testing.T, g *rig, query string) (*websocket.Conn, context.Context) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(g.web.URL, "http")+"/tick?"+query, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {site}}})
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(1 << 20)
	return ws, ctx
}

// Reads until a message passes.
func await(t *testing.T, ws *websocket.Conn, ctx context.Context, what string, ok func(map[string]any) bool) map[string]any {
	for {
		_, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %s: %v", what, err)
		}
		var m map[string]any
		json.Unmarshal(b, &m)
		if ok(m) {
			return m
		}
	}
}

func has(key string) func(map[string]any) bool {
	return func(m map[string]any) bool { _, ok := m[key]; return ok }
}

func TestClock(t *testing.T) {
	g := start(t)
	a, ctx := dial(t, g, "room=ABCDE&seats=5&need=2&seat=0&key=one")
	await(t, a, ctx, "a welcome", has("w"))
	b, bctx := dial(t, g, "room=ABCDE&seats=5&need=2&seat=1&key=two")
	await(t, b, bctx, "a welcome", has("w"))
	first := await(t, a, ctx, "the first tick", has("n"))
	if first["n"] != 0.0 || len(first["j"].([]any)) != 2 {
		t.Fatalf("first tick %v", first)
	}
	// An input that's late counts from the next tick, and everyone hears the same thing.
	a.Write(ctx, websocket.MessageText, []byte(`{"i":42,"t":0}`))
	got := await(t, a, ctx, "the input", has("c"))
	same := await(t, b, bctx, "the input", has("c"))
	if got["n"] != same["n"] || got["c"].([]any)[0].([]any)[1] != 42.0 {
		t.Fatalf("%v and %v", got, same)
	}
	// Two devices whose games differ are told.
	a.Write(ctx, websocket.MessageText, []byte(`{"h":[0,1]}`))
	b.Write(bctx, websocket.MessageText, []byte(`{"h":[0,2]}`))
	await(t, a, ctx, "a difference", has("d"))
	a.Write(ctx, websocket.MessageText, []byte(`{"p":1.5}`))
	if p := await(t, a, ctx, "a ping back", has("p")); p["p"] != 1.5 {
		t.Fatal(p)
	}
	// Somebody else can't take a seat.
	c, cctx := dial(t, g, "room=ABCDE&seats=5&need=2&seat=0&key=three")
	if _, _, err := c.Read(cctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatal("took a seat:", err)
	}
	// Leaving is said, and coming back brings everything from the start.
	b.Close(websocket.StatusNormalClosure, "")
	await(t, a, ctx, "them leaving", has("g"))
	b, bctx = dial(t, g, "room=ABCDE&seats=5&need=2&seat=1&key=two")
	w := await(t, b, bctx, "a welcome back", has("w"))["w"].(map[string]any)
	if len(w["log"].([]any)) != int(w["n"].(float64)) || w["n"].(float64) < 1 {
		t.Fatal("log", w["n"], len(w["log"].([]any)))
	}
}
