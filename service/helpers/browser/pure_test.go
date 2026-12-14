package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/dadi-os/nas/service/helpers/vault"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/helpers/sites"
)

func TestChooseFolder(t *testing.T) {
	now := time.Now()
	folders := []folderState{
		{Name: "1", Sites: map[string]time.Time{"linkedin.com": now.Add(-48 * time.Hour)}},
		{Name: "2", Sites: map[string]time.Time{"linkedin.com": now.Add(-time.Hour), "chase.com": now}},
		{Name: "3", InUse: true, Sites: map[string]time.Time{"linkedin.com": now}},
	}
	for _, tc := range []struct {
		name       string
		folders    []folderState
		own        string
		sites      []string
		want       string
		wantCreate bool
	}{
		{"free folder that most recently held the site", folders, "", []string{"linkedin.com"}, "2", false},
		{"busy folder is never chosen though it held the site last", folders, "", []string{"linkedin.com"}, "2", false},
		{"the task's own free folder wins", folders, "1", []string{"linkedin.com"}, "1", false},
		{"own folder in use falls back to the site", folders, "3", []string{"linkedin.com"}, "2", false},
		{"unknown site takes the first free", folders, "", []string{"nowhere.org"}, "1", false},
		{"no site takes the first free", folders, "", nil, "1", false},
		{"all busy makes the next", []folderState{{Name: "1", InUse: true}, {Name: "2", InUse: true}}, "", nil, "3", true},
		{"none yet makes the first", nil, "", nil, "1", true},
		{"numeric order, not lexical", []folderState{{Name: "10"}, {Name: "9"}}, "", nil, "9", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, create := chooseFolder(tc.folders, tc.own, tc.sites)
			if got != tc.want || create != tc.wantCreate {
				t.Fatalf("chose %q (create %v), want %q (create %v)", got, create, tc.want, tc.wantCreate)
			}
		})
	}
}

func TestSiteOfAndSitesIn(t *testing.T) {
	for in, want := range map[string]string{
		"https://login.www.linkedin.com/feed": "linkedin.com",
		"https://www.bbc.co.uk/news":          "bbc.co.uk",
		"http://localhost:8080/":              "",
		"example.com":                         "example.com",
		"not a url":                           "",
	} {
		if got := siteOf(in); got != want {
			t.Errorf("siteOf(%q) = %q, want %q", in, got, want)
		}
	}
	got := sitesIn("Check my Chase balance at https://secure.chase.com/web and also linkedin.com messages, then chase.com again")
	if !reflect.DeepEqual(got, []string{"chase.com", "linkedin.com"}) {
		t.Errorf("sitesIn = %v", got)
	}
}

func TestFoldersPersistAndAreListed(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"1", "2"} {
		if err := os.MkdirAll(filepath.Join(dir, "agent", f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "agent", "scratch"), 0o755); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	if err := recordSites(dir, "agent", "2", []string{"chase.com"}, at); err != nil {
		t.Fatal(err)
	}
	folders, err := agentFolders(dir, "agent", func(f string) bool { return f == "1" })
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 2 || !folders[0].InUse || folders[1].InUse || !folders[1].Sites["chase.com"].Equal(at) {
		t.Fatalf("folders %+v", folders)
	}
	none, err := agentFolders(dir, "new-agent", func(string) bool { return false })
	if err != nil || len(none) != 0 {
		t.Fatalf("an agent with no folders: %v %v", none, err)
	}
}

func TestMemoryCheck(t *testing.T) {
	var writeHigh func(dir, max, high, current string)
	write := func(dir, max, current string) { writeHigh(dir, max, "max", current) }
	writeHigh = func(dir, max, high, current string) {
		for name, v := range map[string]string{"memory.max": max, "memory.high": high, "memory.current": current} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(v+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	dir := t.TempDir()
	write(dir, "4294967296", "3000000000")
	m, err := readCgroup(dir)
	if err != nil || m.Max != 4294967296 || m.Current != 3000000000 {
		t.Fatalf("read: %+v %v", m, err)
	}
	if !m.hasRoom(1 << 30) {
		t.Fatal("no room for 1 GiB with 1.29 GB free")
	}
	if m.hasRoom(2 << 30) {
		t.Fatal("room for 2 GiB with 1.29 GB free")
	}
	write(dir, "max", "9999999999")
	if m, err = readCgroup(dir); err != nil || !m.hasRoom(browserReserve) {
		t.Fatalf("unlimited: %+v %v", m, err)
	}
	writeHigh(dir, "4294967296", "3243167744", "3000000000")
	if m, err = readCgroup(dir); err != nil || m.Max != 3243167744 || m.hasRoom(browserReserve) {
		t.Fatalf("the throttle limit below the kill limit must bound room: %+v %v", m, err)
	}
	write(dir, "garbage", "1")
	if _, err := readCgroup(dir); err == nil {
		t.Fatal("parsed a garbage limit")
	}
	if _, err := readCgroup(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("read a cgroup that does not exist")
	}
}

func TestKitFailsAtStartupWithoutACgroup(t *testing.T) {
	if _, err := New(nil, "http://chaavi", t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "absent"), testSites(t)); err == nil || !strings.Contains(err.Error(), "BROWSER_CGROUP") {
		t.Fatalf("New with a missing cgroup: %v", err)
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "memory.max"), []byte("max\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "memory.high"), []byte("max\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "memory.current"), []byte("1\n"), 0o644)
	k, err := New(nil, "http://chaavi", t.TempDir(), t.TempDir(), dir, testSites(t))
	if err != nil {
		t.Fatal(err)
	}
	if room, err := k.Room(); err != nil || !room {
		t.Fatalf("Room: %v %v", room, err)
	}
	_ = os.WriteFile(filepath.Join(dir, "memory.max"), []byte("1000\n"), 0o644)
	if room, err := k.Room(); err != nil || room {
		t.Fatalf("Room with no memory left: %v %v", room, err)
	}
}

func TestSleepingTaskStateNamesAnUnreadableTabsNote(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "memory.max"), []byte("max\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "memory.high"), []byte("max\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "memory.current"), []byte("1\n"), 0o644)
	k, err := New(nil, "http://chaavi", t.TempDir(), t.TempDir(), dir, testSites(t))
	if err != nil {
		t.Fatal(err)
	}
	task := &helpers.Task{ID: "1", Memo: map[string]string{}}
	if state := k.State(task); state != "No tabs open." {
		t.Fatalf("State with no saved tabs: %q", state)
	}
	task.Note(tabsNote, `["https://example.com"]`)
	if state := k.State(task); !strings.Contains(state, "https://example.com") {
		t.Fatalf("State with saved tabs: %q", state)
	}
	task.Note(tabsNote, "{not json")
	if state := k.State(task); !strings.HasPrefix(state, "Saved tabs unreadable:") {
		t.Fatalf("State with a corrupt note: %q", state)
	}
}

func TestClipText(t *testing.T) {
	long := strings.Repeat("line of text\n", 100)
	got := clipText(long, 200, "narrow it")
	if len(got) > 200+80 || !strings.Contains(got, "cut at") || !strings.HasSuffix(got, "narrow it") {
		t.Fatalf("clip: %q", got)
	}
	if clipText("short", 200, "x") != "short" {
		t.Fatal("clipped a short text")
	}
}

func TestParseKey(t *testing.T) {
	def, mods, err := parseKey("Control+Shift+ArrowDown")
	if err != nil || def.key != "ArrowDown" || mods != 2|8 {
		t.Fatalf("chord: %+v %d %v", def, mods, err)
	}
	if def, _, err = parseKey("a"); err != nil || def.code != "KeyA" || def.text != "a" {
		t.Fatalf("letter: %+v %v", def, err)
	}
	if def, _, err = parseKey("F5"); err != nil || def.vk != 116 {
		t.Fatalf("function key: %+v %v", def, err)
	}
	if _, _, err = parseKey("Hyper+x"); err == nil {
		t.Fatal("accepted an unknown modifier")
	}
	if _, _, err = parseKey("NoSuchKey"); err == nil {
		t.Fatal("accepted an unknown key")
	}
}

func TestDiffLines(t *testing.T) {
	before := map[string]int{"heading": 1, "button [e1] Reveal": 1, "text a": 2}
	added, gone := diffLines(before, "heading\nbutton [e1] Reveal\ntext a\nbutton [e2] Confirm")
	if !reflect.DeepEqual(added, []string{"button [e2] Confirm"}) || gone != 1 {
		t.Fatalf("added %v gone %d", added, gone)
	}
	if added, gone = diffLines(before, "heading\nbutton [e1] Reveal\ntext a\ntext a"); len(added) != 0 || gone != 0 {
		t.Fatalf("unchanged page: added %v gone %d", added, gone)
	}
}

func TestActionsDecodeAndNeverNameTheirText(t *testing.T) {
	var in input
	raw := `{"actions":[{"type":"type","ref":"e4","text":"s3cret","submit":true},{"type":"check","ref":"e5","checked":false},{"type":"key","key":"Escape"}]}`
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatal(err)
	}
	if len(in.Actions) != 3 || !in.Actions[0].Submit || in.Actions[1].Checked == nil || *in.Actions[1].Checked {
		t.Fatalf("decoded %+v", in.Actions)
	}
	for _, a := range in.Actions {
		if strings.Contains(a.String(), "s3cret") {
			t.Fatalf("action names its text: %s", a)
		}
	}
	if got := in.Actions[2].String(); got != "key Escape" {
		t.Fatalf("string %q", got)
	}
}

func TestRenderTableAsCSVAndJSON(t *testing.T) {
	tab := Table{Kind: "table", Headers: []string{"Date", "Payee"}, Rows: [][]string{{"2026-10-01", "A, Inc"}, {"2026-10-02", "B"}}}
	csv, err := render(tab, "table", 1)
	if err != nil || csv.Data != "Date,Payee\n2026-10-01,\"A, Inc\"\n2026-10-02,B\n" || csv.Rows != 2 || csv.Ext != "csv" {
		t.Fatalf("csv: %+v %v", csv, err)
	}
	js, err := render(tab, "json", 1)
	if err != nil {
		t.Fatal(err)
	}
	var objects []map[string]string
	if err := json.Unmarshal([]byte(js.Data), &objects); err != nil || objects[0]["Payee"] != "A, Inc" || len(objects) != 2 {
		t.Fatalf("json: %s %v", js.Data, err)
	}
}

func TestUniquePath(t *testing.T) {
	dir := t.TempDir()
	first, err := uniquePath(dir, "report.csv")
	if err != nil || first != filepath.Join(dir, "report.csv") {
		t.Fatalf("first: %q %v", first, err)
	}
	_ = os.WriteFile(first, nil, 0o644)
	second, err := uniquePath(dir, "report.csv")
	if err != nil || second != filepath.Join(dir, "report (1).csv") {
		t.Fatalf("second: %q %v", second, err)
	}
	if p, err := uniquePath(dir, "../../etc/passwd"); err != nil || filepath.Dir(p) != dir {
		t.Fatalf("a suggested name escaped the downloads dir: %q %v", p, err)
	}
}

func TestToolsAreTheSpecifiedOnes(t *testing.T) {
	k := &Kit{}
	var names []string
	for _, tool := range k.Tools() {
		names = append(names, tool.Name)
	}
	want := []string{"look", "act", "find", "extract", "screenshot", "tabs", "navigate", "vault_find", "vault_fill", "vault_save", "vault_trash", "download", "note_site", "upload"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("tools %v, want %v", names, want)
	}
	if k.Kind() != "browser" || k.IdleSleep() != 30*time.Minute || !strings.Contains(k.Charter(), "vault_fill") {
		t.Fatal("kit identity")
	}
}

func TestCharterCarriesTheManagersSignInRules(t *testing.T) {
	k := &Kit{}
	for _, want := range []string{
		"Security Key or Biometric Authenticator", "An Okta push happens only if the passkey click itself fails",
		"trigger it once and `ask` once", "is triggered when the steer says Ankur is at his phone",
		"matching on the sender and never on subject words",
		"`navigate` and `act` return the page",
	} {
		if !strings.Contains(k.Charter(), want) {
			t.Errorf("charter lacks %q", want)
		}
	}
}

func TestFrontURLIsTheTabInFrontOnly(t *testing.T) {
	tabs := []TabInfo{{ID: "a", URL: "https://one.example"}, {ID: "b", URL: "https://two.example", Front: true}, {ID: "c", URL: "https://three.example"}}
	if got := frontURL(tabs); got != "https://two.example" {
		t.Fatalf("frontURL: %q", got)
	}
	if got := frontURL(tabs[:1]); got != "" {
		t.Fatalf("no tab in front must give no URL, got %q", got)
	}
}

// TestSignInChoosesTheOnePasskeyItem picks the login with a passkey among several, and leaves
// the choice to the caller when none or several have one.
func TestSignInChoosesTheOnePasskeyItem(t *testing.T) {
	withKey := vault.Item{Name: "Email", Login: passkeyLogin()}
	without := vault.Item{Name: "Engineering"}
	if got := onlyPasskeyItem([]vault.Item{without, withKey}); len(got) != 1 || got[0].Name != "Email" {
		t.Fatalf("one passkey: %+v", got)
	}
	if got := onlyPasskeyItem([]vault.Item{without, {Name: "Other"}}); len(got) != 2 {
		t.Fatalf("no passkey: %+v", got)
	}
	if got := onlyPasskeyItem([]vault.Item{withKey, withKey}); len(got) != 2 {
		t.Fatalf("two passkeys: %+v", got)
	}
}

// passkeyLogin is a login with one passkey for msu.edu.
func passkeyLogin() *vault.Login {
	l := &vault.Login{}
	l.Passkeys = append(l.Passkeys, struct {
		RPID string `json:"rpId"`
	}{RPID: "msu.edu"})
	return l
}

// addressedItem is a login item called name whose address is address.
func addressedItem(name, address string, passkey bool) vault.Item {
	l := &vault.Login{}
	if passkey {
		l = passkeyLogin()
	}
	l.URIs = append(l.URIs, struct {
		URI string `json:"uri"`
	}{URI: address})
	return vault.Item{Name: name, Login: l}
}

// TestChooseLoginUsesThePasskeyItemOnlyForAPasskeySignIn picks the one item with a passkey among
// several unless the helper asks for the login, which is then left to item.
func TestChooseLoginUsesThePasskeyItemOnlyForAPasskeySignIn(t *testing.T) {
	var withKey, plain vault.Item
	withKey.Name, plain.Name = "MSU Okta", "Engineering MSU"
	withKey.Login = passkeyLogin()
	for _, use := range []string{"", "passkey"} {
		got, err := chooseLogin([]vault.Item{plain, withKey}, input{Use: use}, "msu.edu")
		if err != nil || got.Name != "MSU Okta" {
			t.Fatalf("use %q: %v %v", use, got.Name, err)
		}
	}
	if _, err := chooseLogin([]vault.Item{plain, withKey}, input{Use: "login"}, "msu.edu"); err == nil || !strings.Contains(err.Error(), "pass item to choose one") {
		t.Fatalf("use login with two items: %v", err)
	}
	if _, err := chooseLogin([]vault.Item{plain, plain}, input{Use: "login"}, "msu.edu"); err == nil || !strings.Contains(err.Error(), "2 logins") {
		t.Fatalf("two plain logins: %v", err)
	}
	if got, err := chooseLogin([]vault.Item{plain, withKey}, input{Item: "engineering msu", Use: "login"}, "msu.edu"); err != nil || got.Name != "Engineering MSU" {
		t.Fatalf("named: %v %v", got.Name, err)
	}
}

// TestSignInChoosesTheLoginForTheHostTheTabIsOn narrows the registrable domain's logins to the
// most specific address that is the page host or a parent of it, and leaves several to item
// when no address names the host.
func TestSignInChoosesTheLoginForTheHostTheTabIsOn(t *testing.T) {
	items := []vault.Item{
		addressedItem("Engineering MSU", "https://egr.msu.edu", false),
		addressedItem("Email - Michigan State", "https://auth.msu.edu", true),
	}
	for host, want := range map[string]string{"cse335.egr.msu.edu": "Engineering MSU", "egr.msu.edu": "Engineering MSU", "auth.msu.edu": "Email - Michigan State"} {
		got, err := chooseLogin(itemsForHost(items, host), input{Use: "login"}, host)
		if err != nil || got.Name != want {
			t.Fatalf("%s: %q %v", host, got.Name, err)
		}
		got, err = chooseLogin(itemsForHost(items, host), input{}, host)
		if err != nil || got.Name != want {
			t.Fatalf("%s without use: %q %v", host, got.Name, err)
		}
	}
	if _, err := chooseLogin(itemsForHost(items, "msu.edu"), input{Use: "login"}, "msu.edu"); err == nil || !strings.Contains(err.Error(), "pass item to choose one") {
		t.Fatalf("bare msu.edu: %v", err)
	}
	both := append(items, addressedItem("MSU", "https://msu.edu", false))
	if got := itemsForHost(both, "cse335.egr.msu.edu"); len(got) != 1 || got[0].Name != "Engineering MSU" {
		t.Fatalf("most specific address: %+v", got)
	}
	if got := itemsForHost(both, "d2l.msu.edu"); len(got) != 1 || got[0].Name != "MSU" {
		t.Fatalf("parent address: %+v", got)
	}
}

// TestRetryStaleRunsReadsAgainButNeverAnAct retries a stale execution context once for the
// reading tools and leaves the tools that change the page alone.
func TestRetryStaleRunsReadsAgainButNeverAnAct(t *testing.T) {
	for name, want := range map[string]int{"find": 2, "extract": 2, "vault_fill": 2, "look": 2, "act": 1, "upload": 1} {
		calls := 0
		out, err := retryStale(name, func() error { return nil }, func() (string, error) {
			calls++
			if calls == 1 {
				return "", errors.New("Cannot find context with specified id")
			}
			return "ok", nil
		})
		if calls != want || (want == 2 && (err != nil || out != "ok")) || (want == 1 && err == nil) {
			t.Fatalf("%s: %d calls, %q %v", name, calls, out, err)
		}
	}
	calls := 0
	_, err := retryStale("find", func() error { return nil }, func() (string, error) { calls++; return "", errors.New("Cannot find context with specified id") })
	if calls != 2 || err == nil {
		t.Fatalf("a second stale error: %d calls, %v", calls, err)
	}
}

// TestRetryStaleWaitsForTheNewDocumentBeforeTheRetry runs the load wait between the stale
// failure and the retry, and ends on the wait's error without retrying when it fails.
func TestRetryStaleWaitsForTheNewDocumentBeforeTheRetry(t *testing.T) {
	var order []string
	out, err := retryStale("look", func() error { order = append(order, "loaded"); return nil }, func() (string, error) {
		order = append(order, "try")
		if len(order) == 1 {
			return "", errors.New("Cannot find context with specified id")
		}
		return "ok", nil
	})
	if err != nil || out != "ok" || strings.Join(order, ",") != "try,loaded,try" {
		t.Fatalf("order %v: %q %v", order, out, err)
	}
	tries := 0
	_, err = retryStale("look", func() error { return errors.New("the page did not finish loading") }, func() (string, error) {
		tries++
		return "", errors.New("Cannot find context with specified id")
	})
	if tries != 1 || err == nil || !strings.Contains(err.Error(), "did not finish loading") {
		t.Fatalf("a failed wait: %d tries, %v", tries, err)
	}
}

// testSites is a site profile store over a temp dir.
func testSites(t *testing.T) *sites.Store {
	t.Helper()
	store, err := sites.New(t.TempDir(), func() time.Time { return time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// TestFailuresAreFactsHandedBackNotOrders appends, from the third failed call in a row on a
// site, how many failed and the latest errors, with no instruction.
func TestFailuresAreFactsHandedBackNotOrders(t *testing.T) {
	k, s := &Kit{}, &session{}
	in := input{URL: "https://www.gradescope.com/courses/1"}
	ctx := context.Background()
	if note := k.noteFailure(ctx, s, in, errors.New("timeout")); note != "" {
		t.Fatalf("first failure noted: %q", note)
	}
	if note := k.noteFailure(ctx, s, in, errors.New("net::ERR_ABORTED")); note != "" {
		t.Fatalf("second failure noted: %q", note)
	}
	note := k.noteFailure(ctx, s, in, errors.New("page said\n  not found"))
	want := "\n[failures] 3 calls in a row failed on gradescope.com: timeout; net::ERR_ABORTED; page said not found"
	if note != want {
		t.Fatalf("note %q, want %q", note, want)
	}
	for _, order := range []string{"stop", "finish", "must", "do not"} {
		if strings.Contains(strings.ToLower(note), order) {
			t.Fatalf("the note gives an order (%q): %s", order, note)
		}
	}
	k.noteSuccess(ctx, s, in)
	if note := k.noteFailure(ctx, s, in, errors.New("again")); note != "" {
		t.Fatalf("a success did not clear the run: %q", note)
	}
}

// TestSiteProfileIsShownOnceForEachHostInATask puts the profile after the first navigate to a
// host, and not on the second or for a host with none.
func TestSiteProfileIsShownOnceForEachHostInATask(t *testing.T) {
	store := testSites(t)
	if err := store.Note("d2l.msu.edu", "time_zone_shown", json.RawMessage(`"Eastern"`)); err != nil {
		t.Fatal(err)
	}
	k := &Kit{profiles: store}
	task := newTask("1", "a", "p")
	first := k.profileNote(task, "https://d2l.msu.edu/d2l/home")
	if !strings.Contains(first, "[site profile d2l.msu.edu]") || !strings.Contains(first, "Eastern") {
		t.Fatalf("first navigate: %q", first)
	}
	if again := k.profileNote(task, "https://d2l.msu.edu/d2l/le/1"); again != "" {
		t.Fatalf("second navigate: %q", again)
	}
	if other := k.profileNote(newTask("2", "a", "p"), "https://d2l.msu.edu/"); other == "" {
		t.Fatal("another task was not shown the profile")
	}
	if none := k.profileNote(task, "https://example.org/"); none != "" {
		t.Fatalf("a host with no profile: %q", none)
	}
}

// TestNoteSiteRejectsAnUnknownFieldAndSavesAKnownOne is the schema's integrity: a field outside
// the profile is an error, and a good one is saved.
func TestNoteSiteRejectsAnUnknownFieldAndSavesAKnownOne(t *testing.T) {
	store := testSites(t)
	k := &Kit{profiles: store}
	task := newTask("1", "a", "p")
	_, err := k.Call(task, "note_site", json.RawMessage(`{"host":"d2l.msu.edu","field":"favourite_colour","value":"blue"}`))
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown field: %v", err)
	}
	if _, found, _ := store.Get("d2l.msu.edu"); found {
		t.Fatal("a rejected note created a profile")
	}
	if _, err := k.Call(task, "note_site", json.RawMessage(`{"host":"d2l.msu.edu","field":"sign_in","value":{"method":"passkey","item":"MSU"}}`)); err != nil {
		t.Fatal(err)
	}
	if p, found, _ := store.Get("d2l.msu.edu"); !found || p.SignIn == nil || p.SignIn.Item != "MSU" {
		t.Fatalf("profile %+v", p)
	}
}

// TestProgressKeys treats a repeated look or act as no news and an act that changed the page as news, while an extract with no rows brings none.
func TestProgressKeys(t *testing.T) {
	k := &Kit{}
	task := newTask("1", "a", "p")
	if a, b := k.Progress(task, "look", "outline one"), k.Progress(task, "look", "outline one"); a == "" || a != b {
		t.Fatalf("the same outline must give the same key: %q %q", a, b)
	}
	if k.Progress(task, "look", "outline one") == k.Progress(task, "look", "outline two") {
		t.Fatal("different outlines gave one key")
	}
	if a, b := k.Progress(task, "act", "ok: changed: 4 new lines\n+ field A"), k.Progress(task, "act", "ok: changed: 2 new lines\n+ field B"); a == "" || a == b {
		t.Fatalf("two acts that changed the page differently on one address must each be news: %q %q", a, b)
	}
	if a, b := k.Progress(task, "act", "ok: changed: 0 new lines"), k.Progress(task, "act", "ok: changed: 0 new lines"); a != b {
		t.Fatal("an act that changed nothing twice must repeat its key")
	}
	k.sessions = map[string]*session{"1": {rows: 0}}
	if key := k.Progress(task, "extract", "col\n"); key != "" {
		t.Fatalf("an extract with no rows progressed: %q", key)
	}
	k.sessions["1"].rows = 2
	if key := k.Progress(task, "extract", "a\nb"); key == "" {
		t.Fatal("an extract with rows did not progress")
	}
}

// TestHostsAreCollectedOncePerReportInFirstVisitOrder records each host once, ignores an address
// with none, and hands the list over once so the next report starts empty.
func TestHostsAreCollectedOncePerReportInFirstVisitOrder(t *testing.T) {
	k := &Kit{}
	task := newTask("1", "a", "p")
	for _, address := range []string{"https://d2l.msu.edu/d2l/home", "https://login.MSU.edu/sso", "https://d2l.msu.edu/d2l/le/1", "about:blank", ""} {
		noteHost(task, address)
	}
	if got := k.TakeHosts(task); !slices.Equal(got, []string{"d2l.msu.edu", "login.msu.edu"}) {
		t.Fatalf("hosts %v", got)
	}
	if got := k.TakeHosts(task); len(got) != 0 {
		t.Fatalf("hosts came back twice: %v", got)
	}
}

func TestTokenOfReadsAutocompleteThenWords(t *testing.T) {
	cases := []struct {
		f    formField
		want string
	}{
		{formField{Auto: "billing cc-number"}, "cc-number"},
		{formField{Auto: "shipping address-line1"}, "address-line1"},
		{formField{Hint: "card number"}, "cc-number"},
		{formField{Hint: "cvv"}, "cc-csc"},
		{formField{Hint: "expiration month"}, "cc-exp-month"},
		{formField{Hint: "mm / yy expiry"}, "cc-exp"},
		{formField{Hint: "zip code"}, "postal-code"},
		{formField{Hint: "street address"}, "address-line1"},
		{formField{Hint: "last name"}, "family-name"},
		{formField{Hint: "promo code"}, ""},
	}
	for _, tc := range cases {
		if got := tokenOf(tc.f); got != tc.want {
			t.Errorf("%+v = %q, want %q", tc.f, got, tc.want)
		}
	}
}

func TestSelectSpellingsCoverMonthsAndYears(t *testing.T) {
	if got := selectSpellings("07"); !reflect.DeepEqual(got, []string{"07", "7", "2007"}) {
		t.Errorf("month: %v", got)
	}
	if got := selectSpellings("2029"); !reflect.DeepEqual(got, []string{"2029", "29"}) {
		t.Errorf("year: %v", got)
	}
}

func TestFailedTabReadsAreLoggedOncePerMinute(t *testing.T) {
	var logged bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	s := &session{}
	task := &helpers.Task{ID: "1"}
	for range 50 {
		s.logTabsUnread(task, errors.New("Target.getTargets: context deadline exceeded"))
	}
	if n := strings.Count(logged.String(), "front tab not read"); n != 1 {
		t.Fatalf("logged %d lines for 50 failures in a row, want 1", n)
	}
	if got := s.tabsErrSkipped.Load(); got != 49 {
		t.Fatalf("skipped %d, want 49", got)
	}
}

func TestCharterGivesTheSteerAuthorityAndTheDeclineScope(t *testing.T) {
	k := &Kit{}
	for _, want := range []string{
		"carries his authority", "You verify no identity", "The newest steer governs",
		"how you get there is yours", "`answer` opens with `declined`",
		"try one other route to the same facts", "`ask` goes to the steering agent only",
		"Make a purchase or payment only when the steer asks for that purchase",
	} {
		if !strings.Contains(k.Charter(), want) {
			t.Errorf("charter lacks %q", want)
		}
	}
	for _, gone := range []string{"unless the steer says it is approved", "his address", "do not guess other URLs"} {
		if strings.Contains(k.Charter(), gone) {
			t.Errorf("charter still carries %q", gone)
		}
	}
}
