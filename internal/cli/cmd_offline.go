package cli

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/CosmoGao/115deck/internal/offline"
)

func (r *runner) runOffline(ctx context.Context, args []string) error {
	sub, subArgs, err := r.consumeGroupSubcommand(args, "offline", offlineHelpText())
	if err != nil {
		return err
	}
	switch sub {
	case "summary":
		return r.runOfflineSummary(ctx, subArgs)
	case "quota":
		return r.runOfflineQuota(ctx, subArgs)
	case "list":
		return r.runOfflineList(ctx, subArgs)
	case "remote":
		return r.runOfflineRemote(ctx, subArgs)
	case "submit":
		return r.runOfflineSubmit(ctx, subArgs)
	case "sync":
		return r.runOfflineSync(ctx, subArgs)
	default:
		return newUsageError("未知 offline 子命令 %q；运行 `115deck offline --help` 查看用法", sub)
	}
}

func (r *runner) runOfflineSummary(ctx context.Context, args []string) error {
	fs := r.newFlagSet("offline summary")
	var accountID string
	fs.StringVar(&accountID, "account", "", "按 115 账号 ID 过滤")
	if err := r.parseSubcommandFlags(fs, args, offlineHelpText()); err != nil {
		return err
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	if strings.TrimSpace(accountID) != "" {
		q.Set("account_id", strings.TrimSpace(accountID))
	}
	var sum offline.Summary
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/offline/summary", q, nil, &sum); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, sum)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Account ID", fallbackDash(sum.AccountID)},
		{"Total Tasks", strconv.FormatInt(sum.TotalTasks, 10)},
		{"Active Tasks", strconv.FormatInt(sum.ActiveTasks, 10)},
		{"Submitted", strconv.FormatInt(sum.SubmittedTasks, 10)},
		{"Pending", strconv.FormatInt(sum.PendingTasks, 10)},
		{"Downloading", strconv.FormatInt(sum.DownloadingTasks, 10)},
		{"Completed", strconv.FormatInt(sum.CompletedTasks, 10)},
		{"Failed", strconv.FormatInt(sum.FailedTasks, 10)},
		{"Unknown", strconv.FormatInt(sum.UnknownTasks, 10)},
		{"Last Synced", formatTime(sum.LastSyncedAt)},
	})
	return nil
}

func (r *runner) runOfflineQuota(ctx context.Context, args []string) error {
	fs := r.newFlagSet("offline quota")
	var accountID string
	fs.StringVar(&accountID, "account", "", "115 账号 ID（必填）")
	if err := r.parseSubcommandFlags(fs, args, offlineHelpText()); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return newUsageError("`115deck offline quota` 必须提供 --account <id>")
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("account_id", accountID)
	var quota offline.QuotaResult
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/offline/quota", q, nil, &quota); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, quota)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Account ID", quota.AccountID},
		{"Available", formatBool(quota.Available)},
		{"Total", strconv.Itoa(quota.Total)},
		{"Used", strconv.Itoa(quota.Used)},
		{"Remain", strconv.Itoa(quota.Remain)},
		{"Channel Used", fallbackDash(string(quota.ChannelUsed))},
		{"Message", fallbackDash(quota.Message)},
	})
	return nil
}

func (r *runner) runOfflineList(ctx context.Context, args []string) error {
	fs := r.newFlagSet("offline list")
	var (
		accountID string
		status    string
		page      int
		pageSize  int
	)
	fs.StringVar(&accountID, "account", "", "按 115 账号 ID 过滤")
	fs.StringVar(&status, "status", "", "按任务状态过滤")
	fs.IntVar(&page, "page", 1, "页码（默认 1）")
	fs.IntVar(&pageSize, "page-size", 20, "每页条数（默认 20）")
	if err := r.parseSubcommandFlags(fs, args, offlineHelpText()); err != nil {
		return err
	}
	if page <= 0 || pageSize <= 0 {
		return newUsageError("--page 与 --page-size 必须 > 0")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	if strings.TrimSpace(accountID) != "" {
		q.Set("account_id", strings.TrimSpace(accountID))
	}
	if strings.TrimSpace(status) != "" {
		q.Set("status", strings.TrimSpace(status))
	}
	q.Set("page", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(pageSize))

	var resp offline.TaskListPage
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/offline/tasks", q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "暂无离线下载编排记录。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tACCOUNT_ID\tSCHEME\tSTATUS\tPROGRESS\tTARGET_CID\tNAME_OR_MASKED_URL")
	for _, t := range resp.Items {
		label := t.RemoteName
		if strings.TrimSpace(label) == "" {
			label = t.SourceURLMasked
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%.1f%%\t%s\t%s\n",
			t.ID,
			t.AccountID,
			fallbackDash(t.URLScheme),
			t.Status,
			t.ProgressPercent,
			fallbackDash(t.TargetCID),
			truncateRunes(fallbackDash(label), 52),
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(r.io.Stdout, "\nPage=%d  PageSize=%d  Total=%d\n", resp.Page, resp.PageSize, resp.Total)
	return nil
}

func (r *runner) runOfflineRemote(ctx context.Context, args []string) error {
	fs := r.newFlagSet("offline remote")
	var (
		accountID string
		page      int
	)
	fs.StringVar(&accountID, "account", "", "115 账号 ID（必填）")
	fs.IntVar(&page, "page", 1, "页码（默认 1）")
	if err := r.parseSubcommandFlags(fs, args, offlineHelpText()); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return newUsageError("`115deck offline remote` 必须提供 --account <id>")
	}
	if page <= 0 {
		return newUsageError("--page 必须 > 0")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("account_id", accountID)
	q.Set("page", strconv.Itoa(page))

	var resp offline.RemoteTaskList
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/offline/remote-tasks", q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Tasks) == 0 {
		_, _ = fmt.Fprintf(r.io.Stdout, "账号 %s 远端暂无离线任务（page=%d）。\n", resp.AccountID, resp.Page)
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "INFO_HASH\tSTATUS\tPROGRESS\tSIZE\tNAME")
	for _, t := range resp.Tasks {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%.1f%%\t%s\t%s\n",
			truncateRunes(fallbackDash(t.InfoHash), 16),
			string(t.Status),
			t.PercentDone,
			formatBytes(t.Size),
			truncateRunes(fallbackDash(t.Name), 52),
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(r.io.Stdout, "\nPage=%d/%d  Total=%d  QuotaRemain=%d/%d  Channel=%s\n",
		resp.Page, resp.PageCount, resp.Total, resp.QuotaRemain, resp.QuotaTotal, fallbackDash(string(resp.ChannelUsed)))
	return nil
}

func (r *runner) runOfflineSubmit(ctx context.Context, args []string) error {
	fs := r.newFlagSet("offline submit")
	var (
		accountID         string
		cid               string
		targetPathDisplay string
		urls              stringSliceFlag
		urlFile           string
	)
	fs.StringVar(&accountID, "account", "", "115 账号 ID（必填）")
	fs.StringVar(&cid, "cid", "0", "目标云端目录 CID（默认 0）")
	fs.StringVar(&targetPathDisplay, "target-path-display", "", "可选目标目录展示名")
	fs.Var(&urls, "url", "离线下载链接（可重复传入）")
	fs.StringVar(&urlFile, "url-file", "", "从文件逐行读取离线链接（忽略空行与 # 注释）")
	if err := r.parseSubcommandFlags(fs, args, offlineHelpText()); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return newUsageError("`115deck offline submit` 必须提供 --account <id>")
	}

	collected := make([]string, 0, len(urls))
	for _, raw := range urls {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			collected = append(collected, trimmed)
		}
	}
	if strings.TrimSpace(urlFile) != "" {
		fileURLs, err := readURLFile(strings.TrimSpace(urlFile))
		if err != nil {
			return fmt.Errorf("读取 --url-file 失败: %w", err)
		}
		collected = append(collected, fileURLs...)
	}
	if len(collected) == 0 {
		return newUsageError("`115deck offline submit` 至少需要提供一条 --url 或通过 --url-file 读取有效链接")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	in := offline.SubmitInput{
		AccountID:         accountID,
		URLs:              collected,
		TargetCID:         strings.TrimSpace(cid),
		TargetPathDisplay: strings.TrimSpace(targetPathDisplay),
	}
	var resp offline.SubmitResult
	if _, err := client.DoJSON(ctx, http.MethodPost, "/api/v1/modules/offline/tasks", nil, in, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Account ID", resp.AccountID},
		{"Target CID", resp.TargetCID},
		{"Channel Used", fallbackDash(string(resp.ChannelUsed))},
		{"Submitted", strconv.Itoa(resp.SubmittedCount)},
		{"Failed", strconv.Itoa(resp.FailedCount)},
	})
	if len(resp.Tasks) > 0 {
		_, _ = fmt.Fprintln(r.io.Stdout)
		tw := newTabWriter(r.io.Stdout)
		_, _ = fmt.Fprintln(tw, "ID\tSCHEME\tSTATUS\tMASKED_URL\tERROR")
		for _, t := range resp.Tasks {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				t.ID,
				fallbackDash(t.URLScheme),
				t.Status,
				truncateRunes(fallbackDash(t.SourceURLMasked), 48),
				truncateRunes(fallbackDash(t.ErrorMessage), 36),
			)
		}
		_ = tw.Flush()
	}
	return nil
}

func (r *runner) runOfflineSync(ctx context.Context, args []string) error {
	fs := r.newFlagSet("offline sync")
	var accountID string
	fs.StringVar(&accountID, "account", "", "115 账号 ID（必填）")
	if err := r.parseSubcommandFlags(fs, args, offlineHelpText()); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return newUsageError("`115deck offline sync` 必须提供 --account <id>")
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	reqBody := map[string]string{"account_id": accountID}
	var resp offline.SyncResult
	if _, err := client.DoJSON(ctx, http.MethodPost, "/api/v1/modules/offline/sync-remote", nil, reqBody, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Account ID", resp.AccountID},
		{"Channel Used", fallbackDash(string(resp.ChannelUsed))},
		{"Pages Fetched", strconv.Itoa(resp.PagesFetched)},
		{"Remote Count", strconv.Itoa(resp.RemoteCount)},
		{"Checked Local", strconv.Itoa(resp.CheckedLocal)},
		{"Updated", strconv.Itoa(resp.UpdatedCount)},
		{"Completed", strconv.Itoa(resp.CompletedCount)},
		{"Failed", strconv.Itoa(resp.FailedCount)},
		{"Synced At", formatTimeVal(resp.SyncedAt)},
	})
	return nil
}

func readURLFile(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var urls []string
	scanner := bufio.NewScanner(f)
	// 允许较长的 magnet / ed2k 链接行。
	scanner.Buffer(make([]byte, 4096), 64*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		urls = append(urls, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return urls, nil
}
