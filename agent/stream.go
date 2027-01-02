//go:build linux

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// Size is the short edge of a 16:9 virtual display, independent of rotation.
type videoSettings struct {
	Size    int `json:"size"`
	FPS     int `json:"fps"`
	Bitrate int `json:"bitrate"`
	Latency string `json:"latency,omitempty"`
}

var defaultVideo = videoSettings{Size: 720, FPS: 30, Bitrate: 2_000_000, Latency: "stable"}

func (v videoSettings) valid() bool {
	return (v.Latency == "stable" || v.Latency == "low" || v.Latency == "ultra") &&
		(v.Size == 540 || v.Size == 720 || v.Size == 1080 || v.Size == 1440) &&
		(v.FPS == 30 || v.FPS == 60 || v.FPS == 90 || v.FPS == 120) &&
		v.Bitrate >= 500_000 && v.Bitrate <= 30_000_000 && v.Bitrate%500_000 == 0
}

func (v videoSettings) codec() webrtc.RTPCodecCapability {
	// Match VideoPipeline.Settings.level() for the local constrained-baseline track.
	level := "1f" // 3.1
	switch {
	case v.Size == 1440 && v.FPS >= 90:
		level = "34" // 5.2
	case v.Size == 1440 && v.FPS == 60:
		level = "33" // 5.1
	case v.Size == 1440:
		level = "32" // 5.0
	case v.Size == 1080 && v.FPS >= 90:
		level = "33" // 5.1
	case v.Size == 1080 && v.FPS == 60:
		level = "2a" // 4.2
	case v.Size == 1080:
		level = "28" // 4.0
	case v.Size == 720 && v.FPS >= 90:
		level = "2a" // 4.2
	case v.Size == 540 && v.FPS >= 90:
		level = "28" // 4.0
	case v.FPS == 60:
		level = "20" // 3.2
	}
	return webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeH264, ClockRate: videoClockRate,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e0" + level,
		RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"}},
	}
}

var opusCodec = webrtc.RTPCodecCapability{
	MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1",
}

func (s *console) newVideoPeer(codec webrtc.RTPCodecCapability, audio bool) (*webrtc.PeerConnection, error) {
	// Keep codec selection local to this offer.
	engine := &webrtc.MediaEngine{}
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: codec, PayloadType: 102,
	}, webrtc.RTPCodecTypeVideo); err != nil { return nil, err }
	if audio {
		if err := engine.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: opusCodec, PayloadType: 111,
		}, webrtc.RTPCodecTypeAudio); err != nil { return nil, err }
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(engine), webrtc.WithSettingEngine(s.settings))
	return api.NewPeerConnection(webrtc.Configuration{})
}

type stream struct {
	streamRef
	workspace string
	revision uint64
	readOnly bool
	transport string
	ws *wsConn
	audioMu sync.Mutex // The video reader may exit during audio startup.
	audio *audioSource
	audioEnabled bool
	audioError string
	pc *webrtc.PeerConnection
	track *webrtc.TrackLocalStaticRTP
	source *videoSource
	input inputPipe
	metrics streamMetrics
	settings videoSettings
	expires time.Time // console.mu
	ctx context.Context
	cancel context.CancelFunc
	connectedCh chan struct{}
	connected atomic.Bool
	closed atomic.Bool
	once sync.Once
}

type offerTicket struct {
	streamRef
	workspace string
	cancel context.CancelFunc
}

func (p *stream) close() {
	p.once.Do(func() {
		p.closed.Store(true)
		if p.cancel != nil { p.cancel() }
		if p.source != nil && p.source.conn != nil { _ = p.source.conn.Close() }
		p.audioMu.Lock()
		if p.audio != nil { _ = p.audio.conn.Close() }
		p.audioMu.Unlock()
		if p.ws != nil { _ = p.ws.Close() }
		if p.pc != nil { _ = p.pc.Close() }
	})
}

func (s *console) cancelOfferLocked() {
	if s.pending != nil { s.pending.cancel(); s.pending = nil }
}

// Both transports reserve the same slot, including while signaling or starting
// an encoder. A stopped or superseded request must never publish its sources.
func (s *console) beginStream(w http.ResponseWriter, r *http.Request, ticket *offerTicket, revision uint64) (bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.guard(w, r) { return false, false }
	switch {
	case !s.mayStream(ticket.workspace, revision):
		writeError(w, 409, "Workspace ownership changed")
	case time.Now().Before(s.stopped[ticket.streamRef]):
		writeError(w, 409, "Stream request was stopped")
	case s.otherTab(ticket.Tab, ticket.workspace):
		writeError(w, 409, "Another tab is controlling the phone; close it first")
	default:
		readOnly := !s.screen(ticket.workspace).manual
		s.cancelOfferLocked()
		s.stopStreamLocked()
		s.pending = ticket
		return readOnly, true
	}
	return false, false
}

func (s *console) finishOffer(ticket *offerTicket) {
	s.mu.Lock()
	if s.pending == ticket { s.pending = nil }
	s.mu.Unlock()
	ticket.cancel()
}

func (s *console) commitStream(ctx context.Context, r *http.Request, ticket *offerTicket, p *stream) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || p.closed.Load() || s.pending != ticket || !s.authorized(r) ||
		!s.mayStream(p.workspace, p.revision) || p.readOnly == s.screen(p.workspace).manual {
		return false
	}
	s.pending = nil
	p.expires = time.Now().Add(streamLease)
	s.stream = p
	if a := s.screen(p.workspace); a.reservedTab == p.Tab { a.reservedTab = "" }
	return true
}

func (p *stream) openAudio(ctx context.Context, b bridge) {
	// Leave time to commit video even if the helper times out.
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-500*time.Millisecond))
		defer cancel()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(p.ctx, cancel)
	defer stop()
	audio, err := b.audio(ctx)
	if err != nil {
		var rejected bridgeRejection
		p.audioError = "audio_unavailable"
		if errors.As(err, &rejected) { p.audioError = rejected.Error() }
		return
	}
	p.audioMu.Lock()
	defer p.audioMu.Unlock()
	if p.closed.Load() {
		audio.conn.Close()
		return
	}
	p.audio, p.audioEnabled = audio, true
}

func (p *stream) actualVideo() videoSettings {
	video := p.settings
	if p.readOnly {
		video.Size = min(p.source.Width, p.source.Height)
		if !video.valid() { return p.settings }
	}
	return video
}

func (s *console) offer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		streamRef
		Workspace string `json:"workspace"`
		Revision uint64 `json:"revision"`
		Video *videoSettings `json:"video"`
		Adaptive bool `json:"adaptive"`
		Audio bool `json:"audio"`
		SDP string `json:"sdp"`
	}
	if !readJSON(w,r,96<<10,&req) { return }
	if !tabPattern.MatchString(req.Tab) || !tabPattern.MatchString(req.ID) || !workspaceID(req.Workspace) || !videoOffer(req.SDP) {
		writeError(w,400,"Expected receive-only video and optional input channel"); return
	}
	video := defaultVideo
	if req.Video != nil { video = *req.Video }
	if video.Latency == "" { video.Latency = "stable" }
	if !video.valid() { writeError(w,422,"Invalid video settings"); return }
	ctx, cancel := context.WithTimeout(r.Context(), 16*time.Second)
	ticket := &offerTicket{streamRef:req.streamRef, workspace:req.Workspace, cancel:cancel}
	defer s.finishOffer(ticket)
	readOnly, ok := s.beginStream(w, r, ticket, req.Revision)
	if !ok { return }

	codec := video.codec()
	wantAudio := req.Audio && offersOpus(req.SDP)
	pc, err := s.newVideoPeer(codec, wantAudio)
	if err != nil { writeError(w,503,"Could not create WebRTC connection"); return }
	live, stop := context.WithCancel(s.ctx)
	p := &stream{streamRef: req.streamRef, settings: video, workspace: req.Workspace, revision: req.Revision,
		readOnly: readOnly, transport: "webrtc", pc: pc, ctx: live, cancel: stop, connectedCh: make(chan struct{}, 1)}
	committed := false
	defer func() { if !committed { p.close() } }()
	p.track, err = webrtc.NewTrackLocalStaticRTP(codec, "screen", req.Workspace)
	if err != nil { writeError(w,503,"Could not create H.264 track"); return }
	sender, err := pc.AddTrack(p.track)
	if err != nil { writeError(w,503,"Could not attach H.264 track"); return }
	var audioTrack *webrtc.TrackLocalStaticRTP
	var audioSender *webrtc.RTPSender
	if wantAudio {
		audioTrack, err = webrtc.NewTrackLocalStaticRTP(opusCodec, "audio", req.Workspace)
		if err == nil { audioSender, err = pc.AddTrack(audioTrack) }
		if err != nil { p.audioError = "audio_unavailable: could not attach Opus track" }
	} else if req.Audio {
		p.audioError = "audio_unavailable: no receive-only Opus track offered"
	}
	if p.readOnly {
		pc.OnDataChannel(func(dc *webrtc.DataChannel) { go dc.Close() })
	} else {
		s.acceptInput(p)
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type:webrtc.SDPTypeOffer, SDP:req.SDP}); err != nil {
		writeError(w,400,"Invalid WebRTC offer"); return
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil { writeError(w,409,"Browser must support H.264 WebRTC"); return }
	ready := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil { writeError(w,409,"Could not negotiate H.264"); return }
	select {
	case <-ready:
	case <-ctx.Done(): writeError(w,503,"WebRTC signaling timed out"); return
	}
	local := pc.LocalDescription()
	if local == nil || !sendingMedia(local.SDP, "video") || !strings.Contains(local.SDP, "a=candidate:") {
		writeError(w,503,"H.264 or LAN ICE candidates unavailable"); return
	}
	a := s.screen(p.workspace)
	a.webOps.Lock()
	defer a.webOps.Unlock()
	if ctx.Err() != nil { writeError(w,409,"Workspace ownership changed"); return }
	p.source, err = s.bridge.video(ctx, p.workspace, video, p.readOnly)
	if err != nil {
		if errors.Is(err, bridgeRejection("video_config_failed")) {
			writeError(w,422,"Video configuration failed"); return
		}
		reportBridgeError(w,err); return
	}
	// Drain H.264 while the optional helper starts. The bridge's video socket
	// write timeout is shorter than the audio startup timeout.
	go p.sendVideo(s.bridge, video.FPS)
	if audioSender != nil && sendingMedia(local.SDP, "audio") {
		p.openAudio(ctx, s.bridge)
	} else if audioSender != nil {
		p.audioError = "audio_unavailable: Opus not negotiated"
	}
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		wasConnected := p.connected.Swap(state == webrtc.PeerConnectionStateConnected)
		if state == webrtc.PeerConnectionStateConnected {
			if !wasConnected {
				p.metrics.markConnected(time.Now())
			}
			select {
			case p.connectedCh <- struct{}{}:
			default:
			}
			go p.syncFrame(s.bridge)
		}
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			// Closing Pion from its own callback would risk waiting on that callback.
			go p.close()
		}
	})
	if !s.commitStream(ctx, r, ticket, p) {
		writeError(w,409,"Stream request was superseded"); return
	}
	committed = true
	go p.readFeedback(s.bridge, sender, video.Bitrate, req.Adaptive)
	if audioSender != nil {
		go func() {
			for {
				if _, _, err := audioSender.ReadRTCP(); err != nil { return }
			}
		}()
	}
	if p.audio != nil { go p.sendAudioRTP(audioTrack) }
	writeJSON(w, 200, struct {
		Answer   *webrtc.SessionDescription `json:"answer"`
		Video    videoSettings              `json:"video"`
		ReadOnly bool                       `json:"read_only"`
		AudioEnabled bool                   `json:"audio_enabled"`
		AudioError string                   `json:"audio_error,omitempty"`
		geometry
	}{local, p.actualVideo(), p.readOnly, p.audioEnabled, p.audioError, p.source.geometry})
}

func videoOffer(sdp string) bool {
	var video, audio, data, recv bool
	var media string
	for _, raw := range strings.Split(sdp,"\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line,"m=") {
			fields := strings.Fields(line)
			if len(fields) < 4 || fields[1] == "0" { return false }
			if (media == "m=video" || media == "m=audio") && !recv { return false }
			media, recv = fields[0], false
			switch {
			case media == "m=video" && !video:
				video = true
			case media == "m=audio" && !audio:
				audio = true
			case fields[0] == "m=application" && !data && len(fields) == 4 &&
				fields[2] == "UDP/DTLS/SCTP" && fields[3] == "webrtc-datachannel":
				data = true
			default:
				return false
			}
		} else if media == "m=video" || media == "m=audio" {
			switch line {
			case "a=recvonly":
				if recv { return false }
				recv = true
			case "a=sendrecv", "a=sendonly", "a=inactive": return false
			}
		}
	}
	return video && (media == "m=application" || recv)
}

func offersOpus(sdp string) bool {
	var formats []string
	for _, raw := range strings.Split(sdp, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "m=") {
			fields := strings.Fields(line)
			formats = nil
			if fields[0] == "m=audio" && len(fields) >= 4 { formats = fields[3:] }
		} else if len(formats) != 0 && strings.HasPrefix(line, "a=rtpmap:") {
			fields := strings.Fields(strings.TrimPrefix(line, "a=rtpmap:"))
			if len(fields) == 2 && strings.EqualFold(fields[1], "opus/48000/2") {
				for _, pt := range formats {
					if pt == fields[0] { return true }
				}
			}
		}
	}
	return false
}

func sendingMedia(sdp, kind string) bool {
	active := false
	for _, raw := range strings.Split(sdp, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "m=") {
			fields := strings.Fields(line)
			active = len(fields) >= 4 && fields[0] == "m="+kind && fields[1] != "0"
		} else if active && line == "a=sendonly" {
			return true
		}
	}
	return false
}

func (s *console) wsStream(w http.ResponseWriter, r *http.Request) {
	origins := r.Header.Values("Origin")
	if len(origins) != 1 || !s.trustedOrigin(origins[0]) {
		writeError(w, 403, "Invalid WebSocket origin"); return
	}
	if !s.checkSession(w, r) { return }
	q := r.URL.Query()
	ws := q.Get("workspace")
	ref := streamRef{Tab: q.Get("tab"), ID: q.Get("id")}
	revision, err := strconv.ParseUint(q.Get("revision"), 10, 64)
	if err != nil || !tabPattern.MatchString(ref.Tab) || !tabPattern.MatchString(ref.ID) ||
		!workspaceID(ws) || !validWSRequest(r) {
		writeError(w, 400, "Invalid WebSocket stream request"); return
	}
	video := defaultVideo
	for name, value := range map[string]*int{"size": &video.Size, "fps": &video.FPS, "bitrate": &video.Bitrate} {
		if q.Has(name) {
			*value, err = strconv.Atoi(q.Get(name))
			if err != nil { writeError(w, 422, "Invalid video settings"); return }
		}
	}
	if q.Has("latency") { video.Latency = q.Get("latency") }
	if !video.valid() { writeError(w, 422, "Invalid video settings"); return }
	audio := q.Get("audio")
	if audio != "" && audio != "0" && audio != "false" && audio != "1" && audio != "true" {
		writeError(w, 400, "Invalid audio setting"); return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 16*time.Second)
	ticket := &offerTicket{streamRef: ref, workspace: ws, cancel: cancel}
	defer s.finishOffer(ticket)
	readOnly, ok := s.beginStream(w, r, ticket, revision)
	if !ok { return }
	conn, err := upgradeWS(w, r)
	if err != nil { return }
	live, stop := context.WithCancel(s.ctx)
	p := &stream{streamRef: ref, workspace: ws, revision: revision, settings: video, readOnly: readOnly,
		transport: "ws", ws: conn, ctx: live, cancel: stop, connectedCh: make(chan struct{}, 1)}
	committed := false
	defer func() { if !committed { p.close() } }()
	a := s.screen(ws)
	a.webOps.Lock()
	defer a.webOps.Unlock()
	if ctx.Err() != nil { return }
	p.source, err = s.bridge.video(ctx, ws, video, readOnly)
	if err != nil {
		_ = conn.WriteClose(1011, "Video unavailable")
		return
	}
	// Cache the first IDR without sending any binary data ahead of hello.
	go p.sendVideo(s.bridge, video.FPS)
	if audio == "1" || audio == "true" { p.openAudio(ctx, s.bridge) }
	if !s.commitStream(ctx, r, ticket, p) {
		_ = conn.WriteClose(1008, "Stream request was superseded")
		return
	}
	committed = true
	if err := p.helloWS(); err != nil { p.close(); return }
	p.metrics.markConnected(time.Now())
	p.connected.Store(true)
	p.connectedCh <- struct{}{}
	go p.syncFrame(s.bridge)
	go s.readWS(p)
	go p.pingWS()
	if p.audio != nil { go p.sendAudioWS() }
}

func (p *stream) helloWS() error {
	hello, err := json.Marshal(map[string]any{
		"type": "hello", "transport": p.transport, "read_only": p.readOnly, "video": p.actualVideo(),
		"geometry": p.source.geometry, "audio_enabled": p.audioEnabled, "audio_error": p.audioError,
	})
	if err != nil { return err }
	return p.ws.WriteText(hello)
}

func (p *stream) pingWS() {
	ticker := time.NewTicker(10*time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.ctx.Done(): return
		case <-ticker.C:
			if p.ws.WritePing(nil) != nil { p.close(); return }
		}
	}
}

func (s *console) readWS(p *stream) {
	defer p.close()
	var lastSync time.Time
	for p.ctx.Err() == nil {
		op, data, err := p.ws.ReadMessage(8192)
		if err != nil { return }
		now := time.Now()
		var msg struct {
			Type string `json:"type"`
			Seq uint32 `json:"seq"`
			Event inputEvent `json:"event"`
		}
		if op == wsBinary {
			var ok bool
			msg.Event, msg.Seq, ok = decodeMotion(data, p.source.ID)
			if !ok { return }
			msg.Type = "input"
		} else if json.Unmarshal(data, &msg) != nil {
			return
		}
		switch msg.Type {
		case "lease", "keyframe":
			s.mu.Lock()
			valid := s.stream == p && s.owns(p.streamRef) && s.token != "" && time.Now().Before(s.tokenExpiry)
			if valid && msg.Type == "lease" { p.expires = now.Add(streamLease) }
			s.mu.Unlock()
			if !valid { return }
			if msg.Type == "keyframe" && now.Sub(lastSync) >= 500*time.Millisecond {
				lastSync = now
				go p.syncFrame(s.bridge)
			}
		case "input":
			reply := "Read-only stream"
			if !p.readOnly { reply = s.applyInput(p, msg.Event, now) }
			ack, _ := json.Marshal(struct {
				Type string `json:"type"`
				Seq uint32 `json:"seq"`
				Reply string `json:"reply"`
			}{"ack", msg.Seq, reply})
			if p.ws.WriteText(ack) != nil { return }
		default:
			_ = p.ws.WriteClose(1008, "Unsupported stream message")
			return
		}
	}
}

func (p *stream) writeMedia(kind byte, pts int64, data []byte) error {
	frame := make([]byte, 9+len(data))
	frame[0] = kind
	binary.BigEndian.PutUint64(frame[1:], uint64(pts))
	copy(frame[9:], data)
	return p.ws.WriteBinary(frame)
}

func (p *stream) sendAudioWS() {
	defer p.audio.conn.Close()
	for p.ctx.Err() == nil {
		pts, opus, err := p.audio.next()
		if err != nil { return }
		if len(opus) > 0 && p.writeMedia(2, pts, opus) != nil {
			p.close()
			return
		}
	}
}

func (p *stream) sendAudioRTP(track interface{ WriteRTP(*rtp.Packet) error }) {
	defer p.audio.conn.Close()
	seq := rtp.NewRandomSequencer()
	header := rtp.Header{Version: 2, Marker: true, Timestamp: rand.Uint32()}
	for p.ctx.Err() == nil {
		_, opus, err := p.audio.next()
		if err != nil { return }
		if len(opus) == 0 || !p.connected.Load() { continue }
		header.SequenceNumber = seq.NextSequenceNumber()
		if err := track.WriteRTP(&rtp.Packet{Header: header, Payload: opus}); err != nil { return }
		header.Marker = false
		header.Timestamp += 960
	}
}

// The authenticated offer owns exactly one ordered channel. Never block Pion
// callbacks on Android, and never run queued events on a replacement stream.
func (s *console) acceptInput(p *stream) {
	var claimed atomic.Bool
	p.pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() != "abolt.input" || !dc.Ordered() || dc.MaxRetransmits() != nil ||
			dc.MaxPacketLifeTime() != nil || !claimed.CompareAndSwap(false, true) {
			go dc.Close()
			return
		}
		type queued struct { msg webrtc.DataChannelMessage; at time.Time }
		queue := make(chan queued, 16)
		dc.OnClose(func() { go p.close() })
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			if len(msg.Data) > 8192 || (!msg.IsString && len(msg.Data) > 13) { go p.close(); return }
			select {
			case <-p.ctx.Done():
			case queue <- queued{msg, time.Now()}:
			default:
				// Dropping an UP would leave a pressed pointer. Close to cancel it.
				go p.close()
			}
		})
		go func() {
			for {
				select {
				case <-p.ctx.Done(): return
				case item := <-queue:
					var event inputEvent
					var seq uint32
					if item.msg.IsString {
						if json.Unmarshal(item.msg.Data, &event) != nil { p.close(); return }
					} else {
						if !p.connected.Load() || p.source == nil { p.close(); return }
						var ok bool
						event, seq, ok = decodeMotion(item.msg.Data, p.source.ID)
						if !ok { p.close(); return }
					}
					reply := s.applyInput(p, event, item.at)
					if seq != 0 { reply = strconv.FormatUint(uint64(seq), 10) + ":" + reply }
					if p.ctx.Err() != nil { return }
					if dc.BufferedAmount() > 65536 || dc.SendText(reply) != nil { p.close(); return }
				}
			}
		}()
	})
}

// One reply per event gives the client a small sliding window without a full
// request/response round trip per move. No input data is echoed or logged.
func (s *console) applyInput(p *stream, event inputEvent, queuedAt time.Time) string {
	lock := s.inputLock(p.workspace)
	lock.Lock()
	defer lock.Unlock()
	s.mu.Lock()
	valid := !p.readOnly && s.stream == p && s.owns(p.streamRef) && s.token != "" && time.Now().Before(s.tokenExpiry)
	s.mu.Unlock()
	if !valid || !p.connected.Load() { return "Stream ended; reconnect to continue" }
	p.metrics.waiting.add(time.Since(queuedAt))
	args, problem := event.arguments(p, false)
	if problem != "" { return problem }
	ctx, cancel := context.WithTimeout(p.ctx, 3*time.Second)
	defer cancel()
	_, err := p.inputCall(ctx, s.bridge, args, event)
	auditWeb(p.workspace, event, err)
	if err == nil { return "ok" }
	var rejected bridgeRejection
	if errors.As(err, &rejected) { return rejected.Error() }
	return "Android bridge unavailable"
}

func (p *stream) syncFrame(b bridge) {
	ctx, cancel := context.WithTimeout(p.ctx,2*time.Second)
	defer cancel()
	_, _ = b.call(ctx,"video-sync",p.workspace)
}

// Run control RPCs outside the RTCP reader. One worker and a bounded queue
// per live stream prevent slow devices from accumulating changes.
func (p *stream) adjustRate(b bridge, ssrc uint32, ceiling int, feedback <-chan rtcp.ReceptionReport) {
	controller := rateController{ssrc: ssrc, ceiling: ceiling, current: ceiling}
	for {
		select {
		case <-p.ctx.Done():
			return
		case report := <-feedback:
			if !p.connected.Load() || p.ctx.Err() != nil {
				continue
			}
			now := time.Now()
			pressure := p.settings.Latency != "stable" && p.metrics.congested(now)
			target := controller.feedback(now, report, pressure)
			if target == controller.current {
				continue
			}
			ctx, cancel := context.WithTimeout(p.ctx, 1500*time.Millisecond)
			reply, err := b.call(ctx, "video-bitrate", p.workspace, p.source.ID, strconv.Itoa(target))
			cancel()
			if err != nil {
				var rejected bridgeRejection
				if errors.As(err, &rejected) { return }
				controller.recordChange(time.Now(), target, false)
				continue
			}
			var result struct{ Applied bool }
			if json.Unmarshal(reply, &result) != nil || !result.Applied {
				return // This encoder cannot change bitrate during a live stream.
			}
			controller.recordChange(time.Now(), target, true)
		}
	}
}

func (p *stream) readFeedback(b bridge, sender *webrtc.RTPSender, ceiling int, adaptive bool) {
	var last time.Time
	var feedback chan rtcp.ReceptionReport
	if adaptive && ceiling > minimumBitrate {
		if enc := sender.GetParameters().Encodings; len(enc) == 1 {
			feedback = make(chan rtcp.ReceptionReport, 4)
			go p.adjustRate(b, uint32(enc[0].SSRC), ceiling, feedback)
		}
	}
	for {
		packets, _, err := sender.ReadRTCP()
		if err != nil { return }
		for _, packet := range packets {
			switch report := packet.(type) {
			case *rtcp.ReceiverReport:
				if feedback == nil { continue }
				for _, block := range report.Reports {
					select {
					case feedback <- block:
					default:
					}
				}
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				if time.Since(last) > 500*time.Millisecond { last = time.Now(); go p.syncFrame(b) }
			}
		}
	}
}

func (p *stream) sendVideo(b bridge, fps int) {
	defer p.close()
	type videoFrame struct {
		pts     int64
		data    []byte
		queueUs uint32
		err     error
	}
	frames := make(chan videoFrame, 1)
	go func() {
		defer close(frames)
		for p.ctx.Err() == nil {
			pts, data, err := p.source.next()
			var copied []byte
			if len(data) > 0 {
				copied = make([]byte, len(data))
				copy(copied, data)
			}
			select {
			case frames <- videoFrame{pts: pts, data: copied, queueUs: p.source.queueUs, err: err}:
			case <-p.ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	var packetizer *videoPacketizer
	if p.ws == nil { packetizer = newVideoPacketizer(fps) }
	started := false
	var lastRequest time.Time
	var pendingIDR []byte
	var pendingPTS int64
	var pendingQueueUs uint32
	writeFrame := func(pts int64, data []byte, queueUs uint32, isKey bool) bool {
		start := time.Now()
		if p.ws != nil {
			if p.writeMedia(1, pts, data) != nil { return false }
			p.metrics.sent(0, time.Since(start), fps, queueUs, isKey, 0, 0)
			return true
		}
		packets := packetizer.packetize(pts, data)
		sending := time.Now()
		for _, packet := range packets {
			if err := p.track.WriteRTP(packet); err != nil {
				return false
			}
		}
		p.metrics.sent(sending.Sub(start), time.Since(sending), fps, queueUs, isKey,
			packetizer.gapResets, packetizer.maxGapUs/1000)
		return true
	}
	for p.ctx.Err() == nil {
		select {
		case <-p.ctx.Done():
			return
		case <-p.connectedCh:
			// Flush the current IDR on ICE connection or after the WS hello.
			if p.connected.Load() && !started && len(pendingIDR) > 0 {
				if !writeFrame(pendingPTS, pendingIDR, pendingQueueUs, true) { return }
				pendingIDR = nil
				started = true
			}
		case frame, ok := <-frames:
			if !ok || frame.err != nil { return }
			pts, data, queueUs := frame.pts, frame.data, frame.queueUs
			if !p.connected.Load() {
				started = false
				lastRequest = time.Time{}
				// Retain a current IDR during startup so static screens emit
				// frame #1 without having to wait for the sync RPC.
				if len(data) > 0 {
					if annexBIDR(data) && len(data) <= 1<<20 {
						pendingIDR = data
						pendingPTS = pts
						pendingQueueUs = queueUs
					} else {
						pendingIDR = nil
					}
				}
				continue
			}
			if !started && len(pendingIDR) > 0 && len(data) == 0 {
				if !writeFrame(pendingPTS, pendingIDR, pendingQueueUs, true) { return }
				pendingIDR = nil
				started = true
				continue
			}
			isKey := len(data) > 0 && annexBIDR(data)
			if !started && !isKey {
				// A newer non-IDR arrived; drop any older pre-connect IDR and ask for a fresh keyframe.
				if len(data) > 0 {
					pendingIDR = nil
				}
				if lastRequest.IsZero() || time.Since(lastRequest) >= 250*time.Millisecond {
					lastRequest = time.Now()
					go p.syncFrame(b)
				}
				continue
			}
			if len(data) == 0 { continue }
			pendingIDR = nil
			started = true
			// TrackLocalStaticRTP supplies the negotiated SSRC and payload type.
			if !writeFrame(pts, data, queueUs, isKey) { return }
		}
	}
}
