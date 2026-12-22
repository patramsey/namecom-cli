package dns

import (
	"errors"
	"fmt"
	"net/http"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/config"
	"github.com/patramsey/namecom-cli/internal/journal"
	"github.com/spf13/cobra"
)

// recording is one command's entry in the journal `dns undo` reads: written
// before the first change is sent, and again with what came of each.
//
// Nothing it does can stop the DNS change. The first failure to write is a
// warning, and the rest of the recording is dropped.
type recording struct {
	cmd     *cobra.Command
	entry   *journal.Entry
	started bool
	off     bool
	// next is the change whose outcome is reported next: changes are sent
	// one at a time, in the entry's order.
	next int
	// undoable is set by finish when `dns undo` has something to revert.
	undoable bool
}

// newRecording is a recording of changes to domain by command ("dns
// update"). Nothing is written until start.
func newRecording(cmd *cobra.Command, domain, command string, changes ...journal.Change) *recording {
	for i := range changes {
		changes[i].Status = journal.Unknown
	}
	r := &recording{cmd: cmd, entry: &journal.Entry{Command: command, Changes: changes}}
	id, err := journalIdentity(cmd, domain)
	if err != nil {
		r.fail(err)
		return r
	}
	r.entry.Scope, r.entry.Profile = id.scope, id.profile
	return r
}

// start writes the entry, every change's outcome unknown. It is called after
// the confirmation, right before the first request, so a dry run and a
// declined prompt leave nothing. Calling it again does nothing.
func (r *recording) start() {
	if r.started {
		return
	}
	r.started = true
	if !r.off && len(r.entry.Changes) > 0 {
		r.fail(journal.Add(r.entry))
	}
}

// applied notes that the next change was made. stored is the record the API
// answered with, nil for a delete: what it stored can differ from what it was
// sent, and an undo compares the zone with what was stored.
func (r *recording) applied(stored *coreapigo.Record) {
	if r.next >= len(r.entry.Changes) {
		return
	}
	c := &r.entry.Changes[r.next]
	c.Status = journal.Applied
	if c.After != nil {
		*c.After = storedRecord(stored, *c.After)
	}
	r.next++
}

// finish writes the outcomes: err is the failure of the change after the last
// applied one, or nil.
func (r *recording) finish(err error) {
	if !r.started || r.off {
		return
	}
	if err != nil && r.next < len(r.entry.Changes) {
		rest := r.entry.Changes[r.next:]
		if failedForSure(cmdutil.APIClient(r.cmd), rest[0].Action, err) {
			rest[0].Status = journal.Failed
		}
		for i := range rest[1:] {
			rest[1+i].Status = journal.NotAttempted
		}
	}
	r.fail(journal.Save(r.entry))
	r.undoable = !r.off && r.entry.Open()
}

func (r *recording) fail(err error) {
	if err == nil || r.off {
		return
	}
	r.off = true
	cmdutil.Out(r.cmd).Warn(fmt.Sprintf("could not record this change, so 'dns undo' cannot revert it: %v", err))
}

// hintUndo says, after a write that succeeded, that it can be undone.
func (r *recording) hintUndo() {
	if !r.undoable {
		return
	}
	cmdutil.Out(r.cmd).Hint(fmt.Sprintf("Run 'namecom dns undo %s' to undo this", r.entry.Domain))
}

// failedForSure reports whether err, from the request that made a change of
// this action, means the change was certainly not made. Anything else is
// recorded as unknown, which an undo settles by looking at the zone.
//
// A 4xx is a refusal, with one exception: the client retries a DELETE or PUT
// after a 5xx, so a 404 can be the answer to a retry of one that worked.
func failedForSure(client *api.Client, action string, err error) bool {
	if apiErr, ok := errors.AsType[*api.APIError](err); ok {
		switch apiErr.StatusCode {
		case http.StatusRequestTimeout:
			return false
		case http.StatusNotFound:
			return action == journal.Create
		}
		return apiErr.StatusCode >= 400 && apiErr.StatusCode < 500
	}
	if _, ok := errors.AsType[*api.NetworkError](api.NormalizeError(err)); ok {
		// The client knows whether the request may have left this machine.
		_, unknown := errors.AsType[*api.OutcomeUnknownError](client.OutcomeUnknown(err))
		return !unknown
	}
	return false
}

// identity is whose zone a command works on, as the journal scopes it.
type identity struct {
	scope   journal.Scope
	profile string
}

// journalIdentity is the account and API that cmd's requests to domain go
// to. It never resolves the token: `dns history` runs without one.
func journalIdentity(cmd *cobra.Command, domain string) (identity, error) {
	f, _ := cmd.Context().Value(cmdutil.KeyConfig).(*config.File)
	return identityFor(cmd, f, cmdutil.APIClient(cmd).BaseURL(), domain)
}

// identityFor is journalIdentity with the config file f, for requests to the
// base URL base, or, when that is "", to the one the flags, the environment
// and f select.
func identityFor(cmd *cobra.Command, f *config.File, base, domain string) (identity, error) {
	creds, err := config.Identity(f, cmdutil.Overrides(cmd))
	if err != nil {
		return identity{}, err
	}
	if base == "" {
		base = creds.BaseURL
	}
	if base == "" {
		base = api.DefaultBaseURL(creds.Sandbox)
	}
	id := identity{scope: journal.Scope{Endpoint: journal.Endpoint(base), Account: creds.Username, Domain: domain}}
	if f != nil {
		if _, ok := f.Profiles[creds.Profile]; ok {
			id.profile = creds.Profile
		}
	}
	return id, nil
}

// journalRecord is a record as the journal keeps it, which is as a plan
// reports it: the apex as "@", the type in upper case, and no priority on a
// type that has none.
func journalRecord(r planRecord) *journal.Record {
	j := journal.Record(r)
	return &j
}

// storedRecord is the record a write left: the API's answer, with what was
// sent in place of anything it left out.
func storedRecord(stored *coreapigo.Record, sent journal.Record) journal.Record {
	if stored == nil {
		return sent
	}
	r := journal.Record(livePlanRecord(stored))
	if r.ID <= 0 {
		r.ID = sent.ID
	}
	if r.Type == "" || r.Answer == "" {
		id := r.ID
		r = sent
		r.ID = id
	}
	if r.TTL == 0 {
		r.TTL = sent.TTL
	}
	return r
}

// createChange, updateChange and deleteChange are the changes a write makes,
// as the journal records them.
func createChange(b *coreapigo.DNSCreateRecordBody) journal.Change {
	after := planRecord{Type: string(b.Type), Host: apexHost(b.Host), Answer: b.Answer, TTL: derefInt64(b.TTL), Priority: b.Priority}
	return journal.Change{Action: journal.Create, After: journalRecord(after)}
}

func updateChange(before planRecord, b *coreapigo.DNSUpdateRecordBody) journal.Change {
	after := planRecord{ID: b.ID, Type: string(b.Type), Host: apexHost(derefStr(b.Host)), Answer: b.Answer, TTL: derefInt64(b.TTL), Priority: b.Priority}
	return journal.Change{Action: journal.Update, Before: journalRecord(before), After: journalRecord(after)}
}

func deleteChange(before planRecord) journal.Change {
	return journal.Change{Action: journal.Delete, Before: journalRecord(before)}
}

// opChanges are the changes a plan's writes make, in the order they are sent.
func opChanges(ops []syncOp) []journal.Change {
	changes := make([]journal.Change, len(ops))
	for i, o := range ops {
		switch o.action {
		case "create":
			changes[i] = createChange(o.create)
		case "update":
			changes[i] = updateChange(o.before, o.update)
		default:
			changes[i] = deleteChange(o.record)
		}
	}
	return changes
}

// journalLive is the live record a delete removes, named by the ID it was
// asked for when the API's answer leaves that out.
func journalLive(r *coreapigo.Record, id int) planRecord {
	pr := livePlanRecord(r)
	if pr.ID <= 0 {
		pr.ID = id
	}
	return pr
}

func apexHost(h string) string {
	if h == "" {
		return "@"
	}
	return h
}
