package engagement

import (
	"context"
	"sync"
	"testing"
)

// memListStore 是 listStore 的内存假实现。
type memListStore struct {
	mu    sync.Mutex
	next  int64
	lists map[int64]UserCuratedList
	items map[int64][]CuratedListItem
	likes map[string]bool
}

func newMemListStore() *memListStore {
	return &memListStore{
		lists: map[int64]UserCuratedList{},
		items: map[int64][]CuratedListItem{},
		likes: map[string]bool{},
	}
}

func (m *memListStore) Create(ctx context.Context, l *UserCuratedList) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	l.ID = m.next
	m.lists[l.ID] = *l
	return nil
}

func (m *memListStore) Update(ctx context.Context, l UserCuratedList) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.lists[l.ID]
	if !ok {
		return nil
	}
	cur.Title = l.Title
	cur.Description = l.Description
	cur.CoverURL = l.CoverURL
	cur.ContentType = l.ContentType
	cur.IsPublic = l.IsPublic
	m.lists[l.ID] = cur
	return nil
}

func (m *memListStore) Delete(ctx context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.lists, id)
	delete(m.items, id)
	return nil
}

func (m *memListStore) Get(ctx context.Context, id int64) (*UserCuratedList, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.lists[id]
	if !ok {
		return nil, nil
	}
	return &l, nil
}

func (m *memListStore) List(ctx context.Context, creatorID int64, contentType, sort string, page, size int) ([]UserCuratedList, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listLocked(creatorID, creatorID == 0, contentType)
}

func (m *memListStore) ListPublicByCreator(ctx context.Context, creatorID int64, page, size int) ([]UserCuratedList, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listLocked(creatorID, true, "")
}

func (m *memListStore) listLocked(creatorID int64, publicOnly bool, contentType string) ([]UserCuratedList, int64, error) {
	var out []UserCuratedList
	for _, l := range m.lists {
		if creatorID > 0 && l.CreatorID != creatorID {
			continue
		}
		if publicOnly && !l.IsPublic {
			continue
		}
		if contentType != "" && l.ContentType != contentType {
			continue
		}
		out = append(out, l)
	}
	return out, int64(len(out)), nil
}

func (m *memListStore) AddItem(ctx context.Context, it CuratedListItem) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.items[it.ListID]
	for i, cur := range items {
		if cur.TargetType == it.TargetType && cur.TargetID == it.TargetID {
			items[i] = it
			m.items[it.ListID] = items
			return m.syncCountLocked(it.ListID)
		}
	}
	m.items[it.ListID] = append(items, it)
	return m.syncCountLocked(it.ListID)
}

func (m *memListStore) RemoveItem(ctx context.Context, listID int64, targetType string, targetID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.items[listID]
	kept := items[:0]
	for _, it := range items {
		if it.TargetType == targetType && it.TargetID == targetID {
			continue
		}
		kept = append(kept, it)
	}
	m.items[listID] = kept
	return m.syncCountLocked(listID)
}

func (m *memListStore) Items(ctx context.Context, listID int64) ([]CuratedListItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]CuratedListItem(nil), m.items[listID]...), nil
}

func (m *memListStore) Like(ctx context.Context, listID, userID int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := likeKey(listID, userID)
	if m.likes[key] {
		return false, nil
	}
	m.likes[key] = true
	l := m.lists[listID]
	l.LikesCount++
	m.lists[listID] = l
	return true, nil
}

func (m *memListStore) Unlike(ctx context.Context, listID, userID int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := likeKey(listID, userID)
	if !m.likes[key] {
		return false, nil
	}
	delete(m.likes, key)
	l := m.lists[listID]
	if l.LikesCount > 0 {
		l.LikesCount--
	}
	m.lists[listID] = l
	return true, nil
}

func (m *memListStore) syncCountLocked(listID int64) error {
	l, ok := m.lists[listID]
	if !ok {
		return nil
	}
	l.ItemsCount = len(m.items[listID])
	m.lists[listID] = l
	return nil
}

func likeKey(listID, userID int64) string {
	return historyKey(userID, "list", listID)
}

func newListService() (*Service, *memListStore) {
	store := newMemListStore()
	return NewService(Options{Log: testLogger(), ListStore: store}), store
}

func TestCreateListDefaults(t *testing.T) {
	svc, _ := newListService()
	ctx := context.Background()

	l, err := svc.CreateList(ctx, 1, ListInput{Title: "  神作推荐  "})
	if err != nil {
		t.Fatalf("CreateList: %v", err)
	}
	if l.Title != "神作推荐" {
		t.Fatalf("标题应去除空白，实际 %q", l.Title)
	}
	if !l.IsPublic {
		t.Fatal("书单默认应公开")
	}
	if l.ContentType != "novel" {
		t.Fatalf("默认内容类型应为 novel，实际 %q", l.ContentType)
	}

	if _, err := svc.CreateList(ctx, 0, ListInput{Title: "x"}); err == nil {
		t.Fatal("未登录应拒绝创建")
	}
	if _, err := svc.CreateList(ctx, 1, ListInput{Title: "   "}); err == nil {
		t.Fatal("空标题应拒绝")
	}
}

func TestListItemsAndCount(t *testing.T) {
	svc, store := newListService()
	ctx := context.Background()

	l, err := svc.CreateList(ctx, 1, ListInput{Title: "我的书单"})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.AddListItem(ctx, 1, l.ID, "novel", 100, "开局惊艳", 1); err != nil {
		t.Fatalf("AddListItem: %v", err)
	}
	if err := svc.AddListItem(ctx, 1, l.ID, "novel", 101, "越写越好", 2); err != nil {
		t.Fatalf("AddListItem: %v", err)
	}
	got, _ := store.Get(ctx, l.ID)
	if got.ItemsCount != 2 {
		t.Fatalf("items_count 应为 2，实际 %d", got.ItemsCount)
	}

	// 重复添加同一本：更新推荐语，计数不变。
	if err := svc.AddListItem(ctx, 1, l.ID, "novel", 100, "重读依然惊艳", 1); err != nil {
		t.Fatal(err)
	}
	got, _ = store.Get(ctx, l.ID)
	if got.ItemsCount != 2 {
		t.Fatalf("重复添加不应改变计数，实际 %d", got.ItemsCount)
	}
	items, _ := store.Items(ctx, l.ID)
	for _, it := range items {
		if it.TargetID == 100 && it.RecommendComment != "重读依然惊艳" {
			t.Fatalf("推荐语应被更新，实际 %q", it.RecommendComment)
		}
	}

	if err := svc.RemoveListItem(ctx, 1, l.ID, "novel", 100); err != nil {
		t.Fatal(err)
	}
	got, _ = store.Get(ctx, l.ID)
	if got.ItemsCount != 1 {
		t.Fatalf("移除后计数应为 1，实际 %d", got.ItemsCount)
	}
}

func TestListOwnershipEnforced(t *testing.T) {
	svc, _ := newListService()
	ctx := context.Background()

	l, err := svc.CreateList(ctx, 1, ListInput{Title: "书单"})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.AddListItem(ctx, 2, l.ID, "novel", 100, "", 0); err == nil {
		t.Fatal("非创建者不能添加条目")
	}
	if err := svc.DeleteList(ctx, 2, l.ID); err == nil {
		t.Fatal("非创建者不能删除书单")
	}
	if err := svc.UpdateList(ctx, 2, l.ID, ListInput{Title: "篡改"}); err == nil {
		t.Fatal("非创建者不能修改书单")
	}
}

func TestPrivateListHiddenFromPlaza(t *testing.T) {
	svc, _ := newListService()
	ctx := context.Background()

	no := false
	if _, err := svc.CreateList(ctx, 1, ListInput{Title: "私密书单", IsPublic: &no}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateList(ctx, 1, ListInput{Title: "公开书单"}); err != nil {
		t.Fatal(err)
	}

	public, total, err := svc.PublicLists(ctx, "", "hot", 1, 12)
	if err != nil {
		t.Fatalf("PublicLists: %v", err)
	}
	if total != 1 || len(public) != 1 || public[0].Title != "公开书单" {
		t.Fatalf("广场只应展示公开书单，实际 total=%d %+v", total, public)
	}

	mine, total, err := svc.MyLists(ctx, 1, 1, 12)
	if err != nil {
		t.Fatalf("MyLists: %v", err)
	}
	if total != 2 || len(mine) != 2 {
		t.Fatalf("个人列表应含私密书单，实际 total=%d", total)
	}

	// 私密书单对他人不可见。
	if _, _, err := svc.ListDetail(ctx, 2, public[0].ID+1); err == nil {
		t.Fatal("他人访问私密书单应返回不存在")
	}
}

func TestLikeIsIdempotentAndSymmetric(t *testing.T) {
	svc, store := newListService()
	ctx := context.Background()

	l, err := svc.CreateList(ctx, 1, ListInput{Title: "书单"})
	if err != nil {
		t.Fatal(err)
	}
	inserted, err := svc.LikeList(ctx, 2, l.ID)
	if err != nil || !inserted {
		t.Fatalf("首次点赞应生效: %v %v", inserted, err)
	}
	again, err := svc.LikeList(ctx, 2, l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again {
		t.Fatal("重复点赞不应再次计数")
	}
	got, _ := store.Get(ctx, l.ID)
	if got.LikesCount != 1 {
		t.Fatalf("likes_count 应为 1，实际 %d", got.LikesCount)
	}

	if _, err := svc.UnlikeList(ctx, 2, l.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = store.Get(ctx, l.ID)
	if got.LikesCount != 0 {
		t.Fatalf("取消后应为 0，实际 %d", got.LikesCount)
	}
	// 重复取消不产生负数。
	if _, err := svc.UnlikeList(ctx, 2, l.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = store.Get(ctx, l.ID)
	if got.LikesCount != 0 {
		t.Fatalf("重复取消不应变成负数，实际 %d", got.LikesCount)
	}

	if _, err := svc.LikeList(ctx, 0, l.ID); err == nil {
		t.Fatal("未登录不能点赞")
	}
	if _, err := svc.LikeList(ctx, 2, 9999); err == nil {
		t.Fatal("不存在的书单应拒绝")
	}
}

// TestConcurrentLikes 在 -race 下验证并发点赞不会超发计数。
func TestConcurrentLikes(t *testing.T) {
	svc, store := newListService()
	ctx := context.Background()

	l, err := svc.CreateList(ctx, 1, ListInput{Title: "热门书单"})
	if err != nil {
		t.Fatal(err)
	}
	const users = 30
	var wg sync.WaitGroup
	for u := 2; u < 2+users; u++ {
		uid := int64(u)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.LikeList(ctx, uid, l.ID); err != nil {
				t.Errorf("LikeList: %v", err)
			}
		}()
	}
	wg.Wait()

	got, _ := store.Get(ctx, l.ID)
	if got.LikesCount != users {
		t.Fatalf("%d 个用户点赞后计数应为 %d，实际 %d", users, users, got.LikesCount)
	}
}

func TestAddListItemTruncatesComment(t *testing.T) {
	svc, store := newListService()
	ctx := context.Background()

	l, err := svc.CreateList(ctx, 1, ListInput{Title: "书单"})
	if err != nil {
		t.Fatal(err)
	}
	long := ""
	for i := 0; i < 300; i++ {
		long += "字"
	}
	if err := svc.AddListItem(ctx, 1, l.ID, "novel", 1, long, 0); err != nil {
		t.Fatal(err)
	}
	items, _ := store.Items(ctx, l.ID)
	if n := len([]rune(items[0].RecommendComment)); n != 256 {
		t.Fatalf("推荐语应截断到 256 字符，实际 %d", n)
	}
}

// 公开个人主页只能看到公开书单：私密的与他人书单都必须被排除。
func TestPublicListsByCreatorExcludesPrivate(t *testing.T) {
	svc, _ := newListService()
	ctx := context.Background()

	if _, err := svc.CreateList(ctx, 7, ListInput{Title: "公开书单"}); err != nil {
		t.Fatal(err)
	}
	private := false
	if _, err := svc.CreateList(ctx, 7, ListInput{Title: "私密书单", IsPublic: &private}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateList(ctx, 8, ListInput{Title: "别人的书单"}); err != nil {
		t.Fatal(err)
	}

	lists, total, err := svc.PublicListsByCreator(ctx, 7, 1, 12)
	if err != nil {
		t.Fatalf("PublicListsByCreator: %v", err)
	}
	if total != 1 || len(lists) != 1 {
		t.Fatalf("应只返回 1 条公开书单，total=%d len=%d", total, len(lists))
	}
	if lists[0].Title != "公开书单" {
		t.Fatalf("返回了错误的书单：%q", lists[0].Title)
	}

	// MyLists 仍然带出私密书单，两者口径必须不同。
	all, myTotal, err := svc.MyLists(ctx, 7, 1, 12)
	if err != nil {
		t.Fatalf("MyLists: %v", err)
	}
	if myTotal != 2 || len(all) != 2 {
		t.Fatalf("本人视角应看到 2 条，total=%d len=%d", myTotal, len(all))
	}

	if _, _, err := svc.PublicListsByCreator(ctx, 0, 1, 12); err == nil {
		t.Fatal("creatorID<=0 应报错")
	}
}
