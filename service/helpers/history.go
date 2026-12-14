package helpers

import (
	"encoding/json"
	"sort"
	"strings"
)

// trimmedNote opens a history whose oldest turns were dropped.
const trimmedNote = "[trimmed] Nas dropped the oldest turns of this task to keep a request within the model's limit. Its browser or shell, tabs and files are as they were: look again before you act. The steers still open are repeated below."

// Image is a picture a tool returns beside its text, as base64.
type Image struct {
	MediaType string
	Data      string
}

// imageKit is implemented by a kit with a tool that returns a picture, which reaches the model
// as an image block in the tool's result.
type imageKit interface {
	// CallImage is Call with the picture the tool took, nil when it took none.
	CallImage(t *Task, name string, input json.RawMessage) (string, *Image, error)
}

// resultContent is the content of a tool result: its text, with the picture after it when
// there is one.
func resultContent(text string, img *Image) any {
	if img == nil {
		return text
	}
	return []Block{{"type": "text", "text": text}, {"type": "image", "media_type": img.MediaType, "data": img.Data}}
}

// contentBlocks is a tool result's content when it is a list of blocks, nil when it is text.
func contentBlocks(content any) []Block {
	switch c := content.(type) {
	case []Block:
		return c
	case []any:
		out := make([]Block, 0, len(c))
		for _, item := range c {
			if b, ok := item.(map[string]any); ok {
				out = append(out, b)
			}
		}
		return out
	}
	return nil
}

// resultText is the text of the tool_result block b.
func resultText(b Block) string {
	if text, ok := b["content"].(string); ok {
		return text
	}
	var parts []string
	for _, inner := range contentBlocks(b["content"]) {
		if text, _ := inner["text"].(string); inner["type"] == "text" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

// dropOldImages turns every tool result in h that holds a picture into its text, except the
// newest keep of them. The text names the file the picture was saved to.
func dropOldImages(h []Message, keep int) {
	for i := len(h) - 1; i >= 0; i-- {
		for _, b := range h[i].Content {
			if b["type"] != "tool_result" || !holdsImage(b) {
				continue
			}
			if keep > 0 {
				keep--
				continue
			}
			b["content"] = resultText(b)
		}
	}
}

func holdsImage(b Block) bool {
	for _, inner := range contentBlocks(b["content"]) {
		if inner["type"] == "image" {
			return true
		}
	}
	return false
}

// promptTokens estimates the tokens of msgs: their JSON at charsPerToken, and imageTokens for
// each picture instead of its bytes.
func promptTokens(msgs []Message) int {
	chars, images := 0, 0
	for _, m := range msgs {
		for _, b := range m.Content {
			c, n := weigh(b)
			chars, images = chars+c, images+n
		}
	}
	return (chars+charsPerToken-1)/charsPerToken + images*imageTokens
}

// weigh is the characters and pictures of one block.
func weigh(b Block) (chars, images int) {
	if b["type"] == "image" {
		return 0, 1
	}
	if inner := contentBlocks(b["content"]); b["type"] == "tool_result" && inner != nil {
		for _, x := range inner {
			c, n := weigh(x)
			chars, images = chars+c, images+n
		}
		return chars, images
	}
	raw, _ := json.Marshal(b)
	return len(raw), 0
}

// fixedTokens estimates what the system prompt and tools of every request take.
func fixedTokens(system string, tools []ToolSpec) int {
	raw, _ := json.Marshal(tools)
	return (len(system) + len(raw) + charsPerToken - 1) / charsPerToken
}

// dropOldest removes the oldest turn of t's history in whole, the assistant message with its
// tool calls and the user message answering them, and every message before it. The history then
// opens with a note of the trim and the steers that were still open, so a result never loses its
// call and the model still knows its work. It reports false when only the newest turn is left.
func dropOldest(t *Task) bool {
	var assistants []int
	for i, m := range t.History {
		if m.Role == "assistant" {
			assistants = append(assistants, i)
		}
	}
	if len(assistants) < 2 {
		return false
	}
	cut := assistants[1]
	note := Message{Role: "user", Content: []Block{{"type": "text", "text": trimmedNote}}}
	for _, m := range t.History[:cut] {
		if endsTurn(m) {
			note.Content = note.Content[:1]
		}
		for _, b := range m.Content {
			text, _ := b["text"].(string)
			switch {
			case b["type"] == "text" && strings.HasPrefix(text, "[Steer from "):
				note.Content = append(note.Content, b)
			case b["type"] == "tool_result":
				id, _ := b["tool_use_id"].(string)
				delete(t.ResultSizes, id)
				delete(t.Cleared, id)
			}
		}
	}
	order := t.ResultOrder[:0]
	for _, id := range t.ResultOrder {
		if _, ok := t.ResultSizes[id]; ok {
			order = append(order, id)
		}
	}
	t.ResultOrder = order
	t.History = append([]Message{note}, t.History[cut:]...)
	return true
}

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
