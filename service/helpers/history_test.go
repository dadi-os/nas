package helpers

import (
	"strings"
	"testing"
)

func asst(blocks ...Block) Message { return Message{Role: "assistant", Content: blocks} }
func user(blocks ...Block) Message { return Message{Role: "user", Content: blocks} }
func res(id string) Block {
	return Block{"type": "tool_result", "tool_use_id": id, "content": "ok"}
}
func say(text string) Block { return Block{"type": "text", "text": text} }

func TestHistoryBreakFindsEveryUnpairedShape(t *testing.T) {
	sound := []Message{user(say("[Steer from a]\ngo")), asst(use("a", "run", nil), use("b", "run", nil)), user(res("a"), res("b"))}
	if got := historyBreak(sound); got != -1 {
		t.Fatalf("sound history broken at %d", got)
	}
	for name, tc := range map[string]struct {
		h    []Message
		want int
	}{
		"two assistants in a row (two loops)": {[]Message{user(say("go")), asst(use("a", "run", nil)), asst(use("b", "run", nil)), user(res("b")), user(res("a"))}, 1},
		"calls left dangling at the end":      {[]Message{user(say("go")), asst(use("a", "run", nil))}, 1},
		"one call of two unanswered":          {[]Message{user(say("go")), asst(use("a", "run", nil), use("b", "run", nil)), user(res("a"))}, 1},
		"result with no call before it":       {[]Message{user(say("go")), asst(say("hi")), user(res("z"))}, 2},
	} {
		if got := historyBreak(tc.h); got != tc.want {
			t.Errorf("%s: broken at %d, want %d", name, got, tc.want)
		}
	}
}

func TestRepairHistoryKeepsTheLastSoundPrefixAndCarriesDroppedSteersForward(t *testing.T) {
	h := []Message{
		user(say("[Steer from pm]\nread only")),
		asst(use("a", "run", nil), use("b", "find", nil)),
		asst(use("c", "find", nil)),
		user(res("c")),
		user(res("a"), res("b"), say("[Steer from pm]\npost on X"), say("[Steer from pm]\nread first, do not post")),
	}
	kept, dropped := repairHistory(h)
	if dropped != 4 {
		t.Fatalf("dropped %d, want 4", dropped)
	}
	if historyBreak(kept) != -1 || len(kept) != 1 {
		t.Fatalf("kept history unsound or wrong length: %d", len(kept))
	}
	var texts []string
	for _, b := range kept[0].Content {
		texts = append(texts, b["text"].(string))
	}
	if len(texts) != 3 || !strings.Contains(texts[1], "post on X") || !strings.Contains(texts[2], "do not post") {
		t.Fatalf("dropped steers not carried forward: %q", texts)
	}
	if same, n := repairHistory(kept); n != 0 || len(same) != len(kept) {
		t.Fatalf("a sound history changed: dropped %d", n)
	}
}

func TestARunnerRepairsAPoisonedTaskOnLoadAndSavesIt(t *testing.T) {
	kit := &fakeKit{}
	dwar := &fakeDwar{script: [][]Block{{use("u1", "finish", map[string]any{"answer": "ok"})}}}
	r, reports, dir := newTestRunner(t, kit, dwar)
	view, err := r.Start("terminal", "agent-a", "go", Where{})
	if err != nil {
		t.Fatal(err)
	}
	waitReport(t, reports)
	r.mu.Lock()
	task := r.tasks["terminal/"+view.ID]
	task.History = append(task.History, user(say("[Steer from agent-a]\nagain")), asst(use("x", "run", nil)), asst(use("y", "run", nil)))
	r.mu.Unlock()
	if err := r.save(task); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewRunner(dir, dwar.server(t).URL, testWorkspace(t), []Kit{kit}, nil, func(Report) {})
	if err != nil {
		t.Fatal(err)
	}
	reloaded.mu.Lock()
	got := reloaded.tasks["terminal/"+view.ID].History
	reloaded.mu.Unlock()
	if historyBreak(got) != -1 {
		t.Fatal("reloaded history still broken")
	}
	again, err := NewRunner(dir, dwar.server(t).URL, testWorkspace(t), []Kit{kit}, nil, func(Report) {})
	if err != nil {
		t.Fatal(err)
	}
	again.mu.Lock()
	n := len(again.tasks["terminal/"+view.ID].History)
	again.mu.Unlock()
	if n != len(got) {
		t.Fatalf("the repair was not saved: %d messages after a second load, %d after the first", n, len(got))
	}
}
