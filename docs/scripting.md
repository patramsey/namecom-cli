# Scripting with namecom

What a script can rely on: formats, the JSON contract, exit codes, retries,
confirmations and rate limits. `namecom help agents` is the one-page version.

- [Output formats](#output-formats)
- [JSON contract](#json-contract)
- [Exit codes](#exit-codes)
- [Confirmations](#confirmations)
- [Paging](#paging)
- [Rate limit](#rate-limit)
- [Idempotency keys](#idempotency-keys)
- [Raw API requests](#raw-api-requests)
- [Global flags](#global-flags)

## Output formats

Every command supports `--output table`, `--output json`, `--output yaml`
and `--output tsv`, except `dns export`, which writes a file: JSON, YAML or
a zone file. The default is `table` in a terminal and `json` when output is
piped or redirected:

```bash
namecom domain list                     # rich table with colors and expiry urgency
namecom domain list --output json       # machine-readable JSON
namecom domain list --output tsv        # the table's columns, tab-separated
namecom domain list --quiet             # one domain per line, for scripting
```

`namecom help formatting` covers everything in this section, with examples.

### Picking fields, jq, and TSV

`--fields a,b,c` keeps only those keys — the JSON keys `-o json` shows — of
each list item, or of the object a command prints, in that order. A list
keeps its `{"data": [...]}` envelope, so `nextPage` and `total` are still
there. It works with every `-o`, in the TSV shapes below: for a list the
fields are the columns, and for one object the `field<TAB>value` rows. A
table keeps the list's footer on stderr, so a list cut short by `--limit`
says so. The values are the JSON's, not the table's: `true` rather than
`yes`, a timestamp rather than a date, an empty host rather than `@`.

```bash
namecom domain list --all --fields domainName,expireDate -o tsv --no-header |
  while IFS=$'\t' read -r name expires; do echo "$name $expires"; done
namecom dns list example.com --fields id,type,host,answer -o table
```

An item without a field gets `null` for it (an empty TSV cell): the API
leaves out empty values, so items do not all have the same keys. A field
the output cannot have is a usage error (exit 2) that lists the fields there
are — on an empty list too.
`--fields` names top-level keys only; reach into nested ones with `--jq`.

`--jq <expr>` runs a jq expression over the document `-o json` would print,
with an embedded jq ([gojq](https://github.com/itchyny/gojq)), so `jq` need
not be installed. Each result prints on its own line: a string as itself,
without quotes (as `jq -r` and `gh --jq` print it), anything else as compact
JSON. gojq prints an object's keys sorted. A string prints raw, escape
sequences and all, where a table shows them as `\x1b`: pipe through
`cat -v` to read values you don't trust.

```bash
namecom domain list --all --jq '.data[] | select(.locked | not) | .domainName'
id=$(namecom dns create example.com --type A --answer 192.0.2.1 --yes --jq .id)
namecom dns create example.com --type A --answer 192.0.2.1 --dry-run --jq .body
```

`--jq` implies JSON, so it can't be combined with `-o table`, `yaml` or
`tsv`. With `--fields`, the fields are picked first. Mistakes are usage
errors (exit 2): a malformed expression, or an unknown field on a write, is
caught before anything is sent; an unknown field on a read, or an
expression that fails on the output, prints nothing. The one exception is an
expression that fails after a write went through: the result prints
unfiltered with a warning, and exit 0, since the change was made. Errors
still go to stderr as the usual envelope.

`-o tsv` prints a table's columns as tab-separated values, with a header row
unless `--no-header`. There is no colour, a date has no "(in 3 months)", and
a missing value is an empty cell, not "—". A backslash, tab, line feed or
carriage return in a value is written `\\`, `\t`, `\n` or `\r`, so every row
is one line, and any other control character as an escape such as `\x1b`.
The shape never depends on the data:

- A list prints a header row and a row per item, with the same columns
  whatever the items hold, and the header alone when it is empty. Several
  objects (`domain get a.com b.com`, the roles of `domain contacts get`)
  are a list.
- One object prints `field<TAB>value` rows, the same rows whatever it holds:
  a value it lacks is an empty cell. `domain get` uses its table's field
  names; the rest (`status`, `version`, `auth status`, `config show`,
  `domain claims`, `domain pricing`, `transfer eligibility`, `url get`,
  `email get`, `order get`, `open`) use the `-o json` keys with bare values,
  a value's source as a key of its own (`profileSource`), and a list in a
  value as a JSON array (`order get`'s items are one `orderItems` cell).
- A write prints its result's `-o json` keys the same way: the record it
  made, with `changed` where JSON has it, or `success`, `changed` and
  `message`; a read never does. A dry run prints `method`, `path` and
  `body` (as compact JSON) columns.

`-q` still wins over `-o`, `tsv` included. With `--fields` or `--jq`, which
choose what to print as well, it is a usage error.

`-q`/`--quiet` follows one rule whatever `--output` says: lists print one ID
or name per line, create commands print the new resource's ID, other writes
print nothing, and other reads print the one value a script most likely wants
(`version` the version, `auth status` the username, `domain pricing` the
price). Errors still go to stderr. `--dry-run` is the exception: with `-q`
it still prints the whole preview.

Tables drop their rightmost columns to fit a narrow terminal and say which
they hid; `--wide` keeps them all. A list longer than the terminal opens in a
pager: `NAMECOM_PAGER`, else `PAGER`, else `less`. `--no-pager` or an empty
`NAMECOM_PAGER` turns that off; pipes, `-q` and `--jq` never page. See
`namecom help environment`.

`--dry-run` prints the request a write would send, and sends nothing. In JSON
mode — including the default when piped — that is a JSON document with
`dryRun`, `method`, `path` and `body` keys; `-o table` prints
`METHOD /path` and the body instead.

## JSON contract

With `-o json` — the default when output is piped — and with `-o yaml`,
which carries the same keys, output follows the rules below. A change to any
of them is a breaking change and is called out in the
[CHANGELOG](../CHANGELOG.md).

- **One document per stream.** The result goes to stdout. stderr carries at
  most one document: the error envelope when the command fails, or
  `{"warnings": [...]}` when it succeeded with something to say.
- **Lists are `{"data": [...]}`**, with `nextPage` and `total` added when the
  list is paged. `data` is `[]`, never `null`, when there is nothing in it,
  and a list the API counts says `"total": 0` then.
  This covers every `list`, and `domain check`, `domain search`, `dns check`,
  `config list-profiles`, `commands` and `dns export` too (`dns import` and `dns sync`
  read both that and the bare array older versions exported), and
  `domain get` given several domains or `-`.
- **One resource is the object itself**, as the API returns it: `domain get`
  with one domain, `dns create`, `email update`. A create or update adds
  `"changed"` to it: `false` when there was nothing to do (`dns create
  --if-not-exists` for a record already there, an update to the values it
  has), `true` otherwise.
- **A DNS record at the root of the domain has `"host": ""`** in `dns list`,
  `dns export`, `dns create` and `dns update`, as the API gives it. Flags,
  tables, TSV and the plans of `dns sync` and `dns undo` say `@`.
- **Keys are camelCase** everywhere: `domainsTotal`, `dryRun`,
  `idempotencyKey`. Values that name a kind of thing, such as error types
  (`not_found`) or dry-run actions (`save_profile`), are snake_case.
- **A write with no resource to return** prints
  `{"success": true, "changed": true, "message": "…"}`. `changed` is `false`
  when the target was already in the requested state and nothing was sent —
  `domain lock on` for a locked domain, `dns delete --if-exists` for a record
  that is gone, `dns import --skip-existing` with nothing new. `message` is
  for people; branch on `changed`, not on its wording.
- **A write over several targets** — a toggle given several domains,
  `dns delete` with several IDs, `domain set-ns` — is still one document: the same three
  keys, with `changed` true when any target changed, and one
  `{"domain", "id", "changed", "message"}` item per target under `data`
  (`domain` or `id` as applies). One target prints the plain document
  above, so `.changed` reads either.
- **`domain renew`** prints the API's response for one domain. Given several
  or `-`, it prints the document above, always with `data`, and each item has
  the `order`, `totalPaid` and `expireDate` the API gave. Its dry run has a
  `quote` for each request, and one beside `data` with their total.
- **A dry run** prints `{"dryRun": true, "method": …, "path": …, "body": …}`,
  with a `quote` object for a write that costs money. A dry run that plans
  several requests — `dns import`, a toggle or `dns delete` over several
  targets — prints `{"dryRun": true, "data": [ … ]}`; `dns sync --dry-run`
  adds its plan (`creates`, `updates`, `deletes`, `kept`, `unchanged`)
  beside that `data`. A dry run that would only change the config file —
  `auth login`, `auth logout`, `config use` — prints
  `{"dryRun": true, "config", "action", "profile", "default"}`, where
  `auth logout`'s `default` is the profile that would be the default
  afterwards and `defaultSource` says whether the file's `default:` key
  names it (`config`) or the profiles left imply it (`implied`).
  `open --dry-run` prints `{"url", "opened": false, "dryRun": true}`.
- **`domain check`** gives each name `purchasable`: `true`, `false` for a
  taken name, or `null` when the registry did not answer for it (the table
  says `unknown`).
- **`domain claims` and `domain pricing`** print the API's response as it
  comes. Claims names the domain `domain`, not `domainName`, because the
  API does; pricing does not name it at all. Both take one domain, so a
  script that checks several has the name it passed for each.
- **`dns sync`** prints what it did: `{"domain", "changed", "applied": [ … ],
  "unchanged"}`. When a change fails, that document still goes to stdout,
  with `failed` (and `outcomeUnknown: true` when it may have gone through)
  and `notAttempted`, and the error envelope goes to stderr. **`dns undo`**
  prints the same, and the same dry run, with the change it reverts as
  `undoes` and the CAA records it could not bring back as `notRestored`.
- **Warnings** — a list that stopped at its first page when neither `--page`
  nor `--limit` was given, a `--base-url` or `NAMECOM_BASE_URL` that is not
  name.com, duplicate IDs dropped from `order refund`, records created before
  a `dns import` failed, an existing record's different TTL under
  `dns create --if-not-exists` — are
  not printed as text. They come out at the end, in the error envelope's
  `warnings`, or as `{"warnings": [...]}` on stderr when the command
  succeeded.
- **Nothing is HTML-escaped.** `<`, `>` and `&` print as themselves.
- **Errors** are one document on stderr:

  ```json
  {
    "error": {
      "type": "not_found",
      "status": 404,
      "message": "domain \"example.com\" not found",
      "hint": "run 'namecom domain list' to see your domains"
    }
  }
  ```

  `type` is always there, and is one of:

  | `type` | Meaning | Exit code |
  |---|---|---|
  | `usage` | The command line is wrong: an unknown command or flag, a bad argument or value | 2 |
  | `confirmation_required` | A write needs `--yes`, because there is no terminal to ask | 2 |
  | `profile_limit` | The profile's `read_only` or `max_price`, or `NAMECOM_READ_ONLY`, refused a write before it was sent. No other flag gets round it | 2 |
  | `auth` | Credentials missing, failing or rejected, a config file that cannot be used, or access denied (HTTP 401, or a 403 about the account or its IP address; a 403 about the domain itself, such as "The domain is expired.", is `api`) | 3 |
  | `not_found` | HTTP 404 | 4 |
  | `rate_limited` | HTTP 429, after the CLI's own retries | 5 |
  | `conflict` | The thing already exists (the API answers a duplicate DNS record with a 400 that says so), or HTTP 409, which the API uses for a reused idempotency key, or `dns undo` found the records changed since (`details.conflicts` lists them) | 1 |
  | `aborted` | A confirmation was declined or a prompt cancelled | 1 |
  | `network` | No HTTP response: a timeout, or a connection that failed | 1 |
  | `unavailable` | `domain check --exit-status` found a name that is not available, or `domain register` was given one; nothing failed | 1 |
  | `not_served` | `dns check --exit-status` found records the nameservers do not serve as listed; nothing failed | 1 |
  | `wait_incomplete` | `--wait` ended before every nameserver served a change that was made; `details` says what each still serves | 7 |
  | `api` | Any other failure: another API error, or a local one such as an unreadable file | 1 |

  `status` is the HTTP status, present only when the API answered. `message`
  and `hint` are for people. The other keys appear only when they apply:
  `details` holds structured detail (the raw response body for `namecom api`,
  the profile, username, endpoint and config file for a rejected
  `auth status`, with where each came from as `usernameSource`,
  `tokenSource` and so on), and `suggestions` the full command lines an unknown command
  was probably meant to be (`["namecom dns delete"]`). `idempotencyKey` is
  set when a write's outcome is unknown (exit 6): the `X-Idempotency-Key`
  the request carried.

`namecom api` is the one exception: it prints the API's response body exactly
as received (`{"domains": [...]}`, not `{"data": [...]}`). It exists to reach
endpoints namecom does not wrap and to show what the API itself says, and
reshaping the body would hide the very thing it was asked for. Its errors use
the envelope above, with the response body as `details`. `-o yaml`, `-o tsv`
and `-q` do not apply to it and are usage errors (exit 2); use `--jq` or
`--fields` to pick from the body.

## Exit codes

| Code | Meaning |
|---|---|
| `0` | Success |
| `1` | API or other runtime error, a confirmation declined or a prompt cancelled (Ctrl-C), or a name that is not available — found by `domain check --exit-status`, or given to `domain register` — or a record that is not served, found by `dns check --exit-status` |
| `2` | Usage error: an unknown command or flag, a wrong number of arguments, or an invalid value. Also a write with no terminal to confirm it and no `--yes` (`confirmation_required`), or one a profile limit refuses (`profile_limit`) |
| `3` | Authentication: credentials missing (an unknown profile included, named by `--profile` or `config use`), failing or rejected, a config file that cannot be read or written, or access denied (HTTP 401, or a 403 that is not about the domain itself — an expired domain's 403 exits 1) |
| `4` | Not found (HTTP 404) |
| `5` | Rate limited (HTTP 429), after the CLI's own retries |
| `6` | Write outcome unknown: a request that changes something got a 5xx, or timed out or lost its connection after it was sent, so it may or may not have been carried out — see [Idempotency keys](#idempotency-keys) |
| `7` | The change was made, but `--wait` ended (`--wait-timeout` or Ctrl-C) before every nameserver served it. Don't repeat the command |

With `--output json` or `yaml` — including the JSON default when piped — an
error is written to stderr as one document, an `error` object whose `type`
says which of these it is. See [JSON contract](#json-contract).

## Confirmations

Writes that are hard to undo ask first when run in a
terminal:

- deletes: `dns delete`, `email delete`, `url delete`, `vanity-ns delete`,
  `dnssec delete`
- anything that charges, refunds or moves a domain: `domain register`,
  `domain renew`, `transfer create`, `transfer internal-in`,
  `transfer cancel`, `transfer cancel-outbound`, `order refund`
- `domain set-ns`, `dnssec create`, `domain contacts set`, `domain lock off`,
  `domain privacy off`, `domain autorenew on` and `off`, and `domain update`
  making any of those three changes
- `email create` and `url create --host` when they would replace records
- `dns sync` and `dns undo` with changes to apply, `auth login` replacing a saved profile,
  and `namecom api` with any method but GET and HEAD

In a script or a pipe there is no one to ask, so these exit 2
(`confirmation_required`) until you pass `--yes`. The rest — the other
creates and updates, `dns import`, `domain lock on`, `domain privacy on`, `contact
resend`/`verify`, `auth logout`, `config use` — run without asking. Any
write can be previewed with `--dry-run`.

## Paging

A `list` prints one page: 1 to 1000 items with `--limit` (the
API's page size without it) from `--page`, filtered or not, and its footer —
`nextPage` in JSON, a line on stderr in TSV — says when there are more.
`--all` fetches every page, 1000 items a request, and so does `-q` without
`--page` or `--limit`.

## Rate limit

namecom paces itself to 10 requests a second (bursts of 5)
and retries a 429 with backoff, which leaves headroom under the API's limit
of 20 a second for the account. The limiter is per process: `xargs -P 8`
runs eight processes with eight limiters, which together send up to 80
requests a second, so the excess comes back as 429s and, once retries run
out, exit code 5. Prefer one process with many arguments, which is paced as
a whole:

```bash
namecom domain list --all -q | namecom domain check -                 # not xargs -P
namecom dns delete acme.io $(namecom dns list acme.io --type TXT -q) --yes
```

`domain renew` and `domain set-ns` take several domains too. For commands
that take one, run `xargs` without `-P` (one process
at a time); `-P 2` already reaches the account's limit, and anything else
using the same account shares it.

## Idempotency keys

Every `POST`, `PUT` and `DELETE` namecom sends carries an `X-Idempotency-Key`
header: a fresh key per request, or, with `--idempotency-key`, the key you
name for every write in that invocation. `PATCH` (`domain update`) carries
none.

When a write fails in a way that leaves its outcome unknown — the API
answered 5xx, or the request timed out or lost its connection after it was
sent — namecom exits `6` and names the key it used: in the hint
(`outcome unknown; re-run with --idempotency-key <key>`) and, in JSON mode,
as `error.idempotencyKey`. A `POST` is never retried on a 5xx, because the
server may already have done the work. Check whether the change was made;
if it was not, re-run the same command with `--idempotency-key <key>`.

`domain renew` and `domain set-ns` refuse the flag with several domains,
since a key names one request. Their errors say what was done; for a renewal,
the hint has the command that renews the rest and none twice.

`dns sync` is an exception too: it is not re-run with the key, since the next
run sends different requests, but simply run again. It plans from the live
zone, so a change that did land is not repeated. Its result document marks
the failed change `outcomeUnknown`, and its hint says to run sync again.

Whether the key prevents a duplicate depends on the endpoint. The Core API
declares the header on five operations:

| API operation | namecom command |
|---|---|
| `CreateDomain` | `domain register`, and the register `domain check` offers |
| `ProcessRefund` | `order refund` |
| `VerifyContact` | `contact verify` |
| `ResendContactVerificationEmail` | `contact resend` |
| `PurchasePrivacy` | none (`domain privacy on` uses a different endpoint) |

The API reference describes what a reused key does only for refunds: the
same key returns the original response instead of refunding again. For the
other four the header is declared but what the API does with it is not
documented. Every other write — DNS records, email and URL forwarding,
vanity nameservers, DNSSEC, transfers, renewals, nameserver and contact
changes — ignores it. Two `dns create` requests under one key made two
records in the sandbox. For those, check before you retry.

## Raw API requests

`namecom api` calls an endpoint namecom does not wrap, as `gh api` does.
```bash
namecom api /core/v1/domains/acme.io                      # the method defaults to GET
namecom api /core/v1/domains --paginate --jq '.domains[].domainName'   # every page as one list
namecom api POST /core/v1/domains/acme.io/records -f host=www -f type=A -f answer=1.2.3.4 -F ttl=300 --dry-run
namecom api PUT /core/v1/domains/acme.io/records/123 --input record.json --yes   # in a script, a write needs --yes
namecom api -X DELETE /core/v1/domains/acme.io/records/123 --dry-run
namecom api /core/v1/hello --include                      # status line and headers, then the body
namecom api /core/v1/domains -i --jq '.totalCount'       # headers as they came, then the filtered body
```

- The method is GET, or POST when you pass a body (`-f`, `-F`, `--data`,
  `--input`). Name it to send anything else.
- `-f key=value` sends a string; `-F` keeps numbers and `true`/`false`/`null`
  as JSON, and reads `@file`. With `-X GET` they are query parameters.
- `--paginate` fetches every page, 1000 items at a time, and prints them as
  one document. It stops at 100 pages unless you raise `--max-pages`.
- Anything but GET or HEAD is a write, and confirms like any other: pass
  `--yes` in a script, or `--dry-run` to see the request first.
- The response body prints exactly as the API sent it.

`namecom api --help` has the full rules.

## Global flags

| Flag | Default | Description |
|---|---|---|
| `-o, --output` | `table` in TTY, `json` otherwise | Output format: `table`, `json`, `yaml`, `tsv` |
| `--fields` | | Keep only these keys of each list item, or of the object, in this order — see [Picking fields, jq, and TSV](#picking-fields-jq-and-tsv) |
| `--jq` | | Filter the JSON output with a jq expression; strings print unquoted |
| `-q, --quiet` | | Script output: lists print one ID or name per line, creates the new ID, other writes nothing — see [Output formats](#output-formats) |
| `-y, --yes` | | Skip all confirmation prompts; required, when not in a terminal, for the writes that confirm — see [Confirmations](#confirmations) |
| `--dry-run` | | Print the request a write would send, without sending it — a JSON document in JSON mode. Reads are unaffected |
| `--profile` | | Use a named credential profile |
| `--sandbox` | | Target the sandbox API (`api.dev.name.com`) |
| `--base-url` | | Send requests to another API base URL, such as a local stub or a proxy (overrides `NAMECOM_BASE_URL`). Your credentials go wherever it points; a warning says so when it is not name.com |
| `--no-pager` | | Print a long list straight to the terminal, not through a pager |
| `--color` | `auto` | Colorize output: `auto`, `always`, `never` |
| `--wide` | | Keep every table column, even when the table is wider than the terminal |
| `--timeout` | `30s` | Total time budget for one API call, retries included |
| `--debug` | | Log HTTP requests/responses to stderr (token and auth codes redacted) |
| `--debug-file` | | Log HTTP requests/responses to a file (appends; useful as an audit log) |
| `--no-header` | | Omit the header row from table and TSV output |
| `--idempotency-key` | a fresh key per write | Pin every write in this invocation to one key, so re-running the same command after a failure can be recognized as a retry by endpoints that honor idempotency keys — see [Idempotency keys](#idempotency-keys) |
| `--username` | | API username (overrides config and `NAMECOM_USERNAME`) |
| `--token` | | API token (overrides config and `NAMECOM_TOKEN`) |
