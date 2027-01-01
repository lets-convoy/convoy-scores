package main

import (
	"errors"
	"net"
	"strings"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"
)

// Channels are a second way for the clock to reach a device: a WebRTC data channel that may lose and reorder messages. A
// WebSocket holds everything back while one lost packet is sent again, and this doesn't. Both carry the same messages and
// the device takes whichever arrives first, so nothing depends on this one working.
//
// A device only reaches it through our own relay (relay.go), on the port that's already open, so the router needs nothing
// new and nobody's address is shown to anyone. The socket listens on this machine alone.
//
// The Pion settings follow PurrRelay's WebRTC gateway (MIT, see THIRD_PARTY_NOTICES.md).
const (
	channelTicks  = 4 // each message repeats this many ticks, so a lost one is made up by the next
	maxOffer      = 8 << 10
	maxChannels   = 128
	channelMaxMsg = 16 << 10
)

type Channels struct {
	api   *webrtc.API
	mux   ice.UDPMux
	port  int
	relay *Relay
	open  chan struct{} // one place for each channel there's room for
}

func StartChannels(relay *Relay) (*Channels, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	quiet := logging.NewDefaultLoggerFactory()
	quiet.DefaultLogLevel = logging.LogLevelDisabled // As in the relay.
	mux := ice.NewUDPMuxDefault(ice.UDPMuxParams{UDPConn: conn, Logger: quiet.NewLogger("ice")})
	set := webrtc.SettingEngine{LoggerFactory: quiet}
	set.SetICEUDPMux(mux)
	set.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	set.SetIncludeLoopbackCandidate(true)
	set.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	set.SetSCTPMaxReceiveBufferSize(1 << 17)
	set.SetSCTPMaxMessageSize(channelMaxMsg)
	set.SetICETimeouts(10*time.Second, 20*time.Second, 2*time.Second)
	c := &Channels{api: webrtc.NewAPI(webrtc.WithSettingEngine(set)), mux: mux, port: conn.LocalAddr().(*net.UDPAddr).Port, relay: relay, open: make(chan struct{}, maxChannels)}
	relay.allow(c.port)
	return c, nil
}

func (c *Channels) Close() { c.mux.Close() }

// Answer takes a device's offer. hear gets what arrives on the channel, and ready the channel once it's open. The
// connection is closed by calling the function returned.
func (c *Channels) Answer(offer string, hear func([]byte), ready func(func([]byte))) (string, func(), error) {
	ip := c.relay.IP()
	if ip == nil || len(offer) > maxOffer {
		return "", nil, errors.New("no channel")
	}
	select {
	case c.open <- struct{}{}:
	default:
		return "", nil, errors.New("full")
	}
	pc, err := c.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		<-c.open
		return "", nil, err
	}
	done := make(chan struct{}, 1)
	shut := func() {
		select {
		case done <- struct{}{}:
			go func() { pc.Close(); <-c.open }() // Not from inside one of Pion's own calls, which Close waits for.
		default:
		}
	}
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateFailed || s == webrtc.PeerConnectionStateClosed {
			shut()
		}
	})
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() != "tick" {
			return
		}
		dc.OnOpen(func() {
			ready(func(b []byte) {
				if dc.BufferedAmount() < channelMaxMsg { // Better dropped than late: the next one repeats it.
					_ = dc.SendText(string(b))
				}
			})
		})
		dc.OnMessage(func(m webrtc.DataChannelMessage) { hear(m.Data) })
	})
	// The device's own addresses are taken out, so nothing here ever sends anywhere it was told to.
	var lines []string
	for _, l := range strings.SplitAfter(offer, "\n") {
		if !strings.HasPrefix(l, "a=candidate:") {
			lines = append(lines, l)
		}
	}
	err = pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: strings.Join(lines, "")})
	var answer webrtc.SessionDescription
	if err == nil {
		answer, err = pc.CreateAnswer(nil)
	}
	if err == nil {
		gathered := webrtc.GatheringCompletePromise(pc)
		if err = pc.SetLocalDescription(answer); err == nil {
			select {
			case <-gathered:
			case <-time.After(3 * time.Second):
				err = errors.New("too slow")
			}
		}
	}
	if err != nil {
		shut()
		return "", nil, err
	}
	// To the device, this machine is at the relay's public address.
	return strings.ReplaceAll(pc.LocalDescription().SDP, " 127.0.0.1 ", " "+ip.String()+" "), shut, nil
}
