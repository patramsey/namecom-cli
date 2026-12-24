package dns

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/dnsquery"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

const (
	// maxCheckSets is how many host and type pairs `dns check` asks about,
	// so that checking a zone of thousands of records does not flood the
	// nameservers.
	maxCheckSets = 250
	// checkBudget bounds the whole of the asking.
	checkBudget = 2 * time.Minute
	// maxUnlistedNotes is how many notes about unlisted values are printed.
	maxUnlistedNotes = 5
)

var (
	checkType       string
	checkHost       string
	checkExitStatus bool
)

var checkCmd = &cobra.Command{
	Use:   "check <domain>",
	Short: "Check that the domain's nameservers serve its records",
	Long: `Ask each of the domain's nameservers for the records the API lists, and say
which ones it does not serve. The nameservers are the ones the domain's
parent zone delegates it to; they are asked directly, so no resolver's cache
is involved.

  live          every nameserver serves the record, with its TTL
  missing       a nameserver does not serve it
  stale         a nameserver serves something else in its place, such as the
                value or TTL from before a change
  unverifiable  it cannot be compared: an ANAME is served as whatever
                addresses its target has
  error         a nameserver gave no usable answer

A record that differs between nameservers has the worst of their statuses.
Values the nameservers serve beside the listed ones are pointed out, but a
host the API has no record for is not looked up. A wildcard is asked for by
its own name, "*".

If the nameservers are not name.com's, a warning says so: the records listed
here are then not what the internet sees.

With --exit-status, exits 1 unless every record is live or unverifiable. -q
prints the IDs of the records that are neither. At most 250 host and type
pairs are checked; the records past that are "error", so narrow a large zone
with --host or --type.`,
	Example: `  namecom dns check example.com
  namecom dns check example.com --host www --type A
  namecom dns check example.com --exit-status -q      # in a script: IDs of the records not served
  namecom dns check example.com --jq '.data[] | select(.status != "live")'`,
	Args:              cmdutil.ExactArgs(1),
	RunE:              runCheck,
	ValidArgsFunction: cmdutil.CompleteDomains,
}

func init() {
	checkCmd.Flags().StringVar(&checkType, "type", "", "check only records of this type (A, AAAA, CNAME, MX, TXT, NS, SRV, ANAME, CAA)")
	checkCmd.Flags().StringVar(&checkHost, "host", "", "check only records at this host (@ for the apex; www or www.example.com)")
	checkCmd.Flags().BoolVar(&checkExitStatus, "exit-status", false, "exit 1 if any record is missing, stale or could not be checked")
	cmdutil.CompleteFlagValues(checkCmd, "type", cmdutil.DNSRecordTypes)
	cmdutil.MarkList(checkCmd)
	Cmd.AddCommand(checkCmd)
}

// checkedRecord is a record and what the nameservers do with it.
type checkedRecord struct {
	ID       int    `json:"id"`
	Type     string `json:"type"`
	Host     string `json:"host"`
	Answer   string `json:"answer"`
	TTL      int64  `json:"ttl"`
	Priority *int64 `json:"priority,omitempty"`
	// Status is the worst of the nameservers'.
	Status      string          `json:"status"`
	Detail      string          `json:"detail"`
	Nameservers []checkedServer `json:"nameservers"`
}

// checkedServer is what one nameserver does with a record.
type checkedServer struct {
	Nameserver string `json:"nameserver"`
	Status     string `json:"status"`
	Detail     string `json:"detail"`
	// Served is every value it serves at that host and type, and Unlisted
	// those among them that the API does not list.
	Served   []string `json:"served"`
	Unlisted []string `json:"unlisted"`
}

// recordSet is the records at one host and type, which are asked for, and
// served, together.
type recordSet struct {
	host, rtype string
	records     []*checkedRecord
	wants       []servedWant
}

func runCheck(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	domain, err := cmdutil.OwnedDomainArg(cmd, args, 0)
	if err != nil {
		return err
	}
	if checkType != "" {
		if err := cmdutil.ValidDNSType(checkType); err != nil {
			return err
		}
	}
	host := ""
	if checkHost != "" {
		if host, err = filterHost(checkHost, domain); err != nil {
			return err
		}
	}

	stop := out.Spin("Fetching DNS records…")
	records, _, _, err := fetchRecords(cmd, domain, 1, nil, true)
	stop()
	if err != nil {
		if cmdutil.IsNotFound(err) {
			return cmdutil.DomainNotFound(err, domain)
		}
		return err
	}
	records = slices.DeleteFunc(records, func(r *coreapigo.Record) bool {
		return checkType != "" && !strings.EqualFold(derefStr(r.Type), checkType) ||
			checkHost != "" && normHost(derefStr(r.Host)) != host
	})
	// With nothing to ask about, no nameserver is looked for.
	if len(records) == 0 {
		return renderCheck(out, domain, nil, nil)
	}

	rows, sets := recordSets(records)
	ctx, cancel := context.WithTimeout(cmd.Context(), checkBudget)
	defer cancel()
	stop = out.Spin("Finding the domain's nameservers…")
	servers, ours, err := nameservers(ctx, out, domain)
	stop()
	if err != nil {
		return err
	}
	if out.Sandbox {
		out.Warn("these are the sandbox's records, which the public DNS does not serve")
	}
	if !ours {
		out.Warn(fmt.Sprintf("%s is delegated to %s, not to name.com's nameservers: the internet sees the records there, not those listed here", domain, serverNames(servers)))
	}
	if len(sets) > maxCheckSets {
		out.Warn(fmt.Sprintf("only the first %d of %d host and type pairs were checked; narrow with --host or --type", maxCheckSets, len(sets)))
	}
	stop = out.Spin(fmt.Sprintf("Asking %s…", output.Plural(len(servers), "nameserver")))
	checkSets(ctx, domain, servers, sets)
	stop()

	if err := renderCheck(out, domain, servers, rows); err != nil {
		return err
	}
	if !checkExitStatus {
		return nil
	}
	if bad := notServed(rows); len(bad) > 0 {
		return &cmdutil.NotServedError{Msg: fmt.Sprintf("%d of %s not served as listed", len(bad), output.Plural(len(rows), "record"))}
	}
	return nil
}

// notServed is the rows whose status is a problem.
func notServed(rows []*checkedRecord) []*checkedRecord {
	return slices.DeleteFunc(slices.Clone(rows), func(r *checkedRecord) bool {
		return r.Status == servedLive || r.Status == servedUnverifiable
	})
}

// recordSets makes a row for each record, and groups them by host and type.
func recordSets(records []*coreapigo.Record) (rows []*checkedRecord, sets []*recordSet) {
	type key struct{ host, rtype string }
	byKey := map[key]*recordSet{}
	for _, r := range records {
		rtype := strings.ToUpper(derefStr(r.Type))
		row := &checkedRecord{
			ID: derefInt(r.ID), Type: rtype, Host: derefStr(r.Host),
			Answer: derefStr(r.Answer), TTL: r.TTL, Priority: r.Priority,
		}
		rows = append(rows, row)
		k := key{normHost(row.Host), rtype}
		set := byKey[k]
		if set == nil {
			set = &recordSet{host: row.Host, rtype: rtype}
			byKey[k] = set
			sets = append(sets, set)
		}
		set.records = append(set.records, row)
		set.wants = append(set.wants, wanted(r))
	}
	return rows, sets
}

// checkSets asks every server about every set, and fills in the rows. A
// Server limits how many questions it is sent at once.
func checkSets(ctx context.Context, domain string, servers []*dnsquery.Server, sets []*recordSet) {
	var wg sync.WaitGroup
	for i, set := range sets {
		for _, row := range set.records {
			row.Nameservers = make([]checkedServer, len(servers))
		}
		for j, srv := range servers {
			wg.Go(func() {
				set.fill(j, srv.Name, func() (rrset, bool) {
					if i >= maxCheckSets {
						return rrset{problem: verdict{servedError, "was not asked: too many records to check at once"}}, true
					}
					return set.ask(ctx, domain, srv)
				})
			})
		}
	}
	wg.Wait()
	for _, set := range sets {
		for _, row := range set.records {
			row.summarize()
		}
	}
}

// ask asks srv for the set's records. byValue is false for a type whose
// answer cannot be compared with them.
func (s *recordSet) ask(ctx context.Context, domain string, srv *dnsquery.Server) (got rrset, byValue bool) {
	fqdn, err := recordFQDN(s.host, domain)
	switch {
	case err != nil:
		return rrset{problem: verdict{servedError, "was not asked: the host is not a DNS name"}}, true
	case s.rtype == "ANAME":
		return readANAME(domain, fqdn, func(rtype string) (*dnsquery.Answer, error) { return srv.Query(ctx, fqdn, rtype) }), false
	case !dnsquery.Supported(s.rtype):
		return rrset{problem: verdict{servedUnverifiable, "namecom cannot ask for " + s.rtype + " records"}}, true
	}
	ans, err := srv.Query(ctx, fqdn, s.rtype)
	return readAnswer(s.rtype, fqdn, domain, ans, err), true
}

// fill records what server number j answered in each of the set's rows.
func (s *recordSet) fill(j int, name string, ask func() (rrset, bool)) {
	got, byValue := ask()
	for i, row := range s.records {
		c := checkedServer{Nameserver: name, Served: got.texts(), Unlisted: []string{}}
		v := got.problem
		if len(got.records) > 0 {
			if byValue {
				v = got.judge(s.wants[i], s.wants)
				c.Unlisted = append(c.Unlisted, got.unlisted(s.wants)...)
			} else {
				v = verdict{servedUnverifiable, "served as " + strings.Join(c.Served, ", ")}
			}
		}
		c.Status, c.Detail = v.status, v.detail
		row.Nameservers[j] = c
	}
}

// statusOrder is the statuses from worst to best.
var statusOrder = []string{servedMissing, servedStale, servedError, servedUnverifiable, servedLive}

// summarize sets the row's status to its worst nameserver's, and its detail
// to what is wrong and where: "ns2.name.com: did not answer in time".
// Nameservers that say the same are named together, and not at all when
// every one does.
func (r *checkedRecord) summarize() {
	worst := len(statusOrder) - 1
	where := map[string][]string{}
	var details []string
	for _, s := range r.Nameservers {
		worst = min(worst, slices.Index(statusOrder, s.Status))
		if s.Detail == "" {
			continue
		}
		if where[s.Detail] == nil {
			details = append(details, s.Detail)
		}
		where[s.Detail] = append(where[s.Detail], s.Nameserver)
	}
	r.Status = statusOrder[worst]
	for i, d := range details {
		if n := where[d]; len(n) < len(r.Nameservers) {
			details[i] = strings.Join(n, ", ") + ": " + d
		}
	}
	r.Detail = strings.Join(details, "; ")
}

var checkHeaders = []string{"ID", "TYPE", "HOST", "ANSWER", "STATUS", "DETAIL"}

func renderCheck(out *output.Config, domain string, servers []*dnsquery.Server, rows []*checkedRecord) error {
	if out.QuietMode {
		var ids []string
		for _, r := range notServed(rows) {
			ids = append(ids, strconv.Itoa(r.ID))
		}
		out.PrintQuiet(ids)
		return nil
	}
	switch out.Format {
	case output.FormatJSON:
		return out.JSONList(rows, nil, nil)
	case output.FormatYAML:
		return out.YAMLList(rows, nil, nil)
	}
	if len(rows) == 0 {
		noun := "DNS record"
		if checkHost != "" || checkType != "" {
			noun = "matching DNS record"
		}
		out.EmptyTable(checkHeaders, noun, fmt.Sprintf("Run 'namecom dns list %s' to see the domain's records", domain))
		return nil
	}

	cells := make([][]string, 0, len(rows))
	counts := map[string]int{}
	for _, r := range rows {
		counts[r.Status]++
		cells = append(cells, []string{
			out.Dim(strconv.Itoa(r.ID)), out.TypeBadge(r.Type), displayHost(&r.Host), r.Answer, statusCell(out, r.Status), r.Detail,
		})
	}
	out.Table(checkHeaders, cells, output.Identifier("ID"), output.Essential("ANSWER", "STATUS"))
	var notes []string
	for i := len(statusOrder) - 1; i >= 0; i-- {
		if n := counts[statusOrder[i]]; n > 0 {
			notes = append(notes, fmt.Sprintf("%d %s", n, statusOrder[i]))
		}
	}
	out.Count(len(rows), "record", append(notes, "asked "+serverNames(servers))...)
	noteUnlisted(out, rows)
	return nil
}

func statusCell(out *output.Config, status string) string {
	switch status {
	case servedMissing, servedStale:
		return out.Red(status)
	case servedError:
		return out.Amber(status)
	}
	return status
}

// noteUnlisted points out values served beside the ones the API lists, at a
// host and type whose records are all live: nothing in the table shows them.
// A stale record's detail already names what is served instead.
func noteUnlisted(out *output.Config, rows []*checkedRecord) {
	var said []string
	for _, r := range rows {
		if r.Status != servedLive || r.Type == "NS" && normHost(r.Host) == "" {
			// The apex serves name.com's own NS records, which are not
			// among the ones the API lists.
			continue
		}
		var extra []string
		for _, s := range r.Nameservers {
			for _, v := range s.Unlisted {
				if !slices.Contains(extra, v) {
					extra = append(extra, v)
				}
			}
		}
		if len(extra) == 0 {
			continue
		}
		line := fmt.Sprintf("%s %s is also served as %s, which the API does not list", r.Type, displayHost(&r.Host), strings.Join(extra, ", "))
		if slices.Contains(said, line) {
			continue
		}
		if len(said) == maxUnlistedNotes {
			out.Note("More values are served that the API does not list; -o json has them all")
			return
		}
		said = append(said, line)
		out.Note(line)
	}
}
