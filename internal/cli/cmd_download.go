package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/CosmoGao/115deck/internal/download"
)

func (r *runner) runDownload(ctx context.Context, args []string) error {
	sub, subArgs, err := r.consumeGroupSubcommand(args, "download", downloadHelpText())
	if err != nil {
		return err
	}
	switch sub {
	case "storage-status":
		return r.runDownloadStorageStatus(ctx, subArgs)
	case "list":
		return r.runDownloadList(ctx, subArgs)
	case "get":
		return r.runDownloadGet(ctx, subArgs)
	case "items":
		return r.runDownloadItems(ctx, subArgs)
	case "create":
		return r.runDownloadCreate(ctx, subArgs)
	case "from-compare":
		return r.runDownloadFromCompare(ctx, subArgs)
	case "pause":
		return r.runDownloadAction(ctx, subArgs, "pause")
	case "resume":
		return r.runDownloadAction(ctx, subArgs, "resume")
	case "cancel":
		return r.runDownloadAction(ctx, subArgs, "cancel")
	default:
		return newUsageError("未知 download 子命令 %q；运行 `115deck download --help` 查看用法", sub)
	}
}

func (r *runner) runDownloadStorageStatus(ctx context.Context, args []string) error {
	fs := r.newFlagSet("download storage-status")
	if err := r.parseSubcommandFlags(fs, args, downloadHelpText()); err != nil {
		return err
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	var st download.StorageStatus
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/download/storage-status", nil, nil, &st); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, st)
	}
	printKV(r.io.Stdout, [][2]string{
		{"Configured", formatBool(st.Configured)},
		{"Enabled", formatBool(st.Enabled)},
		{"Isolated", formatBool(st.Isolated)},
		{"Mount Status", fallbackDash(st.MountStatus)},
		{"Reason", fallbackDash(st.Reason)},
	})
	return nil
}

func (r *runner) runDownloadList(ctx context.Context, args []string) error {
	fs := r.newFlagSet("download list")
	var (
		accountID string
		status    string
		limit     int
		offset    int
	)
	fs.StringVar(&accountID, "account", "", "按 115 账号 ID 过滤")
	fs.StringVar(&status, "status", "", "按任务状态过滤")
	fs.IntVar(&limit, "limit", 50, "返回条数上限（默认 50）")
	fs.IntVar(&offset, "offset", 0, "偏移量（默认 0）")
	if err := r.parseSubcommandFlags(fs, args, downloadHelpText()); err != nil {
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
		Items []download.Task `json:"items"`
		Total int64           `json:"total"`
	}
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/modules/download/tasks", q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "暂无补全下载任务。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tNAME\tSOURCE\tSTATUS\tFILES\tCONFLICTS\tFAILED\tPROGRESS\tDEST_SUBDIR")
	for _, t := range resp.Items {
		progress := fmt.Sprintf("%s / %s", formatBytes(t.DownloadedBytes), formatBytes(t.TotalBytes))
		files := fmt.Sprintf("%d/%d", t.CompletedFiles+t.SkippedFiles, t.TotalFiles)
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\n",
			t.ID,
			truncateRunes(fallbackDash(t.Name), 28),
			t.SourceType,
			t.Status,
			files,
			t.ConflictFiles,
			t.FailedFiles,
			progress,
			fallbackDash(t.DestSubdir),
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(r.io.Stdout, "\nShowing=%d  Total=%d\n", len(resp.Items), resp.Total)
	return nil
}

func (r *runner) runDownloadGet(ctx context.Context, args []string) error {
	fs := r.newFlagSet("download get")
	var id string
	fs.StringVar(&id, "id", "", "下载任务 ID（必填）")
	if err := r.parseSubcommandFlags(fs, args, downloadHelpText()); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return newUsageError("`115deck download get` 必须提供 --id <task_id>")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	var resp struct {
		Task download.Task `json:"task"`
	}
	path := "/api/v1/modules/download/tasks/" + url.PathEscape(id)
	if _, err := client.DoJSON(ctx, http.MethodGet, path, nil, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printDownloadTask(r.io.Stdout, resp.Task)
	return nil
}

func (r *runner) runDownloadItems(ctx context.Context, args []string) error {
	fs := r.newFlagSet("download items")
	var (
		id       string
		status   string
		search   string
		page     int
		pageSize int
	)
	fs.StringVar(&id, "id", "", "下载任务 ID（必填）")
	fs.StringVar(&status, "status", "", "按单文件项状态过滤")
	fs.StringVar(&search, "search", "", "按相对路径关键词筛选")
	fs.IntVar(&page, "page", 1, "页码（默认 1）")
	fs.IntVar(&pageSize, "page-size", 50, "每页条数（默认 50）")
	if err := r.parseSubcommandFlags(fs, args, downloadHelpText()); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return newUsageError("`115deck download items` 必须提供 --id <task_id>")
	}
	if page <= 0 || pageSize <= 0 {
		return newUsageError("--page 与 --page-size 必须 > 0")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	q := url.Values{}
	if strings.TrimSpace(status) != "" {
		q.Set("status", strings.TrimSpace(status))
	}
	if strings.TrimSpace(search) != "" {
		q.Set("search", strings.TrimSpace(search))
	}
	q.Set("page", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(pageSize))

	var resp download.ItemsPage
	path := "/api/v1/modules/download/tasks/" + url.PathEscape(id) + "/items"
	if _, err := client.DoJSON(ctx, http.MethodGet, path, q, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	if len(resp.Items) == 0 {
		_, _ = fmt.Fprintln(r.io.Stdout, "该下载任务暂无匹配文件明细。")
		return nil
	}
	tw := newTabWriter(r.io.Stdout)
	_, _ = fmt.Fprintln(tw, "ID\tSTATUS\tDOWNLOADED\tEXPECTED\tSHA1_VERIFIED\tATTEMPTS\tREL_PATH")
	for _, it := range resp.Items {
		sha1Short := "-"
		if it.VerifiedSHA1 != "" {
			sha1Short = truncateRunes(it.VerifiedSHA1, 12)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
			it.ID,
			it.Status,
			formatBytes(it.DownloadedBytes),
			formatBytes(it.ExpectedSize),
			sha1Short,
			it.Attempts,
			truncateRunes(it.RelPath, 52),
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(r.io.Stdout, "\nPage=%d  PageSize=%d  Total=%d\n", resp.Page, resp.PageSize, resp.Total)
	return nil
}

func (r *runner) runDownloadCreate(ctx context.Context, args []string) error {
	fs := r.newFlagSet("download create")
	var (
		accountID         string
		sourceType        string
		pickCode          string
		fileID            string
		fileName          string
		remotePath        string
		expectedSize      int64
		expectedSHA1      string
		cid               string
		remotePathDisplay string
		useCache          optionalBoolFlag
		name              string
		destSubdir        string
		conflictPolicy    string
		concurrency       int
		rateLimitKBps     int
	)
	fs.StringVar(&accountID, "account", "", "115 账号 ID（必填）")
	fs.StringVar(&sourceType, "source", "", "下载来源：file | dir（必填）")
	fs.StringVar(&pickCode, "pick-code", "", "单文件 pick_code（source=file 时必填）")
	fs.StringVar(&fileID, "file-id", "", "可选远端文件 ID")
	fs.StringVar(&fileName, "file-name", "", "单文件文件名（source=file 时必填）")
	fs.StringVar(&remotePath, "remote-path", "", "可选远端路径")
	fs.Int64Var(&expectedSize, "expected-size", 0, "可选预期文件字节数")
	fs.StringVar(&expectedSHA1, "expected-sha1", "", "可选预期 SHA-1（40 位十六进制）")
	fs.StringVar(&cid, "cid", "", "云端目录 CID（source=dir 时必填）")
	fs.StringVar(&remotePathDisplay, "remote-path-display", "", "可选远端展示路径")
	fs.Var(&useCache, "use-cache", "source=dir 时是否优先复用新鲜目录树缓存（默认 true）")
	fs.StringVar(&name, "name", "", "可选任务名称")
	fs.StringVar(&destSubdir, "dest-subdir", "", "相对于 DECK_DOWNLOAD_DIR 的目标子目录")
	fs.StringVar(&conflictPolicy, "conflict-policy", download.ConflictPolicySkipAndRecord, "冲突策略：skip_and_record | rename_with_suffix")
	fs.IntVar(&concurrency, "concurrency", 0, "并发数（1..4，0 表示默认 1）")
	fs.IntVar(&rateLimitKBps, "rate-limit-kbps", 0, "下载限速 KiB/s（0 表示不限速）")
	if err := r.parseSubcommandFlags(fs, args, downloadHelpText()); err != nil {
		return err
	}

	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return newUsageError("`115deck download create` 必须提供 --account <id>")
	}
	sourceType = strings.ToLower(strings.TrimSpace(sourceType))
	if sourceType != download.SourceTypeFile && sourceType != download.SourceTypeDir {
		return newUsageError("`115deck download create` 的 --source 仅支持 file 或 dir，收到 %q", sourceType)
	}
	if sourceType == download.SourceTypeFile {
		if strings.TrimSpace(pickCode) == "" || strings.TrimSpace(fileName) == "" {
			return newUsageError("source=file 时必须同时提供 --pick-code 与 --file-name")
		}
	}
	if sourceType == download.SourceTypeDir && strings.TrimSpace(cid) == "" {
		return newUsageError("source=dir 时必须提供 --cid <remote_cid>")
	}
	conflictPolicy = strings.ToLower(strings.TrimSpace(conflictPolicy))
	if conflictPolicy != "" &&
		conflictPolicy != download.ConflictPolicySkipAndRecord &&
		conflictPolicy != download.ConflictPolicyRenameWithSuffix {
		return newUsageError("--conflict-policy 仅支持 skip_and_record 或 rename_with_suffix（严禁覆盖），收到 %q", conflictPolicy)
	}
	if expectedSize < 0 || rateLimitKBps < 0 || concurrency < 0 {
		return newUsageError("--expected-size / --rate-limit-kbps / --concurrency 必须 >= 0")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	in := download.CreateTaskInput{
		AccountID:         accountID,
		Name:              strings.TrimSpace(name),
		SourceType:        sourceType,
		PickCode:          strings.TrimSpace(pickCode),
		FileID:            strings.TrimSpace(fileID),
		FileName:          strings.TrimSpace(fileName),
		RemotePath:        strings.TrimSpace(remotePath),
		ExpectedSize:      expectedSize,
		ExpectedSHA1:      strings.TrimSpace(expectedSHA1),
		RemoteCID:         strings.TrimSpace(cid),
		RemotePathDisplay: strings.TrimSpace(remotePathDisplay),
		UseCache:          useCache.Ptr(),
		DestSubdir:        strings.TrimSpace(destSubdir),
		ConflictPolicy:    conflictPolicy,
		Concurrency:       concurrency,
		RateLimitKBps:     rateLimitKBps,
	}
	var resp struct {
		Task download.Task `json:"task"`
	}
	if _, err := client.DoJSON(ctx, http.MethodPost, "/api/v1/modules/download/tasks", nil, in, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printDownloadTask(r.io.Stdout, resp.Task)
	return nil
}

func (r *runner) runDownloadFromCompare(ctx context.Context, args []string) error {
	fs := r.newFlagSet("download from-compare")
	var (
		runID          string
		accountID      string
		name           string
		destSubdir     string
		conflictPolicy string
		concurrency    int
		rateLimitKBps  int
		itemIDs        int64SliceFlag
	)
	fs.StringVar(&runID, "run", "", "离线比对批次 ID（必填）")
	fs.StringVar(&accountID, "account", "", "可选 115 账号 ID（省略时自动从比对批次解析）")
	fs.StringVar(&name, "name", "", "可选任务名称")
	fs.StringVar(&destSubdir, "dest-subdir", "", "相对于 DECK_DOWNLOAD_DIR 的目标子目录")
	fs.StringVar(&conflictPolicy, "conflict-policy", download.ConflictPolicySkipAndRecord, "冲突策略：skip_and_record | rename_with_suffix")
	fs.IntVar(&concurrency, "concurrency", 0, "并发数（1..4，0 表示默认 1）")
	fs.IntVar(&rateLimitKBps, "rate-limit-kbps", 0, "下载限速 KiB/s（0 表示不限速）")
	fs.Var(&itemIDs, "item-id", "可选限定比对明细 ID（可重复传入或逗号分隔）")
	if err := r.parseSubcommandFlags(fs, args, downloadHelpText()); err != nil {
		return err
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return newUsageError("`115deck download from-compare` 必须提供 --run <compare_run_id>")
	}
	conflictPolicy = strings.ToLower(strings.TrimSpace(conflictPolicy))
	if conflictPolicy != "" &&
		conflictPolicy != download.ConflictPolicySkipAndRecord &&
		conflictPolicy != download.ConflictPolicyRenameWithSuffix {
		return newUsageError("--conflict-policy 仅支持 skip_and_record 或 rename_with_suffix（严禁覆盖），收到 %q", conflictPolicy)
	}
	if rateLimitKBps < 0 || concurrency < 0 {
		return newUsageError("--rate-limit-kbps 与 --concurrency 必须 >= 0")
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}
	in := download.CreateTaskInput{
		AccountID:      strings.TrimSpace(accountID),
		Name:           strings.TrimSpace(name),
		SourceType:     download.SourceTypeCompareRemoteOnly,
		CompareRunID:   runID,
		ItemIDs:        []int64(itemIDs),
		DestSubdir:     strings.TrimSpace(destSubdir),
		ConflictPolicy: conflictPolicy,
		Concurrency:    concurrency,
		RateLimitKBps:  rateLimitKBps,
	}
	var resp struct {
		Task download.Task `json:"task"`
	}
	if _, err := client.DoJSON(ctx, http.MethodPost, "/api/v1/modules/download/tasks", nil, in, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printDownloadTask(r.io.Stdout, resp.Task)
	return nil
}

func (r *runner) runDownloadAction(ctx context.Context, args []string, action string) error {
	fs := r.newFlagSet("download " + action)
	var id string
	fs.StringVar(&id, "id", "", "下载任务 ID（必填）")
	if err := r.parseSubcommandFlags(fs, args, downloadHelpText()); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return newUsageError("`115deck download %s` 必须提供 --id <task_id>", action)
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	var resp struct {
		Task download.Task `json:"task"`
	}
	path := "/api/v1/modules/download/tasks/" + url.PathEscape(id) + "/" + action
	if _, err := client.DoJSON(ctx, http.MethodPost, path, nil, nil, &resp); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, resp)
	}
	printDownloadTask(r.io.Stdout, resp.Task)
	return nil
}

func printDownloadTask(w interface{ Write([]byte) (int, error) }, t download.Task) {
	printKV(w, [][2]string{
		{"Task ID", t.ID},
		{"Name", fallbackDash(t.Name)},
		{"Account ID", t.AccountID},
		{"Source Type", t.SourceType},
		{"Status", t.Status},
		{"Dest Subdir", fallbackDash(t.DestSubdir)},
		{"Conflict Policy", t.ConflictPolicy},
		{"Files", fmt.Sprintf("completed=%d skipped=%d conflict=%d failed=%d total=%d",
			t.CompletedFiles, t.SkippedFiles, t.ConflictFiles, t.FailedFiles, t.TotalFiles)},
		{"Bytes", fmt.Sprintf("%s / %s", formatBytes(t.DownloadedBytes), formatBytes(t.TotalBytes))},
		{"Rate Limit", fmt.Sprintf("%d KiB/s (concurrency=%d)", t.RateLimitKBps, t.Concurrency)},
		{"Resumable", formatBool(t.Resumable)},
		{"Error", fallbackDash(t.ErrorMessage)},
		{"Created At", formatTimeVal(t.CreatedAt)},
	})
}
