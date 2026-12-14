package novel

import (
	"reflect"
	"testing"
)

func TestOrderCategoryTreeUsesSiblingSortOrder(t *testing.T) {
	items := []ContentCategory{
		{ID: 13, ParentID: 10, Path: "/10/13/", SortOrder: 20, Name: "第三"},
		{ID: 20, ParentID: 0, Path: "/20/", SortOrder: 5, Name: "另一个根"},
		{ID: 12, ParentID: 11, Path: "/10/11/12/", SortOrder: 0, Name: "孙分类"},
		{ID: 10, ParentID: 0, Path: "/10/", SortOrder: 10, Name: "根分类"},
		{ID: 11, ParentID: 10, Path: "/10/11/", SortOrder: 1, Name: "第一"},
	}

	ordered := orderCategoryTree(items)
	got := make([]int64, 0, len(ordered))
	for _, item := range ordered {
		got = append(got, item.ID)
	}
	want := []int64{20, 10, 11, 12, 13}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("分类树排序 = %v，期望 %v", got, want)
	}
}

func TestOrderCategoryTreePromotesOrphanedVisibleChildren(t *testing.T) {
	items := []ContentCategory{
		{ID: 8, ParentID: 99, Path: "/99/8/", SortOrder: 1, Name: "可见子分类"},
		{ID: 3, ParentID: 0, Path: "/3/", SortOrder: 2, Name: "根分类"},
	}

	ordered := orderCategoryTree(items)
	got := []int64{ordered[0].ID, ordered[1].ID}
	want := []int64{8, 3}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("含隐藏父分类的排序 = %v，期望 %v", got, want)
	}
}
