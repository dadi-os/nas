package rtcprobe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ClickPage repaints its whole window on every mouse press, so each click is one visible change.
const ClickPage = `<!doctype html><title>click</title><body style="margin:0;background:#fff"><div style="width:100vw;height:100vh"></div>
<script>let n=0;document.addEventListener('mousedown',()=>{n++;document.body.style.background=n%2?'#f00':'#00f'})</script>`

// ServePage serves ClickPage on addr (host:port, port 0 for any) and returns the URL a browser
// on this host opens it at, and a function that stops the server.
func ServePage(addr string) (url string, stop func(), err error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, ClickPage)
	})}
	go func() { _ = srv.Serve(ln) }()
	return "http://" + ln.Addr().String() + "/", func() { _ = srv.Close() }, nil
}

// Config says what to measure. Tab names a tab whose page repaints on a mouse press; when it is
// empty Measure opens URL in a workspace of its own and removes it again.
type Config struct {
	Options
	URL      string
	Clicks   int
	Interval time.Duration
	Viewport [2]int
}

// Sample is one click, from the client's send to the picture it caused arriving. Server stage
// fields are milliseconds since the server received the click and come from the session's
// stats. TransitMs is what is left of TotalMs once the server's own time (OutMs) is taken
// away: the network both ways, the receiving stack and nothing else, and needs no shared clock.
type Sample struct {
	Seq          int64
	TotalMs      float64
	TransitMs    float64
	UplinkMs     float64
	DispatchedMs float64
	FrameMs      float64
	FedMs        float64
	EncodedMs    float64
	OutMs        float64
	DownlinkMs   float64
	Picture      uint32
}

// Report is the clicks and a table of their percentiles.
type Report struct {
	Path    string
	Session string
	Samples []Sample
}

func ms(t time.Time) float64 { return float64(t.UnixMicro()) / 1000 }

// Measure connects, clicks Clicks times and returns what each click cost. UplinkMs and
// DownlinkMs (the network legs on their own) are right only when the client and the server
// share a clock, as they do on loopback; TotalMs, TransitMs and the server stages never need it.
func Measure(ctx context.Context, cfg Config, logf func(string, ...any)) (Report, error) {
	if cfg.Clicks == 0 {
		cfg.Clicks = 20
	}
	if cfg.Interval == 0 {
		cfg.Interval = 800 * time.Millisecond
	}
	if cfg.Viewport == [2]int{} {
		cfg.Viewport = [2]int{1280, 720}
	}
	o := cfg.Options
	if o.Tab == "" {
		var created struct {
			Workspace struct {
				ID string `json:"id"`
			} `json:"workspace"`
			Tab struct {
				ID string `json:"id"`
			} `json:"tab"`
		}
		if err := o.call(ctx, http.MethodPost, "/web/workspaces", map[string]any{"name": "rtcprobe", "url": cfg.URL}, &created); err != nil {
			return Report{}, err
		}
		defer o.call(context.Background(), http.MethodDelete, "/web/workspaces/"+created.Workspace.ID, nil, nil)
		o.Tab = created.Tab.ID
		if err := waitLive(ctx, o); err != nil {
			return Report{}, err
		}
	}
	c, err := Dial(ctx, o)
	if err != nil {
		return Report{}, err
	}
	defer c.Close()
	wait, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := c.Ready(wait); err != nil {
		return Report{}, err
	}
	if err := c.Send(c.Stamp(map[string]any{"t": "viewport", "width": cfg.Viewport[0], "height": cfg.Viewport[1], "dpr": 1})); err != nil {
		return Report{}, err
	}
	arrived := map[uint32]time.Time{}
	var frames []struct {
		at time.Time
		Frame
	}
	drain := func(d time.Duration) {
		deadline := time.After(d)
		for {
			select {
			case p := <-c.Pictures:
				arrived[p.Seq] = p.At
			case m := <-c.Metas:
				var f Frame
				if m.T == "frame" && json.Unmarshal(m.Raw, &f) == nil {
					frames = append(frames, struct {
						at time.Time
						Frame
					}{m.At, f})
				}
			case <-deadline:
				return
			case <-ctx.Done():
				return
			}
		}
	}
	drain(2 * time.Second)
	if len(arrived) == 0 {
		return Report{}, fmt.Errorf("%w in 2 s on session %s", ErrNoPicture, c.Session)
	}
	type click struct {
		seq  int64
		sent time.Time
	}
	var clicks []click
	for i := 0; i < cfg.Clicks; i++ {
		down := c.Stamp(map[string]any{"t": "down", "x": 0.5, "y": 0.5, "button": "left", "buttons": 1, "click_count": 1, "delta_x": 0, "delta_y": 0, "modifiers": 0})
		up := c.Stamp(map[string]any{"t": "up", "x": 0.5, "y": 0.5, "button": "left", "buttons": 0, "click_count": 1, "delta_x": 0, "delta_y": 0, "modifiers": 0})
		sent := time.Now()
		if err := c.Send(down); err != nil {
			return Report{}, err
		}
		if err := c.Send(up); err != nil {
			return Report{}, err
		}
		clicks = append(clicks, click{down["seq"].(int64), sent})
		drain(cfg.Interval)
	}
	var stats RTCStats
	if err := c.Stats(ctx, &stats); err != nil {
		return Report{}, err
	}
	rep := Report{Path: o.Path, Session: c.Session}
	for _, k := range clicks {
		var in *StageStat
		for i := range stats.Inputs {
			if s := stats.Inputs[i].Seq; (s == k.seq || s == k.seq+1) && in == nil {
				in = &stats.Inputs[i]
			}
		}
		if in == nil || in.OutMs == 0 {
			logf("click seq %d: the server saw no picture after it", k.seq)
			continue
		}
		out := in.ReceivedAt + in.OutMs
		var pic time.Time
		var seq uint32
		for _, f := range frames {
			if f.ServerTs >= out-0.001 && f.AckSeq >= k.seq {
				if at, ok := arrived[uint32(f.Seq)]; ok {
					pic, seq = at, uint32(f.Seq)
					break
				}
			}
		}
		if pic.IsZero() {
			logf("click seq %d: its picture never reached the client", k.seq)
			continue
		}
		total := float64(pic.Sub(k.sent).Microseconds()) / 1000
		rep.Samples = append(rep.Samples, Sample{Seq: k.seq, TotalMs: total, TransitMs: total - in.OutMs, UplinkMs: in.ReceivedAt - ms(k.sent),
			DispatchedMs: in.DispatchedMs, FrameMs: in.FrameMs, FedMs: in.FedMs, EncodedMs: in.EncodedMs, OutMs: in.OutMs,
			DownlinkMs: ms(pic) - out, Picture: seq})
	}
	return rep, nil
}

func waitLive(ctx context.Context, o Options) error {
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		var tab struct {
			State   string `json:"state"`
			Loading bool   `json:"loading"`
		}
		if err := o.call(ctx, http.MethodGet, "/web/tabs/"+o.Tab, nil, &tab); err != nil {
			return err
		}
		if tab.State == "live" && !tab.Loading {
			return nil
		}
	}
	return fmt.Errorf("tab %s did not load in 30 s", o.Tab)
}

// RTCStats and StageStat are the stats endpoint's body as the client reads it.
type RTCStats struct {
	Pictures int64       `json:"pictures_sent"`
	Dropped  int64       `json:"pictures_dropped"`
	Tier     int         `json:"tier"`
	Inputs   []StageStat `json:"inputs"`
}

// StageStat is one input's server-side stages.
type StageStat struct {
	Seq          int64   `json:"seq"`
	T            string  `json:"t"`
	ReceivedAt   float64 `json:"received_at"`
	DispatchedMs float64 `json:"dispatched_ms"`
	FrameMs      float64 `json:"frame_ms"`
	FedMs        float64 `json:"fed_ms"`
	EncodedMs    float64 `json:"encoded_ms"`
	OutMs        float64 `json:"out_ms"`
}

// Percentile of one column of samples, q in 0..1, by nearest rank.
func Percentile(samples []Sample, col func(Sample) float64, q float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	v := make([]float64, len(samples))
	for i, s := range samples {
		v[i] = col(s)
	}
	sort.Float64s(v)
	return v[min(len(v)-1, int(q*float64(len(v))))]
}

// Table lays the report out as p50, p95 and max of every stage, in milliseconds.
func (r Report) Table() string {
	cols := []struct {
		name string
		get  func(Sample) float64
	}{
		{"uplink", func(s Sample) float64 { return s.UplinkMs }}, {"dispatched", func(s Sample) float64 { return s.DispatchedMs }},
		{"frame", func(s Sample) float64 { return s.FrameMs }}, {"fed", func(s Sample) float64 { return s.FedMs }},
		{"encoded", func(s Sample) float64 { return s.EncodedMs }}, {"out", func(s Sample) float64 { return s.OutMs }},
		{"downlink", func(s Sample) float64 { return s.DownlinkMs }}, {"transit", func(s Sample) float64 { return s.TransitMs }},
		{"total", func(s Sample) float64 { return s.TotalMs }}}
	var b strings.Builder
	fmt.Fprintf(&b, "path %s session %s clicks measured %d\n%-11s %8s %8s %8s\n", r.Path, r.Session, len(r.Samples), "stage ms", "p50", "p95", "max")
	for _, c := range cols {
		fmt.Fprintf(&b, "%-11s %8.1f %8.1f %8.1f\n", c.name, Percentile(r.Samples, c.get, .5), Percentile(r.Samples, c.get, .95), Percentile(r.Samples, c.get, 1))
	}
	b.WriteString("stages are cumulative since the server received the click; uplink and downlink assume one clock (loopback); transit and total never do\n")
	return b.String()
}
