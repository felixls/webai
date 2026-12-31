package server

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/felixls/webai/config"
)

func TestSTTAddr(t *testing.T) {
	cases := []struct{ in, want string }{
		{"whisper.example.com:10300", "whisper.example.com:10300"},
		{"whisper.example.com", "whisper.example.com:10300"},
		{"ws://whisper.example.com:443", "whisper.example.com:443"},
		{"http://10.0.0.5:10300/path", "10.0.0.5:10300"},
	}
	for _, c := range cases {
		got, err := sttAddr(c.in)
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("%q: got %q, want %q", c.in, got, c.want)
		}
	}
	if _, err := sttAddr(""); err == nil {
		t.Error("empty STT URL must fail")
	}
}

// makeWav builds a mono/stereo 16-bit PCM WAV file.
func makeWav(rate int, channels int, values []float64) []byte {
	dataLen := len(values) * 2
	hdr := make([]byte, 44)
	copy(hdr[0:], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:], uint32(36+dataLen))
	copy(hdr[8:], "WAVE")
	copy(hdr[12:], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:], 16)
	binary.LittleEndian.PutUint16(hdr[20:], 1) // PCM
	binary.LittleEndian.PutUint16(hdr[22:], uint16(channels))
	binary.LittleEndian.PutUint32(hdr[24:], uint32(rate))
	binary.LittleEndian.PutUint32(hdr[28:], uint32(rate*channels*2))
	binary.LittleEndian.PutUint16(hdr[32:], uint16(channels*2))
	binary.LittleEndian.PutUint16(hdr[34:], 16)
	copy(hdr[36:], "data")
	binary.LittleEndian.PutUint32(hdr[40:], uint32(dataLen))
	out := append(hdr, make([]byte, dataLen)...)
	for i, v := range values {
		s := int16(v * 32767)
		binary.LittleEndian.PutUint16(out[44+i*2:], uint16(s))
	}
	return out
}

func TestDecodeAudioPassthrough(t *testing.T) {
	raw := []byte{1, 2, 3, 4}
	if got := decodeAudio(raw); len(got) != 4 {
		t.Errorf("non-WAV input must pass through, got %d bytes", len(got))
	}
}

func TestDecodeAudioResampleMix(t *testing.T) {
	// 8 kHz stereo: 1.0 in channel 0, -1.0 in channel 1 -> mono 0.0
	stereo := makeWav(8000, 2, []float64{1, -1, 1, -1})
	got := decodeAudio(stereo)
	if len(got) != 8 { // 2 mono frames of silence -> 4 samples at 16 kHz -> 8 bytes
		t.Fatalf("stereo mix: got %d bytes, want 8", len(got))
	}

	// 8 kHz mono full-scale sine-ish: 4 samples -> 8 samples at 16 kHz
	mono := makeWav(8000, 1, []float64{1, -1, 1, -1})
	got = decodeAudio(mono)
	if len(got) != 16 { // 4 samples * 2 (resample to 16k) * 2 bytes
		t.Fatalf("resample: got %d bytes, want 16", len(got))
	}
	v0 := float64(int16(binary.LittleEndian.Uint16(got[0:]))) / 32768
	if math.Abs(v0-1) > 0.01 {
		t.Errorf("first sample = %v, want ~1", v0)
	}
}

// fakeWyomingServer accepts one connection, collects the events, replies
// with a streaming transcript and closes.
func fakeWyomingServer(t *testing.T, wantChunks int) net.Conn {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		br := bufio.NewReader(conn)
		chunks := 0
		for {
			typ, _, payload, err := readWyomingEvent(br)
			if err != nil {
				break
			}
			switch typ {
			case "audio-chunk":
				chunks += len(payload)
			case "audio-stop":
				_ = writeWyomingEvent(conn, "transcript-start", map[string]any{}, nil)
				_ = writeWyomingEvent(conn, "transcript-chunk", map[string]any{"text": "hello"}, nil)
				_ = writeWyomingEvent(conn, "transcript-chunk", map[string]any{"text": "wyoming"}, nil)
				_ = conn.Close()
			}
			_ = chunks
		}
		if chunks != wantChunks {
			t.Errorf("server got %d audio bytes, want %d", chunks, wantChunks)
		}
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestWyomingTranscribe(t *testing.T) {
	pcm := make([]byte, 10000) // spans more than one 4 KB chunk
	conn := fakeWyomingServer(t, len(pcm))
	text, err := wyomingTranscribe(conn, pcm)
	if err != nil {
		t.Fatal(err)
	}
	if text != "hello wyoming" {
		t.Errorf("got %q, want %q", text, "hello wyoming")
	}
}

func TestHandleSTT(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		br := bufio.NewReader(conn)
		for {
			typ, _, _, err := readWyomingEvent(br)
			if err != nil {
				break
			}
			if typ == "audio-stop" {
				_ = writeWyomingEvent(conn, "transcript", map[string]any{"text": "hola mundo"}, nil)
				_ = conn.Close()
			}
		}
	}()

	srv := &server{cfg: config.Config{STTURL: ln.Addr().String()}, client: newHTTPClient()}
	req := httptest.NewRequest("POST", "/api/stt", bytes.NewReader(makeWav(16000, 1, []float64{0.5, -0.5})))
	req.Header.Set("Content-Type", "audio/wav")
	w := httptest.NewRecorder()
	srv.handleSTT(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Text != "hola mundo" {
		t.Errorf("got %q, want %q", resp.Text, "hola mundo")
	}

	// the X-Web-Stt-Url header overrides the server default
	req2 := httptest.NewRequest("POST", "/api/stt", bytes.NewReader(makeWav(16000, 1, []float64{0.1})))
	req2.Header.Set("X-Web-Stt-Url", "broken::addr")
	w2 := httptest.NewRecorder()
	srv.handleSTT(w2, req2)
	if w2.Code != http.StatusBadRequest {
		t.Errorf("bad STT URL: got %d, want %d", w2.Code, http.StatusBadRequest)
	}
}

func TestWyomingHeaderRoundTrip(t *testing.T) {
	payload := []byte{0xde, 0xad}
	var out bytes.Buffer
	if err := writeWyomingEvent(&out, "audio-chunk", map[string]any{"rate": 16000}, payload); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(&out)
	typ, data, pay, err := readWyomingEvent(br)
	if err != nil {
		t.Fatal(err)
	}
	if typ != "audio-chunk" {
		t.Errorf("type = %q", typ)
	}
	var d map[string]any
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatal(err)
	}
	if d["rate"].(float64) != 16000 {
		t.Errorf("data = %v", d)
	}
	if len(pay) != 2 || pay[0] != 0xde {
		t.Errorf("payload = %v", pay)
	}
}
