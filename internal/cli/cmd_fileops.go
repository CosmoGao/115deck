package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/CosmoGao/115deck/internal/fileops"
)

const fileOpsPlansPath = "/api/v1/modules/fileops/plans"

var (
	planDigestPattern = regexp.MustCompile("^[0-9a-f]{64}$")
	fileOpsIDPattern  = regexp.MustCompile("^[a-zA-Z0-9_-]+$")
)

func (r *runner) runFileOps(ctx context.Context, args []string) error {
	sub, args, err := r.consumeGroupSubcommand(args, "fileops", fileOpsHelpText())
	if err != nil {
		return err
	}
	fs := r.newFlagSet("fileops " + sub)
	switch sub {
	case "inspect":
		account := fs.String("account-id", "", "账号 ID")
		id := fs.String("file-id", "", "云端文件 ID")
		if err := r.parseFileOpsFlags(fs, args); err != nil {
			return err
		}
		if !fileOpsIDPattern.MatchString(*account) || !validCloudID(*id) {
			return newUsageError("inspect 必须提供 --account-id 和十进制 --file-id")
		}
		path := "/api/v1/accounts/" + *account + "/files/" + *id
		var info fileops.Inspection
		if err := r.fileOpsRequest(ctx, http.MethodGet, path, nil, nil, &info); err != nil {
			return err
		}
		if r.globals.JSON {
			return writeJSON(r.io.Stdout, info)
		}
		printInspection(r.io.Stdout, info)
		return nil
	case "preview":
		return r.previewFileOps(ctx, fs, args)
	case "list", "status":
		return r.queryFileOps(ctx, sub, fs, args)
	case "execute", "retry-failed", "cancel", "revert":
		return r.changeFileOps(ctx, sub, fs, args)
	default:
		return newUsageError("未知 fileops 子命令，请运行 115deck fileops --help 查看用法")
	}
}

func (r *runner) fileOpsRequest(ctx context.Context, method, path string, q url.Values, body, dst any) error {
	if strings.TrimSpace(r.globals.APIKey) == "" {
		return newAuthError("fileops 需要通过 DECK_API_KEY 或 --api-key 提供密钥")
	}
	client, err := r.newClient()
	if err != nil {
		return err
	}
	_, err = client.DoJSON(ctx, method, path, q, body, dst)
	return err
}

func validCloudID(id string) bool {
	n, err := strconv.ParseUint(id, 10, 64)
	return err == nil && strconv.FormatUint(n, 10) == id
}

func (r *runner) parseFileOpsFlags(fs *flag.FlagSet, args []string) error {
	if err := r.parseSubcommandFlags(fs, args, fileOpsHelpText()); err != nil {
		return err
	}
	// flag.Func 发生解析错误时会回显原值，幂等键须在解析后校验。
	if hasAnyFlag(fs, "idempotency-key") {
		key := fs.Lookup("idempotency-key").Value.String()
		if key == "" || len(key) > 256 || strings.TrimSpace(key) != key || strings.IndexFunc(key, unicode.IsControl) >= 0 {
			return newUsageError("幂等键 --idempotency-key 必须为 1 至 256 字节，不含控制字符或首尾空白")
		}
	}
	return nil
}

// 请求只发送所选模式的字段，保留清单中各动作省略的可选字段。
type previewInput struct {
	AccountID      string          `json:"account_id"`
	Items          json.RawMessage `json:"items,omitempty"`
	CompareRunID   string          `json:"compare_run_id,omitempty"`
	CompareItemIDs []int64         `json:"compare_item_ids,omitempty"`
	TargetRootCID  string          `json:"target_root_cid,omitempty"`
	Action         string          `json:"action,omitempty"`
	PreviewKey     string          `json:"preview_idempotency_key,omitempty"`
}

func (r *runner) previewFileOps(ctx context.Context, fs *flag.FlagSet, args []string) error {
	var req previewInput
	fs.StringVar(&req.AccountID, "account-id", "", "账号 ID")
	file := fs.String("items-file", "", "JSON 动作数组文件")
	fs.StringVar(&req.CompareRunID, "compare-run", "", "比对批次 ID")
	ids := fs.String("item-ids", "", "逗号分隔的比对明细 ID")
	fs.StringVar(&req.TargetRootCID, "target-root-cid", "", "目标根目录 CID")
	fs.StringVar(&req.Action, "action", "organize", "organize 或 recycle")
	fs.StringVar(&req.PreviewKey, "idempotency-key", "", "预览幂等键")
	if err := r.parseFileOpsFlags(fs, args); err != nil {
		return err
	}
	if strings.TrimSpace(req.AccountID) == "" {
		return newUsageError("preview 必须提供 --account-id")
	}
	if hasAnyFlag(fs, "items-file") {
		if hasAnyFlag(fs, "compare-run", "item-ids", "target-root-cid", "action") {
			return newUsageError("--items-file 与比对参数不能混用")
		}
		req.Action = ""
		data, err := readFileOpsItems(*file)
		if err != nil {
			return err
		}
		req.Items = data
	} else {
		if strings.TrimSpace(req.CompareRunID) == "" || *ids == "" || !validCloudID(req.TargetRootCID) {
			return newUsageError("请提供 --items-file 或同时提供 --compare-run、--item-ids 和十进制 --target-root-cid")
		}
		if req.Action != "organize" && req.Action != "recycle" {
			return newUsageError("--action 仅支持 organize 或 recycle")
		}
		seen := make(map[int64]bool)
		for _, part := range strings.Split(*ids, ",") {
			id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
			if err != nil || id < 1 || seen[id] || len(seen) >= 2000 {
				return newUsageError("--item-ids 必须为逗号分隔的正整数，不能留空或重复，最多 2000 项")
			}
			seen[id] = true
			req.CompareItemIDs = append(req.CompareItemIDs, id)
		}
	}
	var plan fileops.Plan
	if err := r.fileOpsRequest(ctx, http.MethodPost, fileOpsPlansPath, nil, req, &plan); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, plan)
	}
	return printPreview(r.io.Stdout, plan)
}

func hasAnyFlag(fs *flag.FlagSet, names ...string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		found = found || slices.Contains(names, f.Name)
	})
	return found
}

func readFileOpsItems(path string) (json.RawMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, newUsageError("无法打开 --items-file，请检查文件及读取权限")
	}
	defer f.Close()
	const maxSize = 2 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil || len(data) > maxSize || !utf8.Valid(data) {
		return nil, newUsageError("--items-file 必须为可读取的 UTF-8 文件，最大 2 MiB")
	}
	var items []fileops.ItemInput
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&items) != nil || len(bytes.TrimSpace(data[dec.InputOffset():])) != 0 || len(items) == 0 || len(items) > 2000 {
		return nil, newUsageError("--items-file 须为单个 JSON 数组，含 1 至 2000 项有效动作")
	}
	seen := make(map[string]bool)
	for i, item := range items {
		if !validFileOpsItem(item) || seen[item.FileID] {
			return nil, newUsageError("--items-file 第 %d 项动作、文件 ID 或目标无效，或文件重复", i+1)
		}
		if item.FileID != "" {
			seen[item.FileID] = true
		}
	}
	return data, nil
}

func validFileOpsItem(i fileops.ItemInput) bool {
	if i.Action != "mkdir" && (!validCloudID(i.FileID) || i.FileID == "0") {
		return false
	}
	if i.TargetParentCID != "" && (!validCloudID(i.TargetParentCID) || i.TargetRootCID != "") ||
		i.TargetRootCID != "" && !validCloudID(i.TargetRootCID) ||
		i.TargetRelPath != "" && i.TargetRootCID == "" {
		return false
	}
	target := i.TargetRootCID != "" || i.TargetParentCID != ""
	name := i.TargetName != "" || i.TargetRelPath != ""
	switch i.Action {
	case "mkdir":
		return i.FileID == "" && target && name
	case "move_and_rename":
		return target && name
	case "move":
		return target
	case "rename":
		return name
	case "recycle":
		return !target && !name
	default:
		return false
	}
}

func (r *runner) changeFileOps(ctx context.Context, sub string, fs *flag.FlagSet, args []string) error {
	id := fs.String("plan-id", "", "计划 ID")
	var confirm bool
	var itemID string
	var exec fileops.ExecuteRequest
	if sub != "cancel" {
		fs.BoolVar(&confirm, "confirm", false, "确认本次操作")
	}
	if sub == "execute" || sub == "retry-failed" {
		fs.StringVar(&exec.IdempotencyKey, "idempotency-key", "", "执行或重试幂等键")
	}
	switch sub {
	case "execute":
		fs.StringVar(&exec.PlanDigest, "digest", "", "预览计划摘要")
		fs.BoolVar(&exec.ConfirmRecycle, "confirm-recycle", false, "确认移入回收站")
		fs.IntVar(&exec.ExpectedRecycleCount, "recycle-count", 0, "预览回收项数")
	case "revert":
		fs.StringVar(&itemID, "item-id", "", "计划明细 ID")
	}
	if err := r.parseFileOpsFlags(fs, args); err != nil {
		return err
	}
	if !fileOpsIDPattern.MatchString(*id) {
		return newUsageError("%s 必须提供有效的 --plan-id", sub)
	}
	if sub == "execute" && (!confirm || !planDigestPattern.MatchString(exec.PlanDigest)) {
		return newUsageError("请先预览并核对计划，再传入 --digest <64 位小写十六进制 plan_digest> 和 --confirm")
	}
	if sub != "cancel" && !confirm {
		return newUsageError("%s 必须提供 --confirm", sub)
	}
	path := fileOpsPlansPath + "/" + *id
	var body any
	switch sub {
	case "execute":
		if hasAnyFlag(fs, "confirm-recycle", "recycle-count") && (!exec.ConfirmRecycle || exec.ExpectedRecycleCount < 1) {
			return newUsageError("回收须同时提供 --confirm-recycle 和预览中的 --recycle-count <正整数>")
		}
		// 服务端要求执行幂等键。摘要已绑定计划和主体，重复提交同一份确认会得到同一个键。
		if exec.IdempotencyKey == "" {
			exec.IdempotencyKey = "cli-execute-" + exec.PlanDigest
		}
		body = exec
	case "retry-failed":
		body = fileops.RetryRequest{IdempotencyKey: exec.IdempotencyKey}
	case "revert":
		if !fileOpsIDPattern.MatchString(itemID) {
			return newUsageError("revert 必须提供计划明细 --item-id")
		}
		var item fileops.Item
		if err := r.fileOpsRequest(ctx, http.MethodPost, path+"/items/"+itemID+"/revert", nil, nil, &item); err != nil {
			return err
		}
		if r.globals.JSON {
			return writeJSON(r.io.Stdout, item)
		}
		return printFileOpsItems(r.io.Stdout, []fileops.Item{item})
	}
	var plan fileops.Plan
	if err := r.fileOpsRequest(ctx, http.MethodPost, path+"/"+sub, nil, body, &plan); err != nil {
		return err
	}
	return r.showFileOpsPlan(plan)
}

func (r *runner) queryFileOps(ctx context.Context, sub string, fs *flag.FlagSet, args []string) error {
	status := fs.String("status", "", "状态筛选")
	var id, account string
	var items bool
	var page, size int
	if sub == "list" {
		fs.StringVar(&account, "account-id", "", "按账号筛选")
		fs.IntVar(&size, "limit", 50, "返回条数上限")
	} else {
		fs.StringVar(&id, "plan-id", "", "计划 ID")
		fs.BoolVar(&items, "items", false, "列出明细")
		fs.IntVar(&page, "page", 1, "页码")
		fs.IntVar(&size, "page-size", 50, "每页条数")
	}
	if err := r.parseFileOpsFlags(fs, args); err != nil {
		return err
	}
	if size < 1 || size > 200 {
		return newUsageError("--limit 或 --page-size 的范围为 1 至 200")
	}
	q := url.Values{}
	if s := strings.TrimSpace(*status); s != "" {
		q.Set("status", s)
	}
	if sub == "list" {
		if s := strings.TrimSpace(account); s != "" {
			q.Set("account_id", s)
		}
		q.Set("limit", strconv.Itoa(size))
		var plans fileops.Page[fileops.Plan]
		if err := r.fileOpsRequest(ctx, http.MethodGet, fileOpsPlansPath, q, nil, &plans); err != nil {
			return err
		}
		if r.globals.JSON {
			return writeJSON(r.io.Stdout, plans)
		}
		return printFileOpsList(r.io.Stdout, plans)
	}
	if !fileOpsIDPattern.MatchString(id) || page < 1 || page > 1<<30 {
		return newUsageError("status 必须提供有效的 --plan-id，--page 范围为 1 至 1073741824")
	}
	if !items && hasAnyFlag(fs, "status", "page", "page-size") {
		return newUsageError("明细筛选和分页需要 --items")
	}
	path := fileOpsPlansPath + "/" + id
	var plan fileops.Plan
	if err := r.fileOpsRequest(ctx, http.MethodGet, path, nil, nil, &plan); err != nil {
		return err
	}
	// 计划详情自带全部明细。按页查询时只输出服务端筛选后的条目。
	plan.Items = nil
	if !items {
		return r.showFileOpsPlan(plan)
	}
	q.Set("page", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(size))
	var result struct {
		Plan fileops.Plan `json:"plan"`
		fileops.Page[fileops.Item]
	}
	result.Plan = plan
	if err := r.fileOpsRequest(ctx, http.MethodGet, path+"/items", q, nil, &result.Page); err != nil {
		return err
	}
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, result)
	}
	return printFileOpsStatus(r.io.Stdout, plan, result.Page)
}
