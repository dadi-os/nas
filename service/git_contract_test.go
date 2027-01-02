package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestGitContractFixturesRoundTrip(t *testing.T) {
	for name, into := range map[string]func() any{
		"status.json":            func() any { return &gitStatus{} },
		"status_no_repo.json":    func() any { return &gitNoRepo{} },
		"hunks.json":             func() any { return &gitHunksResponse{} },
		"diff.json":              func() any { return &gitDiffResponse{} },
		"show.json":              func() any { return &gitShowResponse{} },
		"event_git_changed.json": func() any { return &GitChangedEvent{} },
		"branches.json":          func() any { return &gitBranchesResponse{} },
		"switch_request.json":    func() any { return &gitSwitchRequest{} },
		"switch.json":            func() any { return &gitSwitchResponse{} },
		"staging.json":           func() any { return &gitStaging{} },
		"stage_request.json":     func() any { return &gitStageRequest{} },
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", "git", name))
		if err != nil {
			t.Fatal(err)
		}
		v := into()
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		again, _ := json.Marshal(v)
		var a, b any
		json.Unmarshal(raw, &a)
		json.Unmarshal(again, &b)
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if string(ja) != string(jb) {
			t.Errorf("%s round trip:\n%s\n%s", name, ja, jb)
		}
	}
}
