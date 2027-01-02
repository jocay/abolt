//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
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

func (s *console) newVideoPeer(codec webrtc.RTPCodecCapability) (*webrtc.PeerConnection, error) {
	// Register only the screen format, keeping codec selection local to this offer.
	engine := &webrtc.MediaEngine{}
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: codec, PayloadType: 102,
	}, webrtc.RTPCodecTypeVideo); err != nil { return nil, err }
	api := webrtc.NewAPI(webrtc.WithMediaEngine(engine), webrtc.WithSettingEngine(s.settings))
	return api.NewPeerConnection(webrtc.Configuration{})
}

type stream struct {
	streamRef
	workspace string
	revision uint64
	readOnly bool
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
		p.cancel()
		if p.source != nil { _ = p.source.conn.Close() }
		_ = p.pc.Close()
	})
}

func (s *console) cancelOfferLocked() {
	if s.pending != nil { s.pending.cancel(); s.pending = nil }
}

func (s *console) offer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		streamRef
		Workspace string `json:"workspace"`
		Revision uint64 `json:"revision"`
		Video *videoSettings `json:"video"`
		Adaptive bool `json:"adaptive"`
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
	defer cancel()
	s.mu.Lock()
	if !s.guard(w,r) { s.mu.Unlock(); return }
	if !s.mayStream(req.Workspace, req.Revision) {
		s.mu.Unlock(); writeError(w,409,"Workspace ownership changed"); return
	}
	if until, ok := s.stopped[req.streamRef]; ok && time.Now().Before(until) {
		s.mu.Unlock()
		writeError(w,409,"Stream request was stopped"); return
	}
	if s.otherTab(req.Tab, req.Workspace) {
		s.mu.Unlock()
		writeError(w,409,"Another tab is controlling the phone; close it first")
		return
	}
	readOnly := !s.screen(req.Workspace).manual
	s.cancelOfferLocked()
	s.stopStreamLocked()
	s.pending = ticket
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.pending == ticket { s.pending = nil }
		s.mu.Unlock()
	}()

	codec := video.codec()
	pc, err := s.newVideoPeer(codec)
	if err != nil { writeError(w,503,"Could not create WebRTC connection"); return }
	live, stop := context.WithCancel(s.ctx)
	p := &stream{streamRef: req.streamRef, settings: video, workspace: req.Workspace, revision: req.Revision,
		readOnly: readOnly, pc: pc, ctx: live, cancel: stop, connectedCh: make(chan struct{}, 1)}
	committed := false
	defer func() { if !committed { p.close() } }()
	p.track, err = webrtc.NewTrackLocalStaticRTP(codec, "screen", req.Workspace)
	if err != nil { writeError(w,503,"Could not create H.264 track"); return }
	sender, err := pc.AddTrack(p.track)
	if err != nil { writeError(w,503,"Could not attach H.264 track"); return }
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
	if local == nil || !strings.Contains(local.SDP, "a=sendonly") || !strings.Contains(local.SDP, "a=candidate:") {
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
	s.mu.Lock()
	if ctx.Err() != nil || s.pending != ticket || !s.authorized(r) || !s.mayStream(p.workspace, p.revision) {
		s.mu.Unlock()
		writeError(w,409,"Stream request was superseded"); return
	}
	s.pending = nil
	p.expires = time.Now().Add(streamLease)
	s.stream = p
	if a.reservedTab == req.Tab { a.reservedTab = "" }
	committed = true
	s.mu.Unlock()
	go p.sendVideo(s.bridge, video.FPS)
	go p.readFeedback(s.bridge, sender, video.Bitrate, req.Adaptive)
	actualVideo := video
	if p.readOnly {
		actualVideo.Size = min(p.source.Width, p.source.Height)
		if !actualVideo.valid() {
			actualVideo.Size = video.Size
		}
	}
	writeJSON(w, 200, struct {
		Answer   *webrtc.SessionDescription `json:"answer"`
		Video    videoSettings              `json:"video"`
		ReadOnly bool                       `json:"read_only"`
		geometry
	}{local, actualVideo, p.readOnly, p.source.geometry})
}

func videoOffer(sdp string) bool {
	var video, data, recv, inVideo bool
	for _, raw := range strings.Split(sdp,"\n") {
		line := strings.TrimSuffix(raw,"\r")
		if strings.HasPrefix(line,"m=") {
			fields := strings.Fields(line)
			if len(fields) < 4 || fields[1] == "0" { return false }
			inVideo = fields[0] == "m=video"
			switch {
			case inVideo && !video:
				video = true
			case fields[0] == "m=application" && !data && len(fields) == 4 &&
				fields[2] == "UDP/DTLS/SCTP" && fields[3] == "webrtc-datachannel":
				data = true
			default:
				return false
			}
		} else if inVideo {
			switch line {
			case "a=recvonly": recv = true
			case "a=sendrecv", "a=sendonly", "a=inactive": return false
			}
		}
	}
	return video && recv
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

	packetizer := newVideoPacketizer(fps)
	started := false
	var lastRequest time.Time
	var pendingIDR []byte
	var pendingPTS int64
	var pendingQueueUs uint32
	writeFrame := func(pts int64, data []byte, queueUs uint32, isKey bool) bool {
		start := time.Now()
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
			// Immediately flush the current cached IDR on ICE Connected without waiting for bridge heartbeat.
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
				// Retain the latest current IDR across ICE handshake so static screens
				// emit frame #1 immediately once connected without waiting for a sync RPC.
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
