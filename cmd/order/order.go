// Package order implements the `namecom order` command group.
package order

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	coreapigo "github.com/namedotcom/core-api-go"
	"github.com/patramsey/namecom-cli/cmd/cmdutil"
	"github.com/patramsey/namecom-cli/internal/api"
	"github.com/patramsey/namecom-cli/internal/output"
	"github.com/spf13/cobra"
)

// Cmd is the `namecom order` parent command.
var Cmd = &cobra.Command{
	Use:   "order",
	Short: "View purchase history and request refunds",
}

var (
	refundOrderID int32
	refundItemIDs []int32

	listAll    bool
	listDomain string
	listSince  string
	listUntil  string
	listStatus string
	listType   string
)

// orderItemTypes are the order item types --type completes: the ones the
// SDK names for ListOrdersRequest.Type ("e.g., 'registration', 'renewal',
// 'transfer', 'whois_privacy'"). It gives them as examples, not a closed
// list, so a value outside them is sent as given rather than refused.
var orderItemTypes = []string{"registration", "renewal", "transfer", "whois_privacy"}

// timestampNote is shared by `order list` and `order get`. name.com's order
// API returns timestamps about 6h behind real UTC (#134), most likely US
// Mountain local time, while labelling them Z. Domain timestamps are correct.
// The CLI does not shift them: the offset appears to follow daylight saving
// and could be fixed upstream at any time.
const timestampNote = `Note: name.com's order timestamps currently run several hours behind UTC
despite the "Z" suffix. An order placed near midnight UTC may show the
previous day's date.`

// listTimestampNote adds what the clock means for order list's date filters,
// which order get does not have: its help named --since and --until (#362).
const listTimestampNote = timestampNote + `

The --since/--until filters use the same clock, so an order placed near
midnight UTC can fall outside a date filter you would expect to include it.`

var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List orders",
	Long: `List orders, newest first, one page at a time. The filters narrow what the
API returns; they do not fetch more pages. The footer says when there are
more, and --all fetches every match.

` + listTimestampNote,
	Example: `  namecom order list                                   # most recent page
  namecom order list --all                             # full history (can be slow)
  namecom order list --since 2026-01-01                # orders from this year
  namecom order list --domain acme.io                  # orders for one domain
  namecom order list --status success
  namecom order list --type renewal                    # orders holding a renewal
  namecom order list --all -o json | jq '.data[].id'   # JSON output is wrapped in a "data" envelope`,
	Args: cmdutil.NoArgs,
	RunE: runList,
}

var getCmd = &cobra.Command{
	Use:     "get <id>",
	Short:   "Get an order by ID",
	Long:    "Get an order by ID.\n\n" + timestampNote,
	Example: `  namecom order get 12345`,
	Args:    cmdutil.ExactArgs(1),
	RunE:    runGet,
}

var refundCmd = &cobra.Command{
	Use:   "refund",
	Short: "Refund items of an order",
	Long: `Refund items of an order. The confirmation and --dry-run name what is
refunded and for how much, and refuse an item the order marks not
refundable. A refund cannot be undone; 'order get' shows which items can be
refunded.`,
	Example: `  namecom order refund --order-id 12345 --item-ids 67890

  # In a script, skip the confirmation:
  namecom order refund --order-id 12345 --item-ids 67890 --yes`,
	Args: refundArgs,
	RunE: runRefund,
}

// refundArgs is NoArgs, except that an order ID given as an argument —
// `order refund 12345`, as `order get 12345` takes it — gets the command
// rewritten with --order-id as the hint (#292). cobra.NoArgs reported it as
// an unknown command "12345".
//
// Any number of IDs gets the rewrite (#313): `order refund 12345 6789` fell
// back to "takes no arguments". The first is read as the order and the rest
// as its items, unless --order-id is given, when all of them are items.
func refundArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	for _, a := range args {
		if _, err := strconv.ParseInt(a, 10, 32); err != nil {
			return cmdutil.NoArgs(cmd, args)
		}
	}
	order, items := args[0], args[1:]
	msg := "order refund takes the order ID in --order-id, not as an argument"
	if cmd.Flags().Changed("order-id") {
		order, items = strconv.Itoa(int(refundOrderID)), args
		msg = "order refund takes item IDs in --item-ids, not as arguments"
	}
	for _, id := range refundItemIDs {
		items = append(items, strconv.Itoa(int(id)))
	}
	itemList := "<item-ids>"
	if len(items) > 0 {
		itemList = strings.Join(items, ",")
	}
	return cmdutil.NewUsageErrorHint(errors.New(msg),
		fmt.Sprintf("run '%s --order-id %s --item-ids %s'", cmd.CommandPath(), order, itemList))
}

func init() {
	cmdutil.AddPageFlags(listCmd, &listAll, &listPage, &listLimit, "orders")
	listCmd.Flags().StringVar(&listDomain, "domain", "", "filter by domain name (supports * wildcard)")
	listCmd.Flags().StringVar(&listSince, "since", "", "filter orders created on or after this date (YYYY-MM-DD, or 30d for 30 days ago); name.com's order clock runs hours behind UTC")
	listCmd.Flags().StringVar(&listUntil, "until", "", "filter orders created on or before this date (YYYY-MM-DD, or 30d for 30 days ago); name.com's order clock runs hours behind UTC")
	listCmd.Flags().StringVar(&listStatus, "status", "", "filter by status: "+strings.Join(cmdutil.OrderStatuses, ", "))
	cmdutil.CompleteFlagValues(listCmd, "status", cmdutil.OrderStatuses)
	listCmd.Flags().StringVar(&listType, "type", "", "only orders holding an item of this type, such as "+strings.Join(orderItemTypes, ", "))
	cmdutil.CompleteFlagValues(listCmd, "type", orderItemTypes)

	refundCmd.Flags().Int32Var(&refundOrderID, "order-id", 0, "order ID (required)")
	refundCmd.Flags().Int32SliceVar(&refundItemIDs, "item-ids", nil, "comma-separated order item IDs (required)")
	_ = refundCmd.MarkFlagRequired("order-id")
	_ = refundCmd.MarkFlagRequired("item-ids")

	cmdutil.GroupCmd(Cmd)
	cmdutil.MarkWrite(refundCmd)
	cmdutil.MarkConfirms(refundCmd)
	cmdutil.SetResult(refundCmd, output.KeysOf(coreapigo.RefundResponse{})...)
	Cmd.AddCommand(listCmd, getCmd, refundCmd)
}

var listPage, listLimit int

func runList(cmd *cobra.Command, _ []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)

	now := time.Now()
	var since, last string
	var err error
	if listSince != "" {
		if since, err = cmdutil.DateArg(listSince, "since", cmdutil.Past, now); err != nil {
			return err
		}
	}
	// The API treats createDateEnd as exclusive — midnight at the start of the
	// date — so --until, documented as "on or before", sends the next day.
	// DateArg returns only YYYY-MM-DD, so there is no time of day to keep.
	var until string
	if listUntil != "" {
		if last, err = cmdutil.DateArg(listUntil, "until", cmdutil.Past, now); err != nil {
			return err
		}
		d, _ := time.Parse("2006-01-02", last)
		until = d.AddDate(0, 0, 1).Format("2006-01-02")
	}
	if err := cmdutil.ValidDateRange(since, "since", last, "until"); err != nil {
		return err
	}

	// --status bogus is not rejected by the API, only ignored, so it listed
	// every order (#281).
	if listStatus != "" {
		listStatus = strings.ToLower(listStatus)
		if err := cmdutil.ValidOneOf("status", listStatus, cmdutil.OrderStatuses); err != nil {
			return err
		}
	}
	itemType := strings.ToLower(strings.TrimSpace(listType))
	if cmd.Flags().Changed("type") && itemType == "" {
		return cmdutil.NewUsageError(errors.New("--type must not be empty"))
	}
	// A filter does not make the list page fully (#281): see cmdutil.ListPaging.
	paging, err := cmdutil.ListPaging(cmd, listAll, listPage, listLimit)
	if err != nil {
		return err
	}

	spin := out.StartSpinner("Fetching orders…")
	page := listPage
	var orders []*coreapigo.Order
	var hasMore bool
	var nextPage int
	var lastResult *coreapigo.ListOrdersResponse
	// Newest first. The API defaults to ascending, so without this the first
	// page of a long history was its oldest orders and anything recent — the
	// orders people look for, and the ones `order refund` can still act on —
	// sat behind every other page.
	dir := "desc"
	for {
		req := &coreapigo.ListOrdersRequest{Page: &page, Dir: &dir, PerPage: paging.PerPage}
		if listDomain != "" {
			req.DomainName = &listDomain
		}
		if since != "" {
			req.CreateDateStart = &since
		}
		if until != "" {
			req.CreateDateEnd = &until
		}
		if listStatus != "" {
			s := coreapigo.ListOrdersRequestOrderStatus(listStatus)
			req.OrderStatus = &s
		}
		if itemType != "" {
			req.Type = &itemType
		}
		result, err := client.SDK().Orders.ListOrders(cmd.Context(), req)
		if page == listPage && cmdutil.PageOutOfRange(page, err) {
			lastResult = &coreapigo.ListOrdersResponse{}
			break
		}
		if err != nil {
			spin.Stop()
			return api.FromSDKError(err)
		}
		// Past the end, the API answers with page 1 again: an empty page.
		if page == listPage && cmdutil.PastLastPage(page, paging.PerPage, len(result.Orders), result.TotalCount, result.LastPage) {
			lastResult = &coreapigo.ListOrdersResponse{}
			break
		}
		orders = append(orders, cmdutil.NonNil(result.Orders)...)
		lastResult = result
		next, ok := cmdutil.NextPage(page, result.NextPage, result.LastPage)
		if !ok {
			break
		}
		if !paging.All {
			hasMore, nextPage = true, next
			break
		}
		page = next
		spin.Update(fmt.Sprintf("Fetching orders… (page %d, %d so far)", page, len(orders)))
	}
	spin.Stop()

	if out.QuietMode {
		ids := make([]string, 0, len(orders))
		for _, o := range orders {
			if o.ID != nil {
				ids = append(ids, strconv.Itoa(*o.ID))
			}
		}
		out.PrintQuiet(ids)
		if hasMore {
			cmdutil.QuietMorePages(out, nextPage)
		}
		return nil
	}

	foot := cmdutil.Page("order", listPage, len(orders), paging.All, paging.PerPage, lastResult.From, lastResult.To, lastResult.TotalCount, nextPage)
	if hasMore {
		foot.Notes = []string{"newest first"}
		foot.Narrow = narrowFlags(cmd)
	}
	switch out.Format {
	case output.FormatJSON:
		out.ListFooter(foot) // for a table --fields prints
		var np *int32
		if hasMore {
			np = cmdutil.Int32Page(lastResult.NextPage)
		}
		return out.JSONList(orders, np, cmdutil.ListTotal(listPage, lastResult.TotalCount))
	case output.FormatYAML:
		out.ListFooter(foot) // for the warning that there is more
		var np *int32
		if hasMore {
			np = cmdutil.Int32Page(lastResult.NextPage)
		}
		return out.YAMLList(orders, np, cmdutil.ListTotal(listPage, lastResult.TotalCount))
	default:
		if len(orders) == 0 {
			cmdutil.EmptyPage(out, listPage, orderHeaders, "order", "")
			return nil
		}
		orderTable(out, orders)
		out.ListFooter(foot)
	}
	return nil
}

// narrowFlags names the order list filters not already given, for the
// footer of a list with more pages: "--since, --domain or --status". It
// suggested all three even when they were set.
func narrowFlags(cmd *cobra.Command) string {
	var flags []string
	for _, f := range []string{"since", "domain", "status"} {
		if !cmd.Flags().Changed(f) {
			flags = append(flags, "--"+f)
		}
	}
	switch len(flags) {
	case 0:
		return ""
	case 1:
		return flags[0]
	}
	return strings.Join(flags[:len(flags)-1], ", ") + " or " + flags[len(flags)-1]
}

func runGet(cmd *cobra.Command, args []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)

	id, err := parseID(args[0])
	if err != nil {
		return err
	}

	stop := out.Spin("Fetching order…")
	o, err := client.SDK().Orders.GetOrder(cmd.Context(), &coreapigo.GetOrderRequest{OrderID: int(id)})
	stop()
	if cmdutil.IsNotFound(err) {
		return cmdutil.NotFound(err, fmt.Sprintf("order %d not found", id), "run 'namecom order list' to see your orders")
	}
	if err != nil {
		return err
	}
	if err := cmdutil.RequireField("the order ID", o.ID); err != nil {
		return err
	}
	o.OrderItems = cmdutil.NonNil(o.OrderItems)

	// Quiet prints the order ID from the response.
	if out.QuietMode {
		out.Quiet(strconv.Itoa(*o.ID))
		return nil
	}

	switch out.Format {
	case output.FormatJSON:
		return out.JSON(o)
	case output.FormatYAML:
		return out.YAML(o)
	case output.FormatTSV:
		// One object is field<TAB>value rows, the -o json keys, with the
		// items as a JSON array in the orderItems cell. It printed the order
		// as a list row, then the items as a second table in the same
		// stream, which with --no-header could not be told apart.
		return out.TSVObject(o)
	default:
		orderTable(out, []*coreapigo.Order{o})
		// Show the line items. Their IDs are the required input to
		// `order refund --item-ids`, and sharing list's renderer meant a single
		// order rendered exactly like a list row — leaving no way to discover
		// them without dropping to `-o json | jq`.
		if len(o.OrderItems) > 0 {
			out.Table(
				[]string{"ITEM ID", "NAME", "REFUNDABLE", "PRICE", "TYPE"},
				orderItemRows(out, o.OrderItems, o.Currency),
				output.Identifier("ITEM ID"),
				output.Essential("NAME"),
			)
			// Suggested only when there is something to refund: it was shown
			// for an order whose only item could not be refunded (#235).
			if ids := refundableIDs(o.OrderItems); len(ids) > 0 {
				out.Hint("Run 'namecom order refund --order-id " +
					strconv.Itoa(derefInt(o.ID)) + " --item-ids " + strings.Join(ids, ",") + "' to refund the refundable " +
					output.PluralNoun(len(ids), "item"))
			}
		}
	}
	return nil
}

func runRefund(cmd *cobra.Command, _ []string) error {
	out := cmdutil.Out(cmd)
	client := cmdutil.APIClient(cmd)
	// Repeated IDs are dropped, keeping first-seen order. Sent as given, the
	// API refunds the first copy and reports the second "failed" (already
	// refunded), so a refund that worked exited 1. Done before the body is
	// built, so the --dry-run preview and the prompt show what is sent.
	itemIDs := make([]int, 0, len(refundItemIDs))
	seen := make(map[int]bool, len(refundItemIDs))
	var dropped []string
	for _, id := range refundItemIDs {
		n := int(id)
		if seen[n] {
			if !slices.Contains(dropped, strconv.Itoa(n)) {
				dropped = append(dropped, strconv.Itoa(n))
			}
			continue
		}
		seen[n] = true
		itemIDs = append(itemIDs, n)
	}
	if len(dropped) > 0 {
		out.Warn("ignoring duplicate item " + output.PluralNoun(len(dropped), "ID") + ": " + strings.Join(dropped, ", "))
	}

	body := coreapigo.RefundRequest{
		OrderID:      int(refundOrderID),
		OrderItemIDs: itemIDs,
	}

	// The prompt names what is refunded and for how much, which takes the
	// order. It is fetched only when the question will be asked — --yes
	// answers it unseen, and without a terminal there is no one to ask, so
	// the command stops at needing --yes — and for a dry run, which never
	// asks but fails, as the refund would, for an order or item that is not
	// there rather than previewing it (#326).
	//
	// The same read gives the dry run what it previews beside the body —
	// each item and the total (#382) — and refuses an item the order marks
	// not refundable, before anything is sent. With --yes or no terminal the
	// order is not read, and the API answers for such an item.
	prompt := refundFallbackPrompt(body)
	var preview *output.Refund
	if cmdutil.IsDryRun(cmd) || (!cmdutil.IsYes(cmd) && output.IsInteractive()) {
		var err error
		if prompt, preview, err = refundPrompt(cmd, body); err != nil {
			return err
		}
	}

	// The preview is the body itself. It previously printed a hand-rolled
	// "orderId=… itemIds=…" line beside a nil body, so the preview was a
	// paraphrase of the request rather than the request. Nothing here is
	// secret, and a refund is worth seeing exactly as it will be sent.
	//
	// The root --idempotency-key (or an auto-generated one) is applied by the
	// shared transport, not per call; no per-command flag is needed or wanted
	// here.
	var result *coreapigo.RefundResponse
	sent, err := cmdutil.RunWrite(cmd, cmdutil.Write[coreapigo.RefundRequest]{
		Method: "POST",
		Path:   "/core/v1/refund",
		Body:   body,
		Prompt: prompt,
		Refund: preview,
	}, func(ctx context.Context, body coreapigo.RefundRequest) error {
		var err error
		result, err = client.SDK().Refunds.ProcessRefund(ctx, &body)
		if r := conflictRefundResult(err); r != nil {
			result = r
			return nil
		}
		return api.FromSDKError(err)
	})
	if err != nil || !sent {
		return err
	}

	// The call succeeding says nothing about each item: the API returns 200
	// with per-item "failed" or "canceled" results (outside the grace period,
	// for one), and counting len(Results) reported those as refunded.
	var refunded, failed int
	var problems []string
	for _, r := range result.Results {
		if r == nil {
			continue
		}
		switch r.OrderItemStatus {
		case coreapigo.RefundItemResultOrderItemStatusRefunded:
			refunded++
			continue
		case coreapigo.RefundItemResultOrderItemStatusFailed, coreapigo.RefundItemResultOrderItemStatusCanceled:
			failed++
		}
		// Anything else ("initialized", or a status this build does not know)
		// is not confirmed as refunded, so it is reported but not counted as a
		// failure.
		msg := fmt.Sprintf("item %d: refund %s", r.OrderItemID, r.OrderItemStatus)
		if r.OrderItemStatus == "" {
			msg = fmt.Sprintf("item %d: refund status not reported", r.OrderItemID)
		}
		if r.Message != nil && *r.Message != "" {
			msg += " — " + *r.Message
		}
		problems = append(problems, msg)
	}

	switch {
	case out.QuietMode:
		// Nothing on stdout, but which items failed is still worth saying.
		for _, p := range problems {
			out.Warn(p)
		}
	case out.Format == output.FormatJSON:
		if err := out.JSON(result); err != nil {
			return err
		}
	case out.Format == output.FormatYAML:
		if err := out.YAML(result); err != nil {
			return err
		}
	case out.Format == output.FormatTSV:
		// The result's keys, as JSON has them, whatever was refunded.
		if err := out.TSVObject(result); err != nil {
			return err
		}
		for _, p := range problems {
			out.Warn(p)
		}
	default:
		if refunded > 0 {
			out.Success(fmt.Sprintf("Refunded %s for %s", output.Money(result.TotalRefundAmount), output.Plural(refunded, "item")))
		}
		for _, p := range problems {
			out.Warn(p)
		}
	}
	if failed > 0 {
		// Exit 1: the request was valid and authorized, the API declined part
		// of it — a runtime outcome, not a usage or credential problem.
		verb := "were"
		if failed == 1 {
			verb = "was"
		}
		return fmt.Errorf("%d of %s %s not refunded", failed, output.Plural(len(result.Results), "item"), verb)
	}
	return nil
}

// refundPrompt is the confirmation for body, naming each item and the total:
// "Refund $35.98 for acme.io registration (order 2142141, item 1)? This
// cannot be undone." It read "Refund order 2142141, items [1]?" — a Go slice,
// and neither the product nor the amount (#235).
//
// An order that does not exist fails here, before the question, as does an
// item ID the order does not have. Any other failure to fetch the order falls
// back to the prompt without names: the lookup only words the question, and
// should not stand between the user and a refund; it returns no preview.
//
// An item the order marks not refundable fails here too (#382): the API
// would decline it, and a dry run that previewed it as a refund misled.
// The preview is what --dry-run shows beside the body.
func refundPrompt(cmd *cobra.Command, body coreapigo.RefundRequest) (string, *output.Refund, error) {
	out := cmdutil.Out(cmd)
	stop := out.Spin("Fetching order…")
	o, err := cmdutil.APIClient(cmd).SDK().Orders.GetOrder(cmd.Context(), &coreapigo.GetOrderRequest{OrderID: body.OrderID})
	stop()
	if cmdutil.IsNotFound(err) {
		return "", nil, cmdutil.NotFound(err, fmt.Sprintf("order %d not found", body.OrderID), "run 'namecom order list' to see your orders")
	}
	if err != nil || o == nil {
		return refundFallbackPrompt(body), nil, nil
	}

	byID := make(map[int]*coreapigo.OrderItem, len(o.OrderItems))
	for _, it := range o.OrderItems {
		if it != nil {
			byID[it.ID] = it
		}
	}
	var total float64
	descs := make([]string, 0, len(body.OrderItemIDs))
	items := make([]output.RefundItem, 0, len(body.OrderItemIDs))
	for _, id := range body.OrderItemIDs {
		it, ok := byID[id]
		if !ok {
			return "", nil, cmdutil.NewUsageError(fmt.Errorf("order %d has no item %d — run 'namecom order get %d' to see its items",
				body.OrderID, id, body.OrderID))
		}
		total += it.Price
		desc := "item " + strconv.Itoa(id)
		if it.Name != nil && *it.Name != "" {
			desc = *it.Name
		}
		if it.Type != "" {
			desc += " " + strings.ReplaceAll(it.Type, "_", " ")
		}
		if !it.IsRefundable {
			return "", nil, cmdutil.NewUsageError(fmt.Errorf("item %d of order %d (%s) is not refundable — run 'namecom order get %d' to see which items are",
				id, body.OrderID, desc, body.OrderID))
		}
		descs = append(descs, desc)
		ri := output.RefundItem{ID: id, Type: it.Type, Amount: it.Price}
		if it.Name != nil {
			ri.Name = *it.Name
		}
		items = append(items, ri)
	}
	amount := formatAmount(total, o.Currency)
	preview := &output.Refund{
		Total: total, Items: items,
		Summary: fmt.Sprintf("%s for %s (order %d, %s)", amount, strings.Join(descs, ", "), body.OrderID, itemList(body.OrderItemIDs)),
	}
	if o.Currency != nil {
		preview.Currency = *o.Currency
	}
	return "Refund " + preview.Summary + "? This cannot be undone.", preview, nil
}

// refundFallbackPrompt is the refund confirmation without the order's
// details: "Refund order 2142141, items 1, 2? This cannot be undone."
func refundFallbackPrompt(body coreapigo.RefundRequest) string {
	return fmt.Sprintf("Refund order %d, %s? This cannot be undone.", body.OrderID, itemList(body.OrderItemIDs))
}

// itemList is "item 1" or "items 1, 2".
func itemList(ids []int) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = strconv.Itoa(id)
	}
	return output.PluralNoun(len(ids), "item") + " " + strings.Join(s, ", ")
}

// conflictRefundResult recovers the refund result from a 409. When every item
// fails the API answers 409 rather than 200, with the same per-item body, and
// treating that as a plain API error printed the raw JSON instead of each
// item's reason. A 409 without results — an idempotency-key conflict, say —
// returns nil and stays an ordinary API error.
func conflictRefundResult(err error) *coreapigo.RefundResponse {
	conflict, ok := errors.AsType[*coreapigo.ConflictError](err)
	if !ok || conflict.Body == nil {
		return nil
	}
	raw, err := json.Marshal(conflict.Body)
	if err != nil {
		return nil
	}
	var r coreapigo.RefundResponse
	if err := json.Unmarshal(raw, &r); err != nil || len(r.Results) == 0 {
		return nil
	}
	return &r
}

// formatAmount renders a monetary value in the order's currency. Orders can be
// placed in non-USD currencies ('USD', 'CNY'), so a bare "$" would misreport
// them. USD keeps the familiar symbol; anything else is suffixed with its code
// rather than guessing at a symbol we may not have.
func formatAmount(amount float64, currency *string) string {
	if currency == nil || *currency == "" || strings.EqualFold(*currency, "USD") {
		return output.Money(amount)
	}
	return output.Decimal(amount) + " " + strings.ToUpper(*currency)
}

// tsvAmount is formatAmount for TSV: the plain number ("47.97", no "$" and
// no thousands separator), as -o json has it (#364). A currency other than
// USD keeps its code after the number, since there is no column for it.
func tsvAmount(amount float64, currency *string) string {
	s := strconv.FormatFloat(amount, 'f', 2, 64)
	if currency == nil || *currency == "" || strings.EqualFold(*currency, "USD") {
		return s
	}
	return s + " " + strings.ToUpper(*currency)
}

// refundableIDs lists the IDs of the items a refund can be requested for.
func refundableIDs(items []*coreapigo.OrderItem) []string {
	var ids []string
	for _, it := range items {
		if it != nil && it.IsRefundable {
			ids = append(ids, strconv.Itoa(it.ID))
		}
	}
	return ids
}

func derefInt(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

// orderItemRows renders an order's line items. Item IDs are what
// `order refund --item-ids` consumes, and IsRefundable says whether a refund
// is even possible — so both belong in the default view.
func orderItemRows(out *output.Config, items []*coreapigo.OrderItem, currency *string) [][]string {
	rows := make([][]string, 0, len(items))
	for _, it := range items {
		name := ""
		if it.Name != nil {
			name = *it.Name
		}
		rows = append(rows, []string{
			strconv.Itoa(it.ID),
			name,
			out.BoolBadge(it.IsRefundable),
			formatAmount(it.Price, currency),
			it.Type,
		})
	}
	return rows
}

// orderHeaders are the columns orderRows fills, most important first, since
// a narrow terminal drops columns from the right. ID leads: it is what
// `order get` and `order refund` take, and last it was the first column a
// 70-column terminal hid, while TYPE stayed (#364).
var orderHeaders = []string{"ID", "DATE", "DOMAIN(S)", "TOTAL", "STATUS", "TYPE"}

// orderTable renders orders with orderHeaders. ID is never shortened, and
// DOMAIN(S) is never dropped: it is the column that says what each order was
// for.
func orderTable(out *output.Config, orders []*coreapigo.Order) {
	out.Table(orderHeaders, orderRows(out, orders), output.Identifier("ID"), output.Essential("DOMAIN(S)"))
}

// orderRows lays out orders under orderHeaders. The table showed only ID,
// STATUS, DATE and TOTAL, though every order carries its items' names and
// types, so a history read as a list of amounts with nothing to say what
// they bought (#235).
func orderRows(out *output.Config, orders []*coreapigo.Order) [][]string {
	rows := make([][]string, 0, len(orders))
	for _, o := range orders {
		id := ""
		if o.ID != nil {
			id = out.Dim(strconv.Itoa(*o.ID))
		}
		status := ""
		if o.Status != nil {
			status = out.StatusBadge(*o.Status)
		}
		date := ""
		if o.CreateDate != nil {
			date = out.Dim(orderDate(*o.CreateDate))
		}
		total := ""
		if o.FinalAmount != nil {
			total = formatAmount(*o.FinalAmount, o.Currency)
			if out.Format == output.FormatTSV {
				total = tsvAmount(*o.FinalAmount, o.Currency)
			}
		}
		names, types := orderSummary(o.OrderItems, out.Format == output.FormatTSV)
		rows = append(rows, []string{id, date, names, total, status, types})
	}
	return rows
}

// orderSummary describes an order's items in two cells: the first item's
// name with a count of the other names ("acme.io +2"), and the distinct item
// types ("registration, whois_privacy"). A name or type repeated across items
// — a registration and its privacy for one domain — is counted once. With
// all, every name is listed instead ("acme.io, acme.dev"): TSV carries the
// values, not a summary for reading (#364).
func orderSummary(items []*coreapigo.OrderItem, all bool) (names, types string) {
	var ns, ts []string
	for _, it := range items {
		if it == nil {
			continue
		}
		if it.Name != nil && *it.Name != "" && !slices.Contains(ns, *it.Name) {
			ns = append(ns, *it.Name)
		}
		if it.Type != "" && !slices.Contains(ts, it.Type) {
			ts = append(ts, it.Type)
		}
	}
	if all {
		return strings.Join(ns, ", "), strings.Join(ts, ", ")
	}
	if len(ns) > 0 {
		names = ns[0]
		if len(ns) > 1 {
			names += fmt.Sprintf(" +%d", len(ns)-1)
		}
	}
	return names, strings.Join(ts, ", ")
}

func parseID(s string) (int32, error) {
	n, ok := cmdutil.PositiveID(s)
	if !ok {
		return 0, cmdutil.NewUsageError(fmt.Errorf("invalid order ID %q: must be a positive whole number", s))
	}
	return n, nil
}

// orderDate prints an order's creation time as YYYY-MM-DD, the form every other
// command uses, rather than the API's raw RFC 3339 timestamp. A value that does
// not parse is shown as-is rather than hidden.
func orderDate(s string) string {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Format("2006-01-02")
	}
	return s
}
