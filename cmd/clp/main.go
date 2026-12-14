package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"math"
	"math/bits"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"campus-protocol/audio"
	"campus-protocol/rendezvous"
	"campus-protocol/video"
	"campus-protocol/wire"
	"github.com/gorilla/websocket"
)

const (
	punchMagic                 = "CLPP"
	frameEvery                 = 20 * time.Millisecond
	initialSignalRetryDelay    = 250 * time.Millisecond
	initialSignalRetryMaxDelay = 4 * time.Second
	playoutDepth               = 3
	maxPlayoutDepth            = 10
	maxDataSends               = 10
	maxDataChannelControlSends = 10
	maxICETransactions         = maxCandidatePairs * maxCandidateChecks * 4
)

type signalWriter struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (w *signalWriter) write(v any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn == nil {
		return errors.New("соединение с сервером сигнализации отсутствует")
	}
	_ = w.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return w.conn.WriteJSON(v)
}

func (w *signalWriter) writeBinary(packet []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn == nil {
		return errors.New("соединение с сервером сигнализации отсутствует")
	}
	_ = w.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return w.conn.WriteMessage(websocket.BinaryMessage, packet)
}

func (w *signalWriter) writeControlPing() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conn == nil {
		return errors.New("соединение с сервером сигнализации отсутствует")
	}
	return w.conn.WriteControl(websocket.PingMessage, []byte("CLP/10"), time.Now().Add(5*time.Second))
}

func (w *signalWriter) replace(conn *websocket.Conn) {
	w.mu.Lock()
	w.conn = conn
	w.mu.Unlock()
}

func (w *signalWriter) detach(conn *websocket.Conn) {
	w.mu.Lock()
	if w.conn == conn {
		w.conn = nil
	}
	w.mu.Unlock()
}

func (w *signalWriter) close() {
	w.mu.Lock()
	if w.conn != nil {
		_ = w.conn.Close()
		w.conn = nil
	}
	w.mu.Unlock()
}

func configureSignalConnection(conn *websocket.Conn) {
	conn.SetReadLimit(8192)
	_ = conn.SetReadDeadline(time.Now().Add(45 * time.Second))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(45 * time.Second)) })
}

// dialSignalingWithRetry covers transient failures before the call's signaling
// supervisor exists (for example, a tunnel that drops its first WebSocket
// handshake). Permanent client errors are returned immediately.
func dialSignalingWithRetry(ctx context.Context, signalURL string) (*websocket.Conn, error) {
	delay := initialSignalRetryDelay
	var lastErr error
	for {
		conn, response, err := websocket.DefaultDialer.DialContext(ctx, signalURL, nil)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		status := 0
		if response != nil {
			status = response.StatusCode
			if response.Body != nil {
				_ = response.Body.Close()
			}
		}
		if status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests {
			return nil, fmt.Errorf("signaling endpoint rejected WebSocket upgrade (%s): %w", http.StatusText(status), err)
		}
		if ctx.Err() != nil {
			return nil, errors.Join(lastErr, ctx.Err())
		}
		fmt.Printf("Сигнализация пока недоступна (%v); повтор через %s.\n", err, delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, errors.Join(lastErr, ctx.Err())
		case <-timer.C:
		}
		delay = min(delay*2, initialSignalRetryMaxDelay)
	}
}

func publishSignalStatus(status chan error, err error) {
	select {
	case status <- err:
	default:
		select {
		case <-status:
		default:
		}
		select {
		case status <- err:
		default:
		}
	}
}

func readSignaling(ctx context.Context, conn *websocket.Conn, signalCh chan<- rendezvous.Message, networkPackets chan<- receivedDatagram) error {
	for {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		switch kind {
		case websocket.TextMessage:
			var message rendezvous.Message
			if err := json.Unmarshal(data, &message); err != nil {
				return err
			}
			if message.Type == "pong" {
				_ = conn.SetReadDeadline(time.Now().Add(45 * time.Second))
				continue
			}
			select {
			case signalCh <- message:
			case <-ctx.Done():
				return ctx.Err()
			}
		case websocket.BinaryMessage:
			packet := receivedDatagram{data: append([]byte(nil), data...)}
			select {
			case networkPackets <- packet:
			default:
			}
		}
	}
}

func maintainSignaling(ctx context.Context, signalURL string, writer *signalWriter, initial *websocket.Conn, join rendezvous.Message, signalCh chan<- rendezvous.Message, networkPackets chan<- receivedDatagram, status chan error) {
	conn := initial
	backoff := time.Second
	for {
		err := readSignaling(ctx, conn, signalCh, networkPackets)
		if ctx.Err() != nil {
			return
		}
		writer.detach(conn)
		_ = conn.Close()
		publishSignalStatus(status, fmt.Errorf("signaling disconnected: %w", err))
		for {
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			reconnected, _, dialErr := websocket.DefaultDialer.DialContext(ctx, signalURL, nil)
			if dialErr != nil {
				publishSignalStatus(status, fmt.Errorf("signaling reconnect: %w", dialErr))
				backoff = min(backoff*2, 15*time.Second)
				continue
			}
			configureSignalConnection(reconnected)
			writer.replace(reconnected)
			if joinErr := writer.write(join); joinErr != nil {
				writer.detach(reconnected)
				_ = reconnected.Close()
				publishSignalStatus(status, fmt.Errorf("signaling resume join: %w", joinErr))
				backoff = min(backoff*2, 15*time.Second)
				continue
			}
			conn = reconnected
			backoff = time.Second
			publishSignalStatus(status, nil)
			break
		}
	}
}

type receivedDatagram struct {
	data     []byte
	addr     *net.UDPAddr
	localUDP *net.UDPConn
}

type incomingVideoFrame struct {
	data          []byte
	image         image.Image
	width, height uint16
}

func publishLatestVideoFrame(queue chan incomingVideoFrame, frame incomingVideoFrame) {
	select {
	case queue <- frame:
	default:
		select {
		case <-queue:
		default:
		}
		select {
		case queue <- frame:
		default:
		}
	}
}

type jitterBuffer struct {
	mu                sync.Mutex
	frames            map[uint64][]byte
	next              uint64
	started           bool
	targetDepth       int
	consecutiveMisses int
	lastArrival       time.Time
	lastTransitSeq    uint64
	hasTransit        bool
	jitter            time.Duration
	lastTargetUpdate  time.Time
}

func newJitterBuffer() *jitterBuffer {
	return &jitterBuffer{frames: make(map[uint64][]byte), targetDepth: playoutDepth}
}

func (b *jitterBuffer) push(seq uint64, data []byte) {
	b.pushAt(seq, data, time.Now())
}

func (b *jitterBuffer) pushAt(seq uint64, data []byte, arrived time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	farAhead := b.started && seq > b.next+64
	if farAhead {
		b.frames = make(map[uint64][]byte)
		b.started = false
		b.hasTransit = false
	}
	if b.hasTransit && seq > b.lastTransitSeq && !farAhead {
		actual := arrived.Sub(b.lastArrival)
		expected := time.Duration(seq-b.lastTransitSeq) * frameEvery
		deviation := actual - expected
		if deviation < 0 {
			deviation = -deviation
		}
		b.jitter += (deviation - b.jitter) / 16
	}
	if !b.hasTransit || seq > b.lastTransitSeq || farAhead {
		b.lastTransitSeq = seq
		b.lastArrival = arrived
		b.hasTransit = true
	}
	b.adjustTargetLocked(arrived)
	if seq < b.next {
		return
	}
	if _, exists := b.frames[seq]; !exists {
		b.frames[seq] = append([]byte(nil), data...)
	}
	if len(b.frames) > 64 { // Bound memory if a sender becomes wildly ahead.
		for old := range b.frames {
			if old+64 < seq {
				delete(b.frames, old)
			}
		}
	}
	if !b.started && len(b.frames) >= b.targetDepth {
		b.next = seq
		for n := range b.frames {
			if n < b.next {
				b.next = n
			}
		}
		b.started = true
		b.consecutiveMisses = 0
	}
}

func (b *jitterBuffer) adjustTargetLocked(now time.Time) {
	desired := playoutDepth + int(b.jitter/frameEvery)
	desired = min(desired, maxPlayoutDepth)
	if b.targetDepth == 0 {
		b.targetDepth = playoutDepth
	}
	if desired > b.targetDepth {
		if b.lastTargetUpdate.IsZero() || now.Sub(b.lastTargetUpdate) >= time.Second {
			b.targetDepth++
			b.lastTargetUpdate = now
		}
		return
	}
	if desired < b.targetDepth && now.Sub(b.lastTargetUpdate) >= 10*time.Second {
		b.targetDepth--
		b.lastTargetUpdate = now
	}
}

func (b *jitterBuffer) pop() []byte {
	frame, missing := b.popFrame()
	if missing {
		return make([]byte, 640)
	}
	return frame
}

func (b *jitterBuffer) popFrame() ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.started {
		return nil, false
	}
	frame := b.frames[b.next]
	delete(b.frames, b.next)
	b.next++
	return frame, frame == nil
}

func (b *jitterBuffer) peekNext() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.frames[b.next]...)
}

func (b *jitterBuffer) recordPlayout(missing, recovered bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !missing || recovered {
		b.consecutiveMisses = 0
		return
	}
	b.consecutiveMisses++
	if b.consecutiveMisses >= 3 {
		b.started = false
		b.consecutiveMisses = 0
		if b.targetDepth < maxPlayoutDepth {
			b.targetDepth++
			b.lastTargetUpdate = time.Now()
		}
	}
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "server":
		fs := flag.NewFlagSet("server", flag.ExitOnError)
		signalAddr := fs.String("signal", ":8787", "signaling HTTP/WebSocket listen address")
		udpAddr := fs.String("udp", ":8788", "STUN Binding reflection and relay listen address")
		tlsCert := fs.String("tls-cert", os.Getenv("CLP_TLS_CERT"), "TLS certificate PEM for WSS signaling (or CLP_TLS_CERT)")
		tlsKey := fs.String("tls-key", os.Getenv("CLP_TLS_KEY"), "TLS private key PEM for WSS signaling (or CLP_TLS_KEY)")
		_ = fs.Parse(os.Args[2:])
		if (*tlsCert == "") != (*tlsKey == "") {
			fmt.Fprintln(os.Stderr, "Укажите -tls-cert и -tls-key вместе.")
			os.Exit(2)
		}
		if err := rendezvous.Listen(*signalAddr, *udpAddr, *tlsCert, *tlsKey); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "call":
		fs := flag.NewFlagSet("call", flag.ExitOnError)
		signalURL := fs.String("signal", "ws://127.0.0.1:8787/signal", "адрес WebSocket сигнализации CLP")
		udpServer := fs.String("udp", "127.0.0.1:8788", "UDP-сервер CLP в формате хост:порт")
		stunServer := fs.String("stun", "stun.cloudflare.com:3478", "публичный STUN-сервер для прямых кандидатов")
		room := fs.String("room", "", "общий код комнаты; создаётся командой clp room")
		name := fs.String("name", "", "имя в звонке")
		mute := fs.Bool("mute", false, "отключить захват микрофона")
		testTone := fs.Bool("test-tone", false, "передавать тестовый тон 440 Гц вместо микрофона")
		noPlayback := fs.Bool("no-playback", false, "не воспроизводить полученный звук")
		relayOnly := fs.Bool("relay-only", false, "передавать медиа через UDP relay")
		wsRelayOnly := fs.Bool("ws-relay-only", false, "передавать медиа через WebSocket relay")
		simulateBlockedDirect := fs.Bool("simulate-blocked-direct", false, "диагностика: отключить прямой UDP")
		simulateUDPRelayUnavailable := fs.Bool("simulate-udp-relay-unavailable", false, "диагностика: отключить UDP relay; требует -simulate-blocked-direct")
		reflexiveOnly := fs.Bool("reflexive-only", false, "диагностика: передавать только server-reflexive кандидаты")
		inputDevice := fs.Int("input-device", -1, "номер микрофона из clp devices; -1 — системный")
		outputDevice := fs.Int("output-device", -1, "номер устройства вывода из clp devices; -1 — системное")
		audioProfileName := fs.String("audio-profile", "fullband48k", "профиль Opus: wideband16k или fullband48k")
		shareScreen := fs.Bool("share-screen", false, "передавать основной экран в VP8")
		shareCamera := fs.Bool("share-camera", false, "передавать камеру в VP8")
		cameraDevice := fs.String("camera-device", "", "номер камеры из clp cameras; пусто — первая")
		viewScreen := fs.Bool("view-screen", false, "старое название параметра -view-video")
		viewVideo := fs.Bool("view-video", false, "показывать видео собеседника")
		testVideo := fs.Bool("test-video", false, "передавать тестовое видео VP8")
		checkVideo := fs.Bool("check-video", false, "декодировать видео без показа окна")
		dropAudioEvery := fs.Int("drop-audio-every", 0, "диагностика: терять каждый N-й аудиопакет; 0 — выкл.")
		dropDataFirst := fs.Int("drop-data-first", 0, "диагностика: терять первые N пакетов данных; 0 — выкл.")
		insecureSignal := fs.Bool("insecure-signaling", false, "разрешить незашифрованный ws:// для внешнего хоста")
		verifyFingerprint := fs.String("verify-fingerprint", "", "ожидаемый отпечаток собеседника: 24 hex символа")
		identityFile, identityPathErr := defaultIdentityFile()
		if identityPathErr != nil {
			identityFile = ""
		}
		identityPath := fs.String("identity-file", identityFile, "файл постоянной личности Ed25519; обменяйтесь отпечатком отдельно")
		_ = fs.Parse(os.Args[2:])
		if *mute && *testTone {
			fmt.Fprintln(os.Stderr, "-test-tone нельзя использовать вместе с -mute.")
			os.Exit(2)
		}
		if *relayOnly && *wsRelayOnly {
			fmt.Fprintln(os.Stderr, "Выберите только один режим: -relay-only или -ws-relay-only.")
			os.Exit(2)
		}
		if *simulateBlockedDirect && (*relayOnly || *wsRelayOnly) {
			fmt.Fprintln(os.Stderr, "-simulate-blocked-direct несовместим с принудительным relay.")
			os.Exit(2)
		}
		if *simulateUDPRelayUnavailable && !*simulateBlockedDirect {
			fmt.Fprintln(os.Stderr, "Для -simulate-udp-relay-unavailable укажите -simulate-blocked-direct.")
			os.Exit(2)
		}
		if *dropAudioEvery < 0 || *dropDataFirst < 0 {
			fmt.Fprintln(os.Stderr, "Параметры диагностики потери пакетов должны быть целыми неотрицательными числами.")
			os.Exit(2)
		}
		videoSources := 0
		for _, enabled := range []bool{*shareScreen, *shareCamera, *testVideo} {
			if enabled {
				videoSources++
			}
		}
		if videoSources > 1 {
			fmt.Fprintln(os.Stderr, "Выберите только один источник видео: экран, камеру или тестовое видео.")
			os.Exit(2)
		}
		if (*viewScreen || *viewVideo) && *checkVideo {
			fmt.Fprintln(os.Stderr, "-view-video нельзя использовать вместе с -check-video.")
			os.Exit(2)
		}
		var selectedAudioProfile audio.OpusProfile
		switch strings.ToLower(strings.TrimSpace(*audioProfileName)) {
		case "wideband16k":
			selectedAudioProfile = audio.OpusWideband16k
		case "fullband48k":
			selectedAudioProfile = audio.OpusFullband48k
		default:
			fmt.Fprintln(os.Stderr, "Профиль звука: wideband16k или fullband48k.")
			os.Exit(2)
		}
		if err := call(*signalURL, *udpServer, *stunServer, *room, *name, *mute, *testTone, *noPlayback, *relayOnly, *wsRelayOnly, *simulateBlockedDirect, *simulateUDPRelayUnavailable, *reflexiveOnly, *insecureSignal, *verifyFingerprint, *identityPath, *inputDevice, *outputDevice, selectedAudioProfile, *shareScreen, *shareCamera, *cameraDevice, *viewScreen || *viewVideo, *testVideo, *checkVideo, *dropAudioEvery, *dropDataFirst); err != nil {
			fmt.Fprintln(os.Stderr, "Звонок:", err)
			os.Exit(1)
		}
	case "room":
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw))
	case "identity":
		fs := flag.NewFlagSet("identity", flag.ExitOnError)
		path, pathErr := defaultIdentityFile()
		if pathErr != nil {
			fmt.Fprintln(os.Stderr, pathErr)
			os.Exit(1)
		}
		identityPath := fs.String("file", path, "persistent Ed25519 identity file")
		_ = fs.Parse(os.Args[2:])
		identity, err := wire.LoadOrCreateIdentity(*identityPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fingerprint, err := wire.IdentityFingerprint(identity.SigningPublic)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		clear(identity.SigningPrivate)
		fmt.Printf("CLP/10 отпечаток личности: %s\n", fingerprint)
		fmt.Printf("Файл личности: %s\n", *identityPath)
	case "devices":
		devices, err := audio.Devices()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, device := range devices {
			label := "Микрофон"
			if device.Direction == "output" {
				label = "Динамики"
			}
			if device.Index < 0 {
				fmt.Printf("%s %d: %s\n", label, device.Index, device.Name)
			} else {
				fmt.Printf("%s %d: %s (%d каналов)\n", label, device.Index, device.Name, device.Channels)
			}
		}
	case "cameras":
		cameras, err := video.Cameras()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if len(cameras) == 0 {
			fmt.Println("Поддерживаемых камер не найдено.")
		}
		for _, camera := range cameras {
			fmt.Printf("Камера %s: %s [%s]\n", camera.ID, camera.Name, camera.Backend)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Println("CLP/10 — нативный защищённый звонок для двух участников\n\nКоманды:\n  clp server [-signal :8787] [-udp :8788] [-tls-cert cert.pem -tls-key key.pem]\n  clp room                 создать код комнаты\n  clp identity [-file путь] показать свой отпечаток\n  clp devices              список аудиоустройств\n  clp cameras              список камер\n  clp call -signal ws://хост:8787/signal -room КОД [-udp хост:8788] [-name ИМЯ]\n\nПараметры звонка: -verify-fingerprint HEX, -identity-file ПУТЬ,\n  -input-device ID, -output-device ID, -audio-profile fullband48k|wideband16k,\n  -share-screen, -share-camera, -view-video.\nПолная инструкция: README.md. Графическое окно Windows: START_CLP.cmd.")
}

func defaultIdentityFile() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, "CampusLink", "identity.key"), nil
}

func call(signalURL, udpServer, stunServer, room, name string, mute, testTone, noPlayback, relayOnly, wsRelayOnly, simulateBlockedDirect, simulateUDPRelayUnavailable, reflexiveOnly, insecureSignal bool, expectedFingerprint, identityFile string, inputDevice, outputDevice int, audioProfile audio.OpusProfile, shareScreen, shareCamera bool, cameraDevice string, viewScreen, testVideo, checkVideo bool, dropAudioEvery, dropDataFirst int) error {
	if inputDevice < -1 || outputDevice < -1 {
		return errors.New("номер аудиоустройства: -1 (по умолчанию) или неотрицательное число")
	}
	if audioProfile.SampleRate() == 0 {
		return errors.New("неверный звуковой профиль Opus")
	}
	if dropAudioEvery < 0 || dropDataFirst < 0 {
		return errors.New("параметры диагностики потери пакетов должны быть целыми неотрицательными числами")
	}
	room, err := rendezvous.NormalizeRoomToken(room)
	if err != nil {
		return errors.New("создайте код командой `clp room` и передайте его собеседнику")
	}
	signal, err := url.Parse(signalURL)
	if err != nil || (signal.Scheme != "ws" && signal.Scheme != "wss") || signal.Hostname() == "" {
		return errors.New("адрес сигнализации должен начинаться с ws:// или wss://")
	}
	loopback := strings.EqualFold(signal.Hostname(), "localhost")
	if ip := net.ParseIP(signal.Hostname()); ip != nil && ip.IsLoopback() {
		loopback = true
	}
	if signal.Scheme == "ws" && !loopback && !insecureSignal {
		return errors.New("незашифрованный ws:// разрешён только на этом компьютере; для другого хоста используйте wss://")
	}
	identity, err := wire.LoadOrCreateIdentity(identityFile)
	if err != nil {
		return err
	}
	peerBytes := make([]byte, 16)
	if _, err := rand.Read(peerBytes); err != nil {
		return err
	}
	peerID := hex.EncodeToString(peerBytes)
	registrationPublic, registrationPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	defer clear(registrationPrivate)
	registrationSignature, err := identity.SignRegistrationKey(registrationPublic, room, peerID)
	if err != nil {
		return err
	}
	identitySignature, err := identity.SignEphemeral(room, peerID)
	if err != nil {
		return fmt.Errorf("sign ephemeral session key: %w", err)
	}
	clear(identity.SigningPrivate)
	identity.SigningPrivate = nil
	iceUfragBytes, icePwdBytes := make([]byte, 6), make([]byte, 24)
	if _, err := rand.Read(iceUfragBytes); err != nil {
		return err
	}
	if _, err := rand.Read(icePwdBytes); err != nil {
		return err
	}
	iceUfrag, icePwd := hex.EncodeToString(iceUfragBytes), hex.EncodeToString(icePwdBytes)
	if name == "" {
		name, _ = os.Hostname()
		if name == "" {
			name = "Peer"
		}
	}
	udpTarget, err := net.ResolveUDPAddr("udp", udpServer)
	if err != nil {
		return err
	}
	var stunTarget *net.UDPAddr
	var stunResolveErr error
	if strings.TrimSpace(stunServer) != "" {
		stunTarget, stunResolveErr = net.ResolveUDPAddr("udp", stunServer)
	}
	udpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv6unspecified})
	if err != nil {
		return err
	}
	defer udpConn.Close()
	localUDPEndpoints := openLocalUDPEndpoints(maxSignaledCandidates / 2)
	defer closeLocalUDPEndpoints(localUDPEndpoints)
	if len(localUDPEndpoints) > 0 {
		fmt.Printf("CLP собрал %d независимых UDP-сокетов для локальных интерфейсов.\n", len(localUDPEndpoints))
	}
	udpForRemote := func(addr *net.UDPAddr) *net.UDPConn {
		if addr == nil {
			return udpConn
		}
		route, routeErr := net.DialUDP("udp", nil, addr)
		if routeErr != nil {
			return udpConn
		}
		local, _ := route.LocalAddr().(*net.UDPAddr)
		_ = route.Close()
		if local != nil {
			if candidateConn := localEndpointForIP(localUDPEndpoints, local.IP); candidateConn != nil {
				return candidateConn
			}
		}
		return udpConn
	}
	writePeerUDP := func(packet []byte, addr *net.UDPAddr) (int, error) {
		if simulateBlockedDirect {
			return len(packet), nil
		}
		return udpForRemote(addr).WriteToUDP(packet, addr)
	}
	writePeerUDPFrom := func(packet []byte, addr *net.UDPAddr, local *net.UDPConn) (int, error) {
		if simulateBlockedDirect {
			return len(packet), nil
		}
		if local == nil {
			local = udpForRemote(addr)
		}
		return local.WriteToUDP(packet, addr)
	}
	localCandidateInfo := make([]rendezvous.Candidate, 0, maxSignaledCandidates)
	localCandidates := make([]string, 0, len(localCandidateInfo)+1)
	localCandidateIPs := make(map[string]struct{})
	localCandidateSockets := make(map[string]*net.UDPConn)
	appendLocalCandidate := func(candidate rendezvous.Candidate) {
		if len(localCandidates) >= maxSignaledCandidates {
			return
		}
		address, err := net.ResolveUDPAddr("udp", candidate.Address)
		if err != nil || address.IP == nil {
			return
		}
		if _, duplicate := localCandidateIPs[address.IP.String()]; duplicate {
			return
		}
		localCandidateIPs[address.IP.String()] = struct{}{}
		localCandidates = append(localCandidates, candidate.Address)
		localCandidateInfo = append(localCandidateInfo, candidate)
		if candidate.Type == rendezvous.CandidateHost {
			candidateConn := localEndpointForCandidate(localUDPEndpoints, candidate.Address)
			if candidateConn == nil {
				candidateConn = udpConn
			}
			localCandidateSockets[candidate.Address] = candidateConn
		}
	}
	for _, endpoint := range localUDPEndpoints {
		appendLocalCandidate(endpoint.candidate)
	}
	for _, candidate := range rendezvous.EndpointCandidateInfo(udpConn) {
		appendLocalCandidate(candidate)
	}
	primaryPort := udpConn.LocalAddr().(*net.UDPAddr).Port
	for _, ip := range []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback} {
		address := net.JoinHostPort(ip.String(), fmt.Sprint(primaryPort))
		if candidate, candidateErr := rendezvous.NewCandidate(address, rendezvous.CandidateHost, "clp-loopback", 1); candidateErr == nil {
			appendLocalCandidate(candidate)
		}
	}
	addReflexiveCandidate := func(reflexive *net.UDPAddr, server *net.UDPAddr, base, label string, localConn *net.UDPConn) {
		candidate := reflexive.String()
		for _, existing := range localCandidates {
			if existing == candidate {
				return
			}
		}
		if len(localCandidates) >= maxSignaledCandidates {
			return
		}
		info, infoErr := rendezvous.NewCandidate(candidate, rendezvous.CandidateServerReflexive, base, 65535)
		if infoErr != nil {
			return
		}
		localCandidates = append(localCandidates, candidate)
		localCandidateInfo = append(localCandidateInfo, info)
		if localConn != nil {
			localCandidateSockets[candidate] = localConn
		}
		fmt.Printf("STUN (%s) обнаружил P2P-кандидат: %s\n", label, candidate)
	}
	if reflexive, gatherErr := rendezvous.DiscoverServerReflexiveAddress(udpConn, udpTarget, peerID, 500*time.Millisecond); gatherErr == nil {
		addReflexiveCandidate(reflexive, udpTarget, "coordinator-udp", "CLP coordinator", udpConn)
	}
	if stunResolveErr != nil {
		fmt.Printf("Не удалось разрешить публичный STUN %q: %v; продолжаю с relay и host-кандидатами.\n", stunServer, stunResolveErr)
	}
	if !relayOnly && !wsRelayOnly {
		gatherTargets := []*net.UDPConn{udpConn}
		for _, endpoint := range localUDPEndpoints {
			gatherTargets = append(gatherTargets, endpoint.conn)
		}
		stunServers := []*net.UDPAddr{udpTarget}
		if stunResolveErr == nil && stunTarget != nil && stunTarget.String() != udpTarget.String() {
			stunServers = append(stunServers, stunTarget)
		}
		type gatheredCandidate struct {
			address *net.UDPAddr
			server  *net.UDPAddr
			conn    *net.UDPConn
			base    string
			label   string
		}
		results := make(chan gatheredCandidate, len(gatherTargets)*len(stunServers))
		var gatherWG sync.WaitGroup
		for _, conn := range gatherTargets {
			local, _ := conn.LocalAddr().(*net.UDPAddr)
			base := "coordinator-udp"
			if local != nil && local.IP != nil && !local.IP.IsUnspecified() {
				base = local.IP.String()
			}
			conn, base := conn, base
			gatherWG.Add(1)
			go func() {
				defer gatherWG.Done()
				// STUN gathering reads from the socket. Keep each socket's
				// transactions sequential so replies cannot be consumed by the
				// wrong transaction when querying multiple servers.
				for _, server := range stunServers {
					address, gatherErr := rendezvous.DiscoverServerReflexiveAddress(conn, server, "", 800*time.Millisecond)
					if gatherErr == nil {
						label := server.String()
						if server.String() == udpTarget.String() {
							label = "CLP coordinator"
						}
						results <- gatheredCandidate{address: address, server: server, conn: conn, base: base, label: label}
					}
				}
			}()
		}
		gatherWG.Wait()
		close(results)
		for result := range results {
			addReflexiveCandidate(result.address, result.server, result.base, result.label, result.conn)
		}
	}
	dialCtx, cancelDial := context.WithTimeout(context.Background(), 30*time.Second)
	ws, err := dialSignalingWithRetry(dialCtx, signalURL)
	cancelDial()
	if err != nil {
		return fmt.Errorf("signaling connect: %w", err)
	}
	configureSignalConnection(ws)
	writer := &signalWriter{conn: ws}
	ctx, cancel := context.WithCancel(context.Background())
	defer writer.close()
	defer cancel()
	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// Some reverse proxies drop WebSocket control frames. Keep the
				// signaling session alive with an application-level heartbeat too.
				_ = writer.write(rendezvous.Message{Type: "ping"})
				_ = writer.writeControlPing()
			}
		}
	}()
	signaledCandidates := localCandidates
	signaledCandidateInfo := localCandidateInfo
	if reflexiveOnly {
		signaledCandidates = make([]string, 0, len(localCandidateInfo))
		signaledCandidateInfo = make([]rendezvous.Candidate, 0, len(localCandidateInfo))
		for _, candidate := range localCandidateInfo {
			if candidate.Type != rendezvous.CandidateServerReflexive {
				continue
			}
			signaledCandidates = append(signaledCandidates, candidate.Address)
			signaledCandidateInfo = append(signaledCandidateInfo, candidate)
		}
		if len(signaledCandidates) == 0 {
			return errors.New("-reflexive-only requires a gathered server-reflexive UDP candidate")
		}
		fmt.Println("Диагностика NAT: сигнализирую только server-reflexive UDP-кандидаты.")
	}
	join := rendezvous.Message{Type: "join", ID: peerID, Room: room, Name: name, PublicKey: hex.EncodeToString(identity.Public), IdentityKey: hex.EncodeToString(identity.SigningPublic), IdentitySignature: hex.EncodeToString(identitySignature), RegistrationKey: hex.EncodeToString(registrationPublic), RegistrationSignature: hex.EncodeToString(registrationSignature), Candidates: signaledCandidates, CandidateInfo: signaledCandidateInfo, IceUfrag: iceUfrag, IcePwd: icePwd}
	if err := writer.write(join); err != nil {
		return fmt.Errorf("signaling join: %w", err)
	}

	// Authenticate the UDP mapping with a server cookie and identity signature.
	registrationRequest, err := rendezvous.NewUDPRegistrationRequest(peerID)
	if err != nil {
		return err
	}
	registrationDone := make(chan struct{})
	defer close(registrationDone)
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-registrationDone:
				return
			case <-ticker.C:
				_, _ = udpConn.WriteToUDP(registrationRequest, udpTarget)
			}
		}
	}()
	networkPackets := make(chan receivedDatagram, 256)
	// Keep voice separate from bulk video/data so JPEG fragment bursts cannot
	// fill the receive queue and delay real-time playout.
	audioPackets := make(chan receivedDatagram, 128)
	stunPackets := make(chan receivedDatagram, 128)
	udpReaderDone := make(chan struct{})
	defer close(udpReaderDone)
	udpReadConns := make([]*net.UDPConn, 0, len(localUDPEndpoints)+1)
	udpReadConns = append(udpReadConns, udpConn)
	for _, endpoint := range localUDPEndpoints {
		udpReadConns = append(udpReadConns, endpoint.conn)
	}
	for _, localConn := range udpReadConns {
		localConn := localConn
		go func() {
			buf := make([]byte, wire.MaxDatagram+wire.AuthTagSize)
			for {
				select {
				case <-udpReaderDone:
					return
				default:
				}
				_ = localConn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
				n, addr, readErr := localConn.ReadFromUDP(buf)
				if readErr != nil {
					if timeout, ok := readErr.(net.Error); ok && timeout.Timeout() {
						continue
					}
					return
				}
				if localConn == udpConn && addr.String() == udpTarget.String() && n >= 4 && string(buf[:4]) == "CLPU" {
					if proof := rendezvous.SignUDPRegistration(buf[:n], registrationRequest, registrationPrivate); proof != nil {
						_, _ = localConn.WriteToUDP(proof, udpTarget)
					}
					continue
				}
				packet := receivedDatagram{data: append([]byte(nil), buf[:n]...), addr: addr, localUDP: localConn}
				if rendezvous.IsSTUNMessage(packet.data) {
					select {
					case stunPackets <- packet:
					case <-udpReaderDone:
						return
					default:
					}
					continue
				}
				if header, headerErr := wire.ParseHeader(packet.data); headerErr == nil && header.Type == wire.TypeAudio {
					select {
					case audioPackets <- packet:
					default:
						// Fresh voice is more useful than stale queued voice.
						select {
						case <-audioPackets:
						default:
						}
						select {
						case audioPackets <- packet:
						case <-udpReaderDone:
							return
						}
					}
					continue
				}
				select {
				case networkPackets <- packet:
				case <-udpReaderDone:
					return
				default:
				}
			}
		}()
	}
	signalCh := make(chan rendezvous.Message, 16)
	signalStatus := make(chan error, 1)
	go maintainSignaling(ctx, signalURL, writer, ws, join, signalCh, networkPackets, signalStatus)
	var peerIDRemote, peerPubHex, peerIdentityHex, peerIdentitySignatureHex, sessionHex, remoteUfrag, remotePwdHex, peerNameRemote string
	var candidates []string
	var candidateInfo []rendezvous.Candidate
	for peerIDRemote == "" || peerPubHex == "" || peerIdentityHex == "" || peerIdentitySignatureHex == "" || len(candidates) == 0 || remoteUfrag == "" || remotePwdHex == "" {
		select {
		case m := <-signalCh:
			switch m.Type {
			case "waiting":
				fmt.Println("Приглашение принято: ждём второго участника…")
			case "peer":
				peerIDRemote, peerPubHex, peerIdentityHex, peerIdentitySignatureHex, sessionHex, remoteUfrag, remotePwdHex = m.PeerID, m.PublicKey, m.IdentityKey, m.IdentitySignature, m.SessionID, m.IceUfrag, m.IcePwd
				peerNameRemote = strings.Join(strings.Fields(m.Name), " ")
			case "candidates":
				candidates, sessionHex = m.Candidates, m.SessionID
				candidateInfo = m.CandidateInfo
			case "peer-left":
				return errors.New("собеседник вышел из комнаты")
			case "error":
				return errors.New(m.Error)
			}
		case signalErr := <-signalStatus:
			if signalErr != nil {
				fmt.Fprintln(os.Stderr, signalErr)
			} else {
				fmt.Println("Сигнализация восстановлена.")
			}
		case <-time.After(90 * time.Second):
			return errors.New("время ожидания собеседника и UDP-кандидатов истекло")
		}
	}
	localPort := udpConn.LocalAddr().(*net.UDPAddr).Port
	peerCandidates := newPeerCandidateSetWithInfo(candidates, candidateInfo, localCandidateInfo, localPort)
	localControlling := peerID < peerIDRemote
	peerCandidates.setRole(localControlling)
	if localControlling {
		fmt.Println("Роль ICE-совместимого чеклиста CLP: controlling; выбираю и назначаю пару кандидатов.")
	} else {
		fmt.Println("Роль ICE-совместимого чеклиста CLP: controlled; принимаю назначение пары кандидатов.")
	}
	candidateUpdates := make(chan struct{}, 1)
	remotePub, err := hex.DecodeString(peerPubHex)
	if err != nil {
		return errors.New("неверный открытый ключ собеседника")
	}
	sessionRaw, err := hex.DecodeString(sessionHex)
	if err != nil || len(sessionRaw) != 16 {
		return errors.New("неверный идентификатор сессии")
	}
	var sid [16]byte
	copy(sid[:], sessionRaw)
	remotePwd, err := hex.DecodeString(remotePwdHex)
	if err != nil || len(remotePwd) != 24 {
		return errors.New("неверный пароль ICE от сервера сигнализации")
	}
	remoteIdentity, err := hex.DecodeString(peerIdentityHex)
	if err != nil {
		return errors.New("неверный ключ личности собеседника")
	}
	remoteSignature, err := hex.DecodeString(peerIdentitySignatureHex)
	if err != nil {
		return errors.New("неверная подпись личности собеседника")
	}
	cipher, fingerprint, err := wire.NewAuthenticatedCipher(identity, remotePub, remoteIdentity, remoteSignature, room, peerID, peerIDRemote, sid)
	if err != nil {
		return err
	}
	if expectedFingerprint != "" {
		expected, err := normalizeFingerprint(expectedFingerprint)
		if err != nil {
			return err
		}
		if !strings.EqualFold(expected, fingerprint) {
			return fmt.Errorf("отпечаток собеседника не совпал: ожидался %s, получен %s; звонок отклонён", expected, fingerprint)
		}
		fmt.Println("Отпечаток собеседника проверен.")
	}
	fmt.Printf("CLP/10 защищённая сессия создана. Отпечаток идентичности собеседника: %s\n", fingerprint)
	if peerNameRemote != "" {
		fmt.Printf("Имя собеседника: %s\n", peerNameRemote)
	}
	if relayOnly {
		fmt.Println("Путь: принудительно использую зашифрованный UDP relay.")
	} else if wsRelayOnly {
		fmt.Println("Путь: принудительно использую зашифрованный WebSocket relay.")
	} else if simulateBlockedDirect {
		fmt.Println("Диагностика: блокирую прямой UDP, проверяю автоматический relay fallback. [CLP_SIMULATE_BLOCKED_DIRECT]")
		if simulateUDPRelayUnavailable {
			fmt.Println("Диагностика: отключаю UDP relay, оставляю WebSocket fallback. [CLP_SIMULATE_UDP_RELAY_DOWN]")
		}
	} else {
		fmt.Println("Путь: пробую прямой UDP P2P; до его установления и при потере связи использую UDP и WebSocket relay.")
	}
	if testTone {
		fmt.Println("Диагностика аудио: отправляю тихий тон 440 Гц вместо микрофона.")
	}
	if dropAudioEvery > 0 {
		fmt.Printf("Диагностика сети: отбрасываю каждый %d-й исходящий аудиопакет после шифрования.\n", dropAudioEvery)
	}
	if dropDataFirst > 0 {
		fmt.Printf("Диагностика надёжности: отбрасываю первые %d исходящих пакетов данных после шифрования.\n", dropDataFirst)
	}
	fmt.Println("Управление звонком: /mute, /unmute, /quit. Данные: текст — канал 0; /channels; /channel <id> <mode> [label]; /send <id> <text>; /close <id>.")

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-signalCh:
				switch m.Type {
				case "peer-left":
					fmt.Println("Собеседник вышел из звонка.")
					cancel()
					return
				case "candidates":
					if m.PeerID == peerIDRemote && m.SessionID == sessionHex && len(m.Candidates) > 0 {
						peerCandidates.replaceWithInfo(m.Candidates, m.CandidateInfo)
						select {
						case candidateUpdates <- struct{}{}:
						default:
						}
						if !relayOnly && !wsRelayOnly {
							fmt.Println("Обновились UDP-кандидаты, повторяю проверку прямого пути.")
						}
					}
				case "error":
					fmt.Fprintln(os.Stderr, "Сигнализация:", m.Error)
				}
			case signalErr := <-signalStatus:
				if signalErr != nil {
					fmt.Fprintln(os.Stderr, signalErr, "; media continues while CLP reconnects signaling")
				} else {
					fmt.Println("Сигнализация восстановлена; CLP-сессия продолжена.")
				}
			}
		}
	}()
	started := time.Now()
	lastDirectReceive := atomic.Int64{}
	lastDirectReceive.Store(started.UnixNano())
	lastDirectConsent := atomic.Int64{}
	lastDirectConsent.Store(started.UnixNano())
	var peerAddrMu sync.RWMutex
	var peerAddr *net.UDPAddr
	var peerLocalUDP *net.UDPConn
	var peerAddrConfirmed bool
	var selectedPriority uint64
	var checksEnabled atomic.Bool
	var relayNotice atomic.Bool
	socketForCandidate := func(candidateAddress string, remote *net.UDPAddr) *net.UDPConn {
		if candidateConn := localCandidateSockets[candidateAddress]; candidateConn != nil {
			return candidateConn
		}
		for _, candidate := range localCandidateInfo {
			if candidate.Address != candidateAddress {
				continue
			}
			if candidate.Type == rendezvous.CandidateServerReflexive {
				return udpConn
			}
			if endpoint := localEndpointForCandidate(localUDPEndpoints, candidateAddress); endpoint != nil {
				return endpoint
			}
			if addr, err := net.ResolveUDPAddr("udp", candidateAddress); err == nil && addr.IP.IsLoopback() {
				return udpConn
			}
			break
		}
		return udpForRemote(remote)
	}
	pairForSocket := func(remote *net.UDPAddr, localConn *net.UDPConn) (candidatePairRef, bool) {
		if remote == nil || localConn == nil {
			return candidatePairRef{}, false
		}
		remoteAddress := remote.String()
		preferred := peerCandidates.localCandidateFor(remote)
		for _, candidate := range localCandidateInfo {
			if candidate.Address == preferred.Address && socketForCandidate(candidate.Address, remote) == localConn {
				if ref, ok := peerCandidates.pairRef(remoteAddress, candidate.Address); ok {
					return ref, true
				}
			}
		}
		if !remote.IP.IsPrivate() && !remote.IP.IsLoopback() {
			for _, candidate := range localCandidateInfo {
				if candidate.Type == rendezvous.CandidateServerReflexive && socketForCandidate(candidate.Address, remote) == localConn {
					if ref, ok := peerCandidates.pairRef(remoteAddress, candidate.Address); ok {
						return ref, true
					}
				}
			}
		}
		var best candidatePairRef
		var bestPriority uint64
		found := false
		for _, candidate := range localCandidateInfo {
			if socketForCandidate(candidate.Address, remote) != localConn {
				continue
			}
			ref, ok := peerCandidates.pairRef(remoteAddress, candidate.Address)
			if ok && (!found || peerCandidates.pairPriority(ref) > bestPriority) {
				best, bestPriority, found = ref, peerCandidates.pairPriority(ref), true
			}
		}
		if !found {
			return peerCandidates.pairRef(remoteAddress, "")
		}
		return best, true
	}
	setPeerAddr := func(a *net.UDPAddr, pair candidatePairRef, confirmed bool) bool {
		peerAddrMu.Lock()
		localUDP := socketForCandidate(pair.LocalCandidateAddress, a)
		priority := peerCandidates.pairPriority(pair)
		wasNil := peerAddr == nil
		same := !wasNil && peerAddr.String() == a.String()
		recentConsent := time.Since(time.Unix(0, lastDirectConsent.Load())) <= 6*time.Second
		accepted := wasNil || same || (confirmed && (!peerAddrConfirmed || priority > selectedPriority || !recentConsent))
		changed := accepted && !same
		wasConfirmed := peerAddrConfirmed
		if accepted {
			copyAddr := *a
			peerAddr = &copyAddr
			peerLocalUDP = localUDP
			if confirmed {
				peerAddrConfirmed = true
				selectedPriority = priority
			} else if wasNil {
				peerAddrConfirmed = false
				selectedPriority = priority
			}
			lastDirectReceive.Store(time.Now().UnixNano())
			if confirmed {
				lastDirectConsent.Store(time.Now().UnixNano())
			}
		}
		if accepted && changed && !relayOnly && !wsRelayOnly {
			relayNotice.Store(false)
		}
		peerAddrMu.Unlock()
		if accepted && !relayOnly && !wsRelayOnly {
			switch {
			case confirmed && (changed || !wasConfirmed):
				fmt.Printf("Прямое UDP P2P соединение установлено: %s\n", a)
			case changed:
				fmt.Printf("Проверяю прямой UDP кандидат: %s\n", a)
			}
		}
		return accepted
	}
	clearPeerAddr := func() {
		peerAddrMu.Lock()
		lost := peerAddr != nil
		wasConfirmed := peerAddrConfirmed
		peerAddr = nil
		peerLocalUDP = nil
		peerAddrConfirmed = false
		selectedPriority = 0
		if lost && !relayOnly && !wsRelayOnly {
			relayNotice.Store(true)
		}
		peerAddrMu.Unlock()
		if lost && !relayOnly && !wsRelayOnly {
			if wasConfirmed {
				fmt.Println("Прямой UDP P2P путь потерян; переключаюсь на relay.")
			} else {
				fmt.Println("Прямой UDP путь не подтвердился; переключаюсь на relay.")
			}
		}
	}
	reportRelay := func() {
		peerAddrMu.Lock()
		shouldReport := !relayOnly && !wsRelayOnly && peerAddr == nil && relayNotice.CompareAndSwap(false, true)
		peerAddrMu.Unlock()
		if shouldReport {
			if simulateUDPRelayUnavailable {
				fmt.Println("Прямой UDP маршрут и UDP relay недоступны; использую WebSocket relay. [CLP_WEBSOCKET_RELAY_FALLBACK]")
			} else {
				fmt.Println("Прямой UDP маршрут недоступен; использую UDP relay. [CLP_RELAY_FALLBACK]")
			}
		}
	}
	getPeerAddr := func() *net.UDPAddr {
		peerAddrMu.RLock()
		defer peerAddrMu.RUnlock()
		if peerAddr == nil {
			return nil
		}
		a := *peerAddr
		return &a
	}
	getPeerLocalUDP := func() *net.UDPConn {
		peerAddrMu.RLock()
		defer peerAddrMu.RUnlock()
		return peerLocalUDP
	}
	isPeerAddrConfirmed := func() bool {
		peerAddrMu.RLock()
		defer peerAddrMu.RUnlock()
		return peerAddrConfirmed
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-candidateUpdates:
				if addr := getPeerAddr(); addr != nil && !peerCandidates.contains(addr.String()) {
					clearPeerAddr()
				}
			}
		}
	}()
	seq := uint64(0)
	var seqMu sync.Mutex
	transportEstimator := wire.NewTransportEstimator(1_200_000)
	audioDropper := &audioPacketDropper{every: uint64(dropAudioEvery)}
	dataDropper := &dataPacketDropper{remaining: uint64(dropDataFirst)}
	makePacket := func(kind wire.Type, flags uint16, payload []byte) ([]byte, error) {
		seqMu.Lock()
		seq++
		current := seq
		seqMu.Unlock()
		h, err := wire.NewHeader(kind, flags, sid, current, started, len(payload))
		if err != nil {
			return nil, err
		}
		return cipher.Seal(h, payload)
	}
	var rttTracker wire.RTTTracker
	send := func(packet []byte) error {
		if len(packet) >= wire.HeaderSize {
			if header, err := wire.ParseHeader(packet[:wire.HeaderSize]); err == nil {
				transportEstimator.Record(header.Sequence, len(packet), time.Now())
			}
		}
		if dropped, count := audioDropper.shouldDrop(packet); dropped {
			if count == 1 || count%25 == 0 {
				fmt.Printf("Симуляция потерь: отброшено аудиопакетов — %d.\n", count)
			}
			return nil
		}
		if dropped, count := dataDropper.shouldDropFirst(packet); dropped {
			if count == 1 || count%25 == 0 {
				fmt.Printf("Симуляция потерь: отброшено пакетов данных — %d.\n", count)
			}
			return nil
		}
		if addr := getPeerAddr(); addr != nil && isPeerAddrConfirmed() && !relayOnly && !wsRelayOnly && !simulateBlockedDirect {
			_, err := writePeerUDPFrom(packet, addr, getPeerLocalUDP())
			if err == nil {
				return nil
			}
		}
		if wsRelayOnly {
			return writer.writeBinary(packet)
		}
		relay, err := rendezvous.MarshalRelay(peerID, peerIDRemote, packet)
		if err != nil {
			return err
		}
		var udpErr error
		if simulateUDPRelayUnavailable {
			udpErr = errors.New("UDP relay отключён для диагностики")
		} else {
			_, udpErr = udpConn.WriteToUDP(relay, udpTarget)
		}
		if relayOnly {
			return udpErr
		}
		wsErr := writer.writeBinary(packet)
		if udpErr == nil || wsErr == nil {
			return nil
		}
		return errors.Join(udpErr, wsErr)
	}
	var iceTieBytes [8]byte
	if _, err := rand.Read(iceTieBytes[:]); err != nil {
		return err
	}
	var iceTieBreaker atomic.Uint64
	iceTieBreaker.Store(binary.BigEndian.Uint64(iceTieBytes[:]))
	type iceTransaction struct {
		pair       candidatePairRef
		localUDP   *net.UDPConn
		nomination bool
		generation uint64
		createdAt  time.Time
	}
	var iceMu sync.Mutex
	icePending := make(map[[12]byte]iceTransaction)
	sendCandidateCheck := func(pair candidatePairRef, now time.Time) bool {
		addr, e := net.ResolveUDPAddr("udp", pair.RemoteAddress)
		if e != nil {
			return false
		}
		nomination := peerCandidates.shouldNominatePair(pair)
		// RFC 8445 checks advertise the local peer-reflexive priority, not the
		// remote candidate's priority used to order this checklist.
		packet, tx, e := rendezvous.NewICEBindingRequest(iceUfrag, remoteUfrag, remotePwd, peerCandidates.pairLocalPriority(pair), peerCandidates.isControlling(), iceTieBreaker.Load(), nomination)
		if e != nil {
			return false
		}
		if !peerCandidates.beginPairCheck(pair, now) {
			return false
		}
		generation, active := peerCandidates.pairResponseGeneration(pair)
		if !active {
			return false
		}
		localConn := socketForCandidate(pair.LocalCandidateAddress, addr)
		activeGenerations := peerCandidates.activePairGenerations()
		iceMu.Lock()
		for id, pending := range icePending {
			currentGeneration, active := activeGenerations[candidatePairKey(pending.pair)]
			if !active || currentGeneration != pending.generation {
				delete(icePending, id)
			}
		}
		if len(icePending) >= maxICETransactions {
			var oldestID [12]byte
			var oldestTime time.Time
			for id, pending := range icePending {
				if oldestTime.IsZero() || pending.createdAt.Before(oldestTime) {
					oldestID, oldestTime = id, pending.createdAt
				}
			}
			delete(icePending, oldestID)
		}
		icePending[tx] = iceTransaction{pair: pair, localUDP: localConn, nomination: nomination, generation: generation, createdAt: now}
		iceMu.Unlock()
		_, e = writePeerUDPFrom(packet, addr, localConn)
		if e != nil {
			iceMu.Lock()
			delete(icePending, tx)
			iceMu.Unlock()
		}
		return e == nil
	}
	processICE := func(in receivedDatagram) {
		if in.addr == nil {
			return
		}
		p := in.data
		if len(p) < 20 {
			return
		}
		typ := binary.BigEndian.Uint16(p[:2])
		if typ == 0x0001 {
			check, parseErr := rendezvous.ParseICEBindingRequest(p, iceUfrag+":"+remoteUfrag, icePwdBytes)
			if parseErr != nil {
				return
			}
			if check.Controlling == peerCandidates.isControlling() {
				localControlling := peerCandidates.isControlling()
				roleAfter, reject := rendezvous.ResolveICEPeerRoleConflict(localControlling, iceTieBreaker.Load(), check.TieBreaker)
				if reject {
					_, _ = writePeerUDPFrom(rendezvous.MarshalICEBindingRoleConflict(check.TransactionID, icePwdBytes), in.addr, in.localUDP)
					return
				}
				peerCandidates.setRole(roleAfter)
				fmt.Printf("Разрешён ICE конфликт ролей; новая роль: %s.\n", map[bool]string{true: "controlling", false: "controlled"}[roleAfter])
			}
			if !peerCandidates.contains(in.addr.String()) {
				peerCandidates.addPeerReflexiveWithPriority(in.addr, check.Priority)
			}
			pair, pairOK := pairForSocket(in.addr, in.localUDP)
			if !pairOK {
				return
			}
			peerCandidates.triggerPairCheck(pair, time.Now())
			response, responseErr := rendezvous.MarshalICEBindingSuccess(check.TransactionID, in.addr, icePwdBytes)
			if responseErr == nil {
				_, _ = writePeerUDPFrom(response, in.addr, in.localUDP)
			}
			if check.UseCandidate && !peerCandidates.isControlling() && peerCandidates.acceptPairNomination(pair, time.Now()) {
				setPeerAddr(in.addr, pair, true)
				fmt.Printf("ICE USE-CANDIDATE назначил прямую UDP-пару: %s\n", in.addr)
			}
			return
		}
		if typ != 0x0101 && typ != 0x0111 {
			return
		}
		var tx [12]byte
		copy(tx[:], p[8:20])
		iceMu.Lock()
		transaction, pending := icePending[tx]
		iceMu.Unlock()
		generation, active := peerCandidates.pairResponseGeneration(transaction.pair)
		pending = pending && active && transaction.generation == generation && transaction.pair.RemoteAddress == in.addr.String() && transaction.localUDP == in.localUDP
		var responseErr error
		if typ == 0x0111 {
			_, responseErr = rendezvous.ParseICEBindingError(p, tx, remotePwd)
		} else {
			responseErr = rendezvous.ParseICEBindingResponse(p, tx, remotePwd)
		}
		if !pending || responseErr != nil {
			return
		}
		iceMu.Lock()
		current, stillPending := icePending[tx]
		if stillPending && current == transaction {
			delete(icePending, tx)
		} else {
			pending = false
		}
		iceMu.Unlock()
		if !pending {
			return
		}
		if typ == 0x0111 {
			code, conflictErr := rendezvous.ParseICEBindingError(p, tx, remotePwd)
			if conflictErr == nil && code == 487 {
				// The ICE tie-breaker belongs to this agent for the whole call;
				// a 487 changes its role, not its tie-breaker.
				peerCandidates.setRole(!peerCandidates.isControlling())
				peerCandidates.triggerPairCheck(transaction.pair, time.Now())
			}
			return
		}
		if !peerCandidates.markPairSucceeded(transaction.pair, time.Now()) {
			return
		}
		if !peerCandidates.isControlling() && peerCandidates.completePairNomination(transaction.pair, time.Now()) {
			if selectedAddr, e := net.ResolveUDPAddr("udp", transaction.pair.RemoteAddress); e == nil {
				setPeerAddr(selectedAddr, transaction.pair, true)
				fmt.Printf("ICE triggered-check завершился; принимаю USE-CANDIDATE для %s\n", selectedAddr)
			}
		}
		if transaction.nomination {
			if peerCandidates.confirmPairNomination(transaction.pair) {
				if selectedAddr, e := net.ResolveUDPAddr("udp", transaction.pair.RemoteAddress); e == nil {
					setPeerAddr(selectedAddr, transaction.pair, true)
				}
				fmt.Printf("ICE USE-CANDIDATE подтверждён ответом собеседника: %s\n", transaction.pair.RemoteAddress)
			}
		}
		if peerCandidates.isNominatedPair(transaction.pair) {
			if selectedAddr, e := net.ResolveUDPAddr("udp", transaction.pair.RemoteAddress); e == nil {
				// A successful authenticated Binding response refreshes consent
				// for this nominated pair and can restore it after a path timeout.
				_ = setPeerAddr(selectedAddr, transaction.pair, true)
			}
		}
		if peerCandidates.isControlling() {
			if selected, ok := peerCandidates.bestSucceededPair(time.Now()); ok {
				if peerCandidates.nominatePair(selected) {
					// A successful connectivity check is not yet a selected ICE
					// pair. Send USE-CANDIDATE and wait for its authenticated reply.
					sendCandidateCheck(selected, time.Now())
				}
			}
		}
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case in := <-stunPackets:
				processICE(in)
			}
		}
	}()
	// Probe candidate pairs with RFC-style authenticated ICE STUN checks.
	// The controlling peer sends USE-CANDIDATE after a pair check succeeds.
	go func() {
		// RFC 8445's default Ta is 50 ms; one pair check is launched per tick.
		ticker := time.NewTicker(iceTa)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if relayOnly || wsRelayOnly || !checksEnabled.Load() {
					continue
				}
				due := peerCandidates.duePairChecks(now)
				if len(due) > 0 {
					sendCandidateCheck(due[0], now)
				}
			}
		}
	}()

	// Continuously refresh the observed UDP mapping and punch each viable candidate.
	go func() {
		punch := time.NewTicker(200 * time.Millisecond)
		defer punch.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-punch.C:
				if relayOnly || wsRelayOnly || isPeerAddrConfirmed() {
					continue
				}
				var sessionBytes [16]byte
				copy(sessionBytes[:], sid[:])
				payload := append([]byte(punchMagic), sessionBytes[:]...)
				payload = append(payload, peerBytes...)
				for _, raw := range peerCandidates.addresses() {
					addr, e := net.ResolveUDPAddr("udp", raw)
					if e == nil {
						_, _ = writePeerUDP(payload, addr)
					}
				}
			}
		}
	}()

	// Exchange an authenticated, encrypted profile before opening audio devices
	// or starting application traffic. Retransmission is safe because the exact
	// same AEAD datagram is resent rather than reusing its nonce for new data.
	localAudioCodec := uint8(wire.AudioOpus16k)
	if audioProfile == audio.OpusFullband48k {
		localAudioCodec = wire.AudioOpus48k
	}
	localHello := wire.Hello{AudioCodec: localAudioCodec, SampleRate: uint16(audioProfile.SampleRate()), Channels: 1, FrameDurationMS: 20, ReliableOrderedData: true, AudioFeedback: true, AudioInBandFEC: audioProfile.InBandFEC(), VideoJPEG: true, VideoVP8: true}
	helloPayload, err := localHello.MarshalBinary()
	if err != nil {
		return err
	}
	helloPacket, err := makePacket(wire.TypeHandshake, 0, helloPayload)
	if err != nil {
		return err
	}
	helloHeader, err := wire.ParseHeader(helloPacket)
	if err != nil {
		return err
	}
	fmt.Println("Согласую защищённый профиль CLP: аудио, данные и видеовозможности…")
	remoteIDBytes, _ := hex.DecodeString(peerIDRemote)
	var remoteHello wire.Hello
	remoteHelloReceived := false
	remoteHelloSequence := uint64(0)
	localHelloAcknowledged := false
	videoNegotiated := false
	videoJPEGNegotiated := false
	videoVP8Negotiated := false
	audioSendFEC := false
	audioReceiveFEC := false
	helloDeadline := time.Now().Add(15 * time.Second)
	nextHelloSend := time.Time{}
	for {
		now := time.Now()
		if !now.Before(helloDeadline) {
			return errors.New("не получен защищённый профиль CLP от собеседника за 15 секунд")
		}
		if !localHelloAcknowledged && !now.Before(nextHelloSend) {
			if err := send(helloPacket); err != nil {
				return fmt.Errorf("send CLP session hello: %w", err)
			}
			nextHelloSend = now.Add(500 * time.Millisecond)
		}
		var incoming receivedDatagram
		select {
		case incoming = <-networkPackets:
		case <-time.After(100 * time.Millisecond):
			continue
		}
		if incoming.addr != nil && len(incoming.data) == 36 && string(incoming.data[:4]) == punchMagic && bytes.Equal(incoming.data[4:20], sid[:]) && bytes.Equal(incoming.data[20:36], remoteIDBytes) && peerCandidates.contains(incoming.addr.String()) {
			if !relayOnly && !wsRelayOnly {
				// Validate the candidate with an authenticated packet. CLPP only
				// discovers a path; it must never by itself confirm direct media.
				_, _ = writePeerUDP(helloPacket, incoming.addr)
			}
			continue
		}
		header, headerErr := wire.ParseHeader(incoming.data)
		if headerErr != nil {
			continue
		}
		if remoteHelloReceived && header.Type == wire.TypeHandshake && header.Sequence == remoteHelloSequence {
			// A duplicate hello means our encrypted acknowledgement was likely
			// lost. Re-ack only the already authenticated packet sequence.
			sendAck(remoteHelloSequence, makePacket, send)
			continue
		}
		frame, openErr := cipher.Open(incoming.data)
		if openErr != nil {
			continue
		}
		switch frame.Header.Type {
		case wire.TypeAck:
			if len(frame.Payload) == 8 && binary.BigEndian.Uint64(frame.Payload) == helloHeader.Sequence {
				localHelloAcknowledged = true
			}
		case wire.TypeHandshake:
			parsed, parseErr := wire.ParseHello(frame.Payload)
			if parseErr != nil || parsed.Channels != 1 || parsed.FrameDurationMS != 20 || !parsed.ReliableOrderedData || !parsed.AudioFeedback {
				return errors.New("несовместимый профиль CLP у собеседника")
			}
			remoteHello, remoteHelloReceived, remoteHelloSequence = parsed, true, frame.Header.Sequence
			sendAck(remoteHelloSequence, makePacket, send)
			videoVP8Negotiated = localHello.VideoVP8 && remoteHello.VideoVP8
			videoJPEGNegotiated = localHello.VideoJPEG && remoteHello.VideoJPEG
			videoNegotiated = videoVP8Negotiated || videoJPEGNegotiated
			audioSendFEC = audioProfile.InBandFEC() && remoteHello.AudioInBandFEC
			audioReceiveFEC = remoteHello.SampleRate == 16000 && remoteHello.AudioInBandFEC
		}
		if remoteHelloReceived && localHelloAcknowledged {
			break
		}
	}
	checksEnabled.Store(true)
	if (shareScreen || shareCamera || viewScreen || testVideo || checkVideo) && !videoNegotiated {
		return errors.New("собеседник не поддерживает совместимый видеопрофиль CLP")
	}
	var cameraCapture *video.CameraCapture
	if shareCamera {
		cameraCapture, err = video.OpenCamera(ctx, cameraDevice)
		if err != nil {
			return fmt.Errorf("camera capture: %w", err)
		}
		defer cameraCapture.Close()
		codecName := "CLP/JPEG"
		if videoVP8Negotiated {
			codecName = "CLP/VP8"
		}
		fmt.Printf("Передаю камеру %s %s; для остановки нажмите Ctrl+C.\n", cameraCapture.Name(), codecName)
	}
	var remoteVideoViewer *video.RemoteViewer
	if viewScreen {
		remoteVideoViewer, err = video.NewRemoteViewer("Видео собеседника — CLP")
		if err != nil {
			return fmt.Errorf("video viewer: %w", err)
		}
		defer remoteVideoViewer.Close()
		fmt.Println("Окно экрана собеседника открыто.")
	}
	fmt.Printf("Защищённый профиль: отправка Opus %d кГц mono, приём Opus %d кГц, кадр 20 мс; FEC отправка=%v, приём=%v.\n", audioProfile.SampleRate()/1000, remoteHello.SampleRate/1000, audioSendFEC, audioReceiveFEC)

	var player *audio.Player
	if !noPlayback {
		player, err = audio.NewPlayerAtSampleRate(outputDevice, audioProfile.SampleRate())
		if err != nil {
			return fmt.Errorf("audio output: %w", err)
		}
		defer player.Close()
	}
	jitter := newJitterBuffer()
	opusDecoder, err := audio.NewOpusDecoderForProfile(audioProfile)
	if err != nil {
		return fmt.Errorf("Opus decoder: %w", err)
	}
	var audioFeedback wire.AudioFeedbackTracker
	var transportFeedback wire.TransportFeedbackTracker
	var videoFeedback wire.VideoFeedbackTracker
	var videoReassembler wire.VideoReassembler
	var vp8StreamDecoder video.VP8StreamDecoder
	videoFrames := make(chan incomingVideoFrame, 1)
	if remoteVideoViewer != nil || checkVideo {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case frame := <-videoFrames:
					if frame.image != nil {
						if remoteVideoViewer != nil {
							if e := remoteVideoViewer.UpdateImage(frame.image); e != nil {
								fmt.Fprintln(os.Stderr, "Видеокадр:", e)
							}
						} else if checkVideo {
							fmt.Printf("Получен корректный видеокадр CLP/VP8: %dx%d\n", frame.width, frame.height)
						}
					} else if frame.data != nil {
						if remoteVideoViewer != nil {
							if e := remoteVideoViewer.UpdateJPEG(frame.data, frame.width, frame.height); e != nil {
								fmt.Fprintln(os.Stderr, "Видеокадр:", e)
							}
						} else if checkVideo {
							if e := video.ValidateJPEGFrame(frame.data, frame.width, frame.height); e != nil {
								fmt.Fprintln(os.Stderr, "Неверный видеокадр:", e)
							} else {
								fmt.Printf("Получен корректный видеокадр CLP/JPEG: %dx%d, %d байт\n", frame.width, frame.height, len(frame.data))
							}
						}
					}
				}
			}
		}()
	}
	type encoderUpdate struct{ bitrate, lossPercent int }
	bitrateUpdates := make(chan encoderUpdate, 1)
	var targetBitrate atomic.Int64
	var transportFeedbackReported atomic.Bool
	initialBitrate := 24000
	if audioProfile == audio.OpusFullband48k {
		initialBitrate = 64000
	}
	targetBitrate.Store(int64(initialBitrate))
	var targetLossPercent atomic.Int64
	var targetVideoInterval atomic.Int64
	targetVideoInterval.Store(int64(100 * time.Millisecond))
	var forceVideoKeyFrame atomic.Bool
	// Large VP8 frames can span multiple datagrams. Pace them separately so
	// they do not leave the socket as a tight burst that competes with voice.
	var targetVideoPacingRate atomic.Int64
	targetVideoPacingRate.Store(1_200_000)
	var sentVideoFrames atomic.Uint64
	var audioReported atomic.Bool
	var audioDecodedReported atomic.Bool
	var audioConcealmentFrames atomic.Uint64
	var playbackReported atomic.Bool
	var replay wire.ReplayWindow
	var pendingMu sync.Mutex
	pendingData := make(map[uint64]pendingPacket)
	pendingChannelControls := make(map[uint16]pendingChannelControl)
	channels := newDataChannelRegistry()
	acceptedDataPackets := make(map[uint64]bool)
	receivedDataChannels := map[uint16]struct{}{0: {}}
	receivedDataModes := make(map[uint16]wire.DataMode)
	receivedDataWindows := make(map[uint16]*wire.DataMessageWindow)
	orderedData := make(map[uint16]*orderedDataChannel)
	var dataReassembler wire.DataReassembler
	nextDataSequence := make(map[uint16]uint64)
	ackAcceptedData := func(packetSequence uint64) {
		acceptedDataPackets[packetSequence] = true
		if len(acceptedDataPackets) > 128 {
			cutoff := packetSequence - 128
			for accepted := range acceptedDataPackets {
				if accepted < cutoff {
					delete(acceptedDataPackets, accepted)
				}
			}
		}
		sendAck(packetSequence, makePacket, send)
	}
	go func() {
		gapTicker := time.NewTicker(50 * time.Millisecond)
		defer gapTicker.Stop()
		for {
			var incoming receivedDatagram
			select {
			case incoming = <-audioPackets:
			default:
				select {
				case <-ctx.Done():
					return
				case now := <-gapTicker.C:
					for channelID, channel := range orderedData {
						if !channels.canReceive(channelID, wire.DataUnreliableOrdered) {
							continue
						}
						from, to, readyMessages := channel.skipExpiredGap(now, unreliableOrderedGapTimeout)
						for skipped := from; skipped < to; skipped++ {
							dataReassembler.Drop(channelID, skipped)
						}
						for _, ready := range readyMessages {
							fmt.Printf("\nСобеседник [канал %d]: %s\n> ", channelID, string(ready))
						}
						nextDataSequence[channelID] = channel.next
					}
					continue
				case incoming = <-audioPackets:
				case incoming = <-networkPackets:
				}
			}
			packet, addr := incoming.data, incoming.addr
			if addr != nil && len(packet) == 36 && string(packet[:4]) == punchMagic && bytes.Equal(packet[4:20], sid[:]) && bytes.Equal(packet[20:36], remoteIDBytes) && peerCandidates.contains(addr.String()) {
				// The authenticated connectivity-check loop nominates this address.
				continue
			}
			if len(packet) < 4 || string(packet[:4]) != "CL10" {
				continue
			}
			frame, e := cipher.Open(packet)
			if e != nil {
				continue
			}
			if !replay.Accept(frame.Header.Sequence) {
				if (frame.Header.Type == wire.TypeData || frame.Header.Type == wire.TypeDataAbort) && acceptedDataPackets[frame.Header.Sequence] {
					sendAck(frame.Header.Sequence, makePacket, send)
				}
				continue
			}
			transportFeedback.Observe(frame.Header.Sequence, frame.Header.Timestamp, time.Since(started), frame.Header.Type == wire.TypeTransportFeedback)
			if addr != nil {
				if selected := getPeerAddr(); selected != nil && selected.String() == addr.String() {
					lastDirectReceive.Store(time.Now().UnixNano())
				}
			}
			switch frame.Header.Type {
			case wire.TypeAudio:
				if wire.IsAudioOpus(frame.Header) && len(frame.Payload) > 8 {
					if audioReported.CompareAndSwap(false, true) {
						fmt.Println("Входящий аудиопоток CLP активен. [CLP_AUDIO_RX_FIRST_PACKET]")
					}
					audioSequence := binary.BigEndian.Uint64(frame.Payload[:8])
					audioFeedback.Observe(audioSequence)
					jitter.push(audioSequence, frame.Payload[8:])
				}
			case wire.TypeData:
				fragment, fragmentErr := wire.ParseDataFragment(frame.Payload)
				if fragmentErr != nil {
					continue
				}
				messageSequence := fragment.MessageID
				channelID := fragment.ChannelID
				if !channels.canReceive(channelID, fragment.Mode) {
					continue
				}
				if mode, known := receivedDataModes[channelID]; known && mode != fragment.Mode {
					continue
				}
				if fragment.Mode.Ordered() && orderedData[channelID] != nil && orderedData[channelID].isSkipped(messageSequence) {
					dataReassembler.Drop(channelID, messageSequence)
					if fragment.Mode.Reliable() {
						ackAcceptedData(frame.Header.Sequence)
					}
					continue
				}
				if _, known := receivedDataChannels[channelID]; !known && len(receivedDataChannels) >= wire.MaxDataChannels {
					continue
				}
				messageWindow := receivedDataWindows[channelID]
				if messageWindow != nil && messageWindow.Seen(messageSequence) {
					dataReassembler.Drop(channelID, messageSequence)
					if fragment.Mode.Reliable() {
						ackAcceptedData(frame.Header.Sequence)
					}
					continue
				}
				if fragment.Mode.Ordered() {
					next := nextDataSequence[channelID]
					if messageSequence < next {
						dataReassembler.Drop(channelID, messageSequence)
						if fragment.Mode.Reliable() {
							ackAcceptedData(frame.Header.Sequence)
						}
						continue
					}
					if messageSequence-next >= 128 {
						continue
					}
				}
				message, complete, addErr := dataReassembler.Add(fragment)
				if addErr != nil {
					if !errors.Is(addErr, wire.ErrDataCapacity) {
						dataReassembler.Drop(channelID, messageSequence)
					}
					continue
				}
				if fragment.Mode.Reliable() {
					ackAcceptedData(frame.Header.Sequence)
				}
				receivedDataChannels[channelID] = struct{}{}
				receivedDataModes[channelID] = fragment.Mode
				if !complete {
					continue
				}
				if !fragment.Mode.Ordered() {
					fmt.Printf("\nСобеседник [канал %d]: %s\n> ", channelID, string(message))
					continue
				}
				channel := orderedData[channelID]
				if channel == nil {
					channel = &orderedDataChannel{next: nextDataSequence[channelID]}
					orderedData[channelID] = channel
				}
				for _, ready := range channel.add(messageSequence, message) {
					if channelID == 0 {
						fmt.Printf("\nСобеседник: %s\n> ", string(ready))
					} else {
						fmt.Printf("\nСобеседник [канал %d]: %s\n> ", channelID, string(ready))
					}
				}
				nextDataSequence[channelID] = channel.next
			case wire.TypeDataAbort:
				abort, abortErr := wire.ParseDataAbort(frame.Payload)
				abortMode := wire.DataMode(frame.Header.Flags)
				if abortErr != nil || frame.Header.Flags > uint16(wire.DataReliableOrdered) || !abortMode.Reliable() || !channels.canReceive(abort.ChannelID, abortMode) {
					continue
				}
				if mode, known := receivedDataModes[abort.ChannelID]; known && mode != abortMode {
					continue
				}
				if _, known := receivedDataChannels[abort.ChannelID]; !known && len(receivedDataChannels) >= wire.MaxDataChannels {
					continue
				}
				channel := orderedData[abort.ChannelID]
				if channel == nil {
					channel = &orderedDataChannel{next: nextDataSequence[abort.ChannelID]}
					orderedData[abort.ChannelID] = channel
				}
				receivedDataModes[abort.ChannelID] = abortMode
				receivedDataChannels[abort.ChannelID] = struct{}{}
				window := receivedDataWindows[abort.ChannelID]
				if window == nil {
					window = &wire.DataMessageWindow{}
					receivedDataWindows[abort.ChannelID] = window
				}
				window.Accept(abort.MessageID)
				if !abortMode.Ordered() || abort.MessageID < channel.next || abort.MessageID-channel.next < 128 {
					fmt.Printf("\nСобеседник отменил недоставленное сообщение %d канала %d; упорядоченный поток продолжен.\n> ", abort.MessageID+1, abort.ChannelID)
					dataReassembler.Drop(abort.ChannelID, abort.MessageID)
					ackAcceptedData(frame.Header.Sequence)
					var readyMessages [][]byte
					if abortMode.Ordered() {
						readyMessages = channel.skip(abort.MessageID)
					}
					for _, ready := range readyMessages {
						if abort.ChannelID == 0 {
							fmt.Printf("\nСобеседник: %s\n> ", string(ready))
						} else {
							fmt.Printf("\nСобеседник [канал %d]: %s\n> ", abort.ChannelID, string(ready))
						}
					}
					nextDataSequence[abort.ChannelID] = channel.next
				}
			case wire.TypeAck:
				if len(frame.Payload) == 8 {
					acknowledged := binary.BigEndian.Uint64(frame.Payload)
					pendingMu.Lock()
					delete(pendingData, acknowledged)
					pendingMu.Unlock()
				}
			case wire.TypeDataChannel:
				control, controlErr := wire.ParseDataChannelControl(frame.Payload)
				if controlErr != nil {
					continue
				}
				switch control.Operation {
				case wire.DataChannelOpen:
					accepted, reason := channels.acceptOpen(control.ChannelID, control.Mode, control.Label)
					response := wire.DataChannelControl{ChannelID: control.ChannelID, Mode: control.Mode}
					if accepted {
						response.Operation, response.Label = wire.DataChannelOpenAck, control.Label
						fmt.Printf("\nОткрыт канал данных %d (%s, %q).\n> ", control.ChannelID, dataModeName(control.Mode), control.Label)
					} else {
						response.Operation, response.Reason = wire.DataChannelReject, reason
					}
					sendDataChannelControl(response, makePacket, send)
				case wire.DataChannelOpenAck:
					if channels.confirmOpen(control.ChannelID, control.Mode, control.Label) {
						pendingMu.Lock()
						delete(pendingChannelControls, control.ChannelID)
						pendingMu.Unlock()
						fmt.Printf("\nКанал данных %d открыт (%s).\n> ", control.ChannelID, dataModeName(control.Mode))
					}
				case wire.DataChannelClose:
					if channels.acceptClose(control.ChannelID, control.Mode) {
						sendDataChannelControl(wire.DataChannelControl{ChannelID: control.ChannelID, Operation: wire.DataChannelCloseAck, Mode: control.Mode}, makePacket, send)
						fmt.Printf("\nСобеседник закрыл канал данных %d.\n> ", control.ChannelID)
					}
				case wire.DataChannelCloseAck:
					if channels.confirmClose(control.ChannelID, control.Mode) {
						pendingMu.Lock()
						delete(pendingChannelControls, control.ChannelID)
						pendingMu.Unlock()
						fmt.Printf("\nКанал данных %d закрыт.\n> ", control.ChannelID)
					}
				case wire.DataChannelReject:
					channels.rejectOpen(control.ChannelID, control.Mode)
					pendingMu.Lock()
					delete(pendingChannelControls, control.ChannelID)
					pendingMu.Unlock()
					fmt.Printf("\nСобеседник отклонил канал %d (код %d).\n> ", control.ChannelID, control.Reason)
				}
			case wire.TypeAudioFeedback:
				feedback, feedbackErr := wire.ParseAudioFeedback(frame.Payload)
				if feedbackErr != nil {
					continue
				}
				current := int(targetBitrate.Load())
				ceiling := 48000
				if audioProfile == audio.OpusFullband48k {
					ceiling = 64000
				}
				target, lossRate, usable := adaptAudioBitrateWithRTTLimit(current, feedback, rttTracker.Snapshot(), ceiling)
				if !usable {
					continue
				}
				lossPercent := int(math.Round(lossRate * 100))
				previousLoss := int(targetLossPercent.Load())
				if target != current || lossPercent != previousLoss {
					targetBitrate.Store(int64(target))
					targetLossPercent.Store(int64(lossPercent))
					update := encoderUpdate{bitrate: target, lossPercent: lossPercent}
					select {
					case bitrateUpdates <- update:
					default:
						select {
						case <-bitrateUpdates:
						default:
						}
						bitrateUpdates <- update
					}
				}
			case wire.TypeVideo:
				isJPEG, isVP8 := wire.IsVideoJPEG(frame.Header), wire.IsVideoVP8(frame.Header)
				if (!viewScreen && !checkVideo) || isJPEG == isVP8 || isJPEG && (!videoJPEGNegotiated || frame.Header.Flags != wire.FlagVideoJPEG) || isVP8 && (!videoVP8Negotiated || frame.Header.Flags != wire.FlagVideoVP8) {
					continue
				}
				fragment, fragmentErr := wire.ParseVideoFragment(frame.Payload)
				if fragmentErr != nil {
					continue
				}
				encodedFrame, width, height, complete, addErr := videoReassembler.Add(fragment)
				if addErr != nil || !complete {
					continue
				}
				videoFeedback.Observe(fragment.FrameID)
				var displayFrame incomingVideoFrame
				if wire.IsVideoVP8(frame.Header) {
					img, ready, decodeErr := vp8StreamDecoder.Push(fragment.FrameID, encodedFrame)
					if decodeErr != nil {
						fmt.Fprintln(os.Stderr, "Декодирование кадра CLP VP8:", decodeErr)
						continue
					}
					if !ready {
						continue
					}
					if img.Bounds().Dx() != int(width) || img.Bounds().Dy() != int(height) {
						vp8StreamDecoder.Reset()
						continue
					}
					displayFrame = incomingVideoFrame{image: img, width: width, height: height}
				} else {
					displayFrame = incomingVideoFrame{data: encodedFrame, width: width, height: height}
				}
				publishLatestVideoFrame(videoFrames, displayFrame)
			case wire.TypeVideoFeedback:
				if !shareScreen && !shareCamera && !testVideo {
					continue
				}
				feedback, feedbackErr := wire.ParseVideoFeedback(frame.Payload)
				if feedbackErr != nil {
					continue
				}
				current := time.Duration(targetVideoInterval.Load())
				target, lossRate, usable := adaptVideoFrameIntervalWithRTT(current, sentVideoFrames.Load(), feedback, rttTracker.Snapshot())
				if usable {
					if lossRate > 0.05 {
						forceVideoKeyFrame.Store(true)
					}
					if target != current {
						targetVideoInterval.Store(int64(target))
					}
					pacingRate := adaptVideoPacingRate(int(targetVideoPacingRate.Load()), lossRate, rttTracker.Snapshot())
					targetVideoPacingRate.Store(int64(pacingRate))
					fmt.Printf("\nАдаптация видео CLP: интервал кадра %d мс, pacing %d кбит/с, потери %.0f%%\n> ", target/time.Millisecond, pacingRate/1000, lossRate*100)
				}
			case wire.TypeTransportFeedback:
				feedback, feedbackErr := wire.ParseTransportFeedback(frame.Payload)
				if feedbackErr != nil {
					continue
				}
				if transportFeedbackReported.CompareAndSwap(false, true) {
					fmt.Println("Зашифрованный packet feedback CLP активен. [CLP_TRANSPORT_FEEDBACK_ACTIVE]")
				}
				estimate := transportEstimator.Observe(frame.Header.Sequence, feedback, time.Now())
				if estimate.Updated {
					targetVideoPacingRate.Store(int64(estimate.TargetBitrate))
					if estimate.LossRate >= 0.05 || estimate.Jitter >= 120*time.Millisecond {
						forceVideoKeyFrame.Store(true)
					}
					fmt.Printf("\nТранспорт CLP/10: pacing %d кбит/с, потери %.1f%%, джиттер %d мс [CLP_TRANSPORT_PACING_ADAPTED]\n> ", estimate.TargetBitrate/1000, estimate.LossRate*100, estimate.Jitter/time.Millisecond)
				}
			case wire.TypePing:
				if (len(frame.Payload) != 0 && len(frame.Payload) != 8) || frame.Header.Flags != 0 {
					continue
				}
				if len(frame.Payload) == 8 && addr != nil && !relayOnly && !wsRelayOnly && addr.String() != udpTarget.String() && peerCandidates.addPeerReflexive(addr) {
					fmt.Printf("Обнаружен новый зашифрованный UDP-кандидат собеседника: %s; проверяю путь.\n", addr)
				}
				response, e := makePacket(wire.TypePong, 0, frame.Payload)
				if e == nil {
					if addr != nil && !relayOnly && !wsRelayOnly && peerCandidates.contains(addr.String()) {
						_, _ = writePeerUDP(response, addr)
					} else {
						_ = send(response)
					}
				}
			case wire.TypePong:
				now := time.Now()
				_ = rttTracker.Observe(frame.Payload, now)
			case wire.TypeClose:
				cancel()
				return
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				feedback, initialized, dirty := transportFeedback.Snapshot()
				if !initialized || !dirty {
					continue
				}
				packet, e := makePacket(wire.TypeTransportFeedback, 0, feedback.MarshalBinary())
				if e == nil {
					_ = send(packet)
				}
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				feedback, initialized, lastObserved := audioFeedback.Snapshot()
				ready := initialized && feedback.Highest >= 8 && time.Since(lastObserved) <= 1500*time.Millisecond
				if !ready {
					continue
				}
				packet, e := makePacket(wire.TypeAudioFeedback, 0, feedback.MarshalBinary())
				if e == nil {
					_ = send(packet)
				}
			}
		}
	}()
	if viewScreen || checkVideo {
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					feedback, initialized, lastObserved := videoFeedback.Snapshot()
					feedback.Initialized = initialized && time.Since(lastObserved) <= 1500*time.Millisecond
					if !feedback.Initialized {
						feedback.Highest, feedback.ReceivedMask = 0, 0
					}
					packet, e := makePacket(wire.TypeVideoFeedback, 0, feedback.MarshalBinary())
					if e == nil {
						_ = send(packet)
					}
				}
			}
		}()
	}
	go func() {
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		reportedDataFailures := make(map[outboundMessageID]bool)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				now := time.Now()
				var packetsToSend [][]byte
				messagesToAbort := make(map[outboundMessageID]struct{})
				pendingMu.Lock()
				for id, pending := range pendingChannelControls {
					if now.Sub(pending.lastSent) < time.Second {
						continue
					}
					if pending.attempts >= maxDataChannelControlSends {
						delete(pendingChannelControls, id)
						channels.timeoutControl(id, pending.control.Operation, pending.control.Mode)
						if pending.control.Operation == wire.DataChannelOpen {
							fmt.Printf("\nОткрытие канала %d не подтверждено после %d попыток; канал помечен failed до конца звонка.\n> ", id, pending.attempts)
						} else {
							fmt.Printf("\nЗакрытие канала %d не подтверждено; канал помечен failed, передача данных остановлена.\n> ", id)
						}
						continue
					}
					payload, err := pending.control.MarshalBinary()
					if err != nil {
						delete(pendingChannelControls, id)
						continue
					}
					packet, err := makePacket(wire.TypeDataChannel, 0, payload)
					if err != nil {
						continue
					}
					pending.lastSent = now
					pending.attempts++
					pendingChannelControls[id] = pending
					packetsToSend = append(packetsToSend, packet)
				}
				for sequence, pending := range pendingData {
					retryDelay := 150 * time.Millisecond * time.Duration(1<<min(pending.attempts-1, 3))
					if now.Sub(pending.lastSent) < retryDelay {
						continue
					}
					if pending.attempts >= maxDataSends {
						delete(pendingData, sequence)
						messageID := outboundMessageID{channelID: pending.channelID, messageID: pending.messageID, mode: pending.mode}
						if pending.abort {
							fmt.Printf("\nНе удалось подтвердить пропуск сообщения %d канала %d; упорядоченный поток может ждать.\n> ", pending.messageID+1, pending.channelID)
						} else {
							messagesToAbort[messageID] = struct{}{}
						}
						continue
					}
					pending.lastSent = now
					pending.attempts++
					pendingData[sequence] = pending
					packetsToSend = append(packetsToSend, pending.packet)
				}
				for messageID := range messagesToAbort {
					if reportedDataFailures[messageID] {
						continue
					}
					reportedDataFailures[messageID] = true
					fmt.Printf("\nДоставка сообщения %d канала %d не подтверждена после %d попыток; уведомляю собеседника, чтобы канал продолжил работу.\n> ", messageID.messageID+1, messageID.channelID, maxDataSends)
					if len(reportedDataFailures) > 256 {
						for old := range reportedDataFailures {
							delete(reportedDataFailures, old)
							break
						}
					}
					for sequence, pending := range pendingData {
						if pending.channelID == messageID.channelID && pending.messageID == messageID.messageID && !pending.abort {
							delete(pendingData, sequence)
						}
					}
					payload := (wire.DataAbort{ChannelID: messageID.channelID, MessageID: messageID.messageID}).MarshalBinary()
					packet, err := makePacket(wire.TypeDataAbort, uint16(messageID.mode), payload)
					if err != nil {
						fmt.Fprintf(os.Stderr, "не удалось создать уведомление о пропуске сообщения: %v\n", err)
						continue
					}
					sequence := binary.BigEndian.Uint64(packet[24:32])
					pendingData[sequence] = pendingPacket{packet: packet, channelID: messageID.channelID, messageID: messageID.messageID, mode: messageID.mode, lastSent: now, attempts: 1, abort: true}
					packetsToSend = append(packetsToSend, packet)
				}
				pendingMu.Unlock()
				for _, packet := range packetsToSend {
					_ = send(packet)
				}
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(frameEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				encoded, missing := jitter.popFrame()
				if encoded == nil && !missing {
					continue
				}
				var pcm []byte
				var decodeErr error
				recovered := false
				if missing {
					if fecPacket := jitter.peekNext(); audioReceiveFEC && len(fecPacket) > 0 {
						pcm, decodeErr = opusDecoder.DecodeFEC(fecPacket)
						recovered = decodeErr == nil
						if recovered {
							count := audioConcealmentFrames.Add(1)
							if count == 1 || count%25 == 0 {
								fmt.Printf("Восстановление пропусков через Opus FEC/PLC: обработано кадров — %d.\n", count)
							}
						}
					}
					if pcm == nil || decodeErr != nil {
						pcm, decodeErr = opusDecoder.Conceal()
					}
				} else {
					pcm, decodeErr = opusDecoder.Decode(encoded)
				}
				if decodeErr != nil {
					continue
				}
				if audioDecodedReported.CompareAndSwap(false, true) {
					fmt.Println("Первый аудиокадр CLP успешно декодирован. [CLP_AUDIO_DECODE_FIRST_FRAME]")
				}
				jitter.recordPlayout(missing, recovered)
				if player != nil {
					if playErr := player.Play(pcm); playErr != nil {
						fmt.Fprintln(os.Stderr, "Динамики:", playErr)
						return
					}
					if playbackReported.CompareAndSwap(false, true) {
						fmt.Println("Воспроизведение аудиопотока CLP активно. [CLP_AUDIO_PLAYBACK_FIRST_FRAME]")
					}
				}
			}
		}
	}()

	var liveMuted atomic.Bool
	if !mute {
		opusEncoder, encoderErr := audio.NewOpusEncoderForProfile(audioProfile)
		if encoderErr != nil {
			return fmt.Errorf("Opus encoder: %w", encoderErr)
		}
		if fecErr := opusEncoder.SetInBandFEC(audioSendFEC); fecErr != nil {
			return fmt.Errorf("Opus in-band FEC negotiation: %w", fecErr)
		}
		frames := make(chan []byte, 8)
		if testTone {
			go generateTestTone(ctx, frames, audioProfile.SampleRate())
		} else {
			go func() {
				if e := audio.CaptureAtSampleRate(ctx, frames, inputDevice, audioProfile.SampleRate()); e != nil && ctx.Err() == nil {
					fmt.Fprintln(os.Stderr, "Микрофон:", e)
				}
			}()
		}
		go func() {
			audioSequence := uint64(0)
			for {
				select {
				case <-ctx.Done():
					return
				case update := <-bitrateUpdates:
					if rateErr := opusEncoder.SetBitrate(update.bitrate); rateErr != nil {
						fmt.Fprintln(os.Stderr, "Изменение битрейта Opus:", rateErr)
					} else {
						fmt.Printf("\nАдаптация Opus: %d кбит/с, потери %d%%\n> ", update.bitrate/1000, update.lossPercent)
					}
					if lossErr := opusEncoder.SetLossRate(update.lossPercent); lossErr != nil {
						fmt.Fprintln(os.Stderr, "Изменение оценки потерь Opus:", lossErr)
					}
				case frame := <-frames:
					if liveMuted.Load() {
						frame = make([]byte, len(frame))
					}
					encoded, encodeErr := opusEncoder.EncodePCM16LE(frame)
					if encodeErr != nil || len(encoded)+8 > wire.MaxPayload {
						continue
					}
					payload := make([]byte, 8+len(encoded))
					binary.BigEndian.PutUint64(payload, audioSequence)
					copy(payload[8:], encoded)
					audioSequence++
					packet, e := makePacket(wire.TypeAudio, wire.FlagAudioOpus, payload)
					if e == nil {
						_ = send(packet)
					}
				}
			}
		}()
	}
	if shareScreen || shareCamera || testVideo {
		codecName := "CLP/JPEG"
		if videoVP8Negotiated {
			codecName = "CLP/VP8"
		}
		if testVideo {
			fmt.Printf("Передаю синтетическую видеополоску %s; содержимое экрана не захватывается.\n", codecName)
		} else if shareCamera {
			fmt.Printf("Передаю последние кадры камеры %s с адаптивной частотой до 10 кадров/с.\n", codecName)
		} else {
			fmt.Printf("Передаю основной экран %s с адаптивной частотой до 10 кадров/с.\n", codecName)
		}
		go func() {
			timer := time.NewTimer(0)
			defer timer.Stop()
			var frameID uint32
			var nextVideoSend time.Time
			var vp8Encoder video.VP8Encoder
			for {
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
					var jpegFrame []byte
					var sourceImage image.Image
					var width, height uint16
					var captureErr error
					if testVideo {
						sourceImage = video.TestPatternImage(frameID)
						width, height = 640, 360
					} else if shareCamera {
						if cameraFrame, ok := cameraCapture.Latest(); ok {
							sourceImage, width, height = cameraFrame.Image, cameraFrame.Width, cameraFrame.Height
						} else {
							if cameraErr := cameraCapture.Err(); cameraErr != nil {
								fmt.Fprintln(os.Stderr, "Захват камеры:", cameraErr)
								return
							}
							timer.Reset(time.Duration(targetVideoInterval.Load()))
							continue
						}
					} else {
						sourceImage, captureErr = video.CaptureScreenImage()
						if captureErr == nil {
							bounds := sourceImage.Bounds()
							width, height = uint16(bounds.Dx()), uint16(bounds.Dy())
						}
					}
					if captureErr != nil {
						fmt.Fprintln(os.Stderr, "Захват экрана:", captureErr)
						timer.Reset(time.Duration(targetVideoInterval.Load()))
						continue
					}
					videoFrame := jpegFrame
					videoFlags := wire.FlagVideoJPEG
					if videoVP8Negotiated {
						if captureErr == nil {
							maxWidth, maxHeight, quality := videoEncodingProfile(targetVideoPacingRate.Load())
							videoFrame, width, height, captureErr = vp8Encoder.EncodeWithProfile(sourceImage, forceVideoKeyFrame.Swap(false), maxWidth, maxHeight, quality)
						}
						videoFlags = wire.FlagVideoVP8
					} else if videoFrame == nil && sourceImage != nil {
						videoFrame, width, height, captureErr = video.EncodeJPEGBounded(sourceImage)
					}
					if captureErr != nil {
						fmt.Fprintln(os.Stderr, "Кодирование видео:", captureErr)
						if videoVP8Negotiated {
							forceVideoKeyFrame.Store(true)
						}
						timer.Reset(time.Duration(targetVideoInterval.Load()))
						continue
					}
					fragments, fragmentErr := wire.FragmentVideoFrame(frameID, videoFrame, width, height)
					if fragmentErr != nil {
						fmt.Fprintln(os.Stderr, "Кадр экрана:", fragmentErr)
						if videoVP8Negotiated {
							forceVideoKeyFrame.Store(true)
						}
						timer.Reset(time.Duration(targetVideoInterval.Load()))
						continue
					}
					frameID++
					sentVideoFrames.Add(1)
					frameSent := true
					for _, payload := range fragments {
						packet, packetErr := makePacket(wire.TypeVideo, videoFlags, payload)
						if packetErr != nil {
							frameSent = false
							break
						}
						if !waitForVideoPacing(ctx, &nextVideoSend, len(packet), int(targetVideoPacingRate.Load())) {
							return
						}
						if sendErr := send(packet); sendErr != nil {
							fmt.Fprintln(os.Stderr, "Отправка видео:", sendErr)
							frameSent = false
							break
						}
					}
					if !frameSent && videoVP8Negotiated {
						forceVideoKeyFrame.Store(true)
					}
					timer.Reset(time.Duration(targetVideoInterval.Load()))
				}
			}
		}()
	}

	// Report relay use if the direct route has not appeared during the startup window.
	go func() {
		timer := time.NewTimer(8 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			if !isPeerAddrConfirmed() {
				clearPeerAddr()
				reportRelay()
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if getPeerAddr() != nil && time.Since(time.Unix(0, lastDirectConsent.Load())) > 6*time.Second {
					clearPeerAddr()
				}
				var token [8]byte
				if _, e := rand.Read(token[:]); e != nil {
					continue
				}
				packet, e := makePacket(wire.TypePing, 0, token[:])
				if e == nil {
					sentAt := time.Now()
					rttTracker.Start(token, sentAt)
					_ = send(packet)
				}
			}
		}
	}()

	lines := make(chan string, 8)
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 4096), wire.MaxDataMessage+1)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
		if scanErr := scanner.Err(); scanErr != nil && ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "Ввод:", scanErr)
		}
		close(lines)
	}()
	dataSequences := make(map[uint16]uint64)
	for {
		select {
		case <-ctx.Done():
			goto done
		case line, ok := <-lines:
			if !ok {
				goto done
			}
			if line == "/mute" || line == "/unmute" {
				if mute {
					fmt.Println("Захват микрофона не был запущен для этого звонка.")
				} else {
					liveMuted.Store(line == "/mute")
					if liveMuted.Load() {
						fmt.Println("Микрофон выключен. [CLP_MIC_MUTED]")
					} else {
						fmt.Println("Микрофон включён. [CLP_MIC_UNMUTED]")
					}
				}
				continue
			}
			command, commandErr := parseDataCommand(line)
			if commandErr != nil {
				fmt.Println(commandErr)
				continue
			}
			if command.kind == dataCommandQuit {
				goto done
			}
			if command.kind == dataCommandList {
				fmt.Printf("Каналы данных: %s\n", formatDataChannels(channels.snapshot()))
				continue
			}
			if command.kind == dataCommandConfigure {
				if command.channelID == 0 {
					fmt.Println("Канал 0 — встроенный канал и всегда открыт.")
					continue
				}
				label := command.label
				started, openErr := channels.beginOpen(command.channelID, command.mode, label)
				if openErr != nil {
					fmt.Println(openErr)
					continue
				}
				if !started {
					fmt.Printf("Канал %d уже открыт или ожидает подтверждения.\n", command.channelID)
					continue
				}
				control := wire.DataChannelControl{ChannelID: command.channelID, Operation: wire.DataChannelOpen, Mode: command.mode, Label: label}
				pendingMu.Lock()
				pendingChannelControls[command.channelID] = pendingChannelControl{control: control, lastSent: time.Now(), attempts: 1}
				pendingMu.Unlock()
				if sendErr := sendDataChannelControl(control, makePacket, send); sendErr != nil {
					fmt.Println("Не удалось отправить запрос открытия канала:", sendErr)
					continue
				}
				fmt.Printf("Запрос открытия канала %d (%s) отправлен.\n", command.channelID, dataModeName(command.mode))
				continue
			}
			if command.kind == dataCommandClose {
				mode, ok := channels.beginClose(command.channelID)
				if !ok {
					fmt.Printf("Канал %d не открыт или уже закрывается.\n", command.channelID)
					continue
				}
				control := wire.DataChannelControl{ChannelID: command.channelID, Operation: wire.DataChannelClose, Mode: mode}
				pendingMu.Lock()
				pendingChannelControls[command.channelID] = pendingChannelControl{control: control, lastSent: time.Now(), attempts: 1}
				pendingMu.Unlock()
				if sendErr := sendDataChannelControl(control, makePacket, send); sendErr != nil {
					fmt.Println("Не удалось отправить запрос закрытия канала:", sendErr)
					continue
				}
				continue
			}
			if command.message == "" {
				continue
			}
			if len(command.message) > wire.MaxDataMessage {
				fmt.Printf("Сообщение длиннее лимита CLP/10 (%d байт).\n", wire.MaxDataMessage)
				continue
			}
			mode, exists := channels.modeFor(command.channelID)
			if !exists {
				fmt.Printf("Канал %d не существует. Сначала выполните /channel %d <mode> [label].\n", command.channelID, command.channelID)
				continue
			}
			if !channels.canSend(command.channelID, mode) {
				fmt.Printf("Канал %d не открыт. Сначала выполните /channel %d %s и дождитесь подтверждения.\n", command.channelID, command.channelID, dataModeName(mode))
				continue
			}
			messageID := dataSequences[command.channelID]
			fragments, fragmentErr := wire.FragmentData(command.channelID, messageID, mode, []byte(command.message))
			if fragmentErr != nil {
				fmt.Println("Не удалось разбить сообщение на пакеты CLP.")
				continue
			}
			pendingMu.Lock()
			queueFull := mode.Reliable() && len(pendingData)+len(fragments) > 128
			pendingMu.Unlock()
			if queueFull {
				fmt.Println("Очередь надёжной отправки заполнена; дождитесь подтверждения сообщений.")
				continue
			}
			packets := make([][]byte, 0, len(fragments))
			for _, payload := range fragments {
				packet, e := makePacket(wire.TypeData, 0, payload)
				if e != nil {
					packets = nil
					break
				}
				packets = append(packets, packet)
			}
			if len(packets) != len(fragments) {
				fmt.Println("Не удалось зашифровать сообщение CLP.")
				continue
			}
			dataSequences[command.channelID] = messageID + 1
			if mode.Reliable() {
				pendingMu.Lock()
				for _, packet := range packets {
					packetSequence := binary.BigEndian.Uint64(packet[24:32])
					pendingData[packetSequence] = pendingPacket{packet: packet, channelID: command.channelID, messageID: messageID, mode: mode, lastSent: time.Now(), attempts: 1}
				}
				pendingMu.Unlock()
			}
			for _, packet := range packets {
				_ = send(packet)
			}
		}
	}
done:
	closePacket, e := makePacket(wire.TypeClose, 0, nil)
	if e == nil {
		_ = send(closePacket)
	}
	_ = writer.write(rendezvous.Message{Type: "leave"})
	cancel()
	return nil
}

func adaptAudioBitrate(current int, feedback wire.AudioFeedback) (target int, lossRate float64, usable bool) {
	return adaptAudioBitrateLimit(current, feedback, 48000)
}

func adaptAudioBitrateLimit(current int, feedback wire.AudioFeedback, ceiling int) (target int, lossRate float64, usable bool) {
	if feedback.Highest < 8 {
		return current, 0, false
	}
	covered := uint32(min(feedback.Highest, 32))
	mask := feedback.ReceivedMask
	if covered < 32 {
		mask &= (uint32(1) << covered) - 1
	}
	lossRate = float64(int(covered)-bits.OnesCount32(mask)) / float64(covered)
	target = current
	switch {
	case lossRate >= 0.25:
		target = max(current*3/4, 8000)
	case lossRate >= 0.10:
		target = max(current*85/100, 8000)
	case lossRate < 0.05:
		target = min(current+1000, ceiling)
	}
	return target, lossRate, true
}

func adaptAudioBitrateWithRTT(current int, feedback wire.AudioFeedback, rtt wire.RTTStats) (target int, lossRate float64, usable bool) {
	return adaptAudioBitrateWithRTTLimit(current, feedback, rtt, 48000)
}

func adaptAudioBitrateWithRTTLimit(current int, feedback wire.AudioFeedback, rtt wire.RTTStats, ceiling int) (target int, lossRate float64, usable bool) {
	target, lossRate, usable = adaptAudioBitrateLimit(current, feedback, ceiling)
	if !usable || !rtt.CongestedAt(time.Now()) {
		return target, lossRate, usable
	}
	delayTarget := max(current*85/100, 8000)
	if target > delayTarget {
		target = delayTarget
	}
	return target, lossRate, usable
}

func videoEncodingProfile(pacingRate int64) (maxWidth, maxHeight, quality int) {
	switch {
	case pacingRate < 384_000:
		return 320, 180, 40
	case pacingRate < 800_000:
		return 480, 270, 55
	default:
		return 640, 360, 65
	}
}

func adaptVideoFrameInterval(current time.Duration, sent uint64, feedback wire.VideoFeedback) (target time.Duration, lossRate float64, usable bool) {
	if sent < 2 {
		return current, 0, false
	}
	covered := min(sent, uint64(33))
	var received uint64
	if feedback.Initialized {
		first := sent - covered
		highest := uint64(feedback.Highest)
		for frameID := first; frameID < sent; frameID++ {
			if frameID == highest {
				received++
			} else if frameID < highest {
				distance := highest - frameID
				if distance <= 32 && feedback.ReceivedMask&(uint32(1)<<(distance-1)) != 0 {
					received++
				}
			}
		}
	}
	if received > covered {
		received = covered
	}
	lossRate = float64(covered-received) / float64(covered)
	target = current
	switch {
	case lossRate > 0.10:
		target = min(current*2, 2*time.Second)
	case lossRate == 0:
		target = max(current-100*time.Millisecond, 100*time.Millisecond)
	}
	return target, lossRate, true
}

func adaptVideoFrameIntervalWithRTT(current time.Duration, sent uint64, feedback wire.VideoFeedback, rtt wire.RTTStats) (target time.Duration, lossRate float64, usable bool) {
	target, lossRate, usable = adaptVideoFrameInterval(current, sent, feedback)
	if usable && rtt.CongestedAt(time.Now()) {
		target = max(target, min(current*2, 2*time.Second))
	}
	return target, lossRate, usable
}

func adaptVideoPacingRate(current int, lossRate float64, rtt wire.RTTStats) int {
	current = min(max(current, 128_000), 2_000_000)
	switch {
	case lossRate >= 0.10 || rtt.CongestedAt(time.Now()):
		current = max(current*70/100, 128_000)
	case lossRate < 0.02:
		current = min(current+30_000, 2_000_000)
	}
	return current
}

// waitForVideoPacing schedules one datagram against a byte-rate budget. The
// wait is context-aware so teardown does not sit behind a slow video frame.
func waitForVideoPacing(ctx context.Context, next *time.Time, packetBytes, bitsPerSecond int) bool {
	if packetBytes <= 0 {
		return true
	}
	bitsPerSecond = min(max(bitsPerSecond, 128_000), 2_000_000)
	now := time.Now()
	sendAt := now
	if next != nil && next.After(sendAt) {
		sendAt = *next
	}
	if delay := time.Until(sendAt); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
		}
	}
	duration := time.Duration((int64(packetBytes)*8*int64(time.Second) + int64(bitsPerSecond) - 1) / int64(bitsPerSecond))
	if next != nil {
		*next = sendAt.Add(duration)
	}
	return true
}

func normalizeFingerprint(value string) (string, error) {
	value = strings.NewReplacer(":", "", " ", "", "-", "").Replace(strings.TrimSpace(value))
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != 12 {
		return "", errors.New("-verify-fingerprint должен содержать 96-битный SHA-256 отпечаток (24 hex-символа)")
	}
	return strings.ToLower(hex.EncodeToString(decoded)), nil
}

func makeTestToneFrame(frame uint64, sampleRate int) []byte {
	const amplitude = 3000.0
	samples := sampleRate / 50
	pcm := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		sampleNumber := frame*uint64(samples) + uint64(i)
		phase := 2 * math.Pi * 440 * float64(sampleNumber) / float64(sampleRate)
		sample := int16(math.Sin(phase) * amplitude)
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(sample))
	}
	return pcm
}

func generateTestTone(ctx context.Context, frames chan<- []byte, sampleRate int) {
	ticker := time.NewTicker(frameEvery)
	defer ticker.Stop()
	var frame uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			select {
			case frames <- makeTestToneFrame(frame, sampleRate):
				frame++
			case <-ctx.Done():
				return
			}
		}
	}
}

type pendingPacket struct {
	packet    []byte
	channelID uint16
	messageID uint64
	mode      wire.DataMode
	lastSent  time.Time
	attempts  int
	abort     bool
}

type pendingChannelControl struct {
	control  wire.DataChannelControl
	lastSent time.Time
	attempts int
}

type outboundMessageID struct {
	channelID uint16
	messageID uint64
	mode      wire.DataMode
}

func sendAck(sequence uint64, makePacket func(wire.Type, uint16, []byte) ([]byte, error), send func([]byte) error) {
	payload := make([]byte, 8)
	binary.BigEndian.PutUint64(payload, sequence)
	packet, err := makePacket(wire.TypeAck, 0, payload)
	if err == nil {
		_ = send(packet)
	}
}

func sendDataChannelControl(control wire.DataChannelControl, makePacket func(wire.Type, uint16, []byte) ([]byte, error), send func([]byte) error) error {
	payload, err := control.MarshalBinary()
	if err != nil {
		return err
	}
	packet, err := makePacket(wire.TypeDataChannel, 0, payload)
	if err != nil {
		return err
	}
	return send(packet)
}
