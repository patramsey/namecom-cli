# Configuring namecom

Credentials are written by `namecom auth login` to your platform's user config directory:

| Platform | Location |
|---|---|
| macOS | `~/Library/Application Support/namecom/config.yaml` |
| Linux | `$XDG_CONFIG_HOME/namecom/config.yaml`, or `~/.config/namecom/config.yaml` |
| Windows | `%AppData%\namecom\config.yaml` |

`namecom auth status` prints the path in use. An older `~/.namecom/config.yaml` is still read if the current location has no config, and `NAMECOM_CONFIG` overrides both. Multiple profiles are supported for managing separate accounts:

```bash
namecom auth login --profile work
namecom auth login --profile personal
namecom domain list --profile work
namecom config use work                 # make it the default
```

## Sandbox

Test changes safely against name.com's sandbox API before running them for real:
```bash
namecom auth login --profile sandbox --sandbox
namecom domain register test.com --profile sandbox
```
`--sandbox` at login saves the profile as a sandbox one, so every command run
with it targets `api.dev.name.com`. The sandbox has its own API token,
separate from your production one. Omit `--profile` to use your default
(production) profile.

## Limits

Bound what commands may do with a profile, for an agent or a
script that runs with `--yes`:
```yaml
profiles:
  agent:
    username: yourname
    token_cmd: "op read op://vault/namecom/token"
    read_only: true     # refuse every change to the account
    max_price: 50       # refuse any purchase quoted above $50
```

- `auth login --read-only` and `--max-price` set them, and logging in again
  keeps them. Only editing the file loosens them.
- `read_only` covers `namecom api` too. `--dry-run` still works, and so do
  the lookups that are POSTs, such as `domain search`.
- `max_price` is per purchase, on the price quoted before tax: each renewal
  when `domain renew` is given several. `--max-price`
  can lower it, not raise it. A purchase with no quote is refused:
  `transfer internal-in`, and any `namecom api` call that buys something.
  Renewals name.com makes for a domain with auto-renewal on are not covered.
- `NAMECOM_READ_ONLY=true` makes any credentials read-only; `false` does not
  turn a profile's `read_only` off.
- They apply to the selected profile, even when the username and token come
  from flags or variables. `--profile` selects another, with its own limits.
- A refusal exits 2 with `"type": "profile_limit"`.

Limits prevent accidents. They are not a security boundary: whoever can read
the token can call the API without namecom.

## Environment variables

Useful in CI. `namecom help environment` lists them all:
```bash
export NAMECOM_USERNAME=yourname
export NAMECOM_TOKEN=yourtoken
export NAMECOM_SANDBOX=true        # target sandbox API (true/false, yes/no, on/off, 1/0)
export NAMECOM_READ_ONLY=true      # refuse every change to the account
export NAMECOM_PROFILE=staging     # select a profile
export NAMECOM_CONFIG=~/namecom-ci.yaml    # use this file instead of the default
export NAMECOM_BASE_URL=http://127.0.0.1:8080  # a local stub; --base-url overrides it
export NAMECOM_STATE_DIR=~/namecom-state   # where 'dns undo' keeps past DNS changes
export NAMECOM_PAGER="less -S"             # pager for long lists, run as a shell command; empty for none
export NAMECOM_NO_UPDATE_NOTIFIER=1        # never print the "new release" notice
namecom domain list
```

`NAMECOM_USERNAME` and `NAMECOM_TOKEN` are enough on their own: no config file
or profile is needed. `namecom config show` and `namecom auth status` resolve
credentials exactly as other commands do and say where each value came from
(`env NAMECOM_TOKEN`, `flag --username`, `profile work`, `token_cmd`); in JSON
that is a sibling key such as `"usernameSource": "env NAMECOM_USERNAME"`.

## CI

A GitHub Actions job needs only the two variables, from repository
secrets. `auth status` checks them first, so a bad token fails the job before
any real work:

```yaml
jobs:
  dns:
    runs-on: ubuntu-latest
    env:
      NAMECOM_USERNAME: ${{ secrets.NAMECOM_USERNAME }}
      NAMECOM_TOKEN: ${{ secrets.NAMECOM_TOKEN }}
      NAMECOM_NO_UPDATE_NOTIFIER: "1"
    steps:
      - uses: actions/setup-go@v5
        with:
          go-version: stable
      - run: |
          go install github.com/patramsey/namecom-cli@latest
          mv "$(go env GOPATH)/bin/namecom-cli" "$(go env GOPATH)/bin/namecom"
      - run: namecom auth status
      - run: namecom dns create example.com --type TXT --host _verify --answer "${{ vars.VERIFY_TOKEN }}" --yes
```

To write a profile without a terminal instead — for a later step, or a
machine image — pipe the token to `--with-token`, or save a credential
helper with `--token-cmd`. Both check the credentials with the API first
(`--no-verify` skips that), and replacing an existing profile needs `--yes`:

```bash
echo "$NAMECOM_TOKEN" | namecom auth login --username alice --with-token
namecom auth login --username alice --token-cmd 'op read op://vault/namecom/token' --profile ci
```

## Secret manager integration

Add `token_cmd` to your config and credentials are fetched at runtime, never stored on disk:
```yaml
profiles:
  default:
    username: yourname
    token_cmd: "op read op://vault/namecom/token"  # 1Password example
```

The command must print the token on a single line. It runs through `sh -c` on
macOS and Linux, and through `cmd.exe` on Windows. To use `sh` syntax on
Windows, call `sh` yourself — for example
`token_cmd: sh -c "op read op://vault/namecom/token | tr -d '\r'"` — with an
`sh` on your `PATH` (Git for Windows ships one).

## Shell completion

The Homebrew formula installs completions for bash, zsh and fish. For other
installs, write the script to a directory your shell reads; these need no
root:

```bash
# bash (needs the bash-completion package, v2)
mkdir -p ~/.local/share/bash-completion/completions
namecom completion bash > ~/.local/share/bash-completion/completions/namecom

# zsh: then add `fpath=(~/.zfunc $fpath)` to ~/.zshrc, before `compinit` runs
mkdir -p ~/.zfunc
namecom completion zsh > ~/.zfunc/_namecom

# fish
mkdir -p ~/.config/fish/completions
namecom completion fish > ~/.config/fish/completions/namecom.fish
```

PowerShell: add `namecom completion powershell | Out-String | Invoke-Expression`
to your `$PROFILE`.

Open a new shell afterwards. `namecom completion <shell> --help` has more.
