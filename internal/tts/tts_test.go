package tts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

func TestOpen(t *testing.T) {
	if drv, err := Open(Config{Enabled: false}); drv != nil || err != nil {
		t.Fatalf("未启用时应返回 (nil, nil)，得到 (%v, %v)", drv, err)
	}
	if _, err := Open(Config{Enabled: true}); err == nil {
		t.Fatal("启用但缺少 API Key 时应返回错误")
	}
	if _, err := Open(Config{Enabled: true, APIKey: "k", BaseURL: "not-a-url"}); err == nil {
		t.Fatal("服务地址非法时应返回错误")
	}
	drv, err := Open(Config{Enabled: true, APIKey: "k"})
	if err != nil || drv == nil {
		t.Fatalf("合法配置应构造驱动，得到 (%v, %v)", drv, err)
	}
	if drv.ID() != "openai" {
		t.Fatalf("ID = %q，期望 openai", drv.ID())
	}
}

func TestSynthesizeRequest(t *testing.T) {
	var got map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/audio/speech" {
			t.Errorf("路径 = %q，期望 /audio/speech", r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("请求体不是合法 JSON: %v", err)
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3fake"))
	}))
	defer srv.Close()

	drv, err := Open(Config{
		Enabled: true, BaseURL: srv.URL + "/", APIKey: "secret",
		Model: "tts-1", Voice: "alloy", Speed: 1.25, Format: "mp3",
	})
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	res, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: "第一章 测试", Speed: 1000, Format: "mp3"})
	if err != nil {
		t.Fatalf("合成失败: %v", err)
	}
	if string(res.Audio) != "ID3fake" {
		t.Fatalf("音频 = %q", res.Audio)
	}
	if res.ContentType != "audio/mpeg" {
		t.Fatalf("ContentType = %q", res.ContentType)
	}
	if res.DurationSecs < 1 {
		t.Fatalf("时长估算 = %d，应至少为 1", res.DurationSecs)
	}
	if auth != "Bearer secret" {
		t.Fatalf("Authorization = %q", auth)
	}
	if got["model"] != "tts-1" || got["voice"] != "alloy" {
		t.Fatalf("请求体 = %v", got)
	}
	// 设置里的 1.25 与请求里的 1000 千分比相乘。
	if speed, _ := got["speed"].(float64); speed != 1.25 {
		t.Fatalf("speed = %v，期望 1.25", got["speed"])
	}
	if got["input"] != "第一章 测试" {
		t.Fatalf("input = %v", got["input"])
	}
}

func TestSynthesizeServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"bad key"}`))
	}))
	defer srv.Close()

	drv, _ := Open(Config{Enabled: true, BaseURL: srv.URL, APIKey: "k"})
	_, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: "正文"})
	if err == nil {
		t.Fatal("服务返回 401 时应报错")
	}
	if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "bad key") {
		t.Fatalf("错误信息应带状态码与服务端片段，实际: %v", err)
	}
}

func TestSynthesizeEmptyText(t *testing.T) {
	drv, _ := Open(Config{Enabled: true, BaseURL: "https://api.example.com/v1", APIKey: "k"})
	if _, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: "   "}); err == nil {
		t.Fatal("空文本应报错")
	}
}

func TestResolverReload(t *testing.T) {
	enabled := false
	r := NewResolver(func() Config {
		return Config{Enabled: enabled, APIKey: "k"}
	})
	if r.Current() != nil {
		t.Fatal("初始未启用时应为 nil")
	}
	enabled = true
	if err := r.Reload(); err != nil {
		t.Fatalf("Reload 失败: %v", err)
	}
	if r.Current() == nil {
		t.Fatal("启用后应有驱动")
	}
	enabled = false
	if err := r.Reload(); err != nil {
		t.Fatalf("Reload 失败: %v", err)
	}
	if r.Current() != nil {
		t.Fatal("关闭后应回到 nil")
	}
}

// 配置写错时必须保留上一份可用驱动，否则一次笔误就把听书打挂。
func TestResolverKeepsDriverOnError(t *testing.T) {
	key := "k"
	r := NewResolver(func() Config { return Config{Enabled: true, APIKey: key} })
	if err := r.Reload(); err != nil {
		t.Fatalf("Reload 失败: %v", err)
	}
	drv := r.Current()
	key = ""
	if err := r.Reload(); err == nil {
		t.Fatal("缺少 API Key 时应返回错误")
	}
	if r.Current() != drv {
		t.Fatal("重建失败时应保留原驱动")
	}
}
