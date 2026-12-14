package config

import "testing"

// 节点类型决定「谁跑迁移、谁跑定时任务」，配错会导致双份任务或迁移冲突，
// 因此取值校验必须严格。

func TestValidNodeType(t *testing.T) {
	for _, v := range []string{"", "master", "slave"} {
		if !ValidNodeType(v) {
			t.Errorf("%q 应合法", v)
		}
	}
	for _, v := range []string{"Master", "MASTER", "slave ", "primary", "app", "1"} {
		if ValidNodeType(v) {
			t.Errorf("%q 应被拒绝（取值严格区分大小写）", v)
		}
	}
}

func TestIsMaster(t *testing.T) {
	cases := []struct {
		nodeType string
		want     bool
	}{
		{NodeMaster, true},
		{NodeSlave, false},
		// 空串在 Load 里会被补成 master，IsMaster 也要保持同样的默认语义。
		{"", true},
	}
	for _, c := range cases {
		c := c
		t.Run(c.nodeType, func(t *testing.T) {
			cfg := &Config{NodeType: c.nodeType}
			if got := cfg.IsMaster(); got != c.want {
				t.Fatalf("NodeType=%q IsMaster()=%v，期望 %v", c.nodeType, got, c.want)
			}
		})
	}
}

func TestLoadNodeTypeDefaultAndValidation(t *testing.T) {
	t.Setenv("ORANOVEL_NODE_TYPE", "")
	cfg, err := Load("test")
	if err != nil {
		t.Fatalf("空 NODE_TYPE 应回落默认值: %v", err)
	}
	if cfg.NodeType != NodeMaster {
		t.Fatalf("默认应为 master，实际 %q", cfg.NodeType)
	}

	t.Setenv("ORANOVEL_NODE_TYPE", "slave")
	cfg, err = Load("test")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IsMaster() {
		t.Fatal("slave 节点不应是 master")
	}

	t.Setenv("ORANOVEL_NODE_TYPE", "worker-node")
	if _, err := Load("test"); err == nil {
		t.Fatal("非法 NODE_TYPE 应报错，而不是静默当成 master")
	}
}

func TestParseQueueWeights(t *testing.T) {
	// 合法输入：默认值、带空格、只有 default（io 由 worker 兜底补齐）、
	// 空串与空段（视为未配置/被忽略，worker 以兜底权重补全订阅表）。
	valid := []struct {
		in   string
		want map[string]int
	}{
		{"default=6,io=2", map[string]int{"default": 6, "io": 2}},
		{" default=6 , io=2 ", map[string]int{"default": 6, "io": 2}},
		{"default=20,io=1", map[string]int{"default": 20, "io": 1}},
		{"future=3", map[string]int{"future": 3}},
		{"", map[string]int{}},
		{"   ", map[string]int{}},
		{"default=6,,io=2", map[string]int{"default": 6, "io": 2}},
	}
	for _, c := range valid {
		got, err := parseQueueWeights(c.in)
		if err != nil {
			t.Fatalf("parseQueueWeights(%q) 不应报错: %v", c.in, err)
		}
		if len(got) != len(c.want) {
			t.Fatalf("parseQueueWeights(%q) = %v，期望 %v", c.in, got, c.want)
		}
		for name, w := range c.want {
			if got[name] != w {
				t.Fatalf("parseQueueWeights(%q)[%s] = %d，期望 %d", c.in, name, got[name], w)
			}
		}
	}

	// 非法输入：语法、非法字符、越界权重都必须显式失败。
	invalid := []string{
		"default",     // 缺 =
		"default=",    // 缺权重
		"=6",          // 缺队列名
		"default=0",   // 低于下限
		"default=21",  // 高于上限
		"default=abc", // 非整数
		"bad name=6",  // 队列名含空格
	}
	for _, in := range invalid {
		if _, err := parseQueueWeights(in); err == nil {
			t.Fatalf("parseQueueWeights(%q) 应报错", in)
		}
	}
}

func TestParseWorkerQueues(t *testing.T) {
	// 空值 = 不分片（订阅全部队列）；去重保序。
	valid := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"   ", nil},
		{"io", []string{"io"}},
		{"io,default", []string{"io", "default"}},
		{" io , default , io ", []string{"io", "default"}},
	}
	for _, c := range valid {
		got, err := parseWorkerQueues(c.in)
		if err != nil {
			t.Fatalf("parseWorkerQueues(%q) 不应报错: %v", c.in, err)
		}
		if len(got) != len(c.want) {
			t.Fatalf("parseWorkerQueues(%q) = %v，期望 %v", c.in, got, c.want)
		}
		for i, name := range c.want {
			if got[i] != name {
				t.Fatalf("parseWorkerQueues(%q)[%d] = %s，期望 %s", c.in, i, got[i], name)
			}
		}
	}

	// 非法输入：队列名含空格/非 ASCII/非法分隔符都必须显式失败。
	// 空段被宽容跳过（与 parseQueueWeights 一致），不算错。
	invalid := []string{"bad name", "队列", "io;x"}
	for _, in := range invalid {
		if _, err := parseWorkerQueues(in); err == nil {
			t.Fatalf("parseWorkerQueues(%q) 应报错", in)
		}
	}
}
