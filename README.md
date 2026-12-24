<div align="center">

# namecom

**The command-line interface for [name.com](https://www.name.com)**

[![Beta](https://img.shields.io/badge/status-beta-orange)](https://github.com/patramsey/namecom-cli/releases)
[![CI](https://github.com/patramsey/namecom-cli/actions/workflows/ci.yml/badge.svg)](https://github.com/patramsey/namecom-cli/actions/workflows/ci.yml)
[![Coverage](https://codecov.io/gh/patramsey/namecom-cli/branch/main/graph/badge.svg)](https://codecov.io/gh/patramsey/namecom-cli)
[![Latest Release](https://img.shields.io/github/v/release/patramsey/namecom-cli)](https://github.com/patramsey/namecom-cli/releases/latest)
[![Go Version](https://img.shields.io/github/go-mod/go-version/patramsey/namecom-cli)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

Register domains, manage DNS, and run your entire domain portfolio — without leaving the terminal.

</div>

---

![Registering a domain with namecom](docs/demo.gif)

*Recorded against the sandbox API with [vhs](https://github.com/charmbracelet/vhs) — see [`docs/demo.tape`](docs/demo.tape) for the script.*

## Contents

- [Installation](#installation)
- [Quick start](#quick-start)
- [Commands](#commands)
- [Common tasks](#common-tasks)
- [Scripts and agents](#scripts-and-agents)
- [Configuration](#configuration)
- [Shell completion](#shell-completion)
- [Contributing](#contributing)

## Installation

**Homebrew (macOS and Linux):**

```bash
brew tap patramsey/tap
brew trust patramsey/tap
brew install namecom
```

**Release binary:** download one from the
[releases page](https://github.com/patramsey/namecom-cli/releases) and check it:

```bash
ARCHIVE=namecom_darwin_arm64.tar.gz    # or darwin_amd64, linux_amd64, linux_arm64
BASE=https://github.com/patramsey/namecom-cli/releases/latest/download
curl -fLO "$BASE/$ARCHIVE" && curl -fLO "$BASE/checksums.txt"
grep " $ARCHIVE\$" checksums.txt | shasum -a 256 -c                  # must print "OK"
gh attestation verify "$ARCHIVE" --repo patramsey/namecom-cli        # optional: built by this repo
tar xzf "$ARCHIVE" && sudo mv namecom /usr/local/bin/
```

**Go:**

```bash
go install github.com/patramsey/namecom-cli@latest
mv "$(go env GOPATH)/bin/namecom-cli" "$(go env GOPATH)/bin/namecom"
```

- **macOS refuses to run it?** A browser download is quarantined, and the
  binaries are not signed with an Apple Developer ID. Run
  `xattr -d com.apple.quarantine namecom`. Homebrew and `curl` are unaffected.
- **Upgrading from v0.2.4–v0.3.1 with Homebrew?** Those were a cask. Run
  `brew uninstall --cask --force namecom`, then `brew link namecom`.

## Quick start

```bash
# 1. Authenticate (create an API token at https://www.name.com/account/settings/api)
namecom auth login

# 2. See your portfolio at a glance
namecom status

# 3. Check if a domain is available
namecom domain check mycoolstartup.com

# 4. Register it
namecom domain register mycoolstartup.com

# 5. Point it somewhere
namecom dns create mycoolstartup.com --type A --answer 1.2.3.4

# Tip: jump to the name.com dashboard for any domain
namecom open mycoolstartup.com
```

## Commands

| Group | Commands |
|---|---|
| `domain` | `list` `get` `search` `check` `register` `renew` `lock` `autorenew` `privacy` `set-ns` `contacts` `auth-code` `pricing` `tld-pricing` `update` `claims` `requirements` |
| `dns` | `list` `create` `update` `delete` `export` `import` `sync` `undo` `history` `check` |
| `dnssec` | `list` `get` `create` `delete` |
| `transfer` | `list` `get` `create` `cancel` `eligibility` `internal-in` `cancel-outbound` |
| `email` | `list` `get` `create` `update` `delete` |
| `url` | `list` `get` `create` `update` `delete` |
| `vanity-ns` | `list` `get` `create` `update` `delete` |
| `contact` | `unverified` `resend` `verify` — ICANN contact verification |
| `auth` | `login` `logout` `status` |
| `status` | account overview: domain counts, expiring domains, pending transfers, balance |
| `order` | `list` `get` `refund` |
| `config` | `list-profiles` (alias `profiles`) `use` `show` |
| `api` | raw HTTP passthrough with auth applied |
| `open` | open name.com in a browser (honors `$BROWSER`; prints the URL when no browser can be opened) |
| `version` | version and build information |
| `commands` | every command as data: arguments, flags, and whether it writes, confirms or can cost money |
| `completion` | shell completion scripts: `bash` `zsh` `fish` `powershell` |

Every `list` also answers to `ls` and every `delete` to `rm`. In `dns`,
`dnssec`, `email`, `url` and `vanity-ns`, `create` also answers to `add`.

`namecom <command> --help` has the flags, rules and examples of each.

## Common tasks

**DNS records:**

```bash
namecom dns create acme.io --type A --host www --answer 1.2.3.4
namecom dns update acme.io --host www --type A --answer 5.6.7.8   # or pass the record's ID
namecom dns undo acme.io                        # put back what that replaced
namecom dns check acme.io                       # do the nameservers serve every record?
```

**DNS in a file**, safe to re-run:

```bash
namecom dns export acme.io --zone > acme.io.zone
namecom dns sync acme.io --file acme.io.zone --dry-run    # show the plan
namecom dns sync acme.io --file acme.io.zone              # --prune also deletes what the file dropped
```

**Renewals and nameservers**, for one domain or many:

```bash
namecom domain list --expiring-before 30d
namecom domain renew acme.io acme.net --max-price 50      # caps the total
namecom domain set-ns acme.io acme.net --ns ns1.name.com,ns2.name.com
```

**Forwarding and transfers:**

```bash
namecom email create acme.io hello --to you@gmail.com     # hello@acme.io → you@gmail.com
namecom url create acme.io --to https://new-site.com
namecom url update acme.io --host @ --to https://newer-site.com
namecom transfer create acme.io --auth-code XXXXXX
```

**DNSSEC and vanity nameservers:**

```bash
namecom dnssec create acme.io --algorithm 13 --digest-type 2 --key-tag 12345 --digest 187A3A5B12591918A105DCF4E78C182C2FDA3D108D53526AE8117139748F21D3
namecom vanity-ns create acme.io --hostname ns1.acme.io --ips 1.2.3.4
```

## Scripts and agents

- **Agents:** start with `namecom help agents`, one page of rules and recipes.
  `namecom commands` lists every command as data. Neither needs a login.
- **Output** is a table in a terminal and JSON in a pipe. `-o` picks `table`,
  `json`, `yaml` or `tsv`; `-q` prints names or IDs; `--fields` and `--jq`
  narrow it.
- **Writes:** `--dry-run` shows the request. Risky ones ask first, and need
  `--yes` in a script.
- **Many domains:** `-` reads names from standard input, and one process paces
  its requests: `namecom domain list --all -q | namecom domain autorenew on - --yes`.
- **Other endpoints:** `namecom api /core/v1/domains/acme.io`.

| Exit code | Meaning |
|---|---|
| `0` | Success |
| `1` | Failed, declined, or the name is not available |
| `2` | Usage error, `--yes` needed, or refused by a profile limit |
| `3` | Credentials missing or rejected |
| `4` | Not found |
| `5` | Rate limited |
| `6` | Outcome unknown: check before you retry |
| `7` | Changed, but `--wait` ended before it was served |

**[Scripting reference](docs/scripting.md):** the JSON contract, error types,
paging, rate limits and idempotency keys.

## Configuration

```bash
namecom auth login                              # save credentials
namecom auth login --profile test --sandbox     # a sandbox profile, with its own token
namecom domain list --profile test
namecom auth status                             # which account, and where each setting came from
```

- **CI:** set `NAMECOM_USERNAME` and `NAMECOM_TOKEN`; no file is needed.
- **Secret managers:** `token_cmd: "op read op://vault/namecom/token"` in a
  profile fetches the token each time, so it is never saved.
- **Limits:** `read_only: true` and `max_price: 50` in a profile bound what a
  script or agent can do. They prevent accidents, and are not a security
  boundary.

**[Configuration reference](docs/configuration.md):** file locations, limits,
environment variables and a GitHub Actions example.

## Shell completion

Homebrew installs it for bash, zsh and fish. For other
installs, see the [configuration reference](docs/configuration.md#shell-completion).

## Contributing

Contributions welcome — see [CONTRIBUTING.md](CONTRIBUTING.md) for the
setup, the checks CI runs, and what to know before touching the
API client or a command that writes. Participation is governed by the
[Code of Conduct](CODE_OF_CONDUCT.md).

Security issues should go through
[private vulnerability reporting](https://github.com/patramsey/namecom-cli/security/advisories/new)
rather than a public issue — see [SECURITY.md](SECURITY.md).

Release history is in [CHANGELOG.md](CHANGELOG.md).

## License

MIT — see [LICENSE](LICENSE).
