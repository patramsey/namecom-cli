// Package config loads name.com CLI credentials from a profile-based config
// file and resolves them against environment variables and command-line flags.
//
// Resolution precedence (highest first):
//
//  1. Explicit flags (--username, --token, --sandbox, --base-url)
//  2. Environment variables (NAMECOM_USERNAME, NAMECOM_TOKEN, NAMECOM_SANDBOX,
//     NAMECOM_BASE_URL)
//  3. The active profile selected by --profile or NAMECOM_PROFILE
//  4. The default profile recorded in the config file
//
// Resolution is implemented by hand rather than via Viper's AutomaticEnv to
// avoid surprising precedence with nested profile keys.
package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Profile is a single named set of credentials in the config file.
type Profile struct {
	Username string `yaml:"username"`
	Token    string `yaml:"token,omitempty"`
	// TokenCmd, when set and no token is otherwise available, is executed via
	// the shell and its trimmed stdout is used as the token. This keeps the
	// secret out of the config file (e.g. `op read op://vault/namecom/token`).
	TokenCmd string `yaml:"token_cmd,omitempty"`
	Sandbox  bool   `yaml:"sandbox,omitempty"`
	// ReadOnly and MaxPrice are the profile's limits; see Limits. No flag or
	// variable loosens them.
	ReadOnly bool    `yaml:"read_only,omitempty"`
	MaxPrice float64 `yaml:"max_price,omitempty"`
}

// File is the on-disk config structure.
type File struct {
	Default  string             `yaml:"default"`
	Profiles map[string]Profile `yaml:"profiles"`
	// Icons selects the status-icon style for the interactive `browse` TUI:
	// "nerd" for Nerd Font glyphs, "ascii" (or empty) for the universal
	// fallback. Nothing in this CLI reads it, and there is no longer an
	// environment variable or flag for it; the key is kept so the file
	// round-trips.
	Icons string `yaml:"icons,omitempty"`
}

// Overrides carries values supplied by global CLI flags. Zero values mean
// "not set" except for Sandbox, whose presence is tracked by SandboxSet
// because false is a meaningful explicit value.
type Overrides struct {
	Profile    string
	Username   string
	Token      string
	Sandbox    bool
	SandboxSet bool
	// BaseURL is --base-url; NAMECOM_BASE_URL applies when it is empty.
	BaseURL string
}

// Credentials is the fully resolved result handed to the API client.
type Credentials struct {
	Username string
	Token    string
	Sandbox  bool
	// Profile is the name of the profile that was selected, for diagnostics.
	Profile string
	// BaseURL is the API base URL from --base-url or NAMECOM_BASE_URL, or ""
	// for the default endpoint Sandbox selects. It is not validated here.
	BaseURL string
	// Limits are what the API client refuses to do with these credentials.
	Limits Limits
	// Sources says where each value came from.
	Sources Sources
}

// Sources records where each resolved value came from, in the words config
// show and auth status print: "flag --username", "env NAMECOM_USERNAME",
// "profile work", "token_cmd". A value nothing supplied has no source ("").
//
// Without it, a CI run whose credentials came from the environment could not
// tell which variable was wrong, and the hints sent it to `auth login` (#246).
type Sources struct {
	// Profile is "flag --profile", "env NAMECOM_PROFILE", "config default"
	// (the file's `default:` key) or "implied default" (see impliedDefault).
	Profile  string
	Username string
	// Token is where the token comes from. Identity reports it without
	// running token_cmd, so it can say "token_cmd" without unlocking a vault.
	Token string
	// Sandbox is where the sandbox setting came from; "default" when nothing
	// set it and production applies.
	Sandbox string
	// BaseURL is "flag --base-url" or "env NAMECOM_BASE_URL", or "" when the
	// endpoint is the default for the sandbox setting.
	BaseURL string
}

// Endpoint is where the endpoint came from: the base URL override, or else
// whatever decided the sandbox setting.
func (s Sources) Endpoint() string {
	if s.BaseURL != "" {
		return s.BaseURL
	}
	return s.Sandbox
}

// Source values shared by more than one field.
const (
	SourceTokenCmd = "token_cmd"
	sourceDefault  = "default"
)

// SourceName is the flag or variable a source names — "--token" for "flag
// --token", "NAMECOM_TOKEN" for "env NAMECOM_TOKEN" — for messages that tell
// the user what to change. Other sources are returned as they are.
func SourceName(source string) string {
	if name, ok := strings.CutPrefix(source, "flag "); ok {
		return name
	}
	if name, ok := strings.CutPrefix(source, "env "); ok {
		return name
	}
	return source
}

// BaseURLOverride returns the base URL from --base-url, else NAMECOM_BASE_URL,
// with its source; both empty when neither is set. The flag wins, as every
// flag beats its variable.
func BaseURLOverride(ov Overrides) (raw, source string) {
	if ov.BaseURL != "" {
		return ov.BaseURL, "flag --base-url"
	}
	if v := os.Getenv("NAMECOM_BASE_URL"); v != "" {
		return v, "env NAMECOM_BASE_URL"
	}
	return "", ""
}

// ErrNoCredentials is returned when no username/token can be resolved from any
// source. Callers in TTY mode may offer to run `namecom auth login`.
var ErrNoCredentials = errors.New("no credentials configured")

// Path returns the config file path, honoring NAMECOM_CONFIG, then the
// platform user config directory. That directory is NOT ~/.config everywhere:
// os.UserConfigDir gives ~/Library/Application Support on darwin,
// $XDG_CONFIG_HOME (or ~/.config) on unix, and %AppData% on windows. Saying
// "XDG" here previously read as a promise of ~/.config on every platform,
// which sent people looking for their credentials in a directory macOS never
// uses. The returned path is where new config is written; see resolveReadPath
// for the read-time legacy fallback.
func Path() (string, error) {
	if p := os.Getenv("NAMECOM_CONFIG"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir() // respects XDG_CONFIG_HOME on Unix
	if err != nil {
		return "", fmt.Errorf("locating config dir: %w", err)
	}
	return filepath.Join(dir, "namecom", "config.yaml"), nil
}

// legacyPath is the pre-XDG location, read as a fallback for existing users.
func legacyPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".namecom", "config.yaml"), nil
}

// resolveReadPath returns the path to read config from: the primary path if it
// exists, otherwise the legacy path if that exists, otherwise the primary path
// (so the "not found" path is the canonical one).
func resolveReadPath() (string, error) {
	primary, err := Path()
	if err != nil {
		return "", err
	}
	// An explicit NAMECOM_CONFIG is absolute: never fall back to the legacy
	// location. That variable exists to isolate a run (CI, tests, a scratch
	// profile), and falling back on a missing file silently pointed those runs
	// at the user's real — possibly production — credentials.
	if os.Getenv("NAMECOM_CONFIG") != "" {
		return primary, nil
	}
	if _, err := os.Stat(primary); err == nil {
		return primary, nil
	}
	if legacy, lerr := legacyPath(); lerr == nil {
		if _, serr := os.Stat(legacy); serr == nil {
			return legacy, nil
		}
	}
	return primary, nil
}

// ActivePath returns the config file this process will actually read from and
// write to.
//
// Path() reports the canonical (XDG) location, which is where NEW config is
// created — but Load and Save both go through resolveReadPath, which prefers an
// existing legacy ~/.namecom/config.yaml. Reporting Path() to the user in that
// situation names a file the CLI is not using, so anyone following the message
// looks in the wrong place.
func ActivePath() (string, error) {
	return resolveReadPath()
}

// Load reads and parses the config file. A missing file is not an error: it
// returns an empty File so credentials can still come from flags or env.
//
// A file another user could have written is refused (*UnsafeFileError), since
// its token_cmd would run as this user; see checkReadable. One others can only
// read raises a warning, collected for TakeWarnings.
func Load() (*File, error) {
	path, err := resolveReadPath()
	if err != nil {
		return nil, err
	}
	// Stat before opening: a named pipe at the path blocks os.Open (#363).
	pre, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return &File{Profiles: map[string]Profile{}}, nil
	}
	if err != nil {
		return nil, readError(path, err)
	}
	if err := checkReadType(path, pre); err != nil {
		return nil, err
	}
	fh, err := os.Open(path) //nolint:gosec // G304: path is this tool's own config location (XDG, legacy, or NAMECOM_CONFIG), never an API response
	if errors.Is(err, os.ErrNotExist) {
		return &File{Profiles: map[string]Profile{}}, nil
	}
	if err != nil {
		return nil, readError(path, err)
	}
	defer func() { _ = fh.Close() }()
	info, err := fh.Stat()
	if err != nil {
		return nil, readError(path, err)
	}
	// The file opened may not be the one stat'd, if the path was swapped in
	// between; what is read is checked again.
	if err := checkReadType(path, info); err != nil {
		return nil, err
	}
	if err := checkReadable(path, info); err != nil {
		return nil, err
	}
	// Readable by others: it may hold a plaintext token. Warn, whatever
	// stderr is — the CLI prints it through its output config, so JSON mode
	// gets it in the warnings array rather than as a stray line. Save
	// repairs the mode on the next write.
	if info.Mode().IsRegular() && exposedMode(runtime.GOOS, info.Mode()) {
		addWarning(exposedWarning(path, info.Mode()))
	}
	data, err := io.ReadAll(fh)
	if err != nil {
		return nil, readError(path, err)
	}
	if err := checkLimits(path, data); err != nil {
		return nil, err
	}
	var f File
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, &FileError{Op: "read", Path: path, Problem: "it is not valid YAML: " + err.Error(), Err: err,
			Fix: "fix the file by hand, or move it aside and run 'namecom auth login'"}
	}
	warnUnknownKeys(path, data)
	if f.Profiles == nil {
		f.Profiles = map[string]Profile{}
	}
	return &f, nil
}

// Save writes the config file with 0600 permissions, creating the parent
// directory as needed.
//
// It writes back to the same file Load reads. Writing unconditionally to the
// XDG path while Load honored the legacy fallback forked the config in two:
// `auth logout` removed a profile, wrote an empty file to the XDG path, and
// reported success while the credential stayed readable in the legacy file —
// now invisible, because the new empty file shadowed it.
//
// The new contents go to a temporary file in the same directory, created
// 0600, synced, and renamed over the config. Writing the file in place
// truncated it first, so a crash or a full disk lost every profile; it wrote
// the token into an existing file before tightening its mode; and it followed
// a symbolic link at the path. A symlink, or a file owned by someone else, is
// refused (see checkWritable). os.Rename replaces an existing file on Windows
// too: it uses MoveFileEx with MOVEFILE_REPLACE_EXISTING.
func Save(f *File) error {
	path, err := resolveReadPath()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return &FileError{Op: "write", Path: path, Problem: "cannot create its directory: " + rootCause(err), Err: err,
			Fix: "create " + dir + " yourself, or point NAMECOM_CONFIG at a file in a directory you can write"}
	}
	existing, err := checkWritable(path)
	if err != nil {
		return err
	}
	data, err := encodeConfig(path, f)
	if err != nil {
		return err
	}
	// CreateTemp opens with O_EXCL and mode 0600: nobody else can have the
	// file open, and the token is never in a file others can read.
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if errors.Is(err, fs.ErrPermission) {
		// The directory is read-only, which worked before saves became
		// atomic (#342): a config kept in a locked-down directory, the file
		// itself left writable. Fall back to writing that file in place —
		// only when it exists and checkWritable accepted it (a regular file
		// this user owns, not a symbolic link), and through writeInPlace,
		// which checks the opened file is that file and makes it 0600 before
		// the token goes in. The cost is the atomicity: a crash mid-write
		// can leave the file truncated, which is why this is not the
		// default (#363).
		if existing != nil {
			if ierr := writeInPlace(path, data, existing); ierr == nil {
				forgetExposedWarning(path)
				return nil
			}
		}
		return dirNotWritable(path, err)
	}
	if err != nil {
		return writeError(path, err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return writeError(path, err)
	}
	if err := tmp.Sync(); err != nil {
		return writeError(path, err)
	}
	if err := tmp.Close(); err != nil {
		return writeError(path, err)
	}
	if err := renameFile(tmpName, path); err != nil {
		return renameError(runtime.GOOS, path, err)
	}
	committed = true
	// The rename is done; a failure to flush the directory entry leaves the
	// new file in place and is not worth failing a login over.
	_ = syncDir(dir)
	forgetExposedWarning(path)
	return nil
}

// renameFile is os.Rename, replaceable in tests to make the replace fail as
// it does on Windows when another program holds the file.
var renameFile = os.Rename

// writeInPlace overwrites the existing config at path with data, for a
// directory Save cannot create a file in. want is the file checkWritable
// accepted. Every check the atomic save relies on is kept: the file is
// opened without following a symbolic link, must still be that same regular
// file and this user's, and is made 0600 before it is truncated and the
// token written.
func writeInPlace(path string, data []byte, want fs.FileInfo) error {
	fh, err := openNoFollow(path)
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()
	info, err := fh.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, want) {
		return fmt.Errorf("%s changed while it was being saved", path)
	}
	if uid, ok := fileOwner(info); ok && uid != currentUID() {
		return fmt.Errorf("%s is owned by another user", path)
	}
	if err := fh.Chmod(0o600); err != nil {
		return err
	}
	if err := fh.Truncate(0); err != nil {
		return err
	}
	if _, err := fh.Write(data); err != nil {
		return err
	}
	return fh.Sync()
}

// Resolve merges the config file, environment, and flag overrides into a final
// set of credentials following the documented precedence.
func Resolve(f *File, ov Overrides) (Credentials, error) {
	if f == nil {
		f = &File{Profiles: map[string]Profile{}}
	}

	creds, err := Identity(f, ov)
	if err != nil {
		return Credentials{}, err
	}
	profileName := creds.Profile
	prof := f.Profiles[profileName] // zero Profile if absent

	// Token: flag > env > profile.token > profile.token_cmd, as Identity
	// recorded it.
	switch creds.Sources.Token {
	case "":
	case "flag --token":
		creds.Token = ov.Token
	case "env NAMECOM_TOKEN":
		creds.Token = os.Getenv("NAMECOM_TOKEN")
	case SourceTokenCmd:
		tok, err := runTokenCmd(prof.TokenCmd)
		if err != nil {
			return Credentials{}, fmt.Errorf("profile %q token_cmd: %w", profileName, err)
		}
		creds.Token = tok
	default:
		creds.Token = prof.Token
	}

	if err := CheckComplete(f, creds); err != nil {
		return Credentials{}, err
	}
	return creds, nil
}

// CheckComplete returns the error Resolve gives when id, as Identity or
// Resolve returned it, lacks a username or a source for the token; nil when it
// has both. Commands that describe credentials without resolving the token —
// config show — use it to fail exactly when an API command would.
func CheckComplete(f *File, id Credentials) error {
	if id.Username != "" && id.Sources.Token != "" {
		return nil
	}
	if f == nil {
		f = &File{}
	}
	// Distinguish "nothing is configured" from "several profiles exist and
	// none is marked default" — the second needs a different fix, and the
	// generic message sent people to `auth login`, which overwrites.
	if id.Profile == "" && len(f.Profiles) > 1 {
		names := make([]string, 0, len(f.Profiles))
		for n := range f.Profiles {
			names = append(names, n)
		}
		sort.Strings(names)
		return fmt.Errorf(
			"%w: %d profiles exist (%s) but none is the default — pass --profile, set NAMECOM_PROFILE, or run 'namecom config use <profile>'",
			ErrNoCredentials, len(names), strings.Join(names, ", "))
	}
	return ErrNoCredentials
}

// ActiveProfile returns the name of the profile Resolve selects: flagProfile
// (--profile), then NAMECOM_PROFILE, then the file's `default:` key, then the
// implied default. It is "" when nothing selects one.
//
// Commands that name "the active profile" without calling Resolve — `auth
// logout`, `auth status`, `status`, `config show` — must use this rather than a
// chain of their own. Each used to stop at `default:` and then guess the
// literal "default", so `NAMECOM_PROFILE=staging namecom auth logout` deleted
// the production profile, and a lone profile not named "default" was reported
// as missing by the very commands meant to describe it.
func ActiveProfile(f *File, flagProfile string) string {
	name, _ := activeProfile(f, flagProfile)
	return name
}

// activeProfile is ActiveProfile with the source of the answer.
func activeProfile(f *File, flagProfile string) (name, source string) {
	if f == nil {
		f = &File{}
	}
	switch {
	case flagProfile != "":
		return flagProfile, "flag --profile"
	case os.Getenv("NAMECOM_PROFILE") != "":
		return os.Getenv("NAMECOM_PROFILE"), "env NAMECOM_PROFILE"
	case f.Default != "":
		return f.Default, "config default"
	}
	if name := impliedDefault(f); name != "" {
		return name, "implied default"
	}
	return "", ""
}

// Identity resolves everything Resolve does except the token: the profile
// name, the username, and the sandbox setting, with the same precedence. It
// never runs token_cmd, so a command that only describes the credentials
// reports what an API command would use without unlocking a vault or requiring
// a token to exist. It fails only on a malformed NAMECOM_SANDBOX or
// NAMECOM_READ_ONLY (*EnvError): guessing an endpoint there is how #225 sent
// sandbox runs to production.
func Identity(f *File, ov Overrides) (Credentials, error) {
	if f == nil {
		f = &File{}
	}
	profileName, profileSrc := activeProfile(f, ov.Profile)
	prof, inFile := f.Profiles[profileName] // zero Profile if absent
	fromProfile := "profile " + profileName

	creds := Credentials{Profile: profileName}
	creds.Sources.Profile = profileSrc

	// Username: flag > env > profile.
	switch {
	case ov.Username != "":
		creds.Username, creds.Sources.Username = ov.Username, "flag --username"
	case os.Getenv("NAMECOM_USERNAME") != "":
		creds.Username, creds.Sources.Username = os.Getenv("NAMECOM_USERNAME"), "env NAMECOM_USERNAME"
	case prof.Username != "":
		creds.Username, creds.Sources.Username = prof.Username, fromProfile
	}

	// The token's source only; Resolve reads the value. Same precedence.
	switch {
	case ov.Token != "":
		creds.Sources.Token = "flag --token"
	case os.Getenv("NAMECOM_TOKEN") != "":
		creds.Sources.Token = "env NAMECOM_TOKEN"
	case prof.Token != "":
		creds.Sources.Token = fromProfile
	case prof.TokenCmd != "":
		creds.Sources.Token = SourceTokenCmd
	}

	// Sandbox: explicit flag > env > profile. The variable is not read when
	// the flag decides, so --sandbox still works in a shell exporting junk.
	creds.Sandbox, creds.Sources.Sandbox = prof.Sandbox, sourceDefault
	if inFile {
		creds.Sources.Sandbox = fromProfile
	}
	if ov.SandboxSet {
		creds.Sandbox, creds.Sources.Sandbox = ov.Sandbox, "flag --sandbox"
	} else if v, set, err := EnvBool("NAMECOM_SANDBOX"); err != nil {
		return Credentials{}, err
	} else if set {
		creds.Sandbox, creds.Sources.Sandbox = v, "env NAMECOM_SANDBOX"
	}

	limits, err := resolveLimits(prof, profileName)
	if err != nil {
		return Credentials{}, err
	}
	creds.Limits = limits

	creds.BaseURL, creds.Sources.BaseURL = BaseURLOverride(ov)
	return creds, nil
}

// ImpliedDefault is the profile f selects when nothing names one — no
// --profile, no NAMECOM_PROFILE and no `default:` key — or "" when none is
// implied. See impliedDefault.
func ImpliedDefault(f *File) string { return impliedDefault(f) }

// impliedDefault names the profile to use when nothing selected one: no
// --profile, no NAMECOM_PROFILE, and no top-level `default:` key in the file.
//
// Without it the name resolved to "", f.Profiles[""] returned the zero Profile,
// and the CLI reported "no credentials configured — run 'namecom auth login'"
// while sitting on a perfectly good profile that `config list-profiles` was
// happily printing. `auth login` writes the `default:` key, so this only bit
// hand-edited files — which is exactly how token_cmd has to be configured.
//
// A profile actually named "default" wins; failing that, a lone profile is
// unambiguous enough to use. Two or more unnamed candidates stay an error,
// because guessing between them is worse than saying so.
func impliedDefault(f *File) string {
	if _, ok := f.Profiles["default"]; ok {
		return "default"
	}
	if len(f.Profiles) == 1 {
		for name := range f.Profiles {
			return name
		}
	}
	return ""
}

// tokenCmdTimeout bounds how long a credential helper may run. Generous enough
// for an interactive unlock (biometric prompt, hardware key touch) but finite:
// unbounded, a helper blocked on a locked vault or a prompt with no TTY hung
// the CLI forever, and --timeout covers only HTTP. Overridable in tests.
var tokenCmdTimeout = 15 * time.Second

// RunTokenCmd runs a token_cmd line as Resolve does and returns the token it
// prints. `auth login --token-cmd` uses it to check the helper before saving.
func RunTokenCmd(cmdline string) (string, error) { return runTokenCmd(cmdline) }

// runTokenCmd executes the token command through the platform shell (see
// shellArgv) and returns its trimmed stdout.
func runTokenCmd(cmdline string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), tokenCmdTimeout)
	defer cancel()

	// G204: running a shell string is the feature, not a lapse. token_cmd exists
	// so a token can come from `op read ...` or `pass show ...` instead of living
	// in the config file, and those invocations need pipes and quoting. cmdline
	// comes only from the user's own config file, or from the `auth login
	// --token-cmd` flag that writes it there — never from an environment
	// variable or an API response — so anyone who can set it can already run
	// commands as this user. The mitigations that do apply are the
	// timeout above and the process group below.
	prog, args := shellArgv(runtime.GOOS, cmdline)
	cmd := exec.CommandContext(ctx, prog, args...) //nolint:gosec
	cmd.Stderr = os.Stderr
	// The helper keeps the rest of namecom's environment: `op`, `pass` and
	// `vault` need HOME, PATH and their own session variables, and a helper
	// may pick its entry by NAMECOM_PROFILE. NAMECOM_TOKEN is the one thing it
	// has no use for — it produces the token — and `auth login --token-cmd`
	// runs it with the variable still set (#338). Non-nil, so an environment
	// of only NAMECOM_TOKEN is not read as "inherit everything".
	cmd.Env = []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "NAMECOM_TOKEN=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	setRawCmdLine(cmd, prog, args)
	setProcessGroup(cmd)
	// WaitDelay bounds how long Wait blocks AFTER the deadline kills the shell.
	//
	// CommandContext only kills the direct child. A helper written as a pipeline
	// — `op read … | tr -d '\n'`, `vault read … | jq -r .token`, which is how
	// most of them are written — forks grandchildren that inherit the stdout
	// pipe, and cmd.Output() keeps reading that pipe long after sh is gone.
	// Without this the timeout bounded nothing for exactly the common case: it
	// only appeared to work when the shell exec'd itself into a single command.
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		// Report the deadline explicitly. The bare exec error here is a killed
		// signal, which surfaced as a misleading "produced empty output".
		return "", fmt.Errorf("timed out after %s (is it waiting on a prompt?)", tokenCmdTimeout)
	}
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" {
		return "", errors.New("produced empty output")
	}
	// A helper that prints more than the token (`pass show` prints the whole
	// entry) had all of it sent as the token (#187). Say so without echoing
	// the output, which holds the secret.
	if strings.ContainsAny(tok, "\r\n") {
		lines := strings.FieldsFunc(tok, func(r rune) bool { return r == '\r' || r == '\n' })
		return "", fmt.Errorf("printed %d lines; it must print only the token (e.g. `pass show name | head -n1`)", len(lines))
	}
	return tok, nil
}

// exposedMode reports whether a config file with this mode is readable by the
// group or other users, on the OS named by goos.
//
// Always false on Windows. Go reports every writable file there as 0666 and
// chmod 0600 only clears the read-only attribute, so the mode bits say nothing
// about who can read the file: Load warned on every interactive command, and
// nothing the user did could clear it. Who can read a file on Windows is an
// ACL question this check does not attempt.
func exposedMode(goos string, mode fs.FileMode) bool {
	if goos == "windows" {
		return false
	}
	return mode.Perm()&0o077 != 0
}

// shellArgv returns the program and arguments that run a token_cmd line on
// the OS named by goos: `sh -c` on Unix-like systems, cmd.exe on Windows.
//
// token_cmd used to run through `sh -c` everywhere, and a stock Windows
// install has no sh: the helper failed with `exec: "sh": executable file not
// found`. cmd.exe is always there. A Windows user whose helper needs sh syntax
// says so in the command itself — `sh -c "…"` or `bash -c "…"` — rather than
// the CLI guessing from whether a Git Bash happens to be on PATH, which would
// run the same config under different shells depending on the terminal it
// was started from.
//
// For Windows, /d skips AutoRun commands from the registry, which could
// otherwise print into the token, and /s with the outer quotes makes cmd run
// everything between them as written. The arguments reach cmd.exe verbatim
// (setRawCmdLine): Go's usual Windows argument escaping is for programs that
// parse their command line like the C runtime, and cmd.exe does not.
func shellArgv(goos, cmdline string) (string, []string) {
	if goos == "windows" {
		return "cmd.exe", []string{"/d", "/s", "/c", `"` + cmdline + `"`}
	}
	return "sh", []string{"-c", cmdline}
}

// ParseBool parses a boolean environment value: Go's strconv spellings (1, t,
// true, 0, f, false, …) plus yes/no, on/off and y/n, in any case, ignoring
// surrounding space. ok is false for anything else.
func ParseBool(s string) (value, ok bool) {
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "yes", "y", "on":
		return true, true
	case "no", "n", "off":
		return false, true
	}
	b, err := strconv.ParseBool(s)
	return b, err == nil
}

// EnvError reports an environment variable whose value cannot be used. The
// CLI treats it as a usage error (exit 2).
type EnvError struct {
	Name, Value string
}

func (e *EnvError) Error() string {
	return fmt.Sprintf("%s=%q is not a boolean; use true/false, yes/no, on/off or 1/0", e.Name, e.Value)
}

// EnvBool reads a boolean NAMECOM_* variable through ParseBool; set is false
// when it is unset or empty. Every boolean variable goes through here.
// NAMECOM_SANDBOX used to read any value it did not recognize — "yes", "on" —
// as false, which is production (#225), so an unrecognized value is now an
// error rather than either answer.
func EnvBool(name string) (value, set bool, err error) {
	raw := os.Getenv(name)
	if raw == "" {
		return false, false, nil
	}
	v, ok := ParseBool(raw)
	if !ok {
		return false, false, &EnvError{Name: name, Value: raw}
	}
	return v, true, nil
}

// encodeConfig serializes f, preserving anything already in the file that the
// File struct does not model.
//
// Marshalling the struct directly discards every key it does not know about —
// comments, a `theme` used by the sibling TUI, per-profile fields written by
// other tooling — the first time the CLI writes the file. The user is never
// told; the data is just gone on the next `auth login` or `config use`.
//
// So the existing document is decoded into a node tree, the keys this package
// owns are updated in place, and the rest is written back untouched. If the
// file is absent or unparseable there is nothing to preserve, and a plain
// marshal is correct.
func encodeConfig(path string, f *File) ([]byte, error) {
	existing, err := os.ReadFile(path) //nolint:gosec // G304: same config path the caller is about to write back to
	if err != nil {
		return marshalConfig(f)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(existing, &doc); err != nil || len(doc.Content) == 0 {
		return marshalConfig(f)
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return marshalConfig(f)
	}

	// Re-encode the managed fields, then graft each one onto the existing tree.
	managed, err := marshalConfig(f)
	if err != nil {
		return nil, err
	}
	var newDoc yaml.Node
	if err := yaml.Unmarshal(managed, &newDoc); err != nil || len(newDoc.Content) == 0 {
		return marshalConfig(f)
	}
	newRoot := newDoc.Content[0]

	for i := 0; i+1 < len(newRoot.Content); i += 2 {
		key, val := newRoot.Content[i], newRoot.Content[i+1]
		if key.Value == "profiles" {
			// Merge profile-by-profile so per-profile keys we do not model
			// (region, notes, whatever) survive on profiles that still exist.
			mergeProfiles(root, val)
			continue
		}
		setMapValue(root, key.Value, val)
	}
	// An omitempty field the caller cleared is absent from the encoding, so
	// the loop above never touches it and the old value would survive.
	dropCleared(root, newRoot, fileKeys)
	// Profiles removed from f (e.g. by `auth logout`) must disappear from the
	// file too, or a "deleted" credential stays on disk.
	pruneProfiles(root, f.Profiles)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("encoding config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("encoding config: %w", err)
	}
	return buf.Bytes(), nil
}

func marshalConfig(f *File) ([]byte, error) {
	data, err := yaml.Marshal(f)
	if err != nil {
		return nil, fmt.Errorf("encoding config: %w", err)
	}
	return data, nil
}

// setMapValue replaces the value for key, or appends the pair if absent.
// Replacing the value node in place keeps the key's own comments attached.
func setMapValue(mapping *yaml.Node, key string, val *yaml.Node) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			// Carry over any comments already on the value being replaced.
			val.HeadComment = mapping.Content[i+1].HeadComment
			val.LineComment = mapping.Content[i+1].LineComment
			val.FootComment = mapping.Content[i+1].FootComment
			mapping.Content[i+1] = val
			return
		}
	}
	k := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	mapping.Content = append(mapping.Content, k, val)
}

// mergeProfiles updates each profile's managed fields while leaving unknown
// per-profile keys in place.
func mergeProfiles(root, newProfiles *yaml.Node) {
	existing := mapValue(root, "profiles")
	if existing == nil || existing.Kind != yaml.MappingNode {
		setMapValue(root, "profiles", newProfiles)
		return
	}
	for i := 0; i+1 < len(newProfiles.Content); i += 2 {
		name, fields := newProfiles.Content[i], newProfiles.Content[i+1]
		target := mapValue(existing, name.Value)
		if target == nil || target.Kind != yaml.MappingNode {
			setMapValue(existing, name.Value, fields)
			continue
		}
		for j := 0; j+1 < len(fields.Content); j += 2 {
			setMapValue(target, fields.Content[j].Value, fields.Content[j+1])
		}
		dropCleared(target, fields, profileKeys)
	}
}

// fileKeys and profileKeys are the keys the structs own, read from their yaml
// tags so a new field cannot be forgotten here.
var (
	fileKeys    = yamlKeys(File{})
	profileKeys = yamlKeys(Profile{})
)

func yamlKeys(v any) []string {
	t := reflect.TypeOf(v)
	keys := make([]string, 0, t.NumField())
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		if name != "" && name != "-" {
			keys = append(keys, name)
		}
	}
	return keys
}

// dropCleared removes each owned key that the fresh encoding omitted. Without
// it, switching a profile from token to token_cmd left the plaintext token on
// disk, where Resolve still preferred it. Keys the struct does not own are
// never in owned, so they stay.
func dropCleared(target, encoded *yaml.Node, owned []string) {
	for _, key := range owned {
		if mapValue(encoded, key) != nil {
			continue
		}
		for i := 0; i+1 < len(target.Content); i += 2 {
			if target.Content[i].Value == key {
				target.Content = append(target.Content[:i], target.Content[i+2:]...)
				break
			}
		}
	}
}

// pruneProfiles removes profiles that are no longer in f, so `auth logout`
// actually deletes the credential rather than leaving it behind.
func pruneProfiles(root *yaml.Node, keep map[string]Profile) {
	profiles := mapValue(root, "profiles")
	if profiles == nil || profiles.Kind != yaml.MappingNode {
		return
	}
	var kept []*yaml.Node
	for i := 0; i+1 < len(profiles.Content); i += 2 {
		if _, ok := keep[profiles.Content[i].Value]; ok {
			kept = append(kept, profiles.Content[i], profiles.Content[i+1])
		}
	}
	profiles.Content = kept
}

func mapValue(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}
