package browser

import (
	"strings"
	"testing"
	"time"
)

// TestActReturnsOnlyAfterThePageSettledAndSaysWhatChanged clicks a button whose handler fetches
// slowly and then rewrites the page: the result already shows the new text, never the old.
func TestActReturnsOnlyAfterThePageSettledAndSaysWhatChanged(t *testing.T) {
	b, _ := newBrowser(t)
	ctx := testCtx(t)
	srv := serve(t, map[string]string{
		"/": `<button id="go" onclick="setTimeout(()=>{document.getElementById('out').textContent='loaded late'},700)">Go</button><p id="out">waiting</p>`,
	})
	tab := openPage(t, ctx, b, srv.URL+"/")
	look, err := tab.Look(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	out, err := tab.Act(ctx, []Action{{Type: "click", Ref: refOn(t, look, "Go")}})
	if err != nil {
		t.Fatal(err)
	}
	if got := jsIn(t, ctx, tab, "", `document.getElementById('out').textContent`); got != "loaded late" {
		t.Fatalf("act returned before the page settled: %v after %s\n%s", got, time.Since(started), out)
	}
	if !strings.Contains(out, "settled after") {
		t.Fatalf("the result does not say the page settled:\n%s", out)
	}
}

// TestASettleThatNeverQuietsEndsAtTheCapAndSaysSo keeps the page busy forever: the action
// returns at the cap with the reason and is not retried.
func TestASettleThatNeverQuietsEndsAtTheCapAndSaysSo(t *testing.T) {
	b, _ := newBrowser(t)
	ctx := testCtx(t)
	srv := serve(t, map[string]string{
		"/": `<button onclick="window.n=(window.n||0)+1">Go</button><script>setInterval(()=>{document.body.appendChild(document.createElement('i'))},50)</script>`,
	})
	tab := openPage(t, ctx, b, srv.URL+"/")
	tab.settleCap = 1500 * time.Millisecond
	look, err := tab.Look(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tab.Act(ctx, []Action{{Type: "click", Ref: refOn(t, look, "Go")}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "did not settle within") {
		t.Fatalf("a page that never quiets must be reported:\n%s", out)
	}
	if got := jsIn(t, ctx, tab, "", `window.n`); got != float64(1) {
		t.Fatalf("the click ran %v times", got)
	}
}
