package cmd

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

// readCommands are the commands that change nothing. A command is either here
// or marked with cmdutil.MarkWrite, so a new one has to be classified: the
// profile's read_only and `namecom commands` both rely on the mark (#398).
var readCommands = []string{
	"auth status", "commands", "completion bash", "completion fish", "completion powershell", "completion zsh",
	"config list-profiles", "config show", "contact unverified", "dns check", "dns export", "dns history", "dns list", "dnssec get", "dnssec list",
	"domain auth-code", "domain check", "domain claims", "domain contacts get", "domain get", "domain list",
	"domain pricing", "domain requirements", "domain search", "domain tld-pricing", "email get", "email list", "open",
	"order get", "order list", "status", "transfer eligibility", "transfer get", "transfer list", "url get", "url list",
	"vanity-ns get", "vanity-ns list", "version",
}

// eachCommand calls f for every command that runs something.
func eachCommand(f func(path string, c *cobra.Command)) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			if !sub.IsAvailableCommand() {
				continue
			}
			if sub.HasAvailableSubCommands() {
				walk(sub)
				continue
			}
			f(commandPath(sub), sub)
		}
	}
	walk(rootCmd)
}

func TestEveryCommandIsClassified(t *testing.T) {
	eachCommand(func(path string, c *cobra.Command) {
		write, read := cmdutil.Kind(c) == cmdutil.KindWrite, slices.Contains(readCommands, path)
		switch {
		case write && read:
			t.Errorf("%s is marked with cmdutil.MarkWrite and listed in readCommands", path)
		case !write && !read:
			t.Errorf("%s: mark it with cmdutil.MarkWrite if it can change anything, or add it to readCommands", path)
		case write && c.Annotations[cmdutil.ConfirmsAnnotation] == "":
			t.Errorf("%s is a write: say whether it can ask first, with cmdutil.MarkConfirms or MarkNeverConfirms", path)
		case read && (cmdutil.Confirms(c) || cmdutil.CostsMoney(c)):
			t.Errorf("%s is a read, but marked as confirming or costing money", path)
		}
	})
}

// TestConfirms_MatchesBehaviour runs every write without --yes where nobody
// can answer. One that needs it must be marked as confirming.
func TestConfirms_MatchesBehaviour(t *testing.T) {
	for name, inv := range writeInvocations(t) {
		t.Run(name, func(t *testing.T) {
			_, stderr, code, _ := runLimitedAfter(t, "", inv.routes, inv.first, inv.args...)
			asked := code == 2 && strings.Contains(stderr, output.ErrorTypeConfirmationRequired)
			if asked && !cmdutil.Confirms(mustFind(t, inv.args)) {
				t.Errorf("it needs --yes but is not marked with cmdutil.MarkConfirms:\n%s", stderr)
			}
		})
	}
}

// TestConfirms_MatchesDocs: docs/scripting.md's list of the writes that ask, which
// covers the ones that only sometimes do, names the commands marked so.
func TestConfirms_MatchesDocs(t *testing.T) {
	raw, err := os.ReadFile("../docs/scripting.md")
	if err != nil {
		t.Fatal(err)
	}
	_, list, ok := strings.Cut(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n## Confirmations\n")
	list, _, ok2 := strings.Cut(list, "In a script or a pipe")
	if !ok || !ok2 {
		t.Fatal("docs/scripting.md's Confirmations section moved")
	}
	documented := map[string]bool{}
	for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(list, -1) {
		c, _, err := rootCmd.Find(strings.Fields(strings.TrimPrefix(m[1], "namecom ")))
		if err == nil && c != rootCmd {
			documented[commandPath(c)] = true
		}
	}
	eachCommand(func(path string, c *cobra.Command) {
		if cmdutil.Confirms(c) != documented[path] {
			t.Errorf("%s: marked as confirming: %v; in docs/scripting.md's Confirmations list: %v", path, cmdutil.Confirms(c), documented[path])
		}
	})
}

func TestCommands(t *testing.T) {
	// No config, no credentials, and a base URL nothing answers.
	t.Setenv("NAMECOM_BASE_URL", "")
	list := func(args ...string) []commandInfo {
		t.Helper()
		withConfig(t, "")
		resetFlags(t, []string{"commands"})
		stdout, stderr, code := runContract(t, append([]string{"--base-url", "http://127.0.0.1:1", "commands", "-o", "json"}, args...)...)
		if code != 0 || stderr != "" {
			t.Fatalf("commands %v: exit %d\n%s", args, code, stderr)
		}
		decodeDoc(t, "commands", stdout)
		var doc struct{ Data []commandInfo }
		if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Data
	}

	var paths, want []string
	for _, c := range list() {
		paths = append(paths, c.Path)
		if c.Flags == nil || c.Aliases == nil {
			t.Errorf("%s: flags or aliases is null, which a jq .flags[] cannot iterate", c.Path)
		}
		for _, f := range c.Flags {
			if f.Name == "output" || f.Name == "yes" || f.Name == "help" {
				t.Errorf("%s lists the global --%s", c.Path, f.Name)
			}
			if !slices.Contains([]string{"string", "strings", "int", "ints", "float", "bool", "duration"}, f.Type) {
				t.Errorf("%s --%s has type %q, which the help does not list", c.Path, f.Name, f.Type)
			}
		}
	}
	eachCommand(func(path string, _ *cobra.Command) { want = append(want, path) })
	if !slices.Equal(paths, want) {
		t.Errorf("commands lists %v\nwant %v", paths, want)
	}

	got := list("dns", "create")
	if len(got) != 1 || got[0].Path != "dns create" || got[0].Args != "<domain>" || !got[0].Writes || got[0].Confirms ||
		!slices.Contains(got[0].Aliases, "add") {
		t.Fatalf("commands dns create = %+v", got)
	}
	for _, f := range got[0].Flags {
		switch f.Name {
		case "ttl":
			if f.Type != "int" || f.Default != 300.0 || f.Required {
				t.Errorf("--ttl = %+v", f)
			}
		case "answer":
			if f.Type != "string" || f.Default != nil || !f.Required {
				t.Errorf("--answer = %+v", f)
			}
		}
	}
	// Aliases work, as they do when running the command.
	if got := list("dns", "add"); len(got) != 1 || got[0].Path != "dns create" {
		t.Errorf("commands dns add = %+v", got)
	}
	for path, buys := range map[string]bool{"domain renew": true, "domain lock": false} {
		if got := list(strings.Fields(path)...); !got[0].Confirms || got[0].CostsMoney != buys {
			t.Errorf("%s = %+v", path, got[0])
		}
	}
}

func TestCommands_FormatsAndErrors(t *testing.T) {
	run := func(args ...string) (string, string, int) {
		t.Helper()
		withConfig(t, "")
		resetFlags(t, []string{"commands"})
		return runContract(t, append([]string{"commands"}, args...)...)
	}
	if stdout, _, code := run("dns", "-q"); code != 0 || !strings.HasPrefix(stdout, "dns check\ndns create\ndns delete\n") {
		t.Errorf("-q: exit %d\n%s", code, stdout)
	}
	if stdout, _, code := run("dns", "create", "-o", "tsv"); code != 0 ||
		stdout != "COMMAND\tARGS\tWRITES\tCONFIRMS\tCOSTS MONEY\tDESCRIPTION\ndns create\t<domain>\tyes\tno\tno\tCreate a DNS record\n" {
		t.Errorf("-o tsv: exit %d\n%s", code, stdout)
	}
	if stdout, _, code := run("dns", "create", "-o", "yaml"); code != 0 || !strings.Contains(stdout, "path: dns create") {
		t.Errorf("-o yaml: exit %d\n%s", code, stdout)
	}
	if stdout, _, code := run("transfer", "--fields", "path,writes", "-o", "tsv", "--no-header"); code != 0 || !strings.Contains(stdout, "transfer cancel\ttrue\n") {
		t.Errorf("--fields: exit %d\n%s", code, stdout)
	}
	for args, hint := range map[string]string{
		"dmain":            "namecom commands domain",
		"dns creat":        "namecom commands dns create",
		"dns create extra": "--help",
		"environment":      "--help", // a topic, not a command
	} {
		if _, stderr, code := run(strings.Fields(args)...); code != 2 || !strings.Contains(stderr, hint) {
			t.Errorf("commands %s: exit %d, want 2 and %q\n%s", args, code, hint, stderr)
		}
	}
	if got := runComplete(t, "commands", "dns", "sy"); len(got) != 1 || !strings.HasPrefix(got[0], "sync") {
		t.Errorf("completion of 'commands dns sy' = %q", got)
	}
}
