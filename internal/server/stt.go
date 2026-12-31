package server

// Speech-to-text via the Wyoming protocol (rhasspy/wyoming): the browser
// records the microphone, the server forwards 16 kHz mono PCM to a Wyoming
// STT server (e.g. faster-whisper) over TCP and returns the transcript.
//
// Wire format: JSONL header line + optional JSON data + optional binary
// payload:
//
//	{"type":"event_type","data_length":N,"payload_length":M}\n
//	<N bytes of JSON data>
//	<M bytes of binary payload>

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	sttRate        = 16000                   // Wyoming expects 16 kHz
	sttChunkSize   = 4096                    // audio-chunk payload size
	sttTimeout     = 30 * time.Second        // overall transcription deadline
	sttSettleTime  = 1500 * time.Millisecond // quiet time after the last text before resolving
	sttDefaultPort = "10300"
)

// sttAddr normalizes a Wyoming STT address: "host:port", "ws://host:port"
// and "http://host:port" all resolve to "host:port" for the TCP dial.
func sttAddr(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("empty STT URL")
	}
	if !strings.Contains(raw, "://") {
		raw = "tcp://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse STT URL %q: %w", raw, err)
	}
	host := u.Hostname()
	port := u.Port()
	if host == "" {
		return "", fmt.Errorf("STT URL %q has no host", raw)
	}
	if port == "" {
		port = sttDefaultPort
	}
	if _, err := strconv.Atoi(port); err != nil {
		return "", fmt.Errorf("STT URL %q has a non-numeric port", raw)
	}
	return net.JoinHostPort(host, port), nil
}

// handleSTT transcribes one uploaded recording. The body is the audio as
// WAV (16-bit PCM; any rate/channel layout is converted), and the Wyoming
// address comes from the X-Web-Stt-Url header or the server flag/env.
func (s *server) handleSTT(w http.ResponseWriter, r *http.Request) {
	addr := s.cfg.STTURL
	if v := strings.TrimSpace(r.Header.Get("X-Web-Stt-Url")); v != "" {
		addr = v
	}
	hostPort, err := sttAddr(addr)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad request body: "+err.Error(), "")
		return
	}
	if len(body) == 0 {
		writeError(w, http.StatusBadRequest, "audio is required", "")
		return
	}
	pcm := decodeAudio(body)

	conn, err := net.DialTimeout("tcp", hostPort, 10*time.Second)
	if err != nil {
		writeError(w, http.StatusBadGateway, "wyoming STT unreachable: "+err.Error(), "")
		return
	}
	text, err := wyomingTranscribe(conn, pcm)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error(), "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": text})
}

type wyomingHeader struct {
	Type          string `json:"type"`
	DataLength    int    `json:"data_length"`
	PayloadLength int    `json:"payload_length"`
}

func writeWyomingEvent(out io.Writer, typ string, data any, payload []byte) error {
	var dataBytes []byte
	if data != nil {
		var err error
		dataBytes, err = json.Marshal(data)
		if err != nil {
			return err
		}
	}
	h := wyomingHeader{Type: typ, DataLength: len(dataBytes), PayloadLength: len(payload)}
	line, err := json.Marshal(h)
	if err != nil {
		return err
	}
	if _, err := out.Write(append(line, '\n')); err != nil {
		return err
	}
	if len(dataBytes) > 0 {
		if _, err := out.Write(dataBytes); err != nil {
			return err
		}
	}
	if len(payload) > 0 {
		if _, err := out.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func readWyomingEvent(br *bufio.Reader) (string, []byte, []byte, error) {
	line, err := br.ReadBytes('\n')
	if err != nil {
		return "", nil, nil, err
	}
	var h wyomingHeader
	if err := json.Unmarshal(line, &h); err != nil {
		return "", nil, nil, fmt.Errorf("bad wyoming header: %w", err)
	}
	var data, payload []byte
	if h.DataLength > 0 {
		data = make([]byte, h.DataLength)
		if _, err := io.ReadFull(br, data); err != nil {
			return "", nil, nil, err
		}
	}
	if h.PayloadLength > 0 {
		payload = make([]byte, h.PayloadLength)
		if _, err := io.ReadFull(br, payload); err != nil {
			return "", nil, nil, err
		}
	}
	return h.Type, data, payload, nil
}

// wyomingTranscribe sends the PCM audio over an established connection and
// collects the transcript. Streaming servers send transcript-start plus
// transcript-chunk events; non-streaming ones a single transcript event.
// Reading stops when the server closes the connection or goes quiet for
// sttSettleTime after the last text (overall cap: sttTimeout).
func wyomingTranscribe(conn net.Conn, pcm []byte) (string, error) {
	defer func() { _ = conn.Close() }()

	out := bufio.NewWriter(conn)
	info := map[string]any{"rate": sttRate, "width": 2, "channels": 1}
	if err := writeWyomingEvent(out, "transcribe", map[string]any{"name": "webai"}, nil); err != nil {
		return "", err
	}
	if err := writeWyomingEvent(out, "audio-start", info, nil); err != nil {
		return "", err
	}
	for off := 0; off < len(pcm); off += sttChunkSize {
		end := min(off+sttChunkSize, len(pcm))
		if err := writeWyomingEvent(out, "audio-chunk", info, pcm[off:end]); err != nil {
			return "", err
		}
	}
	if err := writeWyomingEvent(out, "audio-stop", map[string]any{"timestamp": float64(time.Now().UnixMilli()) / 1000.0}, nil); err != nil {
		return "", err
	}
	if err := out.Flush(); err != nil {
		return "", err
	}

	br := bufio.NewReader(conn)
	var text strings.Builder
	deadline := time.Now().Add(sttTimeout)
	var last time.Time
	for {
		dl := deadline
		if !last.IsZero() {
			if settle := last.Add(sttSettleTime); settle.Before(dl) {
				dl = settle
			}
		}
		_ = conn.SetReadDeadline(dl)
		typ, data, _, err := readWyomingEvent(br)
		if err != nil {
			break // connection closed or quiet too long
		}
		switch typ {
		case "transcript-start":
			text.Reset()
			last = time.Time{}
		case "transcript", "transcript-chunk":
			var d struct {
				Text string `json:"text"`
			}
			if len(data) == 0 || json.Unmarshal(data, &d) == nil {
				if d.Text != "" {
					if text.Len() > 0 {
						text.WriteString(" ")
					}
					text.WriteString(d.Text)
					last = time.Now()
				}
			}
		}
	}

	got := strings.TrimSpace(text.String())
	if got == "" {
		return "", fmt.Errorf("no transcript from wyoming server")
	}
	return got, nil
}

// decodeAudio converts an uploaded recording to 16-bit little-endian PCM,
// mono, 16 kHz — what the Wyoming protocol expects. WAV (RIFF) is parsed
// and converted (8/16/32-bit int, 32-bit float, stereo mixed down, any
// rate resampled); anything that is not a RIFF file is treated as raw
// 16 kHz mono PCM16 and passed through untouched.
func decodeAudio(data []byte) []byte {
	samples, rate, channels, ok := parseWav(data)
	if !ok {
		return data
	}

	// mix down to mono
	mono := make([]float64, 0, len(samples)/channels)
	for i := 0; i < len(samples); i += channels {
		var sum float64
		for c := 0; c < channels && i+c < len(samples); c++ {
			sum += samples[i+c]
		}
		mono = append(mono, sum/float64(min(channels, len(samples)-i)))
	}

	// resample to 16 kHz (linear interpolation)
	var out []float64
	if rate > 0 && rate != sttRate && len(mono) > 0 {
		n := int(float64(len(mono)) * float64(sttRate) / float64(rate))
		out = make([]float64, n)
		for i := range out {
			pos := float64(i) * float64(rate) / float64(sttRate)
			ji := int(pos)
			frac := pos - float64(ji)
			if ji+1 < len(mono) {
				out[i] = mono[ji]*(1-frac) + mono[ji+1]*frac
			} else if ji < len(mono) {
				out[i] = mono[ji]
			}
		}
	} else {
		out = mono
	}

	buf := make([]byte, len(out)*2)
	for i, v := range out {
		s := v * 32767
		if s > 32767 {
			s = 32767
		} else if s < -32768 {
			s = -32768
		}
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(int16(s)))
	}
	return buf
}

// parseWav extracts normalized samples (-1..1), the sample rate and the
// channel count from a RIFF/WAVE payload. ok is false for non-WAV input.
func parseWav(data []byte) (samples []float64, rate int, channels int, ok bool) {
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, 0, 0, false
	}
	var pcmData []byte
	format := 1 // 1 = PCM integer, 3 = IEEE float
	bits := 16
	for i := 12; i+8 <= len(data); {
		id := string(data[i : i+4])
		size := int(binary.LittleEndian.Uint32(data[i+4 : i+8]))
		body := i + 8
		if body+size > len(data) {
			size = len(data) - body
		}
		switch id {
		case "fmt ":
			if size >= 16 {
				channels = int(binary.LittleEndian.Uint16(data[body+2:]))
				rate = int(binary.LittleEndian.Uint32(data[body+4:]))
				format = int(binary.LittleEndian.Uint16(data[body+14:]))
			}
			if size >= 20 {
				bits = int(binary.LittleEndian.Uint16(data[body+16:]))
			}
		case "data":
			pcmData = data[body : body+size]
		}
		i = body + size
		if size%2 == 1 {
			i++ // chunks are word aligned
		}
	}
	if rate == 0 || channels == 0 || len(pcmData) == 0 {
		return nil, 0, 0, false
	}

	switch {
	case format == 3 && bits == 32:
		samples = make([]float64, len(pcmData)/4)
		for i := range samples {
			samples[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(pcmData[i*4:])))
		}
	case format == 3 && bits == 64:
		samples = make([]float64, len(pcmData)/8)
		for i := range samples {
			samples[i] = math.Float64frombits(binary.LittleEndian.Uint64(pcmData[i*8:]))
		}
	case bits == 16:
		samples = make([]float64, len(pcmData)/2)
		for i := range samples {
			samples[i] = float64(int16(binary.LittleEndian.Uint16(pcmData[i*2:]))) / 32768
		}
	case bits == 8:
		samples = make([]float64, len(pcmData))
		for i := range samples {
			samples[i] = (float64(pcmData[i]) - 128) / 128
		}
	case bits == 32:
		samples = make([]float64, len(pcmData)/4)
		for i := range samples {
			samples[i] = float64(int32(binary.LittleEndian.Uint32(pcmData[i*4:]))) / 2147483648
		}
	default:
		return nil, 0, 0, false
	}
	return samples, rate, channels, true
}
