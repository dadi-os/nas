package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// Limits of a stream's query parameters, the same as the old live view's.
const (
	StreamDefaultFPS   = 5
	StreamMaxFPS       = 30
	StreamDefaultWidth = 960
	StreamMinWidth     = 320
	StreamMaxWidth     = 1920
	StreamDefaultKbps  = 600
	StreamMinKbps      = 100
	StreamMaxKbps      = 8000
	// keyframeSeconds is the longest a running encoder goes between keyframes, in frames at the
	// stream's rate and in wall-clock seconds (the screencast's frame rate varies with the page).
	keyframeSeconds = 2
	probeTimeout    = 20 * time.Second
	encoderStop     = 2 * time.Second
)

// StreamParams are the limits one viewer asks of a tab's stream. Viewers of one tab share an
// encoder that runs at the lowest of each.
type StreamParams struct {
	FPS   int `json:"fps"`
	Width int `json:"width"`
	Kbps  int `json:"kbps"`
}

// Encoder is an ffmpeg H.264 encoder and the options that make it emit constrained-baseline,
// low-latency Annex B.
type Encoder struct {
	Name string
	Args []string
}

// Encoders are the candidates in the order they are tried. libopenh264 is the box's only
// encoder; libx264 and VideoToolbox let a development host without it work.
var Encoders = []Encoder{
	{Name: "libopenh264", Args: []string{"-c:v", "libopenh264", "-profile:v", "constrained_baseline"}},
	{Name: "libx264", Args: []string{"-c:v", "libx264", "-profile:v", "baseline", "-preset", "ultrafast", "-tune", "zerolatency"}},
	{Name: "h264_videotoolbox", Args: []string{"-c:v", "h264_videotoolbox", "-profile:v", "baseline", "-realtime", "1", "-allow_sw", "1"}},
}

// ErrNoEncoder means no candidate encoder opened.
var ErrNoEncoder = errors.New("no video encoder opened")

// inputArgs read the screencast's JPEGs from stdin as multipart parts (see mpjpeg), every one
// becoming one output frame stamped with when it arrived. The parts are length-framed so ffmpeg
// hands a frame on at once; its raw JPEG reader holds each frame until the next one starts.
var inputArgs = []string{"-nostdin", "-loglevel", "error", "-probesize", "32", "-analyzeduration", "0",
	"-f", "mpjpeg", "-use_wallclock_as_timestamps", "1", "-i", "-"}

// mpjpeg frames one JPEG as a multipart part of ffmpeg's mpjpeg demuxer.
func mpjpeg(jpeg []byte) []byte {
	head := fmt.Sprintf("--ffmpeg\r\nContent-type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(jpeg))
	out := make([]byte, 0, len(head)+len(jpeg)+2)
	out = append(out, head...)
	out = append(out, jpeg...)
	return append(out, '\r', '\n')
}

// ffmpegArgs is the whole command line for enc at the given parameters and output width.
func ffmpegArgs(enc Encoder, p StreamParams, width int) []string {
	args := append([]string{}, inputArgs...)
	args = append(args, "-fps_mode", "passthrough", "-vf", fmt.Sprintf("scale=%d:-2,format=yuv420p", width))
	args = append(args, enc.Args...)
	return append(args, "-b:v", strconv.Itoa(p.Kbps)+"k", "-g", strconv.Itoa(p.FPS*keyframeSeconds),
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", keyframeSeconds),
		"-bsf:v", "h264_metadata=aud=insert", "-flush_packets", "1", "-f", "h264", "pipe:1")
}

// SelectEncoder tries each candidate with probe, which must really encode one frame, and
// returns the first that works. Every outcome is logged; ErrNoEncoder when none does.
func SelectEncoder(ctx context.Context, candidates []Encoder, probe func(context.Context, Encoder) error) (Encoder, error) {
	for _, enc := range candidates {
		if err := probe(ctx, enc); err != nil {
			slog.Warn("web encoder failed", "code", LogEncoderFailed, "encoder", enc.Name, "err", err)
			continue
		}
		slog.Info("web encoder selected", "code", LogEncoderSelected, "encoder", enc.Name)
		return enc, nil
	}
	return Encoder{}, ErrNoEncoder
}

// FFmpegProbe returns a probe that encodes one JPEG frame through the same command line a
// stream uses, so an encoder that is listed but cannot open, or an ffmpeg that cannot read
// the screencast's frames, fails here and not at the first viewer.
func FFmpegProbe(bin string) func(context.Context, Encoder) error {
	return func(ctx context.Context, enc Encoder) error {
		img := image.NewRGBA(image.Rect(0, 0, 640, 360))
		for y := 0; y < 360; y++ {
			for x := 0; x < 640; x++ {
				img.Set(x, y, color.RGBA{uint8(x / 3), uint8(y / 2), 128, 255})
			}
		}
		var in bytes.Buffer
		if err := jpeg.Encode(&in, img, nil); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, ffmpegArgs(enc, StreamParams{FPS: StreamDefaultFPS, Kbps: StreamDefaultKbps}, 320)...)
		cmd.Stdin = bytes.NewReader(mpjpeg(in.Bytes()))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("%w: %s", err, bytes.TrimSpace(stderr.Bytes()))
		}
		if !bytes.Contains(out, []byte{0, 0, 0, 1, 0x09}) && !bytes.Contains(out, []byte{0, 0, 1, 0x09}) {
			return fmt.Errorf("one frame produced no access unit (%d bytes)", len(out))
		}
		return nil
	}
}

// tailBuffer keeps the last bytes written to it, for an error message.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

const tailMax = 2048

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > tailMax {
		t.buf = t.buf[len(t.buf)-tailMax:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(bytes.TrimSpace(t.buf))
}

// encoderProc is one running ffmpeg: JPEGs in on stdin, Annex B out on stdout.
type encoderProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	out    io.ReadCloser
	stderr *tailBuffer
	done   chan struct{}
	err    error
}

func startEncoder(bin string, enc Encoder, p StreamParams, width int) (*encoderProc, error) {
	cmd := exec.Command(bin, ffmpegArgs(enc, p, width)...)
	e := &encoderProc{cmd: cmd, stderr: &tailBuffer{}, done: make(chan struct{})}
	cmd.Stderr = e.stderr
	var err error
	if e.stdin, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if e.out, err = cmd.StdoutPipe(); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		e.err = cmd.Wait()
		close(e.done)
	}()
	return e, nil
}

// stop ends the process and waits for it, so no ffmpeg outlives its stream. A graceful stop
// closes its input and lets it finish the frame it is writing, so the stream ends on an access
// unit boundary; it is killed if it does not exit in time.
func (e *encoderProc) stop(graceful bool) {
	_ = e.stdin.Close()
	if graceful {
		select {
		case <-e.done:
			return
		case <-time.After(encoderStop):
		}
	}
	_ = e.cmd.Process.Kill()
	<-e.done
}

// jpegSize is the pixel size of a JPEG without decoding it.
func jpegSize(b []byte) (int, int, error) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(b))
	return cfg.Width, cfg.Height, err
}

// evenWidth is the encoded width for a request: no wider than the picture, and even.
func evenWidth(want, source int) int {
	w := want
	if source > 0 && source < w {
		w = source
	}
	return w &^ 1
}

// lowest is the parameters that satisfy every viewer: the smallest of each.
func lowest(vs []StreamParams) StreamParams {
	out := vs[0]
	for _, v := range vs[1:] {
		out.FPS, out.Width, out.Kbps = min(out.FPS, v.FPS), min(out.Width, v.Width), min(out.Kbps, v.Kbps)
	}
	return out
}
