package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// 复用同名任务的回环夹具，两个目录和全部文件只在本测试的临时下载卷中存在。
func TestCheckpointAliasOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, realDir, firstDir string
	}{
		{"清理时保留另一个目录的断点", " one", "one"},
		{"同一目录的暂停断点仍有归属", "D:archive", "alias"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newOverlappingDownloads(t)
			base := f.cfg.DownloadDir
			if err := os.Mkdir(filepath.Join(base, tc.realDir), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.realDir, filepath.Join(base, "alias")); err != nil {
				t.Fatal(err)
			}
			create := func(dir, key, payload string) string {
				t.Helper()
				task, err := f.svc.CreateTask(ctx, CreateTaskInput{
					AccountID: "acc-1", SourceType: SourceTypeFile, PickCode: key,
					FileName: "demo.bin", DestSubdir: dir, ExpectedSize: 8,
					ExpectedSHA1: sha1HexUpper([]byte(payload)),
				})
				if dir == "alias" && errors.Is(err, ErrPathIsolationViolation) {
					t.Log("创建时已明确拒绝无法保持原样的路径")
					return ""
				}
				if err != nil {
					t.Fatal(err)
				}
				return task.ID
			}
			pause := func(id string) Item {
				t.Helper()
				item := f.waitWriting(id, 4)
				if _, err := f.svc.PauseTask(ctx, id); err != nil {
					t.Fatal(err)
				}
				return item
			}
			a := create(tc.firstDir, "a", "AAAACCCC")
			if a == "" {
				return
			}
			first := pause(a)
			original := filepath.Join(base, first.PartRelPath)
			checkFirst := func() {
				t.Helper()
				data, err := os.ReadFile(original)
				if err != nil || string(data) != "AAAA" {
					t.Fatalf("任务 A 的断点 %q 丢失或变化，文件不存在=%t，实际内容 %q", first.PartRelPath, os.IsNotExist(err), data)
				}
			}
			checkFirst()
			if tc.firstDir == "alias" {
				b := create("alias", "b", "AAAABBBB")
				if b != "" {
					waitForTaskStatus(t, f.svc, b, TaskStatusCompleted)
					second := f.verify(b, ItemStatusCompleted)
					t.Logf("A 暂停时分片 %q，B 完成时分片 %q", first.PartRelPath, second.PartRelPath)
				}
				checkFirst()
				return
			}
			b := create("alias", "a", "AAAACCCC")
			if b == "" {
				checkFirst()
				return
			}
			second := pause(b)
			t.Logf("A 分片 %q，B 分片 %q", first.PartRelPath, second.PartRelPath)
			if first.PartRelPath == second.PartRelPath {
				t.Error("两个暂停任务被分配了同一断点")
			}
			if _, err := f.svc.DeleteTask(ctx, b, true); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(base, second.PartRelPath)); !os.IsNotExist(err) {
				t.Errorf("任务 B 的独立分片未清理，stat 返回 %v", err)
			}
			checkFirst()
		})
	}
}

// 已经落库的旧任务可能记录了物理目录名，也可能记录了当时的目录别名。
// 重启后恢复和清理都必须保留原始名称，不能改用去掉空格后的另一个目录。
func TestLegacyCheckpointAliasRecoveryAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, realDir         string
		storedPhysical, valid bool
	}{
		{"记录前导空格", " one", true, false},
		{"别名解析出前导空格", " one", false, false},
		{"记录盘符样式目录", "D:archive", true, false},
		{"别名解析出盘符样式目录", "D:archive", false, false},
		{"普通别名只清理自己的分片", "other", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newOverlappingDownloads(t)
			base := f.cfg.DownloadDir
			pause := func(dir string) Item {
				t.Helper()
				id := f.create("a", dir, "")
				f.waitWriting(id, 4)
				if _, err := f.svc.PauseTask(ctx, id); err != nil {
					t.Fatal(err)
				}
				return f.item(id)
			}
			a, b := pause("one"), pause("alias")
			f.svc.Stop(ctx)

			// 模拟旧版已写入两个目录并保留了各自的四字节断点。
			alias := filepath.Join(base, "alias")
			if err := os.Rename(alias, filepath.Join(base, tc.realDir)); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.realDir, alias); err != nil {
				t.Fatal(err)
			}
			if tc.storedPhysical {
				b.PartRelPath = tc.realDir + "/demo.bin" + PartFileSuffix
				if _, err := f.cfg.DB.ExecContext(ctx, "UPDATE download_items SET part_rel_path = ? WHERE id = ?", b.PartRelPath, b.ID); err != nil {
					t.Fatal(err)
				}
			}
			f.svc = NewService(f.cfg)
			if _, err := f.svc.Start(ctx); err != nil {
				t.Fatal(err)
			}
			if !tc.valid {
				if _, err := f.svc.ResumeTask(ctx, b.TaskID); !errors.Is(err, ErrPathIsolationViolation) {
					t.Fatalf("应在恢复前拒绝路径，实际错误 %v", err)
				}
				got := f.item(b.TaskID)
				if got.Status != ItemStatusPaused || got.PartRelPath != b.PartRelPath || got.DownloadedBytes != 4 || got.Attempts != b.Attempts {
					t.Fatalf("拒绝恢复后断点记录被改变 %+v", got)
				}
			}
			deleted, err := f.svc.DeleteTask(ctx, b.TaskID, true)
			if err != nil || !deleted.Deleted {
				t.Fatalf("删除本地记录失败 %+v %v", deleted, err)
			}
			remaining := []Item{a}
			if tc.valid {
				if _, err := os.Stat(filepath.Join(base, b.PartRelPath)); !os.IsNotExist(err) || deleted.CleanedPartFiles != 1 {
					t.Fatalf("普通别名清理异常 %+v %v", deleted, err)
				}
			} else {
				if deleted.CleanedPartFiles != 0 {
					t.Fatalf("清理了无法原样校验的分片 %+v", deleted)
				}
				remaining = append(remaining, b)
			}
			for _, item := range remaining {
				if data, err := os.ReadFile(filepath.Join(base, item.PartRelPath)); err != nil || string(data) != "AAAA" {
					t.Fatalf("断点 %q 被清理或改写 %q %v", item.PartRelPath, data, err)
				}
			}
			if _, err := f.svc.ResumeTask(ctx, a.TaskID); err != nil {
				t.Fatal(err)
			}
			waitForTaskStatus(t, f.svc, a.TaskID, TaskStatusCompleted)
			if !f.resumedA.Load() {
				t.Fatal("任务 A 未从原断点续传")
			}
			f.verify(a.TaskID, ItemStatusCompleted)
		})
	}
}
