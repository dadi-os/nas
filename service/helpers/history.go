package helpers

import (
	"sort"
	"strings"
)

// historyBreak is the index of the first message that breaks the pairing the model API
// enforces, or -1 for a sound history: every assistant message's tool_use ids are answered, all
// and only, by the tool_result blocks of the user message right after it, and a tool_result
// answers a call made in the message before it. An assistant message with calls that ends the
// history is broken at that message.
func historyBreak(h []Message) int {
	for i, m := range h {
		switch m.Role {
		case "assistant":
			ids := blockIDs(m, "tool_use", "id")
			if len(ids) > 0 && (i+1 >= len(h) || h[i+1].Role != "user" || !sameIDs(ids, blockIDs(h[i+1], "tool_result", "tool_use_id"))) {
				return i
			}
		case "user":
			if answered := blockIDs(m, "tool_result", "tool_use_id"); len(answered) > 0 && (i == 0 || h[i-1].Role != "assistant" || !sameIDs(answered, blockIDs(h[i-1], "tool_use", "id"))) {
				return i
			}
		}
	}
	return -1
}

// repairHistory cuts h back to the message before its first break, the last point the model can
// read, and returns how many messages it dropped. The steers in the dropped messages are carried
// onto the end of what is kept, so a request that was waiting to be worked is not lost. A sound
// history comes back unchanged.
func repairHistory(h []Message) (kept []Message, dropped int) {
	at := historyBreak(h)
	if at < 0 {
		return h, 0
	}
	var steers []Block
	for _, m := range h[at:] {
		if m.Role != "user" {
			continue
		}
		for _, b := range m.Content {
			if text, _ := b["text"].(string); b["type"] == "text" && strings.HasPrefix(text, "[Steer from ") {
				steers = append(steers, b)
			}
		}
	}
	kept = append([]Message{}, h[:at]...)
	switch {
	case len(steers) == 0:
	case len(kept) > 0 && kept[len(kept)-1].Role == "user":
		last := kept[len(kept)-1]
		kept[len(kept)-1] = Message{Role: "user", Content: append(append([]Block{}, last.Content...), steers...)}
	default:
		kept = append(kept, Message{Role: "user", Content: steers})
	}
	return kept, len(h) - at
}

// blockIDs is the sorted values of key on m's blocks of the given type.
func blockIDs(m Message, blockType, key string) []string {
	var ids []string
	for _, b := range m.Content {
		if b["type"] == blockType {
			id, _ := b[key].(string)
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func sameIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
