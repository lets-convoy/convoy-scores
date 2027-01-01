package main

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// A device that reaches the clock only through our relay, the way a browser does, gets the ticks on a data channel, and
// what it presses there comes back in a tick.
func TestChannelThroughRelay(t *testing.T) {
	relay, err := StartRelay(Config{Host: "127.0.0.1", PublicIP: "127.0.0.1", Private: true, TurnPort: 34781, RelayLow: 49300, RelayHigh: 49309}, []byte("key"))
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	channels, err := StartChannels(relay)
	if err != nil {
		t.Fatal(err)
	}
	defer channels.Close()

	login := relay.Servers()[1].(map[string]any)
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{
		ICETransportPolicy: webrtc.ICETransportPolicyRelay,
		ICEServers:         []webrtc.ICEServer{{URLs: login["urls"].([]string)[:1], Username: login["username"].(string), Credential: login["credential"].(string)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	no, none := false, uint16(0)
	dc, err := pc.CreateDataChannel("tick", &webrtc.DataChannelInit{Ordered: &no, MaxRetransmits: &none})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []closedTick, 1000)
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		var ticks []closedTick
		if json.Unmarshal(m.Data, &ticks) == nil {
			got <- ticks
		}
	})
	offer, _ := pc.CreateOffer(nil)
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered

	room := &room{seats: make([]seat, 1)}
	out := make(chan []byte, 1000)
	room.seats[0] = seat{out: out, stop: func() {}}
	answer, shut, err := channels.Answer(pc.LocalDescription().SDP, func(b []byte) {
		var m clockMsg
		if json.Unmarshal(b, &m) == nil && m.I != nil {
			room.hear(0, clockMsg{I: m.I, T: m.T})
		}
	}, func(send func([]byte)) { room.faster(0, out, send) })
	if err != nil {
		t.Fatal(err)
	}
	defer shut()
	if strings.Contains(answer, " 127.0.0.2 ") || !strings.Contains(answer, "a=candidate:") {
		t.Fatal("the answer has no address: " + answer)
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	tick := time.NewTicker(time.Second / tickRate)
	defer tick.Stop()
	for heard := false; ; {
		select {
		case <-ctx.Done():
			t.Fatalf("nothing came over the channel (heard %v)", heard)
		case <-tick.C:
			room.mu.Lock()
			room.close()
			room.mu.Unlock()
			if dc.ReadyState() == webrtc.DataChannelStateOpen {
				dc.SendText(`{"i":7,"t":0}`)
			}
		case ticks := <-got:
			heard = true
			if len(ticks) > channelTicks {
				t.Fatal("too many ticks at once")
			}
			for _, k := range ticks {
				if len(k.In) == 1 && k.In[0] == [2]int{0, 7} {
					return
				}
			}
		}
	}
}

// The relay still reaches nothing else on this machine.
func TestRelayOnlyTheChannelPort(t *testing.T) {
	other, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer other.Close()
	port := other.LocalAddr().(*net.UDPAddr).Port
	r := &Relay{cfg: Config{RelayLow: 49300, RelayHigh: 49309}}
	r.allow(port + 1)
	mine, _ := net.ListenPacket("udp4", "127.0.0.1:0")
	defer mine.Close()
	c := &relayed{PacketConn: mine, relay: r, ip: net.IPv4(203, 0, 113, 7), pace: bucket{left: 100, most: 100, rate: 100, at: time.Now()}}
	c.WriteTo([]byte("hi"), &net.UDPAddr{IP: c.ip, Port: port})
	other.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, _, err := other.ReadFrom(make([]byte, 8)); err == nil {
		t.Fatal("a port that isn't the channel's was reached")
	}
}
