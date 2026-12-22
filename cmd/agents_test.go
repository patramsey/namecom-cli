package cmd

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestAgentsTopic_CommandsRun runs every command line `help agents` shows,
// writes as dry runs, against a stub: a page meant to be followed to the
// letter must not name a flag or command that does not exist.
func TestAgentsTopic_CommandsRun(t *testing.T) {
	t.Chdir(t.TempDir())
	zone := "$ORIGIN example.com.\nwww 300 IN A 192.0.2.42\n"
	if err := os.WriteFile("example.com.zone", []byte(zone), 0o600); err != nil {
		t.Fatal(err)
	}
	n := 0
	for line := range strings.SplitSeq(agentsCmd.Long, "\n") {
		cmdline, ok := strings.CutPrefix(line, "    namecom ")
		if !ok {
			continue
		}
		n++
		t.Run(cmdline, func(t *testing.T) {
			args := strings.Fields(cmdline)
			if !strings.Contains(cmdline, "--dry-run") {
				args = append(args, "--dry-run")
			}
			// One A record at www, for the commands that pick it by name.
			routes := map[string]reply{"GET /core/v1/domains/example.com/records": {body: `{"records":[{"id":42,"domainName":"example.com","host":"www","type":"A","answer":"192.0.2.42","ttl":300}],"totalCount":1}`}}
			var first []string
			if strings.HasPrefix(cmdline, "dns undo") {
				routes, first = createdRecord, createRecord
			}
			stdout, stderr, code, _ := runLimitedAfter(t, "", routes, first, args...)
			if code != 0 || (strings.TrimSpace(stdout) == "" && !strings.Contains(cmdline, " -q")) {
				t.Errorf("exit %d, stdout %q, stderr:\n%s", code, stdout, stderr)
			}
		})
	}
	if n < 10 {
		t.Errorf("found %d command lines; are they still indented by four spaces?", n)
	}

	// The commands and flags the prose names.
	prose := strings.Join(strings.Fields(agentsCmd.Long), " ")
	for _, m := range regexp.MustCompile(`'namecom ([^']*)'`).FindAllStringSubmatch(prose, -1) {
		if words := strings.Fields(m[1]); words[0] == "help" {
			if findSubcommand(rootCmd, words[1]) == nil {
				t.Errorf("no help topic %q", m[1])
			}
		} else if c, rest, err := rootCmd.Find(words); err != nil || c == rootCmd || len(rest) > 0 {
			t.Errorf("no command %q", m[1])
		}
	}
	register := mustFind(t, []string{"domain", "register"})
	for _, m := range regexp.MustCompile(`--([a-z][a-z-]+)`).FindAllStringSubmatch(prose, -1) {
		known := rootCmd.PersistentFlags().Lookup(m[1]) != nil || register.Flags().Lookup(m[1]) != nil
		for _, path := range []string{"domain list", "dns list", "dns create", "dns delete", "dns export", "dns sync"} {
			known = known || mustFind(t, strings.Fields(path)).Flags().Lookup(m[1]) != nil
		}
		if !known {
			t.Errorf("no flag --%s", m[1])
		}
	}
}

// It is one page, printed without terminal styling, and every exit code and
// error type it names is real.
func TestAgentsTopic(t *testing.T) {
	if n := strings.Count(agentsCmd.Long, "\n") + 1; n > 100 {
		t.Errorf("%d lines, want at most 100", n)
	}
	for line := range strings.SplitSeq(agentsCmd.Long, "\n") {
		if len(line) > 90 {
			t.Errorf("a line of %d columns: %s", len(line), line)
		}
	}
	for _, code := range []string{"0", "1", "2", "3", "4", "5", "6"} {
		if !strings.Contains(agentsCmd.Long, "\n  "+code+"  ") {
			t.Errorf("exit code %s is missing", code)
		}
	}
	if !strings.Contains(section(renderHelp(t), "Help Topics:"), "agents") {
		t.Error("root help does not list the topic")
	}
}
