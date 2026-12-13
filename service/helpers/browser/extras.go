package browser

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/dadi-os/nas/service/helpers/vault"
)

// extraField is a custom field of a login (a Super User ID, a tenant, a group) that the sign-in
// page may ask for beside the username and password. Value never reaches the model; Done and
// Hidden record how it was filled.
type extraField struct {
	Name, Value string
	Hidden      bool
	Done        *bool
}

// customFields are the item's text and hidden custom fields that have a value.
func customFields(c *vault.Client, item vault.Item) ([]extraField, error) {
	var out []extraField
	for _, f := range item.Fields {
		if f.Type != "text" && f.Type != "hidden" {
			continue
		}
		value, _, err := c.Value(item, "custom:"+f.Name)
		if err != nil {
			return nil, err
		}
		if value == "" {
			continue
		}
		out = append(out, extraField{Name: f.Name, Value: value, Hidden: f.Type == "hidden", Done: new(bool)})
	}
	return out, nil
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

func squash(s string) string { return nonAlnum.ReplaceAllString(strings.ToLower(s), "") }

// matchExtra is the control whose name, id, label, placeholder or aria-label holds the custom
// field's name, ignoring case, spaces and punctuation, and that is not yet used.
func matchExtra(fields []formField, name string, used map[string]bool) (formField, bool) {
	want := squash(name)
	if len(want) < 3 {
		return formField{}, false
	}
	for _, f := range fields {
		if !used[f.Ref] && strings.Contains(squash(f.Hint), want) {
			return f, true
		}
	}
	return formField{}, false
}

// fillExtras types each custom field that has not been filled into the page control that names
// it, as the page shows them now, and reports whether it filled any. submit presses Enter after
// the last one. A hidden field is marked so outlines read it as filled.
func (t *Tab) fillExtras(ctx context.Context, extras []extraField, submit bool) (bool, error) {
	pending := 0
	for _, e := range extras {
		if !*e.Done {
			pending++
		}
	}
	if pending == 0 {
		return false, nil
	}
	fields, err := t.formFields(ctx, "")
	if err != nil {
		return false, err
	}
	used := map[string]bool{}
	filled := false
	for _, e := range extras {
		if *e.Done {
			continue
		}
		f, ok := matchExtra(fields, e.Name, used)
		if !ok {
			continue
		}
		used[f.Ref] = true
		if _, err := t.putValue(ctx, f.Ref, f.Select, e.Value, e.Hidden, false); err != nil {
			return false, fmt.Errorf("custom field %s: %s", e.Name, strings.ReplaceAll(err.Error(), e.Value, "***"))
		}
		*e.Done = true
		filled = true
	}
	if filled && submit {
		if err := t.press(ctx, "Enter"); err != nil {
			return false, err
		}
	}
	return filled, nil
}

// extrasNote says which custom fields were filled and which had no matching input.
func extrasNote(extras []extraField) string {
	var done, none []string
	for _, e := range extras {
		if *e.Done {
			done = append(done, e.Name+"=filled")
		} else {
			none = append(none, e.Name)
		}
	}
	var b strings.Builder
	if len(done) > 0 {
		b.WriteString("\ncustom fields: " + strings.Join(done, ", "))
	}
	if len(none) > 0 {
		b.WriteString("\ncustom fields with no matching input: " + strings.Join(none, ", "))
	}
	return b.String()
}
