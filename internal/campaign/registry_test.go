package campaign

import (
	"context"
	"encoding/json"
	"testing"
)

// fakeMechanic 是 Registry 测试用的最小机制实现。
type fakeMechanic struct {
	typ string
}

func (f *fakeMechanic) Type() string { return f.typ }

func (f *fakeMechanic) Meta() MechanicMeta {
	return MechanicMeta{Type: f.typ, Name: "名称-" + f.typ}
}

func (f *fakeMechanic) Validate(raw json.RawMessage) (json.RawMessage, error) { return raw, nil }

func (f *fakeMechanic) OnEvent(_ context.Context, _ *Env, _ *Campaign, _ Event) ([]ProgressDelta, error) {
	return nil, nil
}

func (f *fakeMechanic) Evaluate(_ context.Context, _ *Env, _ *Campaign, _ int64, _ string) ([]ClaimNode, error) {
	return nil, nil
}

func TestRegistryRegisterDuplicatePanics(t *testing.T) {
	r := NewRegistry()
	r.Register(&fakeMechanic{typ: "task"})
	defer func() {
		if recover() == nil {
			t.Fatal("重复注册应 panic")
		}
	}()
	r.Register(&fakeMechanic{typ: "task"})
}

func TestRegistryRegisterEmptyTypePanics(t *testing.T) {
	r := NewRegistry()
	defer func() {
		if recover() == nil {
			t.Fatal("空 Type 注册应 panic")
		}
	}()
	r.Register(&fakeMechanic{typ: ""})
}

func TestRegistryResolve(t *testing.T) {
	r := NewRegistry()
	m := &fakeMechanic{typ: "task"}
	r.Register(m)

	got, ok := r.Resolve("task")
	if !ok || got == nil || got.Type() != "task" {
		t.Fatalf("Resolve(task) = %v, %v, want 命中", got, ok)
	}
	if _, ok := r.Resolve("nope"); ok {
		t.Fatal("未知类型不应命中")
	}
}

func TestRegistryMetaListSorted(t *testing.T) {
	r := NewRegistry()
	r.Register(&fakeMechanic{typ: "task"})
	r.Register(&fakeMechanic{typ: "contest"})
	r.Register(&fakeMechanic{typ: "checkin"})

	metas := r.MetaList()
	if len(metas) != 3 {
		t.Fatalf("MetaList 数量 = %d, want 3", len(metas))
	}
	want := []string{"checkin", "contest", "task"}
	for i, w := range want {
		if metas[i].Type != w {
			t.Fatalf("MetaList[%d].Type = %q, want %q", i, metas[i].Type, w)
		}
	}
}

func TestRegistryListSorted(t *testing.T) {
	r := NewRegistry()
	r.Register(&fakeMechanic{typ: "task"})
	r.Register(&fakeMechanic{typ: "checkin"})

	list := r.List()
	if len(list) != 2 || list[0].Type() != "checkin" || list[1].Type() != "task" {
		t.Fatalf("List 顺序错误: %v", list)
	}
}
