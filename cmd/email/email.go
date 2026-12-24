// Package email implements the `namecom email` command group.
package email

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/charmbracelet/huh"
	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

// The DNS records name.com adds to a domain for email forwarding, seen in the
// sandbox (#286). The API adds them itself; the CLI only says so.
const (
	forwardingMX  = "mx3.name.com–mx8.name.com"
	forwardingSPF = "v=spf1 a mx ~all"
)

// Cmd is the `namecom email` parent command.
var Cmd = &cobra.Command{
	Use:   "email",
	Short: "Forward email addresses to external mailboxes",
}

var (
	createEmailTo string
	updateEmailTo string
	listAll       bool
	// deleteIfExists is --if-exists.
	deleteIfExists bool
)

var listCmd = &cobra.Command{
	Use:     "list <domain>",
	Aliases: []string{"ls"},
	Short:   "List email forwarding entries",
	Example: `  namecom email list example.com
  namecom email list example.com --all`,
	Args:              cmdutil.ExactArgs(1),
	RunE:              runList,
	ValidArgsFunction: cmdutil.CompleteDomains,
}

var getCmd = &cobra.Command{
	Use:               "get <domain> <mailbox>",
	Short:             "Get an email forwarding entry",
	Example:           `  namecom email get example.com info`,
	Args:              cmdutil.ExactArgs(2),
	RunE:              runGet,
	ValidArgsFunction: cmdutil.CompleteDomains,
}

var createCmd = &cobra.Command{
	Use:     "create <domain> <mailbox>",
	Aliases: []string{"add"},
	Short:   "Create an email forwarding entry",
	Long: `Forward mail sent to <mailbox>@<domain> to another address. <mailbox> is the
part before the @: info, for info@example.com.

A mailbox that already forwards elsewhere is left as it is, and create fails
(exit 1) naming where it forwards; 'namecom email update' changes it. One
that already forwards to --to is reported as created: the API's reply is the
same either way. --dry-run checks first, and says so.

To deliver forwarded mail, name.com points the apex MX records of <domain>
at ` + forwardingMX + `, replacing any others, and adds the SPF record
"` + forwardingSPF + `" beside any SPF record already there. On a domain that
receives mail elsewhere, such as Google Workspace or Microsoft 365, that
mail stops arriving there, and two SPF records make SPF checks fail. create
reads the zone first: when it holds other apex MX records or an SPF record,
it names them, in --dry-run too, and asks before creating (--yes in a
script). Deleting the mailbox restores neither; it leaves name.com's records,
which 'namecom dns delete' removes.`,
	Example: `  namecom email create example.com info --to you@gmail.com
  namecom email create example.com support --to team@example.com`,
	Args:              cmdutil.ExactArgs(2),
	RunE:              runCreate,
	ValidArgsFunction: cmdutil.CompleteDomains,
}

var updateCmd = &cobra.Command{
	Use:   "update <domain> <mailbox>",
	Short: "Update an email forwarding entry",
	Long: `Change the address mail sent to <mailbox>@<domain> is forwarded to.

The update is sent as asked, and reported as a change, even when the mailbox
already forwards to --to: checking first would cost every update a second
request. --dry-run checks, and says when there is nothing to change.`,
	Example:           `  namecom email update example.com info --to newemail@gmail.com`,
	Args:              cmdutil.ExactArgs(2),
	RunE:              runUpdate,
	ValidArgsFunction: cmdutil.CompleteDomains,
}

var deleteCmd = &cobra.Command{
	Use:     "delete <domain> <mailbox>",
	Aliases: []string{"rm"},
	Short:   "Delete an email forwarding entry",
	Long: `Stop forwarding mail sent to <mailbox>@<domain>.

With --if-exists a mailbox with no forwarding is a success ("changed": false
in JSON), so a retry does not fail; a domain not in the account still does.`,
	Example: `  namecom email delete example.com info

  # Skip a mailbox already gone, so a retry does not fail:
  namecom email delete example.com info --yes --if-exists`,
	Args:              cmdutil.ExactArgs(2),
	RunE:              runDelete,
	ValidArgsFunction: cmdutil.CompleteDomains,
}

func init() {
	cmdutil.AddPageFlags(listCmd, &listAll, &listPage, &listLimit, "forwardings")

	createCmd.Flags().StringVar(&createEmailTo, "to", "", "destination email address "+cmdutil.PromptedRequired)
	updateCmd.Flags().StringVar(&updateEmailTo, "to", "", "new destination email address "+cmdutil.PromptedRequired)
	deleteCmd.Flags().BoolVar(&deleteIfExists, "if-exists", false, "succeed, changing nothing, when the mailbox has no forwarding")

	cmdutil.GroupCmd(Cmd)
	cmdutil.MarkWrite(createCmd, updateCmd, deleteCmd)
	cmdutil.MarkConfirms(createCmd, deleteCmd) // create, when it would replace records
	cmdutil.MarkNeverConfirms(updateCmd)
	// "changed" on every create and update, and on a dry run's no-op (#326).
	forwardingResult := append(output.KeysOf(coreapigo.EmailForwarding{}), "changed")
	cmdutil.SetResult(createCmd, forwardingResult...)
	cmdutil.SetResult(updateCmd, forwardingResult...)
	Cmd.AddCommand(listCmd, getCmd, createCmd, updateCmd, deleteCmd)
}

var listPage, listLimit int

func runList(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)
	domain, err := cmdutil.OwnedDomainArg(cmd, args, 0)
	if err != nil {
		return err
	}

	paging, err := cmdutil.ListPaging(cmd, listAll, listPage, listLimit)
	if err != nil {
		return err
	}

	spin := out.StartSpinner("Fetching email forwardings…")
	page := listPage
	var all []*coreapigo.EmailForwarding
	var hasMore bool
	var nextPage int
	var lastResult *coreapigo.ListEmailForwardingsResponse
	for {
		result, err := client.SDK().EmailForwardings.ListEmailForwardings(cmd.Context(),
			&coreapigo.ListEmailForwardingsRequest{DomainName: domain, Page: &page, PerPage: paging.PerPage})
		if page == listPage && cmdutil.PageOutOfRange(page, err) {
			lastResult = &coreapigo.ListEmailForwardingsResponse{}
			break
		}
		if err != nil {
			spin.Stop()
			// The API's own "Domain not found." does not name it (#291).
			if cmdutil.IsNotFound(err) {
				return cmdutil.DomainNotFound(err, domain)
			}
			return api.FromSDKError(err)
		}
		// The reply carries no totalCount, so only lastPage can say.
		if page == listPage && cmdutil.PastLastPage(page, paging.PerPage, len(result.EmailForwarding), 0, result.LastPage) {
			lastResult = &coreapigo.ListEmailForwardingsResponse{}
			break
		}
		all = append(all, cmdutil.NonNil(result.EmailForwarding)...)
		lastResult = result
		next, ok := cmdutil.NextPage(page, result.NextPage, result.LastPage)
		if !ok {
			break
		}
		// cmdutil.ListPaging: --all, or --quiet without --page or --limit.
		if !paging.All {
			hasMore, nextPage = true, next
			break
		}
		page = next
		spin.Update(fmt.Sprintf("Fetching email forwardings… (page %d, %d so far)", page, len(all)))
	}
	spin.Stop()

	if out.QuietMode {
		boxes := make([]string, 0, len(all))
		for _, e := range all {
			boxes = append(boxes, e.EmailBox)
		}
		out.PrintQuiet(boxes)
		if hasMore {
			cmdutil.QuietMorePages(out, nextPage)
		}
		return nil
	}

	foot := cmdutil.Page("forwarding", listPage, len(all), true, nil, 0, 0, 0, nextPage) // the API gives this list no total
	switch out.Format {
	case output.FormatJSON:
		out.ListFooter(foot) // for a table --fields prints
		var np *int32
		if hasMore {
			np = cmdutil.Int32Page(lastResult.NextPage)
		}
		return out.JSONList(all, np, nil)
	case output.FormatYAML:
		out.ListFooter(foot) // for the warning that there is more
		var np *int32
		if hasMore {
			np = cmdutil.Int32Page(lastResult.NextPage)
		}
		return out.YAMLList(all, np, nil)
	default:
		headers := []string{"MAILBOX", "FORWARDS TO"}
		if len(all) == 0 {
			cmdutil.EmptyPage(out, listPage, headers, "email forwarding", fmt.Sprintf("Run 'namecom email create %s <mailbox> --to dest@example.com' to add one", domain))
			return nil
		}
		out.Table(
			headers,
			emailRows(all),
			output.Identifier("MAILBOX"),
		)
		out.ListFooter(foot)
	}
	return nil
}

func runGet(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)

	domain, mailbox, err := mailboxArgs(cmd, args)
	if err != nil {
		return err
	}
	stop := out.Spin("Fetching email forwarding…")
	entry, err := client.SDK().EmailForwardings.GetEmailForwarding(cmd.Context(),
		&coreapigo.GetEmailForwardingRequest{DomainName: domain, EmailBox: mailbox})
	stop()
	if cmdutil.IsNotFound(err) {
		return mailboxNotFound(err, mailbox, domain)
	}
	if err != nil {
		return api.FromSDKError(err)
	}
	if err := cmdutil.RequireField("the mailbox", entry.EmailBox); err != nil {
		return err
	}

	// Quiet prints the mailbox, as list -q does.
	if out.QuietMode {
		out.Quiet(entry.EmailBox)
		return nil
	}

	switch out.Format {
	case output.FormatJSON:
		return out.JSON(entry)
	case output.FormatYAML:
		return out.YAML(entry)
	case output.FormatTSV:
		// One object is field<TAB>value rows, the -o json keys, as it is
		// with --fields: it was the list's header and one row.
		return out.TSVObject(entry)
	default:
		out.Table(
			[]string{"MAILBOX", "FORWARDS TO"},
			emailRows([]*coreapigo.EmailForwarding{entry}),
			output.Identifier("MAILBOX"),
		)
	}
	return nil
}

func runCreate(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)
	domain, mailbox, err := mailboxArgs(cmd, args)
	if err != nil {
		return err
	}

	if createEmailTo == "" {
		if !output.IsInteractive() {
			return cmdutil.RequiredFlags(true, "to")
		}
		form := huh.NewForm(
			huh.NewGroup(
				huh.NewInput().
					Title("Forward To").
					Description(fmt.Sprintf("Email address that %s@%s should forward to", mailbox, domain)).
					Placeholder("you@example.com").
					Value(&createEmailTo).
					Validate(func(s string) error {
						if s == "" {
							return errors.New("destination email is required")
						}
						if !strings.Contains(s, "@") {
							return errors.New("enter a valid email address")
						}
						return nil
					}),
			),
		)
		if err := form.Run(); err != nil {
			return cmdutil.FormError(err)
		}
	}

	if err := cmdutil.ValidEmail(createEmailTo, "to"); err != nil {
		return err
	}

	body := coreapigo.CreateEmailForwardingRequest{
		DomainName: domain,
		EmailBox:   mailbox,
		EmailTo:    createEmailTo,
	}

	// A dry run checks for a mailbox that already forwards elsewhere, which
	// the real create reports as a conflict below, so the preview does not
	// promise a create that would fail (#292). The real run learns it from
	// the create's own response and spends no GET. One that already forwards
	// to --to has nothing to create, and the dry run says so rather than
	// previewing the POST (#326); the real run cannot tell it from a create.
	if cmdutil.IsDryRun(cmd) {
		current, err := fetchMailbox(cmd, domain, mailbox)
		if err != nil && !cmdutil.IsNotFound(err) {
			return api.FromSDKError(err)
		}
		if err == nil && current != nil && current.EmailTo != "" {
			if !strings.EqualFold(current.EmailTo, createEmailTo) {
				return alreadyForwards(domain, mailbox, current, createEmailTo)
			}
			box := cmp.Or(current.EmailBox, mailbox)
			if out.QuietMode {
				out.Quiet(box)
				return nil
			}
			return out.WrittenChanged(current, false, unchangedMsg(box, domain, current.EmailTo))
		}
	}

	// name.com replaces the apex MX records that are not its own and adds its
	// SPF record beside any other (#358): a domain receiving mail elsewhere
	// stops receiving it there, and two SPF records fail SPF checks. One
	// records read says whether this create would do either, so the dry run
	// can name the records and the real run can ask first. A domain where
	// neither applies is not asked, as before.
	records, err := cmdutil.ZoneRecords(cmd, domain)
	if err != nil {
		return err
	}
	effects := forwardingEffects(records)
	prompt := ""
	if len(effects) > 0 {
		prompt = fmt.Sprintf("Create forwarding %s@%s → %s? %s", mailbox, domain, createEmailTo, strings.Join(effects, "; "))
	}

	var entry *coreapigo.EmailForwarding
	sent, err := cmdutil.RunWrite(cmd, cmdutil.Write[coreapigo.CreateEmailForwardingRequest]{
		Method:      "POST",
		Path:        fmt.Sprintf("/core/v1/domains/%s/email/forwarding", domain),
		Body:        body,
		Prompt:      prompt,
		SideEffects: effects,
		Spin:        "Creating email forwarding…",
	}, func(ctx context.Context, body coreapigo.CreateEmailForwardingRequest) error {
		var err error
		entry, err = client.SDK().EmailForwardings.CreateEmailForwarding(ctx, &body)
		return api.FromSDKError(err)
	})
	if err != nil || !sent {
		return err
	}

	// The API answers a create for a mailbox that already exists with 200 and
	// the existing entry, unchanged (#283). The response is the only sign, so
	// it is compared with the request rather than spending a GET up front. A
	// mailbox that already forwarded to the same address reads as a success:
	// it is then forwarding where it was asked to.
	box, to := mailbox, createEmailTo
	if entry != nil {
		if entry.EmailBox != "" {
			box = entry.EmailBox
		}
		if entry.EmailTo != "" {
			to = entry.EmailTo
		}
	}
	if !strings.EqualFold(to, createEmailTo) {
		return alreadyForwards(domain, box, entry, createEmailTo)
	}

	// The mailbox is what get, update and delete take.
	if out.QuietMode {
		out.Quiet(box)
		return nil
	}

	// From the response, so the line shows what the API stored.
	err = out.WrittenChanged(entry, true, fmt.Sprintf("Created forwarding %s@%s → %s", box, domain, to))
	// Worded so it is true whatever the zone held: it said the records were
	// added "if they are missing", while other MX records were replaced
	// (#358). A warning in JSON and YAML, where a note printed nothing.
	cmdutil.SideEffectNote(out, forwardingNote(domain))
	return err
}

// forwardingNote is what create says, after the fact, about the records
// name.com keeps for forwarding.
func forwardingNote(domain string) string {
	return fmt.Sprintf("name.com points the apex MX records of %s at %s, replacing any others, and adds the SPF record %q unless it is there — run 'namecom dns list %s --host @' to see them",
		domain, forwardingMX, forwardingSPF, domain)
}

// forwardingEffects is what creating a forwarding would change on a zone
// holding records, beyond the forwarding itself, one sentence each: every
// apex MX record that is not name.com's, which is replaced, and the SPF
// record added beside an apex SPF record of the zone's own. Seen in the
// sandbox (#358): a subdomain's MX is left alone, and an SPF record already
// reading forwardingSPF is not added twice.
func forwardingEffects(records []*coreapigo.Record) []string {
	var effects, spf []string
	haveOurs := false
	for _, r := range records {
		if cmdutil.RecordHost(r) != "@" {
			continue
		}
		answer := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(derefStr(r.Answer))), ".")
		switch strings.ToUpper(derefStr(r.Type)) {
		case "MX":
			if !nameComMX.MatchString(answer) {
				effects = append(effects, fmt.Sprintf("name.com replaces %s with its own MX records (%s)", cmdutil.RecordLine(r), forwardingMX))
			}
		case "TXT":
			txt := strings.Trim(answer, `"`)
			if txt == forwardingSPF {
				haveOurs = true
			} else if txt == "v=spf1" || strings.HasPrefix(txt, "v=spf1 ") {
				spf = append(spf, cmdutil.RecordLine(r))
			}
		}
	}
	if len(spf) > 0 && !haveOurs {
		effects = append(effects, fmt.Sprintf("name.com adds the SPF record %q beside %s, and two SPF records make SPF checks fail (RFC 7208 §4.5)",
			forwardingSPF, strings.Join(spf, ", ")))
	}
	return effects
}

// nameComMX matches the MX hosts name.com uses for forwarding.
var nameComMX = regexp.MustCompile(`^mx[0-9]*\.name\.com$`)

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func runUpdate(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)
	domain, mailbox, err := mailboxArgs(cmd, args)
	if err != nil {
		return err
	}

	if updateEmailTo == "" {
		if !output.IsInteractive() {
			return cmdutil.RequiredFlags(true, "to")
		}
		form := huh.NewForm(
			huh.NewGroup(
				huh.NewInput().
					Title("New Forward-To Address").
					Description(fmt.Sprintf("New destination for %s@%s", mailbox, domain)).
					Placeholder("you@example.com").
					Value(&updateEmailTo).
					Validate(func(s string) error {
						if s == "" {
							return errors.New("destination email is required")
						}
						if !strings.Contains(s, "@") {
							return errors.New("enter a valid email address")
						}
						return nil
					}),
			),
		)
		if err := form.Run(); err != nil {
			return cmdutil.FormError(err)
		}
	}

	if err := cmdutil.ValidEmail(updateEmailTo, "to"); err != nil {
		return err
	}

	body := coreapigo.EmailForwardingsUpdateEmailForwardingBody{
		DomainName: domain,
		EmailBox:   mailbox,
		EmailTo:    updateEmailTo,
	}

	// A dry run checks that the mailbox exists, as the real PUT's 404 would
	// (#292), and whether it already forwards to --to, which has nothing to
	// change: that is said, as `url update` says it, instead of previewing
	// the PUT (#326). The real run spends no GET: the PUT says the first
	// itself, and the second is not worth a request on every update.
	if cmdutil.IsDryRun(cmd) {
		current, err := fetchMailbox(cmd, domain, mailbox)
		if err != nil {
			return mailboxErr(err, mailbox, domain)
		}
		if current != nil && current.EmailTo != "" && strings.EqualFold(current.EmailTo, updateEmailTo) {
			if out.Quiet() {
				return nil
			}
			return out.WrittenChanged(current, false, unchangedMsg(mailbox, domain, current.EmailTo))
		}
	}

	// The mailbox is escaped as the SDK escapes it, so --dry-run shows the
	// path that is sent (#187); a "/" in it used to preview unescaped.
	var entry *coreapigo.EmailForwarding
	sent, err := cmdutil.RunWrite(cmd, cmdutil.Write[coreapigo.EmailForwardingsUpdateEmailForwardingBody]{
		Method: "PUT",
		Path:   fmt.Sprintf("/core/v1/domains/%s/email/forwarding/%s", domain, url.PathEscape(mailbox)),
		Body:   body,
		Spin:   "Updating email forwarding…",
	}, func(ctx context.Context, body coreapigo.EmailForwardingsUpdateEmailForwardingBody) error {
		var err error
		entry, err = client.SDK().EmailForwardings.UpdateEmailForwarding(ctx, &body)
		return api.FromSDKError(err)
	})
	if cmdutil.IsNotFound(err) {
		return mailboxNotFound(err, mailbox, domain)
	}
	if err != nil || !sent || out.Quiet() {
		return err
	}

	return out.WrittenChanged(entry, true, fmt.Sprintf("Updated forwarding %s@%s → %s", mailbox, domain, updateEmailTo))
}

// unchangedMsg is a dry run's report of a mailbox already forwarding where
// it was asked to.
func unchangedMsg(box, domain, to string) string {
	return fmt.Sprintf("%s@%s already forwards to %s: nothing to change", box, domain, to)
}

func runDelete(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)
	domain, mailbox, err := mailboxArgs(cmd, args)
	if err != nil {
		return err
	}

	// The prompt says where the mailbox forwards, as url and dns delete say
	// what they remove (#286), and a dry run checks that the mailbox exists,
	// as the real DELETE's 404 would (#292). That takes a GET, so it is made
	// only for those two: --yes and a script without a terminal send what
	// they did before. A missing mailbox fails here, before asking.
	//
	// --if-exists reads the domain's forwardings list instead, prompt or
	// not (#382): a mailbox's 404 could also mean the domain is missing,
	// which --if-exists must not hide, and one list answers both, as
	// `url delete --if-exists` reads its forwardings.
	prompt := fmt.Sprintf("Delete forwarding for %s@%s?", mailbox, domain)
	absent := func() error {
		out.Unchanged(fmt.Sprintf("%s@%s has no forwarding: nothing to delete", mailbox, domain))
		return nil
	}
	var current *coreapigo.EmailForwarding
	switch {
	case deleteIfExists:
		if current, err = findMailbox(cmd, domain, mailbox); err != nil {
			return err
		}
		if current == nil {
			return absent()
		}
	case cmdutil.IsDryRun(cmd) || (!cmdutil.IsYes(cmd) && output.IsInteractive()):
		if current, err = fetchMailbox(cmd, domain, mailbox); err != nil {
			return mailboxErr(err, mailbox, domain)
		}
	}
	if current != nil && current.EmailTo != "" {
		prompt = fmt.Sprintf("Delete forwarding %s@%s → %s?", mailbox, domain, current.EmailTo)
	}

	// Escaped as the SDK escapes it, so --dry-run shows the path sent (#187).
	sent, err := cmdutil.RunWrite(cmd, cmdutil.Write[cmdutil.NoBody]{
		Method: "DELETE",
		Path:   fmt.Sprintf("/core/v1/domains/%s/email/forwarding/%s", domain, url.PathEscape(mailbox)),
		Prompt: prompt,
		Spin:   "Deleting email forwarding…",
	}, func(ctx context.Context, _ cmdutil.NoBody) error {
		return api.FromSDKError(client.SDK().EmailForwardings.DeleteEmailForwarding(ctx,
			&coreapigo.DeleteEmailForwardingRequest{DomainName: domain, EmailBox: mailbox}))
	})
	switch {
	case cmdutil.IsNotFound(err) && deleteIfExists:
		// Gone between the list and the DELETE.
		return absent()
	case cmdutil.IsNotFound(err):
		return mailboxNotFound(err, mailbox, domain)
	case err != nil || !sent:
		return err
	}
	out.Success(fmt.Sprintf("Deleted forwarding for %s@%s", mailbox, domain))
	// The API leaves the records it added for forwarding (#286). Whether
	// another mailbox still needs them is not known without a list, so this
	// says what stays and how to remove it rather than offering to.
	cmdutil.SideEffectNote(out, fmt.Sprintf("the MX and SPF records name.com added for forwarding stay on %s — once no mailbox forwards, remove them with 'namecom dns delete %s <id>' (see 'namecom dns list %s --host @')",
		domain, domain, domain))
	return nil
}

// mailboxArgs is the <domain> <mailbox> every command but list takes, both
// checked before any request. A mailbox of "*", "/" or ".." reached the
// path, and came back an HTML 403 reported as an auth failure (#361).
func mailboxArgs(cmd *cobra.Command, args []string) (domain, mailbox string, err error) {
	if domain, err = cmdutil.OwnedDomainArg(cmd, args, 0); err != nil {
		return "", "", err
	}
	if err = cmdutil.ValidEmailLocalPart(args[1], "mailbox"); err != nil {
		return "", "", err
	}
	return domain, args[1], nil
}

// fetchMailbox gets one mailbox's forwarding, for a delete's prompt or a dry
// run's check of its target.
func fetchMailbox(cmd *cobra.Command, domain, mailbox string) (*coreapigo.EmailForwarding, error) {
	stop := cmdutil.Out(cmd).Spin("Fetching email forwarding…")
	defer stop()
	return cmdutil.APIClient(cmd).SDK().EmailForwardings.GetEmailForwarding(cmd.Context(),
		&coreapigo.GetEmailForwardingRequest{DomainName: domain, EmailBox: mailbox})
}

// findMailbox is mailbox's forwarding, or nil when it has none, read from
// the domain's forwardings list, perPage 1000 a page: one request for
// nearly every domain. A domain not in the account is a not-found error.
func findMailbox(cmd *cobra.Command, domain, mailbox string) (*coreapigo.EmailForwarding, error) {
	stop := cmdutil.Out(cmd).Spin("Fetching email forwardings…")
	defer stop()
	page, perPage := 1, cmdutil.MaxPerPage
	for {
		result, err := cmdutil.APIClient(cmd).SDK().EmailForwardings.ListEmailForwardings(cmd.Context(),
			&coreapigo.ListEmailForwardingsRequest{DomainName: domain, Page: &page, PerPage: &perPage})
		if err != nil {
			if cmdutil.IsNotFound(err) {
				return nil, cmdutil.DomainNotFound(err, domain)
			}
			return nil, api.FromSDKError(err)
		}
		for _, f := range cmdutil.NonNil(result.EmailForwarding) {
			if strings.EqualFold(f.EmailBox, mailbox) {
				return f, nil
			}
		}
		next, ok := cmdutil.NextPage(page, result.NextPage, result.LastPage)
		if !ok {
			return nil, nil
		}
		page = next
	}
}

// mailboxErr is fetchMailbox's error as a command returns it: a 404 as
// mailboxNotFound, anything else normalized.
func mailboxErr(err error, mailbox, domain string) error {
	if cmdutil.IsNotFound(err) {
		return mailboxNotFound(err, mailbox, domain)
	}
	return api.FromSDKError(err)
}

// alreadyForwards is the conflict of a create for a mailbox that already
// forwards elsewhere (#283): from the create's response, or from a dry run's
// GET.
func alreadyForwards(domain, box string, entry *coreapigo.EmailForwarding, want string) error {
	return &cmdutil.ConflictError{
		Err:     fmt.Errorf("mailbox %s@%s already forwards to %s: nothing was changed", box, domain, entry.EmailTo),
		Hint:    fmt.Sprintf("run 'namecom email update %s %s --to %s' to forward it to %s instead", domain, box, want, want),
		Details: entry,
	}
}

// mailboxNotFound is the not-found error for a mailbox, worded as dns and
// url word theirs (#286). It still exits 4.
func mailboxNotFound(err error, mailbox, domain string) error {
	return cmdutil.NotFound(err, fmt.Sprintf("mailbox %s@%s not found", mailbox, domain),
		fmt.Sprintf("run 'namecom email list %s' to see its mailboxes", domain))
}

func emailRows(entries []*coreapigo.EmailForwarding) [][]string {
	rows := make([][]string, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, []string{
			e.EmailBox + "@" + e.DomainName,
			e.EmailTo,
		})
	}
	return rows
}
