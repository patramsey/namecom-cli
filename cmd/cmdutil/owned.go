package cmdutil

import (
	"fmt"
	"strings"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/spf13/cobra"
	"golang.org/x/net/publicsuffix"
)

// OwnedDomainArg is DomainArg for a command on a domain in the account. It
// refuses a subdomain of one.
//
// The API answers for www.example.com, or anything else under example.com, as
// if example.com had been named. So `dns create www.example.com --type A`
// created a record at the apex, and `dns sync www.example.com --prune` pruned
// the whole zone.
//
// Commands on names that need not be in the account, such as `domain check`
// and `transfer create`, keep DomainArg. So do `dns history` and `dns undo`,
// which look the name up among the changes made under it.
func OwnedDomainArg(cmd *cobra.Command, args []string, n int) (string, error) {
	d, err := DomainArg(args, n)
	if err != nil {
		return "", err
	}
	return d, refuseSubdomain(cmd, d)
}

// OwnedDomainArgs is DomainArgs with OwnedDomainArg's check of each name.
func OwnedDomainArgs(cmd *cobra.Command, args []string) ([]string, error) {
	domains, err := DomainArgs(cmd, args)
	if err != nil {
		return nil, err
	}
	for _, d := range domains {
		if err := refuseSubdomain(cmd, d); err != nil {
			return nil, err
		}
	}
	return domains, nil
}

// refuseSubdomain returns a usage error when name is a subdomain of a domain
// in the account. The public suffix list settles nearly every name without a
// request. It does not know every suffix a registry sells under, so a name it
// calls a subdomain is only refused once the API has said which domain it is.
func refuseSubdomain(cmd *cobra.Command, name string) error {
	if !looksLikeSubdomain(name) {
		return nil
	}
	d, err := APIClient(cmd).SDK().Domains.GetDomain(cmd.Context(), &coreapigo.GetDomainRequest{DomainName: name})
	if IsNotFound(err) {
		return nil // the command reports it, or not, as --if-exists asks
	}
	if err != nil {
		return api.FromSDKError(err)
	}
	if err := RequireField("the domain name", d.DomainName); err != nil {
		return err
	}
	domain := CanonicalDomain(d.DomainName)
	host, ok := strings.CutSuffix(name, "."+domain)
	if !ok {
		return nil
	}
	hint := fmt.Sprintf("pass %s; what you change there applies to the whole domain", domain)
	if f := cmd.Flags().Lookup("host"); f != nil {
		hint = "pass " + domain
		if !f.Changed || f.Value.String() == "@" || f.Value.String() == "" {
			hint += " --host " + host
		}
	}
	return NewUsageErrorHint(fmt.Errorf("%s is not a domain in your account: it is a name under %s", name, domain), hint)
}

// looksLikeSubdomain reports whether name has more labels than a domain
// registered under its public suffix: www.example.co.uk, not example.co.uk.
func looksLikeSubdomain(name string) bool {
	registered, err := publicsuffix.EffectiveTLDPlusOne(name)
	return err == nil && registered != name
}
