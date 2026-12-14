package app

import (
	"strings"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/config"
	"git.orabit.net/orabit/oranovel-api/internal/jobs"
)

// 队列分片订阅表：配置权重与策略已知队列的并集，再按分片裁剪。
func TestWorkerQueueWeightsUnsharded(t *testing.T) {
	d := &Deps{Config: &config.Config{
		Ops: config.OpsConfig{QueueWeights: map[string]int{"default": 6}},
	}}
	weights, err := workerQueueWeights(d)
	if err != nil {
		t.Fatal(err)
	}
	// 未配置分片：策略涉及的队列全部订阅，缺的权重兜底补齐，default 必在。
	for _, name := range jobs.QueueNames() {
		if _, ok := weights[name]; !ok {
			t.Fatalf("未分片时应订阅策略涉及的队列 %s，实际 %v", name, weights)
		}
	}
	if weights["default"] != 6 {
		t.Fatalf("default 权重应取配置值 6，实际 %d", weights["default"])
	}
	if _, ok := weights[jobs.QueueIO]; !ok {
		t.Fatalf("io 队列应以兜底权重补齐，实际 %v", weights)
	}
}

func TestWorkerQueueWeightsSharded(t *testing.T) {
	d := &Deps{Config: &config.Config{
		Ops: config.OpsConfig{
			QueueWeights: map[string]int{"default": 6, "io": 2},
			WorkerQueues: []string{"io"},
		},
	}}
	weights, err := workerQueueWeights(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(weights) != 1 || weights[jobs.QueueIO] != 2 {
		t.Fatalf("分片 io 应只订阅 io 且权重为 2，实际 %v", weights)
	}
}

func TestWorkerQueueWeightsRejectsUnknownQueue(t *testing.T) {
	d := &Deps{Config: &config.Config{
		Ops: config.OpsConfig{WorkerQueues: []string{"io", "bogus"}},
	}}
	_, err := workerQueueWeights(d)
	if err == nil {
		t.Fatal("未知队列名应拒绝启动")
	}
	if !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("错误信息应包含拼错的队列名，实际 %v", err)
	}
}
