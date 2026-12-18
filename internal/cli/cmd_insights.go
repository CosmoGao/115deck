package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/CosmoGao/115deck/internal/insights/compare"
	"github.com/CosmoGao/115deck/internal/insights/naming"
	"github.com/CosmoGao/115deck/internal/insights/snapshot"
	"github.com/CosmoGao/115deck/internal/insights/storage"
	insightsmod "github.com/CosmoGao/115deck/internal/modules/insights"
)

func (r *runner) runInsights(ctx context.Context, args []string) error {
	sub, subArgs, err := r.consumeGroupSubcommand(args, "insights", insightsHelpText())
	if err != nil {
		return err
	}
	switch sub {
	case "summary":
		return r.runInsightsSummary(ctx, subArgs)
	case "snapshots":
		return r.runInsightsSnapshots(ctx, subArgs)
	case "snapshot-start":
		return r.runInsightsSnapshotStart(ctx, subArgs)
	case "compares":
		return r.runInsightsCompares(ctx, subArgs)
	case "compare-items":
		return r.runInsightsCompareItems(ctx, subArgs)
	case "compare-start":
		return r.runInsightsCompareStart(ctx, subArgs)
	case "naming":
		return r.runInsightsNaming(ctx, subArgs)
	case "naming-start":
		return r.runInsightsNamingStart(ctx, subArgs)
	case "storage-overview":
		return r.runInsightsStorageOverview(ctx, subArgs)
	case "duplicates":
		return r.runInsightsDuplicates(ctx, subArgs)
	case "patrols":
		return r.runInsightsPatrols(ctx, subArgs)
	case "patrol-run":
		return r.runInsightsPatrolRun(ctx, subArgs)
	default:
		return newUsageError("未知 insights 子命令 %q；运行 `115deck insights --help` 查看用法", sub)
	}
}

func (r *runner) runInsightsSummary(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights summary")
	var accountID string
	fs.StringVar(&accountID, "account", "", "按 115 账号 ID 过滤")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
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
	var sum insightsmod.Summary
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/insights/summary", q, nil, &sum); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, sum)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Account ID", fallbackDash(sum.AccountID)},
		{"Active Tasks", fmt.Sprintf("snapshots=%d compares=%d naming=%d patrols=%d",
			sum.ActiveSnapshots, sum.ActiveCompares, sum.ActiveNamingAudits, sum.ActivePatrolRuns)},
		{"Cached Tree", fmt.Sprintf("files=%d dirs=%d bytes=%s", sum.CachedFiles, sum.CachedDirs, formatBytes(sum.CachedBytes))},
		{"Duplicates", fmt.Sprintf("groups=%d files=%d reclaimable=%s", sum.DuplicateGroups, sum.DuplicateFiles, formatBytes(sum.ReclaimableBytes))},
		{"Latest Snapshot", fmt.Sprintf("%s (%s, %s)", fallbackDash(sum.LatestSnapshotID), fallbackDash(sum.LatestSnapshotStatus), formatTime(sum.LatestSnapshotAt))},
		{"Latest Compare", fmt.Sprintf("%s (local_only=%d conflicts=%d, %s)", fallbackDash(sum.LatestCompareRunID), sum.LatestLocalOnlyCount, sum.LatestConflictCount, formatTime(sum.LatestCompareAt))},
		{"Latest Naming", fmt.Sprintf("%s (issues=%d, %s)", fallbackDash(sum.LatestNamingRunID), sum.LatestNamingIssueCount, formatTime(sum.LatestNamingAt))},
		{"Patrols", fmt.Sprintf("enabled=%d/%d latest=%s (%s)", sum.PatrolSchedulesEnabled, sum.PatrolSchedulesTotal, fallbackDash(sum.LatestPatrolRunID), fallbackDash(sum.LatestPatrolStatus))},
	})
	return nil
}

func (r *runner) runInsightsSnapshots(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights snapshots")
	var (
		accountID string
		cid       string
		status    string
		limit     int
		offset    int
	)
	fs.StringVar(&accountID, "account", "", "按 115 账号 ID 过滤")
	fs.StringVar(&cid, "cid", "", "按根目录 CID 过滤")
	fs.StringVar(&status, "status", "", "按快照状态过滤")
	fs.IntVar(&limit, "limit", 50, "返回条数上限（默认 50）")
	fs.IntVar(&offset, "offset", 0, "偏移量（默认 0）")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
		return err
	}
	if limit <= 0 || offset < 0 {
		return newUsageError("--limit 必须 > 0 且 --offset 必须 >= 0")
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	if strings.TrimSpace(accountID) != "" {
		q.Set("account_id", strings.TrimSpace(accountID))
	}
	if strings.TrimSpace(cid) != "" {
		q.Set("root_cid", strings.TrimSpace(cid))
	}
	if strings.TrimSpace(status) != "" {
		q.Set("status", strings.TrimSpace(status))
	}
	q.Set("limit", strconv.Itoa(limit))
	q.Set("offset", strconv.Itoa(offset))

	var resp struct {
		Items []snapshot.Snapshot `json:"items"`
	}
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/insights/snapshots", q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "暂无云端元数据快照记录。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tACCOUNT_ID\tCID\tSTRATEGY\tSTATUS\tFILES\tDIRS\tBYTES\tSTARTED_AT")
	for _, s := range resp.Items {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\n",
			s.ID,
			s.AccountID,
			fallbackDash(s.RootCID),
			fallbackDash(s.StrategyUsed),
			s.Status,
			s.FilesScanned,
			s.DirsScanned,
			formatBytes(s.TotalBytes),
			formatTimeVal(s.StartedAt),
		)
	}
	return tw.Flush()
}

func (r *runner) runInsightsSnapshotStart(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights snapshot-start")
	var (
		accountID       string
		cid             string
		mode            string
		rootPathDisplay string
		pageSize        int
	)
	fs.StringVar(&accountID, "account", "", "115 账号 ID（必填）")
	fs.StringVar(&cid, "cid", "0", "扫描根 CID（默认 0）")
	fs.StringVar(&mode, "mode", snapshot.ModeAuto, "采集模式：auto | paged_bfs | export_dir")
	fs.StringVar(&rootPathDisplay, "root-path-display", "", "根目录展示路径")
	fs.IntVar(&pageSize, "page-size", 0, "每页条数（50..1150，0 表示默认）")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return newUsageError("`115deck insights snapshot-start` 必须提供 --account <id>")
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "" && mode != snapshot.ModeAuto && mode != snapshot.ModePagedBFS && mode != snapshot.ModeExportDir {
		return newUsageError("--mode 仅支持 auto | paged_bfs | export_dir，收到 %q", mode)
	}
	if pageSize < 0 {
		return newUsageError("--page-size 必须 >= 0")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	in := snapshot.StartInput{
		AccountID:       accountID,
		RootCID:         strings.TrimSpace(cid),
		RootPathDisplay: strings.TrimSpace(rootPathDisplay),
		Mode:            mode,
		PageSize:        pageSize,
	}
	var resp struct {
		Snapshot snapshot.Snapshot `json:"snapshot"`
	}
	if _, err := client.DoJSON(ctx, http.MethodPost, "/api/v1/modules/insights/snapshots", nil, in, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Snapshot ID", resp.Snapshot.ID},
		{"Account ID", resp.Snapshot.AccountID},
		{"Root CID", resp.Snapshot.RootCID},
		{"Mode", resp.Snapshot.ModeRequested},
		{"Strategy", fallbackDash(resp.Snapshot.StrategyUsed)},
		{"Status", resp.Snapshot.Status},
		{"Started At", formatTimeVal(resp.Snapshot.StartedAt)},
	})
	return nil
}

func (r *runner) runInsightsCompares(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights compares")
	var (
		accountID string
		status    string
		limit     int
		offset    int
	)
	fs.StringVar(&accountID, "account", "", "按 115 账号 ID 过滤")
	fs.StringVar(&status, "status", "", "按比对状态过滤")
	fs.IntVar(&limit, "limit", 50, "返回条数上限（默认 50）")
	fs.IntVar(&offset, "offset", 0, "偏移量（默认 0）")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
		return err
	}
	if limit <= 0 || offset < 0 {
		return newUsageError("--limit 必须 > 0 且 --offset 必须 >= 0")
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
	q.Set("limit", strconv.Itoa(limit))
	q.Set("offset", strconv.Itoa(offset))

	var resp struct {
		Items []compare.Run `json:"items"`
	}
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/insights/compares", q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "暂无离线比对批次记录。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tACCOUNT_ID\tSTATUS\tMATCHED\tLOCAL_ONLY\tREMOTE_ONLY\tCONFLICT\tMOVED\tSTARTED_AT")
	for _, run := range resp.Items {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%s\n",
			run.ID,
			run.AccountID,
			run.Status,
			run.MatchedCount,
			run.LocalOnlyCount,
			run.RemoteOnlyCount,
			run.ConflictSHA1Count,
			run.MovedOrRenamedCount,
			formatTimeVal(run.StartedAt),
		)
	}
	return tw.Flush()
}

func (r *runner) runInsightsCompareItems(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights compare-items")
	var (
		runID    string
		category string
		search   string
		minSize  int64
		page     int
		pageSize int
	)
	fs.StringVar(&runID, "run", "", "比对批次 ID（必填）")
	fs.StringVar(&category, "category", "", "按五分类过滤：matched|local_only|remote_only|conflict_sha1|moved_or_renamed")
	fs.StringVar(&search, "search", "", "按相对路径关键词搜索")
	fs.Int64Var(&minSize, "min-size", 0, "按最小字节数筛选")
	fs.IntVar(&page, "page", 1, "页码（默认 1）")
	fs.IntVar(&pageSize, "page-size", 50, "每页条数（默认 50）")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
		return err
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return newUsageError("`115deck insights compare-items` 必须提供 --run <id>")
	}
	category = strings.ToLower(strings.TrimSpace(category))
	if category != "" {
		switch category {
		case compare.CategoryMatched, compare.CategoryLocalOnly, compare.CategoryRemoteOnly, compare.CategoryConflictSHA1, compare.CategoryMovedOrRenamed:
		default:
			return newUsageError("--category 非法值 %q", category)
		}
	}
	if page <= 0 || pageSize <= 0 || minSize < 0 {
		return newUsageError("--page 与 --page-size 必须 > 0，且 --min-size 必须 >= 0")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	if category != "" {
		q.Set("category", category)
	}
	if strings.TrimSpace(search) != "" {
		q.Set("search", strings.TrimSpace(search))
	}
	if minSize > 0 {
		q.Set("min_size", strconv.FormatInt(minSize, 10))
	}
	q.Set("page", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(pageSize))

	var resp compare.ItemsPage
	path := "/api/v1/modules/insights/compares/" + url.PathEscape(runID) + "/items"
	if _, err := client.DoJSON(ctx, http.MethodGet, path, q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "该比对批次无匹配明细项。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tCATEGORY\tLOCAL_SIZE\tREMOTE_SIZE\tPICK_CODE\tREL_PATH")
	for _, it := range resp.Items {
		_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n",
			it.ID,
			it.Category,
			formatBytes(it.LocalSize),
			formatBytes(it.RemoteSize),
			fallbackDash(it.RemotePickCode),
			truncateRunes(it.RelPath, 60),
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(r.io.Stdout, "\nPage=%d  PageSize=%d  Total=%d\n", resp.Page, resp.PageSize, resp.Total)
	return nil
}

func (r *runner) runInsightsCompareStart(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights compare-start")
	var (
		accountID         string
		snapshotID        string
		syncJobID         string
		localRoot         string
		cid               string
		remotePathDisplay string
		verifySHA1        optionalBoolFlag
		excludes          stringSliceFlag
	)
	fs.StringVar(&accountID, "account", "", "115 账号 ID")
	fs.StringVar(&snapshotID, "snapshot", "", "可选云端快照 ID")
	fs.StringVar(&syncJobID, "sync-job", "", "可选关联既有同步任务 ID")
	fs.StringVar(&localRoot, "local-root", "", "本地只读目录（未传 --sync-job 时必填）")
	fs.StringVar(&cid, "cid", "", "远端根 CID（默认 0）")
	fs.StringVar(&remotePathDisplay, "remote-path-display", "", "远端展示路径")
	fs.Var(&verifySHA1, "verify-sha1", "是否校验全量 SHA-1（默认 true）")
	fs.Var(&excludes, "exclude", "可选排除规则（可重复传入）")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	syncJobID = strings.TrimSpace(syncJobID)
	localRoot = strings.TrimSpace(localRoot)
	if accountID == "" && syncJobID == "" {
		return newUsageError("`115deck insights compare-start` 必须提供 --account <id>（或通过 --sync-job 关联任务）")
	}
	if localRoot == "" && syncJobID == "" {
		return newUsageError("`115deck insights compare-start` 必须提供 --local-root <dir> 或 --sync-job <id>")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	in := compare.StartInput{
		AccountID:         accountID,
		SnapshotID:        strings.TrimSpace(snapshotID),
		SyncJobID:         syncJobID,
		LocalRoot:         localRoot,
		RemoteCID:         strings.TrimSpace(cid),
		RemotePathDisplay: strings.TrimSpace(remotePathDisplay),
		VerifySHA1:        verifySHA1.Ptr(),
	}
	if len(excludes) > 0 {
		in.ExcludeRules = []string(excludes)
	}
	var resp struct {
		Run compare.Run `json:"run"`
	}
	if _, err := client.DoJSON(ctx, http.MethodPost, "/api/v1/modules/insights/compares", nil, in, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Run ID", resp.Run.ID},
		{"Account ID", resp.Run.AccountID},
		{"Remote CID", resp.Run.RemoteCID},
		{"Verify SHA1", formatBool(resp.Run.VerifySHA1)},
		{"Status", resp.Run.Status},
		{"Started At", formatTimeVal(resp.Run.StartedAt)},
	})
	return nil
}

func (r *runner) runInsightsNaming(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights naming")
	var (
		accountID  string
		sourceType string
		status     string
		limit      int
		offset     int
	)
	fs.StringVar(&accountID, "account", "", "按 115 账号 ID 过滤")
	fs.StringVar(&sourceType, "source-type", "", "按来源过滤：local | remote_snapshot")
	fs.StringVar(&status, "status", "", "按状态过滤")
	fs.IntVar(&limit, "limit", 50, "返回条数上限（默认 50）")
	fs.IntVar(&offset, "offset", 0, "偏移量（默认 0）")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
		return err
	}
	sourceType = strings.ToLower(strings.TrimSpace(sourceType))
	if sourceType != "" && sourceType != naming.SourceTypeLocal && sourceType != naming.SourceTypeRemoteSnapshot {
		return newUsageError("--source-type 仅支持 local | remote_snapshot，收到 %q", sourceType)
	}
	if limit <= 0 || offset < 0 {
		return newUsageError("--limit 必须 > 0 且 --offset 必须 >= 0")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	if strings.TrimSpace(accountID) != "" {
		q.Set("account_id", strings.TrimSpace(accountID))
	}
	if sourceType != "" {
		q.Set("source_type", sourceType)
	}
	if strings.TrimSpace(status) != "" {
		q.Set("status", strings.TrimSpace(status))
	}
	q.Set("limit", strconv.Itoa(limit))
	q.Set("offset", strconv.Itoa(offset))

	var resp struct {
		Items []naming.AuditRun `json:"items"`
	}
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/insights/naming/audits", q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "暂无命名体检历史记录。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tSOURCE\tACCOUNT_ID\tSTATUS\tSCANNED\tISSUES\tERRORS\tWARNINGS\tFIXABLE\tSTARTED_AT")
	for _, run := range resp.Items {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%s\n",
			run.ID,
			run.SourceType,
			fallbackDash(run.AccountID),
			run.Status,
			run.ScannedEntries,
			run.IssueCount,
			run.ErrorCount,
			run.WarningCount,
			run.FixableCount,
			formatTimeVal(run.StartedAt),
		)
	}
	return tw.Flush()
}

func (r *runner) runInsightsNamingStart(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights naming-start")
	var (
		sourceType        string
		sourceAlias       string
		accountID         string
		snapshotID        string
		syncJobID         string
		localRoot         string
		cid               string
		remotePathDisplay string
		excludes          stringSliceFlag
	)
	fs.StringVar(&sourceType, "source-type", "", "体检来源：local | remote_snapshot（必填）")
	fs.StringVar(&sourceAlias, "source", "", "--source-type 别名")
	fs.StringVar(&accountID, "account", "", "115 账号 ID（remote_snapshot 时必填）")
	fs.StringVar(&snapshotID, "snapshot", "", "可选云端快照 ID")
	fs.StringVar(&syncJobID, "sync-job", "", "可选关联同步任务 ID")
	fs.StringVar(&localRoot, "local-root", "", "本地只读目录（local 且未传 --sync-job 时必填）")
	fs.StringVar(&cid, "cid", "", "远端根 CID（默认 0）")
	fs.StringVar(&remotePathDisplay, "remote-path-display", "", "远端展示路径")
	fs.Var(&excludes, "exclude", "可选排除规则（可重复传入）")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
		return err
	}
	sourceType = strings.ToLower(strings.TrimSpace(sourceType))
	sourceAlias = strings.ToLower(strings.TrimSpace(sourceAlias))
	if sourceType == "" {
		sourceType = sourceAlias
	} else if sourceAlias != "" && sourceAlias != sourceType {
		return newUsageError("--source-type (%q) 与 --source (%q) 冲突", sourceType, sourceAlias)
	}
	if sourceType != naming.SourceTypeLocal && sourceType != naming.SourceTypeRemoteSnapshot {
		return newUsageError("`115deck insights naming-start` 必须指定 --source-type local|remote_snapshot")
	}
	accountID = strings.TrimSpace(accountID)
	syncJobID = strings.TrimSpace(syncJobID)
	localRoot = strings.TrimSpace(localRoot)
	if sourceType == naming.SourceTypeRemoteSnapshot && accountID == "" {
		return newUsageError("source_type=remote_snapshot 时必须提供 --account <id>")
	}
	if sourceType == naming.SourceTypeLocal && localRoot == "" && syncJobID == "" {
		return newUsageError("source_type=local 时必须提供 --local-root <dir> 或 --sync-job <id>")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	in := naming.StartAuditInput{
		SourceType:        sourceType,
		AccountID:         accountID,
		SnapshotID:        strings.TrimSpace(snapshotID),
		SyncJobID:         syncJobID,
		LocalRoot:         localRoot,
		RemoteCID:         strings.TrimSpace(cid),
		RemotePathDisplay: strings.TrimSpace(remotePathDisplay),
	}
	if len(excludes) > 0 {
		in.ExcludeRules = []string(excludes)
	}
	var resp struct {
		Run naming.AuditRun `json:"run"`
	}
	if _, err := client.DoJSON(ctx, http.MethodPost, "/api/v1/modules/insights/naming/audits", nil, in, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Run ID", resp.Run.ID},
		{"Source Type", resp.Run.SourceType},
		{"Account ID", fallbackDash(resp.Run.AccountID)},
		{"Status", resp.Run.Status},
		{"Started At", formatTimeVal(resp.Run.StartedAt)},
	})
	return nil
}

func (r *runner) runInsightsStorageOverview(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights storage-overview")
	var (
		accountID string
		cid       string
		minSize   int64
	)
	fs.StringVar(&accountID, "account", "", "115 账号 ID（必填）")
	fs.StringVar(&cid, "cid", "0", "子树根 CID（默认 0）")
	fs.Int64Var(&minSize, "min-size", 0, "最小查重文件字节数")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return newUsageError("`115deck insights storage-overview` 必须提供 --account <id>")
	}
	if minSize < 0 {
		return newUsageError("--min-size 必须 >= 0")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("account_id", accountID)
	if strings.TrimSpace(cid) != "" {
		q.Set("root_cid", strings.TrimSpace(cid))
	}
	if minSize > 0 {
		q.Set("min_duplicate_size", strconv.FormatInt(minSize, 10))
	}

	var ov storage.Overview
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/insights/storage/overview", q, nil, &ov); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, ov)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Account ID", ov.AccountID},
		{"Root CID", ov.RootCID},
		{"Snapshot ID", fallbackDash(ov.SnapshotID)},
		{"Snapshot At", formatTime(ov.SnapshotFinishedAt)},
		{"Total Files", strconv.FormatInt(ov.TotalFiles, 10)},
		{"Total Dirs", strconv.FormatInt(ov.TotalDirs, 10)},
		{"Total Bytes", formatBytes(ov.TotalBytes)},
		{"Duplicate Groups", strconv.FormatInt(ov.DuplicateGroups, 10)},
		{"Duplicate Files", strconv.FormatInt(ov.DuplicateFiles, 10)},
		{"Reclaimable", formatBytes(ov.ReclaimableBytes)},
	})
	return nil
}

func (r *runner) runInsightsDuplicates(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights duplicates")
	var (
		accountID string
		cid       string
		search    string
		minSize   int64
		page      int
		pageSize  int
	)
	fs.StringVar(&accountID, "account", "", "115 账号 ID（必填）")
	fs.StringVar(&cid, "cid", "0", "子树根 CID（默认 0）")
	fs.StringVar(&search, "search", "", "按文件名或相对路径关键词筛选")
	fs.Int64Var(&minSize, "min-size", 0, "最小文件字节数（默认 0）")
	fs.IntVar(&page, "page", 1, "页码（默认 1）")
	fs.IntVar(&pageSize, "page-size", 20, "每页分组数（默认 20）")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
		return err
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return newUsageError("`115deck insights duplicates` 必须提供 --account <id>")
	}
	if minSize < 0 || page <= 0 || pageSize <= 0 {
		return newUsageError("--min-size 必须 >= 0 且 --page / --page-size 必须 > 0")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("account_id", accountID)
	if strings.TrimSpace(cid) != "" {
		q.Set("root_cid", strings.TrimSpace(cid))
	}
	if strings.TrimSpace(search) != "" {
		q.Set("search", strings.TrimSpace(search))
	}
	if minSize > 0 {
		q.Set("min_size", strconv.FormatInt(minSize, 10))
	}
	q.Set("page", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(pageSize))

	var resp storage.DuplicatesPage
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/insights/storage/duplicates", q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Groups) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "未发现重复文件分组。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "SHA1\tCOPIES\tFILE_SIZE\tRECLAIMABLE\tSAMPLE_PATH")
	for _, g := range resp.Groups {
		sample := "-"
		if len(g.Copies) > 0 {
			sample = truncateRunes(g.Copies[0].RelPath, 56)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\n",
			truncateRunes(g.SHA1, 16),
			g.CopyCount,
			formatBytes(g.FileSize),
			formatBytes(g.ReclaimableBytes),
			sample,
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(r.io.Stdout, "\nPage=%d  PageSize=%d  TotalGroups=%d  TotalReclaimable=%s\n",
		resp.Page, resp.PageSize, resp.TotalGroups, formatBytes(resp.TotalReclaimableBytes))
	return nil
}

func (r *runner) runInsightsPatrols(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights patrols")
	var accountID string
	fs.StringVar(&accountID, "account", "", "按 115 账号 ID 过滤")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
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
	var resp struct {
		Items []insightsmod.PatrolScheduleView `json:"items"`
	}
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/insights/patrols", q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "暂无定时盘库巡检计划。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tNAME\tACCOUNT_ID\tENABLED\tRUNNING\tCRON\tROOT_CID\tLAST_RUN")
	for _, p := range resp.Items {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			p.ID,
			fallbackDash(p.Name),
			p.AccountID,
			formatBool(p.Enabled),
			formatBool(p.Running),
			fallbackDash(p.ScheduleCron),
			fallbackDash(p.RootCID),
			formatTime(p.LastRunAt),
		)
	}
	return tw.Flush()
}

func (r *runner) runInsightsPatrolRun(ctx context.Context, args []string) error {
	fs := r.newFlagSet("insights patrol-run")
	var id string
	fs.StringVar(&id, "id", "", "巡检计划 ID（必填）")
	if err := r.parseSubcommandFlags(fs, args, insightsHelpText()); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return newUsageError("`115deck insights patrol-run` 必须提供 --id <patrol_id>")
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	var resp struct {
		Run insightsmod.PatrolRun `json:"run"`
	}
	path := "/api/v1/modules/insights/patrols/" + url.PathEscape(id) + "/run"
	if _, err := client.DoJSON(ctx, http.MethodPost, path, nil, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Patrol Run ID", resp.Run.ID},
		{"Schedule ID", resp.Run.ScheduleID},
		{"Account ID", resp.Run.AccountID},
		{"Trigger", fallbackDash(resp.Run.TriggerType)},
		{"Status", resp.Run.Status},
		{"Started At", formatTimeVal(resp.Run.StartedAt)},
	})
	return nil
}
