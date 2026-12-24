// Package output handles TTY detection and rendering for the namecom CLI.
//
// Mode selection (checked independently):
//   - Prompt suppression: based on stdin TTY (suppress prompts when no human is typing)
//   - Output format: based on stdout TTY (default json when piped/redirected)
//
// Color is disabled when NO_COLOR is set to a non-empty value, when
// stdout is not a TTY, or when --color=never. CLICOLOR_FORCE=1 re-enables
// color even when stdout is not a TTY.
package output

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/lipgloss/table"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"golang.org/x/term"
	"gopkg.in/yaml.v3"
)

// Format is the output format selected by --output / -o.
type Format string

// Output format constants for the --output / -o flag.
const (
	FormatTable Format = "table"
	FormatJSON  Format = "json"
	FormatYAML  Format = "yaml"
	// FormatTSV is the table as tab-separated values (#241): the same
	// columns, a header row unless --no-header, no styling, and each cell
	// escaped so that a row is one line. An object a table shows as fields
	// and values prints as field<TAB>value rows. Neither shape depends on
	// the data (#289): an empty list prints its header, and a value an
	// object lacks is an empty cell. `namecom help formatting` has the rules.
	FormatTSV Format = "tsv"
)

// ColorMode maps to --color flag values.
type ColorMode string

// Color mode constants for the --color flag.
const (
	ColorAuto   ColorMode = "auto"
	ColorAlways ColorMode = "always"
	ColorNever  ColorMode = "never"
)

// Config holds the resolved output configuration, built once from global flags
// and stored on the cobra command context.
type Config struct {
	// DefaultPage says a list command was given neither --page nor --limit,
	// so its caller may not know that it goes on. ListFooter then warns.
	DefaultPage bool

	Format Format
	// QuietMode is -q/--quiet. It is a contract for scripts, and it wins over
	// --output: a quiet command prints the same thing in every format.
	//
	//   - list commands print one identifier per line;
	//   - create commands print only the new resource's identifier (an ID, or
	//     the name where the name is the identifier: a domain, a vanity
	//     nameserver hostname, an email mailbox);
	//   - update, delete and other writes print nothing — the exit code is
	//     the result;
	//   - read commands that show one object print its most useful
	//     identifying value, one per line, chosen per command (a comment at
	//     its quiet branch says which and why).
	//
	// Hints, success lines, counts and spinners never print in quiet mode.
	// Warnings and errors still go to stderr. Quiet() is the helper commands
	// use to honour this. A --dry-run preview and `api` print their document
	// regardless: that document is what was asked for. `dns export`, which
	// writes a file, refuses -q.
	QuietMode bool
	NoHeader  bool      // --no-header: omit header row from table output
	Color     ColorMode // --color flag value
	Writer    io.Writer // defaults to os.Stdout
	EWriter   io.Writer // defaults to os.Stderr
	Sandbox   bool      // true when targeting the sandbox API (--sandbox / profile)
	Wide      bool      // --wide: never drop table columns, even if they overflow
	// MaxWidth is the terminal width tables must fit inside. Zero means
	// unconstrained, which is what a pipe or a redirect gets: a consumer that
	// is not a terminal has no width to respect and wants every column.
	MaxWidth int
	// Plain renders tables without borders, as whitespace-aligned columns.
	// DefaultConfig sets it when stdout is not a terminal, so `-o table` into
	// a pipe gives `awk` and `cut` rows they can split, not box-drawing.
	Plain bool

	// warnings holds what Warn was given in JSON and YAML modes, for
	// TakeWarnings. See Warn.
	warnMu   sync.Mutex
	warnings []string

	// filter is the --fields/--jq filter BeginFilter started, if any.
	filter *Filter
}

// DefaultConfig returns an output config with defaults resolved from the
// current environment (TTY detection, NO_COLOR, CLICOLOR_FORCE).
func DefaultConfig() *Config {
	tty := isStdoutTTY()
	f := FormatJSON
	if tty {
		f = FormatTable
	}
	c := &Config{
		Format:  f,
		Color:   ColorAuto,
		Writer:  os.Stdout,
		EWriter: os.Stderr,
		Plain:   !tty,
	}
	if w, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 {
		c.MaxWidth = w
	}
	return c
}

// IsInteractive reports whether stdin is a TTY — i.e., a human is present.
// Command code uses this to decide whether to show prompts.
//
// It is a variable rather than a plain function so tests can simulate a human
// at the terminal. Several money-spending code paths are reachable only when
// this returns true, and they were untestable — and consequently untested —
// while it read the real TTY unconditionally. Tests must restore the original
// value; see output.StubInteractive.
var IsInteractive = func() bool {
	return isStdinTTY()
}

// StubInteractive forces IsInteractive to return v and returns a function that
// restores the previous implementation. Intended for tests:
//
//	defer output.StubInteractive(true)()
func StubInteractive(v bool) func() {
	prev := IsInteractive
	IsInteractive = func() bool { return v }
	return func() { IsInteractive = prev }
}

// ColorEnabled reports whether ANSI colors should be emitted for this config.
func (c *Config) ColorEnabled() bool {
	// TSV is for programs, whatever --color says: an escape code would be
	// part of the value.
	if c.Format == FormatTSV {
		return false
	}
	switch c.Color {
	case ColorAlways:
		return true
	case ColorNever:
		return false
	}
	// ColorAuto: respect NO_COLOR and CLICOLOR_FORCE, and stay plain on a
	// Windows console that cannot interpret escape codes. NO_COLOR counts when
	// it is not empty, as no-color.org and lipgloss read it: `NO_COLOR=` turned
	// colour off here (#327).
	if os.Getenv("NO_COLOR") != "" || !vtSupported {
		return false
	}
	if os.Getenv("CLICOLOR_FORCE") == "1" {
		return true
	}
	return isStdoutTTY()
}

// ApplyColorProfile makes lipgloss's renderer agree with an explicit --color.
//
// ColorEnabled decides whether this package styles a string, but lipgloss
// makes its own terminal check when it renders one: with stdout piped it
// detects no colour support and drops every escape, so `--color always | cat`
// printed plain text. always therefore forces a colour profile when none was
// detected, and never forces plain text. auto leaves lipgloss's detection,
// which already honours NO_COLOR and CLICOLOR_FORCE, alone.
//
// The renderer is process-global, so this is called once, from the root
// command, when the flags are applied.
func (c *Config) ApplyColorProfile() {
	switch c.Color {
	case ColorAlways:
		if lipgloss.ColorProfile() == termenv.Ascii {
			lipgloss.SetColorProfile(termenv.ANSI256)
		}
	case ColorNever:
		lipgloss.SetColorProfile(termenv.Ascii)
	}
}

// Adaptive color tokens — Dark values are vivid for dark terminals; Light
// values are darker variants that stay readable on cream/white backgrounds.
// ANSI 1–8 are terminal-theme-defined and adapt automatically; these cover
// the 256-color palette entries we use for the states that need attention.
var (
	acGreen = lipgloss.AdaptiveColor{Dark: "82", Light: "28"}
	acRed   = lipgloss.AdaptiveColor{Dark: "196", Light: "160"}
	acAmber = lipgloss.AdaptiveColor{Dark: "220", Light: "136"}

	// Lip Gloss styles. Initialized once; use .Render() (not .String()) so
	// color is applied lazily and tests can disable it via NO_COLOR.
	styleSuccess = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("2"))
	styleError   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("1"))
	styleWarning = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("3"))
	styleDim     = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	styleBorder  = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	styleTitle   = lipgloss.NewStyle().Bold(true)

	// Status colors, for the statuses that ask something of the reader: a
	// failure to look into, or something still in progress. Every other
	// status — active, completed, canceled — is plain text (#238).
	statusColors = map[string]lipgloss.AdaptiveColor{
		"expired":   acRed,
		"suspended": acRed,
		"failed":    acRed,
		"rejected":  acRed,
		"pending":   acAmber,
	}
)

// JSON encodes v as indented JSON to the configured writer.
func (c *Config) JSON(v any) error {
	c.noteKeys(v, false)
	return encodeJSON(c.Writer, v)
}

// encodeJSON writes v to w as indented JSON, the way every JSON document the
// CLI prints is written.
//
// HTML escaping is off. encoding/json escapes <, > and & by default, for
// embedding in a web page, so a TXT record's "a<b" printed with the "<" as
// the escape backslash-u003c: valid JSON, but not what a person reading it or
// a grep expects (#240).
// SetEscapeHTML(false) is not enough on its own: the SDK's types marshal
// themselves with json.Marshal, which escapes before the encoder sees the
// result, so those escapes are undone afterwards.
func encodeJSON(w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	_, err := w.Write(unescapeHTML(buf.Bytes()))
	return err
}

// unescapeHTML replaces the backslash-u escapes u003c, u003e and u0026 in b,
// a JSON document, with the characters they stand for. Escape sequences are
// read as pairs, so an escaped backslash followed by "u003c" is left alone.
func unescapeHTML(b []byte) []byte {
	if !bytes.Contains(b, []byte(`\u00`)) {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' || i+1 >= len(b) {
			out = append(out, b[i])
			continue
		}
		if b[i+1] == 'u' && i+5 < len(b) {
			var r byte
			switch string(b[i+2 : i+6]) {
			case "003c":
				r = '<'
			case "003e":
				r = '>'
			case "0026":
				r = '&'
			}
			if r != 0 {
				out = append(out, r)
				i += 5
				continue
			}
		}
		out = append(out, b[i], b[i+1])
		i++
	}
	return out
}

// YAML encodes v as YAML to the configured writer.
//
// v is converted through its JSON encoding rather than handed to yaml.v3
// directly. yaml.v3 ignores `json` tags, and the SDK types carry no `yaml`
// ones, so every key came out as the lowercased Go field name (`domainname`
// for `domainName`, `domainstotal` for `domains_total`) and every omitempty
// field as `null`. Going through JSON makes the json tags — and any
// MarshalJSON — decide the keys for both formats, so YAML says exactly what
// JSON says.
func (c *Config) YAML(v any) error {
	return writeYAML(c.Writer, v)
}

func writeYAML(w io.Writer, v any) error {
	node, err := yamlNode(v)
	if err != nil {
		return err
	}
	enc := yaml.NewEncoder(w)
	if err := enc.Encode(node); err != nil {
		return err
	}
	return enc.Close()
}

// yamlNode builds a YAML tree from v's JSON encoding. A yaml.Node rather than
// a map[string]any, because yaml.v3 sorts map keys and JSON output keeps
// struct field order: the tree preserves it.
func yamlNode(v any) (*yaml.Node, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return jsonToNode(dec)
}

// yamlString returns s as a string node, for a value or a key.
//
// The explicit !!str tag makes the encoder quote a string that would otherwise
// read back as another type ("123", "true", "null"). That is not enough for
// every string: left to choose a style, yaml.v3 writes some in a form that
// reads back differently or not at all. A leading line break is lost by the
// block scalar it picks ("\n" came back as ""), a tab before a line break
// produces YAML it cannot parse, and a plain "<<" key is a merge key. Rather
// than track each case, any string with a control character, a Unicode line
// separator, a byte order mark or surrounding whitespace is double-quoted,
// where everything is escaped and nothing is folded or trimmed.
//
// So is any spelling of a YAML 1.1 boolean or null. yaml.v3 quotes only what
// YAML 1.2 would mistype, so a country code of NO, or a DNS answer of "on",
// was written bare, and Ruby's YAML.load and PyYAML, which read YAML 1.1,
// read it back as false or true.
func yamlString(s string) *yaml.Node {
	n := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
	if s == "<<" || yaml11Scalar(s) || strings.TrimSpace(s) != s || strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || r == '\ufeff'
	}) {
		n.Style = yaml.DoubleQuotedStyle
	}
	return n
}

// yaml11Scalar reports whether s, in any case, is a YAML 1.1 boolean
// (y, n, yes, no, on, off, true, false) or null (null, ~).
func yaml11Scalar(s string) bool {
	switch strings.ToLower(s) {
	case "y", "n", "yes", "no", "on", "off", "true", "false", "null", "~":
		return true
	}
	return false
}

// jsonToNode consumes one JSON value from dec and returns it as a node.
func jsonToNode(dec *json.Decoder) (*yaml.Node, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		if t == '{' {
			n.Kind, n.Tag = yaml.MappingNode, "!!map"
		}
		for dec.More() {
			if n.Kind == yaml.MappingNode {
				key, err := dec.Token()
				if err != nil {
					return nil, err
				}
				n.Content = append(n.Content, yamlString(key.(string)))
			}
			child, err := jsonToNode(dec)
			if err != nil {
				return nil, err
			}
			n.Content = append(n.Content, child)
		}
		if _, err := dec.Token(); err != nil { // closing delimiter
			return nil, err
		}
		return n, nil
	case string:
		return yamlString(t), nil
	case json.Number:
		tag := "!!int"
		if strings.ContainsAny(t.String(), ".eE") {
			tag = "!!float"
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: t.String()}, nil
	case bool:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: fmt.Sprint(t)}, nil
	default: // nil
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}, nil
	}
}

// listEnvelope wraps paginated list results with metadata for agent consumers.
// nextPage is omitted when zero or nil, and total when nil: a list the API
// does not count has none, and a counted one says 0 when it is empty.
type listEnvelope struct {
	Data     any    `json:"data" yaml:"data"`
	NextPage *int32 `json:"nextPage,omitempty" yaml:"nextPage,omitempty"`
	Total    *int32 `json:"total,omitempty" yaml:"total,omitempty"`
}

// newListEnvelope builds the envelope both list encoders share.
//
// A nil slice becomes an empty one. List commands accumulate pages with
// append, and appending an empty page to a nil slice leaves it nil, so an
// empty list encoded as `"data": null` — which `jq '.data[]'` refuses to
// iterate — although the API itself had returned `[]`.
func newListEnvelope(data any, nextPage *int32, total *int32) listEnvelope {
	if v := reflect.ValueOf(data); v.Kind() == reflect.Slice && v.IsNil() {
		data = reflect.MakeSlice(v.Type(), 0, 0).Interface()
	}
	env := listEnvelope{Data: data, Total: total}
	if nextPage != nil && *nextPage != 0 {
		env.NextPage = nextPage
	}
	return env
}

// JSONList encodes data as a pagination envelope: {"data":[…],"nextPage":N,"total":N}.
// nextPage is omitted when nil or zero; total is omitted when nil.
func (c *Config) JSONList(data any, nextPage *int32, total *int32) error {
	c.noteKeys(data, true)
	return c.JSON(newListEnvelope(data, nextPage, total))
}

// YAMLList encodes data as a pagination envelope in YAML.
func (c *Config) YAMLList(data any, nextPage *int32, total *int32) error {
	return c.YAML(newListEnvelope(data, nextPage, total))
}

// TableOption adjusts how one Table call fits the terminal.
type TableOption func(*tableOpts)

type tableOpts struct {
	essential  map[string]bool
	identifier map[string]bool
}

// Essential marks columns, named by header, that are never dropped to fit
// the terminal. They can still be shortened with "…". It is for the column
// that carries the point of the table — the DNS answer, the domains an
// unverified contact puts at risk — which, being the widest, used to be the
// first to go.
func Essential(headers ...string) TableOption {
	return func(o *tableOpts) {
		if o.essential == nil {
			o.essential = map[string]bool{}
		}
		for _, h := range headers {
			o.essential[h] = true
		}
	}
}

// Identifier marks columns, named by header, that hold what a row is called
// — a domain name, an ID — and so are neither dropped nor shortened while any
// other column can still give way. At 60 columns `domain list` cut two
// domains to "namecom-smoke-37de95…" and "namecom-smoke2-37de9…", which could
// no longer be told apart, while AUTO-RENEW and LOCKED stayed (#364). An
// identifier is shortened only when every other column is already at its
// narrowest or gone, so a table still fits rather than overflowing.
func Identifier(headers ...string) TableOption {
	return func(o *tableOpts) {
		if o.identifier == nil {
			o.identifier = map[string]bool{}
		}
		for _, h := range headers {
			o.identifier[h] = true
		}
	}
}

// minColWidth is how narrow fitColumns shortens a column before it starts
// dropping columns instead. Twenty characters keeps enough of a hostname, a
// TXT value or a domain name to tell rows apart.
const minColWidth = 20

// Table renders headers and rows as a bordered table that fits the terminal.
//
// Tables were rendered at their natural width with no regard for the terminal:
// `domain list` came to 113 columns, `order list` 99, `dns list` 87. In an
// 80-column terminal every one of them wrapped and the rounded borders came
// apart. Trailing columns were then dropped to fit — but one long value was
// enough to drop everything after it: an SPF record left `dns list` showing
// only ID and HOST, the answer itself gone, even at 120 columns (#233).
//
// So the widest cells are shortened with "…" first, down to minColWidth, and
// only then are columns dropped: from the right, never the first column, and
// never one marked Essential or Identifier. An Identifier column is shortened
// only as a last resort. A footer says what was hidden or shortened.
// --wide opts out; so does any non-terminal writer, since a pipe has no width
// to fit and its consumer wants the whole row.
func (c *Config) Table(headers []string, rows [][]string, opts ...TableOption) {
	var o tableOpts
	for _, opt := range opts {
		opt(&o)
	}
	if c.Format == FormatTSV {
		c.writeTSV(headers, tsvCells(rows))
		return
	}
	headers, rows = sanitizeCells(headers), sanitizeRows(rows)
	rows = dashEmpty(rows, 0)
	if c.Plain {
		if c.NoHeader {
			headers = nil
		}
		c.plainTable(headers, rows)
		return
	}
	color := c.ColorEnabled()
	headers, rows, dropped, truncated := c.fitColumns(headers, rows, o)

	cell := lipgloss.NewStyle().Padding(0, 1)
	header := cell.Bold(color)
	if color {
		header = header.Foreground(lipgloss.Color("15")) // bright white
	}

	styleFunc := func(row, _ int) lipgloss.Style {
		if row == table.HeaderRow {
			return header
		}
		return cell
	}

	t := table.New().
		StyleFunc(styleFunc).
		Border(lipgloss.RoundedBorder()).
		BorderColumn(true)
	if !c.NoHeader {
		t = t.Headers(headers...)
	}

	if color {
		t = t.BorderStyle(styleBorder)
	}

	for _, row := range rows {
		t.Row(row...)
	}

	fmt.Fprintln(c.Writer, t.Render())

	var notes []string
	if len(dropped) > 0 {
		notes = append(notes, fmt.Sprintf("%s hidden (%s)",
			Plural(len(dropped), "column"), strings.Join(dropped, ", ")))
	}
	if truncated {
		notes = append(notes, "long values cut short with …")
	}
	if len(notes) > 0 {
		// Wrapped, as the footer under it is: in a terminal narrow enough to
		// cut the table, it was the one line that overflowed (#325).
		note := strings.Join(notes, "; ") + " — widen the terminal, pass --wide, or use -o json"
		for _, line := range c.packParts([]string{note}, "") {
			fmt.Fprintln(c.EWriter, c.Dim(line))
		}
	}
}

// None is what a table shows for a missing value.
const None = "—"

// dashEmpty returns rows with each empty cell, from column from onward,
// replaced by None. rows itself is not modified.
//
// A missing value was a blank cell in some tables and "—" in others — a
// missing DNS priority was blank, a missing price in `domain check` a dash
// (#238). A blank cell also reads as a rendering failure, and in a plain
// table it vanishes under awk's whitespace splitting, shifting every later
// field left. Doing it here covers every table without each caller having to
// remember.
func dashEmpty(rows [][]string, from int) [][]string {
	out := make([][]string, len(rows))
	for i, r := range rows {
		out[i] = r
		for j := from; j < len(r); j++ {
			if strings.TrimSpace(ansi.Strip(r[j])) == "" {
				if sameBacking(out[i], r) {
					out[i] = append([]string(nil), r...)
				}
				out[i][j] = None
			}
		}
	}
	return out
}

// sameBacking reports whether a and b share their first element's storage.
func sameBacking(a, b []string) bool {
	return len(a) > 0 && len(b) > 0 && &a[0] == &b[0]
}

// plainTable prints headers (when non-nil) and rows as columns aligned with
// spaces, two between each, with no borders and no trailing whitespace —
// the shape `gh` prints into a pipe (#233). The bordered table kept its box
// drawing when piped, so `namecom domain list -o table | awk '{print $1}'`
// printed "╭───" and "│". The cells arrive sanitized as one line each
// (SanitizeLine), a line feed or tab in one shown as \n or \t, so every
// row stays one line and awk splits it where the columns are.
func (c *Config) plainTable(headers []string, rows [][]string) {
	all := rows
	if headers != nil {
		all = append([][]string{headers}, rows...)
	}
	n := 0
	for _, r := range all {
		n = max(n, len(r))
	}
	clean := make([][]string, len(all))
	widths := make([]int, n)
	for i, r := range all {
		clean[i] = make([]string, len(r))
		for j, v := range r {
			clean[i][j] = v
			widths[j] = max(widths[j], lipgloss.Width(v))
		}
	}
	for _, r := range clean {
		var b strings.Builder
		for j, v := range r {
			if j > 0 {
				b.WriteString("  ")
			}
			b.WriteString(v)
			if j < len(r)-1 {
				b.WriteString(strings.Repeat(" ", widths[j]-lipgloss.Width(v)))
			}
		}
		fmt.Fprintln(c.Writer, strings.TrimRight(b.String(), " "))
	}
}

// fitColumns makes a table fit MaxWidth. It shortens the widest columns, and
// if that is not enough, drops trailing columns that are not essential. It
// returns the surviving headers and rows, the names of the columns dropped,
// and whether any cell was shortened.
//
// The first column is never dropped: a table of nothing but a row count is
// worse than one that overflows, and callers put the identifying column first.
// Identifier columns keep their natural width until nothing else can be
// shortened or dropped; only then are they shortened like any other.
func (c *Config) fitColumns(headers []string, rows [][]string, o tableOpts) ([]string, [][]string, []string, bool) {
	if c.Wide || c.MaxWidth <= 0 || len(headers) == 0 {
		return headers, rows, nil, false
	}

	keep := make([]int, len(headers)) // indexes of the surviving columns
	for i := range keep {
		keep[i] = i
	}
	// A header that is not printed takes no width: under --no-header, a
	// domain was cut to make room for "AUTO-RENEW" above "yes".
	measured := headers
	if c.NoHeader {
		measured = nil
	}
	var natural, widths []int
	for {
		natural = colWidths(measured, rows, keep)
		dated := datedWidths(measured, rows, keep)
		fixed := make([]bool, len(keep))
		for k, i := range keep {
			fixed[k] = o.identifier[headers[i]]
		}
		var fits bool
		widths, fits = shrinkToFit(measured, keep, natural, dated, fixed, c.MaxWidth)
		if fits {
			widths = giveBack(widths, natural, dated, c.MaxWidth)
			break
		}
		drop := -1
		for k := len(keep) - 1; k > 0; k-- {
			if h := headers[keep[k]]; !o.essential[h] && !o.identifier[h] {
				drop = k
				break
			}
		}
		if drop < 0 {
			// Nothing left to drop. Shorten the identifiers too, as a last
			// resort; if even that does not fit, overflow at the narrowest
			// widths.
			widths, fits = shrinkToFit(measured, keep, natural, dated, nil, c.MaxWidth)
			if fits {
				widths = giveBack(widths, natural, dated, c.MaxWidth)
			}
			break
		}
		keep = append(keep[:drop:drop], keep[drop+1:]...)
	}
	if len(keep) == len(headers) && slices.Equal(widths, natural) {
		return headers, rows, nil, false
	}

	kept := make(map[int]bool, len(keep))
	for _, i := range keep {
		kept[i] = true
	}
	var dropped []string
	for i, h := range headers {
		if !kept[i] {
			dropped = append(dropped, strings.ToLower(h))
		}
	}

	outHeaders := make([]string, len(keep))
	for k, i := range keep {
		outHeaders[k] = headers[i]
	}
	truncated := false
	outRows := make([][]string, 0, len(rows))
	for _, r := range rows {
		nr := make([]string, 0, len(keep))
		for k, i := range keep {
			if i >= len(r) {
				break
			}
			v := r[i]
			if lipgloss.Width(v) > widths[k] {
				v = shortenCell(v, widths[k])
				truncated = true
			}
			nr = append(nr, v)
		}
		outRows = append(outRows, nr)
	}
	return outHeaders, outRows, dropped, truncated
}

// datedCell matches a cell ExpiryDate writes: a date, then its relative
// phrase in parentheses ("2026-07-19 (3 months ago)").
var datedCell = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \(.*\)$`)

// shortenCell cuts v to width columns with "…". A date with its relative
// phrase loses the whole phrase instead: cut, "2026-07-19 (3 month…" lost
// "ago", and an overdue deadline read as a future one (#293).
func shortenCell(v string, width int) string {
	const date = len("2006-01-02")
	if datedCell.MatchString(ansi.Strip(v)) && width >= date {
		return ansi.Truncate(v, date, "")
	}
	return ansi.Truncate(v, width, "…")
}

// shrinkToFit narrows the widest column a character at a time until the table
// fits maxWidth, taking no column below minColWidth or its header's width. It
// returns the widths and whether they fit. headers is nil when none is
// printed. A column whose fixed entry is true is not narrowed at all.
//
// A column of dates (dated, see datedWidths) first loses the relative
// phrases, all at once, since shortenCell cuts a date to the date alone
// whatever width it is given: narrowed a character at a time, it was given
// 20 columns and drew 10, and the spare 10 went unused while a domain or an
// email address beside it was cut. giveBack returns them, if they are not
// needed after all.
func shrinkToFit(headers []string, keep, natural, dated []int, fixed []bool, maxWidth int) ([]int, bool) {
	widths := append([]int(nil), natural...)
	if tableWidth(widths) > maxWidth {
		for k, d := range dated {
			if d > 0 {
				widths[k] = min(widths[k], d)
			}
		}
	}
	floor := make([]int, len(widths))
	for k, i := range keep {
		h := 0
		if i < len(headers) {
			h = lipgloss.Width(headers[i])
		}
		floor[k] = min(widths[k], max(minColWidth, h))
		if k < len(fixed) && fixed[k] {
			floor[k] = widths[k]
		}
	}
	for tableWidth(widths) > maxWidth {
		widest := -1
		for k, w := range widths {
			if w > floor[k] && (widest < 0 || w > widths[widest]) {
				widest = k
			}
		}
		if widest < 0 {
			return widths, false
		}
		widths[widest]--
	}
	return widths, true
}

// giveBack hands the width a fitted table leaves unused to the columns that
// were narrowed, from the first, up to each one's natural width. A column of
// dates gets its phrases back only if all of them fit: a width between the
// date and the whole would still draw the date alone.
func giveBack(widths, natural, dated []int, maxWidth int) []int {
	spare := maxWidth - tableWidth(widths)
	for k := range widths {
		need := natural[k] - widths[k]
		if spare <= 0 {
			break
		}
		if need <= 0 || (dated[k] > 0 && widths[k] <= dated[k] && need > spare) {
			continue
		}
		add := min(need, spare)
		widths[k] += add
		spare -= add
	}
	return widths
}

// datedWidths returns, for each column at the given indexes, the width it
// takes with every date cut to the date alone (see shortenCell), or 0 for a
// column with no such date.
func datedWidths(headers []string, rows [][]string, cols []int) []int {
	const date = len("2006-01-02")
	w := make([]int, len(cols))
	has := make([]bool, len(cols))
	for k, i := range cols {
		if i < len(headers) {
			w[k] = lipgloss.Width(headers[i])
		}
	}
	for _, r := range rows {
		for k, i := range cols {
			if i >= len(r) {
				continue
			}
			cw := lipgloss.Width(r[i])
			if datedCell.MatchString(ansi.Strip(r[i])) {
				has[k], cw = true, date
			}
			w[k] = max(w[k], cw)
		}
	}
	for k := range w {
		if !has[k] {
			w[k] = 0
		}
	}
	return w
}

// colWidths measures the columns at the given indexes at their natural
// (widest-cell) width. lipgloss.Width is used rather than len because cells
// arrive pre-styled — ExpiryDate returns ANSI escapes — and because a domain
// may hold wide runes.
func colWidths(headers []string, rows [][]string, cols []int) []int {
	w := make([]int, len(cols))
	for k, i := range cols {
		if i < len(headers) {
			w[k] = lipgloss.Width(headers[i])
		}
	}
	for _, r := range rows {
		for k, i := range cols {
			if i < len(r) {
				if cw := lipgloss.Width(r[i]); cw > w[k] {
					w[k] = cw
				}
			}
		}
	}
	return w
}

// tableWidth is the rendered width of a table with the given column widths:
// each column carries one space of padding on each side, and there is a border
// rune before the first column, between every pair, and after the last.
func tableWidth(widths []int) int {
	total := len(widths) + 1
	for _, w := range widths {
		total += w + 2
	}
	return total
}

// KVTables renders several objects that KVTable shows one at a time, such as
// `domain get a.com b.com`. In a table each is a KVTable under its title,
// with a blank line between them. In TSV they are one table, as a list is
// (#268): a header row of their fields, in the order first seen, and a row
// per object, empty where an object lacks a field. Field<TAB>value blocks,
// one per object, could not be read as a list. The header is the field names
// exactly as one object's field<TAB>value rows print them, not capitalised
// like a list's headers, so a script reads the same names whether it asked
// for one object or several.
func (c *Config) KVTables(titles []string, objs [][][]string) {
	if c.Format != FormatTSV {
		for i, rows := range objs {
			if i > 0 && c.Format == FormatTable && !c.QuietMode {
				fmt.Fprintln(c.Writer)
			}
			if titles[i] != "" {
				c.Title(titles[i])
			}
			c.KVTable(rows)
		}
		return
	}
	if c.QuietMode {
		return
	}
	// A field one object has and an earlier one lacks goes after the field
	// before it in that object, not at the end, so that objects whose rows
	// are the same fields with some left out keep that order.
	var fields []string
	for _, rows := range objs {
		at := 0
		for _, r := range rows {
			if i := slices.Index(fields, r[0]); i >= 0 {
				at = i + 1
				continue
			}
			fields = slices.Insert(fields, at, r[0])
			at++
		}
	}
	col := make(map[string]int, len(fields))
	for i, f := range fields {
		col[f] = i
	}
	table := make([][]string, len(objs))
	for i, rows := range objs {
		table[i] = make([]string, len(fields))
		for _, r := range rows {
			table[i][col[r[0]]] = r[1]
		}
	}
	c.writeTSV(fields, tsvCells(table))
}

// KVTable renders a headerless two-column key-value table with styled field names.
func (c *Config) KVTable(rows [][]string) {
	// Structured modes get their data from the caller's own JSON/YAML encoding;
	// emitting an ASCII table here would append a second, unparseable document.
	// Every sibling renderer (Success, Hint, Step, Count, Empty, Title) already
	// gates on format — this one did not, which is how `auth status -o json`
	// came to print an envelope followed by a table.
	if c.Format == FormatJSON || c.Format == FormatYAML || c.QuietMode {
		return
	}
	if c.Format == FormatTSV {
		c.writeTSV(nil, tsvCells(rows))
		return
	}
	rows = dashEmpty(sanitizeRows(rows), 1)
	if c.Plain {
		c.plainTable(nil, rows)
		return
	}
	color := c.ColorEnabled()

	valueStyle := lipgloss.NewStyle().Padding(0, 1)
	fieldStyle := lipgloss.NewStyle().Padding(0, 1)
	if color {
		fieldStyle = fieldStyle.Bold(true) // bold, not blue: colour is for what needs action
	}

	styleFunc := func(_, col int) lipgloss.Style {
		if col == 0 {
			return fieldStyle
		}
		return valueStyle
	}

	t := table.New().
		StyleFunc(styleFunc).
		Border(lipgloss.RoundedBorder()).
		BorderColumn(true)

	if color {
		t = t.BorderStyle(styleBorder)
	}

	for _, row := range rows {
		t.Row(row...)
	}

	// Wrap values to the terminal, as Table drops columns to fit it: a long
	// value — a nameserver list, a forwarding URL — otherwise ran past the
	// edge and the borders came apart. Width is set only when the table is too
	// wide, because lipgloss also stretches a narrower table to fill it.
	// --wide and a non-terminal writer keep the natural width.
	if !c.Wide && c.MaxWidth > 0 && tableWidth(colWidths(nil, rows, []int{0, 1})) > c.MaxWidth {
		t = t.Width(c.MaxWidth)
	}

	fmt.Fprintln(c.Writer, t.Render())
}

// PrintQuiet prints each value on its own line — used for -q/--quiet mode so
// scripts can pipe IDs: `namecom dns list d.com -q | xargs ...`
func (c *Config) PrintQuiet(vals []string) {
	for _, v := range vals {
		fmt.Fprintln(c.Writer, Sanitize(v))
	}
}

// Quiet reports whether quiet mode is on, and when it is, prints vals one per
// line first, skipping empty ones. Commands call it ahead of their format
// switch so -q overrides -o json as well as the table:
//
//	if out.Quiet(id) {
//		return nil
//	}
//
// Called with no values it prints nothing, which is the quiet output of every
// update and delete.
func (c *Config) Quiet(vals ...string) bool {
	if !c.QuietMode {
		return false
	}
	for _, v := range vals {
		if v != "" {
			fmt.Fprintln(c.Writer, Sanitize(v))
		}
	}
	return true
}

// SandboxTag returns a styled "[sandbox]" badge when c.Sandbox is set, or ""
// otherwise. Used to flag output that came from the sandbox API so it's never
// mistaken for a production result.
func (c *Config) SandboxTag() string {
	if !c.Sandbox {
		return ""
	}
	if c.ColorEnabled() {
		return render(lipgloss.NewStyle().Bold(true).Foreground(acAmber), "[sandbox]") + " "
	}
	return "[sandbox] "
}

// Success reports that a mutating command completed.
//
// Many mutating commands (deletes, toggles, imports) have no format switch of
// their own and call only this. Printing "✓ <msg>" unconditionally meant
// `namecom dns delete … -o json | jq .` received a checkmark line and failed to
// parse — and since DefaultConfig() selects JSON whenever stdout is not a TTY,
// that was the default in every pipe. So structured modes get a structured
// envelope here, matching Hint/Step/Count/Empty, which already gate on format.
//
// The envelope says "changed": true. A write that found nothing to do calls
// Unchanged instead, so a script can tell the two apart without matching
// "already" in the message (#240).
func (c *Config) Success(msg string) { c.result(msg, true) }

// Unchanged reports that a mutating command found the target already in the
// requested state and sent nothing: "changed": false in JSON and YAML, and
// the same "✓" line as Success in a table.
func (c *Config) Unchanged(msg string) { c.result(msg, false) }

// writeResult is the document Success and Unchanged print in JSON and YAML.
type writeResult struct {
	Success bool   `json:"success"`
	Changed bool   `json:"changed"`
	Message string `json:"message"`
}

// ResultItem is one target of a write over several — a domain toggled, a
// record deleted — as Results reports it. Domain and ID name the target;
// either may be left empty.
type ResultItem struct {
	Domain  string `json:"domain,omitempty"`
	ID      int    `json:"id,omitempty"`
	Changed bool   `json:"changed"`
	Message string `json:"message"`
	// Order, TotalPaid and ExpireDate are a purchase's.
	Order      int      `json:"order,omitempty"`
	TotalPaid  *float64 `json:"totalPaid,omitempty"`
	ExpireDate string   `json:"expireDate,omitempty"`
}

// writeResults is the document Results prints for several targets: the
// write-result keys, summarizing, and one item per target under "data".
type writeResults struct {
	Success bool         `json:"success"`
	Changed bool         `json:"changed"`
	Message string       `json:"message"`
	Data    []ResultItem `json:"data"`
}

// Results reports a write over several targets as one document (#240).
// Calling Success once per target printed a document each, so stdout was a
// stream of them where the contract promises one.
//
// In table mode Add prints each target's "✓" line at once, as Success does.
// In JSON and YAML it keeps them, and Print writes them out: one target as
// the {"success", "changed", "message"} document Success prints, so a write
// to one target looks the same whichever command made it, and several as
// that document with "changed" true when any target changed, and the
// targets under "data". A script can read .changed from either.
type Results struct {
	c     *Config
	items []ResultItem
	// Purchases prints one item as a list of one, since a single purchase has
	// a document of its own, and gives TSV the purchase's columns.
	Purchases bool
}

// Results starts a report of a write over several targets.
func (c *Config) Results() *Results { return &Results{c: c} }

// Add records one target's outcome.
func (r *Results) Add(it ResultItem) {
	if r.c.Format == FormatTable {
		r.c.result(it.Message, it.Changed)
		return
	}
	r.items = append(r.items, it)
}

// Print writes the kept targets, with summary as the message when there is
// more than one. Nothing is printed when there are none, or in table mode,
// where Add printed them already.
func (r *Results) Print(summary string) {
	c := r.c
	if c.QuietMode || len(r.items) == 0 || c.Format == FormatTable {
		return
	}
	if len(r.items) == 1 && !r.Purchases {
		c.result(r.items[0].Message, r.items[0].Changed)
		return
	}
	if c.Format == FormatTSV {
		rows := make([][]string, len(r.items))
		for i, it := range r.items {
			id := ""
			if it.ID != 0 {
				id = strconv.Itoa(it.ID)
			}
			rows[i] = []string{it.Domain, id, strconv.FormatBool(it.Changed), it.Message}
			if r.Purchases {
				order, paid := "", ""
				if it.Order != 0 {
					order = strconv.Itoa(it.Order)
				}
				if it.TotalPaid != nil {
					paid = strconv.FormatFloat(*it.TotalPaid, 'f', -1, 64)
				}
				rows[i] = append(rows[i], order, paid, it.ExpireDate)
			}
		}
		headers := []string{"domain", "id", "changed", "message"}
		if r.Purchases {
			headers = append(headers, "order", "totalPaid", "expireDate")
		}
		c.writeTSV(headers, rows)
		return
	}
	// The items' keys, for --fields: omitempty leaves out an item's id.
	c.noteKeys(r.items, true)
	doc := writeResults{Success: true, Message: summary, Data: r.items}
	for _, it := range r.items {
		doc.Changed = doc.Changed || it.Changed
	}
	if c.Format == FormatYAML {
		_ = writeYAML(c.Writer, doc)
		return
	}
	_ = encodeJSON(c.Writer, doc)
}

// WithChanged returns v, which must encode as a JSON object, with a
// "changed" key added after its own. It is for a write that returns a
// resource either way — `dns create --if-not-exists` prints the record it
// made or the one already there — so a script can tell which without
// comparing IDs (#240). Key order is kept, so YAML matches JSON.
func WithChanged(v any, changed bool) (json.RawMessage, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	b = bytes.TrimSpace(b)
	if len(b) < 2 || b[0] != '{' || b[len(b)-1] != '}' {
		return nil, fmt.Errorf("adding \"changed\": %s is not a JSON object", b)
	}
	inner := bytes.TrimSpace(b[1 : len(b)-1])
	out := append([]byte{'{'}, inner...)
	if len(inner) > 0 {
		out = append(out, ',')
	}
	out = append(out, `"changed":`...)
	out = strconv.AppendBool(out, changed)
	return append(out, '}'), nil
}

// Written prints the result of a write that returns what it wrote, v — a
// record, a forwarding, an order: v itself in JSON and YAML, and in TSV the
// same keys as field<TAB>value rows, as TSVObject prints them. A table prints
// msg, as Success does. --quiet prints nothing.
//
// TSV printed Success's success/changed/message rows, so -o tsv and -o json
// had different keys for the same write, and --fields, which picks the JSON
// keys, could not pick what TSV had printed (#325).
func (c *Config) Written(v any, msg string) error { return c.written(v, nil, msg) }

// WrittenChanged is Written for a write that may have found nothing to do,
// such as `dns update` asked for the values a record already has: v gets a
// "changed" key, in TSV too, and a table prints msg as Unchanged when changed
// is false. TSV said "changed true" for a no-op whatever JSON said (#325).
func (c *Config) WrittenChanged(v any, changed bool, msg string) error {
	return c.written(v, &changed, msg)
}

func (c *Config) written(v any, changed *bool, msg string) error {
	if c.QuietMode {
		return nil
	}
	doc := v
	keys := jsonKeys(reflect.TypeOf(v))
	if changed != nil {
		raw, err := WithChanged(v, *changed)
		if err != nil {
			return err
		}
		doc, keys = raw, append(slices.Clone(keys), "changed")
		c.noteKnown(keys)
	}
	switch c.Format {
	case FormatJSON:
		return c.JSON(doc)
	case FormatYAML:
		return c.YAML(doc)
	case FormatTSV:
		return c.TSVObjectKeys(doc, keys)
	}
	c.result(msg, changed == nil || *changed)
	return nil
}

func (c *Config) result(msg string, changed bool) {
	if c.QuietMode {
		return
	}
	c.noteKeys(writeResult{}, false)
	switch c.Format {
	case FormatJSON:
		_ = encodeJSON(c.Writer, writeResult{Success: true, Changed: changed, Message: msg})
		return
	case FormatYAML:
		_ = writeYAML(c.Writer, writeResult{Success: true, Changed: changed, Message: msg})
		return
	case FormatTSV:
		// The document's keys and values, as TSV prints any object.
		c.writeTSV(nil, [][]string{{"success", "true"}, {"changed", strconv.FormatBool(changed)}, {"message", msg}})
		return
	}
	msg = Sanitize(msg)
	if c.ColorEnabled() {
		fmt.Fprintln(c.Writer, render(styleSuccess, "✓")+" "+c.SandboxTag()+msg)
	} else {
		fmt.Fprintln(c.Writer, "✓ "+c.SandboxTag()+msg)
	}
}

// Note prints a dim line of information to stderr — something worth knowing
// that is neither a warning nor a next step, such as which check sandbox mode
// uses. Shown only in table mode, and never in quiet mode.
//
// The CLI has four status symbols: ✓ success, ! warning, ✗ error and → next
// step (#238). A note used to borrow →, as in "→ Sandbox mode: …", which made
// it read as an instruction; it carries no symbol now.
func (c *Config) Note(msg string) {
	if c.Format != FormatTable || c.QuietMode {
		return
	}
	fmt.Fprintln(c.EWriter, c.Dim(msg))
}

// Hint prints a dimmed next-step suggestion to stderr — shown only in table
// mode, and never in quiet mode.
//
// It went to stdout, so `domain list -o table > domains.txt` saved the
// "→ Run …" lines with the table (#233). stdout is for the result; anything
// said about the result goes to stderr, as gh does.
func (c *Config) Hint(msg string) {
	if c.Format != FormatTable || c.QuietMode {
		return
	}
	// Wrapped to the terminal, continuation lines under the text rather than
	// the arrow. Sanitized first, so the width measured is the width printed.
	msg = Sanitize(msg)
	lines := []string{msg}
	if c.MaxWidth > 2 && ansi.StringWidth(msg)+2 > c.MaxWidth {
		lines = wrapWords(msg, c.MaxWidth-2)
	}
	// Each line styled on its own: lipgloss pads every line of a block to
	// the widest, so the wrapped hint's last line ended in spaces (#325).
	for i, line := range lines {
		lead := "  "
		if i == 0 {
			lead = c.Dim("→") + " "
		}
		fmt.Fprintln(c.EWriter, lead+c.Dim(line))
	}
}

// Warn prints a warning message to stderr.
//
// In JSON and YAML modes it prints nothing: the warning is kept, and comes
// out at the end of the command as the error envelope's "warnings" array, or,
// when the command succeeded, as a {"warnings": [...]} document on stderr
// (FlushWarnings). A plain "! …" line there made stderr two documents, one of
// them not JSON, which a script reading the error envelope could not parse —
// the --base-url warning did it on every run (#240).
func (c *Config) Warn(msg string) {
	if c.Format == FormatJSON || c.Format == FormatYAML {
		c.warnMu.Lock()
		c.warnings = append(c.warnings, msg)
		c.warnMu.Unlock()
		return
	}
	c.warnLine(msg)
}

// warnLine prints msg as a "! " line on stderr.
func (c *Config) warnLine(msg string) {
	msg = Sanitize(msg)
	if c.ColorEnabled() {
		fmt.Fprintln(c.EWriter, render(styleWarning, "!")+" "+msg)
	} else {
		fmt.Fprintln(c.EWriter, "! "+msg)
	}
}

// TakeWarnings returns the warnings Warn kept back in JSON and YAML modes,
// and forgets them.
func (c *Config) TakeWarnings() []string {
	c.warnMu.Lock()
	defer c.warnMu.Unlock()
	w := c.warnings
	c.warnings = nil
	return w
}

// FlushWarnings prints the warnings Warn kept back as one {"warnings": [...]}
// document on stderr, in the configured format, and nothing when there are
// none. The root command calls it after a command succeeds; on failure the
// error envelope carries them instead.
func (c *Config) FlushWarnings() {
	w := c.TakeWarnings()
	if len(w) == 0 {
		return
	}
	// Kept back while --fields ran the command in JSON mode, for a table or
	// TSV: they print as they would have.
	if c.Format != FormatJSON && c.Format != FormatYAML {
		for _, msg := range w {
			c.warnLine(msg)
		}
		return
	}
	doc := struct {
		Warnings []string `json:"warnings"`
	}{w}
	if c.Format == FormatYAML {
		_ = writeYAML(c.EWriter, doc)
		return
	}
	_ = encodeJSON(c.EWriter, doc)
}

// hintable is implemented by errors that carry an actionable suggestion.
type hintable interface {
	UserHint() string
}

// detailer is implemented by errors that carry structured detail for the
// JSON/YAML error envelope, such as a raw API response body.
type detailer interface {
	ErrorDetails() any
}

// suggester is implemented by errors that name the commands the user probably
// meant, such as an unknown subcommand. The JSON/YAML envelope lists them in
// `error.suggestions`, so a script need not parse them out of the hint (#237).
type suggester interface {
	error
	CommandSuggestions() []string
}

// idempotencyKeyer is implemented by the error from a write whose outcome is
// unknown, which names the X-Idempotency-Key it was sent with (#243).
type idempotencyKeyer interface {
	error
	IdempotencyKey() string
}

// Error types: the "type" field of the structured error envelope, one per
// kind of failure a script would branch on (#240). The JSON contract in docs/scripting.md
// lists them; adding one is a contract change.
const (
	ErrorTypeNotFound             = "not_found"
	ErrorTypeUsage                = "usage"
	ErrorTypeAuth                 = "auth"
	ErrorTypeRateLimited          = "rate_limited"
	ErrorTypeConflict             = "conflict"
	ErrorTypeConfirmationRequired = "confirmation_required"
	ErrorTypeProfileLimit         = "profile_limit"
	ErrorTypeAborted              = "aborted"
	ErrorTypeNetwork              = "network"
	ErrorTypeUnavailable          = "unavailable"
	ErrorTypeNotServed            = "not_served"
	ErrorTypeWaitIncomplete       = "wait_incomplete"
	ErrorTypeAPI                  = "api"
)

// ErrorInfo classifies an error for the structured envelope. The root
// command fills it in by the same rules that choose the exit code, which this
// package cannot see.
type ErrorInfo struct {
	// Type is one of the ErrorType constants. Empty means ErrorTypeAPI.
	Type string
	// Status is the HTTP status the API answered with, or 0 when the
	// failure was not an API response.
	Status int
}

// errorBody is the envelope's "error" object.
type errorBody struct {
	Type           string   `json:"type"`
	Status         int      `json:"status,omitempty"`
	Message        string   `json:"message"`
	Hint           string   `json:"hint,omitempty"`
	Details        any      `json:"details,omitempty"`
	Suggestions    []string `json:"suggestions,omitempty"`
	IdempotencyKey string   `json:"idempotencyKey,omitempty"`
}

// errorEnvelope is the document an error prints in JSON and YAML modes.
type errorEnvelope struct {
	Error    errorBody `json:"error"`
	Warnings []string  `json:"warnings,omitempty"`
}

// Error prints a user-facing error to stderr, with no classification: its
// envelope's type is "api". The root command uses ErrorWith.
func (c *Config) Error(err error) { c.ErrorWith(err, ErrorInfo{}) }

// ErrorWith prints a user-facing error to stderr. In JSON and YAML modes it
// is one structured document, with info's type and status, and any warnings
// Warn kept back; otherwise a "✗" line and a "→" hint.
func (c *Config) ErrorWith(err error, info ErrorInfo) {
	hint := errorHint(err)

	// Structured modes get a machine-readable envelope. The plain-text fallback
	// emits "error: <msg>", which looks like YAML but stops parsing as soon as
	// the message contains ": " — which nearly every wrapped error does.
	if c.Format == FormatJSON || c.Format == FormatYAML {
		e := errorBody{Type: info.Type, Status: info.Status, Message: err.Error(), Hint: hint}
		if e.Type == "" {
			e.Type = ErrorTypeAPI
		}
		if d := detailer(nil); errors.As(err, &d) {
			if details := d.ErrorDetails(); details != nil {
				e.Details = details
			}
		}
		if s, ok := errors.AsType[suggester](err); ok {
			e.Suggestions = s.CommandSuggestions()
		}
		if k, ok := errors.AsType[idempotencyKeyer](err); ok {
			e.IdempotencyKey = k.IdempotencyKey()
		}
		env := errorEnvelope{Error: e, Warnings: c.TakeWarnings()}
		if c.Format == FormatYAML {
			_ = writeYAML(c.EWriter, env)
			return
		}
		_ = encodeJSON(c.EWriter, env)
		return
	}
	// Warnings kept back while --fields ran the command in JSON mode.
	for _, w := range c.TakeWarnings() {
		c.warnLine(w)
	}
	// The four status symbols (#238): ✗ for the error and → for the hint, the
	// next step, as Hint prints it. Without colour the lines read
	// "error: …" and "  hint: …", the only output that did not use them.
	msg, hint := Sanitize(err.Error()), Sanitize(hint)
	if c.ColorEnabled() {
		fmt.Fprintln(c.EWriter, render(styleError, "✗")+" "+msg)
		if hint != "" {
			fmt.Fprintln(c.EWriter, render(styleDim, "→ "+hint))
		}
	} else {
		fmt.Fprintln(c.EWriter, "✗ "+msg)
		if hint != "" {
			fmt.Fprintln(c.EWriter, "→ "+hint)
		}
	}
	// What the failure left behind, after the line saying what failed: a
	// sync's "nothing was changed before the failure" came first and read
	// as the outcome of something not yet named.
	if a, ok := errors.AsType[aftermather](err); ok {
		for _, w := range a.Aftermath() {
			c.warnLine(w)
		}
	}
}

// aftermather is implemented by an error that says, in table mode, what the
// failure left behind — the writes made before it, those not attempted —
// in warnings printed after the error line. JSON and YAML report that in the
// command's own result document instead.
type aftermather interface {
	error
	Aftermath() []string
}

// errorHint returns the "what to do" line for err, or "" when there is none.
//
// The outermost error in the chain that has a UserHint decides, even when it
// returns "". A wrapper that rewrites the message rewrites the advice with it,
// and an empty hint is how it says the message already carries it:
// `domain "x" not found — run 'namecom domain list' …` used to be followed by
// the 404's generic "check the domain name or ID", saying it twice (#234).
func errorHint(err error) string {
	// Walk to the first hintable cause (e.g. fmt.Errorf("fetching: %w", apiErr)).
	// The loop stops at a nil cause: *net.DNSError and *json.UnmarshalTypeError
	// both have an Unwrap that returns nil, and assigning that to err crashed
	// the err.Error() below on every DNS failure and undecodable response.
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		if h, ok := cause.(hintable); ok {
			return h.UserHint()
		}
	}
	// Network-level failures. Any DNS failure counts, not only "no such host":
	// a resolver that times out or misbehaves is still the network.
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "could not reach the API — check your network connection"
	}
	msg := err.Error()
	if strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "dial tcp") ||
		strings.Contains(msg, "i/o timeout") {
		return "could not reach the API — check your network connection"
	}
	return ""
}

// statusColor returns the colour for status, and whether it has one. A
// prefix matches, for compound statuses like "pending_transfer".
func statusColor(status string) (lipgloss.AdaptiveColor, bool) {
	key := strings.ToLower(status)
	for k, v := range statusColors {
		if key == k || strings.HasPrefix(key, k) {
			return v, true
		}
	}
	return lipgloss.AdaptiveColor{}, false
}

// StatusBadge returns a domain, transfer or order status, coloured only when
// it needs attention: red for a failure, amber for pending. Every status had
// a coloured dot, so a list of healthy domains was a column of green (#238).
func (c *Config) StatusBadge(status string) string {
	color, ok := statusColor(status)
	if !c.ColorEnabled() || !ok {
		return c.unstyled(status)
	}
	dot := render(lipgloss.NewStyle().Foreground(color), "●")
	text := render(lipgloss.NewStyle().Bold(true).Foreground(color), status)
	return dot + " " + text
}

// TypeBadge returns a DNS record type, upper-cased and bold. It was drawn on a
// coloured background, one colour per type, which put nine colours on a
// `dns list` that asked nothing of the reader (#238).
func (c *Config) TypeBadge(typ string) string {
	upper := strings.ToUpper(typ)
	if !c.ColorEnabled() {
		return c.unstyled(upper)
	}
	return render(styleTitle, upper)
}

// AvailabilityBadge returns "✓ available" or "taken". A taken name is not an
// error, so it no longer carries ✗ or red; an available one is what the
// reader can act on, and keeps the check and the colour.
func (c *Config) AvailabilityBadge(purchasable bool) string {
	if !purchasable {
		return "taken"
	}
	if c.Format == FormatTSV {
		return "available"
	}
	if !c.ColorEnabled() {
		return "✓ available"
	}
	return render(styleSuccess, "✓") + " " + render(lipgloss.NewStyle().Foreground(acGreen), "available")
}

// BoolBadge returns "yes" or "no", in plain text.
//
// It returned a bold green "✓ yes" or red "✗ no", so a 250-row domain list
// was mostly green, and red landed on harmless values — Premium "no", Privacy
// "no", a TLD without DNSSEC (#238). Colour is for values that need action;
// use BoolAlert for those.
func (c *Config) BoolBadge(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// BoolAlert returns "yes" or "no" like BoolBadge, in amber when b equals
// alertOn: the value that needs the reader's attention, such as a domain that
// is not locked against transfer.
func (c *Config) BoolAlert(b, alertOn bool) string {
	s := c.BoolBadge(b)
	if b == alertOn {
		return c.Amber(s)
	}
	return s
}

// ExpiryDate formats a domain expiry date with color urgency indicators and a
// human-readable relative time suffix ("in 14 days", "12 days ago").
func (c *Config) ExpiryDate(t *time.Time) string {
	if t == nil {
		return ""
	}
	date := t.Format("2006-01-02")
	// TSV is read by programs: the date alone, not a phrase that changes
	// from one day to the next.
	if c.Format == FormatTSV {
		return date
	}
	days := time.Until(*t).Hours() / 24
	rel := relativeTime(days)
	label := date + " (" + rel + ")"
	if !c.ColorEnabled() {
		return label
	}
	return render(expiryStyle(days), label)
}

// expiryStyle picks the urgency styling for a date this many days away.
//
// Split out from ExpiryDate so the thresholds can be asserted directly: off a
// TTY lipgloss degrades every style to a no-op, so a test comparing rendered
// output cannot tell red from dim and passes whatever the code does.
func expiryStyle(days float64) lipgloss.Style {
	switch {
	case days < 7: // expired, or expiring inside a week
		return lipgloss.NewStyle().Bold(true).Foreground(acRed)
	case days < 30:
		return lipgloss.NewStyle().Bold(true).Foreground(acAmber)
	default:
		return styleDim
	}
}

// relativeTime is RelativeDays for an expiry date, where a date earlier
// today has already passed: "expired today" rather than "today".
func relativeTime(days float64) string {
	if days < 0 && days > -1 {
		return "expired today"
	}
	return RelativeDays(days)
}

// Relative phrases t relative to now — "in 5 months", "3 days ago" — with the
// units RelativeDays picks.
func Relative(t time.Time) string {
	return RelativeDays(time.Until(t).Hours() / 24)
}

// RelativeDays phrases a span of days from now, negative for the past: "today",
// "in 3 days", "5 months ago", "in 7 years". It is the one relative-time
// helper; every date and message uses it.
//
// Units widen with distance: days under 60, months under 24, years beyond. A
// date used to read "in 24 months" next to "in 5 months" and "in 7 years", and
// the same expired domain was "2 years ago" in `domain list` but "expired 804
// days ago" in `status` (#238). Days stay exact while a renewal decision is
// near; far off, only the magnitude matters, and callers print the absolute
// date beside it.
func RelativeDays(days float64) string {
	abs := days
	if abs < 0 {
		abs = -abs
	}
	if abs < 1 {
		return "today"
	}
	unit, n := humanizeDays(abs)
	if days < 0 {
		return fmt.Sprintf("%d %s ago", n, plural(unit, n))
	}
	return fmt.Sprintf("in %d %s", n, plural(unit, n))
}

// humanizeDays picks the coarsest unit that still says something useful about a
// span, and returns the count in that unit. Each threshold is applied to the
// rounded count, so no span reads as "60 days" or "24 months".
func humanizeDays(abs float64) (unit string, n int) {
	if d := int(abs + 0.5); d < 60 {
		return "day", d
	}
	if m := int(abs/30.44 + 0.5); m < 24 {
		return "month", m
	}
	return "year", int(abs/365.25 + 0.5)
}

func plural(unit string, n int) string {
	if n == 1 {
		return unit
	}
	return unit + "s"
}

// Plural returns n and noun together, with thousands separators and the noun
// pluralised: "1 year", "2 years", "6,522 domains". A noun ending in a
// consonant and y takes "ies" ("2 entries"); one ending in s, x, sh or ch
// takes "es"; anything else takes "s".
func Plural(n int, noun string) string {
	return Thousands(n) + " " + PluralNoun(n, noun)
}

// PluralNoun returns noun pluralised for n, without the number.
func PluralNoun(n int, noun string) string {
	if n == 1 || n == -1 || noun == "" {
		return noun
	}
	if len(noun) > 1 && strings.HasSuffix(noun, "y") && !strings.ContainsRune("aeiou", rune(noun[len(noun)-2])) {
		return noun[:len(noun)-1] + "ies"
	}
	for _, suf := range []string{"s", "x", "sh", "ch"} {
		if strings.HasSuffix(noun, suf) {
			return noun + "es"
		}
	}
	return noun + "s"
}

// Thousands formats n with comma thousands separators: 6522 → "6,522".
func Thousands(n int) string {
	return groupDigits(strconv.Itoa(n))
}

// Decimal formats an amount to two places with thousands separators:
// 100000 → "100,000.00".
func Decimal(v float64) string {
	return groupDigits(strconv.FormatFloat(v, 'f', 2, 64))
}

// Money formats a US-dollar amount: 100000 → "$100,000.00", -5 → "-$5.00".
// Prices printed as "$100000.00", which is hard to read at a glance in a
// prompt that is about to spend it (#238).
func Money(v float64) string {
	s := Decimal(v)
	if strings.HasPrefix(s, "-") {
		return "-$" + s[1:]
	}
	return "$" + s
}

// Price formats an amount for a table cell: Money in a table, and in TSV the
// plain number ("17.99") a program can read, as TSV prints a date without its
// "(in 3 months)" (#364).
func (c *Config) Price(v float64) string {
	if c.Format == FormatTSV {
		return strconv.FormatFloat(v, 'f', 2, 64)
	}
	return Money(v)
}

// groupDigits inserts commas into the integer part of a formatted number,
// leaving any sign, fraction, or non-numeric value ("NaN", "+Inf") alone.
func groupDigits(s string) string {
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	intPart, frac, hasFrac := strings.Cut(s, ".")
	if strings.Trim(intPart, "0123456789") != "" {
		return sign + s
	}
	var b strings.Builder
	for i, r := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if hasFrac {
		b.WriteString("." + frac)
	}
	return sign + b.String()
}

// spinFrames are the animation frames for the spinner.
var spinFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// spinnerTTY is the terminal check Spin and StartSpinner make. It is a
// variable, like IsInteractive, because under go test stderr is never a
// terminal: every spinner was a no-op there, so nothing could show that a
// command stops the spinner it starts. See RecordSpinners.
//
// A Windows console without virtual terminal processing counts as no
// terminal: the spinner's `\r\033[K` would print as text there.
var spinnerTTY = func() bool { return vtSupported && isStderrTTY() }

// spinRecorder, when set by RecordSpinners, stands in for the animation.
var spinRecorder *SpinRecorder

// SpinRecorder records the spinners Spin and StartSpinner start and stop, so a
// test can assert that a command leaves none running. Obtain one from
// RecordSpinners.
type SpinRecorder struct {
	mu      sync.Mutex
	started []string
	running map[int]string
	shown   []string
}

// RecordSpinners makes Spin and StartSpinner behave as they do on a terminal —
// subject to the same format and --quiet checks — but record each spinner in
// the returned SpinRecorder instead of drawing it. The returned function
// restores the previous behaviour. Intended for tests:
//
//	rec, restore := output.RecordSpinners()
//	defer restore()
func RecordSpinners() (*SpinRecorder, func()) {
	prevTTY, prevRec := spinnerTTY, spinRecorder
	r := &SpinRecorder{running: map[int]string{}}
	spinnerTTY, spinRecorder = func() bool { return true }, r
	return r, func() { spinnerTTY, spinRecorder = prevTTY, prevRec }
}

// Started returns the message of every spinner started, in order.
func (r *SpinRecorder) Started() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.started...)
}

// Running returns the messages of spinners started and not yet stopped, in
// the order they were started.
func (r *SpinRecorder) Running() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var msgs []string
	for i, m := range r.started {
		if _, ok := r.running[i]; ok {
			msgs = append(msgs, m)
		}
	}
	return msgs
}

// Shown returns every text a spinner would have drawn, in order: each
// spinner's starting message, then each change to it from Update or
// SpinnerNote.
func (r *SpinRecorder) Shown() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.shown...)
}

// start records a spinner and returns the function that records its stop.
func (r *SpinRecorder) start(msg string) func() {
	r.mu.Lock()
	id := len(r.started)
	r.started = append(r.started, msg)
	r.running[id] = msg
	r.shown = append(r.shown, msg)
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.running, id)
		r.mu.Unlock()
	}
}

// show records a change to a running spinner's text.
func (r *SpinRecorder) show(text string) {
	r.mu.Lock()
	r.shown = append(r.shown, text)
	r.mu.Unlock()
}

// spinLine is the text one spinner draws: its message, then the note
// SpinnerNote last gave it, if any.
type spinLine struct {
	mu        sync.Mutex
	msg, note string
	rec       *SpinRecorder // set when recording instead of drawing
}

func (l *spinLine) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.note == "" {
		return l.msg
	}
	return l.msg + " " + l.note
}

// setMsg replaces the message and drops the note, which was about the step
// the old message described.
func (l *spinLine) setMsg(msg string) { l.change(func() { l.msg, l.note = msg, "" }) }

// setNote replaces the note.
func (l *spinLine) setNote(note string) { l.change(func() { l.note = note }) }

func (l *spinLine) change(f func()) {
	l.mu.Lock()
	f()
	l.mu.Unlock()
	if l.rec != nil {
		l.rec.show(l.text())
	}
}

// spinning is the spinners being drawn now, oldest first. It is package
// state, like spinnerTTY, because there is one stderr to draw on, and the
// code that learns of a retry — the API client's hook — holds no spinner.
var spinning struct {
	mu    sync.Mutex
	lines []*spinLine
}

// startLine registers a spinner that is being drawn.
func startLine(msg string, rec *SpinRecorder) *spinLine {
	l := &spinLine{msg: msg, rec: rec}
	spinning.mu.Lock()
	spinning.lines = append(spinning.lines, l)
	spinning.mu.Unlock()
	return l
}

// end unregisters l. It is safe to call on a line never registered.
func (l *spinLine) end() {
	spinning.mu.Lock()
	defer spinning.mu.Unlock()
	for i, s := range spinning.lines {
		if s == l {
			spinning.lines = append(spinning.lines[:i], spinning.lines[i+1:]...)
			return
		}
	}
}

// SpinnerNote shows note after the message of the spinner on screen — the
// one started last — and reports whether there was one. A line printed to
// stderr while a spinner runs lands on top of its frame (#232), so a caller
// with something to say mid-operation, such as a retry, tries this first and
// prints a line only when it returns false. The note stays until the spinner
// stops, its message is updated, or another note replaces it.
func SpinnerNote(note string) bool {
	spinning.mu.Lock()
	var l *spinLine
	if n := len(spinning.lines); n > 0 {
		l = spinning.lines[n-1]
	}
	spinning.mu.Unlock()
	if l == nil {
		return false
	}
	l.setNote(note)
	return true
}

// Spin starts a spinner on stderr with the given message and returns a stop
// function. Call the returned function when the operation completes.
// In non-TTY or non-table mode it's a no-op (no spinner, no output).
func (c *Config) Spin(msg string) func() {
	return c.StartSpinner(msg).Stop
}

// Spinner is a running spinner whose message can be updated mid-operation.
// Obtain one via StartSpinner; call Stop when the operation completes.
type Spinner struct {
	line   *spinLine // nil when nothing is drawn
	stop   chan struct{}
	wg     sync.WaitGroup
	once   sync.Once
	onStop func() // set when a SpinRecorder is recording this spinner
}

// Stop halts the spinner and clears the line.
func (s *Spinner) Stop() {
	s.once.Do(func() {
		if s.line != nil {
			s.line.end()
		}
		close(s.stop)
		s.wg.Wait()
		if s.onStop != nil {
			s.onStop()
		}
	})
}

// Update changes the message shown next to the spinner frame, dropping any
// note SpinnerNote added to the old one.
func (s *Spinner) Update(msg string) {
	if s.line != nil {
		s.line.setMsg(msg)
	}
}

// StartSpinner starts a spinner that can be updated via Update while running.
// In non-TTY or non-table mode it is a no-op (Stop/Update are still safe to call).
func (c *Config) StartSpinner(msg string) *Spinner {
	s := &Spinner{stop: make(chan struct{})}
	if !spinnerTTY() || c.Format != FormatTable || c.QuietMode {
		return s
	}
	if spinRecorder != nil {
		s.onStop = spinRecorder.start(msg)
		s.line = startLine(msg, spinRecorder)
		return s
	}
	s.line = startLine(msg, nil)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(80 * time.Millisecond)
		defer ticker.Stop()
		i := 0
		for {
			select {
			case <-s.stop:
				fmt.Fprintf(c.EWriter, "\r\033[K")
				return
			case <-ticker.C:
				frame := spinFrames[i%len(spinFrames)]
				if c.ColorEnabled() {
					frame = render(styleDim, frame)
				}
				// Clear to the end of the line: the text shrinks when a note
				// is dropped or the message is updated to a shorter one.
				fmt.Fprintf(c.EWriter, "\r%s %s\033[K", frame, Sanitize(s.line.text()))
				i++
			}
		}
	}()
	return s
}

// DryRunRequest is one request a --dry-run would have sent, as the structured
// output formats print it. Body is omitted when nil.
type DryRunRequest struct {
	DryRun bool   `json:"dryRun"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   any    `json:"body,omitempty"`
	// Quote is what the request would charge, for a write that buys
	// something. Omitted for every other write.
	Quote *Quote `json:"quote,omitempty"`
	// SideEffects are changes the API makes beyond the request itself, one
	// sentence each — the MX records an email forwarding replaces (#358).
	// Omitted when there are none.
	SideEffects []string `json:"sideEffects,omitempty"`
	// Refund is what a refund request would return, for `order refund`.
	// Omitted for every other write.
	Refund *Refund `json:"refund,omitempty"`
}

// Refund is what an `order refund --dry-run` would refund: the order's
// items named in the request, and their total in the order's currency. The
// body holds only IDs, so the preview did not say what was refunded or for
// how much (#382).
type Refund struct {
	Total    float64      `json:"total"`
	Currency string       `json:"currency,omitempty"`
	Items    []RefundItem `json:"items"`
	// Summary is the table-mode line after "Would refund: ", worded by the
	// caller in the order's currency: "$35.98 for acme.io registration".
	Summary string `json:"-"`
}

// RefundItem is one item of a Refund, as the order lists it.
type RefundItem struct {
	ID     int     `json:"id"`
	Name   string  `json:"name,omitempty"`
	Type   string  `json:"type,omitempty"`
	Amount float64 `json:"amount"`
}

// Quote is the amount a billable request would charge, as a --dry-run of it
// reports. A register or renew body states a year count and, for a standard
// name, no price at all, so the preview never said what the real run would
// cost (#235).
type Quote struct {
	// Total is the amount charged for the whole order, in Currency.
	Total    float64 `json:"total"`
	Currency string  `json:"currency"`
	// Years is the term the total covers, when the purchase states one.
	Years int `json:"years,omitempty"`
	// Note qualifies the total: "premium", "aftermarket_b, flat price".
	Note string `json:"note,omitempty"`
	// Balance is the account balance in USD when the lookup succeeded, so a
	// script can see whether the account covers Total. Absent, not 0, when
	// it is unknown.
	Balance *float64 `json:"balance,omitempty"`
}

// Summary is the quote as one phrase: "$39.98 (2 years)".
func (q Quote) Summary() string {
	var parts []string
	if q.Years > 0 {
		parts = append(parts, Plural(q.Years, "year"))
	}
	if q.Note != "" {
		parts = append(parts, q.Note)
	}
	s := Money(q.Total)
	if len(parts) > 0 {
		s += " (" + strings.Join(parts, "; ") + ")"
	}
	return s
}

// DryRun prints the request a --dry-run would have sent.
// Pass a struct or map as body to pretty-print it as indented JSON; pass nil for no body.
//
// JSON and YAML modes get a {"dryRun": true, "method", "path", "body"}
// document rather than the request line: a script that asked for -o json had
// to parse text to inspect the planned request. That includes the non-TTY
// JSON default, as it does for Success — the text form in a pipe was the one
// thing a `| jq` could not read.
//
// A body that cannot be encoded is an error, and nothing is printed. The error
// used to be discarded, so a --price of +Inf previewed as no output at all in
// JSON and YAML, and as a request line with no body in table mode — and the
// command exited 0 as though the preview had worked.
func (c *Config) DryRun(method, path string, body any) error {
	return c.DryRunQuote(method, path, body, nil, "")
}

// DryRunQuote is DryRun for a request that charges money. JSON and YAML carry
// q as the document's "quote" field. Table mode follows the request with one
// line on stderr — "Would charge: $39.98 (2 years) · sandbox · profile
// default" — where context says who would pay (cmdutil.PromptContext). A nil
// q is DryRun exactly.
func (c *Config) DryRunQuote(method, path string, body any, q *Quote, context string) error {
	return c.DryRunEffects(method, path, body, q, context, nil)
}

// DryRunEffects is DryRunQuote for a request that changes more than it says:
// JSON and YAML carry effects as the document's "sideEffects" array, and
// table and TSV modes follow the request with one "Would also: …" line on
// stderr for each. No effects is DryRunQuote exactly.
func (c *Config) DryRunEffects(method, path string, body any, q *Quote, context string, effects []string) error {
	return c.DryRunOne(DryRunRequest{Method: method, Path: path, Body: body, Quote: q, SideEffects: effects}, context)
}

// DryRunOne prints one previewed request with whatever it carries: its
// Quote, SideEffects and Refund. JSON and YAML print req as the document;
// table and TSV modes print the request, then on stderr a "Would charge"
// line for the quote (with context, as DryRunQuote describes), a "Would
// refund" line for the refund, and a "Would also" line per side effect.
func (c *Config) DryRunOne(req DryRunRequest, context string) error {
	req.DryRun = true
	q, effects := req.Quote, req.SideEffects
	if c.filter != nil {
		c.filter.dryRun = true
	}
	switch c.Format {
	case FormatJSON:
		return dryRunErr(c.JSON(req))
	case FormatYAML:
		return dryRunErr(c.YAML(req))
	case FormatTSV:
		if err := c.dryRunTSV([]DryRunRequest{req}); err != nil {
			return err
		}
	default:
		if err := c.dryRunText([]DryRunRequest{req}); err != nil {
			return err
		}
	}
	if q != nil && !c.QuietMode {
		line := "Would charge: " + q.Summary()
		if context != "" {
			line += " · " + context
		}
		fmt.Fprintln(c.EWriter, Sanitize(line))
	}
	if r := req.Refund; r != nil && r.Summary != "" && !c.QuietMode {
		fmt.Fprintln(c.EWriter, Sanitize("Would refund: "+r.Summary))
	}
	if !c.QuietMode {
		for _, e := range effects {
			fmt.Fprintln(c.EWriter, Sanitize("Would also: "+e))
		}
	}
	return nil
}

// DryRunAll prints several previewed requests: one {"dryRun": true, "data":
// [...]} document in JSON and YAML modes, so the plan parses as a single
// document, and one request line each in table mode. The DryRun field of each
// request is set here. As with DryRun, a body that cannot be encoded fails the
// whole preview.
//
// The document was a bare array. Every list is wrapped in {"data": …} now,
// which is what the JSON contract promises (#240).
func (c *Config) DryRunAll(reqs []DryRunRequest) error {
	return c.dryRunPlan(reqs, nil)
}

// DryRunPurchases is DryRunAll for purchases, with what they charge together.
// context follows the total on its line, as in DryRunOne.
func (c *Config) DryRunPurchases(reqs []DryRunRequest, total *Quote, context string) error {
	if err := c.dryRunPlan(reqs, total); err != nil || c.QuietMode || c.Format == FormatJSON || c.Format == FormatYAML {
		return err
	}
	for _, r := range reqs {
		fmt.Fprintln(c.EWriter, Sanitize(fmt.Sprintf("Would charge: %s for %s", r.Quote.Summary(), r.Path)))
	}
	line := "Would charge in total: " + total.Summary()
	if context != "" {
		line += " · " + context
	}
	fmt.Fprintln(c.EWriter, Sanitize(line))
	return nil
}

func (c *Config) dryRunPlan(reqs []DryRunRequest, total *Quote) error {
	all := make([]DryRunRequest, len(reqs))
	for i, r := range reqs {
		r.DryRun = true
		all[i] = r
	}
	doc := dryRunPlan{DryRun: true, Quote: total, Data: all}
	switch c.Format {
	case FormatJSON:
		return dryRunErr(c.JSON(doc))
	case FormatYAML:
		return dryRunErr(c.YAML(doc))
	case FormatTSV:
		return c.dryRunTSV(all)
	}
	return c.dryRunText(all)
}

// dryRunTSV prints each request as a method, path, body row, the body as
// compact JSON, under a header of those keys.
func (c *Config) dryRunTSV(reqs []DryRunRequest) error {
	rows := make([][]string, len(reqs))
	for i, r := range reqs {
		body := ""
		if r.Body != nil {
			b, err := json.Marshal(r.Body)
			if err != nil {
				return dryRunErr(err)
			}
			body = string(unescapeHTML(b))
		}
		rows[i] = []string{r.Method, r.Path, body}
	}
	c.writeTSV([]string{"method", "path", "body"}, rows)
	return nil
}

// dryRunPlan is DryRunAll's document.
type dryRunPlan struct {
	DryRun bool `json:"dryRun"`
	// Quote is what several purchases charge together. Each has its own too.
	Quote *Quote          `json:"quote,omitempty"`
	Data  []DryRunRequest `json:"data"`
}

func dryRunErr(err error) error {
	if err != nil {
		return fmt.Errorf("previewing request: %w", err)
	}
	return nil
}

// dryRunText encodes every body before printing anything, so a failure
// leaves no request line behind without its body.
func (c *Config) dryRunText(reqs []DryRunRequest) error {
	bodies := make([][]byte, len(reqs))
	for i, r := range reqs {
		if r.Body == nil {
			continue
		}
		var buf bytes.Buffer
		if err := encodeJSON(&buf, r.Body); err != nil {
			return dryRunErr(err)
		}
		bodies[i] = bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	}
	for i, r := range reqs {
		if c.ColorEnabled() {
			tag := render(lipgloss.NewStyle().Foreground(lipgloss.Color("220")).Bold(true), "dry-run")
			m := render(lipgloss.NewStyle().Foreground(lipgloss.Color("111")).Bold(true), r.Method)
			p := render(styleDim, r.Path)
			fmt.Fprintf(c.Writer, "  [%s]  %s %s\n", tag, m, p)
		} else {
			fmt.Fprintf(c.Writer, "%s %s\n", Sanitize(r.Method), Sanitize(r.Path))
		}
		if bodies[i] != nil {
			// JSON escapes C0 but not DEL or C1.
			indented := "  " + strings.ReplaceAll(Sanitize(string(bodies[i])), "\n", "\n  ")
			fmt.Fprintln(c.Writer, indented)
		}
	}
	return nil
}

// Count prints the footer under a list — "3 domains" — with any notes after
// it on the same line: "25 transfers · first page — pass --all for the rest".
//
// A paginated list used to print two footers, "(250 domains)" and then
// "Showing 1–250 of 6522 — …" as a hint, saying the count twice and wrapping
// at 80 columns (#233). A list that has more to say passes it as a note.
func (c *Config) Count(n int, noun string, notes ...string) {
	c.Footer(append([]string{Plural(n, noun)}, notes...)...)
}

// Footer prints parts as one dim line on stderr, joined with " · ". Only in
// table mode, and not in quiet mode. Count is the usual caller; a paged list
// calls ListFooter. It goes to stderr for the reason Hint does.
//
// A line wider than the terminal breaks between parts, and a part wider
// than the terminal between words: `order list`'s footer was 111 columns,
// and wrapped mid-word at 80.
func (c *Config) Footer(parts ...string) {
	if c.Format != FormatTable || c.QuietMode {
		return
	}
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, Sanitize(p))
		}
	}
	if len(kept) == 0 {
		return
	}
	for _, line := range c.packParts(kept, " · ") {
		fmt.Fprintln(c.EWriter, c.Dim(line))
	}
}

// packParts joins parts with sep into lines no wider than MaxWidth, breaking
// only between parts, and between words within a part too wide for a line
// of its own. With no MaxWidth it is one line.
func (c *Config) packParts(parts []string, sep string) []string {
	if c.MaxWidth <= 0 {
		return []string{strings.Join(parts, sep)}
	}
	var lines []string
	cur := ""
	for _, p := range parts {
		switch {
		case cur == "":
			cur = p
		case ansi.StringWidth(cur+sep+p) <= c.MaxWidth:
			cur += sep + p
		default:
			lines = append(lines, cur)
			cur = p
		}
		if ansi.StringWidth(cur) > c.MaxWidth {
			wrapped := wrapWords(cur, c.MaxWidth)
			lines = append(lines, wrapped[:len(wrapped)-1]...)
			cur = wrapped[len(wrapped)-1]
		}
	}
	return append(lines, cur)
}

// wrapWords breaks s into lines no wider than width, between words only: a
// word wider than width has a line of its own. Not ansi.Wordwrap, which
// also breaks after a hyphen, and so split a flag from its "--".
func wrapWords(s string, width int) []string {
	var lines []string
	cur := ""
	for _, w := range strings.Fields(s) {
		switch {
		case cur == "":
			cur = w
		case ansi.StringWidth(cur)+1+ansi.StringWidth(w) <= width:
			cur += " " + w
		default:
			lines = append(lines, cur)
			cur = w
		}
	}
	return append(lines, cur)
}

// MorePages is the note under a list that stopped before its last page.
func MorePages(next int) string {
	return fmt.Sprintf("--page %d for more, --all for everything", next)
}

// ListPage is the page of a list a command printed, as its footer
// describes it. ListFooter prints it.
type ListPage struct {
	// Noun names one item, as Plural takes it: "domain", "record".
	Noun string
	// Page is the page asked for, from 1. An empty page past the first is
	// past the end of the list, and its footer says so, as
	// cmdutil.EmptyPage does.
	Page int
	// Count is how many items were printed.
	Count int
	// From and To are the positions of the first and last item in the whole
	// list, and Total its length, as the API reports them. Zero when it does
	// not, or when they would mislead: a list filtered after it was fetched,
	// or every page fetched from one past the first.
	From, To, Total int
	// Notes go after the count: "newest first".
	Notes []string
	// Next is the page after this one, or 0 when this is the last.
	Next int
	// Narrow names the flags that would narrow the list, offered after Next
	// ("--since or --domain"). Only flags not already given belong here.
	Narrow string
	// Brief is a --fields value for a list whose items are large. A JSON or
	// YAML list cut short without --fields or --jq suggests it.
	Brief string
}

// parts is the footer's parts: "Showing 1–2 of 6,522 domains" when the page
// is part of a longer list whose length is known, else "2 domains"; then
// the notes and the page to ask for next.
func (p ListPage) parts() []string {
	if p.Count == 0 && p.Page > 1 && p.Next == 0 {
		return []string{fmt.Sprintf("No %s on page %d", PluralNoun(2, p.Noun), p.Page),
			"that is past the last page; leave out --page to start at the first"}
	}
	count := Plural(p.Count, p.Noun)
	switch {
	case p.Total > p.Count && p.From > 0 && p.To >= p.From:
		count = fmt.Sprintf("Showing %s–%s of %s", Thousands(p.From), Thousands(p.To), Plural(p.Total, p.Noun))
	case p.Total > p.Count:
		count = Thousands(p.Count) + " of " + Plural(p.Total, p.Noun)
	}
	parts := append([]string{count}, p.Notes...)
	if p.Next > 0 {
		more := MorePages(p.Next)
		if p.Narrow != "" {
			more += ", or narrow with " + p.Narrow
		}
		parts = append(parts, more)
	}
	return parts
}

// ListFooter prints the footer under a page of a list, the one footer every
// paged list uses. Lists said the same thing four ways — "2 orders",
// "Showing 1–2 of 6,522 domains", "2 of 9,122 results" with --fields — and
// dropped the "of N" on the last page, which read as the total.
//
// A command calls it after its table, and also in its JSON branch: when
// --fields is printing a table, the command runs in JSON mode, and the
// footer is kept for EndFilter to print under the filtered table.
//
// TSV, with or without --fields, gets one line on stderr when the list
// stopped before its last page, and nothing otherwise: `domain list -o tsv`
// printed 251 of 6,522 domains and said nothing (#382). stdout stays rows
// only, for the script reading it.
//
// JSON and YAML say so in nextPage, but after data, where a reader that stops
// early or a --jq that drops it never sees it. A list cut short without
// --page or --limit gets a warning too (#397). With either flag the page was
// asked for, and stderr stays empty for a script walking the pages.
func (c *Config) ListFooter(p ListPage) {
	if format := c.askedFormat(); (format == FormatJSON || format == FormatYAML) && c.DefaultPage && p.Next > 0 && !c.QuietMode {
		parts := p.parts()
		if p.Brief != "" && c.filter == nil {
			parts = append(parts, "--fields "+p.Brief+" for less output")
		}
		c.Warn(strings.Join(parts, " · "))
		return
	}
	if f := c.filter; f != nil {
		if f.format == FormatTable || f.format == FormatTSV {
			f.page = &p
		}
		return
	}
	if c.Format == FormatTSV {
		c.tsvMore(&p)
		return
	}
	c.Footer(p.parts()...)
}

// askedFormat is the format the output will be in: under --fields and --jq
// the command itself runs in JSON mode, whatever was asked for.
func (c *Config) askedFormat() Format {
	if c.filter != nil {
		return c.filter.format
	}
	return c.Format
}

// tsvMore is a TSV list's footer: one line on stderr when p stopped before
// the list's last page, and nothing otherwise.
func (c *Config) tsvMore(p *ListPage) {
	if p == nil || p.Next == 0 || c.QuietMode {
		return
	}
	fmt.Fprintln(c.EWriter, c.Dim(Sanitize(strings.Join(p.parts(), " · "))))
}

// Dim returns text rendered in a muted/gray style.
func (c *Config) Dim(s string) string {
	if !c.ColorEnabled() {
		return c.unstyled(s)
	}
	return render(styleDim, s)
}

// ParseFormat validates and returns the Format value from a flag string.
func ParseFormat(s string) (Format, error) {
	switch Format(strings.ToLower(s)) {
	case FormatTable:
		return FormatTable, nil
	case FormatJSON:
		return FormatJSON, nil
	case FormatYAML:
		return FormatYAML, nil
	case FormatTSV:
		return FormatTSV, nil
	}
	return "", fmt.Errorf("unknown output format %q; choose table, json, yaml, or tsv", s)
}

// ParseColorMode validates the --color flag value.
func ParseColorMode(s string) (ColorMode, error) {
	switch ColorMode(strings.ToLower(s)) {
	case ColorAuto:
		return ColorAuto, nil
	case ColorAlways:
		return ColorAlways, nil
	case ColorNever:
		return ColorNever, nil
	}
	return "", fmt.Errorf("unknown color mode %q; choose auto, always, or never", s)
}

// Title prints a bold resource-name header above a detail view. Only emitted
// in table/interactive mode.
func (c *Config) Title(name string) {
	if c.Format != FormatTable || c.QuietMode {
		return
	}
	if c.ColorEnabled() {
		fmt.Fprintln(c.Writer, c.SandboxTag()+render(styleTitle, name))
	} else {
		fmt.Fprintln(c.Writer, c.SandboxTag()+Sanitize(name))
	}
}

// Empty prints an empty-state message to stderr when a list returns zero
// results, so an empty list leaves stdout empty. noun should be singular
// ("domain", "record"). hint is shown as a dim hint.
func (c *Config) Empty(noun, hint string) {
	if c.Format != FormatTable || c.QuietMode {
		return
	}
	fmt.Fprintln(c.EWriter, c.Dim("No "+PluralNoun(2, noun)+" found."))
	if hint != "" {
		c.Hint(hint)
	}
}

// EmptyTable is Empty for a list whose table has headers. In TSV it prints
// the header row alone (none with --no-header), so a list prints the same
// shape with or without items (#289): most lists printed nothing at all when
// empty, while `domain search` and --fields printed the header. In a table it
// is Empty, or nothing when noun is "", for a list that has said so already.
func (c *Config) EmptyTable(headers []string, noun, hint string) {
	if c.Format == FormatTSV && !c.QuietMode {
		c.writeTSV(headers, nil)
		return
	}
	if noun != "" {
		c.Empty(noun, hint)
	}
}

// WarnBox prints a bordered warning box to stderr. Use for important notices
// that warrant more visual weight than a single Warn line.
//
// In JSON and YAML modes each line is a warning, kept back as Warn keeps them.
func (c *Config) WarnBox(lines ...string) {
	if c.Format != FormatTable {
		for _, l := range lines {
			c.Warn(l)
		}
		return
	}
	body := Sanitize(strings.Join(lines, "\n"))
	if c.ColorEnabled() {
		style := lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(acAmber).
			Foreground(acAmber).
			Padding(0, 1)
		// Wrap to the terminal, as KVTable does. The `contact unverified` box
		// was 86 columns at 60 and 80, so it wrapped and its border came
		// apart (#238). Width counts the padding but not the border, and is
		// set only when needed, since lipgloss pads a narrower box out to it.
		if c.MaxWidth > 4 && lipgloss.Width(body)+4 > c.MaxWidth {
			style = style.Width(c.MaxWidth - 2)
		}
		fmt.Fprintln(c.EWriter, render(style, body))
	} else {
		// The "! " every other warning has, not "WARNING: ", which a piped
		// table printed where TSV printed "! " for the same box (#289).
		c.warnLine(strings.Join(lines, "\n  "))
	}
}

// Red returns text styled in the error/red adaptive color.
func (c *Config) Red(s string) string {
	if !c.ColorEnabled() {
		return c.unstyled(s)
	}
	return render(lipgloss.NewStyle().Foreground(acRed), s)
}

// Amber returns text styled in the warning/amber adaptive color.
func (c *Config) Amber(s string) string {
	if !c.ColorEnabled() {
		return c.unstyled(s)
	}
	return render(lipgloss.NewStyle().Foreground(acAmber), s)
}

// IsStderrTTY reports whether stderr is a terminal.
func IsStderrTTY() bool { return isStderrTTY() }
func isStdoutTTY() bool { return term.IsTerminal(int(os.Stdout.Fd())) }
func isStdinTTY() bool  { return term.IsTerminal(int(os.Stdin.Fd())) }
func isStderrTTY() bool { return term.IsTerminal(int(os.Stderr.Fd())) }
