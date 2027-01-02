//go:build linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func TestDownloadFileNames(t *testing.T) {
	for _, name := range []string{"a", "报告 1.0 (2)+_[终版]@-a.txt", "demo.APK", strings.Repeat("中", 180)} {
		if !validFileName(name) {
			t.Errorf("rejected %q", name)
		}
		r := httptest.NewRequest("POST", "/api/files/upload?name="+url.QueryEscape(name), nil)
		if uploadName(r) != name {
			t.Fatal("invalid query decoding")
		}
		r.Header.Set("X-File-Name", url.PathEscape(name))
		if uploadName(r) != name {
			t.Fatal("invalid header decoding")
		}
	}
	for _, name := range []string{"", ".", "..", ".hidden", "a..b", "a/b", "a\\b", "a\x00z", "a\n", "x\r.txt", "a\tb", "a\"", "a:", "a%b", "x\x7f", "😀", "x\xff", strings.Repeat("中", 181)} {
		if validFileName(name) {
			t.Errorf("accepted %q", name)
		}
	}
	for _, raw := range []string{"%2e%2e%2fsecret", "a%5Cb", "%00", "%252F", "%xx", "%FF", "%0d%0a", "%2Ehidden"} {
		r := httptest.NewRequest("POST", "/api/files/upload?name=safe", nil)
		r.Header.Set("X-File-Name", raw)
		if validFileName(uploadName(r)) {
			t.Errorf("accepted encoded name %q", raw)
		}
	}
}

func transferConsole() *console {
	return &console{ctx: context.Background(), address: "phone.example", publicOrigin: "https://public.example", publicHost: "public.example",
		screens: &workspaces{human: workspaceState{revision: 1, manual: true}, ai: workspaceState{revision: 2}},
		token:   "session", tokenExpiry: time.Now().Add(time.Hour), stopped: make(map[streamRef]time.Time)}
}

func TestFileAndClipboardHTTP(t *testing.T) {
	s := transferConsole()
	handler := s.routes()
	const origin = "https://phone.example"
	const jsonType = "application/json"
	const octets = "application/octet-stream"
	request := func(method, path, body, kind string, login bool, length int64, origins ...string) int {
		t.Helper()
		r := httptest.NewRequest(method, origin+"/api/"+path, strings.NewReader(body))
		if login {
			r.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
		}
		if kind != "" {
			r.Header.Set("Content-Type", kind)
		}
		for _, o := range origins {
			r.Header.Add("Origin", o)
		}
		if kind == octets {
			r.ContentLength = length
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if !strings.Contains(w.Header().Get("Content-Security-Policy"), "connect-src 'self' wss:") {
			t.Fatal("missing WSS CSP")
		}
		return w.Code
	}
	for _, path := range []string{"clipboard", "files", "files/download?name=hello"} {
		if got := request("GET", path, "", "", false, 0); got != 401 {
			t.Errorf("%s unauthenticated: %d", path, got)
		}
		if got := request("GET", path, "", "", true, 0, "https://elsewhere.example"); got != 403 {
			t.Errorf("%s origin: %d", path, got)
		}
	}
	for _, path := range []string{"clipboard", "files/delete", "files/install", "files/upload?name=a"} {
		kind := jsonType
		if strings.HasPrefix(path, "files/upload") {
			kind = octets
		}
		if got := request("POST", path, "{}", kind, false, 2, origin); got != 401 {
			t.Errorf("%s unauthenticated: %d", path, got)
		}
		for _, origins := range [][]string{nil, {origin, origin}, {"https://elsewhere.example"}} {
			if got := request("POST", path, "{}", kind, true, 2, origins...); got != 403 {
				t.Errorf("%s origin: %d", path, got)
			}
		}
	}
	if got := request("GET", "files/download?name=..%2Fpasswd", "", "", true, 0); got != 400 {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		path, body, kind string
		length           int64
		want             int
	}{
		{"files/upload?name=a", "", jsonType, 0, 403},
		{"files/upload?name=a", "", octets, -1, 411},
		{"files/upload?name=a", "", octets, maxUpload + 1, 413},
		{"files/upload?name=%2Ehidden", "", octets, 0, 400},
		{"files/upload", "", octets, 0, 400},
		{"files/delete", `{"name":"a/b"}`, jsonType, 0, 400},
		{"files/delete", "", octets, 0, 403},
		{"files/install", `{"workspace":"human","name":"demo.zip"}`, jsonType, 0, 400},
		{"files/install", `{"workspace":"human","name":".hidden.apk"}`, jsonType, 0, 400},
		{"files/install", `{"workspace":"ai","name":"demo.apk"}`, jsonType, 0, 409},
		{"clipboard", `{"workspace":"human"}`, jsonType, 0, 400},
		{"clipboard", `{"workspace":"other","text":"ok"}`, jsonType, 0, 400},
		{"clipboard", `{"workspace":"human","text":"` + strings.Repeat("😀", 2001) + `"}`, jsonType, 0, 400},
		{"clipboard", `{"workspace":"ai","text":"` + strings.Repeat("😀", 2000) + `"}`, jsonType, 0, 409},
		{"clipboard", `{"workspace":"ai","text":""}`, jsonType, 0, 409},
		{"clipboard", "", octets, 0, 403},
	} {
		if got := request("POST", tc.path, tc.body, tc.kind, true, tc.length, s.publicOrigin); got != tc.want {
			t.Errorf("%s: got %d want %d", tc.path, got, tc.want)
		}
	}
	s.screens.human.switching = true
	for path, body := range map[string]string{"clipboard": `{"workspace":"human","text":"ok"}`, "files/install": `{"workspace":"human","name":"app.apk"}`} {
		if got := request("POST", path, body, jsonType, true, 0, origin); got != 409 {
			t.Errorf("%s during handback: %d", path, got)
		}
	}
}

func TestWSStreamGuard(t *testing.T) {
	s := transferConsole()
	handler := s.routes()
	tab := strings.Repeat("a", 32)
	id := strings.Repeat("b", 32)
	path := "/api/ws-stream?workspace=human&revision=1&tab=" + tab + "&id=" + id
	try := func(path string, login bool, want int, origins ...string) {
		t.Helper()
		r := wsRequest(path)
		if login {
			r.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
		}
		for _, origin := range origins {
			r.Header.Add("Origin", origin)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want || s.pending != nil {
			t.Fatalf("got %d want %d, pending=%v", w.Code, want, s.pending)
		}
	}
	o := s.publicOrigin
	try(path, true, 403)
	try(path, true, 403, o, o)
	try(path, true, 403, "https://untrusted.example")
	try(path, false, 401, o)
	try(path+"&audio=bad", true, 400, o)
	try(path+"&size=200", true, 422, o)
	try(path+"&fps=no", true, 422, o)
	try(path+"&latency=bad", true, 422, o)
	try(strings.Replace(path, "revision=1", "revision=0", 1), true, 409, o)
	ref := streamRef{Tab: tab, ID: id}
	s.stopped[ref] = time.Now().Add(time.Minute)
	try(path, true, 409, o)
	delete(s.stopped, ref)
	s.screens.human.reservedTab = strings.Repeat("c", 32)
	s.screens.human.reservedUntil = time.Now().Add(time.Second)
	try(path, true, 409, o)
	s.screens.human.reservedTab = ""
	other := &stream{streamRef: streamRef{Tab: strings.Repeat("c", 32), ID: id}, workspace: "human", revision: 1, expires: time.Now().Add(streamLease)}
	s.stream = other
	try(path, true, 409, o)
	if s.stream != other || other.closed.Load() {
		t.Fatal("took over another tab")
	}
	s.stream = nil
	s.screens.human.manual = false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticket := &offerTicket{streamRef: ref, workspace: "human", cancel: cancel}
	r := wsRequest(path)
	r.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
	if ro, ok := s.beginStream(httptest.NewRecorder(), r, ticket, 1); !ok || !ro {
		t.Fatal("managed stream must be read-only")
	}
	stop := httptest.NewRequest("POST", "/api/stop", strings.NewReader(`{"tab":"`+tab+`","stream_id":"`+id+`"}`))
	stop.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
	s.stop(httptest.NewRecorder(), stop)
	if ctx.Err() == nil || s.commitStream(ctx, r, ticket, &stream{streamRef: ref, workspace: "human", revision: 1, readOnly: true}) {
		t.Fatal("stopped stream was resurrected")
	}
}

// Console and media integration uses the Linux agent types.
func TestWSHelloWithoutAudio(t *testing.T) {
	c, wire := wsPair()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &stream{ws: c, ctx: ctx, cancel: cancel, transport: "ws", readOnly: true, settings: defaultVideo,
		source: &videoSource{geometry: geometry{ID: "rotated", Width: 1920, Height: 1080, Rotation: 1}}}
	request, stop := context.WithCancel(ctx)
	stop()
	p.openAudio(request, bridge{})
	if err := p.helloWS(); err != nil {
		t.Fatal(err)
	}
	var hello struct {
		Type, Transport string
		Video           videoSettings
		Geometry        geometry
		ReadOnly        bool   `json:"read_only"`
		Enabled         *bool  `json:"audio_enabled"`
		Error           string `json:"audio_error"`
	}
	if err := json.Unmarshal(serverFrame(t, wire, wsText), &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Type != "hello" || hello.Transport != "ws" || !hello.ReadOnly || hello.Video.Size != 1080 ||
		hello.Geometry != p.source.geometry || hello.Enabled == nil || *hello.Enabled || hello.Error == "" || p.closed.Load() {
		t.Fatalf("invalid fallback hello: %+v", hello)
	}
}

func TestWSReadOnlyInputAndLease(t *testing.T) {
	c, wire := wsPair(clientFrame(0x81, []byte(`{"type":"lease"}`)),
		clientFrame(0x81, []byte(`{"type":"input","seq":1,"event":{"action":"key","value":"enter"}}`)),
		clientFrame(0x82, []byte{0, 0, 0, 7, 6, 0, 3, 0, 4}))
	s := &console{screens: &workspaces{}, token: "active", tokenExpiry: time.Now().Add(time.Hour)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &stream{ws: c, ctx: ctx, cancel: cancel, workspace: "ai", source: &videoSource{geometry: geometry{ID: "screen"}},
		readOnly: true, expires: time.Now().Add(time.Second)}
	s.stream = p
	before := time.Now()
	s.readWS(p)
	if p.expires.Before(before.Add(streamLease)) || !p.closed.Load() {
		t.Fatal("lease or EOF ignored")
	}
	for _, seq := range []int{1, 7} {
		var msg struct {
			Type, Reply string
			Seq         int
		}
		if json.Unmarshal(serverFrame(t, wire, wsText), &msg) != nil || msg.Type != "ack" || msg.Seq != seq || msg.Reply != "Read-only stream" {
			t.Fatal(msg)
		}
	}
}

func TestWSVideoStartsWithIDR(t *testing.T) {
	var raw []byte
	idr := []byte{0, 0, 0, 1, 0x65, 1}
	delta := []byte{0, 0, 1, 0x41, 2}
	for i, frame := range [][]byte{delta, nil, idr, nil, delta} {
		raw = binary.BigEndian.AppendUint32(raw, uint32(len(frame)))
		if frame != nil {
			raw = binary.BigEndian.AppendUint64(raw, uint64(i*20000))
			raw = binary.BigEndian.AppendUint32(raw, 123)
			raw = append(raw, frame...)
		}
	}
	c, wire := wsPair()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &stream{ws: c, ctx: ctx, cancel: cancel, workspace: "human", source: &videoSource{
		conn: &wsWire{}, profiled: true, reader: bufio.NewReader(bytes.NewReader(raw)),
	}}
	p.connected.Store(true)
	p.sendVideo(bridge{}, 30)
	for i, frame := range [][]byte{idr, delta} {
		got := serverFrame(t, wire, wsBinary)
		if len(got) != 9+len(frame) || got[0] != 1 || binary.BigEndian.Uint64(got[1:]) != uint64((i+1)*40000) || !bytes.Equal(got[9:], frame) {
			t.Fatalf("invalid WS video frame %x", got)
		}
	}
	if wire.Len() != 0 || !p.closed.Load() {
		t.Fatal("unexpected data or missing teardown")
	}
}

func TestAudioFrames(t *testing.T) {
	data := []byte{0xf8, 0xff, 0xfe}
	raw := binary.BigEndian.AppendUint32(make([]byte, 4), uint32(len(data)))
	raw = binary.BigEndian.AppendUint64(raw, 12345)
	raw = append(raw, data...)
	raw = binary.BigEndian.AppendUint32(raw, 4097)
	wire := &wsWire{}
	source := &audioSource{conn: wire, reader: bufio.NewReader(bytes.NewReader(raw))}
	c, out := wsPair()
	p := &stream{ws: c, ctx: context.Background(), audio: source}
	p.sendAudioWS()
	if !bytes.Equal(serverFrame(t, out, wsBinary), append([]byte{2}, raw[8:19]...)) || out.Len() != 0 || p.closed.Load() || wire.closed != 1 {
		t.Fatal("heartbeat, Opus frame or audio-only shutdown")
	}
	if err := p.writeMedia(1, 12345, data); err != nil || !bytes.Equal(serverFrame(t, out, wsBinary), append([]byte{1}, raw[8:19]...)) {
		t.Fatal("bad video frame")
	}
}

type opusPackets []rtp.Packet

func (packets *opusPackets) WriteRTP(packet *rtp.Packet) error {
	*packets = append(*packets, *packet)
	return nil
}

func TestOpusRTPClockAndMarker(t *testing.T) {
	var raw []byte
	for i := range 3 {
		raw = binary.BigEndian.AppendUint32(raw, 0) // heartbeat
		raw = binary.BigEndian.AppendUint32(raw, 3)
		raw = binary.BigEndian.AppendUint64(raw, uint64(50000*i))
		raw = append(raw, 0xf8, 0xff, 0xfe)
	}
	source := &audioSource{conn: &wsWire{}, reader: bufio.NewReader(bytes.NewReader(raw))}
	p := &stream{ctx: context.Background(), audio: source}
	p.connected.Store(true)
	var packets opusPackets
	p.sendAudioRTP(&packets)
	if len(packets) != 3 || p.closed.Load() {
		t.Fatal("audio EOF should leave video running")
	}
	for i, packet := range packets {
		if packet.Version != 2 || packet.Marker != (i == 0) ||
			packet.Timestamp-packets[0].Timestamp != uint32(i*960) ||
			packet.SequenceNumber-packets[0].SequenceNumber != uint16(i) ||
			!bytes.Equal(packet.Payload, []byte{0xf8, 0xff, 0xfe}) {
			t.Fatalf("bad Opus packet %d: %+v", i, packet)
		}
	}
}

func TestOptionalAudioOffer(t *testing.T) {
	video := "m=video 9 UDP/TLS/RTP/SAVPF 102\r\na=recvonly\r\n"
	audio := "m=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=rtpmap:111 opus/48000/2\r\na=recvonly\r\n"
	data := "m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n"
	for _, valid := range []string{video, video + audio, audio + video + data, video + data + audio} {
		if !videoOffer(valid) || offersOpus(valid) != strings.Contains(valid, "m=audio") {
			t.Fatal(valid)
		}
	}
	for _, bad := range []string{audio, video + audio + audio, video + audio + "a=sendonly\r\n", video + strings.Replace(audio, "recvonly", "sendrecv", 1),
		video + strings.Replace(audio, "a=recvonly", "", 1) + data, strings.Replace(video, "a=recvonly", "", 1) + audio} {
		if videoOffer(bad) {
			t.Fatalf("accepted %q", bad)
		}
	}
	if offersOpus(strings.Replace(audio, "rtpmap:111", "rtpmap:112", 1)) {
		t.Fatal("mismatched payload type")
	}
}

func TestWebRTCAudioNegotiation(t *testing.T) {
	s := &console{}
	browser, err := s.newVideoPeer(defaultVideo.codec(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := browser.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	offer, err := browser.CreateOffer(nil)
	if err != nil || !videoOffer(offer.SDP) || !offersOpus(offer.SDP) {
		t.Fatal("offer", err, offer.SDP)
	}
	for _, withAudio := range []bool{true, false} {
		pc, err := s.newVideoPeer(defaultVideo.codec(), withAudio)
		if err != nil {
			t.Fatal(err)
		}
		defer pc.Close()
		codecs := []webrtc.RTPCodecCapability{defaultVideo.codec()}
		if withAudio {
			codecs = append(codecs, opusCodec)
		}
		for _, codec := range codecs {
			track, err := webrtc.NewTrackLocalStaticRTP(codec, codec.MimeType, "human")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pc.AddTrack(track); err != nil {
				t.Fatal(err)
			}
		}
		if err := pc.SetRemoteDescription(offer); err != nil {
			t.Fatal(err)
		}
		answer, err := pc.CreateAnswer(nil)
		if err != nil || !sendingMedia(answer.SDP, "video") || sendingMedia(answer.SDP, "audio") != withAudio {
			t.Fatal("answer", err, answer.SDP)
		}
	}
}
