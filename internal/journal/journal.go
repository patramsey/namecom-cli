// Package journal keeps a local record of the DNS changes this CLI makes, so
// that `dns undo` can put back what a change replaced and `dns history` can
// list them.
//
// Each command's changes are one JSON file, in a directory for the account,
// API and domain they were made on. A file per command needs no lock: two
// processes never record into the same one, and every write is a temporary
// file renamed into place, so a reader sees a whole entry or none.
//
// Nothing here is a credential. An entry holds the API's address, the account
// and profile names, and DNS records, which are public.
package journal

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// EnvDir overrides where the journal is kept.
const EnvDir = "NAMECOM_STATE_DIR"

// Keep is how many entries are kept per domain. Older ones are deleted when a
// new one is recorded.
const Keep = 50

// version is the entry format. One this build does not know is not read.
const version = 1

// Actions: what a change did to a record.
const (
	Create = "create"
	Update = "update"
	Delete = "delete"
)

// Statuses: what came of a change.
const (
	// Unknown is a change that may or may not have been made: the request
	// failed in a way that leaves it open, or the process stopped before it
	// could say. An entry starts out with every change in this state, so
	// one cut short is never read as made, nor as not made.
	Unknown = "unknown"
	Applied = "applied"
	Failed  = "failed"
	// NotAttempted is a change after one that failed.
	NotAttempted = "not_attempted"
)

// Undo states of a change. "" is one that has not been undone.
const (
	Undone = "undone"
	// UndoSkipped is a change an undo had to leave: the API cannot revert it.
	UndoSkipped = "skipped"
	// UndoUnknown is a change an undo was reverting when its outcome was
	// lost.
	UndoUnknown = "unknown"
)

// Record is a DNS record as a change found or left it.
type Record struct {
	ID       int    `json:"id,omitempty"`
	Type     string `json:"type"`
	Host     string `json:"host"`
	Answer   string `json:"answer"`
	TTL      int64  `json:"ttl"`
	Priority *int64 `json:"priority,omitempty"`
}

// Change is what was done to one record: Before is nil for a create, After
// for a delete.
type Change struct {
	Action string  `json:"action"`
	Status string  `json:"status"`
	Before *Record `json:"before,omitempty"`
	After  *Record `json:"after,omitempty"`
	Undo   string  `json:"undo,omitempty"`
}

// Open reports whether the change may be in the zone and has not been undone.
func (c Change) Open() bool {
	return (c.Status == Applied || c.Status == Unknown) && (c.Undo == "" || c.Undo == UndoUnknown)
}

// Scope is whose zone a change was made in. A change is only ever listed, or
// undone, for the scope it was recorded under.
type Scope struct {
	// Endpoint is the API's base URL, in the form Endpoint returns.
	Endpoint string `json:"endpoint"`
	// Account is the API username.
	Account string `json:"account"`
	Domain  string `json:"domain"`
}

// Entry is one command's changes to one domain.
type Entry struct {
	Version int       `json:"version"`
	ID      string    `json:"id"`
	Time    time.Time `json:"time"`
	Scope
	// Profile is the config profile used, for display.
	Profile string `json:"profile,omitempty"`
	// Command is the command's name, "dns update", never its arguments.
	Command string `json:"command"`
	// Undoes is the ID of the entry this one, a `dns undo`, reverts.
	Undoes  string   `json:"undoes,omitempty"`
	Changes []Change `json:"changes"`
}

// Open reports whether e is a change `dns undo` could still revert. An undo
// is not one: undoing twice steps back through the history, not forward again.
func (e *Entry) Open() bool {
	return e.Undoes == "" && slices.ContainsFunc(e.Changes, Change.Open)
}

// Endpoint is a base URL as Scope holds it: without any user info, query or
// fragment, which could carry a secret, and with the case and trailing slash
// that do not matter taken out.
func Endpoint(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimSuffix(u.EscapedPath(), "/")
}

// now is time.Now, replaceable in tests.
var now = time.Now

// StateDir is the directory the CLI keeps its state in: NAMECOM_STATE_DIR,
// else the platform's place for per-user state.
func StateDir() (string, error) {
	if dir := os.Getenv(EnvDir); dir != "" {
		return filepath.Abs(dir)
	}
	// A test that forgot to set the variable must not write to the
	// developer's own history, nor undo from it.
	if testing.Testing() {
		return "", fmt.Errorf("%s must be set to a temporary directory in tests", EnvDir)
	}
	return defaultStateDir(runtime.GOOS, os.Getenv, os.UserHomeDir)
}

func defaultStateDir(goos string, getenv func(string) string, home func() (string, error)) (string, error) {
	base, sub := "", ""
	switch goos {
	case "windows":
		dir := getenv("LocalAppData")
		if dir == "" {
			return "", errors.New("%LocalAppData% is not set")
		}
		base = dir
	case "darwin", "ios":
		sub = filepath.Join("Library", "Application Support")
	default:
		// The XDG specification says to ignore a relative path.
		if dir := getenv("XDG_STATE_HOME"); filepath.IsAbs(dir) {
			base = dir
		}
		sub = filepath.Join(".local", "state")
	}
	if base == "" {
		h, err := home()
		if err != nil {
			return "", err
		}
		base = filepath.Join(h, sub)
	}
	return filepath.Join(base, "namecom"), nil
}

// root is the journal's own directory. Everything below it is only as
// trustworthy as it is — an entry says what records `dns undo` puts back — so
// it must be a real directory of this user's that no one else can write.
// create makes it when it is missing; otherwise that is fs.ErrNotExist.
func root(create bool) (string, error) {
	state, err := StateDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(state, "journal")
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	return dir, checkPrivate(dir, info)
}

// dirFor is the directory holding s's entries below root. The endpoint and
// account are hashed, so nothing in them becomes a path; the domain is kept
// readable.
func dirFor(root string, s Scope) string {
	sum := sha256.Sum256([]byte(s.Endpoint + "\x00" + s.Account))
	return filepath.Join(root, hex.EncodeToString(sum[:8]), domainDir(s.Domain))
}

// domainDir is domain as a directory name. Anything but a lower-case letter,
// digit, hyphen or dot is written %XX, so no name can hold a separator; the
// prefix keeps ".." out, and "nul.org" from being a Windows device.
func domainDir(domain string) string {
	var b strings.Builder
	b.WriteString("d_")
	d := strings.ToLower(domain)
	for i := range len(d) {
		c := d[i]
		// Windows drops a trailing dot, which would merge two names.
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' && i < len(d)-1 {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

const (
	entryExt = ".json"
	tmpExt   = ".tmp"
	// idTime sorts as text in time order.
	idTime = "20060102T150405.000000000Z"
)

// Add records e as a new entry, filling in its Version, ID and Time, and
// deletes the domain's oldest entries past Keep.
func Add(e *Entry) error {
	r, err := root(true)
	if err != nil {
		return err
	}
	dir := dirFor(r, e.Scope)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	names, err := entryNames(dir)
	if err != nil {
		return err
	}
	// Entries are ordered by name, so one made within the clock's tick of the
	// last, or after the clock was set back, still sorts after it.
	t := now().UTC()
	if len(names) > 0 {
		if last, err := time.Parse(idTime, names[len(names)-1][:len(idTime)]); err == nil && !t.After(last) {
			t = last.Add(time.Nanosecond)
		}
	}
	var random [4]byte
	_, _ = rand.Read(random[:]) // never fails
	e.Version, e.Time = version, t
	e.ID = t.Format(idTime) + "-" + hex.EncodeToString(random[:])
	if err := write(dir, e); err != nil {
		return err
	}
	prune(dir, append(names, e.ID+entryExt))
	return nil
}

// Save writes e, which Add or List returned, over what was recorded before.
func Save(e *Entry) error {
	r, err := root(true)
	if err != nil {
		return err
	}
	if !validID(e.ID) {
		return fmt.Errorf("invalid journal entry ID %q", e.ID)
	}
	dir := dirFor(r, e.Scope)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return write(dir, e)
}

// write puts e in dir atomically. CreateTemp makes the file 0600.
func write(dir string, e *Entry) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "*"+tmpExt)
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, e.ID+entryExt))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// List returns s's entries, newest first, and how many files could not be
// read as one. No journal yet is an empty list.
func List(s Scope) (entries []*Entry, unreadable int, err error) {
	r, err := root(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	dir := dirFor(r, s)
	names, err := entryNames(dir)
	if err != nil {
		return nil, 0, err
	}
	for _, name := range slices.Backward(names) {
		data, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // G304: a name read from the journal's own directory
		if errors.Is(err, fs.ErrNotExist) {
			continue // pruned by another process since the directory was read
		}
		e := &Entry{}
		if err != nil || json.Unmarshal(data, e) != nil || !e.valid(s, strings.TrimSuffix(name, entryExt)) {
			unreadable++
			continue
		}
		entries = append(entries, e)
	}
	return entries, unreadable, nil
}

// valid reports whether e is an entry this build understands, of scope s and
// recorded as id, with the records each change must have.
func (e *Entry) valid(s Scope, id string) bool {
	if e.Version != version || e.Scope != s || e.ID != id {
		return false
	}
	for _, c := range e.Changes {
		before, after := c.Before != nil, c.After != nil
		switch c.Action {
		case Create:
			before = true
		case Delete:
			after = true
		case Update:
		default:
			return false
		}
		if !before || !after {
			return false
		}
	}
	return true
}

// OtherScopes returns the scopes other than s with entries for s.Domain, so
// that "nothing to undo" can say where there is something.
func OtherScopes(s Scope) []Scope {
	r, err := root(false)
	if err != nil {
		return nil
	}
	dirs, err := os.ReadDir(r)
	if err != nil {
		return nil
	}
	var out []Scope
	for _, d := range dirs {
		dir := filepath.Join(r, d.Name(), domainDir(s.Domain))
		names, err := entryNames(dir)
		if err != nil || len(names) == 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, names[len(names)-1])) //nolint:gosec // G304: a name read from the journal's own directory
		e := &Entry{}
		if err != nil || json.Unmarshal(data, e) != nil || e.Scope == s || e.Domain != s.Domain {
			continue
		}
		out = append(out, e.Scope)
	}
	return out
}

func validID(id string) bool {
	if len(id) != len(idTime)+1+8 || id[len(idTime)] != '-' {
		return false
	}
	if _, err := time.Parse(idTime, id[:len(idTime)]); err != nil {
		return false
	}
	_, err := hex.DecodeString(id[len(idTime)+1:])
	return err == nil
}

// entryNames returns the names of dir's entries, oldest first; none when dir
// does not exist.
func entryNames(dir string) ([]string, error) {
	files, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, f := range files {
		if id, ok := strings.CutSuffix(f.Name(), entryExt); ok && f.Type().IsRegular() && validID(id) {
			names = append(names, f.Name())
		}
	}
	return names, nil // ReadDir sorts by name, and so by time
}

// prune deletes all but the last Keep of names, and temporary files a killed
// process left. Failing to is not worth reporting: the next change tries again.
func prune(dir string, names []string) {
	for len(names) > Keep {
		_ = os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), tmpExt) {
			continue
		}
		if info, err := f.Info(); err == nil && now().Sub(info.ModTime()) > time.Hour {
			_ = os.Remove(filepath.Join(dir, f.Name()))
		}
	}
}
