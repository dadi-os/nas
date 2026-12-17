// Command rtcprobe measures click-to-photon over a Nas tab's WebRTC session: it connects as a
// client, clicks a page that repaints and prints where each click's time went.
//
//	rtcprobe -nas http://127.0.0.1:8092 -path video -clicks 30
//	rtcprobe -nas http://box:8092 -tab t-1a2b3c4d -path datachannel
//
// Without -tab it opens -url (default: a page it serves itself, reachable only from this host)
// in a workspace of its own and removes the workspace afterwards. Nothing else on Nas changes.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/dadi-os/nas/service/web/rtcprobe"
)

func main() {
	nas := flag.String("nas", "", "base URL of Nas (required)")
	tab := flag.String("tab", "", "an existing tab whose page repaints on a mouse press")
	pageURL := flag.String("url", "", "page to open when -tab is not given; default is a page served here")
	path := flag.String("path", "video", "video (RTP) or datachannel")
	clicks := flag.Int("clicks", 20, "clicks to measure")
	interval := flag.Duration("interval", 800*time.Millisecond, "quiet time after each click")
	loopback := flag.Bool("loopback", false, "gather loopback candidates (Nas on this host)")
	kbps := flag.Int("kbps", 0, "kbps_max of the offer")
	fps := flag.Int("fps", 0, "fps_max of the offer")
	width := flag.Int("width", 0, "width_max of the offer")
	flag.Parse()
	if *nas == "" {
		fmt.Fprintln(os.Stderr, "rtcprobe: -nas is required")
		os.Exit(2)
	}
	url := *pageURL
	if *tab == "" && url == "" {
		u, stop, err := rtcprobe.ServePage("127.0.0.1:0")
		if err != nil {
			fmt.Fprintln(os.Stderr, "rtcprobe:", err)
			os.Exit(1)
		}
		defer stop()
		url = u
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	rep, err := rtcprobe.Measure(ctx, rtcprobe.Config{
		Options: rtcprobe.Options{BaseURL: *nas, Tab: *tab, Path: *path, KbpsMax: *kbps, FpsMax: *fps, WidthMax: *width, Loopback: *loopback},
		URL:     url, Clicks: *clicks, Interval: *interval,
	}, func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) })
	if err != nil {
		fmt.Fprintln(os.Stderr, "rtcprobe:", err)
		os.Exit(1)
	}
	fmt.Print(rep.Table())
}
