package vault

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// Folder is a Chaavi folder. Nesting is part of the name: "Development/fliks-gg".
type Folder struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Folders lists the account's folders.
func (c *Client) Folders() ([]Folder, error) {
	var out struct {
		Folders []Folder `json:"folders"`
	}
	if err := c.Call(http.MethodGet, "/v1/folders", nil, nil, &out); err != nil {
		return nil, err
	}
	return out.Folders, nil
}

func folderNames(folders []Folder) string {
	var names []string
	for _, f := range folders {
		names = append(names, f.Name)
	}
	if len(names) == 0 {
		return "(none)"
	}
	return strings.Join(names, ", ")
}

// Listing is the text of vault_find: the folders, then each item with its folder, at most max
// items. An item in no folder is marked, since every item belongs in one.
func Listing(items []Item, folders []Folder, max int) string {
	byID := map[string]string{}
	for _, f := range folders {
		byID[f.ID] = f.Name
	}
	var b strings.Builder
	fmt.Fprintf(&b, "folders: %s\n", folderNames(folders))
	if len(items) == 0 {
		b.WriteString("no Chaavi items match\n")
	}
	for i, it := range items {
		if i == max {
			fmt.Fprintf(&b, "(%d more: narrow query, site or kind)\n", len(items)-i)
			break
		}
		where := "NO FOLDER"
		if it.FolderID != nil && byID[*it.FolderID] != "" {
			where = "folder " + byID[*it.FolderID]
		}
		b.WriteString("- " + it.Describe() + "; " + where + "\n")
	}
	return b.String()
}

// secretFields are the fields Chaavi keeps secret, by item type.
var secretFields = map[string][]string{
	"login": {"password", "totp"}, "card": {"number", "code"}, "identity": {"ssn", "passportNumber", "licenseNumber"},
	"bankAccount": {"accountNumber", "pin", "iban"}, "driversLicense": {"licenseNumber"},
	"passport": {"passportNumber", "nationalIdentificationNumber"}, "sshKey": {"privateKey"},
}

// plainFields are the other own fields of each item type.
var plainFields = map[string][]string{
	"login":          {"username"},
	"card":           {"cardholderName", "brand", "expMonth", "expYear"},
	"identity":       {"title", "firstName", "middleName", "lastName", "address1", "address2", "address3", "city", "state", "postalCode", "country", "company", "email", "phone", "username"},
	"bankAccount":    {"bankName", "nameOnAccount", "accountType", "routingNumber", "branchNumber", "swiftCode", "bankContactPhone"},
	"driversLicense": {"firstName", "middleName", "lastName", "dateOfBirth", "issuingCountry", "issuingState", "issueDate", "expirationDate", "issuingAuthority", "licenseClass"},
	"passport":       {"surname", "givenName", "dateOfBirth", "sex", "birthPlace", "nationality", "issuingCountry", "passportType", "issuingAuthority", "issueDate", "expirationDate"},
	"sshKey":         {"publicKey", "keyFingerprint"},
	"note":           {},
}

// IsSecretField reports whether field of an item of type kind is one Chaavi keeps secret: a
// listed secret, notes, or a hidden custom field. Such a value may only come from a source,
// never as text in a tool call, because tool calls are logged.
func IsSecretField(kind, field string) bool {
	if field == "notes" {
		return true
	}
	for _, f := range secretFields[kind] {
		if f == field {
			return true
		}
	}
	return false
}

func knownField(kind, field string) bool {
	if IsSecretField(kind, field) || strings.HasPrefix(field, "custom:") {
		return true
	}
	for _, f := range plainFields[kind] {
		if f == field {
			return true
		}
	}
	return false
}

func fieldList(kind string) string {
	all := append(append([]string{}, plainFields[kind]...), secretFields[kind]...)
	all = append(all, "notes", "custom:<name>")
	sort.Strings(all)
	return strings.Join(all, ", ")
}

// Entry is one field to store. Sourced says the value was read from a page, file or command, so
// it is secret to the model and may be a secret field; an unsourced value came from the model's
// own text and must not be secret.
type Entry struct {
	Field, Value string
	Sourced      bool
	// Type is a custom field's "text" or "hidden"; empty is hidden when sourced, else text.
	Type string
}

// SaveRequest is one vault_save: a create when Item is empty, else an update of that item.
type SaveRequest struct {
	Item      string // existing item's id or name; empty creates
	Kind      string // item type, required to create
	Name      string // new item's name, or a new name for an existing one
	Folder    string // required to create; moves the item when updating
	NewFolder bool   // create Folder when absent
	Site      string // a login's address, added to its sites
	Entries   []Entry
	Generate  bool // have Chaavi make the login's password
	Length    int
	Remove    []string // custom fields to delete, as custom:<name>
}

// Save creates or updates one item and returns what the model may see: the item, its folder and
// each field as its plain value or "stored". It files every item: a create without a folder, or
// an update of an unfiled item without one, is refused with the folders to choose from; a
// folder that does not exist is refused unless NewFolder. It refuses to create a login that
// duplicates one for the same site and username, or any item whose name and type exist.
func (c *Client) Save(r SaveRequest) (string, error) {
	items, err := c.Items(Query{})
	if err != nil {
		return "", err
	}
	folders, err := c.Folders()
	if err != nil {
		return "", err
	}
	var existing *Item
	kind := r.Kind
	if r.Item != "" {
		it, err := pick(items, r.Item)
		if err != nil {
			return "", err
		}
		existing, kind = &it, it.Type
		if r.Kind != "" && r.Kind != kind {
			return "", fmt.Errorf("%s is a %s, not a %s", it.Name, kind, r.Kind)
		}
	} else {
		if _, ok := plainFields[kind]; !ok {
			return "", fmt.Errorf("kind is required to create: login, card, identity, passport, driversLicense, bankAccount, sshKey or note")
		}
		if err := checkName(r.Name); err != nil {
			return "", err
		}
		if dup := duplicate(items, kind, r); dup != nil {
			return "", fmt.Errorf("Chaavi already has %s; update it with item %q instead of creating another", dup.Describe(), dup.ID)
		}
	}
	if r.Name != "" && existing != nil {
		if err := checkName(r.Name); err != nil {
			return "", err
		}
	}
	folderID, folderName, err := c.folderFor(r, existing, folders)
	if err != nil {
		return "", err
	}
	body := map[string]any{}
	if r.Name != "" {
		body["name"] = r.Name
	}
	if folderID != "" {
		body["folderId"] = folderID
	}
	own := map[string]any{}
	login := map[string]any{}
	var fields []map[string]any
	var shown []string
	for _, e := range r.Entries {
		if !knownField(kind, e.Field) {
			return "", fmt.Errorf("a %s has no field %q; fields: %s", kind, e.Field, fieldList(kind))
		}
		if e.Value == "" {
			return "", fmt.Errorf("field %s has no value", e.Field)
		}
		custom := strings.HasPrefix(e.Field, "custom:")
		if IsSecretField(kind, e.Field) && !e.Sourced {
			return "", fmt.Errorf("%s is secret: give it a source (a page ref, file or command), never as text; it would be logged", e.Field)
		}
		switch {
		case e.Field == "notes":
			body["notes"] = e.Value
		case custom:
			kindOf := e.Type
			switch kindOf {
			case "":
				kindOf = "text"
				if e.Sourced {
					kindOf = "hidden"
				}
			case "text", "hidden":
			default:
				return "", fmt.Errorf("custom field %s: type is text or hidden", e.Field)
			}

			fields = append(fields, map[string]any{"name": strings.TrimPrefix(e.Field, "custom:"), "type": kindOf, "value": e.Value})
		case kind == "login":
			login[e.Field] = e.Value
		default:
			own[e.Field] = e.Value
		}
		if e.Sourced || IsSecretField(kind, e.Field) {
			shown = append(shown, e.Field+"=stored")
		} else {
			shown = append(shown, e.Field+"="+e.Value)
		}
	}
	if kind == "login" {
		if r.Generate {
			if _, set := login["password"]; set {
				return "", fmt.Errorf("give a password source or generate, not both")
			}
			var out struct {
				Password string `json:"password"`
			}
			gen := map[string]any{"special": true}
			if r.Length > 0 {
				gen["length"] = r.Length
			}
			if err := c.Call(http.MethodPost, "/v1/generate", nil, gen, &out); err != nil {
				return "", err
			}
			login["password"] = out.Password
			shown = append(shown, "password=generated, stored")
		}
		if uris := siteURIs(existing, r.Site); uris != nil {
			login["uris"] = uris
		}
		if len(login) > 0 {
			body["login"] = login
		}
	} else if len(own) > 0 {
		body[kind] = own
	}
	if existing != nil {
		fields = mergeFields(existing.Fields, fields, r.Remove)
		if fields != nil || len(r.Remove) > 0 {
			body["fields"] = nonNil(fields)
		}
	} else if len(fields) > 0 {
		body["fields"] = fields
	}
	var out Item
	if existing == nil {
		body["type"], body["name"] = kind, r.Name
		err = c.Call(http.MethodPost, "/v1/items", nil, body, &out)
	} else {
		if len(body) == 0 {
			return "", fmt.Errorf("nothing to change: give fields, name, site, folder or generate")
		}
		err = c.Call(http.MethodPatch, "/v1/items/"+url.PathEscape(existing.ID), nil, body, &out)
	}
	if err != nil {
		return "", err
	}
	verb := "created"
	if existing != nil {
		verb = "updated"
	}
	name := out.Name
	if name == "" {
		name = r.Name
	}
	return fmt.Sprintf("%s %s %s (id %s) in folder %s; %s", verb, kind, name, out.ID, folderName, strings.Join(shown, ", ")), nil
}

func nonNil(f []map[string]any) []map[string]any {
	if f == nil {
		return []map[string]any{}
	}
	return f
}

// checkName refuses names that break the naming convention outright.
func checkName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("name is required")
	}
	if strings.Contains(name, "://") {
		return fmt.Errorf("name %q is an address; name the item as the site or thing is called, such as \"Amazon\"", name)
	}
	return nil
}

// folderFor resolves the folder an item belongs in, creating it when asked.
func (c *Client) folderFor(r SaveRequest, existing *Item, folders []Folder) (id, name string, err error) {
	byID := map[string]string{}
	for _, f := range folders {
		byID[f.ID] = f.Name
	}
	if r.Folder == "" {
		if existing != nil && existing.FolderID != nil && byID[*existing.FolderID] != "" {
			return "", byID[*existing.FolderID], nil
		}
		return "", "", fmt.Errorf("every item belongs in a folder: pass folder. Existing folders: %s. Pick the best fit by what the item is, or set new_folder to make one in the same style", folderNames(folders))
	}
	want := strings.TrimSpace(r.Folder)
	for _, f := range folders {
		if strings.EqualFold(f.Name, want) {
			return f.ID, f.Name, nil
		}
	}
	if !r.NewFolder {
		return "", "", fmt.Errorf("no folder named %q. Existing folders: %s. Use one, or set new_folder to create it", want, folderNames(folders))
	}
	if strings.HasPrefix(want, "/") || strings.HasSuffix(want, "/") || strings.Contains(want, "//") || len(want) > 100 {
		return "", "", fmt.Errorf("folder name %q is malformed: use names like Finance or Development/fliks-gg", want)
	}
	var made Folder
	if err := c.Call(http.MethodPost, "/v1/folders", nil, map[string]string{"name": want}, &made); err != nil {
		return "", "", err
	}
	return made.ID, made.Name, nil
}

// duplicate is an existing item r would repeat: the same type and name, or a login for the
// same site under the same username (or when no username is given).
func duplicate(items []Item, kind string, r SaveRequest) *Item {
	for i, it := range items {
		if it.Type != kind {
			continue
		}
		if strings.EqualFold(it.Name, r.Name) {
			return &items[i]
		}
		if kind != "login" || r.Site == "" || it.Login == nil {
			continue
		}
		user := ""
		if it.Login.Username != nil {
			user = *it.Login.Username
		}
		want := ""
		for _, e := range r.Entries {
			if e.Field == "username" {
				want = e.Value
			}
		}
		if !strings.EqualFold(user, want) && want != "" {
			continue
		}
		for _, u := range it.Login.URIs {
			if sameSite(u.URI, r.Site) {
				return &items[i]
			}
		}
	}
	return nil
}

func hostOf(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimPrefix(s, "www.")
}

// sameSite reports whether two addresses name one host, or one a subdomain of the other.
func sameSite(a, b string) bool {
	x, y := hostOf(a), hostOf(b)
	return x != "" && y != "" && (x == y || strings.HasSuffix(x, "."+y) || strings.HasSuffix(y, "."+x))
}

// siteURIs is the login's addresses with site added, or nil when site adds nothing.
func siteURIs(existing *Item, site string) []map[string]string {
	if site == "" {
		return nil
	}
	var out []map[string]string
	if existing != nil && existing.Login != nil {
		for _, u := range existing.Login.URIs {
			if hostOf(u.URI) == hostOf(site) {
				return nil
			}
			out = append(out, map[string]string{"uri": u.URI})
		}
	}
	if !strings.Contains(site, "://") {
		site = "https://" + site
	}
	return append(out, map[string]string{"uri": site})
}

// mergeFields is the item's custom fields after the changes: changed ones replaced by name,
// removed ones dropped, new ones added. A stored hidden value is kept by sending no value.
func mergeFields(old []Field, changes []map[string]any, remove []string) []map[string]any {
	drop := map[string]bool{}
	for _, r := range remove {
		drop[strings.TrimPrefix(r, "custom:")] = true
	}
	changed := map[string]bool{}
	for _, c := range changes {
		changed[c["name"].(string)] = true
	}
	var out []map[string]any
	for _, f := range old {
		if drop[f.Name] || changed[f.Name] {
			continue
		}
		switch f.Type {
		case "hidden":
			out = append(out, map[string]any{"name": f.Name, "type": "hidden"})
		case "linked":
			out = append(out, map[string]any{"name": f.Name, "type": "linked", "linkedTo": f.LinkedTo})
		default:
			out = append(out, map[string]any{"name": f.Name, "type": f.Type, "value": f.Value})
		}
	}
	if len(out) == 0 && len(changes) == 0 && len(old) == 0 {
		return nil
	}
	return append(out, changes...)
}

// Trash moves the item named by ref to Chaavi's trash, where the vault's clients can restore it.
func (c *Client) Trash(ref string) (string, error) {
	it, err := c.Resolve(ref, "")
	if err != nil {
		return "", err
	}
	if err := c.Call(http.MethodDelete, "/v1/items/"+url.PathEscape(it.ID), nil, nil, nil); err != nil {
		return "", err
	}
	return fmt.Sprintf("moved %s (%s, id %s) to the trash; restore it from a Chaavi client", it.Name, it.Type, it.ID), nil
}
