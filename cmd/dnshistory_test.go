package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/patramsey/namecom-cli/internal/journal"
)

// TestDNSHistory covers every output format of `dns history`, which sends no
// request and needs no token: its profile's token_cmd must not run.
func TestDNSHistory(t *testing.T) {
	t.Setenv(journal.EnvDir, t.TempDir())
	withConfig(t, loneProfile)
	srv, requests := apiStub(t, nil)
	sent := 0
	history := func(args ...string) string {
		t.Helper()
		args = append([]string{"dns", "history", "example.com"}, args...)
		resetFlags(t, args)
		stdout, stderr, code := runContract(t, append([]string{"--base-url", srv.URL}, args...)...)
		if code != 0 {
			t.Fatalf("namecom %v: exit %d: %s", args, code, stderr)
		}
		if n := len(requests()); n != sent {
			t.Errorf("namecom %v sent %q", args, requests()[sent:])
		}
		return stdout
	}

	if got := history("-o", "json", "--jq", ".data"); got != "[]\n" {
		t.Errorf("an empty history's data = %q, want []", got)
	}
	if got := history("-o", "tsv"); got != "TIME\tCOMMAND\tSTATUS\tCHANGES\n" {
		t.Errorf("an empty history's TSV = %q", got)
	}

	runFirst(t, srv.URL, createRecord, requests)
	sent = runFirst(t, srv.URL, []string{"dns", "update", "example.com", "42", "--ttl", "600"}, requests)

	// The same account, whose token now comes from a helper that fails.
	config := os.Getenv("NAMECOM_CONFIG")
	if err := os.WriteFile(config, []byte("profiles:\n  work:\n    username: workuser\n    token_cmd: exit 1\n"), 0o600); err != nil { //nolint:gosec // the test's own NAMECOM_CONFIG
		t.Fatal(err)
	}

	doc := decodeDoc(t, "dns history", history("-o", "json"))
	data := doc["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("listed %d changes, want 2", len(data))
	}
	first := data[0].(map[string]any)
	if first["command"] != "dns update" || first["status"] != "applied" || first["account"] != "workuser" || first["profile"] != "work" {
		t.Errorf("the newest change is %v", first)
	}
	if got := history("-o", "table"); !strings.Contains(got, "create A www → 192.0.2.44 (TTL 300) [id 44]") {
		t.Errorf("table:\n%s", got)
	}
	if got := history("-o", "tsv"); strings.Count(got, "\n") != 3 || !strings.Contains(got, "\tdns create\tapplied\t") {
		t.Errorf("TSV:\n%s", got)
	}
	if got := history("-o", "yaml"); !strings.HasPrefix(got, "data:\n") {
		t.Errorf("YAML:\n%s", got)
	}
	if got := history("-q"); got != first["id"].(string)+"\n"+data[1].(map[string]any)["id"].(string)+"\n" {
		t.Errorf("-q:\n%s", got)
	}
	if got := history("--fields", "command,status", "-o", "tsv"); !strings.HasPrefix(got, "command\tstatus\ndns update\tapplied\n") {
		t.Errorf("--fields:\n%s", got)
	}
}

// TestJournal_HoldsNoCredentials: neither the token nor anything in a base
// URL's user info or query reaches the state directory, and the sandbox and
// production are kept apart.
func TestJournal_HoldsNoCredentials(t *testing.T) {
	state := t.TempDir()
	t.Setenv(journal.EnvDir, state)
	withConfig(t, loneProfile)
	srv, requests := apiStub(t, nil)
	runFirst(t, strings.Replace(srv.URL, "http://", "http://u:hunter2@", 1), append([]string{"--token", "s3cret-token"}, createRecord...), requests)

	files := 0
	err := filepath.WalkDir(state, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		b, err := os.ReadFile(path) //nolint:gosec // the test's own state directory
		if err != nil {
			return err
		}
		if !json.Valid(b) {
			t.Errorf("%s is not JSON", path)
		}
		for _, secret := range []string{"hunter2", "s3cret-token", "wtok"} {
			if strings.Contains(string(b)+path, secret) {
				t.Errorf("%s holds %q", path, secret)
			}
		}
		return nil
	})
	if err != nil || files != 1 {
		t.Errorf("%d files, %v; want 1", files, err)
	}
}
