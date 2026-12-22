package dns

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

// `dns update` and `dns delete` take a record's ID, or, without one, --host
// and --type naming the one record there (#399).

// updateArgs is `dns update`'s argument check: a domain, then an ID unless
// --host and --type pick the record.
func updateArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 2 {
		return cmdutil.ExactArgs(2)(cmd, args)
	}
	return deleteArgs(cmd, args)
}

// deleteArgs is `dns delete`'s, which takes any number of IDs.
func deleteArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return cmdutil.MinimumNArgs(1)(cmd, args)
	}
	if len(args) == 1 {
		return checkSelector(cmd)
	}
	return nil
}

// checkSelector is the usage error for a missing ID when --host and --type do
// not both stand in for it. Both are always needed: a selector from half a
// command line would pick a record nobody named.
func checkSelector(cmd *cobra.Command) error {
	host, rtype := cmd.Flags().Changed("host"), cmd.Flags().Changed("type")
	usage := "usage: " + cmd.UseLine()
	switch {
	case host && rtype:
		return nil
	case host:
		return cmdutil.NewUsageErrorHint(errors.New("id is required, or --type as well as --host to pick the record by name"), usage)
	case rtype:
		return cmdutil.NewUsageErrorHint(errors.New("id is required, or --host as well as --type to pick the record by name (--host @ for the apex)"), usage)
	}
	return cmdutil.NewUsageErrorHint(errors.New("id is required, or --host and --type to pick the record by name"), usage)
}

// selector is the record a command without an ID names.
type selector struct {
	domain      string
	host, rtype string
	// answer is --answer as normAnswer compares it, when byAnswer.
	answer   string
	byAnswer bool
}

// newSelector checks --host, --type and, when answer is not nil, --answer.
// An empty value is refused: an unset shell variable must not widen what a
// delete matches, or make it the apex.
func newSelector(domain, host, rtype string, answer *string) (selector, error) {
	s := selector{domain: domain, rtype: strings.ToUpper(strings.TrimSpace(rtype))}
	if err := cmdutil.ValidDNSType(s.rtype); err != nil {
		return s, err
	}
	h, err := zoneHost(strings.TrimSpace(host), domain)
	if err != nil {
		return s, err
	}
	s.host = h
	if answer == nil {
		return s, nil
	}
	if strings.TrimSpace(*answer) == "" {
		return s, cmdutil.NewUsageError(errors.New("--answer cannot be empty: leave it out to match any answer"))
	}
	a := *answer
	if s.rtype != "CAA" { // which only the API writes, so any spelling is its own
		if a, err = asciiAnswer(s.rtype, h, a); err != nil {
			return s, err
		}
	}
	s.answer, s.byAnswer = normAnswer(s.rtype, a), true
	return s, nil
}

func (s selector) matches(r *coreapigo.Record) bool {
	return strings.EqualFold(derefStr(r.Type), s.rtype) && normHost(derefStr(r.Host)) == normHost(s.host) &&
		(!s.byAnswer || normAnswer(s.rtype, derefStr(r.Answer)) == s.answer)
}

// name is "A record at www on example.com".
func (s selector) name() string {
	n := fmt.Sprintf("%s record at %s on %s", s.rtype, displayHost(&s.host), s.domain)
	if s.byAnswer {
		n += " with that answer"
	}
	return n
}

// find returns the one live record s names. None is a not-found error (exit
// 4), and several a usage error listing them: nothing is picked for the user.
// Every page is read, so a match on a later one is not missed.
func (s selector) find(cmd *cobra.Command) (*coreapigo.Record, error) {
	stop := cmdutil.Out(cmd).Spin("Finding the record…")
	live, _, _, err := fetchRecords(cmd, s.domain, 1, nil, true)
	stop()
	if err != nil {
		if cmdutil.IsNotFound(err) {
			return nil, cmdutil.DomainNotFound(err, s.domain)
		}
		return nil, err
	}
	matches := slices.DeleteFunc(live, func(r *coreapigo.Record) bool { return !s.matches(r) })
	switch len(matches) {
	case 0:
		return nil, &noMatchError{cmdutil.NotFound(&api.APIError{StatusCode: http.StatusNotFound, Message: "Not Found"},
			"no "+s.name(), fmt.Sprintf("run 'namecom dns list %s' to see its records", s.domain))}
	case 1:
		if derefInt(matches[0].ID) <= 0 {
			return nil, &api.UnexpectedResponseError{Reason: "the response did not include the record's ID"}
		}
		return matches[0], nil
	}
	return nil, cmdutil.NewUsageError(ambiguous(cmd, s, matches))
}

// findForUpdate is the record --host and --type name, for `dns update`
// without an ID.
func findForUpdate(cmd *cobra.Command, domain string) (*coreapigo.Record, error) {
	// The update endpoint rejects CAA, so there is no point in finding one.
	if err := cmdutil.ValidDNSCreateType(updateType); err != nil {
		return nil, err
	}
	s, err := newSelector(domain, updateHost, updateType, nil)
	if err != nil {
		return nil, err
	}
	return s.find(cmd)
}

// checkDeleteFlags refuses `dns delete` flags that do not go with its
// arguments: selectors beside an ID, or too few of them without one.
func checkDeleteFlags(cmd *cobra.Command, byName bool) error {
	if byName {
		return checkSelector(cmd)
	}
	for _, f := range []string{"host", "type", "answer"} {
		if cmd.Flags().Changed(f) {
			return cmdutil.NewUsageError(fmt.Errorf("--%s picks a record without its ID, so it cannot be combined with one", f))
		}
	}
	return nil
}

// findForDelete is the record --host, --type and --answer name, for `dns
// delete` without an ID. With --if-exists and no such record it reports that
// as success and returns nil.
func findForDelete(cmd *cobra.Command, domain string) (*coreapigo.Record, error) {
	var answer *string
	if cmd.Flags().Changed("answer") {
		answer = &deleteAnswer
	}
	s, err := newSelector(domain, deleteHost, deleteType, answer)
	if err != nil {
		return nil, err
	}
	r, err := s.find(cmd)
	if _, none := errors.AsType[*noMatchError](err); none && deleteIfExists {
		cmdutil.Out(cmd).Unchanged(fmt.Sprintf("There is no %s: nothing to delete", s.name()))
		return nil, nil
	}
	return r, err
}

// noMatchError is find's not-found error when the domain exists and the
// record does not, which `dns delete --if-exists` takes as success.
type noMatchError struct{ error }

func (e *noMatchError) Unwrap() error { return e.error }

// ambiguousError is a selector that names several records.
type ambiguousError struct {
	msg, hint string
	matches   []planRecord
}

func (e *ambiguousError) Error() string    { return e.msg }
func (e *ambiguousError) UserHint() string { return e.hint }

// ErrorDetails lists every match in the JSON error envelope.
func (e *ambiguousError) ErrorDetails() any {
	return struct {
		Matches []planRecord `json:"matches"`
	}{e.matches}
}

// maxListed is how many records a hint lists.
const maxListed = 20

func ambiguous(cmd *cobra.Command, s selector, matches []*coreapigo.Record) error {
	e := &ambiguousError{msg: fmt.Sprintf("%d %s; nothing was changed", len(matches),
		strings.Replace(s.name(), " record at ", " records at ", 1))}
	lines := []string{fmt.Sprintf("pass the ID of the one you mean, as in 'namecom dns %s %s %d':", cmd.Name(), s.domain, derefInt(matches[0].ID))}
	for i, r := range matches {
		pr := livePlanRecord(r)
		e.matches = append(e.matches, pr)
		if i < maxListed {
			// Its own line: a line feed in an answer must not read as another.
			lines = append(lines, "  "+output.SanitizeLine(pr.summary()))
		}
	}
	if n := len(matches) - maxListed; n > 0 {
		lines = append(lines, fmt.Sprintf("  and %d more", n))
	}
	e.hint = strings.Join(lines, "\n")
	return e
}
