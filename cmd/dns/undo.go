package dns

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/journal"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

var undoCmd = &cobra.Command{
	Use:   "undo <domain>",
	Short: "Undo the last DNS change made here",
	Long: `Put back what the last DNS change to a domain replaced: records it created are
deleted, records it updated get their old values, and records it deleted are
created again, with new IDs. The plan is shown, then confirmed.

Each run undoes one more change, newest first; undoing is not itself undone.
'dns history' lists the changes: those made on this computer by 'dns create',
'update', 'delete', 'import' and 'sync', with this account and API.

If the records are no longer as the change left them, nothing is sent and the
differences are listed. A change that failed without a clear answer is looked
up in the live zone. CAA records cannot be created through the API, so a
deleted one is not restored, and the plan says so.`,
	Example: `  namecom dns undo example.com --dry-run
  namecom dns undo example.com

  # In a script, skip the confirmation:
  namecom dns undo example.com --yes`,
	SuggestFor:        []string{"revert", "rollback", "restore"},
	Args:              cmdutil.ExactArgs(1),
	RunE:              runUndo,
	ValidArgsFunction: cmdutil.CompleteDomains,
}

func init() {
	cmdutil.SetResult(undoCmd, output.KeysOf(undoResult{})...)
}

// undoRef names the change an undo reverts.
type undoRef struct {
	ID      string    `json:"id"`
	Time    time.Time `json:"time"`
	Command string    `json:"command"`
}

func (r undoRef) String() string {
	return fmt.Sprintf("'%s' of %s", r.Command, r.Time.Local().Format(historyTime))
}

// undoNote is what an undo's plan and result add to `dns sync`'s: the change
// reverted, and the records it deleted that the API cannot create again.
type undoNote struct {
	Undoes      undoRef      `json:"undoes"`
	NotRestored []planRecord `json:"notRestored"`
}

// undoPlan is what `dns undo --dry-run` prints.
type undoPlan struct {
	*syncPlan
	undoNote
}

// undoResult is what `dns undo` did.
type undoResult struct {
	*syncResult
	undoNote
}

func runUndo(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	domain, err := cmdutil.DomainArg(args, 0)
	if err != nil {
		return err
	}
	id, err := journalIdentity(cmd, domain)
	if err != nil {
		return err
	}
	entries, err := readJournal(cmd, id.scope)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(entries, (*journal.Entry).Open)
	if i < 0 {
		return nothingToUndo(id.scope, len(entries) > 0)
	}
	entry := entries[i]
	ref := undoRef{ID: entry.ID, Time: entry.Time, Command: entry.Command}

	stop := out.Spin("Fetching DNS records…")
	live, _, _, err := fetchRecords(cmd, domain, 1, nil, true)
	stop()
	if err != nil {
		if cmdutil.IsNotFound(err) {
			return cmdutil.DomainNotFound(err, domain)
		}
		return err
	}
	u := planUndo(entry, live)
	if len(u.conflicts) > 0 {
		return u.conflictError(ref)
	}

	if u.plan.changes() == 0 && len(u.skipped) > 0 {
		return fmt.Errorf("cannot undo %s: the API cannot create the CAA %s it deleted; add %s again at name.com",
			ref, output.PluralNoun(len(u.skipped), "record"), map[bool]string{true: "it", false: "them"}[len(u.skipped) == 1])
	}

	// Said ahead of the plan, and so of anything being sent.
	for _, w := range u.warnings {
		out.Warn(w)
	}
	note := undoNote{Undoes: ref, NotRestored: []planRecord{}}
	for _, i := range u.skipped {
		note.NotRestored = append(note.NotRestored, planRecord(*entry.Changes[i].Before))
	}
	doc := undoPlan{u.plan, note}
	if cmdutil.IsDryRun(cmd) {
		u.plan.setDryRun()
		switch out.Format {
		case output.FormatJSON:
			return out.JSON(doc)
		case output.FormatYAML:
			return out.YAML(doc)
		}
		return printUndoPlan(out, u.plan, ref)
	}

	res := undoResult{&syncResult{Domain: domain, Applied: []syncChange{}}, note}
	if u.plan.changes() == 0 {
		// Recorded, so that the next undo goes on to the change before.
		u.settle()
		saveUndone(cmd, entry)
		if out.Quiet() {
			return nil
		}
		if out.Format != output.FormatTable {
			return printResult(out, res)
		}
		out.Unchanged(fmt.Sprintf("%s has the records it had before %s: nothing to undo", domain, ref))
		return nil
	}

	if out.Format == output.FormatTable {
		if err := printUndoPlan(out, u.plan, ref); err != nil {
			return err
		}
	}
	if err := cmdutil.ConfirmWrite(cmd, fmt.Sprintf("Undo %s on %s (%s)?", ref, domain, planCounts(u.plan))); err != nil {
		return err
	}

	// Until each write's outcome is known, the change it reverts is neither
	// undone nor not: an undo cut short here is picked up by the next one,
	// which accepts either.
	for _, c := range u.reverts {
		entry.Changes[c].Undo = journal.UndoUnknown
	}
	recorded := saveUndone(cmd, entry)
	rec := newRecording(cmd, domain, "dns undo", opChanges(u.plan.ops)...)
	rec.entry.Undoes = entry.ID
	err = applyPlan(cmd, u.plan, res.syncResult, rec)
	for i, c := range u.reverts {
		switch rec.entry.Changes[i].Status {
		case journal.Applied:
			entry.Changes[c].Undo = journal.Undone
		case journal.Failed, journal.NotAttempted:
			entry.Changes[c].Undo = ""
		}
	}
	if err == nil {
		u.settle()
	}
	if recorded {
		saveUndone(cmd, entry)
	}
	if err != nil {
		return syncFailed(out, res.syncResult, res, "dns undo", err)
	}

	if out.Quiet() {
		return nil
	}
	if out.Format != output.FormatTable {
		return printResult(out, res)
	}
	out.Success(fmt.Sprintf("Undid %s on %s: %s", ref, domain, appliedCounts(res.Applied)))
	return nil
}

func printUndoPlan(out *output.Config, p *syncPlan, ref undoRef) error {
	if out.Format == output.FormatTable && !out.QuietMode {
		fmt.Fprintln(out.Writer, output.SanitizeLine("Undoing "+ref.String()))
	}
	return printPlan(out, p)
}

// readJournal lists scope's entries, newest first, warning about any that
// could not be read.
func readJournal(cmd *cobra.Command, scope journal.Scope) ([]*journal.Entry, error) {
	entries, unreadable, err := journal.List(scope)
	if err != nil {
		return nil, fmt.Errorf("reading the DNS history: %w", err)
	}
	if unreadable > 0 {
		cmdutil.Out(cmd).Warn(fmt.Sprintf("%s in the DNS history could not be read and %s left out",
			output.Plural(unreadable, "change"), map[bool]string{true: "is", false: "are"}[unreadable == 1]))
	}
	return entries, nil
}

// saveUndone records in entry what an undo did about its changes. A failure
// costs only that the next undo looks at the same change again, and finds it
// already put back.
func saveUndone(cmd *cobra.Command, entry *journal.Entry) bool {
	if err := journal.Save(entry); err != nil {
		cmdutil.Out(cmd).Warn(fmt.Sprintf("could not record the undo in the DNS history: %v", err))
		return false
	}
	return true
}

// nothingToUndo is the error for a history with no change left to undo. It
// names the account and API when there is history under another, since an undo
// never crosses over.
func nothingToUndo(s journal.Scope, recorded bool) error {
	msg := fmt.Sprintf("no change to %s is recorded here for %s", s.Domain, scopeName(s))
	if recorded {
		msg = fmt.Sprintf("every recorded change to %s has been undone, or was never made", s.Domain)
	}
	hint := fmt.Sprintf("run 'namecom dns history %s' to see the changes recorded", s.Domain)
	if others := journal.OtherScopes(s); len(others) > 0 {
		names := make([]string, len(others))
		for i, o := range others {
			names[i] = scopeName(o)
		}
		hint = fmt.Sprintf("changes are recorded for %s: use that profile or API to undo them", strings.Join(names, " and for "))
	}
	return &undoError{errors.New(msg), hint}
}

func scopeName(s journal.Scope) string {
	if s.Account == "" {
		return s.Endpoint
	}
	return s.Account + " at " + s.Endpoint
}

// undoError is an error with its own hint.
type undoError struct {
	error
	hint string
}

func (e *undoError) Unwrap() error    { return e.error }
func (e *undoError) UserHint() string { return e.hint }

// undoWork is what undoing one entry takes.
type undoWork struct {
	entry *journal.Entry
	plan  *syncPlan
	// reverts[i] is the index, in the entry's changes, of the one
	// plan.ops[i] reverts.
	reverts []int
	// absent are changes that turned out not to be in the zone, and skipped
	// those the API cannot revert.
	absent, skipped []int
	conflicts       []undoConflict
	warnings        []string
}

// undoConflict is a record that is not as the change left it.
type undoConflict struct {
	Expected *planRecord `json:"expected"` // nil for no record
	Found    *planRecord `json:"found"`    // nil for no record
	reason   string
}

func (c undoConflict) String() string {
	if c.reason != "" {
		return c.reason
	}
	name := func(r *planRecord) string {
		if r == nil {
			return "no record"
		}
		return r.summary()
	}
	if c.Expected == nil {
		return "expected it to be gone, found " + name(c.Found)
	}
	return "expected " + name(c.Expected) + ", found " + name(c.Found)
}

// Where a recorded change stands in the live zone.
const (
	inEffect  = iota // the zone is as the change left it
	notInZone        // the zone is as it was before the change
	conflicts        // neither
)

// planUndo compares entry's changes with the live zone and works out the
// writes that put back what they replaced, the last change first, so that
// each write meets the zone as it was when the change was made.
//
// Every change must be as it was left, or nothing is undone. Finding the zone
// as it was before the change is accepted only when that is accounted for:
//
//   - the change's outcome, or that of an earlier undo of it, is unknown, and
//     this is how it is settled; or
//   - all of them are back, so there is nothing to do.
func planUndo(entry *journal.Entry, live []*coreapigo.Record) *undoWork {
	domain := entry.Domain
	u := &undoWork{entry: entry, plan: &syncPlan{
		Domain:  domain,
		Creates: []planRecord{}, Updates: []planUpdate{}, Deletes: []planRecord{}, Kept: []planKept{},
	}}
	zone := make([]planRecord, 0, len(live))
	names := map[recordKey]int{} // the zone's records, as the undo changes them
	for _, r := range cmdutil.NonNil(live) {
		pr := livePlanRecord(r)
		zone = append(zone, pr)
		names[planKey(pr)]++
	}

	var unexplained []undoConflict
	settled := 0
	for i, c := range slices.Backward(entry.Changes) {
		if !c.Open() {
			continue
		}
		state, found, conflict := locate(c, zone)
		if state == conflicts {
			u.conflicts = append(u.conflicts, conflict)
			continue
		}
		unknown := c.Status == journal.Unknown || c.Undo == journal.UndoUnknown
		if state == notInZone {
			if !unknown {
				unexplained = append(unexplained, conflict)
			}
			u.absent = append(u.absent, i)
			continue
		}
		if unknown {
			settled++
		}
		if c.Action == journal.Delete && c.Before.Type == "CAA" {
			u.skipped = append(u.skipped, i)
			gone := planRecord(*c.Before)
			gone.ID = 0
			u.warnings = append(u.warnings, fmt.Sprintf("%s will not be restored: the API cannot create CAA records", gone.summary()))
			continue
		}
		op := undoOp(domain, c, found)
		// The record it brings back must not be there already, which the
		// API would refuse partway through the undo.
		was, is := planKey(op.before), planKey(op.record)
		if op.action == "delete" {
			names[is]--
		} else if op.action == "create" || was != is {
			if names[is] > 0 {
				u.conflicts = append(u.conflicts, undoConflict{reason: "there is already another " + op.record.summary()})
				continue
			}
			names[is]++
			if op.action == "update" {
				names[was]--
			}
		}
		u.add(i, op)
	}
	// Some are back and some are not: somebody else has been at work.
	if len(u.reverts)+len(u.skipped)+len(u.conflicts) > 0 {
		u.conflicts = append(u.conflicts, unexplained...)
	}
	if settled > 0 {
		u.warnings = append(u.warnings, fmt.Sprintf("the outcome of %s was unknown when it was made; the live zone shows that it is in effect",
			output.Plural(settled, "change")))
	}
	if slices.ContainsFunc(u.plan.ops, func(o syncOp) bool {
		return o.record.Type == "NS" && normHost(o.record.Host) == "" || o.before.Type == "NS" && normHost(o.before.Host) == ""
	}) {
		u.warnings = append(u.warnings, "this changes NS records at the apex, the zone's delegation, which the API may refuse")
	}
	return u
}

// add appends op, which reverts the entry's change i, to the plan.
func (u *undoWork) add(i int, op syncOp) {
	u.reverts = append(u.reverts, i)
	u.plan.ops = append(u.plan.ops, op)
	switch op.action {
	case "create":
		u.plan.Creates = append(u.plan.Creates, op.record)
	case "update":
		u.plan.Updates = append(u.plan.Updates, planUpdate{planRecord: op.record, Before: op.before, Changes: updateDiff(op.before, op.record)})
	default:
		u.plan.Deletes = append(u.plan.Deletes, op.record)
	}
}

// updateDiff is recordDiffStrings for an update that may also change the type
// or host, as `dns update` with an ID can.
func updateDiff(before, after planRecord) []string {
	var changes []string
	if before.Type != after.Type {
		changes = append(changes, fmt.Sprintf("type %s → %s", before.Type, after.Type))
	}
	if normHost(before.Host) != normHost(after.Host) {
		changes = append(changes, fmt.Sprintf("host %s → %s", before.Host, after.Host))
	}
	return append(changes, recordDiffStrings(before, after)...)
}

// settle marks the changes that needed no write as dealt with.
func (u *undoWork) settle() {
	for _, i := range u.absent {
		if u.entry.Changes[i].Status == journal.Unknown && u.entry.Changes[i].Undo == "" {
			u.entry.Changes[i].Status = journal.Failed // it never reached the zone
			continue
		}
		u.entry.Changes[i].Undo = journal.Undone
	}
	for _, i := range u.skipped {
		u.entry.Changes[i].Undo = journal.UndoSkipped
	}
}

// conflictError refuses the undo, listing what differs.
func (u *undoWork) conflictError(ref undoRef) error {
	lines := []string{"the live records are not as that change left them:"}
	for i, c := range u.conflicts {
		if i == maxListed {
			lines = append(lines, fmt.Sprintf("  and %d more", len(u.conflicts)-i))
			break
		}
		lines = append(lines, "  "+output.SanitizeLine(c.String()))
	}
	return &cmdutil.ConflictError{
		Err:  fmt.Errorf("cannot undo %s on %s: the zone has changed since; nothing was sent", ref, u.entry.Domain),
		Hint: strings.Join(lines, "\n"),
		Details: struct {
			Undoes    undoRef        `json:"undoes"`
			Conflicts []undoConflict `json:"conflicts"`
		}{ref, u.conflicts},
	}
}

// locate says where c stands in zone. found is the record it left there; the
// conflict describes how the zone differs from what c left.
func locate(c journal.Change, zone []planRecord) (state int, found planRecord, conflict undoConflict) {
	var before, after *planRecord
	if c.Before != nil {
		b := planRecord(*c.Before)
		before = &b
	}
	if c.After != nil {
		a := planRecord(*c.After)
		after = &a
	}
	if after == nil { // a delete
		same, near := lookup(*before, zone)
		switch {
		case same != nil:
			return notInZone, planRecord{}, undoConflict{Found: same}
		case near != nil:
			return conflicts, planRecord{}, undoConflict{Found: near}
		}
		return inEffect, planRecord{}, undoConflict{}
	}
	same, near := lookup(*after, zone)
	if same != nil {
		return inEffect, *same, undoConflict{}
	}
	conflict = undoConflict{Expected: after, Found: near}
	if before == nil { // a create
		if near == nil {
			return notInZone, planRecord{}, conflict
		}
		return conflicts, planRecord{}, conflict
	}
	if was, _ := lookup(*before, zone); was != nil {
		conflict.Found = was
		return notInZone, planRecord{}, conflict
	}
	return conflicts, planRecord{}, conflict
}

// lookup finds want in zone: same is the record exactly as wanted, and near
// one that is it but changed. A record is matched by ID, and by content when
// its ID is gone: one an undo created again has a new ID.
func lookup(want planRecord, zone []planRecord) (same, near *planRecord) {
	if want.ID > 0 {
		for i := range zone {
			if zone[i].ID != want.ID {
				continue
			}
			if sameRecord(zone[i], want) {
				return &zone[i], nil
			}
			return nil, &zone[i]
		}
	}
	for i := range zone {
		if planKey(zone[i]) != planKey(want) {
			continue
		}
		if sameRecord(zone[i], want) {
			return &zone[i], nil
		}
		near = &zone[i]
	}
	return nil, near
}

func planKey(r planRecord) recordKey { return keyOf(r.Type, r.Host, r.Answer) }

// sameRecord compares everything but the ID, as the API reads it.
func sameRecord(a, b planRecord) bool {
	return planKey(a) == planKey(b) && a.TTL == b.TTL &&
		(!typeHasPriority(a.Type) || derefInt64(a.Priority) == derefInt64(b.Priority))
}

// undoOp is the write that reverts c, which left the live record found.
func undoOp(domain string, c journal.Change, found planRecord) syncOp {
	if c.Action == journal.Create {
		return syncOp{action: "delete", record: found, id: found.ID}
	}
	old := planRecord(*c.Before)
	host, answer, ttl := old.Host, resendAnswer(old), old.TTL
	if c.Action == journal.Delete {
		old.ID = 0 // it gets a new one
		return syncOp{action: "create", record: old, create: &coreapigo.DNSCreateRecordBody{
			DomainName: domain, Type: coreapigo.DNSCreateRecordBodyType(old.Type),
			Host: host, Answer: answer, TTL: &ttl, Priority: old.Priority,
		}}
	}
	old.ID = found.ID
	return syncOp{action: "update", record: old, before: found, id: found.ID, update: &coreapigo.DNSUpdateRecordBody{
		DomainName: domain, ID: found.ID, Type: coreapigo.DNSUpdateRecordBodyType(old.Type),
		Host: &host, Answer: answer, TTL: &ttl, Priority: old.Priority,
	}}
}

// resendAnswer is the answer to send for the API to store r's again. It
// stores a `"` in an unquoted TXT value as `\"`, so sending the stored form
// back would escape it twice; every other answer is stored as sent.
func resendAnswer(r planRecord) string {
	if r.Type != "TXT" {
		return r.Answer
	}
	if _, quoted := parseQuotedStrings(r.Answer, true); quoted {
		return r.Answer
	}
	return apiTXT(strings.ReplaceAll(r.Answer, `\"`, `"`))
}
