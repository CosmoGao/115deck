package naming

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
)

func setupNamingTestDB(t *testing.T) *db.DB {
	t.Helper()
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "naming_test.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := d.Migrate(ctx); err != nil {
		_ = d.Close()
		t.Fatalf("migrate test db: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func seedAccount(t *testing.T, d *db.DB, accountID string) {
	t.Helper()
	ts := "2026-06-01T00:00:00Z"
	if _, err := d.ExecContext(context.Background(), `
		INSERT INTO accounts (id, name, created_at, updated_at)
		VALUES (?, 'Test Account', ?, ?)`, accountID, ts, ts); err != nil {
		t.Fatalf("seed account %s: %v", accountID, err)
	}
}

func TestAllFiveRuleCategoriesAndSafeProposals(t *testing.T) {
	// 构造覆盖全部 5 大类（9 项规则）的树节点，包括中文超 255 字节与各类边界。
	longChinese := strings.Repeat("电影归档", 25) + ".mkv" // 25*12 + 4 = 304 UTF-8 bytes > 255
	if len([]byte(longChinese)) <= MaxSegmentUTF8Bytes {
		t.Fatalf("expected longChinese > 255 bytes, got %d", len([]byte(longChinese)))
	}

	deepParent := strings.Repeat("dirseg1234567890/", 245) // 245 * 17 = 4165 bytes > 4096
	deepParent = strings.TrimSuffix(deepParent, "/")

	entries := []EntryInput{
		// 1. 前导/尾随空格与去空格撞名
		{RelPath: " solo.txt", Name: " solo.txt"},
		{RelPath: "dup.txt", Name: "dup.txt"},
		{RelPath: " dup.txt", Name: " dup.txt"},
		{RelPath: "dup.txt ", Name: "dup.txt "},
		// 2. UTF-8 > 255 字节、8.3 短名、全路径 > 4096
		{RelPath: longChinese, Name: longChinese},
		{RelPath: "DOCUME~1.TXT", Name: "DOCUME~1.TXT"},
		{RelPath: "PROGRA~1", Name: "PROGRA~1", IsDir: true},
		{RelPath: deepParent + "/leaf.bin", ParentRelPath: deepParent, Name: "leaf.bin"},
		// 3. 非法控制字符
		{RelPath: "bad\tctrl\n.txt", Name: "bad\tctrl\n.txt"},
		{RelPath: "del\x7fchar.txt", Name: "del\x7fchar.txt"},
		// 4. 跨平台非法字符、尾随点号、Windows 保留名
		{RelPath: `inv<a:b>"|?*.mp4`, Name: `inv<a:b>"|?*.mp4`},
		{RelPath: "trailing.", Name: "trailing."},
		{RelPath: "CON", Name: "CON"},
		{RelPath: "nul.tar.gz", Name: "nul.tar.gz"},
		{RelPath: "COM9.log", Name: "COM9.log"},
		{RelPath: "LPT1", Name: "LPT1"},
		// 正常不误报样本
		{RelPath: "CONSOLE.txt", Name: "CONSOLE.txt"},
		{RelPath: "COM0.txt", Name: "COM0.txt"},
		{RelPath: "normal_file.mkv", Name: "normal_file.mkv"},
		// 5. 同目录大小写碰撞
		{RelPath: "photos/Sunset.JPG", ParentRelPath: "photos", Name: "Sunset.JPG"},
		{RelPath: "photos/sunset.jpg", ParentRelPath: "photos", Name: "sunset.jpg"},
	}

	items := EvaluateTree(entries, true)
	byRel := make(map[string]AuditItem, len(items))
	for _, it := range items {
		byRel[it.RelPath] = it
	}

	// 正常样本绝不误报。
	for _, clean := range []string{"dup.txt", "CONSOLE.txt", "COM0.txt", "normal_file.mkv"} {
		if it, found := byRel[clean]; found {
			t.Fatalf("clean entry %q should not be flagged, got %+v", clean, it)
		}
	}

	// 1a. 前导空格
	solo := mustFindItem(t, byRel, " solo.txt")
	assertHasCode(t, solo, RuleLeadingTrailingSpace)
	if solo.Severity != SeverityError || !solo.Fixable || solo.ProposedName != "solo.txt" {
		t.Fatalf("unexpected solo item: %+v", solo)
	}

	// 1b. 去空格同级撞名（与既有 dup.txt 撞名，且两个带空格兄弟彼此生成不同候选名）
	dupA := mustFindItem(t, byRel, " dup.txt")
	dupB := mustFindItem(t, byRel, "dup.txt ")
	assertHasCode(t, dupA, RuleLeadingTrailingSpaceCollision)
	assertHasCode(t, dupB, RuleLeadingTrailingSpaceCollision)
	if !dupA.Fixable || !dupB.Fixable {
		t.Fatalf("expected colliding space items to receive collision-free fix proposals: %+v / %+v", dupA, dupB)
	}
	if dupA.ProposedName == "dup.txt" || dupB.ProposedName == "dup.txt" || dupA.ProposedName == dupB.ProposedName {
		t.Fatalf("expected unique non-colliding proposals, got %q and %q", dupA.ProposedName, dupB.ProposedName)
	}

	// 2a. 中文 > 255 UTF-8 字节安全截断
	longItem := mustFindItem(t, byRel, longChinese)
	assertHasCode(t, longItem, RuleUTF8LengthExceeded)
	if longItem.Severity != SeverityError || !longItem.Fixable {
		t.Fatalf("expected error & fixable for long chinese filename, got %+v", longItem)
	}
	if !utf8.ValidString(longItem.ProposedName) {
		t.Fatalf("truncated Chinese filename broke UTF-8 boundary: %q", longItem.ProposedName)
	}
	if len([]byte(longItem.ProposedName)) > MaxSegmentUTF8Bytes {
		t.Fatalf("truncated filename still > 255 bytes (%d): %q", len([]byte(longItem.ProposedName)), longItem.ProposedName)
	}
	if !strings.HasSuffix(longItem.ProposedName, ".mkv") {
		t.Fatalf("expected .mkv extension preserved, got %q", longItem.ProposedName)
	}

	// 2b. 8.3 短名截断风险（仅 warning，不可盲目自动重命名）
	shortFile := mustFindItem(t, byRel, "DOCUME~1.TXT")
	assertHasCode(t, shortFile, RuleShortName8Dot3Risk)
	if shortFile.Severity != SeverityWarning || shortFile.Fixable {
		t.Fatalf("expected warning & non-fixable for 8.3 short name, got %+v", shortFile)
	}
	shortDir := mustFindItem(t, byRel, "PROGRA~1")
	assertHasCode(t, shortDir, RuleShortName8Dot3Risk)

	// 2c. 全路径 > 4096 字节
	deepItem := mustFindItem(t, byRel, deepParent+"/leaf.bin")
	assertHasCode(t, deepItem, RulePathTooLong)
	if deepItem.Severity != SeverityWarning || deepItem.Fixable {
		t.Fatalf("expected warning & non-fixable for path_too_long, got %+v", deepItem)
	}

	// 3. 控制字符
	ctrlItem := mustFindItem(t, byRel, "bad\tctrl\n.txt")
	assertHasCode(t, ctrlItem, RuleIllegalControlChar)
	if ctrlItem.Severity != SeverityError || !ctrlItem.Fixable || strings.ContainsAny(ctrlItem.ProposedName, "\t\n") {
		t.Fatalf("unexpected control char item: %+v", ctrlItem)
	}
	delItem := mustFindItem(t, byRel, "del\x7fchar.txt")
	assertHasCode(t, delItem, RuleIllegalControlChar)

	// 4a. 跨平台非法字符
	invItem := mustFindItem(t, byRel, `inv<a:b>"|?*.mp4`)
	assertHasCode(t, invItem, RuleCrossPlatformIllegalChar)
	if invItem.Severity != SeverityWarning || !invItem.Fixable || strings.ContainsAny(invItem.ProposedName, `<>:"\|?*`) {
		t.Fatalf("unexpected cross-platform illegal item: %+v", invItem)
	}

	// 4b. 尾随点号
	dotItem := mustFindItem(t, byRel, "trailing.")
	assertHasCode(t, dotItem, RuleTrailingDot)
	if dotItem.Severity != SeverityWarning || !dotItem.Fixable || dotItem.ProposedName != "trailing" {
		t.Fatalf("unexpected trailing dot item: %+v", dotItem)
	}

	// 4c. Windows 保留名
	for _, tc := range []struct {
		orig string
		want string
	}{
		{"CON", "CON_safe"},
		{"nul.tar.gz", "nul_safe.tar.gz"},
		{"COM9.log", "COM9_safe.log"},
		{"LPT1", "LPT1_safe"},
	} {
		it := mustFindItem(t, byRel, tc.orig)
		assertHasCode(t, it, RuleWindowsReservedName)
		if it.Severity != SeverityWarning || !it.Fixable || it.ProposedName != tc.want {
			t.Fatalf("reserved name %q: want proposed=%q fixable=true, got %+v", tc.orig, tc.want, it)
		}
	}

	// 5. 同目录大小写碰撞
	canon := mustFindItem(t, byRel, "photos/Sunset.JPG")
	peer := mustFindItem(t, byRel, "photos/sunset.jpg")
	assertHasCode(t, canon, RuleCaseInsensitiveCollision)
	assertHasCode(t, peer, RuleCaseInsensitiveCollision)
	if canon.Fixable {
		t.Fatalf("canonical case entry should be retained without rename, got %+v", canon)
	}
	if !peer.Fixable || peer.ProposedRelPath != "photos/sunset_1.jpg" {
		t.Fatalf("non-canonical case peer should propose photos/sunset_1.jpg, got %+v", peer)
	}
}

func TestLocalAuditReadOnlyAndZeroWrites(t *testing.T) {
	d := setupNamingTestDB(t)
	bus := events.NewMemoryBus()
	subCh, cancelSub := bus.Subscribe(context.Background(), 16)
	defer cancelSub()

	srcDir := t.TempDir()
	// 构造真实源目录夹具（含违规目录、违规文件、默认排除目录/文件、自定义排除与符号链接）。
	mustMkdirAll(t, filepath.Join(srcDir, " bad dir "))
	mustMkdirAll(t, filepath.Join(srcDir, "@eaDir"))
	mustMkdirAll(t, filepath.Join(srcDir, "ignored_custom"))
	mustWriteFile(t, filepath.Join(srcDir, " bad dir ", "inner:1.txt"), "hello")
	mustWriteFile(t, filepath.Join(srcDir, " bad dir ", "clean.txt"), "ok")
	mustWriteFile(t, filepath.Join(srcDir, "@eaDir", " bad_excluded "), "skip-me")
	mustWriteFile(t, filepath.Join(srcDir, ".DS_Store"), "skip-ds")
	mustWriteFile(t, filepath.Join(srcDir, "ignored_custom", " bad_custom "), "skip-custom")
	mustWriteFile(t, filepath.Join(srcDir, "CON.txt"), "reserved")
	if err := os.Symlink(filepath.Join(srcDir, "CON.txt"), filepath.Join(srcDir, " bad_symlink ")); err != nil {
		t.Fatalf("create symlink fixture: %v", err)
	}

	beforeSnapshot := snapshotDirTree(t, srcDir)

	fixedNow := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	svc := NewService(ServiceConfig{
		DB:       d,
		EventBus: bus,
		Clock:    func() time.Time { return fixedNow },
	})

	run, err := svc.RunAuditSync(context.Background(), StartAuditInput{
		SourceType:   SourceTypeLocal,
		LocalRoot:    srcDir,
		ExcludeRules: []string{"ignored_custom"},
	})
	if err != nil {
		t.Fatalf("RunAuditSync failed: %v", err)
	}
	if run.Status != StatusCompleted {
		t.Fatalf("expected status completed, got %q (err=%q)", run.Status, run.ErrorMessage)
	}
	// 应检测 4 项非排除条目：" bad dir "（目录）、" bad dir /inner:1.txt"、" bad dir /clean.txt"、"CON.txt"
	if run.ScannedEntries != 4 {
		t.Fatalf("expected 4 scanned entries, got %d", run.ScannedEntries)
	}
	// 3 项存在命名问题：" bad dir "（error）、" bad dir /inner:1.txt"（warning）、"CON.txt"（warning）
	if run.IssueCount != 3 || run.ErrorCount != 1 || run.WarningCount != 2 || run.FixableCount != 3 {
		t.Fatalf("unexpected audit counts: %+v", run)
	}
	if run.SourceMountStatus != "ro" && run.SourceMountStatus != "rw" && run.SourceMountStatus != "unknown" {
		t.Fatalf("unexpected source_mount_status: %q", run.SourceMountStatus)
	}

	// 验证源目录在体检全过程严格零写入、零修改。
	afterSnapshot := snapshotDirTree(t, srcDir)
	if beforeSnapshot != afterSnapshot {
		t.Fatalf("source directory mutated during read-only naming audit!\nbefore:\n%s\nafter:\n%s", beforeSnapshot, afterSnapshot)
	}

	// 验证 ListItems 多条件筛选与分页。
	errOnly, err := svc.ListItems(context.Background(), run.ID, ItemsFilter{Severity: SeverityError})
	if err != nil || errOnly.Total != 1 || errOnly.Items[0].RelPath != " bad dir " {
		t.Fatalf("expected 1 error item ' bad dir ', got %+v err=%v", errOnly, err)
	}
	byRule, err := svc.ListItems(context.Background(), run.ID, ItemsFilter{RuleCode: RuleWindowsReservedName})
	if err != nil || byRule.Total != 1 || byRule.Items[0].Name != "CON.txt" {
		t.Fatalf("expected 1 windows_reserved_name item, got %+v err=%v", byRule, err)
	}
	fixTrue := true
	paged, err := svc.ListItems(context.Background(), run.ID, ItemsFilter{Fixable: &fixTrue, Page: 1, PageSize: 2})
	if err != nil || paged.Total != 3 || len(paged.Items) != 2 {
		t.Fatalf("unexpected paginated items: %+v err=%v", paged, err)
	}

	// 验证 SSE 事件已发布且绝不泄露宿主机 local_root 绝对路径。
	var gotCompleted bool
	for {
		select {
		case evt := <-subCh:
			if evt.Type != EventNamingUpdated {
				continue
			}
			payloadStr := fmt.Sprintf("%v", evt.Payload)
			if strings.Contains(payloadStr, srcDir) {
				t.Fatalf("SSE event leaked host local_root %q: %s", srcDir, payloadStr)
			}
			if m, ok := evt.Payload.(map[string]any); ok && m["status"] == StatusCompleted {
				gotCompleted = true
			}
		default:
			goto doneDrain
		}
	}
doneDrain:
	if !gotCompleted {
		t.Fatalf("expected insights.naming_updated completed event on bus")
	}
}

func TestRemoteSnapshotAuditReconstructsMissingRelPathAndForbidsFixScript(t *testing.T) {
	d := setupNamingTestDB(t)
	seedAccount(t, d, "acc-remote")

	ts := "2026-06-15T12:00:00Z"
	// 插入云端树缓存，刻意留空 rel_path 验证按 parent_cid 链路自动拼接，并植入一个环节点测试防死循环。
	rows := []struct {
		id, fid, pid, name string
		isDir              int
	}{
		{"r1", "dir-root", "0", "Media", 1},
		{"r2", "dir-bad", "dir-root", " bad folder ", 1},
		{"r3", "f-bad", "dir-bad", "clip:01.mkv", 0},
		{"r4", "f-ok", "dir-root", "clean.mkv", 0},
		{"r5", "f-case-1", "dir-root", "Cover.jpg", 0},
		{"r6", "f-case-2", "dir-root", "cover.jpg", 0},
		// 自环/互环脏数据，确保扫描绝不死循环。
		{"r7", "cyc-a", "cyc-b", "loopA", 1},
		{"r8", "cyc-b", "cyc-a", "loopB", 1},
	}
	for _, r := range rows {
		if _, err := d.ExecContext(context.Background(), `
			INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, cached_at, snapshot_id, rel_path)
			VALUES (?, 'acc-remote', ?, ?, ?, ?, 1024, 'ABCD', 'pc', ?, '', '')`,
			r.id, r.fid, r.pid, r.name, r.isDir, ts); err != nil {
			t.Fatalf("seed remote_tree_cache %s: %v", r.id, err)
		}
	}

	svc := NewService(ServiceConfig{DB: d})
	run, err := svc.RunAuditSync(context.Background(), StartAuditInput{
		SourceType: SourceTypeRemoteSnapshot,
		AccountID:  "acc-remote",
		RemoteCID:  "dir-root",
	})
	if err != nil {
		t.Fatalf("RunAuditSync remote_snapshot failed: %v", err)
	}
	if run.Status != StatusCompleted {
		t.Fatalf("expected completed, got %+v", run)
	}
	// dir-root 子树含 5 项：dir-bad, f-bad, f-ok, f-case-1, f-case-2
	if run.ScannedEntries != 5 {
		t.Fatalf("expected 5 scanned entries under dir-root, got %d", run.ScannedEntries)
	}
	// 云端只读审计红线：fixable_count 必须恒为 0！
	if run.FixableCount != 0 {
		t.Fatalf("remote_snapshot audit MUST NOT mark any item fixable, got fixable_count=%d", run.FixableCount)
	}
	if run.IssueCount != 4 {
		t.Fatalf("expected 4 issues (dir-bad, f-bad, Cover.jpg, cover.jpg), got %d", run.IssueCount)
	}

	page, err := svc.ListItems(context.Background(), run.ID, ItemsFilter{PageSize: 50})
	if err != nil {
		t.Fatalf("ListItems failed: %v", err)
	}
	foundNested := false
	for _, it := range page.Items {
		if it.Fixable {
			t.Fatalf("remote item must never be fixable: %+v", it)
		}
		if it.RemoteFileID == "f-bad" {
			foundNested = true
			if it.RelPath != " bad folder /clip:01.mkv" || it.ParentRelPath != " bad folder " {
				t.Fatalf("expected reconstructed rel_path ' bad folder /clip:01.mkv', got rel=%q parent=%q", it.RelPath, it.ParentRelPath)
			}
		}
	}
	if !foundNested {
		t.Fatalf("expected nested remote file f-bad in audit items, got %+v", page.Items)
	}

	// 严禁对云端快照生成修复脚本：必须明确返回 ErrFixScriptLocalOnly。
	if _, err := svc.BuildFixScript(context.Background(), run.ID); !errors.Is(err, ErrFixScriptLocalOnly) {
		t.Fatalf("expected ErrFixScriptLocalOnly for remote_snapshot, got %v", err)
	}
}

func TestFixScriptSyntaxDryRunApplyAndSecurityProtections(t *testing.T) {
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}

	d := setupNamingTestDB(t)
	srcDir := t.TempDir()

	// 构造覆盖全部高危场景的真实文件树：
	// 1. 嵌套违规目录 + 内部违规文件 + 内部正常文件
	nestedDir := filepath.Join(srcDir, " bad parent ", "nested:dir ")
	mustMkdirAll(t, nestedDir)
	mustWriteFile(t, filepath.Join(nestedDir, " inner space.txt "), "deep-content")
	mustWriteFile(t, filepath.Join(srcDir, " bad parent ", "clean.txt"), "sibling-clean")

	// 2. 特殊字符、换行控制字符与命令注入陷阱文件名（空格、单引号、$()、反引号、双引号、!、\n）
	mustWriteFile(t, filepath.Join(srcDir, "it's:quote.txt"), "quote-content")
	mustWriteFile(t, filepath.Join(srcDir, "$(touch pwned):cmd.txt"), "cmdsub-content")
	mustWriteFile(t, filepath.Join(srcDir, "`touch pwned2`:bt.txt"), "backtick-content")
	mustWriteFile(t, filepath.Join(srcDir, `a"b!c?.txt`), "special-content")
	mustWriteFile(t, filepath.Join(srcDir, "line1\nline2.txt"), "newline-content")

	// 3. 去空格撞名 + 大小写碰撞 + Windows 保留名 + 尾随点号
	mustWriteFile(t, filepath.Join(srcDir, "dup.txt"), "original-dup")
	mustWriteFile(t, filepath.Join(srcDir, " dup.txt"), "spaced-dup")
	mustWriteFile(t, filepath.Join(srcDir, "Photo.JPG"), "upper-photo")
	mustWriteFile(t, filepath.Join(srcDir, "photo.jpg"), "lower-photo")
	mustWriteFile(t, filepath.Join(srcDir, "CON.txt"), "reserved-con")
	mustWriteFile(t, filepath.Join(srcDir, "dot."), "trailing-dot")

	// 4. 制造目标已存在防覆盖跳过样本（"conflict_target.txt "）与源缺失跳过样本（"vanish.txt "）。
	mustWriteFile(t, filepath.Join(srcDir, "conflict_target.txt "), "new-should-not-overwrite")
	mustWriteFile(t, filepath.Join(srcDir, "vanish.txt "), "will-disappear")

	svc := NewService(ServiceConfig{DB: d})
	run, err := svc.RunAuditSync(context.Background(), StartAuditInput{
		SourceType: SourceTypeLocal,
		LocalRoot:  srcDir,
	})
	if err != nil {
		t.Fatalf("RunAuditSync failed: %v", err)
	}

	script, err := svc.BuildFixScript(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("BuildFixScript failed: %v", err)
	}
	if script.OperationsCount < 10 {
		t.Fatalf("expected >= 10 fix operations, got %d", script.OperationsCount)
	}

	// 校验脚本绝不硬编码宿主机绝对路径 srcDir。
	if strings.Contains(script.Script, srcDir) {
		t.Fatalf("fix script MUST NOT hardcode host local_root %q", srcDir)
	}
	if !strings.HasPrefix(script.Script, "#!/bin/sh\nset -eu\n") {
		t.Fatalf("fix script missing POSIX header")
	}

	// 校验深度倒序：深度 3 的文件必须排在深度 2 与深度 1 的父目录之前。
	for i := 1; i < len(script.Operations); i++ {
		if script.Operations[i-1].Depth < script.Operations[i].Depth {
			t.Fatalf("operations not sorted deepest-first at index %d: %+v", i, script.Operations)
		}
	}

	// 将脚本写入独立临时目录（不写入源目录），并用 /bin/sh -n 做语法校验。
	scriptDir := t.TempDir()
	scriptPath := filepath.Join(scriptDir, script.Filename)
	if err := os.WriteFile(scriptPath, []byte(script.Script), 0o700); err != nil {
		t.Fatalf("write temp script: %v", err)
	}
	if out, err := exec.Command("/bin/sh", "-n", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("/bin/sh -n syntax check failed: %v\noutput:\n%s\nscript:\n%s", err, string(out), script.Script)
	}

	// 1) 默认模式（不带 --apply）必须为 --dry-run，对源目录零修改！
	beforeDryRun := snapshotDirTree(t, srcDir)
	cmdDry := exec.Command("/bin/sh", scriptPath, "--root", srcDir)
	cmdDry.Dir = scriptDir
	dryOut, err := cmdDry.CombinedOutput()
	if err != nil {
		t.Fatalf("dry-run script failed: %v\noutput:\n%s", err, string(dryOut))
	}
	if !strings.Contains(string(dryOut), "[DRY-RUN]") || !strings.Contains(string(dryOut), "mode=dry-run") {
		t.Fatalf("expected dry-run markers in output, got:\n%s", string(dryOut))
	}
	afterDryRun := snapshotDirTree(t, srcDir)
	if beforeDryRun != afterDryRun {
		t.Fatalf("default dry-run mode mutated source directory!\nbefore:\n%s\nafter:\n%s", beforeDryRun, afterDryRun)
	}

	// 2) 在执行 --apply 前人为制造：(a) 目标已存在冲突文件；(b) 源已缺失文件。
	mustWriteFile(t, filepath.Join(srcDir, "conflict_target.txt"), "existing-precious-data")
	if err := os.Remove(filepath.Join(srcDir, "vanish.txt ")); err != nil {
		t.Fatalf("remove vanish fixture: %v", err)
	}

	// 3) 实跑 --apply！
	cmdApply := exec.Command("/bin/sh", scriptPath, "--root", srcDir, "--apply")
	cmdApply.Dir = scriptDir
	applyOut, err := cmdApply.CombinedOutput()
	if err != nil {
		t.Fatalf("--apply script failed: %v\noutput:\n%s", err, string(applyOut))
	}
	outText := string(applyOut)
	if !strings.Contains(outText, "mode=apply") ||
		!strings.Contains(outText, "[SKIP:CONFLICT]") ||
		!strings.Contains(outText, "[SKIP:MISSING]") ||
		!strings.Contains(outText, "skipped_conflict=1") ||
		!strings.Contains(outText, "skipped_missing=1") {
		t.Fatalf("unexpected --apply summary output:\n%s", outText)
	}

	// 验证严防命令注入：绝不能创建 pwned / pwned2 文件！
	for _, trap := range []string{"pwned", "pwned2"} {
		if _, err := os.Stat(filepath.Join(scriptDir, trap)); !os.IsNotExist(err) {
			t.Fatalf("COMMAND INJECTION DETECTED: file %q was created!", trap)
		}
		if _, err := os.Stat(filepath.Join(srcDir, trap)); !os.IsNotExist(err) {
			t.Fatalf("COMMAND INJECTION DETECTED in srcDir: file %q was created!", trap)
		}
	}

	// 验证目标已存在防覆盖：原文件完好无损，冲突源也未被删除。
	assertFileContent(t, filepath.Join(srcDir, "conflict_target.txt"), "existing-precious-data")
	assertFileContent(t, filepath.Join(srcDir, "conflict_target.txt "), "new-should-not-overwrite")

	// 验证嵌套违规目录及内部全部文件重命名成功！
	assertFileContent(t, filepath.Join(srcDir, "bad parent", "nested_dir", "inner space.txt"), "deep-content")
	assertFileContent(t, filepath.Join(srcDir, "bad parent", "clean.txt"), "sibling-clean")

	// 验证特殊字符、换行符、去空格撞名、大小写碰撞、保留名与尾随点号全部正确重命名！
	assertFileContent(t, filepath.Join(srcDir, "it's_quote.txt"), "quote-content")
	assertFileContent(t, filepath.Join(srcDir, "$(touch pwned)_cmd.txt"), "cmdsub-content")
	assertFileContent(t, filepath.Join(srcDir, "`touch pwned2`_bt.txt"), "backtick-content")
	assertFileContent(t, filepath.Join(srcDir, "a_b!c_.txt"), "special-content")
	assertFileContent(t, filepath.Join(srcDir, "line1_line2.txt"), "newline-content")
	assertFileContent(t, filepath.Join(srcDir, "dup.txt"), "original-dup")
	assertFileContent(t, filepath.Join(srcDir, "dup_1.txt"), "spaced-dup")
	assertFileContent(t, filepath.Join(srcDir, "Photo.JPG"), "upper-photo")
	assertFileContent(t, filepath.Join(srcDir, "photo_1.jpg"), "lower-photo")
	assertFileContent(t, filepath.Join(srcDir, "CON_safe.txt"), "reserved-con")
	assertFileContent(t, filepath.Join(srcDir, "dot"), "trailing-dot")

	// 清除刻意构造的冲突样本后再次体检，应 0 违规！
	if err := os.Remove(filepath.Join(srcDir, "conflict_target.txt ")); err != nil {
		t.Fatalf("cleanup conflict fixture: %v", err)
	}
	recheck, err := svc.RunAuditSync(context.Background(), StartAuditInput{
		SourceType: SourceTypeLocal,
		LocalRoot:  srcDir,
	})
	if err != nil {
		t.Fatalf("recheck audit failed: %v", err)
	}
	if recheck.IssueCount != 0 {
		items, _ := svc.ListItems(context.Background(), recheck.ID, ItemsFilter{PageSize: 50})
		t.Fatalf("expected 0 remaining issues after --apply, got %d: %+v", recheck.IssueCount, items)
	}
}

func TestStartAuditAsyncListRunsAndRecoverInterrupted(t *testing.T) {
	d := setupNamingTestDB(t)
	srcDir := t.TempDir()
	mustWriteFile(t, filepath.Join(srcDir, " spaced.txt"), "abc")

	svc := NewService(ServiceConfig{DB: d})
	started, err := svc.StartAudit(context.Background(), StartAuditInput{
		SourceType: SourceTypeLocal,
		LocalRoot:  srcDir,
	})
	if err != nil {
		t.Fatalf("StartAudit failed: %v", err)
	}

	// 等待异步体检完成。
	deadline := time.Now().Add(5 * time.Second)
	var finalRun *AuditRun
	for time.Now().Before(deadline) {
		r, err := svc.GetRun(context.Background(), started.ID)
		if err != nil {
			t.Fatalf("GetRun failed: %v", err)
		}
		if r.Status == StatusCompleted {
			finalRun = r
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if finalRun == nil || finalRun.IssueCount != 1 {
		t.Fatalf("expected async audit completed with 1 issue, got %+v", finalRun)
	}

	runs, err := svc.ListRuns(context.Background(), ListRunsFilter{SourceType: SourceTypeLocal})
	if err != nil || len(runs) != 1 || runs[0].ID != started.ID {
		t.Fatalf("unexpected ListRuns result: %+v err=%v", runs, err)
	}

	// 插入一条模拟进程崩溃遗留的 running 记录，验证 RecoverInterrupted 正确自愈。
	ts := "2026-06-01T00:00:00Z"
	if _, err := d.ExecContext(context.Background(), `
		INSERT INTO naming_audit_runs (id, source_type, local_root, source_mount_status, status, started_at, updated_at)
		VALUES ('orphan-run', 'local', ?, 'ro', 'running', ?, ?)`, srcDir, ts, ts); err != nil {
		t.Fatalf("insert orphan running audit: %v", err)
	}
	recovered, err := svc.RecoverInterrupted(context.Background())
	if err != nil || recovered != 1 {
		t.Fatalf("expected 1 recovered run, got %d err=%v", recovered, err)
	}
	orphan, err := svc.GetRun(context.Background(), "orphan-run")
	if err != nil || orphan.Status != StatusInterrupted || orphan.FinishedAt == nil {
		t.Fatalf("expected orphan run interrupted with finished_at, got %+v err=%v", orphan, err)
	}

	svc.Stop(context.Background())
}

// TestZeroWriteCallsInNamingPackageSource 静态 AST 红线守卫：
// 确认 internal/insights/naming 非测试源码中严禁出现任何文件系统写/改/删调用。
func TestZeroWriteCallsInNamingPackageSource(t *testing.T) {
	forbiddenOSCalls := map[string]struct{}{
		"Rename":    {},
		"WriteFile": {},
		"Create":    {},
		"Mkdir":     {},
		"MkdirAll":  {},
		"Remove":    {},
		"RemoveAll": {},
		"OpenFile":  {},
		"Truncate":  {},
		"Chmod":     {},
		"Chown":     {},
		"Symlink":   {},
		"Link":      {},
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	checkedFiles := 0
	for _, de := range entries {
		name := de.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checkedFiles++
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || ident.Name != "os" {
				return true
			}
			if _, forbidden := forbiddenOSCalls[sel.Sel.Name]; forbidden {
				pos := fset.Position(sel.Pos())
				t.Errorf("forbidden source-disk write call os.%s found at %s", sel.Sel.Name, pos)
			}
			return true
		})
	}
	if checkedFiles == 0 {
		t.Fatalf("expected non-test go files in naming package")
	}
}

func TestEvaluateEntryEdgeCasesSyncJobResolutionAndEmptyFixScript(t *testing.T) {
	// 1. 4 字节 Emoji 超 255 UTF-8 字节安全截断 + 组合违规名称（" CON ."、"..."）。
	emojiLong := strings.Repeat("🎬", 70) + ".mp4" // 70*4 + 4 = 284 bytes > 255
	it, flagged := EvaluateEntry(EntryInput{RelPath: emojiLong, Name: emojiLong}, nil, true)
	if !flagged || !it.Fixable || !utf8.ValidString(it.ProposedName) || len([]byte(it.ProposedName)) > MaxSegmentUTF8Bytes || !strings.HasSuffix(it.ProposedName, ".mp4") {
		t.Fatalf("emoji truncation failed: flagged=%v item=%+v", flagged, it)
	}

	combo, flagged := EvaluateEntry(EntryInput{RelPath: " CON .", Name: " CON ."}, nil, true)
	if !flagged || !combo.Fixable || combo.ProposedName != "CON_safe" {
		t.Fatalf("combined space+dot+reserved failed: flagged=%v item=%+v", flagged, combo)
	}

	dots, flagged := EvaluateEntry(EntryInput{RelPath: "...", Name: "..."}, nil, true)
	if !flagged || !dots.Fixable || dots.ProposedName != "unnamed" {
		t.Fatalf("all-dots fallback failed: flagged=%v item=%+v", flagged, dots)
	}

	// 2. SyncJobID 自动推导 local_root 与零违规本地体检的空脚本合法性校验。
	d := setupNamingTestDB(t)
	seedAccount(t, d, "acc-job")
	cleanDir := t.TempDir()
	mustWriteFile(t, filepath.Join(cleanDir, "clean_movie.mkv"), "clean")

	ts := "2026-06-01T00:00:00Z"
	if _, err := d.ExecContext(context.Background(), `
		INSERT INTO sync_jobs (id, account_id, name, local_root, remote_cid, remote_path_display, conflict_policy, created_at, updated_at)
		VALUES ('job-clean', 'acc-job', 'Clean Job', ?, '0', '/', 'skip_and_record', ?, ?)`, cleanDir, ts, ts); err != nil {
		t.Fatalf("seed sync_job: %v", err)
	}

	svc := NewService(ServiceConfig{DB: d})
	run, err := svc.RunAuditSync(context.Background(), StartAuditInput{
		SourceType: SourceTypeLocal,
		SyncJobID:  "job-clean",
	})
	if err != nil {
		t.Fatalf("RunAuditSync with sync_job_id failed: %v", err)
	}
	if run.LocalRoot != cleanDir || run.IssueCount != 0 || run.FixableCount != 0 {
		t.Fatalf("expected clean sync_job audit, got %+v", run)
	}

	emptyScript, err := svc.BuildFixScript(context.Background(), run.ID)
	if err != nil || emptyScript.OperationsCount != 0 {
		t.Fatalf("expected valid empty fix script, got %+v err=%v", emptyScript, err)
	}
	if _, err := exec.LookPath("/bin/sh"); err == nil {
		sp := filepath.Join(t.TempDir(), emptyScript.Filename)
		if err := os.WriteFile(sp, []byte(emptyScript.Script), 0o700); err != nil {
			t.Fatalf("write empty script: %v", err)
		}
		if out, err := exec.Command("/bin/sh", "-n", sp).CombinedOutput(); err != nil {
			t.Fatalf("empty script syntax check failed: %v\n%s", err, string(out))
		}
		if out, err := exec.Command("/bin/sh", sp, "--root", cleanDir).CombinedOutput(); err != nil || !strings.Contains(string(out), "planned=0 applied=0") {
			t.Fatalf("empty script dry-run failed: %v\n%s", err, string(out))
		}
	}

	// 3. 参数校验与不存在批次错误码。
	if _, err := svc.RunAuditSync(context.Background(), StartAuditInput{SourceType: "invalid"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid source_type, got %v", err)
	}
	if _, err := svc.GetRun(context.Background(), "nonexistent-run"); !errors.Is(err, ErrAuditNotFound) {
		t.Fatalf("expected ErrAuditNotFound, got %v", err)
	}
}

func mustFindItem(t *testing.T, m map[string]AuditItem, rel string) AuditItem {
	t.Helper()
	it, ok := m[rel]
	if !ok {
		t.Fatalf("expected audit item for %q, not found", rel)
	}
	return it
}

func assertHasCode(t *testing.T, it AuditItem, wantCode string) {
	t.Helper()
	if !slices.Contains(it.RuleCodes, wantCode) {
		t.Fatalf("item %q expected rule code %q, got %v", it.RelPath, wantCode, it.RuleCodes)
	}
}

func mustMkdirAll(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", p, err)
	}
}

func mustWriteFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %q: %v", p, err)
	}
}

func assertFileContent(t *testing.T, p, want string) {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %q: %v", p, err)
	}
	if string(raw) != want {
		t.Fatalf("file %q content mismatch: want %q, got %q", p, want, string(raw))
	}
}

func snapshotDirTree(t *testing.T, root string) string {
	t.Helper()
	var lines []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		linfo, err := os.Lstat(p)
		if err != nil {
			return err
		}
		kind := "F"
		digest := ""
		if linfo.Mode()&os.ModeSymlink != 0 {
			kind = "L"
		} else if linfo.IsDir() {
			kind = "D"
		} else {
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha1.Sum(data)
			digest = hex.EncodeToString(sum[:])
		}
		lines = append(lines, fmt.Sprintf("%s|%s|%d|%d|%s", kind, rel, linfo.Size(), linfo.ModTime().UnixNano(), digest))
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot dir tree: %v", err)
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}
