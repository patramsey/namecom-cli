package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) {
	t.Helper()
	isolateHome(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NAMECOM_CONFIG", path)
}

// A limit that cannot be read as written must stop the command. Decoded into
// a bool or a float, an empty value is "no limit".
func TestLoad_RefusesUnreadableLimits(t *testing.T) {
	const head = "default: w\nprofiles:\n  w:\n    username: u\n    token: t\n"
	for _, tc := range []struct{ body, want string }{
		{"    max_price: -5\n", "max_price"},
		{"    max_price: 0\n", "max_price"},
		{"    max_price: .nan\n", "max_price"},
		{"    max_price: .inf\n", "max_price"},
		{"    max_price: fifty\n", "fifty"},
		{"    max_price: $50\n", "$50"},
		{"    max_price: \"50\"\n", "max_price"},
		{"    max_price:\n", "max_price"},
		{"    max_price: [50]\n", "max_price"},
		{"    read_only:\n", "read_only"},
		{"    read_only: maybe\n", "maybe"},
		{"    read_only: 1\n", "read_only"},
		{"    readonly: true\n", `did you mean "read_only"`},
		{"    read-only: true\n", `did you mean "read_only"`},
		{"    maxPrice: 50\n", `did you mean "max_price"`},
		{"read_only: true\n", "belongs in a profile"},
		// A profile that is not in use is checked too.
		{"  other:\n    username: x\n    max_price: -1\n", `"other"`},
	} {
		t.Run(strings.TrimSpace(tc.body), func(t *testing.T) {
			writeConfig(t, head+tc.body)
			_, err := Load()
			if _, ok := errors.AsType[*FileError](err); !ok {
				t.Fatalf("Load = %v, want a *FileError", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestLoad_ReadsLimits(t *testing.T) {
	for _, tc := range []struct {
		body     string
		readOnly bool
		maxPrice float64
	}{
		{"    read_only: true\n    max_price: 50\n", true, 50},
		{"    read_only: yes\n    max_price: 19.99\n", true, 19.99},
		{"    read_only: false\n", false, 0},
		{"", false, 0},
	} {
		writeConfig(t, "profiles:\n  w:\n    username: u\n    token: t\n"+tc.body)
		f, err := Load()
		if err != nil {
			t.Fatalf("%q: %v", tc.body, err)
		}
		if p := f.Profiles["w"]; p.ReadOnly != tc.readOnly || p.MaxPrice != tc.maxPrice {
			t.Errorf("%q: got %v, %v", tc.body, p.ReadOnly, p.MaxPrice)
		}
	}

	// Through a YAML merge key, as a base several profiles share.
	const base = "profiles:\n  base: &b\n    username: u\n    max_price: %s\n    read_only: true\n  w:\n    <<: *b\n    token: t\n"
	writeConfig(t, strings.Replace(base, "%s", "5", 1))
	f, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if p := f.Profiles["w"]; !p.ReadOnly || p.MaxPrice != 5 {
		t.Errorf("merged profile lost its limits: %+v", p)
	}
	TakeWarnings()
}

// The variable adds read-only and never removes it, and the profile's limits
// hold when flags or variables supply both halves of the credentials.
func TestResolve_Limits(t *testing.T) {
	limited := &File{Default: "w", Profiles: map[string]Profile{
		"w":    {Username: "u", Token: "t", ReadOnly: true, MaxPrice: 50},
		"free": {Username: "u", Token: "t"},
	}}
	for _, tc := range []struct {
		name     string
		f        *File
		ov       Overrides
		env      map[string]string
		readOnly string // its source, or "" for off
		maxPrice float64
	}{
		{"profile", limited, Overrides{}, nil, "profile w", 50},
		{"env false does not turn it off", limited, Overrides{}, map[string]string{ReadOnlyEnv: "false"}, "profile w", 50},
		{"env turns it on", limited, Overrides{Profile: "free"}, map[string]string{ReadOnlyEnv: "yes"}, "env NAMECOM_READ_ONLY", 0},
		{"env, no profile at all", nil, Overrides{Username: "x", Token: "y"}, map[string]string{ReadOnlyEnv: "1"}, "env NAMECOM_READ_ONLY", 0},
		{"credentials from flags", limited, Overrides{Username: "x", Token: "y"}, nil, "profile w", 50},
		{"credentials from the environment", limited, Overrides{}, map[string]string{"NAMECOM_USERNAME": "x", "NAMECOM_TOKEN": "y"}, "profile w", 50},
		{"another profile has its own", limited, Overrides{Profile: "free"}, nil, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			creds, err := Resolve(tc.f, tc.ov)
			if err != nil {
				t.Fatal(err)
			}
			l := creds.Limits
			if l.ReadOnly != (tc.readOnly != "") || l.ReadOnlySource != tc.readOnly || l.MaxPrice != tc.maxPrice {
				t.Errorf("limits = %+v", l)
			}
		})
	}

	clearEnv(t)
	t.Setenv(ReadOnlyEnv, "garbage")
	_, err := Resolve(limited, Overrides{})
	if e, ok := errors.AsType[*EnvError](err); !ok || e.Name != ReadOnlyEnv {
		t.Errorf("NAMECOM_READ_ONLY=garbage: got %v, want an *EnvError", err)
	}
}
