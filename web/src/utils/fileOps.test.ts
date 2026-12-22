import assert from "node:assert/strict";
import test from "node:test";
import type { FileOpsPolicy, ProviderCapabilities } from "../api";
import { actionEnabled, channelSupports, type FileOpsRow, toItem, validCID, validateRows } from "./fileOps.ts";

test("目录 CID 保留 uint64 精度，拒绝前导零、负数和溢出", () => {
  for (const id of ["0", "9007199254740993", "18446744073709551615"]) assert.ok(validCID(id));
  for (const id of ["", "00", "01", "-1", " 1", "1.0", "18446744073709551616"]) assert.ok(!validCID(id));
});

test("整理与回收独立授权，回收必须同时支持查询和还原", () => {
  const policy: FileOpsPolicy = {
    enabled: true, account_id: "demo", allowed_actions: ["move"], allowed_root_cids: ["10"],
    allow_recycle: false, max_batch_items: 200,
  };
  assert.ok(actionEnabled(policy, "move"));
  assert.ok(!actionEnabled(policy, "move_and_rename"));
  assert.ok(!actionEnabled(policy, "recycle"));
  assert.ok(actionEnabled({ ...policy, allow_recycle: true }, "recycle"));
  assert.ok(!actionEnabled({ ...policy, enabled: false }, "move"));
  const caps = { file_info: true, list_dir: true, recycle: true, recycle_list: true, recycle_revert: true } as ProviderCapabilities;
  assert.ok(channelSupports(caps, "recycle"));
  for (const key of Object.keys(caps)) assert.ok(!channelSupports({ ...caps, [key]: false }, "recycle"));
});

test("切换动作后仅提交该动作使用的字段，不把旧目标带入回收", () => {
  const fields = { id: 1, file: "21", root: "10", path: "demo" };
  assert.deepEqual(toItem({ ...fields, action: "recycle" }), { action: "recycle", file_id: "21" });
  assert.deepEqual(toItem({ ...fields, action: "mkdir" }), { action: "mkdir", target_root_cid: "10", target_rel_path: "demo" });
  assert.deepEqual(toItem({ ...fields, action: "rename" }), { action: "rename", file_id: "21", target_name: "demo" });
  assert.deepEqual(toItem({ ...fields, action: "move" }), { action: "move", file_id: "21", target_parent_cid: "10" });
  assert.deepEqual(toItem({ ...fields, action: "move_and_rename" }), {
    action: "move_and_rename", file_id: "21", target_root_cid: "10", target_rel_path: "demo",
  });
});

test("重复源、非法名称与空路径不可预览，比对模式由服务端解析相对路径", () => {
  const row: FileOpsRow = { id: 0, action: "move_and_rename", file: "21", root: "10", path: "demo/one" };
  assert.deepEqual(validateRows([row]), {});
  assert.deepEqual(Object.keys(validateRows([row, { ...row, id: 1, action: "recycle" }])), ["file-1"]);
  for (const path of ["", "/demo", "demo/", "a/../b", "a//b", "a\\b", "a/ "]) {
    assert.ok(validateRows([{ ...row, path }])["path-0"]);
  }
  assert.ok(validateRows([{ ...row, action: "rename" }])["path-0"]);
  assert.deepEqual(validateRows([{ ...row, file: "", path: "" }], true), {});
  assert.ok(validateRows([{ ...row, action: "recycle", file: "0" }])["file-0"]);
});
