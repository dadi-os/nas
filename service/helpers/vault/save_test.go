package vault

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type sent struct {
	method, path, actor string
	body                map[string]any
}

// saveFake serves two folders and itemsJSON-like items, and records every write.
func saveFake(t *testing.T, log *[]sent) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Method != http.MethodGet {
			*log = append(*log, sent{r.Method, r.URL.Path, r.Header.Get("X-Dadi-Actor"), body})
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/folders":
			_, _ = w.Write([]byte(`{"folders":[{"id":"f1","name":"Finance"},{"id":"f2","name":"Development"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/items":
			*log = append(*log, sent{"GET", r.URL.Path, r.Header.Get("X-Dadi-Actor"), nil})
			_, _ = w.Write([]byte(`{"items":[
 {"id":"l1","name":"Shop","type":"login","folderId":null,"fields":[{"name":"pin","type":"hidden","hasValue":true},{"name":"region","type":"text","value":"us"}],"login":{"username":"me@example.com","uris":[{"uri":"https://www.shop.test/login"}],"hasPassword":true}},
 {"id":"c1","name":"Visa","type":"card","folderId":"f1","fields":[],"card":{"brand":"Visa","hasNumber":true}}]}`))
		case r.URL.Path == "/v1/generate":
			_, _ = w.Write([]byte(`{"password":"GeneratedPw!9"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/folders":
			_, _ = w.Write([]byte(`{"id":"f9","name":"` + body["name"].(string) + `"}`))
		default:
			_, _ = w.Write([]byte(`{"id":"new","name":"x"}`))
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return New(srv.URL).As("browser-helper:agent7")
}

func lastWrite(log []sent) sent {
	for i := len(log) - 1; i >= 0; i-- {
		if log[i].method != "GET" {
			return log[i]
		}
	}
	return sent{}
}

func TestSaveFilesDedupesAndNeverEchoesSecrets(t *testing.T) {
	var log []sent
	c := saveFake(t, &log)
	card := []Entry{{"number", "4242424242424242", true, ""}, {"cardholderName", "Ankur Desai", false, ""}, {"custom:note", "x", false, ""}}

	if _, err := c.Save(SaveRequest{Kind: "card", Name: "Chase Sapphire", Entries: card}); err == nil || !strings.Contains(err.Error(), "Finance, Development") {
		t.Fatalf("an unfiled create: %v", err)
	}
	if _, err := c.Save(SaveRequest{Kind: "card", Name: "Chase Sapphire", Folder: "Banking", Entries: card}); err == nil || !strings.Contains(err.Error(), "new_folder") {
		t.Fatalf("a missing folder: %v", err)
	}
	if _, err := c.Save(SaveRequest{Kind: "card", Name: "Chase Sapphire", Folder: "finance", Entries: []Entry{{"number", "4242424242424242", false, ""}}}); err == nil || !strings.Contains(err.Error(), "source") {
		t.Fatalf("a secret as text: %v", err)
	}
	out, err := c.Save(SaveRequest{Kind: "card", Name: "Chase Sapphire", Folder: "finance", Entries: card})
	if err != nil {
		t.Fatal(err)
	}
	w := lastWrite(log)
	if w.method != "POST" || w.path != "/v1/items" || w.actor != "browser-helper:agent7" || w.body["folderId"] != "f1" {
		t.Fatalf("create %+v", w)
	}
	if strings.Contains(out, "4242") || !strings.Contains(out, "number=stored") || !strings.Contains(out, "cardholderName=Ankur Desai") || !strings.Contains(out, "folder Finance") {
		t.Fatalf("result %q", out)
	}
	if body := w.body["card"].(map[string]any); body["number"] != "4242424242424242" {
		t.Fatalf("card body %v", body)
	}

	if _, err := c.Save(SaveRequest{Kind: "login", Name: "Shop 2", Folder: "Finance", Site: "shop.test", Entries: []Entry{{"username", "me@example.com", false, ""}}}); err == nil || !strings.Contains(err.Error(), `"l1"`) {
		t.Fatalf("a duplicate login: %v", err)
	}
	if _, err := c.Save(SaveRequest{Kind: "card", Name: "visa", Folder: "Finance"}); err == nil {
		t.Fatal("a duplicate name")
	}
	if out, err = c.Save(SaveRequest{Kind: "login", Name: "Dev Tool", Folder: "Ops", NewFolder: true, Generate: true, Entries: []Entry{{"username", "root", false, ""}}}); err != nil || strings.Contains(out, "GeneratedPw") {
		t.Fatalf("new folder %q %v", out, err)
	}
}

func TestSaveUpdatesMovesAndKeepsCustomFields(t *testing.T) {
	var log []sent
	c := saveFake(t, &log)
	if _, err := c.Save(SaveRequest{Item: "Shop", Entries: []Entry{{"password", "pw-2", true, ""}}}); err == nil || !strings.Contains(err.Error(), "folder") {
		t.Fatalf("an unfiled item edited without a folder: %v", err)
	}
	out, err := c.Save(SaveRequest{Item: "l1", Folder: "Finance", Generate: true, Site: "shop.test", Entries: []Entry{{"custom:pin", "1234", true, ""}}, Remove: []string{"custom:region"}})
	if err != nil {
		t.Fatal(err)
	}
	w := lastWrite(log)
	if w.method != "PATCH" || w.path != "/v1/items/l1" || w.body["folderId"] != "f1" {
		t.Fatalf("update %+v", w)
	}
	if login := w.body["login"].(map[string]any); login["password"] != "GeneratedPw!9" || login["uris"] != nil {
		t.Fatalf("login %v", login)
	}
	fields := w.body["fields"].([]any)
	if len(fields) != 1 || fields[0].(map[string]any)["type"] != "hidden" || strings.Contains(out, "1234") || strings.Contains(out, "GeneratedPw") {
		t.Fatalf("fields %v out %q", fields, out)
	}
	if _, err := c.Save(SaveRequest{Item: "l1", Entries: []Entry{{"bogus", "x", false, ""}}, Folder: "Finance"}); err == nil || !strings.Contains(err.Error(), "fields:") {
		t.Fatalf("unknown field: %v", err)
	}
}

func TestTrashAndListing(t *testing.T) {
	var log []sent
	c := saveFake(t, &log)
	if _, err := c.Trash("l1"); err != nil || lastWrite(log).method != "DELETE" {
		t.Fatalf("trash %v", err)
	}
	items, _ := c.Items(Query{})
	folders, _ := c.Folders()
	got := Listing(items, folders, 40)
	if !strings.Contains(got, "folders: Finance, Development") || !strings.Contains(got, "NO FOLDER") || !strings.Contains(got, "folder Finance") {
		t.Fatalf("listing %q", got)
	}
	if log[0].actor != "browser-helper:agent7" {
		t.Fatalf("actor %q", log[0].actor)
	}
}

func TestSaveStoresATypedCustomFieldLikeASuperUserID(t *testing.T) {
	var log []sent
	c := saveFake(t, &log)
	out, err := c.Save(SaveRequest{Kind: "login", Name: "Basin WorkForce (dev)", Folder: "Development", Site: "wf.test", Entries: []Entry{
		{"username", "ankur.dev", false, ""}, {"password", "pw-from-page", true, ""}, {"custom:Super User ID", "SU-1", true, "hidden"}, {"custom:Tenant", "dev", true, "text"}}})
	if err != nil {
		t.Fatal(err)
	}
	fields := lastWrite(log).body["fields"].([]any)
	if fields[0].(map[string]any)["type"] != "hidden" || fields[1].(map[string]any)["type"] != "text" || strings.Contains(out, "SU-1") || strings.Contains(out, "pw-from-page") {
		t.Fatalf("fields %v out %q", fields, out)
	}
	if _, err := c.Save(SaveRequest{Kind: "login", Name: "X", Folder: "Finance", Entries: []Entry{{"custom:a", "v", true, "secret"}}}); err == nil {
		t.Fatal("a bad custom type")
	}
}

func TestAnUnconfiguredClientErrorsInsteadOfPanicking(t *testing.T) {
	var c *Client
	if _, err := c.Items(Query{}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("items: %v", err)
	}
	if _, err := c.Save(SaveRequest{Kind: "note", Name: "x", Folder: "y"}); err == nil {
		t.Fatal("save")
	}
	if _, err := c.Trash("x"); err == nil {
		t.Fatal("trash")
	}
	if _, err := (&Client{}).Folders(); err == nil {
		t.Fatal("folders")
	}
}
