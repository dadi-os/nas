package browser

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/dadi-os/nas/service/helpers/vault"
)

// maxVaultItems bounds what vault_find lists.
const maxVaultItems = 40

// formField is a control of the page's form that vault_fill may fill.
type formField struct {
	Ref    string `json:"ref"`
	Select bool   `json:"select"`
	Type   string `json:"type"`
	Auto   string `json:"auto"`
	Hint   string `json:"hint"`
}

// tokenFields are the Chaavi fields that can fill each autocomplete token, the first one the
// item has winning.
var tokenFields = map[string][]string{
	"cc-name": {"cardholderName"}, "cc-number": {"number"}, "cc-exp-month": {"expMonth"},
	"cc-exp-year": {"expYear"}, "cc-csc": {"code"}, "cc-type": {"brand"},
	"given-name": {"firstName", "givenName"}, "additional-name": {"middleName"},
	"family-name": {"lastName", "surname"}, "honorific-prefix": {"title"},
	"email": {"email"}, "tel": {"phone", "bankContactPhone"}, "organization": {"company"},
	"address-line1": {"address1"}, "address-line2": {"address2"}, "address-line3": {"address3"},
	"address-level2": {"city"}, "address-level1": {"state"}, "postal-code": {"postalCode"},
	"country": {"country", "issuingCountry", "nationality"}, "country-name": {"country", "issuingCountry", "nationality"},
	"bday": {"dateOfBirth"}, "sex": {"sex"}, "username": {"username"},
	"current-password": {"password"}, "new-password": {"password"},
}

// hintTokens name a control by the words around it when it has no autocomplete token, most
// specific first.
var hintTokens = []struct {
	re    *regexp.Regexp
	token string
}{
	{regexp.MustCompile(`card.?(number|num|no)\b|cc.?(num|number)|credit.?card`), "cc-number"},
	{regexp.MustCompile(`cvv|cvc|csc|security.?code`), "cc-csc"},
	{regexp.MustCompile(`(name.?on.?card|card.?holder|cc.?name)`), "cc-name"},
	{regexp.MustCompile(`exp.*month|expiry.?m|exp.?mm`), "cc-exp-month"},
	{regexp.MustCompile(`exp.*year|expiry.?y|exp.?yy`), "cc-exp-year"},
	{regexp.MustCompile(`expir|exp.?date|valid.?thru`), "cc-exp"},
	{regexp.MustCompile(`first.?name|given.?name|fname`), "given-name"},
	{regexp.MustCompile(`last.?name|sur.?name|family.?name|lname`), "family-name"},
	{regexp.MustCompile(`middle`), "additional-name"},
	{regexp.MustCompile(`full.?name|^name\b`), "name"},
	{regexp.MustCompile(`address.?(line)?.?(1|one)\b|street`), "address-line1"},
	{regexp.MustCompile(`address.?(line)?.?(2|two)\b|apt|apartment|suite|unit\b`), "address-line2"},
	{regexp.MustCompile(`\bcity\b|town`), "address-level2"},
	{regexp.MustCompile(`\bstate\b|province|region`), "address-level1"},
	{regexp.MustCompile(`zip|postal|post.?code`), "postal-code"},
	{regexp.MustCompile(`country`), "country"},
	{regexp.MustCompile(`phone|mobile|\btel\b`), "tel"},
	{regexp.MustCompile(`e-?mail`), "email"},
	{regexp.MustCompile(`passport`), "passport-number"},
	{regexp.MustCompile(`licen[cs]e`), "license-number"},
	{regexp.MustCompile(`birth|dob\b`), "bday"},
}

// tokenOf is the autocomplete token that names the control: its own, else one read from its
// words. "name" and "cc-exp" stand for several Chaavi fields.
func tokenOf(f formField) string {
	for _, word := range strings.Fields(f.Auto) {
		if _, ok := tokenFields[word]; ok || word == "name" || word == "cc-exp" || word == "street-address" {
			return word
		}
	}
	for _, h := range hintTokens {
		if h.re.MatchString(f.Hint) {
			return h.token
		}
	}
	if f.Type == "password" {
		return "current-password"
	}
	return ""
}

// fieldValue resolves token to a value of item, or "" when the item has nothing for it. Value
// is read through the client, so secret says whether Chaavi keeps it secret.
func fieldValue(c *vault.Client, item vault.Item, token string) (field, value string, secret bool, err error) {
	has := map[string]bool{}
	for _, n := range item.Names() {
		has[n] = true
	}
	read := func(names ...string) (string, string, bool, error) {
		var parts []string
		var secret bool
		for _, n := range names {
			if !has[n] {
				continue
			}
			v, s, err := c.Value(item, n)
			if err != nil {
				return "", "", false, err
			}
			parts = append(parts, v)
			secret = secret || s
		}
		return strings.Join(names, "+"), strings.Join(parts, " "), secret, nil
	}
	switch token {
	case "name":
		if has["firstName"] || has["lastName"] {
			return read("firstName", "middleName", "lastName")
		}
		return read("givenName", "surname")
	case "street-address":
		return read("address1", "address2", "address3")
	case "cc-exp":
		if !has["expMonth"] || !has["expYear"] {
			return "", "", false, nil
		}
		m, _, err := c.Value(item, "expMonth")
		if err != nil {
			return "", "", false, err
		}
		y, _, err := c.Value(item, "expYear")
		if err != nil {
			return "", "", false, err
		}
		if len(y) == 4 {
			y = y[2:]
		}
		return "expMonth+expYear", fmt.Sprintf("%02s/%s", m, y), false, nil
	case "passport-number":
		return read("passportNumber")
	case "license-number":
		return read("licenseNumber")
	}
	for _, name := range tokenFields[token] {
		if has[name] {
			v, s, err := c.Value(item, name)
			return name, v, s, err
		}
	}
	return "", "", false, nil
}

// formFields lists the fillable controls in every frame.
func (t *Tab) formFields(ctx context.Context, scope string) ([]formField, error) {
	frames, err := t.framesInOrder(ctx)
	if err != nil {
		return nil, err
	}
	var all []formField
	for _, f := range frames {
		t.mu.Lock()
		start := t.nextRef + 1
		t.mu.Unlock()
		var got struct {
			Fields []formField `json:"fields"`
			Next   int         `json:"next"`
		}
		if err := t.eval(ctx, f, fmt.Sprintf("(%s)(%d, %s)", vaultFieldsScript, start, jsonString(scope)), &got); err != nil {
			return nil, err
		}
		t.mu.Lock()
		if got.Next-1 > t.nextRef {
			t.nextRef = got.Next - 1
		}
		t.mu.Unlock()
		all = append(all, got.Fields...)
	}
	return all, nil
}

// typeSecret types a vault value into the control, marking it so outlines show it as filled.
func (t *Tab) typeSecret(ctx context.Context, ref, text string, submit bool) (string, error) {
	el, err := t.resolve(ctx, ref)
	if err != nil {
		return "", err
	}
	if err := el.call(ctx, markSecretFn, nil); err != nil {
		return "", fmt.Errorf("ref %s: %w", ref, err)
	}
	return t.Type(ctx, ref, text, submit)
}

// putValue puts a vault value into the control: a select takes the option it names (a month
// or year in any common spelling), anything else is typed.
func (t *Tab) putValue(ctx context.Context, ref string, isSelect bool, value string, secret, submit bool) (string, error) {
	if !isSelect {
		if secret {
			return t.typeSecret(ctx, ref, value, submit)
		}
		return t.Type(ctx, ref, value, submit)
	}
	var lastErr error
	for _, want := range selectSpellings(value) {
		var err error
		if _, err = t.Select(ctx, ref, want); err == nil {
			return "", nil
		}
		lastErr = err
	}
	return "", lastErr
}

// selectSpellings are the forms an option may name value in: as given, without leading
// zeros, a four-digit year as two digits, and a two-digit year as four.
func selectSpellings(value string) []string {
	forms := []string{value}
	if trimmed := strings.TrimLeft(value, "0"); trimmed != "" && trimmed != value {
		forms = append(forms, trimmed)
	}
	if len(value) == 4 {
		forms = append(forms, value[2:])
	}
	if len(value) == 2 {
		forms = append(forms, "20"+value)
	}
	return forms
}

// vaultFind lists the Chaavi folders and the items matching the query: names, ids, folders,
// non-secret values.
func (k *Kit) vaultFind(s *session, in input) (string, error) {
	items, err := s.chaavi.Items(vault.Query{Q: in.Query, URI: in.Site, Type: in.Kind})
	if err != nil {
		return "", err
	}
	folders, err := s.chaavi.Folders()
	if err != nil {
		return "", err
	}
	return vault.Listing(items, folders, maxVaultItems), nil
}

// vaultTargets types fields of one item into the refs given, one each.
func (k *Kit) vaultTargets(ctx context.Context, s *session, tab *Tab, in input) (string, error) {
	var done []string
	for _, f := range in.Fields {
		one := in
		one.Ref, one.Field = f.Ref, f.Field
		out, err := k.vaultType(ctx, s, tab, one)
		if err != nil {
			return "", fmt.Errorf("%s: %w", f.Field, err)
		}
		done = append(done, out)
	}
	return strings.Join(done, "\n"), nil
}

// vaultFill is the one fill tool. fields with refs type those fields of the item into those
// controls. A login (named by item, else the tab's site's) is signed in with, unless scope,
// only or skip narrow it to a form fill: passkey first, SSO and Okta steps, then the steps of
// the username and password, then the authenticator code. Any other item fills the page's form.
func (k *Kit) vaultFill(ctx context.Context, s *session, tab *Tab, in input) (string, error) {
	for _, f := range in.Fields {
		if f.Ref == "" || f.Field == "" || in.Item == "" {
			return "", errors.New("item is required, and each of fields needs field and ref")
		}
	}
	if len(in.Fields) > 0 {
		return k.vaultTargets(ctx, s, tab, in)
	}
	if in.Use == "passkey" || in.Use == "totp" || len(in.Only)+len(in.Skip) == 0 && in.Scope == "" {
		if in.Item != "" {
			item, err := s.chaavi.Resolve(in.Item, "")
			if err != nil {
				return "", err
			}
			if item.Type != "login" {
				return k.formFill(ctx, s, tab, in)
			}
		}
		return k.signIn(ctx, s.chaavi, tab, in)
	}
	if in.Item == "" {
		return "", errors.New("item is required with scope, only or skip")
	}
	return k.formFill(ctx, s, tab, in)
}

// wanted reports whether the filled field name (one or several joined by +) passes only and skip.
func wanted(name string, only, skip []string) bool {
	has := func(list []string) bool {
		for _, part := range strings.Split(name, "+") {
			for _, w := range list {
				if strings.EqualFold(strings.TrimPrefix(w, "custom:"), strings.TrimPrefix(part, "custom:")) {
					return true
				}
			}
		}
		return false
	}
	return (len(only) == 0 || has(only)) && !has(skip)
}

// vaultType types one field of a Chaavi item into the control at ref.
func (k *Kit) vaultType(ctx context.Context, s *session, tab *Tab, in input) (string, error) {
	if in.Ref == "" || in.Field == "" {
		return "", errors.New("ref and field are required")
	}
	item, err := s.chaavi.Resolve(in.Item, "")
	if err != nil {
		return "", err
	}
	value, secret, err := s.chaavi.Value(item, in.Field)
	if err != nil {
		return "", err
	}
	if secret {
		s.secrets = append(s.secrets, value)
	}
	note, err := tab.putValue(ctx, in.Ref, tabIsSelect(ctx, tab, in.Ref), value, secret, in.Submit)
	if err != nil {
		return "", err
	}
	out := fmt.Sprintf("typed %s of %s into %s", in.Field, jsonString(item.Name), in.Ref)
	if note != "" {
		out += "; " + note
	}
	return out, nil
}

// tabIsSelect reports whether the control at ref is a select.
func tabIsSelect(ctx context.Context, tab *Tab, ref string) bool {
	el, err := tab.resolve(ctx, ref)
	if err != nil {
		return false
	}
	var is bool
	return el.call(ctx, `function() { return this instanceof HTMLSelectElement; }`, &is) == nil && is
}

// formFill fills every control of the page's form (or of scope) that the item has a value
// for, and names the controls it left alone.
func (k *Kit) formFill(ctx context.Context, s *session, tab *Tab, in input) (string, error) {
	item, err := s.chaavi.Resolve(in.Item, "")
	if err != nil {
		return "", err
	}
	fields, err := tab.formFields(ctx, in.Scope)
	if err != nil {
		return "", err
	}
	if len(fields) == 0 {
		return "", errors.New("the page shows no form fields to fill; navigate to the form, or pass scope as the ref of the form")
	}
	var filled, left []string
	usedCustom := map[string]bool{}
	var customNames []string
	for _, cf := range item.Fields {
		if cf.Type == "text" || cf.Type == "hidden" {
			customNames = append(customNames, cf.Name)
		}
	}
	userRef, customRefs := assign(fields, item.Type == "login", customNames)
	byRef := map[string]string{}
	for name, ref := range customRefs {
		byRef[ref] = name
	}
	for _, f := range fields {
		token := tokenOf(f)
		if name, ok := byRef[f.Ref]; ok {
			token = "custom:" + name
		} else if f.Ref == userRef && token == "" || f.Ref == userRef && token == "username" {
			token = "username"
		}
		if strings.HasPrefix(token, "custom:") || token == "" {
			custom, ok := strings.CutPrefix(token, "custom:")
			if ok && wanted(token, in.Only, in.Skip) {
				value, secret, err := s.chaavi.Value(item, "custom:"+custom)
				if err != nil {
					return "", err
				}
				if secret {
					s.secrets = append(s.secrets, value)
				}
				if _, err := tab.putValue(ctx, f.Ref, f.Select, value, secret, false); err != nil {
					return "", fmt.Errorf("%s: %s", f.Ref, strings.ReplaceAll(err.Error(), value, "***"))
				}
				usedCustom[custom] = true
				filled = append(filled, f.Ref+"=custom:"+custom)
				continue
			}
			left = append(left, f.Ref+" "+jsonString(clip(f.Hint, 40)))
			continue
		}
		name, value, secret, err := fieldValue(s.chaavi, item, token)
		if err != nil {
			return "", err
		}
		if value == "" {
			left = append(left, f.Ref+" "+jsonString(clip(f.Hint, 40))+" (the item has no "+token+")")
			continue
		}
		if !wanted(name, in.Only, in.Skip) {
			left = append(left, f.Ref+" "+name+" (not asked for)")
			continue
		}
		if secret {
			s.secrets = append(s.secrets, value)
		}
		if _, err := tab.putValue(ctx, f.Ref, f.Select, value, secret, false); err != nil {
			return "", fmt.Errorf("%s: %s", f.Ref, strings.ReplaceAll(err.Error(), value, "***"))
		}
		filled = append(filled, f.Ref+"="+name)
	}
	var noInput []string
	for _, cf := range item.Fields {
		if (cf.Type == "text" || cf.Type == "hidden") && !usedCustom[cf.Name] && wanted("custom:"+cf.Name, in.Only, in.Skip) {
			noInput = append(noInput, cf.Name)
		}
	}
	out := fmt.Sprintf("filled %d fields from %s: %s", len(filled), jsonString(item.Name), strings.Join(filled, ", "))
	if len(noInput) > 0 {
		out += "\ncustom fields with no matching input: " + strings.Join(noInput, ", ")
	}
	if len(left) > 0 {
		out += "\nleft alone: " + strings.Join(left, "; ")
	}
	if len(filled) == 0 {
		return "", errors.New(out)
	}
	return out, nil
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// saveField is one field of vault_save: a plain value, or the ref of the page element that
// holds it.
type saveField struct {
	Type  string `json:"type"`
	Field string `json:"field"`
	Value string `json:"value"`
	Ref   string `json:"ref"`
}

// vaultSave stores fields read from the page into a Chaavi item; see vault.Client.Save. A value
// read from a ref is added to the session's secrets, so no result or error can show it.
func (k *Kit) vaultSave(ctx context.Context, s *session, tab *Tab, in input) (string, error) {
	var entries []vault.Entry
	for _, f := range in.Fields {
		e := vault.Entry{Field: f.Field, Value: f.Value, Type: f.Type}
		if f.Ref != "" {
			if f.Value != "" {
				return "", fmt.Errorf("field %s: give value or ref, not both", f.Field)
			}
			v, err := tab.readRef(ctx, f.Ref)
			if err != nil {
				return "", err
			}
			s.secrets = append(s.secrets, v)
			e.Value, e.Sourced = v, true
		}
		entries = append(entries, e)
	}
	return s.chaavi.Save(vault.SaveRequest{
		Item: in.Item, Kind: in.Kind, Name: in.Name, Folder: in.Folder, NewFolder: in.NewFolder,
		Site: in.Site, Entries: entries, Generate: in.Generate, Length: in.Length, Remove: in.Remove,
	})
}

// readRef is the value of the control at ref, or the text of the element.
func (t *Tab) readRef(ctx context.Context, ref string) (string, error) {
	el, err := t.resolve(ctx, ref)
	if err != nil {
		return "", err
	}
	var v string
	if err := el.call(ctx, `function() { const v = this.value; return (typeof v === "string" && v !== "") ? v : (this.innerText || this.textContent || ""); }`, &v); err != nil {
		return "", fmt.Errorf("ref %s: %w", ref, err)
	}
	if v = strings.TrimSpace(v); v == "" {
		return "", fmt.Errorf("ref %s holds no value", ref)
	}
	return v, nil
}
