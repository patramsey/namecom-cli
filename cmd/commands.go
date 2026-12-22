package cmd

import (
	"strconv"
	"strings"

	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// commandsCmd is `namecom commands` (#398): the command tree as data, so a
// program need not read some 90 help pages to learn it.
var commandsCmd = &cobra.Command{
	Use:   "commands [<command>...]",
	Short: "List every command as data: arguments, flags, and what it can do",
	Long: `List every command, or with words after it only those under that command or
group. It needs no credentials and sends nothing.

In JSON each has path, aliases, args, short, flags, and three booleans. They
say what the command can do in some of its uses, not what each run does:

  writes      It changes something: the account, or for auth and config the
              config file.
  confirms    It can ask for confirmation, and without a terminal needs --yes
              then: 'domain lock off' asks, 'domain lock on' does not.
  costsMoney  It can charge the account: at once, or later by turning
              auto-renewal on.

They describe a command run without a terminal, so 'domain check' is a read:
the registration it offers for an available name appears only in one.

A flag has name, shorthand, type, default, usage and required, the last four
where they apply. The type is string, strings, int, ints, float, bool or
duration; the plural ones take a comma-separated or repeated value. required
is true too where a terminal would be asked instead.

Global flags are not listed; 'namecom --help' has them.`,
	Example: `  namecom commands dns create
  namecom commands domain -o table
  namecom commands -q                                             # the names alone
  namecom commands --jq '.data[] | select(.costsMoney) | .path'`,
	ValidArgsFunction: completeCommands,
	RunE:              runCommands,
}

func init() {
	commandsCmd.GroupID = "utilities"
	cmdutil.MarkList(commandsCmd)
	rootCmd.AddCommand(commandsCmd)
}

// commandInfo is one command. Every key is always there, so a script can
// iterate over flags and aliases without testing for them.
type commandInfo struct {
	Path       string     `json:"path"` // without "namecom"
	Aliases    []string   `json:"aliases"`
	Args       string     `json:"args"` // "<domain> [<domain>...]", or ""
	Short      string     `json:"short"`
	Writes     bool       `json:"writes"`
	Confirms   bool       `json:"confirms"`
	CostsMoney bool       `json:"costsMoney"`
	Flags      []flagInfo `json:"flags"`
}

// flagInfo is one flag. Most of its keys do not apply to most flags, and
// there are several hundred, so those are left out.
type flagInfo struct {
	Name      string `json:"name"`
	Shorthand string `json:"shorthand,omitempty"`
	Type      string `json:"type"`
	Default   any    `json:"default,omitempty"` // of the flag's own type
	Usage     string `json:"usage"`
	Required  bool   `json:"required,omitempty"`
}

func runCommands(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	top := cmd.Root()
	for _, word := range args {
		next := findSubcommand(top, word)
		if next == nil || !next.IsAvailableCommand() {
			if top.SuggestionsMinimumDistance <= 0 {
				top.SuggestionsMinimumDistance = 2
			}
			path := strings.TrimSpace(cmd.CommandPath() + " " + commandPath(top))
			return cmdutil.UnknownCommand(word, path, top.SuggestionsFor(word))
		}
		top = next
	}

	infos := []commandInfo{}
	collectCommands(top, &infos)

	if out.QuietMode {
		paths := make([]string, len(infos))
		for i, c := range infos {
			paths[i] = c.Path
		}
		out.PrintQuiet(paths)
		return nil
	}
	switch out.Format {
	case output.FormatJSON:
		return out.JSONList(infos, nil, nil)
	case output.FormatYAML:
		return out.YAMLList(infos, nil, nil)
	}
	rows := make([][]string, len(infos))
	for i, c := range infos {
		rows[i] = []string{c.Path, c.Args, out.BoolBadge(c.Writes), out.BoolBadge(c.Confirms), out.BoolBadge(c.CostsMoney), c.Short}
	}
	out.Table([]string{"COMMAND", "ARGS", "WRITES", "CONFIRMS", "COSTS MONEY", "DESCRIPTION"}, rows, output.Identifier("COMMAND"))
	out.Count(len(infos), "command")
	return nil
}

// collectCommands appends c, or every command under it when it is a group.
// Groups, help topics and hidden commands do nothing to run, so they are left
// out.
func collectCommands(c *cobra.Command, infos *[]commandInfo) {
	if c.HasAvailableSubCommands() {
		for _, sub := range c.Commands() {
			if sub.IsAvailableCommand() {
				collectCommands(sub, infos)
			}
		}
		return
	}
	_, args, _ := strings.Cut(c.Use, " ")
	info := commandInfo{
		Path:       commandPath(c),
		Aliases:    append([]string{}, c.Aliases...),
		Args:       args,
		Short:      c.Short,
		Writes:     cmdutil.Kind(c) == cmdutil.KindWrite,
		Confirms:   cmdutil.Confirms(c),
		CostsMoney: cmdutil.CostsMoney(c),
		Flags:      []flagInfo{},
	}
	withoutHelp(c.LocalFlags()).VisitAll(func(f *pflag.Flag) {
		if !f.Hidden {
			info.Flags = append(info.Flags, describeFlag(f))
		}
	})
	*infos = append(*infos, info)
}

// commandPath is c's path without the root's name.
func commandPath(c *cobra.Command) string {
	return strings.TrimSpace(strings.TrimPrefix(c.CommandPath(), c.Root().CommandPath()))
}

func describeFlag(f *pflag.Flag) flagInfo {
	info := flagInfo{Name: f.Name, Shorthand: f.Shorthand, Usage: f.Usage,
		// Cobra's own mark, or the help's: some commands check a required
		// flag themselves, to ask for it in a terminal.
		Required: len(f.Annotations[cobra.BashCompOneRequiredFlag]) > 0 ||
			strings.Contains(f.Usage, "(required)") || strings.Contains(f.Usage, cmdutil.PromptedRequired),
	}
	switch t := f.Value.Type(); {
	case t == "stringArray", t == "stringSlice":
		info.Type = "strings"
	case strings.Contains(t, "int") && strings.HasSuffix(t, "Slice"):
		info.Type = "ints"
	case strings.Contains(t, "int"):
		info.Type = "int"
		if v, err := strconv.ParseInt(f.DefValue, 10, 64); err == nil && v != 0 {
			info.Default = v
		}
	case t == "float64":
		info.Type = "float"
		if v, err := strconv.ParseFloat(f.DefValue, 64); err == nil && v != 0 {
			info.Default = v
		}
	case t == "bool":
		info.Type = "bool"
		if f.DefValue == "true" {
			info.Default = true
		}
	default:
		info.Type = t
		if f.DefValue != "" {
			info.Default = f.DefValue
		}
	}
	return info
}

// completeCommands completes the words of a command path.
func completeCommands(c *cobra.Command, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
	top := c.Root()
	for _, word := range args {
		if top = findSubcommand(top, word); top == nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
	}
	var completions []cobra.Completion
	for _, sub := range top.Commands() {
		if sub.IsAvailableCommand() && strings.HasPrefix(sub.Name(), toComplete) {
			completions = append(completions, cobra.CompletionWithDesc(sub.Name(), sub.Short))
		}
	}
	return completions, cobra.ShellCompDirectiveNoFileComp
}
