package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/provider"
)

func (r *runner) runAccounts(ctx context.Context, args []string) error {
	sub, subArgs, err := r.consumeGroupSubcommand(args, "accounts", accountsHelpText())
	if err != nil {
		return err
	}
	switch sub {
	case "list":
		return r.runAccountsList(ctx, subArgs)
	case "get":
		return r.runAccountsGet(ctx, subArgs)
	case "dirs":
		return r.runAccountsDirs(ctx, subArgs)
	case "probe":
		return r.runAccountsProbe(ctx, subArgs)
	default:
		return newUsageError("未知 accounts 子命令 %q；运行 `115deck accounts --help` 查看用法", sub)
	}
}

func (r *runner) runAccountsList(ctx context.Context, args []string) error {
	fs := r.newFlagSet("accounts list")
	if err := r.parseSubcommandFlags(fs, args, accountsHelpText()); err != nil {
		return err
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}

	var resp struct {
		Items []accounts.AccountView `json:"items"`
	}
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/accounts", nil, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "暂无 115 账号。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tNAME\tSTATUS\tCHANNEL\tROUTING\tSPACE\tRISK")
	for _, acc := range resp.Items {
		space := "-"
		if acc.SpaceTotal > 0 || acc.SpaceUsed > 0 {
			space = fmt.Sprintf("%s / %s", formatBytes(acc.SpaceUsed), formatBytes(acc.SpaceTotal))
		}
		riskState := "normal"
		if acc.Risk.Paused || acc.Status == provider.StatusRiskPaused {
			riskState = "circuit_open"
			reason := acc.RiskReason
			if reason == "" {
				reason = acc.Risk.Reason
			}
			if reason != "" {
				riskState += " (" + truncateRunes(reason, 32) + ")"
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			acc.ID,
			fallbackDash(acc.Name),
			string(acc.Status),
			fallbackDash(string(acc.ActiveChannel)),
			fallbackDash(string(acc.RoutingMode)),
			space,
			riskState,
		)
	}
	return tw.Flush()
}

func (r *runner) runAccountsGet(ctx context.Context, args []string) error {
	fs := r.newFlagSet("accounts get")
	var id string
	fs.StringVar(&id, "id", "", "账号 ID（必填）")
	if err := r.parseSubcommandFlags(fs, args, accountsHelpText()); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return newUsageError("`115deck accounts get` 必须提供 --id <account_id>")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	var resp struct {
		Account accounts.AccountView `json:"account"`
	}
	path := "/api/v1/accounts/" + url.PathEscape(id)
	if _, err := client.DoJSON(ctx, http.MethodGet, path, nil, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}

	acc := resp.Account
	space := "-"
	if acc.SpaceTotal > 0 || acc.SpaceUsed > 0 {
		space = fmt.Sprintf("%s / %s", formatBytes(acc.SpaceUsed), formatBytes(acc.SpaceTotal))
	}
	riskDesc := "normal"
	if acc.Risk.Paused || acc.Status == provider.StatusRiskPaused {
		until := acc.RiskPausedUntil
		if until == nil {
			until = acc.Risk.PausedUntil
		}
		reason := acc.RiskReason
		if reason == "" {
			reason = acc.Risk.Reason
		}
		riskDesc = fmt.Sprintf("circuit_open (until=%s reason=%s)", formatTime(until), fallbackDash(reason))
	}
	printKV(r.io.Stdout, [][2]string{
		{"ID", acc.ID},
		{"Name", fallbackDash(acc.Name)},
		{"115 User ID", fallbackDash(acc.UserID115)},
		{"Status", string(acc.Status)},
		{"Routing Mode", string(acc.RoutingMode)},
		{"Active Channel", fallbackDash(string(acc.ActiveChannel))},
		{"Degraded", formatBool(acc.Degraded)},
		{"Space", space},
		{"OpenAPI", fmt.Sprintf("configured=%s status=%s", formatBool(acc.OpenAPI.Configured), fallbackDash(acc.OpenAPI.RefreshStatus))},
		{"Cookie", fmt.Sprintf("configured=%s channel=%s status=%s", formatBool(acc.Cookie.Configured), fallbackDash(acc.Cookie.ClientChannel), fallbackDash(acc.Cookie.RefreshStatus))},
		{"Risk", riskDesc},
		{"Capabilities", fmt.Sprintf("list_dir=%s upload=%s download_url=%s offline_task=%s export_dir=%s",
			formatBool(acc.Capabilities.ListDir),
			formatBool(acc.Capabilities.UploadInit),
			formatBool(acc.Capabilities.DownloadURL),
			formatBool(acc.Capabilities.OfflineTask),
			formatBool(acc.Capabilities.ExportDir),
		)},
		{"Last Probed", formatTime(acc.LastProbedAt)},
	})
	return nil
}

func (r *runner) runAccountsDirs(ctx context.Context, args []string) error {
	fs := r.newFlagSet("accounts dirs")
	var (
		accountID string
		cid       string
		offset    int64
		limit     int64
		onlyDirs  bool
	)
	fs.StringVar(&accountID, "account", "", "账号 ID（必填）")
	fs.StringVar(&cid, "cid", "0", "远端目录 CID（默认 0）")
	fs.Int64Var(&offset, "offset", 0, "分页偏移量（默认 0）")
	fs.Int64Var(&limit, "limit", 100, "每页条数（默认 100）")
	fs.BoolVar(&onlyDirs, "only-dirs", false, "仅返回子目录")
	if err := r.parseSubcommandFlags(fs, args, accountsHelpText()); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return newUsageError("`115deck accounts dirs` 必须提供 --account <id>")
	}
	if offset < 0 {
		return newUsageError("--offset 必须 >= 0")
	}
	if limit <= 0 {
		return newUsageError("--limit 必须 > 0")
	}
	cid = strings.TrimSpace(cid)
	if cid == "" {
		cid = "0"
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("cid", cid)
	q.Set("offset", strconv.FormatInt(offset, 10))
	q.Set("limit", strconv.FormatInt(limit, 10))
	if onlyDirs {
		q.Set("only_dirs", "true")
	}

	var resp provider.DirListing
	path := "/api/v1/accounts/" + url.PathEscape(accountID) + "/dirs"
	if _, err := client.DoJSON(ctx, http.MethodGet, path, q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Entries) == 0 {
		_, _ = fmt.Fprintf(r.io.Stdout, "目录 cid=%s 下暂无条目（total=%d）。\n", resp.CID, resp.Total)
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "TYPE\tFILE_ID\tPICK_CODE\tSIZE\tNAME")
	for _, e := range resp.Entries {
		typ := "file"
		sizeStr := formatBytes(e.Size)
		if e.IsDir {
			typ = "dir"
			sizeStr = "-"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			typ,
			fallbackDash(e.FileID),
			fallbackDash(e.PickCode),
			sizeStr,
			e.Name,
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(r.io.Stdout, "\nCID=%s  Showing=%d  Offset=%d  Total=%d  HasMore=%s  Channel=%s\n",
		resp.CID, len(resp.Entries), resp.Offset, resp.Total, formatBool(resp.HasMore), fallbackDash(string(resp.ChannelUsed)))
	return nil
}

func (r *runner) runAccountsProbe(ctx context.Context, args []string) error {
	fs := r.newFlagSet("accounts probe")
	var accountID string
	fs.StringVar(&accountID, "account", "", "账号 ID（必填）")
	if err := r.parseSubcommandFlags(fs, args, accountsHelpText()); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return newUsageError("`115deck accounts probe` 必须提供 --account <id>")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	var resp struct {
		Account  accounts.AccountView `json:"account"`
		UserInfo *provider.UserInfo   `json:"user_info"`
	}
	path := "/api/v1/accounts/" + url.PathEscape(accountID) + "/probe"
	if _, err := client.DoJSON(ctx, http.MethodPost, path, nil, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}

	rows := [][2]string{
		{"Account ID", resp.Account.ID},
		{"Name", fallbackDash(resp.Account.Name)},
		{"Status", string(resp.Account.Status)},
		{"Active Channel", fallbackDash(string(resp.Account.ActiveChannel))},
	}
	if resp.UserInfo != nil {
		rows = append(rows,
			[2]string{"115 User", fmt.Sprintf("%s (%s)", fallbackDash(resp.UserInfo.UserName), fallbackDash(resp.UserInfo.UserID))},
			[2]string{"Space", fmt.Sprintf("%s / %s", formatBytes(resp.UserInfo.SpaceUsed), formatBytes(resp.UserInfo.SpaceTotal))},
			[2]string{"Channel Used", fallbackDash(string(resp.UserInfo.ChannelUsed))},
		)
	}
	printKV(r.io.Stdout, rows)
	return nil
}
