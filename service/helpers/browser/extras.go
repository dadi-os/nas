package browser

import (
	"context"
	"fmt"
	"regexp"
	"sort"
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

var (
	userStrong = regexp.MustCompile(`username|userid|loginid|loginname|useremail|email`)
	userWeak   = regexp.MustCompile(`user|login|account`)
	notUser    = regexp.MustCompile(`code|otp|token|search|passw|passcode`)
)

// assign gives each text input of the page to the one role that fits it best: the login's
// username (when wanted), or one custom field by name. A custom field whose whole name the
// input's words hold beats the username for that input ("Super User ID" is the custom field,
// "User ID" the username), and each input and each role is used once.
func assign(fields []formField, userWanted bool, customs []string) (user string, custom map[string]string) {
	type cand struct {
		ref, role string
		score     int
	}
	var cands []cand
	for _, f := range fields {
		if f.Select || f.Type == "password" {
			continue
		}
		h := squash(f.Hint)
		for _, name := range customs {
			if want := squash(name); len(want) >= 3 && strings.Contains(h, want) {
				cands = append(cands, cand{f.Ref, "custom:" + name, 100 + len(want)})
			}
		}
		if !userWanted || notUser.MatchString(h) {
			continue
		}
		switch {
		case userStrong.MatchString(h):
			cands = append(cands, cand{f.Ref, "user", 50})
		case userWeak.MatchString(h):
			cands = append(cands, cand{f.Ref, "user", 20})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].score > cands[j].score })
	custom = map[string]string{}
	taken, roles := map[string]bool{}, map[string]bool{}
	for _, c := range cands {
		if taken[c.ref] || roles[c.role] {
			continue
		}
		taken[c.ref], roles[c.role] = true, true
		if c.role == "user" {
			user = c.ref
		} else {
			custom[strings.TrimPrefix(c.role, "custom:")] = c.ref
		}
	}
	return user, custom
}

// usernameFor is the control the login's username goes in on the page now: the best input by
// name, id, label, placeholder or aria-label, else the sign-in finder's own pick unless a
// custom field claims it.
func (t *Tab) usernameFor(ctx context.Context, f loginFields, extras []extraField) (string, error) {
	fields, err := t.formFields(ctx, "")
	if err != nil {
		return "", err
	}
	var names []string
	for _, e := range extras {
		names = append(names, e.Name)
	}
	user, custom := assign(fields, true, names)
	if user != "" {
		return user, nil
	}
	for _, ref := range custom {
		if ref == f.Username {
			return "", nil
		}
	}
	return f.Username, nil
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
	var names []string
	for _, e := range extras {
		names = append(names, e.Name)
	}
	_, mine := assign(fields, true, names)
	byRef := map[string]formField{}
	for _, f := range fields {
		byRef[f.Ref] = f
	}
	filled := false
	for _, e := range extras {
		if *e.Done {
			continue
		}
		f, ok := byRef[mine[e.Name]]
		if !ok {
			continue
		}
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
