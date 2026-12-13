package browser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dadi-os/nas/service/helpers/vault"
)

const superUserID = "SU-884213"

// basinChaavi serves the three-field corporate login: username, password and a hidden custom
// Super User ID, beside a prod login of the same host.
func basinChaavi(t *testing.T) *vault.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/items", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"items":[
 {"id":"d1","name":"Basin WorkForce (dev)","type":"login","fields":[{"name":"Super User ID","type":"hidden","hasValue":true}],"login":{"username":"ankur.dev","uris":[{"uri":"https://wf.example.test"}],"passkeys":[],"hasPassword":true}},
 {"id":"p1","name":"Basin WorkForce (prod)","type":"login","fields":[{"name":"Tenant","type":"text","value":"prod"}],"login":{"username":"ankur","uris":[{"uri":"https://wf.example.test"}],"passkeys":[],"hasPassword":true}}]}`))
	})
	mux.HandleFunc("POST /v1/items/d1/reveal", func(w http.ResponseWriter, r *http.Request) {
		body := map[string]string{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		v := map[string]string{"password": testPassword, "custom": superUserID}[body["field"]]
		_ = json.NewEncoder(w).Encode(map[string]string{"value": v})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &vault.Client{Base: srv.URL, HTTP: &http.Client{Timeout: 10 * time.Second}}
}

func TestCustomFieldsMatchInputsByLabelAndReportWhatHadNone(t *testing.T) {
	c := basinChaavi(t)
	items, _ := c.Items(vault.Query{})
	extras, err := customFields(c, items[0])
	if err != nil || len(extras) != 1 || extras[0].Value != superUserID || !extras[0].Hidden {
		t.Fatalf("extras %+v %v", extras, err)
	}
	inputs := []formField{{Ref: "e1", Hint: "user id"}, {Ref: "e2", Hint: "superuserid super user id"}, {Ref: "e3", Type: "password", Hint: "password"}}
	f, ok := matchExtra(inputs, "Super User ID", map[string]bool{})
	if !ok || f.Ref != "e2" {
		t.Fatalf("matched %+v %v", f, ok)
	}
	if _, ok := matchExtra(inputs[:1], "Super User ID", map[string]bool{}); ok {
		t.Fatal("the plain User ID input took the Super User ID")
	}
	note := extrasNote(extras)
	if !strings.Contains(note, "no matching input: Super User ID") || strings.Contains(note, superUserID) {
		t.Fatalf("note %q", note)
	}
	*extras[0].Done = true
	if note = extrasNote(extras); !strings.Contains(note, "Super User ID=filled") || strings.Contains(note, superUserID) {
		t.Fatalf("note %q", note)
	}
}

func TestChooseLoginPicksAmongLoginsOfOneHostByNameOrFields(t *testing.T) {
	c := basinChaavi(t)
	items, _ := c.Items(vault.Query{})
	for in, want := range map[string]string{"dev": "d1", "prod": "p1", "Super User ID": "d1", "tenant": "p1", "ankur.dev": "d1"} {
		got, err := chooseLogin(items, input{Item: in, Use: "login"}, "example.test")
		if err != nil || got.ID != want {
			t.Errorf("%q picked %q (%v), want %s", in, got.ID, err, want)
		}
	}
	_, err := chooseLogin(items, input{Use: "login"}, "example.test")
	if err == nil || !strings.Contains(err.Error(), "Super User ID") || !strings.Contains(err.Error(), "Tenant") {
		t.Fatalf("an ambiguous host must say what tells the logins apart: %v", err)
	}
}

const superUserPage = `<form id="f"><input name="a" aria-label="User ID" autocomplete="username">
<input name="b" aria-label="Super User ID"><input type="password" name="c" aria-label="Password"><button>Sign in</button></form>
<p id="out"></p>
<script>f.onsubmit = e => { e.preventDefault(); window.got = [f.a.value, f.b.value, f.c.value]; out.textContent = 'Welcome back'; };</script>`

// TestSignInFillsTheThirdFieldWithoutShowingIt runs in CI with Chromium.
func TestSignInFillsTheThirdFieldWithoutShowingIt(t *testing.T) {
	b, _ := newBrowser(t)
	ctx := testCtx(t)
	srv := serve(t, map[string]string{"/": superUserPage})
	k := &Kit{chaavi: basinChaavi(t)}
	tab := openPage(t, ctx, b, localhostURL(srv)+"/")
	out, err := k.signIn(ctx, k.chaavi, tab, input{Site: "example.test", Item: "d1", Use: "login"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, superUserID) || strings.Contains(out, testPassword) || !strings.Contains(out, "Super User ID=filled") {
		t.Fatalf("result:\n%s", out)
	}
	if got := jsIn(t, ctx, tab, "", `window.got.join("|")`); got != "ankur.dev|"+superUserID+"|"+testPassword {
		t.Fatalf("page got %v", got)
	}
}

// TestNoLoginForTheHostSuggestsTheClosestItems is the Rocket Money shape: the item's site is
// rocketaccount.com, the page is app.rocketmoney.com.
func TestNoLoginForTheHostSuggestsTheClosestItems(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/items", func(w http.ResponseWriter, r *http.Request) {
		items := `{"items":[{"id":"r1","name":"Rocket Money","type":"login","fields":[],"login":{"username":"me","uris":[{"uri":"https://rocketaccount.com"}],"passkeys":[],"hasPassword":true}},
 {"id":"a1","name":"Amazon","type":"login","fields":[],"login":{"uris":[{"uri":"https://amazon.com"}],"passkeys":[],"hasPassword":true}}]}`
		if r.URL.Query().Get("uri") != "" {
			items = `{"items":[]}`
		}
		_, _ = w.Write([]byte(items))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &vault.Client{Base: srv.URL, HTTP: &http.Client{Timeout: 5 * time.Second}}
	k := &Kit{chaavi: c}
	tab := &Tab{}
	_, err := k.signIn(context.Background(), c, tab, input{Site: "app.rocketmoney.com"})
	if err == nil || !strings.Contains(err.Error(), `"Rocket Money" (id r1, site rocketaccount.com)`) || !strings.Contains(err.Error(), "Pass item") || strings.Contains(err.Error(), "Amazon") {
		t.Fatalf("error: %v", err)
	}
}
