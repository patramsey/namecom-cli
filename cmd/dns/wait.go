package dns

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/dnsquery"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

var (
	// waitServed and waitTimeout are --wait and --wait-timeout, which
	// `dns create` and `dns update` share.
	waitServed  bool
	waitTimeout time.Duration
)

// waitHelp is the --wait paragraph of both commands' help.
const waitHelp = `--wait returns once every one of the domain's nameservers serves the record,
for up to --wait-timeout. The record prints as soon as it is saved. If the
wait ends first, by the timeout or Ctrl-C, the change is still made: exit
code 7 says so, and the command must not be repeated. A resolver that had
the old record cached can go on returning it until its TTL runs out.`

// The pause between two rounds of asking the nameservers starts at
// waitFirst and grows by half to waitMost. Replaced in tests.
var waitFirst, waitMost = 2 * time.Second, 15 * time.Second

func init() {
	for _, c := range []*cobra.Command{createCmd, updateCmd} {
		c.Flags().BoolVar(&waitServed, "wait", false, "return once every nameserver of the domain serves the record")
		c.Flags().DurationVar(&waitTimeout, "wait-timeout", 5*time.Minute, "how long --wait waits; ending without the record served is exit code 7")
		c.Long = strings.TrimSpace(c.Long + "\n\n" + waitHelp)
	}
}

// waiter is --wait for one record: the nameservers to ask, found before the
// write. A nil waiter, without --wait, does nothing.
type waiter struct {
	cmd     *cobra.Command
	domain  string
	servers []*dnsquery.Server
}

// prepareWait checks, before anything is sent, that --wait can end well: a
// domain whose nameservers are not name.com's would never serve the record,
// and an ANAME cannot be recognised when it is. It asks DNS, not the API.
// Under --dry-run nothing is sent, so there is nothing to wait for.
func prepareWait(cmd *cobra.Command, domain, rtype string) (*waiter, error) {
	if !waitServed {
		if cmd.Flags().Changed("wait-timeout") {
			return nil, cmdutil.NewUsageError(errors.New("--wait-timeout needs --wait"))
		}
		return nil, nil
	}
	if waitTimeout <= 0 {
		return nil, cmdutil.NewUsageError(fmt.Errorf("--wait-timeout must be positive (got %s)", waitTimeout))
	}
	if strings.EqualFold(rtype, "ANAME") {
		return nil, cmdutil.NewUsageErrorHint(errors.New("--wait cannot follow an ANAME record: nameservers serve it as its target's addresses"), "leave out --wait")
	}
	if cmdutil.IsDryRun(cmd) {
		return nil, nil
	}
	out := cmdutil.Out(cmd)
	stop := out.Spin("Finding the domain's nameservers…")
	servers, ours, err := nameservers(cmd.Context(), out, domain)
	stop()
	if err != nil {
		if e, ok := errors.AsType[*dnsError](err); ok {
			e.msg = "--wait: " + e.msg + "; nothing was sent"
		}
		return nil, err
	}
	if !ours {
		return nil, cmdutil.NewUsageErrorHint(
			fmt.Errorf("--wait would never end: %s is delegated to %s, not to name.com's nameservers, so a record here is not served; nothing was sent", domain, serverNames(servers)),
			fmt.Sprintf("leave out --wait to save the record anyway, or see 'namecom domain set-ns --help' to move %s to name.com's nameservers", domain))
	}
	if out.Sandbox {
		out.Warn("the public DNS does not serve sandbox records, so --wait is likely to time out")
	}
	return &waiter{cmd: cmd, domain: domain, servers: servers}, nil
}

// after waits for rec, once it has been printed with result err: the record
// `dns create` or `dns update` saved, or found already there. old is the
// record as it was before an update, or nil. rtype and host are what was
// asked for, in case the API's reply left them out.
func (w *waiter) after(err error, rec, old *coreapigo.Record) error {
	if err != nil || w == nil || rec == nil {
		return err
	}
	return w.wait(rec, old)
}

// savedRecord is the record a write saved: as the API returned it, with
// anything its reply left out taken from what was sent.
func savedRecord(got *coreapigo.Record, rtype, host, answer string, ttl, priority *int64) *coreapigo.Record {
	rec := coreapigo.Record{Type: &rtype, Host: &host, Answer: &answer, TTL: derefInt64(ttl), Priority: priority}
	if got == nil {
		return &rec
	}
	rec.ID = got.ID
	if derefStr(got.Answer) != "" {
		rec.Answer = got.Answer
	}
	if got.TTL > 0 {
		rec.TTL = got.TTL
	}
	if got.Priority != nil {
		rec.Priority = got.Priority
	}
	return &rec
}

// wait asks the nameservers, less and less often, until each has served rec.
func (w *waiter) wait(rec, old *coreapigo.Record) error {
	out := cmdutil.Out(w.cmd)
	rtype, host := strings.ToUpper(derefStr(rec.Type)), derefStr(rec.Host)
	fqdn, err := recordFQDN(host, w.domain)
	if err != nil {
		return w.incomplete(rec, "the host is not a DNS name", nil)
	}
	// Ctrl-C ends the wait, not the program: it still has to say that the
	// change was made.
	ctx, stop := signal.NotifyContext(w.cmd.Context(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()

	start := time.Now()
	deadline, _ := ctx.Deadline()
	total := len(w.servers)
	spin := out.StartSpinner(fmt.Sprintf("Waiting for %s to serve it…", serverCount(total)))
	defer spin.Stop()
	pause := waitFirst
	pending := w.servers
	var states []checkedServer
	for {
		left, now := w.round(ctx, pending, rtype, fqdn, rec, old)
		// A round the timeout cut short says only that; what the round
		// before it found is what to report. The clock is read too: a query's
		// network deadline can pass a moment before ctx says it has ended.
		if (ctx.Err() == nil && time.Now().Before(deadline)) || states == nil {
			states = now
		}
		if len(left) == 0 {
			spin.Stop()
			out.Note(fmt.Sprintf("Served by %s after %s", serverCount(total), time.Since(start).Round(time.Second)))
			return nil
		}
		pending = left
		spin.Update(fmt.Sprintf("Waiting for %s to serve it: %d of %d do…", output.Plural(total, "nameserver"), total-len(left), total))
		t := time.NewTimer(pause)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			spin.Stop()
			why := fmt.Sprintf("--wait-timeout of %s", waitTimeout)
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				why = "it was interrupted"
			}
			return w.incomplete(rec, why, states)
		}
		pause = min(pause+pause/2, waitMost)
	}
}

// round asks each of servers once, together, and returns the ones that do
// not serve rec yet and what each does instead.
func (w *waiter) round(ctx context.Context, servers []*dnsquery.Server, rtype, fqdn string, rec, old *coreapigo.Record) (left []*dnsquery.Server, states []checkedServer) {
	all := make([]checkedServer, len(servers))
	var wg sync.WaitGroup
	for i, srv := range servers {
		wg.Go(func() {
			srv.Retry()
			ans, err := srv.Query(ctx, fqdn, rtype)
			got := readAnswer(rtype, fqdn, w.domain, ans, err)
			v := waitVerdict(got, rec, old)
			all[i] = checkedServer{Nameserver: srv.Name, Status: v.status, Detail: v.detail, Served: got.texts(), Unlisted: []string{}}
		})
	}
	wg.Wait()
	for i, s := range all {
		if s.Status != servedLive {
			left = append(left, servers[i])
			states = append(states, s)
		}
	}
	return left, states
}

// waitVerdict is whether got shows the change to rec. Other values at the
// host are not known here, only rec's, so beside others its TTL is not
// compared: a nameserver gives them all one, which may be another's. After an
// update that changed the answer, the old one must be gone too.
func waitVerdict(got rrset, rec, old *coreapigo.Record) verdict {
	w := wanted(rec)
	if len(got.records) > 1 {
		w.ttl = 0
	}
	v := got.judge(w, []servedWant{w})
	if v.status != servedLive || old == nil ||
		!strings.EqualFold(derefStr(old.Type), derefStr(rec.Type)) || normHost(derefStr(old.Host)) != normHost(derefStr(rec.Host)) {
		return v
	}
	if was := wanted(old); was.value != w.value {
		for _, r := range got.records {
			if servedValue(got.rtype, r) == was.value {
				return verdict{servedStale, "still serves " + servedText(got.rtype, r) + " as well"}
			}
		}
	}
	return v
}

// incomplete is the error for a wait that ended early because of why.
func (w *waiter) incomplete(rec *coreapigo.Record, why string, states []checkedServer) error {
	host := derefStr(rec.Host)
	msg := fmt.Sprintf("the record is saved, but --wait stopped before every nameserver served it (%s)", why)
	for i, s := range states {
		sep := "; "
		if i == 0 {
			sep = ": "
		}
		msg += sep + s.Nameserver + " " + s.Detail
	}
	return &cmdutil.WaitIncompleteError{
		Msg: msg,
		Hint: fmt.Sprintf("do not run the command again: the change was made. 'namecom dns check %s --host %s --type %s' says whether it is served yet",
			w.domain, displayHost(&host), strings.ToUpper(derefStr(rec.Type))),
		Details: struct {
			Domain  string          `json:"domain"`
			ID      int             `json:"id"`
			Waiting []checkedServer `json:"waiting"`
		}{w.domain, derefInt(rec.ID), states},
	}
}
