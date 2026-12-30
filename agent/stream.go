package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

var h264Codec = webrtc.RTPCodecCapability{
	MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
	SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
	RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"}},
}

type stream struct {
	streamRef
	workspace string
	pc *webrtc.PeerConnection
	track *webrtc.TrackLocalStaticSample
	source *videoSource
	expires time.Time // console.mu
	ctx context.Context
	cancel context.CancelFunc
	connected atomic.Bool
	closed atomic.Bool
	once sync.Once
}

type offerTicket struct {
	streamRef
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
		SDP string `json:"sdp"`
	}
	if !readJSON(w,r,96<<10,&req) { return }
	if !tabPattern.MatchString(req.Tab) || !tabPattern.MatchString(req.ID) || !workspaceID(req.Workspace) || !videoOffer(req.SDP) {
		writeError(w,400,"Expected one receive-only video offer"); return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 16*time.Second)
	ticket := &offerTicket{streamRef:req.streamRef, cancel:cancel}
	defer cancel()
	s.mu.Lock()
	if !s.guard(w,r) { s.mu.Unlock(); return }
	if until, ok := s.stopped[req.streamRef]; ok && time.Now().Before(until) {
		s.mu.Unlock()
		writeError(w,409,"Stream request was stopped"); return
	}
	if (s.pending != nil && s.pending.Tab != req.Tab) || (s.stream != nil &&
		!s.stream.closed.Load() && time.Now().Before(s.stream.expires) && s.stream.Tab != req.Tab) {
		s.mu.Unlock()
		writeError(w,409,"Another tab is controlling the phone; close it first")
		return
	}
	s.cancelOfferLocked()
	s.stopStreamLocked()
	s.pending = ticket
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.pending == ticket { s.pending = nil }
		s.mu.Unlock()
	}()

	pc, err := s.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil { writeError(w,503,"Could not create WebRTC connection"); return }
	live, stop := context.WithCancel(s.ctx)
	p := &stream{streamRef:req.streamRef, workspace:req.Workspace, pc:pc, ctx:live, cancel:stop}
	committed := false
	defer func() { if !committed { p.close() } }()
	p.track, err = webrtc.NewTrackLocalStaticSample(h264Codec, "screen", req.Workspace)
	if err != nil { writeError(w,503,"Could not create H.264 track"); return }
	sender, err := pc.AddTrack(p.track)
	if err != nil { writeError(w,503,"Could not attach H.264 track"); return }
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
	p.source, err = s.bridge.video(ctx, p.workspace)
	if err != nil { reportBridgeError(w,err); return }
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		p.connected.Store(state == webrtc.PeerConnectionStateConnected)
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			// Closing Pion from its own callback would risk waiting on that callback.
			go p.close()
		}
	})
	s.mu.Lock()
	if ctx.Err() != nil || s.pending != ticket || !s.authorized(r) {
		s.mu.Unlock()
		writeError(w,409,"Stream request was superseded"); return
	}
	s.pending = nil
	p.expires = time.Now().Add(streamLease)
	s.stream = p
	committed = true
	s.mu.Unlock()
	go p.sendVideo(s.bridge)
	go p.readFeedback(s.bridge, sender)
	writeJSON(w,200,struct {
		Answer *webrtc.SessionDescription `json:"answer"`
		geometry
	}{local,p.source.geometry})
}

func videoOffer(sdp string) bool {
	var media int
	var recv bool
	for _, raw := range strings.Split(sdp,"\n") {
		line := strings.TrimSuffix(raw,"\r")
		if strings.HasPrefix(line,"m=") {
			media++
			fields := strings.Fields(line)
			if media != 1 || len(fields) < 4 || fields[0] != "m=video" || fields[1] == "0" { return false }
		}
		if media == 1 && line == "a=recvonly" { recv = true }
	}
	return media == 1 && recv
}

func (p *stream) syncFrame(b bridge) {
	ctx, cancel := context.WithTimeout(p.ctx,2*time.Second)
	defer cancel()
	_, _ = b.call(ctx,"video-sync",p.workspace)
}

func (p *stream) readFeedback(b bridge, sender *webrtc.RTPSender) {
	var last time.Time
	for {
		packets, _, err := sender.ReadRTCP()
		if err != nil { return }
		for _, packet := range packets {
			switch packet.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				if time.Since(last) > 500*time.Millisecond { last = time.Now(); p.syncFrame(b) }
			}
		}
	}
}

func annexBIDR(data []byte) bool {
	for i := 2; i+1 < len(data); i++ {
		if data[i-2] == 0 && data[i-1] == 0 && data[i] == 1 && data[i+1]&31 == 5 { return true }
	}
	return false
}

func (p *stream) sendVideo(b bridge) {
	defer p.close()
	var lastPTS int64
	started := false
	requested := false
	for p.ctx.Err() == nil {
		pts, data, err := p.source.next()
		if err != nil { return }
		if !p.connected.Load() { started, requested = false, false; continue }
		if !requested {
			requested = true
			go p.syncFrame(b)
		}
		if len(data) == 0 || (!started && !annexBIDR(data)) { continue }
		duration := 33*time.Millisecond
		if started && pts > lastPTS {
			delta := pts-lastPTS
			if delta < 500000 { duration = time.Duration(delta)*time.Microsecond }
		}
		lastPTS, started = pts, true
		if err := p.track.WriteSample(media.Sample{Data:data, Duration:duration}); err != nil { return }
	}
}
