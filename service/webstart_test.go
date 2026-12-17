package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dadi-os/nas/service/web"
)

func TestDamagedTreeLeavesNasUpAndWebAnswers503WithTheFileUntouched(t *testing.T) {
	host, err := newHostRuntime(stateConfig{dir: t.TempDir(), runtime: "compose"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree.json")
	const damaged = "{this is not json"
	if err := os.WriteFile(tree, []byte(damaged), 0o600); err != nil {
		t.Fatal(err)
	}
	gate := web.NewGate(writeError)
	up, err := startWeb(dir, "", host, newChangeBus(), nil, nil, gate, 40000, []string{"lo"}, make(chan struct{}))
	if err == nil || up != nil || !strings.Contains(err.Error(), tree) {
		t.Fatalf("the error must name the file: %v", err)
	}
	gate.Fail(err)
	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/web/tree", nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "web_unavailable") || !strings.Contains(rec.Body.String(), tree) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if raw, _ := os.ReadFile(tree); string(raw) != damaged {
		t.Fatalf("the damaged file must be left as it is: %q", raw)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "tree.json" && strings.Contains(e.Name(), "tree") {
			t.Fatalf("nothing is renamed or copied beside it: %s", e.Name())
		}
	}
	(*webSubsystem)(nil).shutdown(context.Background())
}
