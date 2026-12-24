package url

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/spf13/cobra"
)

// `url update` and `url delete` take a forwarding's ID, or --host in its
// place, as `dns update` and `dns delete` do (#399). A host has one
// forwarding, so --host is enough.

// updateArgs is `url update`'s argument check: a domain, and an ID or --host.
func updateArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 2 {
		return cmdutil.ExactArgs(2)(cmd, args)
	}
	return deleteArgs(cmd, args)
}

// deleteArgs is `url delete`'s, which takes any number of IDs.
func deleteArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return cmdutil.MinimumNArgs(1)(cmd, args)
	}
	host := cmd.Flags().Changed("host")
	if len(args) == 1 && !host {
		return cmdutil.NewUsageErrorHint(errors.New("id is required, or --host to pick the forwarding by its host (--host @ for the apex)"),
			"usage: "+cmd.UseLine())
	}
	if len(args) > 1 && host {
		err := errors.New("--host picks a forwarding without its ID, so it cannot be combined with one")
		if cmd.Name() == "update" {
			return cmdutil.NewUsageErrorHint(err, "a forwarding cannot be moved to another host: delete it and create a new one")
		}
		return cmdutil.NewUsageError(err)
	}
	return nil
}

// noForwardingError is byHost's not-found error when the domain exists and
// the forwarding does not, which `url delete --if-exists` takes as success.
type noForwardingError struct{ error }

func (e *noForwardingError) Unwrap() error { return e.error }

// byHost is the forwarding on host, with its ID. An empty host is refused: an
// unset shell variable must not become the apex. The API keeps a forwarding on
// "" apart from one on "@", and both are the apex, so there can be two: then
// nothing is picked, and the error lists them.
func byHost(cmd *cobra.Command, domain, host string) (*coreapigo.URLForwardingResponse, error) {
	host, err := cmdutil.ZoneHost(strings.TrimSpace(host), domain)
	if err != nil {
		return nil, err
	}
	stop := cmdutil.Out(cmd).Spin("Finding the forwarding…")
	all, err := listForwardings(cmd, domain)
	stop()
	if err != nil {
		return nil, err
	}
	var found []*coreapigo.URLForwardingResponse
	for _, f := range all {
		if hostKey(derefStr(f.Host), domain) == hostKey(host, domain) {
			found = append(found, f)
		}
	}
	name := forwardingName(domain, host)
	switch len(found) {
	case 0:
		return nil, &noForwardingError{cmdutil.NotFound(&api.APIError{StatusCode: http.StatusNotFound, Message: "Not Found"},
			"no URL forwarding on "+name, fmt.Sprintf("run 'namecom url list %s' to see its forwardings", domain))}
	case 1:
		if found[0].ID == nil || *found[0].ID <= 0 {
			return nil, &api.UnexpectedResponseError{Reason: "the response did not include the forwarding's ID"}
		}
		return found[0], nil
	}
	lines := []string{"pass the ID of the one you mean:"}
	for _, f := range found {
		id := 0
		if f.ID != nil {
			id = *f.ID
		}
		lines = append(lines, fmt.Sprintf("  %d  → %s (%s)", id, f.ForwardsTo, f.Type))
	}
	return nil, cmdutil.NewUsageErrorHint(fmt.Errorf("%d URL forwardings on %s; nothing was changed", len(found), name), strings.Join(lines, "\n"))
}
