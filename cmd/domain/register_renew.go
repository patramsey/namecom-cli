package domain

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

var registerCmd = &cobra.Command{
	Use:   "register <domain>",
	Short: "Register a new domain",
	Long: `Register a new domain. It checks availability and the price first, and
asks before buying; the confirmation and --dry-run show the request sent.

--nameservers sets the domain's nameservers in the same order, instead of
the account's defaults, so there is no set-ns to run afterwards. --lock sets
the transfer lock; without it the API decides. --promo-code applies a promo
code: the price quoted is the price before its discount, and a code that
applies no discount to this purchase fails the order, with nothing bought.`,
	Example: `  namecom domain register example.com
  namecom domain register example.com --years 2 --privacy --autorenew
  namecom domain register example.com --nameservers ns1.example.net,ns2.example.net --lock
  namecom domain register example.com --promo-code SAVE10 --dry-run`,
	Args: cmdutil.ExactArgs(1),
	// A name to register is not one you own, nor a file (#187).
	ValidArgsFunction: cobra.NoFileCompletions,
	RunE:              runRegister,
}

var renewCmd = &cobra.Command{
	Use:   "renew <domain> [<domain>...]",
	Short: "Renew domain registrations",
	Long: `Renew one domain, or several for the same term. - reads names from standard
input, one per line.

Several are all looked up and priced first, and confirmed once with their
total, which --max-price caps. They are then renewed in order. If one fails
the rest are not sent. Do not run the same command again then: it would renew,
and charge for, the first ones twice. The error has the command for the rest.`,
	Example: `  namecom domain renew example.com
  namecom domain renew example.com --years 2
  namecom domain renew example.com example.net --max-price 40
  namecom domain list --expiring-before 30d -q | namecom domain renew - --dry-run`,
	Args:              cmdutil.MinimumNArgs(1),
	RunE:              runRenew,
	ValidArgsFunction: cmdutil.CompleteDomains,
}

var (
	registerYears        int
	registerPrivacy      bool
	registerAutorenew    bool
	registerContactsFile string
	registerPrice        float64
	registerAckClaim     bool
	registerTLDReqs      []string
	registerMaxPrice     float64
	registerAccept       bool
	registerNameservers  []string
	registerPromoCode    string
	registerLock         bool
	renewYears           int
	renewPrice           float64
	renewMaxPrice        float64
	renewAccept          bool
)

func init() {
	registerCmd.Flags().IntVar(&registerYears, "years", 1, "number of years to register")
	registerCmd.Flags().BoolVar(&registerPrivacy, "privacy", false, "enable WHOIS privacy")
	registerCmd.Flags().BoolVar(&registerAutorenew, "autorenew", false, "enable auto-renewal")
	// Passing either, even =false, answers the guided form's question.
	cmdutil.MarkBoolValue(registerCmd.Flags(), "privacy", "autorenew")
	registerCmd.Flags().StringVar(&registerContactsFile, "contacts-file", "", "JSON file with contact data")
	cmdutil.MarkFileFlags(registerCmd.Flags(), "contacts-file")
	registerCmd.Flags().Float64Var(&registerPrice, "price", 0, "purchase price in USD to send as purchasePrice instead of the quoted one "+
		"(premium and aftermarket prices are filled in automatically); not a cap, see --max-price")
	registerCmd.Flags().Float64Var(&registerMaxPrice, "max-price", 0, cmdutil.MaxPriceUsage)
	registerCmd.Flags().BoolVar(&registerAccept, "accept-premium", false, cmdutil.AcceptPremiumUsage)
	registerCmd.Flags().BoolVar(&registerAckClaim, "acknowledge-claim", false,
		"acknowledge a trademark claim on this domain (required to register a claimed domain non-interactively; --yes does NOT cover this)")
	registerCmd.Flags().StringArrayVar(&registerTLDReqs, "tld-requirement", nil,
		"registry-required field as key=value; repeat the flag for each field, as a comma is part of the value (see 'namecom domain requirements <tld>')")
	registerCmd.Flags().StringArrayVar(&registerNameservers, "nameservers", nil,
		"nameservers to register the domain with, instead of the account's defaults; comma-separated or repeated")
	registerCmd.Flags().StringVar(&registerPromoCode, "promo-code", "",
		"promo code to apply; one that gives this purchase no discount fails the order")
	registerCmd.Flags().BoolVar(&registerLock, "lock", false, "transfer-lock the domain (--lock=false: unlocked); sent only when given")
	_ = registerCmd.Flags().SetAnnotation("nameservers", cmdutil.SuggestFlagFor, []string{"ns", "nameserver"})

	renewCmd.Flags().IntVar(&renewYears, "years", 1, "number of years to renew")
	renewCmd.Flags().Float64Var(&renewPrice, "price", 0, "renewal price in USD to send as purchasePrice instead of the quoted one "+
		"(premium prices are filled in automatically); not a cap, see --max-price")
	renewCmd.Flags().Float64Var(&renewMaxPrice, "max-price", 0, cmdutil.MaxPriceUsage+"; with several domains, their total")
	renewCmd.Flags().BoolVar(&renewAccept, "accept-premium", false, cmdutil.AcceptPremiumUsage)
}

// formatTermPrice renders a price for the term it actually covers.
//
// GetPricingForDomain returns the price for the REQUESTED period, not a
// per-year rate: the spec's examples show purchasePrice 349.95 for one year and
// 699.9 with years:2. Labelling a multi-year figure "/yr" therefore states
// double (or triple) what the user will be charged, in the one message whose
// job is to state the amount correctly.
func formatTermPrice(price float64, years int) string {
	if years <= 1 {
		return output.Money(price) + "/yr"
	}
	return fmt.Sprintf("%s total for %d years", output.Money(price), years)
}

func runRegister(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)
	yes := cmdutil.IsYes(cmd)
	dryRun := cmdutil.IsDryRun(cmd)
	domainName, err := cmdutil.DomainArg(args, 0)
	if err != nil {
		return err
	}

	if cmd.Flags().Changed("years") {
		if err := cmdutil.ValidYears(registerYears); err != nil {
			return err
		}
	}
	if cmd.Flags().Changed("price") {
		if err := cmdutil.ValidPrice(registerPrice); err != nil {
			return err
		}
	}
	if err := cmdutil.ValidMaxPrice(cmd, registerMaxPrice); err != nil {
		return err
	}

	// Parse --tld-requirement up front. It touches nothing but argv, and running
	// it late meant a typo surfaced only AFTER the user had confirmed a purchase
	// and possibly acknowledged a trademark notice.
	tldReqs, err := parseTLDRequirements(registerTLDReqs)
	if err != nil {
		return err
	}
	// The same up-front rule for the other body fields given as flags.
	nameservers, err := nameserverList(registerNameservers, "nameservers")
	if err != nil {
		return err
	}
	promo := strings.TrimSpace(registerPromoCode)
	if cmd.Flags().Changed("promo-code") && promo == "" {
		return cmdutil.NewUsageError(errors.New("--promo-code must not be empty"))
	}

	// The guided form runs in a terminal when no option flag was passed. It
	// used to open under --dry-run and with -o json or yaml too, stopping a
	// preview or a script at a form (#239). A preview uses the flag defaults
	// instead; structured output fails here, before any request, saying how
	// to pass the options.
	guided := output.IsInteractive() && !yes &&
		!cmd.Flags().Changed("years") && !cmd.Flags().Changed("privacy") && !cmd.Flags().Changed("autorenew")
	if guided && !dryRun && (out.QuietMode || out.Format == output.FormatJSON || out.Format == output.FormatYAML) {
		return cmdutil.NewUsageError(errors.New("domain register asks for its options in a form only with table output; " +
			"pass --years (and --privacy, --autorenew as wanted), or --yes to accept the defaults"))
	}

	// Read --contacts-file up front too, for the same reason: it used to be
	// read after the availability check, the guided form and the pricing
	// lookup, so a typo in the path cost all three.
	var contacts *coreapigo.ContactsRequest
	if registerContactsFile != "" {
		if contacts, err = cmdutil.ReadContactsFile(registerContactsFile); err != nil {
			return err
		}
	}

	// Check availability before collecting any further input. CheckAvailability
	// is used here (not ZoneCheck) because it's authoritative — it includes
	// pricing, premium status, and the reason a domain isn't available, all of
	// which we can cross-check against the subsequent GetPricingForDomain call.
	// Carried out of the availability check below: purchaseType tells the API
	// this is an aftermarket/expiring/backorder purchase rather than a plain
	// registration, and checkPrice is the price quoted for that specific
	// purchase type — which can differ from standard registration pricing.
	var checkPurchaseType *string
	var checkPrice *float64
	var quote string

	{
		stop := out.Spin("Checking availability of " + domainName + "…")
		checkResult, err := client.SDK().Domains.CheckAvailability(cmd.Context(),
			&coreapigo.AvailabilityRequest{DomainNames: []string{domainName}})
		stop()
		if err != nil {
			if u := unknownTLD(err, domainName); u != err {
				return u
			}
			return fmt.Errorf("checking availability: %w", err)
		}
		checkResult.Results = cmdutil.NonNil(checkResult.Results)
		if len(checkResult.Results) == 0 {
			// The API leaves out of its answer a name in a TLD it does not
			// know (foo.zzzz), so this is a usage error, as an unknown TLD
			// is everywhere else (#362).
			return cmdutil.NewUsageErrorHint(
				fmt.Errorf("%s is not available for registration: the API does not recognise its TLD", domainName),
				"check the TLD for typos (e.g. com, fr, co.uk)")
		}
		r := (checkResult.Results)[0]
		if !r.Purchasable {
			msg := domainName + " is not available for registration"
			if r.Reason != nil && *r.Reason != "" {
				msg += ": " + *r.Reason
			}
			return &cmdutil.UnavailableError{Msg: msg,
				Hint: "run 'namecom domain check <name>…' to find a name that is available"}
		}
		checkPurchaseType, checkPrice = nonDefaultPurchaseType(r)
		quote = registerQuote(r)
	}

	switch {
	case guided && dryRun:
		out.Hint("The guided form does not run under --dry-run; pass --years, --privacy or --autorenew to preview other options")
	case guided:
		// The form starts with privacy and auto-renew on: privacy costs
		// nothing at name.com, and a lapsed registration is the costlier
		// mistake. The flags keep their off defaults, so --yes and scripts
		// register exactly what they ask for.
		registerPrivacy, registerAutorenew = true, true
		if err := askRegister(domainName, quote); err != nil {
			return err
		}
	}

	// Fetch pricing first to show cost before charging. Quote the same term the
	// request body will carry — otherwise a multi-year registration quotes the
	// 1-year price and then sends it alongside years:N, which CreateDomainRequest
	// explicitly warns against ("If passing purchasePrice make sure to adjust it
	// accordingly").
	// The account balance is fetched alongside, for the confirmation (#271),
	// and so is the trademark claim (below), which needs only the purchase
	// type the availability check gave.
	balance := cmdutil.StartBalance(cmd)
	var claim *coreapigo.DomainClaimsCheckResponse
	var claimErr error
	claimDone := make(chan struct{})
	go func() {
		defer close(claimDone)
		claim, claimErr = lookupClaims(cmd, domainName, checkPurchaseType)
	}()
	stop := out.Spin("Checking pricing for " + domainName + "…")
	pricingYears := registerYears
	pricing, err := client.SDK().Domains.GetPricingForDomain(cmd.Context(),
		&coreapigo.GetPricingForDomainRequest{DomainName: domainName, Years: &pricingYears})
	stop()
	<-claimDone
	if err != nil {
		return fmt.Errorf("fetching pricing: %w", err)
	}

	// Decide the price the body will carry BEFORE prompting, and quote that
	// figure. Quoting GetPricingForDomain unconditionally meant an aftermarket
	// name or a --price override confirmed one amount and submitted another.
	var purchasePrice *float64
	if registerPrice > 0 {
		purchasePrice = &registerPrice
	} else if checkPrice != nil {
		// Non-registration purchases (aftermarket, expiring, backorder) require a
		// price, and it's the check result's price that applies — the separate
		// GetPricingForDomain call quotes standard registration pricing.
		purchasePrice = checkPrice
	} else if pricing.Premium && pricing.PurchasePrice != nil {
		// Premium domains require the confirmed price in the body. Use the price
		// we already fetched so the user isn't forced to pass --price manually.
		purchasePrice = pricing.PurchasePrice
	}

	// No narrowing conversion any more: the SDK takes years as int.
	years := registerYears
	payload := coreapigo.DomainCreatePayload{
		DomainName:       &domainName,
		AutorenewEnabled: &registerAutorenew,
		PrivacyEnabled:   &registerPrivacy,
	}

	body := coreapigo.CreateDomainRequest{
		Domain: &payload,
		Years:  &years,
	}
	body.Domain.Contacts = contacts
	if len(tldReqs) > 0 {
		body.TldRequirements = tldReqs
	}
	body.Domain.Nameservers = nameservers
	// Locked only when --lock was given: the API's default otherwise.
	if cmd.Flags().Changed("lock") {
		body.Domain.Locked = &registerLock
	}
	if promo != "" {
		body.PromoCode = &promo
	}
	body.PurchaseType = checkPurchaseType
	body.PurchasePrice = purchasePrice

	// Trademark claims. CreateDomainRequest: "When a domain has trademark
	// claims (as determined by the Domain Claims Check endpoint), you must
	// include the claims acknowledgment data in the domain creation request."
	// Without this the CLI simply could not register a TMCH-matched name.
	//
	// The claim is looked up before this, alongside the pricing, so the body
	// is complete before it is previewed or confirmed. Showing the notice and
	// collecting the acknowledgement stay after the price confirmation, in
	// the send callback below — they add nothing to the body, which already
	// carries the claim.
	if claimErr != nil {
		return claimErr
	}
	body.Claims = claimsInfo(claim)
	if dryRun && claim != nil {
		// Nothing is purchased, so there is nothing to acknowledge — but the
		// preview still shows the claims block the real request would carry,
		// which is the whole point of inspecting it first.
		renderClaimsNotice(out, claim)
		out.Hint("This domain has a trademark claim; registering it will require --acknowledge-claim")
	}

	// The spending gates (#226), checked against the price the body carries or,
	// when it carries none, the quote the API will charge.
	charged := body.PurchasePrice
	if charged == nil {
		charged = pricing.PurchasePrice
	}
	// The price the API quoted for this purchase, which a --price override
	// replaces in the body: the acquisition price for an aftermarket name,
	// the registration total for the term otherwise.
	quoted := checkPrice
	if quoted == nil {
		quoted = pricing.GetPurchasePrice()
	}
	if err := cmdutil.CheckMaxPrice(cmd, registerMaxPrice, domainName, charged); err != nil {
		return err
	}
	limitPrice := cmdutil.LimitPrice(charged, quoted)
	if checkPurchaseType != nil && checkPrice == nil {
		// An aftermarket name the check gave no price for: the registration
		// price quoted beside it is not what it costs.
		limitPrice = nil
	}
	if err := cmdutil.CheckPurchase(cmd, "POST", "/core/v1/domains", limitPrice); err != nil {
		return err
	}
	if registerPrice > 0 {
		warnPriceOverride(out, registerPrice, quoted, "registering "+domainName)
	}
	if kind := registerPremiumKind(body, pricing); kind != "" {
		note := kind + " purchase"
		if kind == "premium" && pricing.RenewalPrice != nil {
			note = "premium; renews at " + formatTermPrice(*pricing.RenewalPrice, years)
		}
		desc := fmt.Sprintf("%s costs %s (%s)", domainName, priceOrUnquoted(charged), note)
		if dryRun && !registerAccept {
			out.Hint(desc + "; buying it without the interactive prompt will require --accept-premium")
		}
		if err := cmdutil.RequireAcceptPremium(cmd, registerAccept, desc); err != nil {
			return err
		}
	}

	// RunWrite skips the prompt entirely under --dry-run. Asking a human to
	// confirm an action that will not happen is noise, and in a script Confirm
	// hard-errors ("pass --yes to confirm in non-interactive mode"), which made
	// --dry-run unusable in CI.
	var created *coreapigo.CreateDomainResponse
	sent, err := cmdutil.RunWrite(cmd, cmdutil.Write[coreapigo.CreateDomainRequest]{
		Method:  "POST",
		Path:    "/core/v1/domains",
		Body:    body,
		Prompt:  registerPrompt(domainName, body, pricing),
		Price:   limitPrice,
		Quote:   withQuoted(registerChargeQuote(body, pricing, charged), registerPrice > 0, quoted),
		Balance: balance,
	}, func(ctx context.Context, body coreapigo.CreateDomainRequest) error {
		if claim != nil {
			renderClaimsNotice(out, claim)
			if err := acknowledgeClaim(out, domainName); err != nil {
				return err
			}
		}
		stop := out.Spin("Registering " + domainName + "…")
		defer stop()
		// The root --idempotency-key (or an auto-generated one) is applied by
		// the client request editor; no per-command flag is needed or wanted
		// here.
		var err error
		created, err = client.SDK().Domains.CreateDomain(ctx, &body)
		return err
	})
	if err != nil || !sent {
		return err
	}

	if out.QuietMode {
		registered := domainName
		if created != nil && created.Domain != nil && created.Domain.DomainName != "" {
			registered = created.Domain.DomainName
		}
		out.Quiet(registered)
		return nil
	}

	switch out.Format {
	case output.FormatJSON:
		return out.JSON(created)
	case output.FormatYAML:
		return out.YAML(created)
	case output.FormatTSV:
		return out.TSVObject(created) // the keys JSON has (#325)
	default:
		// created.Domain is a pointer in the SDK where the generated client used
		// a value, so a response without a "domain" object panics rather than
		// printing an empty name. Fall back to the name we asked to register,
		// which is what the user typed and cannot be wrong here.
		registered := domainName
		if created.Domain != nil && created.Domain.DomainName != "" {
			registered = created.Domain.DomainName
		}
		out.Success(fmt.Sprintf("Registered %s (order #%d, total %s)", registered, created.Order, output.Money(created.TotalPaid)))
		// A new registration can trigger ICANN contact verification, and an
		// unverified contact can get the domain registry-locked (typically 15
		// days). The verification record is not queryable for ~10 minutes after
		// creation, so point at the check rather than performing it here.
		out.Hint(fmt.Sprintf("ICANN may require contact email verification — run "+
			"'namecom domain contacts get %s' in a few minutes to check", registered))
		out.Hint(fmt.Sprintf("Run 'namecom dns list %s' to add DNS records", registered))
		if !registerAutorenew {
			out.Hint(fmt.Sprintf("Run 'namecom domain autorenew on %s' to enable auto-renewal", registered))
		}
	}
	return nil
}

// registerPremiumKind names what makes this registration's price
// non-standard — the purchase type for an aftermarket, expiring or backorder
// purchase, or "premium" for a registry premium — or "" for a standard one.
func registerPremiumKind(body coreapigo.CreateDomainRequest, pricing *coreapigo.PricingResponse) string {
	switch {
	case body.PurchaseType != nil && *body.PurchaseType != "":
		return *body.PurchaseType
	case pricing.GetPremium():
		return "premium"
	}
	return ""
}

// registerChargeQuote is what a register dry run reports it would charge:
// charged, the price the body carries or the quote the API applies when it
// carries none. An acquisition price is a flat fee with no guaranteed term,
// so it states no years, as registerPrompt does.
func registerChargeQuote(body coreapigo.CreateDomainRequest, pricing *coreapigo.PricingResponse, charged *float64) *output.Quote {
	if body.PurchasePrice != nil && body.PurchaseType != nil {
		return cmdutil.ChargeQuote(charged, 0, *body.PurchaseType+", flat price")
	}
	years := 1
	if body.Years != nil {
		years = *body.Years
	}
	return cmdutil.ChargeQuote(charged, years, premiumNote(pricing.GetPremium()))
}

// premiumNote is the quote note for a registry premium price, or "".
func premiumNote(premium bool) string {
	if premium {
		return "premium"
	}
	return ""
}

// priceOrUnquoted renders a price for a gate's message.
func priceOrUnquoted(p *float64) string {
	if p == nil {
		return "an unquoted price"
	}
	return output.Money(*p)
}

// priceDiffers reports whether a and b are different amounts, compared in
// cents as CheckMaxPrice compares them.
func priceDiffers(a, b float64) bool {
	return math.Round(a*100) != math.Round(b*100)
}

// warnPriceOverride warns when --price sends an amount other than the one the
// API quoted. `register --price 1 --dry-run` previewed "Would charge: $1.00"
// for a $17.99 name, and nothing said that the purchase would be refused
// (#362): the API checks purchasePrice against its own price.
func warnPriceOverride(out *output.Config, override float64, quoted *float64, what string) {
	if quoted == nil || !priceDiffers(override, *quoted) {
		return
	}
	out.Warn(fmt.Sprintf("--price %s differs from the quoted price %s for %s; the API refuses a purchase at a price other than its own",
		output.Money(override), output.Money(*quoted), what))
}

// withQuoted adds the API's quote to the note of q when a --price override
// (overridden) replaced it with a different amount, so a dry run shows both:
// "$1.00 (1 year; --price, quoted $17.99)".
func withQuoted(q *output.Quote, overridden bool, quoted *float64) *output.Quote {
	if q == nil || !overridden || quoted == nil || !priceDiffers(q.Total, *quoted) {
		return q
	}
	note := "--price, quoted " + output.Money(*quoted)
	if q.Note != "" {
		note = q.Note + "; " + note
	}
	q.Note = note
	return q
}

// registerPrompt is the purchase confirmation for body: "Register acme.io for
// 2 years: $35.98 total (renews at $17.99/yr), with WHOIS privacy, without
// auto-renew?".
//
// The price it quotes is the one body carries, so the user approves the amount
// actually submitted; quoting GetPricingForDomain unconditionally meant an
// aftermarket name or a --price override confirmed one amount and submitted
// another (#83). pricing's registration price is quoted only when the body
// carries none — the API then charges exactly that.
//
// It read "for 2 year(s) at $35.98 total for 2 years", and said nothing of the
// privacy and auto-renew choices the body carries (#235). Auto-renew commits
// to future charges, so the renewal price is stated per year beside it.
func registerPrompt(domainName string, body coreapigo.CreateDomainRequest, pricing *coreapigo.PricingResponse) string {
	years := 1
	if body.Years != nil {
		years = *body.Years
	}
	choices := registerChoices(body.Domain)
	if body.PromoCode != nil {
		// The quote is the price before the promo's discount: no pricing
		// endpoint applies a promo code.
		choices += ", with promo code " + *body.PromoCode + " (price before its discount)"
	}
	if body.PurchasePrice != nil && body.PurchaseType != nil {
		// An acquisition price is a flat fee: the API documents that years on
		// create does not multiply it, so "/yr" or "total for N years" would
		// both misstate it. Nor does it guarantee the term for these purchase
		// types, so the prompt states none (#132); --years is still sent, so a
		// non-default one is flagged rather than silently confirmed.
		note := ""
		if years != 1 {
			note = fmt.Sprintf("; --years %d may not apply", years)
		}
		return fmt.Sprintf("Register %s at %s flat (%s, not per year%s), %s?",
			domainName, output.Money(*body.PurchasePrice), *body.PurchaseType, note, choices)
	}

	price := body.PurchasePrice
	if price == nil {
		price = pricing.GetPurchasePrice()
	}
	if price == nil {
		return fmt.Sprintf("Register %s for %s, %s?", domainName, output.Plural(years, "year"), choices)
	}
	amount := output.Money(*price)
	if years > 1 {
		// PricingResponse figures are totals for the requested term.
		amount += " total"
	}

	// A registry premium is charged on this purchase, and the renewal price is
	// often far lower — shoe.luxe is $1000.00 to register and $24.99 to renew.
	// "/yr" on the purchase price read as $1000 every year (#132).
	var notes []string
	if body.PurchasePrice != nil && pricing.GetPremium() {
		notes = append(notes, "premium")
	}
	if r := pricing.GetRenewalPrice(); r != nil {
		// RenewalPrice is "the total renewal cost for the requested years";
		// the spec prices N years as N times one, so this is the yearly rate.
		notes = append(notes, "renews at "+output.Money(math.Round(*r/float64(years)*100)/100)+"/yr")
	}
	if len(notes) > 0 {
		amount += " (" + strings.Join(notes, "; ") + ")"
	}
	return fmt.Sprintf("Register %s for %s: %s, %s?", domainName, output.Plural(years, "year"), amount, choices)
}

// registerChoices states the privacy and auto-renew settings a registration
// is sent with, for its prompt.
func registerChoices(d *coreapigo.DomainCreatePayload) string {
	var privacy, autorenew bool
	if d != nil {
		privacy = d.PrivacyEnabled != nil && *d.PrivacyEnabled
		autorenew = d.AutorenewEnabled != nil && *d.AutorenewEnabled
	}
	switch {
	case privacy && autorenew:
		return "with WHOIS privacy and auto-renew"
	case privacy:
		return "with WHOIS privacy, without auto-renew"
	case autorenew:
		return "with auto-renew, without WHOIS privacy"
	}
	return "without WHOIS privacy or auto-renew"
}

// renewPrompt is the renewal confirmation for body, quoting the price body
// carries — --price, or the premium price merged from the quote — and the
// standard renewal price only when it carries none. Quoting the standard price
// unconditionally meant `renew --price 1800` asked "at $2500.00/yr?" and then
// submitted 1800, the renew side of #83.
func renewPrompt(domainName string, body coreapigo.DomainsRenewDomainBody, standard *float64) string {
	years := 1
	if body.Years != nil {
		years = *body.Years
	}
	price := ""
	switch {
	case body.PurchasePrice != nil:
		price = formatTermPrice(*body.PurchasePrice, years)
	case standard != nil:
		price = formatTermPrice(*standard, years)
	}
	return fmt.Sprintf("Renew %s for %s at %s?", domainName, output.Plural(years, "year"), price)
}

// registerQuote is the price line the guided form shows, from the
// availability check, or "" when the check quoted none. The form used to show
// no price at all; the exact total for the chosen term is still confirmed
// after it, from the pricing lookup.
func registerQuote(r *coreapigo.SearchResult) string {
	if r == nil || r.PurchasePrice == nil {
		return ""
	}
	if pt, _ := nonDefaultPurchaseType(r); pt != nil {
		return fmt.Sprintf("%s purchase: $%.2f (a flat price; more years do not change it)", *pt, *r.PurchasePrice)
	}
	q := fmt.Sprintf("$%.2f for the first year", *r.PurchasePrice)
	if r.Premium != nil && *r.Premium {
		q = "Premium: " + q
	}
	if r.RenewalPrice != nil {
		q += fmt.Sprintf(", renews at $%.2f/yr", *r.RenewalPrice)
	}
	return q
}

// askRegister runs the guided register form. Replaceable in tests.
var askRegister = registerForm

func registerForm(domainName, quote string) error {
	yearsStr := "1"
	desc := "The total for the term is confirmed before anything is charged."
	if quote != "" {
		desc = quote + ". " + desc
	}
	form := huh.NewForm(
		huh.NewGroup(
			huh.NewNote().
				Title("Register "+domainName).
				Description(desc),
			huh.NewInput().
				Title("Years to register").
				Value(&yearsStr).
				Validate(func(s string) error {
					n, err := strconv.Atoi(s)
					if err != nil || n < 1 || n > 10 {
						return fmt.Errorf("enter a number between 1 and 10")
					}
					return nil
				}),
			huh.NewConfirm().
				Title("Enable WHOIS privacy?").
				Value(&registerPrivacy),
			huh.NewConfirm().
				Title("Enable auto-renewal?").
				Value(&registerAutorenew),
		),
	)
	if err := form.Run(); err != nil {
		return cmdutil.FormError(err)
	}
	if n, err := strconv.Atoi(yearsStr); err == nil {
		registerYears = n
	}
	return nil
}

func runRenew(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)

	if cmd.Flags().Changed("years") {
		if err := cmdutil.ValidYears(renewYears); err != nil {
			return err
		}
	}
	if cmd.Flags().Changed("price") {
		if err := cmdutil.ValidPrice(renewPrice); err != nil {
			return err
		}
	}
	if err := cmdutil.ValidMaxPrice(cmd, renewMaxPrice); err != nil {
		return err
	}
	if len(args) > 1 || args[0] == cmdutil.StdinArg {
		return runRenewMany(cmd, args)
	}
	domainName, err := cmdutil.OwnedDomainArg(cmd, args, 0)
	if err != nil {
		return err
	}

	// A dry run reads the domain first, so one for a domain not in this
	// account fails not_found, as the renewal would, rather than quoting a
	// price for it (#292). A real run lets the renewal itself refuse: the GET
	// would be a second request for the same answer. The expiry it reads
	// lets the preview say where the renewal takes it (#362).
	current, err := cmdutil.DryRunDomain(cmd, domainName)
	if err != nil {
		return err
	}
	if current != nil {
		previewRenewal(out, domainName, current.ExpireDate, renewYears, time.Now())
	}

	// Fetch pricing to show renewal cost before charging. Quote the same term
	// the request body will carry, so the price we show and the price we send
	// can't diverge on multi-year renewals.
	balance := cmdutil.StartBalance(cmd) // for the confirmation (#271)
	stop := out.Spin("Checking renewal pricing for " + domainName + "…")
	pricingYears := renewYears
	pricing, err := client.SDK().Domains.GetPricingForDomain(cmd.Context(),
		&coreapigo.GetPricingForDomainRequest{DomainName: domainName, Years: &pricingYears})
	stop()
	if err != nil {
		return fmt.Errorf("fetching pricing: %w", err)
	}

	years := renewYears
	body := coreapigo.DomainsRenewDomainBody{DomainName: domainName, Years: &years}
	if renewPrice > 0 {
		body.PurchasePrice = &renewPrice
	} else if pricing.Premium && pricing.RenewalPrice != nil {
		// Premium domains require the confirmed price in the body. Use the price
		// we already quoted above so the user isn't forced to pass --price
		// manually. Mirrors the same merge in runRegister.
		body.PurchasePrice = pricing.RenewalPrice
	}

	// The spending gates (#226), as in runRegister. A premium name renews at
	// its premium price, so renewing one is gated too.
	charged := body.PurchasePrice
	if charged == nil {
		charged = pricing.RenewalPrice
	}
	if err := cmdutil.CheckMaxPrice(cmd, renewMaxPrice, "renewing "+domainName, charged); err != nil {
		return err
	}
	path := fmt.Sprintf("/core/v1/domains/%s:renew", domainName)
	limitPrice := cmdutil.LimitPrice(charged, pricing.RenewalPrice)
	if err := cmdutil.CheckPurchase(cmd, "POST", path, limitPrice); err != nil {
		return err
	}
	if renewPrice > 0 {
		warnPriceOverride(out, renewPrice, pricing.GetRenewalPrice(), "renewing "+domainName)
	}
	if pricing.GetPremium() {
		desc := fmt.Sprintf("renewing %s costs %s (premium)", domainName, priceOrUnquoted(charged))
		if cmdutil.IsDryRun(cmd) && !renewAccept {
			out.Hint(desc + "; renewing it without the interactive prompt will require --accept-premium")
		}
		if err := cmdutil.RequireAcceptPremium(cmd, renewAccept, desc); err != nil {
			return err
		}
	}

	// See runRegister: --dry-run must not prompt, and must not hard-error in a
	// non-interactive shell for an action it will never perform.
	var renewed *coreapigo.RenewDomainResponse
	sent, err := cmdutil.RunWrite(cmd, cmdutil.Write[coreapigo.DomainsRenewDomainBody]{
		Method:  "POST",
		Path:    path,
		Body:    body,
		Price:   limitPrice,
		Prompt:  renewPrompt(domainName, body, pricing.RenewalPrice),
		Quote:   withQuoted(cmdutil.ChargeQuote(charged, years, premiumNote(pricing.GetPremium())), renewPrice > 0, pricing.GetRenewalPrice()),
		Balance: balance,
	}, func(ctx context.Context, body coreapigo.DomainsRenewDomainBody) error {
		var err error
		renewed, err = client.SDK().Domains.RenewDomain(ctx, &body)
		return err
	})
	if err != nil || !sent || out.Quiet() {
		return err
	}

	switch out.Format {
	case output.FormatJSON:
		return out.JSON(renewed)
	case output.FormatYAML:
		return out.YAML(renewed)
	case output.FormatTSV:
		return out.TSVObject(renewed) // the keys JSON has (#325)
	default:
		orderNum := 0
		if renewed.Order != nil {
			orderNum = *renewed.Order
		}
		totalPaid := 0.0
		if renewed.TotalPaid != nil {
			totalPaid = *renewed.TotalPaid
		}
		// Name the new expiry when the response carries it; otherwise say where
		// to find it.
		if renewed.Domain != nil && renewed.Domain.ExpireDate != nil {
			out.Success(fmt.Sprintf("Renewed %s until %s (order #%d, total %s)", domainName,
				renewed.Domain.ExpireDate.Format("2006-01-02"), orderNum, output.Money(totalPaid)))
		} else {
			out.Success(fmt.Sprintf("Renewed %s (order #%d, total %s)", domainName, orderNum, output.Money(totalPaid)))
			out.Hint(fmt.Sprintf("Run 'namecom domain get %s' to see the new expiry date", domainName))
		}
	}
	return nil
}

// maxTermYears is how far ahead of today a registration may run: registries
// refuse a renewal that would take the expiry past ten years from now.
const maxTermYears = 10

// previewRenewal says, for a renew dry run, where a renewal of years takes
// the domain's expiry, and warns when the registry is likely to refuse it or
// it is late: past ten years from now, or a domain already expired. The
// preview quoted a renewal of a long-expired domain, and a term past the
// limit, without a word (#362).
//
// The new expiry is the current one plus years: registries add a renewal to
// the expiry date, not to today, in the grace period after it too.
func previewRenewal(out *output.Config, domain string, expiry *time.Time, years int, now time.Time) {
	if expiry == nil || expiry.IsZero() {
		return
	}
	warnRenewal(out, domain, *expiry, years, now)
	out.Note(fmt.Sprintf("%s expires %s; renewing for %s runs it to %s",
		domain, expiry.Format("2006-01-02"), output.Plural(years, "year"), expiry.AddDate(years, 0, 0).Format("2006-01-02")))
}

// warnRenewal is previewRenewal's warnings.
func warnRenewal(out *output.Config, domain string, expiry time.Time, years int, now time.Time) {
	next := expiry.AddDate(years, 0, 0)
	if expiry.Before(now) {
		out.Warn(fmt.Sprintf("%s expired on %s; once its renewal grace period has passed, a renewal is refused or needs a redemption fee",
			domain, expiry.Format("2006-01-02")))
	}
	if limit := now.AddDate(maxTermYears, 0, 0); next.After(limit) {
		out.Warn(fmt.Sprintf("renewing %s for %s would run it to %s, more than %d years from today; the registry will refuse it",
			domain, output.Plural(years, "year"), next.Format("2006-01-02"), maxTermYears))
	}
}

// resolveClaims checks a domain for trademark claims and, when any exist,
// shows the notice and obtains the user's acknowledgement.
//
// The claims process is TMCH's: during a gTLD's claims period, registering a
// name matching a registered trademark requires the registrant to be shown a
// notice and to acknowledge it. The API mirrors that — the acknowledgement
// triple (claimId, notBefore, notAfter) must accompany the create request.
//
// Returns nil when the domain has no claims, which is the overwhelmingly common
// case and leaves the request body untouched. runRegister uses the three
// pieces separately so it can complete the body before confirming.
func resolveClaims(cmd *cobra.Command, out *output.Config, domainName string, purchaseType *string) (*coreapigo.DomainClaimsInfo, error) {
	claim, err := lookupClaims(cmd, domainName, purchaseType)
	if err != nil || claim == nil {
		return nil, err
	}
	renderClaimsNotice(out, claim)
	if err := acknowledgeClaim(out, domainName); err != nil {
		return nil, err
	}
	return claimsInfo(claim), nil
}

// lookupClaims returns the trademark claim on domainName for the purchase
// being made, or nil when there is none.
func lookupClaims(cmd *cobra.Command, domainName string, purchaseType *string) (*coreapigo.DomainClaimsCheckResponse, error) {
	client := cmdutil.APIClient(cmd)

	// Claims applicability is per-purchase-type: ResellerTldInfo.claimsCheckRequired
	// is "Array of valid purchase types if claims check is required for the TLD".
	// Sending an empty body defaults the API to "registration", so a landrush or
	// aftermarket acquisition of a trademarked name could report no claim — and
	// the gate would silently not fire for the transaction actually being made.
	body := coreapigo.DomainClaimsCheckRequest{Domain: domainName}
	if purchaseType != nil && *purchaseType != "" {
		pt := coreapigo.DomainClaimsCheckRequestPurchaseType(*purchaseType)
		body.PurchaseType = &pt
	}

	result, err := client.SDK().DomainInfo.CheckDomainClaims(cmd.Context(), &body)
	if err != nil {
		return nil, fmt.Errorf("checking trademark claims: %w", api.FromSDKError(err))
	}

	// No claim on this name: nothing to show, nothing to send.
	if result.ClaimID == nil || *result.ClaimID == "" {
		return nil, nil
	}
	return result, nil
}

// claimsInfo is the acknowledgement triple the create request carries for
// claim, or nil when there is no claim.
func claimsInfo(claim *coreapigo.DomainClaimsCheckResponse) *coreapigo.DomainClaimsInfo {
	if claim == nil {
		return nil
	}
	return &coreapigo.DomainClaimsInfo{
		ClaimID:   claim.ClaimID,
		NotBefore: claim.NotBefore,
		NotAfter:  claim.NotAfter,
	}
}

// acknowledgeClaim obtains the user's acknowledgement of a claim notice that
// has just been shown.
//
// The acknowledgement is deliberately NOT satisfied by --yes. --yes is a
// general-purpose "skip prompts" flag that people set globally in wrappers and
// aliases; letting it accept a legal notice on the user's behalf would mean
// acknowledging something nobody read. --acknowledge-claim has to be passed
// explicitly, and it exists only on this command.
func acknowledgeClaim(out *output.Config, domainName string) error {
	if registerAckClaim {
		return nil
	}
	if !output.IsInteractive() {
		return fmt.Errorf(
			"%s has a trademark claim against it — pass --acknowledge-claim to confirm you have "+
				"read the notice above and still want to register it (--yes does not cover this)", domainName)
	}
	// Interactive: the notice is on screen, so an explicit answer is a
	// genuine acknowledgement. Pass false for `yes` deliberately.
	ok, err := confirm(out, false, "Acknowledge this trademark claim and continue?", "")
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: trademark claim not acknowledged", cmdutil.ErrAborted)
	}
	return nil
}

// renderClaimsNotice displays the registry's own claim notice plus the matching
// trademarks. The notice text is supplied by the API and exists precisely to be
// shown to the registrant, so it is printed verbatim.
func renderClaimsNotice(out *output.Config, r *coreapigo.DomainClaimsCheckResponse) {
	lines := []string{"TRADEMARK CLAIM on " + r.Domain}
	if r.ClaimsNotice != nil && *r.ClaimsNotice != "" {
		lines = append(lines, *r.ClaimsNotice)
	} else {
		// The API's own documented claims_found example returns a claimId with
		// an empty claims array and no claimsNotice key at all. Without a
		// fallback the box would read only "TRADEMARK CLAIM on <domain>" while
		// the prompt asks the user to confirm they have read "the notice above".
		lines = append(lines,
			"This domain matches a registered trademark. Proceeding with registration",
			"acknowledges that you have received notice of this claim.")
	}
	for _, c := range cmdutil.NonNil(r.Claims) {
		desc := c.Trademark
		// Holder is a spec-required field and the most useful item in a
		// trademark notice — whose mark this is.
		if c.Holder != "" {
			desc += " — " + c.Holder
		}
		if c.Jurisdiction != nil && *c.Jurisdiction != "" {
			desc += " (" + *c.Jurisdiction
			if c.RegistrationNumber != nil && *c.RegistrationNumber != "" {
				desc += ", reg " + *c.RegistrationNumber
			}
			desc += ")"
		}
		lines = append(lines, "  • "+desc)
	}
	out.WarnBox(lines...)
}

// parseTLDRequirements turns repeated --tld-requirement key=value flags into
// the map the API expects. Some registries require extra fields, and IDN
// registrations require the character-set code; the spec declines to document
// them ("they vary wildly between registries and TLDs"), so the values are
// passed through verbatim and validated server-side.
func parseTLDRequirements(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	reqs := make(map[string]string, len(pairs))
	for _, p := range pairs {
		k, v, found := strings.Cut(p, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !found || k == "" {
			// A usage error: it was reported as an API error, exit 1, before
			// any request was made (#381).
			return nil, cmdutil.NewUsageError(fmt.Errorf("invalid --tld-requirement %q: expected key=value", p))
		}
		reqs[k] = v
	}
	return reqs, nil
}
