package main

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"campus-protocol/rendezvous"
	"campus-protocol/wire"
	"github.com/gorilla/websocket"
)

func TestMaintainSignalingReconnectsAndResendsJoin(t *testing.T) {
	var connections atomic.Int32
	joins := make(chan rendezvous.Message, 2)
	upgrader := websocket.Upgrader{}
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var join rendezvous.Message
		if err := conn.ReadJSON(&join); err != nil {
			return
		}
		joins <- join
		if connections.Add(1) == 1 {
			return // simulate a transient signaling transport drop
		}
		_ = conn.WriteJSON(rendezvous.Message{Type: "waiting"})
		_, _, _ = conn.ReadMessage()
	}))
	defer httpServer.Close()
	signalURL := "ws" + strings.TrimPrefix(httpServer.URL, "http")
	initial, _, err := websocket.DefaultDialer.Dial(signalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	configureSignalConnection(initial)
	writer := &signalWriter{conn: initial}
	join := rendezvous.Message{
		Type: "join", ID: "00000000000000000000000000000011",
		Room: "MFRGGZDFMZTWQ2LKNNWG23TPOI", PublicKey: "same-ephemeral-key",
	}
	if err := writer.write(join); err != nil {
		t.Fatal(err)
	}
	if got := <-joins; got.ID != join.ID || got.Room != join.Room || got.PublicKey != join.PublicKey {
		t.Fatalf("initial join = %+v, want %+v", got, join)
	}
	ctx, cancel := context.WithCancel(context.Background())
	signalCh := make(chan rendezvous.Message, 4)
	packets := make(chan receivedDatagram, 4)
	status := make(chan error, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		maintainSignaling(ctx, signalURL, writer, initial, join, signalCh, packets, status)
	}()
	defer func() {
		cancel()
		writer.close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("signaling supervisor did not stop after cancellation")
		}
	}()
	select {
	case disconnect := <-status:
		if disconnect == nil {
			t.Fatal("first status should report the simulated disconnect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("signaling supervisor did not observe the disconnect")
	}
	select {
	case resumed := <-status:
		if resumed != nil {
			t.Fatalf("signaling resume failed: %v", resumed)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("signaling supervisor did not reconnect")
	}
	select {
	case got := <-joins:
		if got.ID != join.ID || got.Room != join.Room || got.PublicKey != join.PublicKey {
			t.Fatalf("resumed join = %+v, want original call identity %+v", got, join)
		}
	case <-time.After(time.Second):
		t.Fatal("reconnected signaling socket did not resend the original join")
	}
	select {
	case message := <-signalCh:
		if message.Type != "waiting" {
			t.Fatalf("resumed signaling message = %+v, want waiting", message)
		}
	case <-time.After(time.Second):
		t.Fatal("reconnected signaling socket did not deliver messages")
	}
}

func TestDialSignalingRetriesTransientHandshakeDrop(t *testing.T) {
	var requests atomic.Int32
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijacking unavailable", http.StatusInternalServerError)
				return
			}
			conn, _, err := hijacker.Hijack()
			if err == nil {
				_ = conn.Close() // emulate an edge tunnel closing the first upgrade attempt
			}
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer server.Close()

	signalURL := "ws" + strings.TrimPrefix(server.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := dialSignalingWithRetry(ctx, signalURL)
	if err != nil {
		t.Fatalf("dialSignalingWithRetry() failed after transient drop: %v", err)
	}
	_ = conn.Close()
	if got := requests.Load(); got != 2 {
		t.Fatalf("signaling handshake attempts = %d, want 2", got)
	}
}

func TestDialSignalingDoesNotRetryPermanentClientError(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer server.Close()

	signalURL := "ws" + strings.TrimPrefix(server.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if conn, err := dialSignalingWithRetry(ctx, signalURL); err == nil {
		_ = conn.Close()
		t.Fatal("dialSignalingWithRetry() unexpectedly accepted HTTP 403")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("signaling handshake attempts = %d, want 1", got)
	}
}

func TestNormalizeFingerprint(t *testing.T) {
	got, err := normalizeFingerprint("AA:BB:CC:DD:EE:FF:00:11:22:33:44:55")
	if err != nil || got != "aabbccddeeff001122334455" {
		t.Fatalf("normalizeFingerprint() = %q, %v", got, err)
	}
	for _, value := range []string{"", "abc", "zz:bb:cc:dd:ee:ff:00:11:22:33:44:55", "aa:bb:cc:dd:ee:ff:00:11:22:33:44"} {
		if _, err := normalizeFingerprint(value); err == nil {
			t.Errorf("normalizeFingerprint(%q) unexpectedly succeeded", value)
		}
	}
}

func TestAdaptiveVideoRateUsesCompletedFrameLossAndStaysBounded(t *testing.T) {
	cases := []struct {
		name     string
		current  time.Duration
		sent     uint64
		feedback wire.VideoFeedback
		want     time.Duration
		usable   bool
	}{
		{name: "clean stream speeds up gradually", current: time.Second, sent: 10, feedback: wire.VideoFeedback{Highest: 9, ReceivedMask: 0x1ff, Initialized: true}, want: 900 * time.Millisecond, usable: true},
		{name: "clean stream keeps ten fps floor", current: 100 * time.Millisecond, sent: 10, feedback: wire.VideoFeedback{Highest: 9, ReceivedMask: 0x1ff, Initialized: true}, want: 100 * time.Millisecond, usable: true},
		{name: "heavy loss slows stream", current: 500 * time.Millisecond, sent: 10, feedback: wire.VideoFeedback{Highest: 6, ReceivedMask: 0x3f, Initialized: true}, want: time.Second, usable: true},
		{name: "no decoded frames applies maximum backoff", current: time.Second, sent: 10, feedback: wire.VideoFeedback{}, want: 2 * time.Second, usable: true},
		{name: "maximum interval is bounded", current: 2 * time.Second, sent: 10, feedback: wire.VideoFeedback{}, want: 2 * time.Second, usable: true},
		{name: "one frame is insufficient", current: 500 * time.Millisecond, sent: 1, feedback: wire.VideoFeedback{Highest: 0, Initialized: true}, want: 500 * time.Millisecond, usable: false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, _, usable := adaptVideoFrameInterval(test.current, test.sent, test.feedback)
			if got != test.want || usable != test.usable {
				t.Fatalf("adaptVideoFrameInterval() = (%s, usable=%v), want (%s, usable=%v)", got, usable, test.want, test.usable)
			}
		})
	}
}

func TestVideoEncodingProfileAdaptsResolutionAndQuality(t *testing.T) {
	for _, tc := range []struct {
		rate          int64
		w, h, quality int
	}{{128_000, 320, 180, 40}, {384_000, 480, 270, 55}, {800_000, 640, 360, 65}} {
		w, h, q := videoEncodingProfile(tc.rate)
		if w != tc.w || h != tc.h || q != tc.quality {
			t.Fatalf("videoEncodingProfile(%d) = %dx%d quality %d, want %dx%d quality %d", tc.rate, w, h, q, tc.w, tc.h, tc.quality)
		}
	}
}

func TestAdaptiveMediaRatesBackOffOnAddedRTT(t *testing.T) {
	updated := time.Now()
	congested := wire.RTTStats{Minimum: 80 * time.Millisecond, Smoothed: 300 * time.Millisecond, Variation: 40 * time.Millisecond, Samples: 8, UpdatedAt: updated}
	clean := wire.RTTStats{Minimum: 80 * time.Millisecond, Smoothed: 110 * time.Millisecond, Variation: 10 * time.Millisecond, Samples: 8, UpdatedAt: updated}
	audioFeedback := wire.AudioFeedback{Highest: 32, ReceivedMask: ^uint32(0)}
	if got, _, usable := adaptAudioBitrateWithRTT(24000, audioFeedback, congested); !usable || got != 20400 {
		t.Fatalf("audio rate under queue delay = (%d, usable=%v), want (20400, true)", got, usable)
	}
	if got, _, usable := adaptAudioBitrateWithRTT(24000, audioFeedback, clean); !usable || got != 25000 {
		t.Fatalf("audio rate on clean delay = (%d, usable=%v), want (25000, true)", got, usable)
	}
	videoFeedback := wire.VideoFeedback{Highest: 9, ReceivedMask: 0x1ff, Initialized: true}
	if got, _, usable := adaptVideoFrameIntervalWithRTT(500*time.Millisecond, 10, videoFeedback, congested); !usable || got != time.Second {
		t.Fatalf("video interval under queue delay = (%s, usable=%v), want (1s, true)", got, usable)
	}
}

func TestAdaptiveBitrateUsesLossAndStaysBounded(t *testing.T) {
	cases := []struct {
		name     string
		current  int
		feedback wire.AudioFeedback
		want     int
		usable   bool
	}{
		{name: "clean path increases", current: 24000, feedback: wire.AudioFeedback{Highest: 32, ReceivedMask: ^uint32(0)}, want: 25000, usable: true},
		{name: "moderate loss decreases", current: 24000, feedback: wire.AudioFeedback{Highest: 32, ReceivedMask: 0x0fffffff}, want: 20400, usable: true},
		{name: "light loss holds", current: 24000, feedback: wire.AudioFeedback{Highest: 32, ReceivedMask: 0x3fffffff}, want: 24000, usable: true},
		{name: "severe loss decreases", current: 24000, feedback: wire.AudioFeedback{Highest: 32, ReceivedMask: 0x00ffffff}, want: 18000, usable: true},
		{name: "lower bound", current: 8000, feedback: wire.AudioFeedback{Highest: 32}, want: 8000, usable: true},
		{name: "upper bound", current: 48000, feedback: wire.AudioFeedback{Highest: 32, ReceivedMask: ^uint32(0)}, want: 48000, usable: true},
		{name: "short history ignored", current: 24000, feedback: wire.AudioFeedback{Highest: 7}, want: 24000, usable: false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, _, usable := adaptAudioBitrate(test.current, test.feedback)
			if got != test.want || usable != test.usable {
				t.Fatalf("adaptAudioBitrate() = (%d, usable=%v), want (%d, usable=%v)", got, usable, test.want, test.usable)
			}
		})
	}
}

func TestJitterBufferWaitsForStartupAndFillsLoss(t *testing.T) {
	buffer := newJitterBuffer()
	buffer.push(9, []byte{9})
	buffer.push(11, []byte{11})
	if got := buffer.pop(); got != nil {
		t.Fatalf("started before holding three frames: %v", got)
	}
	buffer.push(10, []byte{10})
	for want := byte(9); want <= 11; want++ {
		got := buffer.pop()
		if len(got) != 1 || got[0] != want {
			t.Fatalf("out-of-order packet: got %v, want %d", got, want)
		}
	}
	if got := buffer.pop(); len(got) != 640 {
		t.Fatalf("missing frame should become 20 ms of silence, got %d bytes", len(got))
	}
	buffer.push(11, []byte{99})
	if got := buffer.pop(); len(got) != 640 {
		t.Fatalf("late packet should be dropped, got %v", got)
	}
}

func TestJitterBufferResynchronizesAfterLargeSequenceGap(t *testing.T) {
	buffer := newJitterBuffer()
	buffer.push(1, []byte{1})
	buffer.push(2, []byte{2})
	buffer.push(3, []byte{3})
	if got := buffer.pop(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("unexpected first frame: %v", got)
	}
	buffer.push(100, []byte{100})
	buffer.push(101, []byte{101})
	if got := buffer.pop(); got != nil {
		t.Fatalf("resynchronized before buffering startup depth: %v", got)
	}
	buffer.push(102, []byte{102})
	if got := buffer.pop(); len(got) != 1 || got[0] != 100 {
		t.Fatalf("did not restart at new sequence range: %v", got)
	}
}

func TestTestToneProducesContinuousAudiblePCMFrames(t *testing.T) {
	first := makeTestToneFrame(0, 16000)
	second := makeTestToneFrame(1, 16000)
	if len(first) != 640 || len(second) != 640 {
		t.Fatalf("test tone frame has unexpected size: %d / %d", len(first), len(second))
	}
	var peak int16
	for i := 0; i < len(first); i += 2 {
		sample := int16(binary.LittleEndian.Uint16(first[i:]))
		if sample < 0 {
			sample = -sample
		}
		if sample > peak {
			peak = sample
		}
	}
	if peak < 2500 || peak > 3100 {
		t.Fatalf("test tone amplitude is outside the quiet diagnostic range: %d", peak)
	}
	last := int16(binary.LittleEndian.Uint16(first[len(first)-2:]))
	next := int16(binary.LittleEndian.Uint16(second[:2]))
	if delta := int(last) - int(next); delta < -250 || delta > 250 {
		t.Fatalf("phase jumps at frame boundary: previous=%d next=%d", last, next)
	}
}
