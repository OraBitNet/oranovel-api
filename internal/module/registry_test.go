package module

import (
	"context"
	"errors"
	"testing"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/schema"
)

// fakeModule 实现 contract.Module，用于验证注册表语义。
type fakeModule struct {
	id      string
	spec    contract.Spec
	domain  *schema.Domain
	regErr  error
	bootErr error
	closed  bool
	order   *[]string // 共享的调用顺序记录
}

func (f *fakeModule) ID() string { return f.id }

func (f *fakeModule) Register(c *contract.Container) error {
	if f.order != nil {
		*f.order = append(*f.order, "register:"+f.id)
	}
	if f.regErr != nil {
		return f.regErr
	}
	c.Set(f.id, "service-"+f.id)
	return nil
}

func (f *fakeModule) Boot(_ context.Context, _ gin.IRouter) error {
	if f.order != nil {
		*f.order = append(*f.order, "boot:"+f.id)
	}
	return f.bootErr
}

func (f *fakeModule) Close() error {
	f.closed = true
	if f.order != nil {
		*f.order = append(*f.order, "close:"+f.id)
	}
	return nil
}

func (f *fakeModule) Spec() contract.Spec { return f.spec }

func (f *fakeModule) SettingsDomains() []*schema.Domain {
	if f.domain == nil {
		return nil
	}
	return []*schema.Domain{f.domain}
}

func TestRegistryAddDuplicate(t *testing.T) {
	r := New()
	if err := r.Add(&fakeModule{id: "a"}); err != nil {
		t.Fatalf("首次注册失败: %v", err)
	}
	if err := r.Add(&fakeModule{id: "a"}); err == nil {
		t.Fatal("重复 ID 应报错")
	}
	if err := r.Add(&fakeModule{id: ""}); err == nil {
		t.Fatal("空 ID 应报错")
	}
	if err := r.Add(nil); err == nil {
		t.Fatal("nil 模块应报错")
	}
}

func TestRegistryEnabledDefaults(t *testing.T) {
	r := New()
	_ = r.Add(&fakeModule{id: "on", spec: contract.Spec{Key: "on", DefaultEnabled: true}})
	_ = r.Add(&fakeModule{id: "off", spec: contract.Spec{Key: "off", DefaultEnabled: false}})
	if !r.Enabled("on") || r.Enabled("off") {
		t.Fatal("未加载状态时应按 Spec 默认值")
	}
	if r.Enabled("missing") {
		t.Fatal("未注册模块应为禁用")
	}
}

func TestRegisterAllSkipsDisabled(t *testing.T) {
	r := New()
	enabled := &fakeModule{id: "a", spec: contract.Spec{Key: "a", DefaultEnabled: true}}
	disabled := &fakeModule{id: "b", spec: contract.Spec{Key: "b", DefaultEnabled: false}}
	_ = r.Add(enabled)
	_ = r.Add(disabled)

	c := &contract.Container{}
	if err := r.RegisterAll(c); err != nil {
		t.Fatalf("装配失败: %v", err)
	}
	if _, ok := c.Get("a"); !ok {
		t.Fatal("启用模块的服务未写入容器")
	}
	if _, ok := c.Get("b"); ok {
		t.Fatal("禁用模块不应装配")
	}
}

func TestRegisterAllPropagatesError(t *testing.T) {
	r := New()
	_ = r.Add(&fakeModule{id: "a", spec: contract.Spec{Key: "a", DefaultEnabled: true}, regErr: errors.New("boom")})
	err := r.RegisterAll(&contract.Container{})
	if err == nil {
		t.Fatal("装配错误应向上传播")
	}
	if !contains(err.Error(), "模块 a") {
		t.Fatalf("错误应带上模块 ID: %v", err)
	}
}

func TestRegisterAllIsIdempotent(t *testing.T) {
	r := New()
	var order []string
	_ = r.Add(&fakeModule{id: "a", spec: contract.Spec{Key: "a", DefaultEnabled: true}, order: &order})
	c := &contract.Container{}
	_ = r.RegisterAll(c)
	_ = r.RegisterAll(c)
	if len(order) != 1 {
		t.Fatalf("Register 应只执行一次，实际 %v", order)
	}
}

func TestBootAndCloseOrder(t *testing.T) {
	r := New()
	var order []string
	for _, id := range []string{"a", "b", "c"} {
		_ = r.Add(&fakeModule{id: id, spec: contract.Spec{Key: id, DefaultEnabled: true}, order: &order})
	}
	c := &contract.Container{}
	if err := r.RegisterAll(c); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	if err := r.BootAll(context.Background(), gin.New()); err != nil {
		t.Fatalf("BootAll: %v", err)
	}
	if err := r.CloseAll(context.Background()); err != nil {
		t.Fatalf("CloseAll: %v", err)
	}

	want := []string{
		"register:a", "register:b", "register:c",
		"boot:a", "boot:b", "boot:c",
		"close:c", "close:b", "close:a", // 逆序关闭
	}
	if len(order) != len(want) {
		t.Fatalf("调用顺序不符:\n got=%v\nwant=%v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("第 %d 次调用应为 %s，实际 %s\nfull=%v", i+1, want[i], order[i], order)
		}
	}
}

func TestBootErrorPropagates(t *testing.T) {
	r := New()
	_ = r.Add(&fakeModule{id: "a", spec: contract.Spec{Key: "a", DefaultEnabled: true}, bootErr: errors.New("boot-boom")})
	if err := r.BootAll(context.Background(), gin.New()); err == nil {
		t.Fatal("Boot 错误应向上传播")
	}
}

func TestAggregation(t *testing.T) {
	r := New()
	_ = r.Add(&fakeModule{
		id: "a",
		spec: contract.Spec{
			Key: "a", Name: "A", DefaultEnabled: true,
			Permissions: []contract.Permission{{Key: "p1"}, {Key: "shared"}},
			Nav:         []contract.NavLink{{Label: "A", Href: "/a"}},
			Jobs:        []contract.JobSpec{{Task: "a:job", Cron: "@every 1h", Run: func(context.Context) (int, error) { return 0, nil }}},
		},
		domain: &schema.Domain{Key: "ka"},
	})
	_ = r.Add(&fakeModule{
		id: "b",
		spec: contract.Spec{
			Key: "b", Name: "B", DefaultEnabled: false,
			Permissions: []contract.Permission{{Key: "shared"}, {Key: "p2"}},
			Nav:         []contract.NavLink{{Label: "B", Href: "/b"}},
			Jobs:        []contract.JobSpec{{Task: "b:job", Cron: "@every 1h", Run: func(context.Context) (int, error) { return 0, nil }}},
		},
		domain: &schema.Domain{Key: "kb"},
	})

	if got := len(r.SettingsDomains()); got != 1 {
		t.Fatalf("设置域应只含启用模块，got=%d", got)
	}
	perms := r.Permissions()
	if len(perms) != 2 || perms[0].Key != "p1" || perms[1].Key != "shared" {
		t.Fatalf("权限汇总/去重错误: %+v", perms)
	}
	if len(r.Nav()) != 1 || r.Nav()[0].Href != "/a" {
		t.Fatalf("导航汇总错误: %+v", r.Nav())
	}
	if jobs := r.Jobs(); len(jobs) != 1 || jobs[0].Task != "a:job" {
		t.Fatalf("任务汇总错误: %+v", jobs)
	}
	keys := r.Keys()
	if len(keys) != 1 || keys[0] != "a" {
		t.Fatalf("启用 key 列表错误: %+v", keys)
	}
}

func TestSpecsOrder(t *testing.T) {
	r := New()
	_ = r.Add(&fakeModule{id: "z", spec: contract.Spec{Key: "z"}})
	_ = r.Add(&fakeModule{id: "a", spec: contract.Spec{Key: "a"}})
	specs := r.Specs()
	if len(specs) != 2 || specs[0].Key != "z" || specs[1].Key != "a" {
		t.Fatalf("Specs 应保持注册顺序: %+v", specs)
	}
}

func TestSpecOfMinimalModule(t *testing.T) {
	// 未实现 Metadata/SettingsProvider 的模块应得到仅含 ID 的最小 Spec。
	sp := contract.SpecOf(&fakeModule{id: "bare"})
	if sp.Key != "bare" {
		t.Fatalf("最小 Spec 的 Key 应回落到 ID，实际 %q", sp.Key)
	}
	if got := contract.SettingsOf(&fakeModule{id: "bare"}); got != nil {
		t.Fatalf("未声明设置域应返回 nil，实际 %v", got)
	}
}

func TestNilRegistrySafe(t *testing.T) {
	var r *Registry
	if err := r.RegisterAll(&contract.Container{}); err != nil {
		t.Fatalf("nil 注册表 RegisterAll 应安全: %v", err)
	}
	if err := r.BootAll(context.Background(), gin.New()); err != nil {
		t.Fatalf("nil 注册表 BootAll 应安全: %v", err)
	}
	if err := r.CloseAll(context.Background()); err != nil {
		t.Fatalf("nil 注册表 CloseAll 应安全: %v", err)
	}
	if r.Keys() != nil {
		t.Fatal("nil 注册表 Keys 应为 nil")
	}
	if r.Enabled("x") {
		t.Fatal("nil 注册表 Enabled 应为 false")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
