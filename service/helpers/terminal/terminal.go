// Package terminal is the terminal helper's kit: its charter (charter.md and Ankur's
// doctrine in doctrine/), its tools, and its shell, a Nas tmux session reached through
// Nas's own terminal and file API like any other client.
package terminal

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dadi-os/nas/service/helpers"
	"github.com/dadi-os/nas/service/helpers/vault"
	"github.com/dadi-os/nas/service/web"
)

//go:embed charter.md doctrine/*.md
var charterFiles embed.FS

const (
	// outputTailBytes is how much of a command's output a result shows; the rest is in its log.
	outputTailBytes = 16_000
	// defaultTimeout and maxTimeout bound a foreground command, in seconds.
	defaultTimeout = 120
	maxTimeout     = 3600
	// touchedMax is how many touched files the state of the work lists.
	touchedMax = 20
)

// Tabs shows a helper's shell as a tab of its agent's workspace. *web.Manager is one.
type Tabs interface {
	// OpenAgentTerminal makes, or returns, tab id for session terminal of agent and returns the id.
	OpenAgentTerminal(agent, id, title, terminal string) (string, error)
	// CloseAgentTerminal removes tab id; one already gone is not an error.
	CloseAgentTerminal(id string) error
}

// tabTitleRunes is how much of a task's purpose titles its tab.
const tabTitleRunes = 60

// Kit is the terminal helper kind. nas is Nas's own API base URL, chaavi Chaavi's. tabs is nil when
// the browser tree is unavailable, and a task then has no tab.
type Kit struct {
	tabs    Tabs
	nas     string
	chaavi  string
	vault   *vault.Client
	home    string
	cache   string
	charter string
	http    *http.Client
}

// New builds the terminal kit, reading its charter and doctrine. home is the owner's home, where
// shells start; cache is the helpers' own folder for the files they make.
func New(nasURL, chaaviURL, home, cache string, tabs Tabs) (*Kit, error) {
	charter, err := charterFiles.ReadFile("charter.md")
	if err != nil {
		return nil, err
	}
	parts := []string{string(charter)}
	names, err := fs.Glob(charterFiles, "doctrine/*.md")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, name := range names {
		text, err := charterFiles.ReadFile(name)
		if err != nil {
			return nil, err
		}
		parts = append(parts, string(text))
	}
	return &Kit{tabs: tabs, nas: nasURL, chaavi: chaaviURL, vault: vault.New(chaaviURL), home: home, cache: cache, charter: strings.Join(parts, "\n\n"), http: &http.Client{Timeout: (maxTimeout + 30) * time.Second}}, nil
}

// Kind is helpers.TerminalKind.
func (k *Kit) Kind() string { return helpers.TerminalKind }

// Charter is charter.md followed by the doctrine files.
func (k *Kit) Charter() string { return k.charter }

// Expired reports whether t's shell has been idle an agent tab's lifetime, one hour: a terminal
// task's shell, like an agent tab, closes an hour after the last action on it by its helper or its
// agent.
func (k *Kit) Expired(_ *helpers.Task, idle time.Duration) bool { return idle > web.AgentTabLifetime }

// Drive does nothing: the shell's tab reads the task's loop through the runner's Holder.
func (k *Kit) Drive(*helpers.Task, *helpers.Driving) {}

// TakeHosts is nil: a shell navigates no pages.
func (k *Kit) TakeHosts(*helpers.Task) []string { return nil }

// Address is "": a shell shows no page.
func (k *Kit) Address(*helpers.Task) string { return "" }

// call sends a JSON request to url and decodes a 2xx answer into out (when non-nil). Any
// other answer is an error carrying the service's message.
func (k *Kit) call(method, url string, body, out any, opts ...func(*http.Request)) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for _, opt := range opts {
		opt(req)
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var failed struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &failed) == nil && failed.Error.Type != "" {
			return fmt.Errorf("%s: %s", failed.Error.Type, failed.Error.Message)
		}
		return fmt.Errorf("%s %s: %d %s", method, url, resp.StatusCode, bytes.TrimSpace(raw))
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// Wake opens a shell for t in where's directory, else its own (the owner's home when it has none),
// closing the shell it had before sleep or a Nas restart if it still runs.
func (k *Kit) Wake(t *helpers.Task, where helpers.Where) error {
	if t.Resource != "" {
		if err := k.Sleep(t); err != nil {
			return err
		}
	}
	var created struct {
		ID  string `json:"id"`
		Cwd string `json:"cwd"`
	}
	body := map[string]string{}
	if where.Cwd != "" {
		body["cwd"] = where.Cwd
	} else if t.Cwd != "" {
		body["cwd"] = t.Cwd
	}
	if err := k.call(http.MethodPost, k.nas+"/terminals", body, &created); err != nil {
		return err
	}
	t.Resource = created.ID
	t.Cwd = created.Cwd
	if k.tabs == nil {
		return nil
	}
	title, _, _ := strings.Cut(strings.TrimSpace(t.Purpose), "\n")
	if r := []rune(title); len(r) > tabTitleRunes {
		title = string(r[:tabTitleRunes]) + "…"
	}
	tab, err := k.tabs.OpenAgentTerminal(t.Owner, "t-"+t.ID, title, created.ID)
	if err != nil {
		if killErr := k.call(http.MethodDelete, k.nas+"/terminals/"+created.ID, nil, nil); killErr != nil {
			err = errors.Join(err, killErr)
		}
		t.Resource = ""
		return err
	}
	t.Tab = tab
	return nil
}

// Sleep closes t's shell and its tab; its files and history stay.
func (k *Kit) Sleep(t *helpers.Task) error {
	if err := k.call(http.MethodDelete, k.nas+"/terminals/"+t.Resource, nil, nil); err != nil {
		return err
	}
	return k.closeTab(t)
}

// closeTab removes t's tab.
func (k *Kit) closeTab(t *helpers.Task) error {
	if k.tabs == nil {
		return nil
	}
	if err := k.tabs.CloseAgentTerminal("t-" + t.ID); err != nil {
		return err
	}
	t.Tab = ""
	return nil
}

// Close kills t's shell and every process under it, background jobs included, and removes its
// tab. A task whose shell is gone has nothing to kill.
func (k *Kit) Close(t *helpers.Task) error {
	if t.Resource == "" {
		return nil
	}
	if err := k.call(http.MethodDelete, k.nas+"/terminals/"+t.Resource+"?tree=true", nil, nil); err != nil {
		return err
	}
	return k.closeTab(t)
}

// Interrupt cancels the command t's shell runs and leaves the shell alive. A task with no shell has
// nothing to cancel.
func (k *Kit) Interrupt(t *helpers.Task) error {
	if t.Resource == "" {
		return nil
	}
	return k.call(http.MethodPost, k.nas+"/terminals/"+t.Resource+"/interrupt", nil, nil)
}

// State is the shell's directory, its running background jobs, and the files touched.
func (k *Kit) State(t *helpers.Task) string {
	lines := []string{"Working directory: " + t.Cwd}
	notes := t.Notes()
	var jobs []string
	for key, value := range notes {
		if strings.HasPrefix(key, "job:") {
			jobs = append(jobs, strings.TrimPrefix(key, "job:")+" ("+value+")")
		}
	}
	sort.Strings(jobs)
	if len(jobs) > 0 {
		lines = append(lines, "Background jobs: "+strings.Join(jobs, ", "))
	}
	if touched := notes["touched"]; touched != "" {
		lines = append(lines, "Files touched: "+touched)
	}
	return strings.Join(lines, "\n")
}

// touch records path among t's touched files, newest last.
// by attributes a Nas file write to the helper task that makes it (X-Dadi-By).
func by(t *helpers.Task) func(*http.Request) {
	return func(req *http.Request) { req.Header.Set("X-Dadi-By", "helper:"+t.ID) }
}

func touch(t *helpers.Task, path string) {
	var files []string
	for _, f := range strings.Split(t.Notes()["touched"], ", ") {
		if f != "" && f != path {
			files = append(files, f)
		}
	}
	files = append(files, path)
	if len(files) > touchedMax {
		files = files[len(files)-touchedMax:]
	}
	t.Note("touched", strings.Join(files, ", "))
}

// shellQuote quotes s as one POSIX shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type execResult struct {
	ExitCode   *int   `json:"exit_code"`
	Output     string `json:"output"`
	TimedOut   bool   `json:"timed_out"`
	Killed     bool   `json:"killed"`
	ShellEnded bool   `json:"shell_ended"`
}

// exec runs command in t's shell.
func (k *Kit) exec(t *helpers.Task, command string, timeout int) (execResult, error) {
	var out execResult
	err := k.call(http.MethodPost, k.nas+"/terminals/"+t.Resource+"/exec", map[string]any{
		"command": command, "timeout_seconds": timeout, "max_bytes": outputTailBytes,
	}, &out)
	return out, err
}

// Tools are run, job, read, search, edit, write and secret.
func (k *Kit) Tools() []helpers.ToolSpec {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	obj := func(required []string, props map[string]any) map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false, "required": required, "properties": props}
	}
	return []helpers.ToolSpec{
		{Name: "run", Description: "Run a shell command as dadi, in cwd (default the shell's directory). Each runs in a fresh subshell, so cd and export do not carry over. Returns the exit code and the last 16000 bytes of output, with the full output's log path. A command still running at its timeout is killed with its process group; background true starts a long command (a dev server, a long build) and returns a job handle at once.", InputSchema: obj([]string{"command"}, map[string]any{
			"command": str("The shell command"), "cwd": str("Absolute directory to run in"),
			"timeout":    map[string]any{"type": "integer", "description": "Seconds to wait (default 120, max 3600)"},
			"background": map[string]any{"type": "boolean", "description": "Start it in the background and return a handle"},
		})},
		{Name: "job", Description: "Follow a background job: read returns whether it is still running and the end of its output; stop ends it.", InputSchema: obj([]string{"handle"}, map[string]any{
			"handle": str("The handle run returned"), "stop": map[string]any{"type": "boolean", "description": "Stop the job"},
		})},
		{Name: "read", Description: "Read a text file at an absolute path as numbered lines: range \"120-180\" for those lines (default the first 300), or pattern (a regular expression) for just the matching lines with their numbers.", InputSchema: obj([]string{"path"}, map[string]any{
			"path": str("Absolute file path"), "range": str("Lines as start-end, such as 120-180"), "pattern": str("Regular expression to match lines"),
		})},
		{Name: "search", Description: "Search file contents with a regular expression (ripgrep) under path (default the shell's directory), optionally only files matching glob. Returns matching lines with numbers, grouped by file, clipped.", InputSchema: obj([]string{"pattern"}, map[string]any{
			"pattern": str("Regular expression"), "path": str("Absolute directory to search"), "glob": str("File name glob, such as **/*.go"),
		})},
		{Name: "edit", Description: "Replace exactly one occurrence of old with new in a file. Fails with the match count when old matches no place or several, changing nothing.", InputSchema: obj([]string{"path", "old", "new"}, map[string]any{
			"path": str("Absolute file path"), "old": str("Exact text to replace"), "new": str("Replacement text"),
		})},
		{Name: "write", Description: "Write a whole file (for new files), creating parent directories. Writes into the OS and Dadi's system folders are refused.", InputSchema: obj([]string{"path", "content"}, map[string]any{
			"path": str("Absolute file path"), "content": str("The file's full content"),
		})},
		{Name: "secret", Description: "Run a command with Chaavi values in environment variables, without any of them ever being shown; they are scrubbed from the output. Each value is a Secure Note (name) or one field of any Chaavi item (item and field): a login's username, password (the default) or totp (the current code), a card's number or code, a passport's, license's, identity's or bank account's fields, notes, or custom:<name>. Give one with name or item, field and env, or several in secrets.", InputSchema: obj([]string{"command"}, map[string]any{
			"name": str("A Secure Note's name, such as \"Stripe API key\""), "item": str("A Chaavi item's name or id"), "field": str("Which field of the item; a login's password when omitted"),
			"env": str("Environment variable to put it in"), "command": str("The shell command"),
			"secrets": map[string]any{"type": "array", "description": "Several values at once", "items": obj([]string{"env"}, map[string]any{
				"name": str("A Secure Note's name"), "item": str("A Chaavi item's name or id"), "field": str("Which field of the item"), "env": str("Environment variable"),
			})},
		})},
		{Name: "vault_find", Description: "List the Chaavi folders and items: name, id, folder (or NO FOLDER), a login's username and sites, non-secret values of a card, identity, passport, license or bank account, and the names of their secret fields, which are never shown. query matches names and text, site a login's address, kind an item type (login, card, identity, passport, driversLicense, bankAccount, sshKey, note).", InputSchema: obj(nil, map[string]any{
			"query": str("Text in the item's name or public values"), "site": str("A login's site"), "kind": str("An item type"),
		})},
		{Name: "vault_save", Description: "Create or update one Chaavi item of any type, filed in a folder, in one call: logins, cards, identities and addresses, passports, driver's licenses, bank accounts, SSH keys, secure notes, custom fields. Without item it creates (kind and name required) after refusing a duplicate (same name, or a login for that site and username: update that one instead). With item (name or id) it edits: changed fields, rename, move to folder, rotate a password, add a site, remove custom fields. A secret field (password, totp, number, code, ssn, passportNumber, licenseNumber, accountNumber, pin, iban, privateKey, notes, hidden custom) takes its value from a file or a command's output (a path, or a command such as grep, printenv or a script that prints just the value), never as text; plain fields (username, names, address lines, brand, expMonth, ...) may be given as value. generate has Chaavi make the login's password. Every item needs a folder: pass the existing folder that fits what it is (vault_find lists them), or new_folder to create one named in the same style. Values are never shown; the result says stored. A command's injected secrets exist briefly in the terminal pane's memory and scrollback for that session, never in a file or the shell history.", InputSchema: obj(nil, map[string]any{
			"item": str("Existing item's name or id to update; omit to create"), "kind": str("login, card, identity, passport, driversLicense, bankAccount, sshKey or note"),
			"name":   str("Name of the new item (or the new name), by the vault's convention: the site or thing as it is called, such as \"Amazon\", \"Capital One Quicksilver\"; \"Name (account)\" when a site has several"),
			"folder": str("Folder to file in or move to, such as Finance or Development/fliks-gg"), "new_folder": map[string]any{"type": "boolean", "description": "Create folder when it does not exist"},
			"site": str("A login's address, such as https://amazon.com"), "generate": map[string]any{"type": "boolean", "description": "Have Chaavi make the login's password"}, "length": map[string]any{"type": "integer"},
			"fields": map[string]any{"type": "array", "description": "Fields to store", "items": obj([]string{"field"}, map[string]any{
				"field": str("username, password, totp, number, code, address1, passportNumber, ..., notes or custom:<name>"), "type": str("A custom field's text or hidden (hidden when read from a file or command)"), "value": str("A plain value; never for a secret"), "file": str("Absolute path of a file holding just the value"), "command": str("Shell command that prints just the value on stdout; its stderr is discarded"),
				"secrets": map[string]any{"type": "array", "description": "Chaavi values put in this command's environment only, as for secret (name or item and field, and env), such as an API token for a script", "items": obj([]string{"env"}, map[string]any{"name": str("A Secure Note's name"), "item": str("A Chaavi item's name or id"), "field": str("Which field of the item"), "env": str("Environment variable")})},
			})},
			"remove": map[string]any{"type": "array", "items": str("custom:<name> to delete"), "description": "Custom fields to delete"},
		})},
		{Name: "vault_trash", Description: "Move a Chaavi item (name or id) to the trash, where a Chaavi client can restore it, such as a duplicate or a closed account.", InputSchema: obj([]string{"item"}, map[string]any{"item": str("The item's name or id")})},
	}
}

// Call runs one tool on t; no tool takes a picture.
func (k *Kit) Call(_ context.Context, t *helpers.Task, name string, input json.RawMessage) (string, *helpers.Image, error) {
	out, err := k.dispatch(t, name, input)
	return out, nil, err
}

// dispatch runs the named tool.
func (k *Kit) dispatch(t *helpers.Task, name string, input json.RawMessage) (string, error) {
	var in struct {
		Command    string       `json:"command"`
		Cwd        string       `json:"cwd"`
		Timeout    int          `json:"timeout"`
		Background bool         `json:"background"`
		Handle     string       `json:"handle"`
		Stop       bool         `json:"stop"`
		Path       string       `json:"path"`
		Range      string       `json:"range"`
		Pattern    string       `json:"pattern"`
		Glob       string       `json:"glob"`
		Old        string       `json:"old"`
		New        string       `json:"new"`
		Content    string       `json:"content"`
		Name       string       `json:"name"`
		Env        string       `json:"env"`
		Item       string       `json:"item"`
		Field      string       `json:"field"`
		Secrets    []secretSpec `json:"secrets"`
		Query      string       `json:"query"`
		Kind       string       `json:"kind"`
		Site       string       `json:"site"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "", fmt.Errorf("invalid input: %w", err)
	}
	switch name {
	case "run":
		return k.run(t, in.Command, in.Cwd, in.Timeout, in.Background)
	case "job":
		return k.job(t, in.Handle, in.Stop)
	case "read":
		return k.read(in.Path, in.Range, in.Pattern)
	case "search":
		return k.search(t, in.Pattern, in.Path, in.Glob)
	case "edit":
		if err := k.call(http.MethodPost, k.nas+"/fs/edit", map[string]string{"path": in.Path, "old_string": in.Old, "new_string": in.New}, nil, by(t)); err != nil {
			return "", err
		}
		touch(t, in.Path)
		return "edited " + in.Path, nil
	case "write":
		var out struct {
			Bytes int `json:"bytes"`
		}
		if err := k.call(http.MethodPost, k.nas+"/fs/write", map[string]string{"path": in.Path, "content": in.Content}, &out, by(t)); err != nil {
			return "", err
		}
		touch(t, in.Path)
		return fmt.Sprintf("wrote %d bytes to %s", out.Bytes, in.Path), nil
	case "secret":
		specs := in.Secrets
		if in.Env != "" || in.Name != "" || in.Item != "" {
			specs = append(specs, secretSpec{Name: in.Name, Item: in.Item, Field: in.Field, Env: in.Env})
		}
		return k.secret(t, specs, in.Command)
	case "vault_find":
		return k.vaultFind(t, in.Query, in.Site, in.Kind)
	case "vault_save":
		return k.vaultSave(t, input)
	case "vault_trash":
		return k.vaultTrash(t, in.Item)
	default:
		return "", fmt.Errorf("unknown tool %s", name)
	}
}

// run runs command in the foreground, keeping its full output in a log, or starts it in the
// background and records its handle.
func (k *Kit) run(t *helpers.Task, command, cwd string, timeout int, background bool) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", fmt.Errorf("command is required")
	}
	if timeout == 0 {
		timeout = defaultTimeout
	}
	if timeout < 1 || timeout > maxTimeout {
		return "", fmt.Errorf("timeout must be 1 to %d seconds", maxTimeout)
	}
	dir := filepath.Join(k.cache, t.ID)
	log := filepath.Join(dir, strconv.FormatInt(time.Now().UnixNano(), 10)+".log")
	prefix := "mkdir -p " + shellQuote(dir) + " && "
	if cwd != "" {
		prefix += "cd " + shellQuote(cwd) + " && "
	}
	if background {
		res, err := k.exec(t, prefix+"nohup bash -c "+shellQuote(command)+" > "+shellQuote(log)+" 2>&1 & echo $!", 30)
		if err != nil {
			return "", err
		}
		handle := strings.TrimSpace(res.Output)
		t.Note("job:"+handle, log)
		return fmt.Sprintf("started in the background: handle %s, output in %s", handle, log), nil
	}
	res, err := k.exec(t, prefix+"{ "+command+"\n} > "+shellQuote(log)+" 2>&1; s=$?; tail -c "+strconv.Itoa(outputTailBytes)+" "+shellQuote(log)+"; exit $s", timeout)
	if err != nil {
		return "", err
	}
	if res.ShellEnded {
		if err := k.Wake(t, helpers.Where{}); err != nil {
			return "", fmt.Errorf("shell unresponsive after the command was killed, and a new shell could not start: %w", err)
		}
		for key := range t.Notes() {
			if strings.HasPrefix(key, "job:") {
				t.Note(key, "")
			}
		}
		return fmt.Sprintf("shell unresponsive: no completion within %ds, the command was killed and the shell did not answer, so it was ended with every process under it (background jobs included) and a new shell started in %s. Output so far in %s:\n%s", timeout, t.Cwd, log, res.Output), nil
	}
	if res.TimedOut {
		return fmt.Sprintf("killed: no completion within %ds, so the command's process group was killed (use background true for work that runs longer). Output so far in %s:\n%s", timeout, log, res.Output), nil
	}
	return fmt.Sprintf("exit %d (full output: %s)\n%s", *res.ExitCode, log, res.Output), nil
}

// job reports on or stops a background job.
func (k *Kit) job(t *helpers.Task, handle string, stop bool) (string, error) {
	log, ok := t.Notes()["job:"+handle]
	if !ok {
		return "", fmt.Errorf("no background job %q", handle)
	}
	if stop {
		if _, err := k.exec(t, "kill "+shellQuote(handle), 10); err != nil {
			return "", err
		}
		t.Note("job:"+handle, "")
		return "stopped job " + handle, nil
	}
	res, err := k.exec(t, "if kill -0 "+shellQuote(handle)+" 2>/dev/null; then echo running; else echo finished; fi; tail -c "+strconv.Itoa(outputTailBytes)+" "+shellQuote(log), 10)
	if err != nil {
		return "", err
	}
	return res.Output, nil
}

// read reads a range of a file, or its lines matching pattern.
func (k *Kit) read(path, lines, pattern string) (string, error) {
	if pattern != "" {
		return k.grep(pattern, filepath.Dir(path), filepath.Base(path))
	}
	body := map[string]any{"path": path, "limit": 300}
	if lines != "" {
		start, end, ok := strings.Cut(lines, "-")
		from, err1 := strconv.Atoi(strings.TrimSpace(start))
		to, err2 := strconv.Atoi(strings.TrimSpace(end))
		if !ok || err1 != nil || err2 != nil || from < 1 || to < from {
			return "", fmt.Errorf("range must be start-end, such as 120-180")
		}
		body["offset"] = from
		body["limit"] = to - from + 1
	}
	var out struct {
		Content    string `json:"content"`
		TotalLines int    `json:"total_lines"`
		Truncated  bool   `json:"truncated"`
	}
	if err := k.call(http.MethodPost, k.nas+"/fs/read", body, &out); err != nil {
		return "", err
	}
	if out.Truncated {
		return fmt.Sprintf("%s\n(%d lines in all; read more with range)", strings.TrimRight(out.Content, "\n"), out.TotalLines), nil
	}
	return out.Content, nil
}

// search greps under path (default t's directory).
func (k *Kit) search(t *helpers.Task, pattern, path, glob string) (string, error) {
	if path == "" {
		path = t.Cwd
	}
	return k.grep(pattern, path, glob)
}

// grep runs Nas's ripgrep and prints matches grouped by file.
func (k *Kit) grep(pattern, cwd, glob string) (string, error) {
	body := map[string]any{"pattern": pattern, "cwd": cwd, "limit": 200}
	if glob != "" {
		body["glob"] = glob
	}
	var out struct {
		Matches []struct {
			Path string `json:"path"`
			Line int    `json:"line"`
			Text string `json:"text"`
		} `json:"matches"`
		Truncated bool `json:"truncated"`
	}
	if err := k.call(http.MethodPost, k.nas+"/fs/grep", body, &out); err != nil {
		return "", err
	}
	if len(out.Matches) == 0 {
		return "No matches.", nil
	}
	var b strings.Builder
	last := ""
	for _, m := range out.Matches {
		if m.Path != last {
			last = m.Path
			b.WriteString(m.Path + "\n")
		}
		text := strings.TrimRight(m.Text, "\r\n")
		if len(text) > 300 {
			text = text[:300] + "…"
		}
		fmt.Fprintf(&b, "  %d: %s\n", m.Line, text)
	}
	if out.Truncated {
		b.WriteString("(more matches: narrow the pattern, path or glob)\n")
	}
	return b.String(), nil
}

// secretSpec names one value for a command's environment: the Secure Note called Name, or the
// field of the Chaavi item Item (a login's password by default).
type secretSpec struct {
	Name  string `json:"name"`
	Item  string `json:"item"`
	Field string `json:"field"`
	Env   string `json:"env"`
}

// value reads the secret from Chaavi.
func (k *Kit) value(sp secretSpec) (string, error) {
	if sp.Env == "" {
		return "", fmt.Errorf("env is required for each secret")
	}
	if sp.Item == "" {
		if sp.Name == "" {
			return "", fmt.Errorf("name a Secure Note (name) or an item (item and field)")
		}
		var secret struct {
			Value string `json:"value"`
		}
		if err := k.call(http.MethodPost, k.chaavi+"/v1/secrets/"+sp.Name+"/reveal", nil, &secret); err != nil {
			return "", fmt.Errorf("chaavi: %w", err)
		}
		return secret.Value, nil
	}
	item, err := k.vault.Resolve(sp.Item, "")
	if err != nil {
		return "", err
	}
	field := sp.Field
	if field == "" && item.Type == "login" {
		field = "password"
	}
	value, _, err := k.vault.Value(item, field)
	return value, err
}

// chaavi is the vault client acting as t's helper.
func (k *Kit) chaaviFor(t *helpers.Task) *vault.Client {
	id := t.Owner
	if id == "" {
		id = t.ID
	}
	return k.vault.As("terminal-helper:" + id)
}

// vaultFind lists the Chaavi folders and the items matching the query: names, ids, folders,
// non-secret values and the names of secret fields.
func (k *Kit) vaultFind(t *helpers.Task, q, site, kind string) (string, error) {
	c := k.chaaviFor(t)
	items, err := c.Items(vault.Query{Q: q, URI: site, Type: kind})
	if err != nil {
		return "", err
	}
	folders, err := c.Folders()
	if err != nil {
		return "", err
	}
	return vault.Listing(items, folders, 40), nil
}

func (k *Kit) vaultTrash(t *helpers.Task, item string) (string, error) {
	return k.chaaviFor(t).Trash(item)
}

// stopHistory makes the task's interactive shell forget its history file, so a command line
// that carries an injected secret is never written to ~/.bash_history when the shell exits. The
// exec line runs in a subshell, where an unset would not reach the shell, so the unset is typed
// into the pane itself. The line then lives only in the shell's memory and the pane scrollback.
func (k *Kit) stopHistory(t *helpers.Task) error {
	keys := k.nas + "/terminals/" + t.Resource + "/keys"
	if err := k.call(http.MethodPost, keys, map[string]any{"keys": []string{" unset HISTFILE"}, "literal": true}, nil); err != nil {
		return fmt.Errorf("could not keep the shell history off: %w", err)
	}
	return k.call(http.MethodPost, keys, map[string]any{"keys": []string{"Enter"}}, nil)
}

// saveInput is vault_save: a field's value is plain text, or read from a file or a command's
// output, which never reaches the model.
type saveInput struct {
	Item      string   `json:"item"`
	Kind      string   `json:"kind"`
	Name      string   `json:"name"`
	Folder    string   `json:"folder"`
	NewFolder bool     `json:"new_folder"`
	Site      string   `json:"site"`
	Generate  bool     `json:"generate"`
	Length    int      `json:"length"`
	Remove    []string `json:"remove"`
	Fields    []struct {
		Field   string `json:"field"`
		Type    string `json:"type"`
		Value   string `json:"value"`
		File    string `json:"file"`
		Command string `json:"command"`
		// Secrets are Chaavi values put in the command's environment only (as for secret).
		Secrets []secretSpec `json:"secrets"`
	} `json:"fields"`
}

// vaultSave stores fields into a Chaavi item; see vault.Client.Save. A sourced value is read in
// the task's shell and scrubbed from the result and any error.
func (k *Kit) vaultSave(t *helpers.Task, raw json.RawMessage) (string, error) {
	var in saveInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid input: %w", err)
	}
	var entries []vault.Entry
	var values []string
	fail := func(err error) (string, error) { return "", errors.New(vault.Scrub(err.Error(), values)) }
	for _, f := range in.Fields {
		e := vault.Entry{Field: f.Field, Value: f.Value, Type: f.Type}
		if f.File != "" || f.Command != "" {
			if f.Value != "" || (f.File != "" && f.Command != "") {
				return "", fmt.Errorf("field %s: give exactly one of value, file or command", f.Field)
			}
			if f.File != "" && len(f.Secrets) > 0 {
				return "", fmt.Errorf("field %s: secrets go with a command, not a file", f.Field)
			}
			command := f.Command
			if f.File != "" {
				command = "cat -- " + shellQuote(f.File)
			}
			// The command's stdout is the value: its stderr is discarded, so nothing else mixes in
			// or can echo a secret, and the exports live only in the command's own subshell.
			var script strings.Builder
			if len(f.Secrets) > 0 {
				if err := k.stopHistory(t); err != nil {
					return "", err
				}
				script.WriteString("unset HISTFILE; ")
			}
			for _, sp := range f.Secrets {
				v, err := k.value(sp)
				if err != nil {
					return fail(err)
				}
				values = append(values, v)
				script.WriteString("export " + sp.Env + "=" + shellQuote(v) + "; ")
			}
			script.WriteString("( eval " + shellQuote(command) + " ) 2>/dev/null")
			res, err := k.exec(t, script.String(), defaultTimeout)
			if res.Output != "" {
				values = append(values, strings.TrimSpace(res.Output))
			}
			if err != nil {
				return fail(err)
			}
			if res.ExitCode == nil || *res.ExitCode != 0 || res.TimedOut {
				return "", fmt.Errorf("the source of field %s failed; its output is not shown", f.Field)
			}
			e.Value, e.Sourced = strings.TrimSpace(res.Output), true
			if e.Value == "" {
				return "", fmt.Errorf("the source of field %s printed nothing (empty or only whitespace)", f.Field)
			}
		}
		entries = append(entries, e)
	}
	out, err := k.chaaviFor(t).Save(vault.SaveRequest{
		Item: in.Item, Kind: in.Kind, Name: in.Name, Folder: in.Folder, NewFolder: in.NewFolder,
		Site: in.Site, Entries: entries, Generate: in.Generate, Length: in.Length, Remove: in.Remove,
	})
	if err != nil {
		return fail(err)
	}
	return vault.Scrub(out, values), nil
}

// secret stages Chaavi values in files only dadi can read, loads each into its environment
// variable and deletes the files in the same command, and scrubs the values from the output.
func (k *Kit) secret(t *helpers.Task, specs []secretSpec, command string) (string, error) {
	if len(specs) == 0 || command == "" {
		return "", fmt.Errorf("a secret (name or item, and env) and command are required")
	}
	var script strings.Builder
	var values, staged []string
	for _, sp := range specs {
		value, err := k.value(sp)
		if err != nil {
			return "", err
		}
		values = append(values, value)
		file := filepath.Join("/tmp", "dadi-secret-"+t.ID+"-"+strconv.FormatInt(time.Now().UnixNano(), 10))
		if err := k.call(http.MethodPost, k.nas+"/fs/write", map[string]string{"path": file, "content": value}, nil, by(t)); err != nil {
			return "", fmt.Errorf("%w (staged secrets that may remain: %s; remove them)", err, strings.Join(staged, ", "))
		}
		staged = append(staged, file)
		script.WriteString("export " + sp.Env + "=$(cat " + shellQuote(file) + "); rm -f " + shellQuote(file) + "; ")
	}
	res, err := k.exec(t, script.String()+command, defaultTimeout)
	if err != nil {
		return "", fmt.Errorf("%w (the staged secrets %s may remain; remove them)", err, strings.Join(staged, ", "))
	}
	output := vault.Scrub(res.Output, values)
	if res.TimedOut {
		return "still running after 120s:\n" + output, nil
	}
	return fmt.Sprintf("exit %d\n%s", *res.ExitCode, output), nil
}
