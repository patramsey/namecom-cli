package cmdutil

import (
	"errors"

	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/config"
	"github.com/spf13/cobra"
)

// The limits of config.Limits are enforced by the API client's transport. The
// checks here ask it the same question earlier, so that a refused command
// stops before it prompts or sends the reads leading up to its write (#398).

// CheckReadOnly refuses cmd, a write, when l is read-only: before it runs, so
// it asks nothing and reads nothing first. Under --dry-run it warns, as
// --max-price does, and the preview goes on. `namecom api` is left to
// RunWrite, since only its method says whether it writes.
func CheckReadOnly(cmd *cobra.Command, l config.Limits) error {
	if !l.ReadOnly || Kind(cmd) != KindWrite || cmd.Annotations[RawOutputAnnotation] != "" {
		return nil
	}
	return limitVerdict(cmd, api.ReadOnlyError(l))
}

// CheckPurchase refuses a purchase above the profile's max_price, or one with
// no known price. A command calls it beside CheckMaxPrice, ahead of its other
// gates; it passes a dry run, for which RunWrite gives the warning. price is
// from LimitPrice.
func CheckPurchase(cmd *cobra.Command, method, path string, price *float64) error {
	if IsDryRun(cmd) {
		return nil
	}
	return client(cmd).CheckLimits(method, path, price)
}

// LimitPrice is the price max_price is checked against: the higher of charged,
// what the request says it pays, and quoted, the API's own price. Checking
// charged alone would let --price 1 past the limit. It is nil, which is
// refused, when the API quoted nothing.
func LimitPrice(charged, quoted *float64) *float64 {
	if quoted == nil || charged == nil || *charged <= *quoted {
		return quoted
	}
	return charged
}

// checkWriteLimits is RunWrite's check of one write.
func checkWriteLimits(cmd *cobra.Command, method, path string, price *float64) error {
	err := client(cmd).CheckLimits(method, path, price)
	if limit, ok := errors.AsType[*api.LimitError](err); ok && limit.ReadOnly &&
		IsDryRun(cmd) && cmd.Annotations[RawOutputAnnotation] == "" {
		return nil // CheckReadOnly has warned
	}
	return limitVerdict(cmd, err)
}

// limitVerdict is err, or under --dry-run a warning in its place.
func limitVerdict(cmd *cobra.Command, err error) error {
	limit, ok := errors.AsType[*api.LimitError](err)
	if !ok || !IsDryRun(cmd) {
		return err
	}
	Out(cmd).Warn(limit.Reason + "; without --dry-run this would be refused and nothing sent")
	return nil
}

// client is the context's API client, or nil, whose limits are none.
func client(cmd *cobra.Command) *api.Client {
	c, _ := cmd.Context().Value(KeyClient).(*api.Client)
	return c
}
