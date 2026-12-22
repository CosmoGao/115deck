package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/CosmoGao/115deck/internal/fileops"
)

func printInspection(w io.Writer, f fileops.Inspection) {
	var ancestors, reasons []string
	for _, dir := range f.Ancestors {
		ancestors = append(ancestors, fmt.Sprintf("%q (%s)", dir.Name, dir.CID))
	}
	for _, op := range slices.Sorted(maps.Keys(f.UnavailableReasons)) {
		reasons = append(reasons, op+"="+f.UnavailableReasons[op])
	}
	kind := "file"
	if f.IsDir {
		kind = "directory"
	}
	printKV(w, [][2]string{
		{"file_id", f.FileID}, {"parent_cid", f.ParentCID},
		{"ancestors", fallbackDash(strings.Join(ancestors, " → "))},
		{"name", strconv.Quote(f.Name)}, {"type", kind}, {"size", fmt.Sprintf("%d B", f.Size)},
		{"sha1", fallbackDash(f.SHA1)}, {"checksum_available", strconv.FormatBool(f.ChecksumAvailable)},
		{"channel_used", string(f.ChannelUsed)},
		{"allowed_operations", fallbackDash(strings.Join(f.AllowedOperations, ", "))},
		{"unavailable_reasons", fallbackDash(strings.Join(reasons, ", "))},
	})
}

func (r *runner) showFileOpsPlan(plan fileops.Plan) error {
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, plan)
	}
	printPlanSummary(r.io.Stdout, plan)
	return nil
}

func printPlanSummary(w io.Writer, p fileops.Plan) {
	printKV(w, [][2]string{
		{"plan_id", p.ID}, {"account_id", p.AccountID}, {"status", p.Status},
		{"channel_planned", string(p.ChannelPlanned)}, {"channel_used", fallbackDash(string(p.ChannelUsed))},
		{"plan_digest", p.PlanDigest}, {"expires_at", p.ExpiresAt},
		{"recycle_count", strconv.Itoa(p.RecycleCount)},
		{"total_items", strconv.Itoa(p.TotalItems)},
		{"results", fmt.Sprintf("succeeded=%d  skipped=%d  failed=%d  needs_manual=%d  reverted=%d",
			p.SucceededCount, p.SkippedCount, p.FailedCount, p.NeedsManualCount, p.RevertedCount)},
		{"error", fallbackDash(p.ErrorMessage)},
	})
}

func printFileOpsList(w io.Writer, plans fileops.Page[fileops.Plan]) error {
	tw := newTabWriter(w)
	fmt.Fprintln(tw, "PLAN_ID\tACCOUNT\tSTATUS\tCHANNEL_PLANNED\tCHANNEL_USED\tTOTAL\tSUCCEEDED\tSKIPPED\tFAILED\tNEEDS_MANUAL\tREVERTED")
	for _, p := range plans.Items {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\n", p.ID, p.AccountID, p.Status,
			p.ChannelPlanned, fallbackDash(string(p.ChannelUsed)), p.TotalItems, p.SucceededCount, p.SkippedCount,
			p.FailedCount, p.NeedsManualCount, p.RevertedCount)
	}
	fmt.Fprintf(tw, "Showing=%d  Total=%d\n", len(plans.Items), plans.Total)
	return tw.Flush()
}

func printPreview(w io.Writer, p fileops.Plan) error {
	printPlanSummary(w, p)
	fmt.Fprintf(w, "\n拟新建目录 planned_mkdirs (%d)\n", len(p.PlannedMkdirs))
	for _, d := range p.PlannedMkdirs {
		fmt.Fprintf(w, "  [%s] %q  %s\n", d.RootCID, d.RelDir, d.Status)
	}
	fmt.Fprintln(w, "\n保留项 preserved_siblings")
	for _, group := range p.PreservedSiblings {
		fmt.Fprintf(w, "  [%s] %d 项 %q\n", group.ParentCID, group.Count, group.Names)
	}
	if err := printFileOpsItems(w, p.Items); err != nil {
		return err
	}
	// 重复预览可能返回已执行的计划，只为完整的待确认计划提供命令。
	if p.Status == "previewed" && p.TotalItems == len(p.Items) && p.TotalItems > 0 &&
		fileOpsIDPattern.MatchString(p.ID) && planDigestPattern.MatchString(p.PlanDigest) {
		fmt.Fprintf(w, "\n核对以上清单后执行\n115deck fileops execute --plan-id %s --digest %s --confirm", p.ID, p.PlanDigest)
		if p.HasRecycle {
			fmt.Fprintf(w, " --confirm-recycle --recycle-count %d", p.RecycleCount)
		}
		fmt.Fprintln(w)
	}
	return nil
}

func printFileOpsStatus(w io.Writer, p fileops.Plan, page fileops.Page[fileops.Item]) error {
	printPlanSummary(w, p)
	if err := printFileOpsItems(w, page.Items); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "Page=%d  PageSize=%d  Total=%d\n", page.Page, page.PageSize, page.Total)
	return err
}

func printFileOpsItems(w io.Writer, items []fileops.Item) error {
	tw := newTabWriter(w)
	fmt.Fprintln(tw, "\nITEM_ID\tFILE_ID\tACTION\t原位置 → 目标位置 [CID]\tSTATUS\tREASON_CODE\tRECYCLE_ITEM_ID\t恢复指引")
	for _, i := range items {
		source := "-"
		if i.BeforePathDisplay != "" {
			source = strconv.Quote(i.BeforePathDisplay)
		} else if i.BeforeName != "" {
			source = fmt.Sprintf("[%s] %q", i.BeforeParentCID, i.BeforeName)
		}
		target := "回收站"
		if i.Action != "recycle" {
			target = fmt.Sprintf("[%s] %q", i.TargetRootCID, i.TargetRelPath)
		}
		hint := "-"
		if h := i.RecoveryHint; h != nil {
			hint = fmt.Sprintf("[%s] %q", h.ParentCID, h.Instructions)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s → %s\t%s\t%s\t%s\t%s\n",
			i.ID, fallbackDash(i.FileID), i.Action, source, target, i.Status, fallbackDash(i.ReasonCode), fallbackDash(i.RecycleItemID), hint)
	}
	return tw.Flush()
}
