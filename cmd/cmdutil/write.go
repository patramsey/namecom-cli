package cmdutil

import (
	"context"
	"math"

	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

// NoBody is the body type of a Write whose request carries no body a user
// would recognise — a DELETE, or a POST the SDK sends as an EmptyObject
// placeholder. RunWrite previews no body for it.
type NoBody struct{}

// Write describes one mutating API request, so that RunWrite can preview it,
// confirm it and send it from the same value.
//
// The value in Body is what --dry-run prints and what send receives. A command
// builds it once, before RunWrite is called, and never again: a preview
// assembled separately from the request — from flags, from a copy, or not at
// all — is how dry-run output has repeatedly drifted from what was sent.
type Write[B any] struct {
	// Method and Path are printed by --dry-run. The package drift tests pin
	// them against the request the command really makes.
	Method, Path string

	// Body is previewed verbatim on --dry-run and handed unchanged to send.
	// Use NoBody for a request without one.
	Body B

	// Preview, when set, derives the value --dry-run prints from Body. It
	// exists to redact secrets (a transfer's auth code) and must not do
	// anything else: every other field should reach the preview as sent.
	Preview func(B) any

	// Prompt is the confirmation question. Empty means the command does not
	// confirm. RunWrite adds the PromptContext line under it, so the question
	// need not name the account or environment. Text that quotes the request — a price, a year count — should
	// be computed from Body so the question describes what is sent.
	Prompt string

	// Quote, when set, is what the request would charge. --dry-run reports
	// it: a "quote" field in JSON and YAML, a "Would charge" line in table
	// mode. It changes nothing else.
	Quote *output.Quote

	// Price is what a purchase would charge, from LimitPrice, for the
	// profile's max_price. A purchase without one is refused when there is a
	// max_price, so forgetting it cannot let one through (#398).
	Price *float64

	// Balance, when set, is the account-balance lookup a purchase started
	// with StartBalance. The confirmation line and the dry-run quote carry
	// the balance when it arrived; a failed lookup leaves both as they were.
	Balance *Balance

	// Spin is the spinner text shown while send runs. Empty shows none, which
	// is required when send itself may prompt.
	Spin string

	// SideEffects are what the API changes beyond the request, one
	// self-contained sentence each: the records an email or URL forwarding
	// replaces (#358). --dry-run reports them — a "sideEffects" array in
	// JSON and YAML, a "Would also" line each in table mode. A write with
	// any should set a Prompt naming them, so they are confirmed.
	SideEffects []string

	// Refund, when set, is what a refund would return. --dry-run reports
	// it: a "refund" field in JSON and YAML, a "Would refund" line in table
	// mode. It changes nothing else.
	Refund *output.Refund
}

// confirmFunc is Confirm, replaceable in tests so the decline path can be
// exercised without a terminal.
var confirmFunc = Confirm

// RunWrite runs the dry-run / confirm / send sequence every mutating command
// shares, in the one order that is correct:
//
// Before any of it, a write the profile's limits refuse is an error, or a
// warning under --dry-run.
//
//  1. Under --dry-run it prints the request and returns sent=false. It never
//     prompts — a dry run in CI has no terminal, and asking a human to
//     approve something that will not happen is noise — and never calls send.
//     A body the preview cannot encode is returned as the error.
//  2. Otherwise, when Prompt is set, it confirms (honouring --yes). A decline
//     returns sent=false and ErrAborted, so the command exits 1 (#236).
//  3. It calls send with w.Body, under the spinner if Spin is set.
//
// sent reports whether send was called. When it was, err is send's error.
// Callers render their result only when sent && err == nil.
func RunWrite[B any](cmd *cobra.Command, w Write[B], send func(ctx context.Context, body B) error) (sent bool, err error) {
	out := Out(cmd)

	if err := checkWriteLimits(cmd, w.Method, w.Path, w.Price); err != nil {
		return false, err
	}

	if IsDryRun(cmd) {
		ctx, quote := "", w.Quote
		if quote != nil {
			q := *quote
			q.Balance = w.Balance.Wait()
			quote = &q
			ctx = withBalance(cmd, AccountContext(cmd), &q.Total, q.Balance)
		}
		return false, out.DryRunOne(output.DryRunRequest{
			Method: w.Method, Path: w.Path, Body: previewOf(w),
			Quote: quote, SideEffects: w.SideEffects, Refund: w.Refund,
		}, ctx)
	}

	if w.Prompt != "" {
		detail := PromptContext(cmd)
		if w.Balance != nil {
			var total *float64
			if w.Quote != nil {
				total = &w.Quote.Total
			}
			detail = PurchaseContext(cmd, total, w.Balance.Wait())
		}
		if err := confirmDetail(cmd, w.Prompt, detail); err != nil {
			return false, err
		}
	}

	stop := func() {}
	if w.Spin != "" {
		stop = out.Spin(w.Spin)
	}
	err = send(api.ContextWithPrice(cmd.Context(), w.Price), w.Body)
	stop()
	// So a 5xx or an unreadable reply warns that the change may have been
	// made, which a read's error must not say.
	return true, api.MarkWrite(err)
}

// RunWrites is RunWrite for one command acting on several targets, such as
// `dns delete D 1 2 3`. It keeps RunWrite's order, once for the whole set:
//
//  1. Under --dry-run it previews every request — one array in JSON and YAML
//     — and returns 0 without prompting or sending.
//  2. Otherwise, when prompt is set, it confirms once. The prompt should list
//     every target, since one yes approves them all. The writes' own Prompt
//     fields are not used.
//  3. It sends each write's Body in order and stops at the first failure.
//
// done is how many writes were sent successfully, so the caller can report
// writes[:done] as made; on a failure, writes[done] is the one that failed.
// Purchases, each write with a Quote, are previewed and confirmed with their
// total and the Balance of the first.
//
// A dry run or a decline returns 0, with ErrAborted for the decline. A single
// write is handed to RunWrite with prompt as its Prompt.
func RunWrites[B any](cmd *cobra.Command, prompt string, writes []Write[B], send func(ctx context.Context, body B) error) (done int, err error) {
	// One target is RunWrite exactly, so a list that came down to one name
	// previews a request object, not an array of one.
	if len(writes) == 1 {
		w := writes[0]
		w.Prompt = prompt
		sent, err := RunWrite(cmd, w, send)
		if sent && err == nil {
			return 1, nil
		}
		return 0, err
	}

	out := Out(cmd)

	total := totalQuote(writes)
	for _, w := range writes {
		if err := checkWriteLimits(cmd, w.Method, w.Path, w.Price); err != nil {
			return 0, err
		}
	}

	if IsDryRun(cmd) {
		reqs := make([]output.DryRunRequest, len(writes))
		for i, w := range writes {
			reqs[i] = output.DryRunRequest{Method: w.Method, Path: w.Path, Body: previewOf(w), Quote: w.Quote}
		}
		if total == nil {
			return 0, out.DryRunAll(reqs)
		}
		total.Balance = writes[0].Balance.Wait()
		return 0, out.DryRunPurchases(reqs, total, withBalance(cmd, AccountContext(cmd), &total.Total, total.Balance))
	}

	if prompt != "" {
		detail := PromptContext(cmd)
		if total != nil {
			detail = PurchaseContext(cmd, &total.Total, writes[0].Balance.Wait())
		}
		if err := confirmDetail(cmd, prompt, detail); err != nil {
			return 0, err
		}
	}

	for i, w := range writes {
		stop := func() {}
		if w.Spin != "" {
			stop = out.Spin(w.Spin)
		}
		err := send(api.ContextWithPrice(cmd.Context(), w.Price), w.Body)
		stop()
		if err != nil {
			return i, api.MarkWrite(err)
		}
	}
	return len(writes), nil
}

// totalQuote is what writes charge together, or nil unless every one of them
// has a quote.
func totalQuote[B any](writes []Write[B]) *output.Quote {
	var total *output.Quote
	for _, w := range writes {
		if w.Quote == nil {
			return nil
		}
		if total == nil {
			total = &output.Quote{Currency: w.Quote.Currency}
		}
		total.Total += w.Quote.Total
	}
	if total != nil {
		total.Total = math.Round(total.Total*100) / 100
		total.Note = output.Plural(len(writes), "purchase")
	}
	return total
}

// ConfirmWrite is RunWrite's confirmation step on its own, shared by RunWrite
// and RunWrites, and for a command whose writes are not a plain list —
// `dns sync` confirms its whole plan once. It honours --yes, adds the
// PromptContext line, and returns ErrAborted for a decline. StubConfirm stubs
// it, so it stubs RunWrite's and RunWrites' prompts too.
// A command calling it must handle --dry-run first: a dry run never prompts.
func ConfirmWrite(cmd *cobra.Command, prompt string) error {
	return confirmDetail(cmd, prompt, PromptContext(cmd))
}

// confirmDetail is ConfirmWrite with the line under the question supplied.
func confirmDetail(cmd *cobra.Command, prompt, detail string) error {
	ok, err := confirmFunc(Out(cmd), IsYes(cmd), prompt, detail)
	if err != nil {
		return err
	}
	if !ok {
		return ErrAborted
	}
	return nil
}

// previewOf returns the value --dry-run prints for w: nothing for NoBody, the
// redacted form when Preview is set, and Body itself otherwise.
func previewOf[B any](w Write[B]) any {
	if _, ok := any(w.Body).(NoBody); ok {
		return nil
	}
	if w.Preview != nil {
		return w.Preview(w.Body)
	}
	return w.Body
}

// StubConfirm makes every confirmation — RunWrite, RunWrites, ConfirmWrite —
// answer with the question
// it would have asked, and returns a function that restores the real prompt.
// The stub ignores --yes. It is for tests outside this package, which cannot
// otherwise reach the decline path without a terminal:
//
//	defer cmdutil.StubConfirm(func(string) bool { return false })()
func StubConfirm(answer func(prompt string) bool) func() {
	prev := confirmFunc
	confirmFunc = func(_ *output.Config, _ bool, msg, _ string) (bool, error) {
		return answer(msg), nil
	}
	return func() { confirmFunc = prev }
}
