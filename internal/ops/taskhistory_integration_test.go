//go:build integration

package ops_test

import (
	"context"
	"testing"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/ops"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// TaskRunStore 的历史列表与清理都走真实 PostgreSQL：手写 SQL 的分页、
// 状态过滤与「不删 running 行」的语义只有跑在库上才能确认。
func TestTaskRunStoreLifecycle(t *testing.T) {
	db := testdb.Start(t)
	store := ops.NewTaskRunStore(db)
	ctx := context.Background()

	if !store.Enabled() {
		t.Fatal("接上数据库后历史存储应启用")
	}

	id := store.Start(ctx, "task-1", "default", "novel:publish", "host-a", 0)
	if id == 0 {
		t.Fatal("Start 应返回行 id")
	}
	if err := store.Finish(ctx, id, ops.TaskRunSuccess, 120, ""); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	// 未结束的行必须留在历史里，即使被选中删除。
	running := store.Start(ctx, "task-2", "default", "orders:expire", "host-a", 1)
	if running == 0 {
		t.Fatal("Start 应返回行 id")
	}

	items, total, err := store.List(ctx, ops.TaskRunFilter{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("应有 2 条历史，实际 total=%d len=%d", total, len(items))
	}
	// 最新在前
	if items[0].TaskID != "task-2" {
		t.Fatalf("最新记录应在前，得到 %s", items[0].TaskID)
	}

	deleted, err := store.Delete(ctx, ops.TaskRunFilter{Status: ops.TaskRunSuccess})
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("只应删除已完成的 1 条，实际 %d", deleted)
	}
	if _, total, _ := store.List(ctx, ops.TaskRunFilter{}); total != 1 {
		t.Fatalf("running 行必须保留，剩余 %d", total)
	}

	// Cleanup 把长时间未结束的行回收为失败。
	future := time.Now().UTC().Add(time.Hour)
	n, err := store.Cleanup(ctx, future, future)
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if n == 0 {
		t.Fatal("Cleanup 应回收遗留的 running 行")
	}
	items, _, _ = store.List(ctx, ops.TaskRunFilter{})
	for _, it := range items {
		if it.Status == ops.TaskRunRunning {
			t.Fatalf("回收后不应再有 running 行: %+v", it)
		}
	}

	types, err := store.Types(ctx)
	if err != nil {
		t.Fatalf("Types: %v", err)
	}
	if len(types) == 0 {
		t.Fatal("Types 应返回出现过的任务类型")
	}
}

// TestTaskRunStatusValidation 确认状态过滤只接受三个已知值，
// 否则把拼错的值静默当成「全部」会让清理范围比使用者以为的大。
func TestTaskRunStatusValidation(t *testing.T) {
	for _, ok := range []string{ops.TaskRunRunning, ops.TaskRunSuccess, ops.TaskRunFailure} {
		if !ops.ValidTaskRunStatus(ok) {
			t.Fatalf("%s 应合法", ok)
		}
	}
	if ops.ValidTaskRunStatus("succeeded") || ops.ValidTaskRunStatus("") {
		t.Fatal("未知状态必须被拒绝")
	}
}
