package config

import (
	"fmt"
	"math"
	"strings"

	"gopkg.in/yaml.v3"
)

// ReadOnlyEnv is the environment variable that turns read-only on.
const ReadOnlyEnv = "NAMECOM_READ_ONLY"

// Limits are what the API client refuses to do, whatever the command line
// says (#398): a profile's read_only and max_price, and NAMECOM_READ_ONLY.
//
// They stop accidents, an agent's included. They are not a security boundary:
// whoever can read the token can call the API without this CLI.
type Limits struct {
	// ReadOnly refuses every request that would change something.
	ReadOnly bool
	// ReadOnlySource is "profile <name>" or "env NAMECOM_READ_ONLY".
	ReadOnlySource string
	// MaxPrice is the most one purchase may be quoted at, in USD, or 0 for no
	// limit. A profile's max_price of 0 is refused when the file is read, so 0
	// never means "a limit of nothing".
	MaxPrice float64
	// MaxPriceSource is "profile <name>".
	MaxPriceSource string
}

// String describes the limits in a few words, "read-only, purchases up to
// $50.00", and is "" when there are none.
func (l Limits) String() string {
	var parts []string
	if l.ReadOnly {
		parts = append(parts, "read-only")
	}
	if l.MaxPrice > 0 {
		parts = append(parts, fmt.Sprintf("purchases up to $%.2f", l.MaxPrice))
	}
	return strings.Join(parts, ", ")
}

// Limits are the profile's own, without NAMECOM_READ_ONLY. name is the
// profile's, for their source.
func (p Profile) Limits(name string) Limits {
	l := Limits{ReadOnly: p.ReadOnly, MaxPrice: p.MaxPrice}
	if l.ReadOnly {
		l.ReadOnlySource = "profile " + name
	}
	if l.MaxPrice > 0 {
		l.MaxPriceSource = "profile " + name
	}
	return l
}

// resolveLimits is the limits of the selected profile, plus NAMECOM_READ_ONLY.
//
// The profile's apply wherever the username and token came from. Skipping
// them when flags or variables supply both would let an exported
// NAMECOM_TOKEN switch off the profile's read_only without a word. And the
// variable only ever adds: false leaves a profile's read_only on.
func resolveLimits(p Profile, name string) (Limits, error) {
	l := p.Limits(name)
	v, _, err := EnvBool(ReadOnlyEnv)
	if err != nil {
		return Limits{}, err
	}
	if v && !l.ReadOnly {
		l.ReadOnly, l.ReadOnlySource = true, "env "+ReadOnlyEnv
	}
	return l, nil
}

// validMaxPrice reports whether v can be a max_price: a finite amount above 0.
func validMaxPrice(v float64) bool {
	return v > 0 && !math.IsInf(v, 0) && !math.IsNaN(v)
}

// limitKeys are the profile keys that set a limit.
var limitKeys = []string{"read_only", "max_price"}

// limitKey is the limit key that key is, or is most likely a misspelling of,
// or "" when it is neither.
func limitKey(key string) string { return closest(key, limitKeys) }

// checkLimits refuses a config file whose limits cannot be read as written.
// Every other mistake in the file leaves a command without something it needs;
// here it would leave it without its limit, and nobody would notice. So an
// empty or malformed value, a misspelt key and one outside a profile are
// errors, where another unknown key is a warning.
func checkLimits(path string, data []byte) error {
	bad := func(format string, args ...any) error {
		return &FileError{Op: "read", Path: path, Problem: fmt.Sprintf(format, args...),
			Fix: "fix the file by hand; namecom does not run with a limit it cannot read"}
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil // Load's own decode reports it
	}
	root := doc.Content[0]
	for i := 0; i+1 < len(root.Content); i += 2 {
		if key := limitKey(root.Content[i].Value); key != "" {
			return bad("%q is at the top level; %s belongs in a profile", root.Content[i].Value, key)
		}
	}

	// Decoded to nodes so that an empty value is seen: a bool or float field
	// takes it as its zero, no limit.
	var f struct {
		Profiles map[string]map[string]yaml.Node `yaml:"profiles"`
	}
	if err := root.Decode(&f); err != nil {
		return nil // likewise
	}
	for name, prof := range f.Profiles {
		for key, val := range prof {
			node := &val
			if node.Kind == yaml.AliasNode {
				node = node.Alias
			}
			switch want := limitKey(key); {
			case want == "":
			case want != key:
				return bad("profile %q has a key %q; did you mean %q?", name, key, want)
			case key == "read_only":
				var b bool
				if node.ShortTag() == "!!null" || node.Decode(&b) != nil {
					return bad("read_only in profile %q must be true or false, not %q", name, node.Value)
				}
			default:
				var v float64
				tag := node.ShortTag()
				if (tag != "!!int" && tag != "!!float") || node.Decode(&v) != nil || !validMaxPrice(v) {
					return bad("max_price in profile %q must be an amount in USD above 0, such as 50, not %q", name, node.Value)
				}
			}
		}
	}
	return nil
}
