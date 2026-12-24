package domain

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

// renewal is one domain `domain renew` was given among several: its write,
// what the write charges, and the expiry it leads to.
type renewal struct {
	domain  string
	charged float64
	premium bool
	expiry  *time.Time // before the renewal; nil when the API gives none
	write   cmdutil.Write[coreapigo.DomainsRenewDomainBody]
}

// runRenewMany renews several domains, or a list on stdin, for one term each.
//
// A renewal charges and cannot be repeated safely, so it differs from the
// toggles. Every domain is read and quoted before anything is sent: one that
// is missing, or has no price, fails the command with nothing charged. The
// confirmation, --max-price and the balance warning are all about the total.
// When one fails, the rest are not sent, and the error says how to renew only
// those: running the same command again would pay twice for the first ones.
func runRenewMany(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)
	domains, err := cmdutil.OwnedDomainArgs(cmd, args)
	if err != nil {
		return err
	}
	if cmd.Flags().Changed("price") {
		return cmdutil.NewUsageError(errors.New("--price is the price of one renewal, so it cannot be used with a list of domains; --max-price caps their total"))
	}
	if len(domains) > 1 {
		if err := refuseSharedKey(cmd); err != nil {
			return err
		}
	}

	balance := cmdutil.StartBalance(cmd)
	stop := out.Spin(fmt.Sprintf("Checking renewal pricing for %s…", output.Plural(len(domains), "domain")))
	renewals, err := cmdutil.FetchEach(cmd.Context(), domains, func(ctx context.Context, d string) (renewal, error) {
		return quoteRenewal(ctx, client, d)
	})
	stop()
	if err != nil {
		return err
	}

	total := 0.0
	var premium []string
	writes := make([]cmdutil.Write[coreapigo.DomainsRenewDomainBody], len(renewals))
	for i, r := range renewals {
		total += r.charged
		if r.expiry != nil {
			warnRenewal(out, r.domain, *r.expiry, renewYears, time.Now())
		}
		if r.premium {
			premium = append(premium, fmt.Sprintf("%s for %s", r.domain, output.Money(r.charged)))
		}
		r.write.Balance = balance
		writes[i] = r.write
	}
	total = math.Round(total*100) / 100
	what := "renewing " + output.Plural(len(domains), "domain")
	if err := cmdutil.CheckMaxPrice(cmd, renewMaxPrice, what, &total); err != nil {
		return err
	}
	for _, w := range writes {
		if err := cmdutil.CheckPurchase(cmd, w.Method, w.Path, w.Price); err != nil {
			return err
		}
	}
	if len(premium) > 0 {
		desc := what + " includes premium renewals: " + strings.Join(premium, ", ")
		if cmdutil.IsDryRun(cmd) && !renewAccept {
			out.Hint(desc + "; without the interactive prompt this will require --accept-premium")
		}
		if err := cmdutil.RequireAcceptPremium(cmd, renewAccept, desc); err != nil {
			return err
		}
	}

	var renewed []*coreapigo.RenewDomainResponse
	sent := 0
	done, err := cmdutil.RunWrites(cmd, renewManyPrompt(renewals, total), writes,
		func(ctx context.Context, body coreapigo.DomainsRenewDomainBody) error {
			sent++
			r, err := client.SDK().Domains.RenewDomain(ctx, &body)
			if err != nil {
				return err
			}
			renewed = append(renewed, r)
			return nil
		})
	if cmdutil.IsDryRun(cmd) {
		return err
	}

	res := out.Results()
	res.Purchases = true
	paid := 0.0
	for i, r := range renewed {
		it := renewedItem(domains[i], r)
		if it.TotalPaid != nil {
			paid += *it.TotalPaid
		}
		res.Add(it)
	}
	res.Print(fmt.Sprintf("Renewed %s, total %s", output.Plural(done, "domain"), output.Money(paid)))
	if err != nil && sent > done { // not a refusal before the first was sent
		return renewStopped(cmd, err, domains, done)
	}
	return err
}

// quoteRenewal reads and prices one domain. The domain is read for its new
// expiry, and because pricing is quoted for names outside the account too.
func quoteRenewal(ctx context.Context, client *api.Client, domain string) (renewal, error) {
	d, err := client.SDK().Domains.GetDomain(ctx, &coreapigo.GetDomainRequest{DomainName: domain})
	if err != nil {
		return renewal{}, domainError(err, domain)
	}
	years := renewYears
	pricing, err := client.SDK().Domains.GetPricingForDomain(ctx, &coreapigo.GetPricingForDomainRequest{DomainName: domain, Years: &years})
	if err != nil {
		return renewal{}, fmt.Errorf("fetching pricing for %s: %w", domain, api.FromSDKError(err))
	}
	if pricing == nil || pricing.RenewalPrice == nil {
		return renewal{}, fmt.Errorf("no renewal price was quoted for %s, so nothing was renewed; leave it out, or renew it on its own", domain)
	}
	r := renewal{domain: domain, charged: *pricing.RenewalPrice, premium: pricing.GetPremium()}
	body := coreapigo.DomainsRenewDomainBody{DomainName: domain, Years: &years}
	if r.premium { // see runRenew
		body.PurchasePrice = pricing.RenewalPrice
	}
	if d != nil && d.ExpireDate != nil && !d.ExpireDate.IsZero() {
		r.expiry = d.ExpireDate
	}
	r.write = cmdutil.Write[coreapigo.DomainsRenewDomainBody]{
		Method: "POST",
		Path:   fmt.Sprintf("/core/v1/domains/%s:renew", domain),
		Body:   body,
		Price:  pricing.RenewalPrice,
		Quote:  cmdutil.ChargeQuote(pricing.RenewalPrice, years, premiumNote(r.premium)),
		Spin:   "Renewing " + domain + "…",
	}
	return r, nil
}

// renewManyPrompt asks about the total, with each domain's part of it.
func renewManyPrompt(renewals []renewal, total float64) string {
	term := output.Plural(renewYears, "year")
	if len(renewals) == 1 {
		return renewPrompt(renewals[0].domain, renewals[0].write.Body, &renewals[0].charged)
	}
	lines := make([]string, len(renewals))
	for i, r := range renewals {
		lines[i] = fmt.Sprintf("%s  %s", r.domain, output.Money(r.charged))
		if r.premium {
			lines[i] += " (premium)"
		}
		if r.expiry != nil {
			lines[i] += ", until " + r.expiry.AddDate(renewYears, 0, 0).Format("2006-01-02")
		}
	}
	return fmt.Sprintf("Renew these %d domains for %s each, %s in total?\n  %s",
		len(renewals), term, output.Money(total), strings.Join(lines, "\n  "))
}

func renewedItem(domain string, r *coreapigo.RenewDomainResponse) output.ResultItem {
	it := output.ResultItem{Domain: domain, Changed: true}
	msg := "Renewed " + domain
	if r != nil {
		it.TotalPaid = r.TotalPaid
		if r.Domain != nil && r.Domain.ExpireDate != nil {
			it.ExpireDate = r.Domain.ExpireDate.Format(time.RFC3339)
			msg += " until " + r.Domain.ExpireDate.Format("2006-01-02")
		}
		var parts []string
		if r.Order != nil {
			it.Order = *r.Order
			parts = append(parts, fmt.Sprintf("order #%d", *r.Order))
		}
		if r.TotalPaid != nil {
			parts = append(parts, "total "+output.Money(*r.TotalPaid))
		}
		if len(parts) > 0 {
			msg += " (" + strings.Join(parts, ", ") + ")"
		}
	}
	it.Message = msg
	return it
}

// renewStoppedError is the failure of domains[done], with a hint that renews
// what is left and nothing twice.
type renewStoppedError struct {
	error
	hint string
}

func (e *renewStoppedError) Unwrap() error    { return e.error }
func (e *renewStoppedError) UserHint() string { return e.hint }

func renewStopped(cmd *cobra.Command, err error, domains []string, done int) error {
	failed, rest := domains[done], domains[done:]
	err = cmdutil.APIClient(cmd).OutcomeUnknown(err)
	hint := ""
	if _, unknown := errors.AsType[*api.OutcomeUnknownError](err); unknown {
		rest = rest[1:]
		hint = fmt.Sprintf("%s may have been renewed: check its expiry with 'namecom domain get %s' before renewing it again", failed, failed)
	}
	if len(rest) > 0 && len(rest) < len(domains) {
		if hint != "" {
			hint += "; "
		}
		hint += fmt.Sprintf("to renew the rest and none twice, run 'namecom domain renew %s --years %d'", strings.Join(rest, " "), renewYears)
	}
	err = fmt.Errorf("renewing %s: %w — renewed %d of %d domains", failed, err, done, len(domains))
	if hint == "" {
		return err
	}
	return &renewStoppedError{err, hint}
}

// refuseSharedKey refuses --idempotency-key for several POSTs: the key names
// one request, and the API may answer the second with the first's result.
func refuseSharedKey(cmd *cobra.Command) error {
	if f := cmd.Flags().Lookup("idempotency-key"); f == nil || !f.Changed {
		return nil
	}
	return cmdutil.NewUsageErrorHint(errors.New("--idempotency-key names one request, so it cannot be used with several domains"),
		"run the command once for each domain, each with its own key")
}
