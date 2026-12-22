package cmd

import "github.com/spf13/cobra"

// environmentCmd is the `namecom help environment` topic (#237). The
// variables were documented only in the README, and --sandbox did not name
// its own. TestEnvironmentTopic fails when a NAMECOM_* variable read anywhere
// in the source is missing from it.
//
// It has no Run, which makes it a help topic: `namecom help environment` and
// `namecom environment` both print it, and root help lists it under "Help
// Topics" rather than with the commands.
var environmentCmd = &cobra.Command{
	Use:   "environment",
	Short: "Environment variables namecom reads",
	Long: `Environment variables namecom reads. A flag beats its variable, and a variable
beats the config file.

  NAMECOM_USERNAME            API username. --username overrides it.
  NAMECOM_TOKEN               API token. --token overrides it.
  NAMECOM_PROFILE             Profile to use from the config file. --profile
                              overrides it.
  NAMECOM_SANDBOX             true for the sandbox API (api.dev.name.com), false
                              for production, whatever the profile says.
                              --sandbox overrides it. Accepts true/false, yes/no,
                              on/off and 1/0; anything else is an error.
  NAMECOM_READ_ONLY           true refuses every change to the account, whatever
                              the credentials. It only adds: false, or unset,
                              leaves a profile's read_only on. Takes the same
                              values as NAMECOM_SANDBOX.
  NAMECOM_CONFIG              Config file to use instead of the default location.
                              When it is set, no other location is read. On
                              macOS and Linux a config other users can write is
                              refused, as its token_cmd runs as you; Windows
                              does no such check (ACLs are not inspected), so
                              keep it where only you can write it.
  NAMECOM_BASE_URL            API base URL, for a local stub or a proxy.
                              --base-url overrides it. Your credentials are sent
                              to whatever it names, and a warning says so when
                              that is not name.com.
  NAMECOM_STATE_DIR           Directory for the record of DNS changes that
                              'dns history' lists and 'dns undo' reverts. The
                              default is namecom under ~/.local/state or
                              $XDG_STATE_HOME on Linux, ~/Library/Application
                              Support on macOS and %LocalAppData% on Windows.
                              It holds DNS records, never credentials.
  NAMECOM_PAGER               Pager for a list longer than the terminal, instead
                              of PAGER. It runs as a shell command, so
                              "less -S" works, and so would anything else: set
                              it only to a command you trust. Empty or cat
                              turns paging off, as --no-pager does.
  NAMECOM_NO_UPDATE_NOTIFIER  Set to 1 to never print the new-release notice.

NAMECOM_USERNAME and NAMECOM_TOKEN are enough on their own: no config file or
profile is needed, which suits CI. 'namecom config show' and 'namecom auth
status' say where each value came from.

The selected profile's read_only and max_price apply even when the username
and token come from flags or variables. Another profile has its own limits.

Other variables:

  NO_COLOR                    Set to any non-empty value to turn colour off.
                              --color overrides it.
  CLICOLOR_FORCE              Set to 1 to keep colour on when output is not a
                              terminal. --color overrides it.
  PAGER                       The pager when NAMECOM_PAGER is not set. With
                              neither, it is less if that is installed (never
                              on Windows).
  LESS                        less's options. When it is not set, less gets FRX,
                              as git gives it: quit if the list fits, keep
                              colour, leave the list on screen.
  BROWSER                     The browser 'namecom open' starts.

Only a table a list command prints to a terminal is paged: never a pipe, -q,
--jq or another -o, nor when TERM is dumb.

Run 'namecom auth status' to see which config file and profile are in use.
To save a profile without a terminal, pipe the token to 'namecom auth login
--username <name> --with-token'.`,
}

func init() {
	rootCmd.AddCommand(environmentCmd)
}
