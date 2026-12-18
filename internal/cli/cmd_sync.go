package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
)

func (r *runner) runSync(ctx context.Context, args []string) error {
	sub, subArgs, err := r.consumeGroupSubcommand(args, "sync", syncHelpText())
	if err != nil {
		return err
	}
	switch sub {
	case "summary":
		return r.runSyncSummary(ctx, subArgs)
	case "jobs":
		return r.runSyncJobs(ctx, subArgs)
	case "runs":
		return r.runSyncRuns(ctx, subArgs)
	case "issues":
		return r.runSyncIssues(ctx, subArgs)
	case "run":
		return r.runSyncTrigger(ctx, subArgs)
	case "pause":
		return r.runSyncPause(ctx, subArgs)
	case "cancel":
		return r.runSyncCancel(ctx, subArgs)
	default:
		return newUsageError("未知 sync 子命令 %q；运行 `115deck sync --help` 查看用法", sub)
	}
}

func (r *runner) runSyncSummary(ctx context.Context, args []string) error {
	fs := r.newFlagSet("sync summary")
	if err := r.parseSubcommandFlags(fs, args, syncHelpText()); err != nil {
		return err
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	var sum syncmod.Summary
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/sync/summary", nil, nil, &sum); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, sum)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Total Jobs", strconv.FormatInt(sum.TotalJobs, 10)},
		{"Active Runs", strconv.FormatInt(sum.ActiveRuns, 10)},
		{"Uploaded Rapid", strconv.FormatInt(sum.TotalUploadedRapid, 10)},
		{"Uploaded OSS", strconv.FormatInt(sum.TotalUploadedOSS, 10)},
		{"Rapid Hit Rate", fmt.Sprintf("%.1f%%", sum.RapidHitRate*100)},
		{"Total Uploaded", formatBytes(sum.TotalBytesUploaded)},
		{"Pending Files", strconv.FormatInt(sum.PendingFiles, 10)},
		{"Conflicts", strconv.FormatInt(sum.ConflictCount, 10)},
		{"Naming Blocked", strconv.FormatInt(sum.NamingBlockedCount, 10)},
		{"Failed Files", strconv.FormatInt(sum.FailedCount, 10)},
	})
	return nil
}

func (r *runner) runSyncJobs(ctx context.Context, args []string) error {
	fs := r.newFlagSet("sync jobs")
	if err := r.parseSubcommandFlags(fs, args, syncHelpText()); err != nil {
		return err
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	var resp struct {
		Items []syncmod.JobView `json:"items"`
	}
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/sync/jobs", nil, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "暂无同步任务。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tNAME\tACCOUNT_ID\tENABLED\tRUNNING\tREMOTE_CID\tSYNCED\tPENDING\tCONFLICTS\tFAILED")
	for _, j := range resp.Items {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\n",
			j.ID,
			fallbackDash(j.Name),
			j.AccountID,
			formatBool(j.Enabled),
			formatBool(j.Running),
			fallbackDash(j.RemoteCID),
			j.SyncedCount,
			j.PendingCount,
			j.ConflictCount,
			j.FailedCount,
		)
	}
	return tw.Flush()
}

func (r *runner) runSyncRuns(ctx context.Context, args []string) error {
	fs := r.newFlagSet("sync runs")
	var (
		jobID    string
		status   string
		page     int
		pageSize int
	)
	fs.StringVar(&jobID, "job", "", "按同步任务 ID 过滤")
	fs.StringVar(&status, "status", "", "按批次状态过滤")
	fs.IntVar(&page, "page", 1, "页码（默认 1）")
	fs.IntVar(&pageSize, "page-size", 20, "每页条数（默认 20）")
	if err := r.parseSubcommandFlags(fs, args, syncHelpText()); err != nil {
		return err
	}
	if page <= 0 {
		return newUsageError("--page 必须为正整数")
	}
	if pageSize <= 0 {
		return newUsageError("--page-size 必须为正整数")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	if strings.TrimSpace(jobID) != "" {
		q.Set("job_id", strings.TrimSpace(jobID))
	}
	if strings.TrimSpace(status) != "" {
		q.Set("status", strings.TrimSpace(status))
	}
	q.Set("page", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(pageSize))

	var resp struct {
		Items    []syncmod.Run `json:"items"`
		Total    int64         `json:"total"`
		Page     int           `json:"page"`
		PageSize int           `json:"page_size"`
	}
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/sync/runs", q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "暂无同步执行批次记录。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tJOB_ID\tSTATUS\tTRIGGER\tSCANNED\tRAPID\tOSS\tCONFLICTS\tFAILED\tUPLOADED\tSTARTED_AT")
	for _, run := range resp.Items {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%s\t%s\n",
			run.ID,
			run.JobID,
			run.Status,
			fallbackDash(run.TriggerType),
			run.ScannedFiles,
			run.UploadedRapid,
			run.UploadedOSS,
			run.ConflictCount,
			run.FailedCount,
			formatBytes(run.BytesUploaded),
			formatTimeVal(run.StartedAt),
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(r.io.Stdout, "\nPage=%d  PageSize=%d  Total=%d\n", resp.Page, resp.PageSize, resp.Total)
	return nil
}

func (r *runner) runSyncIssues(ctx context.Context, args []string) error {
	fs := r.newFlagSet("sync issues")
	var (
		jobID               string
		issueType           string
		includeAcknowledged bool
		page                int
		pageSize            int
	)
	fs.StringVar(&jobID, "job", "", "按同步任务 ID 过滤")
	fs.StringVar(&issueType, "type", "", "按问题类型过滤：conflict | naming_blocked")
	fs.BoolVar(&includeAcknowledged, "include-acknowledged", false, "包含已标记已知晓的问题项")
	fs.IntVar(&page, "page", 1, "页码（默认 1）")
	fs.IntVar(&pageSize, "page-size", 50, "每页条数（默认 50）")
	if err := r.parseSubcommandFlags(fs, args, syncHelpText()); err != nil {
		return err
	}
	issueType = strings.ToLower(strings.TrimSpace(issueType))
	if issueType != "" && issueType != "conflict" && issueType != "naming_blocked" {
		return newUsageError("--type 仅支持 conflict 或 naming_blocked，收到 %q", issueType)
	}
	if page <= 0 {
		return newUsageError("--page 必须为正整数")
	}
	if pageSize <= 0 {
		return newUsageError("--page-size 必须为正整数")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	if strings.TrimSpace(jobID) != "" {
		q.Set("job_id", strings.TrimSpace(jobID))
	}
	if issueType != "" {
		q.Set("type", issueType)
	}
	if includeAcknowledged {
		q.Set("include_acknowledged", "true")
	}
	q.Set("page", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(pageSize))

	var resp struct {
		Items    []syncmod.IssueItem `json:"items"`
		Total    int64               `json:"total"`
		Page     int                 `json:"page"`
		PageSize int                 `json:"page_size"`
	}
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/sync/issues", q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "暂无同步冲突或命名阻断项。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tJOB_ID\tTYPE\tSTATE\tSIZE\tREL_PATH\tREASON")
	for _, it := range resp.Items {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			it.ID,
			it.JobID,
			fallbackDash(it.IssueType),
			fallbackDash(it.SyncState),
			formatBytes(it.Size),
			truncateRunes(it.RelPath, 48),
			truncateRunes(fallbackDash(it.Reason), 48),
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(r.io.Stdout, "\nPage=%d  PageSize=%d  Total=%d\n", resp.Page, resp.PageSize, resp.Total)
	return nil
}

func (r *runner) runSyncTrigger(ctx context.Context, args []string) error {
	fs := r.newFlagSet("sync run")
	var jobID string
	fs.StringVar(&jobID, "job", "", "同步任务 ID（必填）")
	if err := r.parseSubcommandFlags(fs, args, syncHelpText()); err != nil {
		return err
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return newUsageError("`115deck sync run` 必须提供 --job <id>")
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	var resp struct {
		Run syncmod.Run `json:"run"`
	}
	path := "/api/v1/modules/sync/jobs/" + url.PathEscape(jobID) + "/run"
	if _, err := client.DoJSON(ctx, http.MethodPost, path, nil, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Run ID", resp.Run.ID},
		{"Job ID", resp.Run.JobID},
		{"Status", resp.Run.Status},
		{"Trigger", fallbackDash(resp.Run.TriggerType)},
		{"Started At", formatTimeVal(resp.Run.StartedAt)},
	})
	return nil
}

func (r *runner) runSyncPause(ctx context.Context, args []string) error {
	return r.runSyncJobAction(ctx, args, "pause")
}

func (r *runner) runSyncCancel(ctx context.Context, args []string) error {
	return r.runSyncJobAction(ctx, args, "cancel")
}

func (r *runner) runSyncJobAction(ctx context.Context, args []string, action string) error {
	fs := r.newFlagSet("sync " + action)
	var jobID string
	fs.StringVar(&jobID, "job", "", "同步任务 ID（必填）")
	if err := r.parseSubcommandFlags(fs, args, syncHelpText()); err != nil {
		return err
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return newUsageError("`115deck sync %s` 必须提供 --job <id>", action)
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	var resp struct {
		OK     bool   `json:"ok"`
		Status string `json:"status"`
	}
	path := "/api/v1/modules/sync/jobs/" + url.PathEscape(jobID) + "/" + action
	if _, err := client.DoJSON(ctx, http.MethodPost, path, nil, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Job ID", jobID},
		{"OK", formatBool(resp.OK)},
		{"Status", fallbackDash(resp.Status)},
	})
	return nil
}
