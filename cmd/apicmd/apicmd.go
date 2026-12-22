// Package apicmd implements the `namecom api` raw HTTP passthrough command.
package apicmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

// Cmd is the `namecom api` command.
var Cmd = &cobra.Command{
	Use:   "api [METHOD] <path>",
	Short: "Make a raw API request",
	Long: `Make a raw HTTP request to the name.com API. Auth, rate limiting, and retries are applied automatically.

The path is the part after the host, such as /core/v1/hello: the request
always goes to the configured API host, so a full URL is refused.

The method is the first argument, or -X/--method; either way any case will
do. It may be left out: it is GET, or POST when --data, --input, -f or -F
gives the request a body. With --paginate it is always GET.

The body is one of:
  --data <json>     the body as given; --data - reads it from stdin
  --input <file>    the body read from a file; --input - reads stdin
  -f key=value      a JSON body built from fields; the value is a string
  -F key=value      the same, but true, false, null and numbers keep their
                    JSON type, and @file (or @- for stdin) is the contents
                    of that file as a string
A key may nest, as -f 'contact[firstName]=Ada', and a trailing [] appends to
a list, as -f 'nameservers[]=ns1.example.com'. For GET and HEAD, -f and -F
are query parameters instead.

Without any of these, a method other than GET or HEAD reads its body from
stdin when stdin is a pipe or a file; an empty stdin sends no body.
--data '' sends no body without reading stdin.

--paginate follows nextPage until the last page and prints one document: each
list in it is every page's items end to end, and nextPage and lastPage are
gone. The global --jq filters that merged document. It asks for 1000 items
a page, the most the API serves, unless the path or -f sets perPage, and in
a terminal it shows on stderr which page it is fetching. It fetches at most
--max-pages pages (100; 0 for no limit): when the first page's lastPage says
the list is longer, or a list that gives no lastPage runs past the limit,
it stops, prints nothing on stdout, and exits 2 naming the page count. A
larger perPage is the usual fix.

The response body is printed as received. -o json or table only chooses how
an error is printed; -o yaml, -o tsv and -q do not apply, and are usage
errors.

--include prints the response status line and headers before the body; with
--paginate, those of each page, then the merged body. --jq and --fields
filter the body alone.

Any method other than GET or HEAD is a write, and is confirmed: a question
in a terminal, and --yes when not in one. A POST
inferred from a body says so, in the question and in a warning: to send -f
fields as a GET's query, pass -X GET. With --dry-run, a write is printed —
method, path, and body — instead of sent. GET and HEAD still run.`,
	Example: `  namecom api /core/v1/domains
  namecom api /core/v1/domains -X GET -f perPage=1000
  namecom api /core/v1/domains --paginate --jq '.domains[].domainName'
  namecom api GET /core/v1/domains/example.com --include
  namecom api /core/v1/domains --include --jq '.totalCount'
  namecom api POST /core/v1/domains/example.com/records -f host=@ -f type=A -f answer=1.2.3.4 -F ttl=300
  namecom api PUT /core/v1/domains/example.com/records/123 --input record.json
  namecom api -X PATCH /core/v1/domains/example.com -F autorenewEnabled=true --dry-run
  namecom api DELETE /core/v1/domains/example.com/records/123 --dry-run

  # In a script, skip the confirmation:
  echo '{"host":"www","type":"CNAME","answer":"example.com.","ttl":300}' | namecom api POST /core/v1/domains/example.com/records --yes`,
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) > 2 {
			return cmdutil.ExactArgs(2)(cmd, args)
		}
		return cmdutil.MinimumNArgs(1)(cmd, args)
	},
	// The method, then nothing: a path is not a file (#187).
	ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		if len(args) == 0 {
			return allowedMethods, cobra.ShellCompDirectiveNoFileComp
		}
		return nil, cobra.ShellCompDirectiveNoFileComp
	},
	RunE: runAPI,
}

// allowedMethods are the methods `namecom api` sends, matched case-insensitively.
var allowedMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

var (
	apiBody     string
	apiHeaders  []string
	apiFields   []string
	apiTyped    []string
	apiInput    string
	apiMethod   string
	apiInclude  bool
	apiPaginate bool
	apiMaxPages int
)

// defaultMaxPages is --max-pages when it is not given: 100,000 items at the
// default perPage, and a bound on the walk a small perPage starts (#312).
const defaultMaxPages = 100

func init() {
	f := Cmd.Flags()
	f.StringVarP(&apiMethod, "method", "X", "", "the HTTP method, in place of the first argument (default GET, or POST with a body)")
	f.StringVar(&apiBody, "data", "", "request body (JSON); use '-' to read from stdin")
	f.StringVar(&apiInput, "input", "", "read the request body from a file; use '-' for stdin")
	f.StringArrayVarP(&apiFields, "raw-field", "f", nil, "add a string parameter, key=value: the JSON body, or the query of a GET")
	f.StringArrayVarP(&apiTyped, "field", "F", nil, "add a typed parameter, key=value: true, false, null and numbers keep their type; @file reads a file")
	cmdutil.MarkFileFlags(f, "input", "field")
	f.StringArrayVar(&apiHeaders, "header", nil, "additional headers: 'Name: Value'")
	f.BoolVarP(&apiInclude, "include", "i", false, "print the response status line and headers before the body")
	f.BoolVar(&apiPaginate, "paginate", false, "follow nextPage and print every page as one document (GET only)")
	f.IntVar(&apiMaxPages, "max-pages", defaultMaxPages, "with --paginate, the most pages to fetch; 0 for no limit")
	// Any method but GET or HEAD goes through RunWrite.
	cmdutil.MarkWrite(Cmd)
	cmdutil.MarkConfirms(Cmd)
	cmdutil.MarkCostsMoney(Cmd)
	cmdutil.MarkRawOutput(Cmd)
	cmdutil.CompleteFlagValues(Cmd, "method", allowedMethods)
}

// methodAndPath reads the method and path from args and -X. The method may
// be left out: then the one argument is the path, and hasBody picks the
// method.
func methodAndPath(cmd *cobra.Command, args []string, hasBody bool) (method, path string, err error) {
	// Checked before anything else, including --dry-run. nginx answers an
	// unknown method with 403, which exited 3 with an `auth login` hint for
	// what was a typo.
	flagMethod, err := checkMethod(apiMethod, "-X ")
	if err != nil {
		return "", "", err
	}
	if len(args) == 1 {
		if slices.Contains(allowedMethods, strings.ToUpper(args[0])) {
			return "", "", cmdutil.NewUsageErrorHint(errors.New("path is required"), "usage: "+cmd.UseLine())
		}
		switch {
		case flagMethod != "":
			return flagMethod, args[0], nil
		case hasBody && !apiPaginate:
			return http.MethodPost, args[0], nil
		}
		return http.MethodGet, args[0], nil
	}
	if method, err = checkMethod(args[0], ""); err != nil {
		return "", "", err
	}
	if flagMethod != "" && flagMethod != method {
		return "", "", cmdutil.NewUsageError(fmt.Errorf("the method is given twice, as %s and as -X %s; use one", args[0], apiMethod))
	}
	return method, args[1], nil
}

// checkPath refuses a URL where a path belongs: one with a scheme, or
// starting "//". It was joined onto the base as a path —
// GET https://api.name.com/https:/api.name.com/core/v1/hello — and the edge's
// HTML 403 came back as an auth error, exit 3, pointing at the account's API
// settings (#324). The hint gives the path to pass instead.
func checkPath(rawPath string) error {
	rest, ok := strings.CutPrefix(rawPath, "//")
	if !ok {
		i := strings.Index(rawPath, "://")
		if i <= 0 || strings.ContainsAny(rawPath[:i], "/?#") {
			return nil
		}
		rest = rawPath[i+3:]
	}
	err := fmt.Errorf("%q is a URL; namecom api takes a path, and sends it to the configured API host", rawPath)
	path := ""
	if j := strings.IndexAny(rest, "/?"); j >= 0 {
		path = rest[j:]
	}
	if path == "" || path == "/" {
		return cmdutil.NewUsageErrorHint(err, "pass a path such as /core/v1/hello, not a URL")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return cmdutil.NewUsageErrorHint(err, "pass the path alone: "+path)
}

// inferredFrom names the flag that made method POST when neither an argument
// nor -X gave a method, and is "" when the method was given. nargs is the
// number of arguments: with two, the first is the method.
func inferredFrom(nargs int, method string, dataSet bool) string {
	if nargs != 1 || apiMethod != "" || method != http.MethodPost {
		return ""
	}
	switch {
	case len(apiFields) > 0:
		return "-f"
	case len(apiTyped) > 0:
		return "-F"
	case dataSet:
		return "--data"
	}
	return "--input"
}

// checkMethod returns m in upper case, or a usage error when it is not a
// method `namecom api` sends. An empty m is no method, and returned as is.
// how says where m came from, for the message.
func checkMethod(m, how string) (string, error) {
	method := strings.ToUpper(m)
	if m == "" || slices.Contains(allowedMethods, method) {
		return method, nil
	}
	return "", cmdutil.NewUsageError(fmt.Errorf("unknown HTTP method %s%q: must be one of %s",
		how, m, strings.Join(allowedMethods, ", ")))
}

// checkOutput rejects the output flags api cannot honour. It prints the
// body as received, so -o yaml, -o tsv and -q were ignored without a word
// (#293). JSON and table mode stay: they choose how an error is printed.
func checkOutput(out *output.Config) error {
	const why = "api prints the response body as received; use --jq or --fields to pick from it"
	switch {
	case out.QuietMode:
		return cmdutil.NewUsageError(errors.New("--quiet does not apply to api: " + why))
	case out.Format == output.FormatYAML, out.Format == output.FormatTSV:
		return cmdutil.NewUsageError(fmt.Errorf("-o %s does not apply to api: %s", out.Format, why))
	}
	return nil
}

// checkFlags rejects flags that contradict each other or the method, before
// anything is read or sent.
func checkFlags(method string, dataSet bool) error {
	hasFields := len(apiFields)+len(apiTyped) > 0
	switch {
	case apiInput != "" && dataSet:
		return cmdutil.NewUsageError(errors.New("--input and --data both give the body; use one"))
	case apiInput != "" && hasFields:
		return cmdutil.NewUsageError(errors.New("--input cannot be combined with -f or -F: both give the body"))
	case dataSet && hasFields:
		return cmdutil.NewUsageError(errors.New("--data cannot be combined with -f or -F: both give the body"))
	case apiPaginate && method != http.MethodGet:
		return cmdutil.NewUsageError(fmt.Errorf("--paginate follows the pages of a GET, not a %s", method))
	}
	return nil
}

func runAPI(cmd *cobra.Command, args []string) error {
	if err := checkOutput(cmdutil.Out(cmd)); err != nil {
		return err
	}
	dataSet := apiBody != "" || cmd.Flags().Changed("data")
	hasBody := dataSet || apiInput != "" || len(apiFields)+len(apiTyped) > 0
	method, rawPath, err := methodAndPath(cmd, args, hasBody)
	if err != nil {
		return err
	}
	if err := checkPath(rawPath); err != nil {
		return err
	}
	if err := checkFlags(method, dataSet); err != nil {
		return err
	}
	switch {
	case apiMaxPages < 0:
		return cmdutil.NewUsageError(fmt.Errorf("--max-pages must be 0 (no limit) or more, not %d", apiMaxPages))
	case cmd.Flags().Changed("max-pages") && !apiPaginate:
		return cmdutil.NewUsageError(errors.New("--max-pages only applies with --paginate"))
	}
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)

	base := client.BaseURL()
	u, err := buildAPIURL(base, rawPath)
	if err != nil {
		return err
	}

	fields, err := parseFields(apiFields, apiTyped)
	if err != nil {
		return err
	}
	// A secret passed as a field (-f authCode=…) is scrubbed from errors and
	// the debug log by value, as transfer create's --auth-code is (#341).
	for _, f := range fields {
		if api.IsSecretField(lastKeySegment(f.key)) {
			api.AddSecret(f.text)
		}
	}
	isRead := method == http.MethodGet || method == http.MethodHead

	// Read the body once, up front: stdin cannot be read twice, and --dry-run
	// must preview the bytes the request would carry. The retry transport
	// buffers the body for replay anyway, so streaming it saved nothing.
	//
	// Without a body flag, a write reads a piped stdin, as the help's own
	// example does (#231). Only a pipe or a file is read: a terminal would sit
	// waiting for typing, and the null device is what `</dev/null` in CI
	// gives. An empty read is no body, the same as no --data, rather than an
	// empty body labelled application/json.
	var body []byte
	switch {
	case len(fields) > 0 && isRead:
		// A read's fields are its query, after any the path has.
		parsed, err := url.Parse(u)
		if err != nil {
			return fmt.Errorf("building URL: %w", err)
		}
		q := fieldsQuery(fields).Encode()
		if parsed.RawQuery != "" {
			q = parsed.RawQuery + "&" + q
		}
		parsed.RawQuery = q
		u = parsed.String()
	case len(fields) > 0:
		if body, err = fieldsBody(fields); err != nil {
			return err
		}
	case apiInput == "-", apiBody == "-",
		!hasBody && !isRead && stdinIsPiped():
		if body, err = io.ReadAll(os.Stdin); err != nil {
			return fmt.Errorf("reading request body from stdin: %w", err)
		}
	case apiInput != "":
		if body, err = os.ReadFile(apiInput); err != nil { //nolint:gosec // G304: --input names the file to read; that is the flag's purpose
			return fmt.Errorf("reading request body: %w", err)
		}
	default:
		body = []byte(apiBody)
	}

	headers := make([][2]string, 0, len(apiHeaders))
	for _, h := range apiHeaders {
		parts := strings.SplitN(h, ":", 2)
		if len(parts) != 2 {
			return fmt.Errorf("invalid header %q: expected 'Name: Value'", h)
		}
		headers = append(headers, [2]string{strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])})
	}

	// do sends one request to target and returns the body of a 2xx reply.
	do := func(ctx context.Context, target string, body []byte) ([]byte, error) {
		var bodyReader io.Reader
		if len(body) > 0 {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, bodyReader)
		if err != nil {
			return nil, fmt.Errorf("building request: %w", err)
		}
		if bodyReader != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for _, h := range headers {
			req.Header.Set(h[0], h[1])
		}

		// HTTPClient() supplies rate limiting and retries via its transport, but auth
		// headers come from the generated client's request editor, which only runs
		// inside generated endpoint methods. Apply them explicitly — without this
		// every raw request goes out unauthenticated. Prepare leaves any header set
		// above (including --header overrides) untouched.
		if err := client.Prepare(req); err != nil {
			return nil, fmt.Errorf("preparing request: %w", err)
		}
		resp, err := client.HTTPClient().Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()

		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("reading response: %w", err)
		}
		// The head goes around --jq and --fields, which filter the body
		// alone: it is not JSON (#269).
		if apiInclude {
			writeHead(out.Unfiltered(), resp)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			// Return the normalized error type so root.go's exit-code mapping and
			// UserHint apply here too. A plain fmt.Errorf collapsed every failure to
			// exit 1, hiding the documented auth/rate-limit codes from scripts.
			apiErr := api.ErrorFromResponse(resp.StatusCode, respBody)
			// In JSON and YAML modes the error envelope is all that goes to
			// stderr, so it stays one parseable document; the body rides in
			// it as details. Printing it here as well put three things there.
			if out.Format == output.FormatJSON || out.Format == output.FormatYAML {
				apiErr.Body = respBody
				return nil, apiErr
			}
			fmt.Fprintf(out.EWriter, "HTTP %d\n", resp.StatusCode)
			// Redacted as the error envelope is, since a reply can echo the
			// request's credentials (#359), and escaped, since an error page
			// may be any text (#337). Only a successful body prints raw.
			fmt.Fprintln(out.EWriter, output.Sanitize(api.ScrubSecrets(string(api.RedactBody(respBody)))))
			return nil, apiErr
		}
		return respBody, nil
	}

	send := func(ctx context.Context, body []byte) error {
		respBody, err := do(ctx, u, body)
		if err != nil {
			return err
		}
		fmt.Fprintf(out.Writer, "%s\n", respBody)
		return nil
	}

	if apiPaginate {
		// A walk asks for the largest page the API serves, unless the
		// path or -f chose a size, and shows its progress in a terminal:
		// at a small perPage it was hundreds of silent requests (#290).
		if u, err = withPageSize(u); err != nil {
			return fmt.Errorf("building URL: %w", err)
		}
		// --include prints each page's head as it comes, which is progress
		// enough and would land in the middle of the line.
		var progress io.Writer
		if progressTTY() && !apiInclude {
			progress = out.EWriter
		}
		return paginate(cmd.Context(), u, body, do, out.Writer, progress, apiMaxPages)
	}
	// Reads still run under --dry-run, as the flag's help promises. Every
	// other method is previewed: a raw passthrough cannot tell whether a POST
	// changes anything (checkAvailability does not; POST /domains buys a
	// domain), so it treats them all as writes.
	if isRead {
		return send(cmd.Context(), body)
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return fmt.Errorf("building URL: %w", err)
	}
	var payload any = cmdutil.NoBody{}
	if len(body) > 0 {
		payload = rawBody(body)
	}
	// A write confirms like every other write: a question in a terminal,
	// --yes off one (#282). It used to go straight out, so adding -f to a
	// list's path to page it sent an unconfirmed POST to that path — for
	// /core/v1/domains, a registration. The question says when the method
	// was inferred, since that is the surprise; so does a warning, which a
	// dry run and --yes print too.
	label := method
	from := inferredFrom(len(args), method, dataSet)
	if from != "" {
		label += " (inferred from " + from + ")"
		hint := "; pass -X POST to say so"
		if from == "-f" || from == "-F" {
			hint = "; pass -X GET to send the fields as query parameters instead"
		}
		out.Warn(label + hint)
	}
	_, err = cmdutil.RunWrite(cmd, cmdutil.Write[any]{
		Method: method, Path: parsed.RequestURI(), Body: payload,
		// The preview redacts secret fields as transfer create's does; it
		// printed an -f authCode=… in full (#341).
		Preview: func(b any) any {
			if rb, ok := b.(rawBody); ok {
				return rawBody(api.RedactBody(rb))
			}
			return b
		},
		Prompt: fmt.Sprintf("Send %s %s?", label, parsed.RequestURI()),
	}, func(ctx context.Context, b any) error {
		rb, _ := b.(rawBody) // nil for NoBody
		return send(ctx, rb)
	})
	// A list path refuses the POST that -f made of it (#291).
	if apiErr, ok := errors.AsType[*api.APIError](err); ok && apiErr.MethodNotAllowed() && (from == "-f" || from == "-F") {
		return &methodError{err: err, hint: from + " made this a POST, which this path does not accept; pass -X GET to send the fields as query parameters"}
	}
	return err
}

// methodError gives an API error a hint of its own, keeping the error, and so
// its exit code and details, underneath.
type methodError struct {
	err  error
	hint string
}

func (e *methodError) Error() string    { return e.err.Error() }
func (e *methodError) Unwrap() error    { return e.err }
func (e *methodError) UserHint() string { return e.hint }

// paginate GETs target and each nextPage after it, and prints the pages
// merged into one document. A reply that is not a JSON object has no pages,
// and is printed as it came. Nothing is printed when a page fails: half a
// list would read as all of it.
//
// When progress is not nil, each page after the first is announced on it —
// "Fetching page 12 of 183…" — on one line, cleared at the end.
//
// maxPages, when not 0, bounds the walk. A perPage of 1 on a large account
// was thousands of requests, one at a time, with nothing to say so
// (#312). When the first page's lastPage puts the walk over the limit, no
// other page is fetched; a list that gives no lastPage is stopped when it
// reaches the limit. Either way it is a usage error, so nothing is printed.
func paginate(ctx context.Context, target string, body []byte,
	do func(context.Context, string, []byte) ([]byte, error), w, progress io.Writer, maxPages int) error {
	var merged pages
	start := startPage(target)
	seen := map[int]bool{start: true}
	// The line is cleared before anything else is printed — the document,
	// or the error — since stdout may be the same terminal.
	shown := false
	endProgress := func() {
		if shown {
			fmt.Fprint(progress, "\r\033[K")
			shown = false
		}
	}
	defer endProgress()
	for n := 1; ; n++ {
		if progress != nil && n > 1 {
			shown = true
			of := ""
			if merged.last > 0 {
				of = fmt.Sprintf(" of %d", merged.last)
			}
			fmt.Fprintf(progress, "\rFetching page %d%s…\033[K", n, of)
		}
		page, err := do(ctx, target, body)
		if err != nil {
			return err
		}
		next, err := merged.add(page)
		if errors.Is(err, errNotObject) && n == 1 {
			_, err = fmt.Fprintf(w, "%s\n", page)
			return err
		}
		if err != nil {
			return fmt.Errorf("--paginate: response %d: %w", n, err)
		}
		if next == 0 {
			break
		}
		if maxPages > 0 {
			if total := merged.last - start + 1; n == 1 && total > maxPages {
				return tooManyPages(fmt.Errorf("--paginate: this list is %d pages at perPage=%s, more than --max-pages %d",
					total, pageSize(target), maxPages))
			}
			if n >= maxPages {
				return tooManyPages(fmt.Errorf("--paginate: there are more pages after %d at perPage=%s, the --max-pages limit",
					n, pageSize(target)))
			}
		}
		// A page already fetched would loop for ever.
		if seen[next] {
			return fmt.Errorf("--paginate: the API gave page %d as the next page again; stopping", next)
		}
		seen[next] = true
		if target, err = withPage(target, next); err != nil {
			return fmt.Errorf("building URL: %w", err)
		}
	}
	endProgress()
	doc, err := merged.bytes()
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", doc)
	return err
}

// tooManyPages is err, a walk longer than --max-pages, as a usage error
// with the two ways round it.
func tooManyPages(err error) error {
	return cmdutil.NewUsageErrorHint(err, fmt.Sprintf(
		"raise perPage (the API serves up to %s a page), or pass --max-pages with a higher limit, or 0 for none", maxPerPage))
}

// pageSize is the perPage target asks for.
func pageSize(target string) string {
	if u, err := url.Parse(target); err == nil && u.Query().Has("perPage") {
		return u.Query().Get("perPage")
	}
	return maxPerPage
}

// progressTTY reports whether --paginate shows its progress: when stderr is
// a terminal. A variable so tests can say it is.
var progressTTY = output.IsStderrTTY

// writeHead prints resp's status line and headers, sorted by name, then a
// blank line, as `curl -i` and `gh api -i` do. They are the response's
// headers: the request's Authorization is never among them.
func writeHead(w io.Writer, resp *http.Response) {
	fmt.Fprintf(w, "%s %s\n", resp.Proto, resp.Status)
	names := make([]string, 0, len(resp.Header))
	for name := range resp.Header {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, v := range resp.Header[name] {
			fmt.Fprintf(w, "%s: %s\n", name, v)
		}
	}
	fmt.Fprintln(w)
}

// stdinIsPiped reports whether stdin is a pipe or a regular file: input that
// was handed to the command and ends. A terminal or the null device is a
// character device, and is not read.
func stdinIsPiped() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeNamedPipe != 0 || fi.Mode().IsRegular()
}

// rawBody is a --data body as --dry-run prints it: parsed and re-indented when
// it is JSON, and as a JSON string otherwise, since it is sent verbatim either
// way.
type rawBody []byte

// MarshalJSON implements json.Marshaler.
func (b rawBody) MarshalJSON() ([]byte, error) {
	if json.Valid(b) {
		return b, nil
	}
	return json.Marshal(string(b))
}

// buildAPIURL joins a user-supplied path onto the API base URL.
//
// This is a security boundary, which is why it is a separate function: the path
// comes straight from argv and the resulting request carries the account's
// credential. url.JoinPath escapes the path and cleans traversal, so a
// protocol-relative "//evil.example", an absolute URL, or "../.." cannot
// retarget the request. (url.ResolveReference, the obvious alternative, does
// NOT — it honours all three.)
//
// It is factored out so the property can be tested on the constructed URL
// rather than by observing network behaviour. Asserting "the attacker's server
// wasn't contacted" is not a real check: if a hostile path DOES retarget the
// request, the local test server simply never runs and the assertions pass
// vacuously — and even a failed connection means the credential already left.
//
// The query string is split off before joining and reattached verbatim. JoinPath
// treats its whole argument as a path, so it escaped "?" to "%3F" and every
// query parameter became part of a path the API does not have — a 403 for any
// filter, sort, or page. Reattaching it to the already-checked URL cannot move
// the request: RawQuery never changes the host.
func buildAPIURL(base, rawPath string) (string, error) {
	pathPart, query, hasQuery := strings.Cut(rawPath, "?")
	u, err := url.JoinPath(base, pathPart)
	if err != nil {
		return "", fmt.Errorf("building URL: %w", err)
	}
	baseParsed, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("building URL: %w", err)
	}
	joined, err := url.Parse(u)
	if err != nil {
		return "", fmt.Errorf("building URL: %w", err)
	}
	// Belt and braces: refuse anything that moved off the configured host.
	if joined.Host != baseParsed.Host || joined.Scheme != baseParsed.Scheme {
		return "", fmt.Errorf("path %q would send the request to %s://%s, not %s — refusing",
			rawPath, joined.Scheme, joined.Host, base)
	}
	if !hasQuery {
		return u, nil
	}
	if _, err := url.ParseQuery(query); err != nil {
		return "", fmt.Errorf("invalid query string %q: %w", query, err)
	}
	joined.RawQuery = query
	return joined.String(), nil
}
