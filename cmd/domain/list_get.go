package domain

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List domains in your account",
	Long: `List domains in your account, one page at a time (250 unless --limit says
otherwise). The filters narrow what the API returns; they do not fetch more
pages. The footer says when there are more, and --all fetches every match.

Filters combine: every one given must match. --locked and --unlocked,
--autorenew and --no-autorenew, and --privacy and --no-privacy are pairs; a
pair's two halves cannot be given together. --premium lists registry premium
names. The date filters take YYYY-MM-DD, or a number of days such as 30d, and
include the date named.`,
	Example: `  namecom domain list                             # first page (250)
  namecom domain list --page 2                    # second page
  namecom domain list --all                       # all domains (good for scripting)
  namecom domain list --filter acme               # server-side wildcard search
  namecom domain list --tld io                    # filter by TLD
  namecom domain list --expiring-before 30d
  namecom domain list --unlocked                  # domains without the transfer lock
  namecom domain list --no-autorenew --expiring-before 2026-12-31
  namecom domain list --created-after 2026-01-01
  namecom domain list --sort expireDate
  namecom domain list --all -o json | jq -r '.data[].domainName'   # JSON is wrapped in a "data" envelope`,
	// Without it, cobra let a leaf command take any arguments and ignore
	// them: `domain list --all false` listed every domain.
	Args: cmdutil.NoArgs,
	RunE: runList,
}

var getCmd = &cobra.Command{
	Use:   "get <domain> [<domain>...]",
	Short: "Get details for one or more domains",
	Long: `Get details for one or more domains. With more than one, or with '-'
(read domains from stdin, one per line), JSON and YAML output is a list,
{"data": [...]}, with one object per domain.

It is all or nothing: if any domain cannot be read, nothing is printed but
the error and the exit code is non-zero (4 for a domain not in the account).
The domains are read several at a time; when one fails, the reads in flight are
cancelled and the rest are not started.`,
	Example: `  namecom domain get example.com
  namecom domain get example.com example.net
  namecom domain list -q | namecom domain get - -o json`,
	Args:              cmdutil.MinimumNArgs(1),
	RunE:              runGet,
	ValidArgsFunction: cmdutil.CompleteDomains,
}

var (
	listFilter         string
	listTLD            string
	listSort           string
	listSortDir        string
	listAll            bool
	listPage           int
	listLimit          int
	listExpiringAfter  string
	listExpiringBefore string
	listCreatedAfter   string
	listCreatedBefore  string
)

// boolFilters are domain list's yes/no filters: each pair of flags sets one
// query parameter, true for the first flag and false for the second, and
// field reads the same property from a domain in the reply. premium has no
// second flag: --premium=false asks for the names that are not.
var boolFilters = []struct {
	on, off, param string
	usageOn        string
	usageOff       string
	field          func(*coreapigo.DomainResponsePayload) bool
}{
	{"locked", "unlocked", "locked", "only domains with the transfer lock on", "only domains with the transfer lock off",
		func(d *coreapigo.DomainResponsePayload) bool { return d.Locked }},
	{"autorenew", "no-autorenew", "autorenewEnabled", "only domains that renew automatically", "only domains that do not renew automatically",
		func(d *coreapigo.DomainResponsePayload) bool { return d.AutorenewEnabled }},
	{"privacy", "no-privacy", "privacyEnabled", "only domains with WHOIS privacy", "only domains without WHOIS privacy", nil},
	{"premium", "", "isPremium", "only registry premium domains (--premium=false: only those that are not)", "", nil},
}

func init() {
	// The API reads --filter as a SQL LIKE pattern, so % and _ are wildcards
	// too. No domain name holds either, so they are documented rather than
	// escaped: the API documents no escape (#322).
	listCmd.Flags().StringVar(&listFilter, "filter", "", "filter by domain name: * matches any characters (e.g. '*acme*'); the API also reads % as * and _ as any one character")
	listCmd.Flags().StringVar(&listTLD, "tld", "", "filter by TLD (e.g. com, io)")
	listCmd.Flags().StringVar(&listSort, "sort", "", "sort by a domain property: "+strings.Join(sortFields, ", ")+
		" (the API ignores any other key)")
	listCmd.Flags().StringVar(&listSortDir, "sort-dir", "", "sort direction: asc (default) or desc")
	listCmd.Flags().StringVar(&listExpiringAfter, "expiring-after", "", "show domains expiring on or after this date (YYYY-MM-DD, or 30d for 30 days from now)")
	listCmd.Flags().StringVar(&listExpiringBefore, "expiring-before", "", "show domains expiring on or before this date (YYYY-MM-DD, or 30d for 30 days from now)")
	listCmd.Flags().StringVar(&listCreatedAfter, "created-after", "", "show domains created on or after this date (YYYY-MM-DD, or 30d for 30 days ago)")
	listCmd.Flags().StringVar(&listCreatedBefore, "created-before", "", "show domains created on or before this date (YYYY-MM-DD, or 30d for 30 days ago)")
	for _, f := range boolFilters {
		listCmd.Flags().Bool(f.on, false, f.usageOn)
		if f.off != "" {
			listCmd.Flags().Bool(f.off, false, f.usageOff)
		}
	}
	cmdutil.AddPageFlags(listCmd, &listAll, &listPage, &listLimit, "domains")
	cmdutil.CompleteFlagValues(listCmd, "sort", sortFields)
	cmdutil.CompleteFlagValues(listCmd, "sort-dir", cmdutil.SortDirs)
}

// sortFields are the domain properties --sort lists and completes: the
// scalar fields of a domain in `domain list -o json` that the API sorts by.
// renewalPrice and privacyEnabled are fields too, but the API ignores them
// as sort keys and answers in its default order, so they are not offered
// (#322). The API documents sort only as "which domain property to order
// by", with no list, so another key is sent with a warning, not refused: an
// allowlist here once blocked fields the server accepts.
var sortFields = []string{"domainName", "createDate", "expireDate",
	"autorenewEnabled", "locked"}

// sortKey is --sort's value as the API spells it, and a warning for a key it
// is not known to sort by. The API is case-sensitive, and ignores a key it
// does not know: `--sort expiredate` came back in the default order.
func sortKey(s string) (key, warning string) {
	for _, f := range sortFields {
		if strings.EqualFold(s, f) {
			return f, ""
		}
	}
	if s == "" {
		return "", ""
	}
	return s, fmt.Sprintf("--sort %s is probably ignored, leaving the default order: the API sorts by %s", s, strings.Join(sortFields, ", "))
}

// isFiltered reports whether any server-side filter flag is set.
func isFiltered(cmd *cobra.Command) bool {
	names := []string{"filter", "tld", "expiring-after", "expiring-before", "created-after", "created-before"}
	for _, f := range boolFilters {
		names = append(names, f.on)
		if f.off != "" {
			names = append(names, f.off)
		}
	}
	return slices.ContainsFunc(names, cmd.Flags().Changed)
}

// boolFilter is the value a pair of boolFilters flags asks for: nil when
// neither was given, true for --on (or --off=false), false for --off. Both
// together is a usage error, even when they agree (--locked --unlocked=false):
// one of them is a mistake.
func boolFilter(cmd *cobra.Command, on, off string) (*bool, error) {
	onSet := cmd.Flags().Changed(on)
	offSet := off != "" && cmd.Flags().Changed(off)
	switch {
	case onSet && offSet:
		return nil, cmdutil.NewUsageError(fmt.Errorf("--%s and --%s cannot be used together: pick one", on, off))
	case onSet:
		v, _ := cmd.Flags().GetBool(on)
		return &v, nil
	case offSet:
		v, _ := cmd.Flags().GetBool(off)
		v = !v
		return &v, nil
	}
	return nil, nil
}

// dateFilter checks a pair of "on or after" / "on or before" date flags and
// returns the start and end the API is sent. The API treats a range's end
// as exclusive (#150), so "on or before D" is sent as D+1. Either may be ""
// for an open end.
func dateFilter(after, afterFlag, before, beforeFlag string, dir int) (start, end string, err error) {
	now := time.Now()
	if after != "" {
		if after, err = cmdutil.DateArg(after, afterFlag, dir, now); err != nil {
			return "", "", err
		}
	}
	if before != "" {
		if before, err = cmdutil.DateArg(before, beforeFlag, dir, now); err != nil {
			return "", "", err
		}
		d, _ := time.Parse("2006-01-02", before)
		end = d.AddDate(0, 0, 1).Format("2006-01-02")
	}
	if err := cmdutil.ValidDateRange(after, afterFlag, before, beforeFlag); err != nil {
		return "", "", err
	}
	return after, end, nil
}

// checkBoolFiltersApplied fails a yes/no filter the first page shows the API
// did not apply, as checkTLDApplied does for --tld: a domain whose locked or
// autorenewEnabled is not what was asked for can only be there if the filter
// was ignored, and `domain list --unlocked -q | xargs …` would then act on
// every domain. privacyEnabled and isPremium are not checked: the API
// documents the privacy filter as "a privacy product associated with the
// domain", which need not be the privacyEnabled a domain reports, and a
// domain in a list does not say whether it is premium.
func checkBoolFiltersApplied(want map[string]*bool, domains []*coreapigo.DomainResponsePayload) error {
	for _, f := range boolFilters {
		v := want[f.on]
		if v == nil || f.field == nil {
			continue
		}
		for _, d := range domains {
			if d != nil && f.field(d) != *v {
				flag := f.on
				if !*v {
					flag = f.off
				}
				return fmt.Errorf("--%s: the API did not apply the filter; it returned %s, whose %s is %t", flag, d.DomainName, f.param, f.field(d))
			}
		}
	}
	return nil
}

func runList(cmd *cobra.Command, _ []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)
	ctx := cmd.Context()

	// Every page with --all, or --quiet without --page or --limit — see
	// cmdutil.ListPaging. A filter does not change that (#281): it used to page
	// fully on the theory that results are small, but --tld com or a date
	// range can match thousands, and it ignored --page and --limit.
	paging, err := cmdutil.ListPaging(cmd, listAll, listPage, listLimit)
	if err != nil {
		return err
	}
	// Any case, as --status and --type are (#322).
	sortDir := strings.ToLower(listSortDir)
	if err := cmdutil.ValidSortDir(sortDir); err != nil {
		return err
	}
	sort, sortWarning := sortKey(listSort)
	if sortWarning != "" {
		out.Warn(sortWarning)
	}
	// The API treats expireDateEnd as exclusive (#150), so "on or before D"
	// has to be sent as D+1; createDateEnd is taken to be the same.
	expireStart, expireEnd, err := dateFilter(listExpiringAfter, "expiring-after", listExpiringBefore, "expiring-before", cmdutil.Future)
	if err != nil {
		return err
	}
	createStart, createEnd, err := dateFilter(listCreatedAfter, "created-after", listCreatedBefore, "created-before", cmdutil.Past)
	if err != nil {
		return err
	}
	bools := map[string]*bool{}
	for _, f := range boolFilters {
		if bools[f.on], err = boolFilter(cmd, f.on, f.off); err != nil {
			return err
		}
	}
	tld := ""
	if listTLD != "" {
		if tld, err = cmdutil.TLDArg(listTLD, "--tld"); err != nil {
			return err
		}
	}

	spin := out.StartSpinner("Fetching domains…")

	// Build query params from flags (shared across all page requests).
	buildParams := func(page int) *coreapigo.ListDomainsRequest {
		p := &coreapigo.ListDomainsRequest{Page: &page, PerPage: paging.PerPage}
		if sort != "" {
			p.Sort = &sort
		}
		if sortDir != "" {
			p.Dir = &sortDir
		}
		if listFilter != "" {
			f := filterToWildcard(listFilter)
			p.DomainName = &f
		}
		if tld != "" {
			p.Tld = &tld
		}
		if expireStart != "" {
			p.ExpireDateStart = &expireStart
		}
		if expireEnd != "" {
			p.ExpireDateEnd = &expireEnd
		}
		if createStart != "" {
			p.CreateDateStart = &createStart
		}
		if createEnd != "" {
			p.CreateDateEnd = &createEnd
		}
		p.Locked = bools["locked"]
		p.AutorenewEnabled = bools["autorenew"]
		p.PrivacyEnabled = bools["privacy"]
		p.IsPremium = bools["premium"]
		return p
	}

	var domains []*coreapigo.DomainResponsePayload
	var lastResult *coreapigo.ListDomainsResponse
	var hasMore bool

	// Fetch page 1 first to discover LastPage.
	lastResult, err = client.SDK().Domains.ListDomains(ctx, buildParams(listPage))
	pastEnd := cmdutil.PageOutOfRange(listPage, err)
	if err != nil && !pastEnd {
		spin.Stop()
		return api.FromSDKError(err)
	}
	// Past the end, the API answers with page 1 again, or a 400 when there
	// are several pages: either way, an empty page.
	if pastEnd || cmdutil.PastLastPage(listPage, paging.PerPage, len(lastResult.Domains), lastResult.TotalCount, lastResult.LastPage) {
		lastResult = &coreapigo.ListDomainsResponse{}
	}
	if err := checkTLDApplied(tld, lastResult.Domains); err != nil {
		spin.Stop()
		return err
	}
	if err := checkBoolFiltersApplied(bools, lastResult.Domains); err != nil {
		spin.Stop()
		return err
	}
	domains = append(domains, cmdutil.NonNil(lastResult.Domains)...)

	if lastResult.NextPage != nil && *lastResult.NextPage != 0 {
		if !paging.All {
			hasMore = true
		} else if lastResult.LastPage != nil && *lastResult.LastPage > listPage {
			// Fetch the remaining pages in parallel, continuing from the page we
			// already fetched. Starting at 2 unconditionally meant `--all --page 5`
			// refetched page 5 (duplicating it) and pulled in pages 2-4 the user
			// asked to skip — while the printed count still matched totalCount, so
			// it looked correct.
			start := listPage
			last := *lastResult.LastPage
			pages := make([][]*coreapigo.DomainResponsePayload, last-start)
			var mu sync.Mutex
			g, gctx := errgroup.WithContext(ctx)
			// Bound concurrency: an account with many pages would otherwise queue
			// every request at once behind the shared rate limiter.
			g.SetLimit(5)
			for p := start + 1; p <= last; p++ {
				// No narrowing conversion any more: the SDK takes page numbers
				// as int, which is what the loop already uses.
				idx := p - start - 1
				g.Go(func() error {
					r, err := client.SDK().Domains.ListDomains(gctx, buildParams(p))
					if err != nil {
						return api.FromSDKError(err)
					}
					pages[idx] = cmdutil.NonNil(r.Domains)
					mu.Lock()
					lastResult = r
					mu.Unlock()
					return nil
				})
			}
			spin.Update(fmt.Sprintf("Fetching domains… (%d pages in parallel)", last))
			if err := g.Wait(); err != nil {
				spin.Stop()
				return err
			}
			for _, pg := range pages {
				domains = append(domains, pg...)
			}
		} else {
			// LastPage unknown; walk sequentially via NextPage. Decode into a
			// fresh variable each iteration — reusing one target lets the JSON
			// decoder overwrite pointers in already-appended pages, and leaves a
			// stale non-nil NextPage when the last page omits the key, which
			// never terminates. Same hazard as cmd/dns/dns.go documents.
			//
			// cmdutil.NextPage guards the other half: a server that keeps
			// answering nextPage:2 would otherwise refetch page 2 forever.
			page, ok := cmdutil.NextPage(listPage, lastResult.NextPage, lastResult.LastPage)
			for ok {
				r, err := client.SDK().Domains.ListDomains(ctx, buildParams(page))
				if err != nil {
					spin.Stop()
					return api.FromSDKError(err)
				}
				domains = append(domains, cmdutil.NonNil(r.Domains)...)
				page, ok = cmdutil.NextPage(page, r.NextPage, r.LastPage)
			}
		}
	}

	spin.Stop()

	if out.QuietMode {
		names := make([]string, 0, len(domains))
		for _, d := range domains {
			names = append(names, d.DomainName)
		}
		out.PrintQuiet(names)
		if hasMore {
			nextPage := listPage + 1
			if lastResult.NextPage != nil {
				nextPage = *lastResult.NextPage
			}
			cmdutil.QuietMorePages(out, nextPage)
		}
		return nil
	}

	next := 0
	if hasMore {
		next = listPage + 1
		if lastResult.NextPage != nil {
			next = *lastResult.NextPage
		}
	}
	foot := cmdutil.Page("domain", listPage, len(domains), paging.All, paging.PerPage, lastResult.From, lastResult.To, lastResult.TotalCount, next)
	foot.Brief = "domainName,expireDate" // a domain is about 2 KB, mostly contacts
	switch out.Format {
	case output.FormatJSON:
		out.ListFooter(foot) // for a table --fields prints
		var np *int32
		if hasMore {
			np = cmdutil.Int32Page(lastResult.NextPage)
		}
		return out.JSONList(domains, np, cmdutil.ListTotal(listPage, lastResult.TotalCount))
	case output.FormatYAML:
		out.ListFooter(foot) // for the warning that there is more
		var np *int32
		if hasMore {
			np = cmdutil.Int32Page(lastResult.NextPage)
		}
		return out.YAMLList(domains, np, cmdutil.ListTotal(listPage, lastResult.TotalCount))
	default:
		headers := []string{"DOMAIN", "EXPIRES", "AUTO-RENEW", "LOCKED", "PRIVACY"}
		if len(domains) == 0 {
			// "No domains found.", as every list says: a filter that matched
			// nothing is not a warning (#322).
			hint := "Run 'namecom domain register <domain>' to register your first domain"
			if isFiltered(cmd) {
				hint = ""
			}
			cmdutil.EmptyPage(out, listPage, headers, "domain", hint)
			return nil
		}
		rows := make([][]string, 0, len(domains))
		for _, d := range domains {
			rows = append(rows, []string{
				d.DomainName,
				out.ExpiryDate(d.ExpireDate),
				out.BoolBadge(d.AutorenewEnabled),
				out.BoolAlert(d.Locked, false),
				out.BoolBadge(d.PrivacyEnabled),
			})
		}
		out.Table(headers, rows, output.Identifier("DOMAIN"))
		// One footer. --filter and --tld are in the help; the footer only
		// says how to see the rest.
		out.ListFooter(foot)
	}
	return nil
}

func runGet(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)

	// One domain named on the command line keeps the single-object output
	// scripts already parse. Several, or "-" — however many lines it turns
	// out to hold — are a list (#244), so their output is the {"data": [...]}
	// every list prints (#240).
	list := len(args) != 1 || args[0] == cmdutil.StdinArg
	domains, err := cmdutil.OwnedDomainArgs(cmd, args)
	if err != nil {
		return err
	}
	// Read together. All or nothing: the first failure is the only output
	// and stops the reads still to come, so a missing name early in a long
	// list costs a handful of requests, not the whole list.
	stop := out.Spin("Fetching domain…")
	fetched, err := cmdutil.FetchEach(cmd.Context(), domains,
		func(ctx context.Context, domain string) (*coreapigo.DomainResponsePayload, error) {
			d, err := client.SDK().Domains.GetDomain(ctx, &coreapigo.GetDomainRequest{DomainName: domain})
			if cmdutil.IsNotFound(err) {
				return nil, cmdutil.DomainNotFound(err, domain)
			}
			return d, err
		})
	stop()
	if err != nil {
		return err
	}
	for _, d := range fetched {
		if err := cmdutil.RequireField("the domain name", d.DomainName); err != nil {
			return err
		}
	}

	// --quiet prints the identifying value only, matching list commands.
	if out.QuietMode {
		names := make([]string, len(fetched))
		for i, d := range fetched {
			names[i] = d.DomainName
		}
		out.PrintQuiet(names)
		return nil
	}

	switch out.Format {
	case output.FormatJSON:
		if list {
			return out.JSONList(domainDocs(fetched), nil, nil)
		}
		return out.JSON(domainDoc{fetched[0]})
	case output.FormatYAML:
		if list {
			return out.YAMLList(domainDocs(fetched), nil, nil)
		}
		return out.YAML(domainDoc{fetched[0]})
	default:
		titles := make([]string, len(fetched))
		objs := make([][][]string, len(fetched))
		for i, d := range fetched {
			titles[i], objs[i] = d.DomainName, domainRows(out, d, time.Now())
		}
		if list {
			out.KVTables(titles, objs)
		} else {
			out.Title(titles[0])
			out.KVTable(objs[0])
		}
		// The next step is about one domain; for several it would repeat.
		if len(fetched) == 1 {
			out.Hint(domainHint(fetched[0], time.Now()))
		}
	}
	return nil
}

// domainRows is the detail view of d. Renews at, Transfer lock and Registrant
// appear only when the response carries them: the JSON had all three while
// the table showed none, so the renewal price, the date an unlock becomes
// possible, and whose name the domain is in were a `-o json` away (#235).
//
// In TSV every row is there, empty when the response has no value: the rows
// of one domain, and the columns of several, are the same whatever the
// domains hold, so a script can read them by position (#289). Several
// domains of which only one was in a transfer lock had a Transfer lock
// column; without one, Privacy moved a column left.
func domainRows(out *output.Config, d *coreapigo.DomainResponsePayload, now time.Time) [][]string {
	always := out.Format == output.FormatTSV
	rows := [][]string{
		{"Domain", d.DomainName},
		{"Created", out.Dim(formatTime(d.CreateDate))},
		{"Expires", out.ExpiryDate(d.ExpireDate)},
	}
	if d.RenewalPrice != nil {
		rows = append(rows, []string{"Renews at", out.Price(*d.RenewalPrice)})
	} else if always {
		rows = append(rows, []string{"Renews at", ""})
	}
	rows = append(rows,
		[]string{"Auto-Renew", out.BoolBadge(d.AutorenewEnabled)},
		[]string{"Locked", out.BoolAlert(d.Locked, false)},
	)
	// An expiry in the past is a lock that has already lifted.
	if t := d.TransferLockExpiresAt; t != nil && t.After(now) {
		lock := "until " + t.Format("2006-01-02") + " (" + output.Relative(*t) + ")"
		if out.Format == output.FormatTSV {
			lock = t.Format("2006-01-02") // a date, as TSV prints Expires
		}
		rows = append(rows, []string{"Transfer lock", lock})
	} else if always {
		rows = append(rows, []string{"Transfer lock", ""})
	}
	// The registry statuses (EPP codes such as clientHold or
	// clientTransferProhibited) were in -o json only, so a domain on hold
	// looked like any other (#383). The row is there only when there are
	// some, as Transfer lock is; in TSV it is always there, but last, so the
	// rows a script already reads by position do not move.
	locks := strings.Join(d.Locks, ", ")
	if locks != "" && !always {
		rows = append(rows, []string{"Locks", locks})
	}
	rows = append(rows, []string{"Privacy", out.BoolBadge(d.PrivacyEnabled)})
	var reg *coreapigo.RegistrantContact
	if d.Contacts != nil {
		reg = d.Contacts.Registrant
	}
	if always {
		// Plain fields, one a row, not the table's "Jane Doe (Acme Inc) ·
		// email verified" (#364).
		name, company, verified := registrantFields(reg)
		rows = append(rows,
			[]string{"Registrant", name},
			[]string{"Registrant company", company},
			[]string{"Registrant verified", verified})
	} else if registrant := registrantLabel(reg); registrant != "" {
		rows = append(rows, []string{"Registrant", registrant})
	}
	rows = append(rows, []string{"Nameservers", out.Dim(formatNS(d.Nameservers))})
	if always {
		rows = append(rows, []string{"Locks", locks})
	}
	return rows
}

// registrantFields returns a registrant's name ("Jane Doe"), company, and
// whether its email is verified ("yes", "no", or "" when the API does not
// say). All are "" for a nil registrant.
func registrantFields(r *coreapigo.RegistrantContact) (name, company, verified string) {
	if r == nil {
		return "", "", ""
	}
	var parts []string
	for _, p := range []*string{r.FirstName, r.LastName} {
		if p != nil && strings.TrimSpace(*p) != "" {
			parts = append(parts, strings.TrimSpace(*p))
		}
	}
	if r.CompanyName != nil {
		company = strings.TrimSpace(*r.CompanyName)
	}
	if r.IsVerified != nil {
		verified = "no"
		if *r.IsVerified {
			verified = "yes"
		}
	}
	return strings.Join(parts, " "), company, verified
}

// registrantLabel names a registrant — "Jane Doe (Acme Inc)" — and says
// whether its email is verified, which ICANN requires and an unverified
// contact can get the domain suspended for. "" when there is no name.
func registrantLabel(r *coreapigo.RegistrantContact) string {
	if r == nil {
		return ""
	}
	label, company, _ := registrantFields(r)
	if company != "" {
		if label == "" {
			label = company
		} else {
			label += " (" + company + ")"
		}
	}
	if label == "" {
		return ""
	}
	if r.IsVerified != nil {
		if *r.IsVerified {
			label += " · email verified"
		} else {
			label += " · email not verified"
		}
	}
	return label
}

// domainHint picks the next step for the domain's state. It always suggested
// `dns list`, even for an expired domain, where renewing is what is needed
// (#238).
func domainHint(d *coreapigo.DomainResponsePayload, now time.Time) string {
	if d.ExpireDate != nil {
		days := d.ExpireDate.Sub(now).Hours() / 24
		switch {
		case days < 0:
			return fmt.Sprintf("Run 'namecom domain renew %s' — it expired %s", d.DomainName, output.RelativeDays(days))
		case days < 30 && !d.AutorenewEnabled:
			return fmt.Sprintf("Run 'namecom domain renew %s' or 'namecom domain autorenew on %s' — it expires %s and will not renew itself",
				d.DomainName, d.DomainName, output.RelativeDays(days))
		}
	}
	return fmt.Sprintf("Run 'namecom dns list %s' to manage DNS records", d.DomainName)
}

// checkTLDApplied fails --tld when the page the API returned shows it was
// ignored. The API answers a tld it does not recognise (cmo, zzzz) with the
// unfiltered account, which listed every domain under the filter — and a typo
// in `domain list --tld cmo -q | xargs …` acted on all of them (#322).
//
// The page itself is the evidence, so this costs no request: a domain outside
// .<tld> can only be there if the filter was not applied. A real TLD the
// account holds none of comes back empty and passes, as does an empty
// account, where there is nothing to list anyway. Checking the TLD up front
// would mean a pricing or TLD-list request on every filtered list, or a
// hard-coded TLD list that goes stale. Only the first page is checked: it
// decides before --all fetches the rest.
func checkTLDApplied(tld string, domains []*coreapigo.DomainResponsePayload) error {
	if tld == "" {
		return nil
	}
	for _, d := range domains {
		if d == nil || strings.HasSuffix(strings.ToLower(d.DomainName), "."+tld) {
			continue
		}
		return cmdutil.NewUsageErrorHint(
			fmt.Errorf("--tld %s: the API ignored it and returned domains in other TLDs (%s), so it is not a TLD the API knows", tld, d.DomainName),
			"check the spelling, e.g. --tld com")
	}
	return nil
}

// filterToWildcard wraps a bare search term in * wildcards so that --filter
// acme matches acme.io, acme.com, myacme.net, etc. Values that already
// contain a * are passed through unchanged, letting callers express exact
// prefix/suffix patterns like "*acme" or "acme*".
func filterToWildcard(f string) string {
	if strings.Contains(f, "*") {
		return f
	}
	return "*" + f + "*"
}

func formatTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format("2006-01-02")
}

// formatNS formats gen.Nameservers (type alias for []string) for display.
func formatNS(ns []string) string {
	if len(ns) == 0 {
		return ""
	}
	return strings.Join(ns, ", ")
}
