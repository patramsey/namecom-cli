package dns

import (
	"fmt"
	"strings"
	"time"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/config"
	"github.com/patramsey/namecom-cli/internal/journal"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

var historyCmd = &cobra.Command{
	Use:   "history <domain>",
	Short: "List the DNS changes made here, which 'dns undo' reverts",
	Long: `List the DNS changes to a domain made on this computer with this account and
API, newest first: those of 'dns create', 'update', 'delete', 'import', 'sync'
and 'undo'. It is a local record of the last 50 per domain, and sends no
request; changes made anywhere else are not in it.

STATUS is applied, failed, partial (some changes were made before one failed),
unknown (the API gave no clear answer) or undone. -o json has every record as
it was before and after.

The record is kept in a directory only you can read; 'namecom help
environment' says how to move it.`,
	Example: `  namecom dns history example.com
  namecom dns history example.com --jq '.data[0].changes'`,
	SuggestFor:        []string{"log", "journal", "changes"},
	Args:              cmdutil.ExactArgs(1),
	RunE:              runHistory,
	ValidArgsFunction: cmdutil.CompleteDomains,
}

func init() {
	cmdutil.MarkList(historyCmd)
	cmdutil.MarkLocal(historyCmd)
}

// historyTime is how a change's time is shown to a person.
const historyTime = "2006-01-02 15:04"

// historyItem is one entry as `dns history` prints it.
type historyItem struct {
	ID       string           `json:"id"`
	Time     time.Time        `json:"time"`
	Command  string           `json:"command"`
	Status   string           `json:"status"`
	Undoes   string           `json:"undoes,omitempty"`
	Endpoint string           `json:"endpoint"`
	Account  string           `json:"account"`
	Profile  string           `json:"profile,omitempty"`
	Changes  []journal.Change `json:"changes"`
}

func runHistory(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	domain, err := cmdutil.DomainArg(args, 0)
	if err != nil {
		return err
	}
	scope, err := historyScope(cmd, domain)
	if err != nil {
		return err
	}
	entries, err := readJournal(cmd, scope)
	if err != nil {
		return err
	}

	items := make([]historyItem, len(entries))
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
		items[i] = historyItem{
			ID: e.ID, Time: e.Time, Command: e.Command, Status: entryStatus(e), Undoes: e.Undoes,
			Endpoint: e.Endpoint, Account: e.Account, Profile: e.Profile, Changes: e.Changes,
		}
	}
	if out.Quiet(ids...) {
		return nil
	}
	foot := output.ListPage{Noun: "change", Page: 1, Count: len(items), Notes: []string{"newest first"}}
	switch out.Format {
	case output.FormatJSON:
		out.ListFooter(foot) // for a table --fields prints
		return out.JSONList(items, nil, nil)
	case output.FormatYAML:
		return out.YAMLList(items, nil, nil)
	}
	headers := []string{"TIME", "COMMAND", "STATUS", "CHANGES"}
	if len(items) == 0 {
		hint := ""
		if others := journal.OtherScopes(scope); len(others) > 0 {
			hint = fmt.Sprintf("Changes are recorded for %s; use that profile or API to see them", scopeName(others[0]))
		}
		out.EmptyTable(headers, "recorded change", hint)
		return nil
	}
	rows := make([][]string, len(items))
	for i, it := range items {
		at := it.Time.Local().Format(historyTime)
		if out.Format == output.FormatTSV {
			at = it.Time.Format(time.RFC3339)
		}
		rows[i] = []string{at, it.Command, it.Status, describeChanges(it.Changes)}
	}
	out.Table(headers, rows, output.Essential("CHANGES"))
	out.ListFooter(foot)
	return nil
}

// historyScope is journalIdentity for a command root gives no client or
// config: it reads the config file for the account, never the token, so
// history works without unlocking a credential helper.
func historyScope(cmd *cobra.Command, domain string) (journal.Scope, error) {
	ov := cmdutil.Overrides(cmd)
	f, err := config.Load()
	if err != nil {
		return journal.Scope{}, err
	}
	if err := cmdutil.RequireProfile(f, ov); err != nil {
		return journal.Scope{}, err
	}
	id, err := identityFor(cmd, f, "", domain)
	if err != nil {
		if classified := cmdutil.CredentialsError(err, ov); classified != nil {
			return journal.Scope{}, classified
		}
		return journal.Scope{}, err
	}
	if id.scope.Account == "" {
		return journal.Scope{}, cmdutil.CredentialsError(config.CheckComplete(f, config.Credentials{Profile: id.profile}), ov)
	}
	return id.scope, nil
}

// entryStatus sums up what came of an entry's changes.
func entryStatus(e *journal.Entry) string {
	n := map[string]int{}
	undone := 0
	for _, c := range e.Changes {
		n[c.Status]++
		if c.Undo == journal.Undone || c.Undo == journal.UndoSkipped {
			undone++
		}
	}
	switch {
	case undone > 0 && !e.Open():
		return "undone"
	case n[journal.Unknown] > 0:
		return journal.Unknown
	case n[journal.Applied] == 0:
		return journal.Failed
	case n[journal.Applied] < len(e.Changes) || undone > 0:
		return "partial"
	}
	return journal.Applied
}

// describeChanges is one change in full, or a count of several.
func describeChanges(changes []journal.Change) string {
	if len(changes) != 1 {
		n := map[string]int{}
		for _, c := range changes {
			n[c.Action]++
		}
		var parts []string
		for _, a := range []string{journal.Create, journal.Update, journal.Delete} {
			if n[a] > 0 {
				parts = append(parts, output.Plural(n[a], a))
			}
		}
		return strings.Join(parts, ", ")
	}
	c := changes[0]
	if c.Action != journal.Update {
		r := c.After
		if r == nil {
			r = c.Before
		}
		return c.Action + " " + planRecord(*r).summary()
	}
	before, after := planRecord(*c.Before), planRecord(*c.After)
	return fmt.Sprintf("update %s %s: %s", before.Type, before.Host, strings.Join(updateDiff(before, after), ", "))
}
