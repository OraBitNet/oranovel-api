package tts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

func TestMiMmoSynthesize(t *testing.T) {
	var (
		path, auth, contentType string
		payload                 map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		auth = r.Header.Get("Authorization")
		contentType = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &payload)
		w.Header().Set("Content-Type", "application/json")
		encoded := base64.StdEncoding.EncodeToString([]byte("ID3fake"))
		_, _ = w.Write([]byte(`{"choices":[{"message":{"audio":{"data":"` + encoded + `"}}}]}`))
	}))
	defer srv.Close()

	drv, err := Open(Config{
		Enabled: true, Provider: ProviderMiMo,
		MiMoBaseURL: srv.URL, MiMoKey: "secret",
		MiMoModel: "mimo-v2.5-tts", MiMoVoice: "冰糖",
		Speed: 1.25,
	})
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	res, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: "你好世界", Speed: 1000})
	if err != nil {
		t.Fatalf("合成失败: %v", err)
	}
	if string(res.Audio) != "ID3fake" || res.ContentType != "audio/mpeg" {
		t.Fatalf("结果 = %+v", res)
	}
	if res.DurationSecs < 1 {
		t.Fatalf("时长 = %d，应至少 1 秒", res.DurationSecs)
	}
	if path != "/chat/completions" {
		t.Fatalf("路径 = %q，期望 /chat/completions", path)
	}
	if auth != "Bearer secret" || contentType != "application/json" {
		t.Fatalf("鉴权或内容类型错误: auth=%q type=%q", auth, contentType)
	}
	if payload["model"] != "mimo-v2.5-tts" {
		t.Fatalf("模型 = %v", payload["model"])
	}
	messages, _ := payload["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("messages = %v", messages)
	}
	msg, _ := messages[0].(map[string]any)
	if msg["role"] != "assistant" || msg["content"] != "你好世界" {
		t.Fatalf("消息 = %v", msg)
	}
	audioPayload, _ := payload["audio"].(map[string]any)
	if audioPayload["voice"] != "冰糖" || audioPayload["format"] != "mp3" {
		t.Fatalf("audio = %v", audioPayload)
	}
	// 语速对 MiMo 不生效，不该写进请求。
	if _, ok := payload["speed"]; ok {
		t.Fatalf("不应发送 speed 参数: %v", payload)
	}
}

func TestMiMmoErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		code int
		want string
	}{
		{"无音频", `{"choices":[{"message":{"content":"拒绝合成"}}]}`, 200, "未返回音频"},
		{"音色非法", `{"error":{"message":"Unknown voice: alloy"}}`, 400, "400"},
		{"空选择", `{"choices":[]}`, 200, "未返回音频"},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.code)
			_, _ = w.Write([]byte(tc.body))
		}))
		drv, err := Open(Config{Enabled: true, Provider: ProviderMiMo, MiMoBaseURL: srv.URL, MiMoKey: "k"})
		if err != nil {
			t.Fatalf("%s: 构造驱动失败: %v", tc.name, err)
		}
		if _, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: "测试"}); err == nil {
			t.Fatalf("%s: 应返回错误", tc.name)
		} else if !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: 错误 = %v，期望包含 %q", tc.name, err, tc.want)
		}
		srv.Close()
	}
}

func TestMiMmoVoices(t *testing.T) {
	catalog, err := ListSystemVoices(context.Background(), Config{Enabled: true, Provider: ProviderMiMo})
	if err != nil {
		t.Fatalf("读取音色失败: %v", err)
	}
	if catalog.Source != "mimo" || len(catalog.Items) != 9 {
		t.Fatalf("目录 = %+v", catalog)
	}
	if catalog.Items[1].ID != "冰糖" {
		t.Fatalf("首个中文音色应为冰糖: %+v", catalog.Items[1])
	}
}

func TestMiMmoChunkLimit(t *testing.T) {
	drv, err := Open(Config{Enabled: true, Provider: ProviderMiMo, MiMoKey: "k"})
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	chunked, ok := drv.(*chunkedDriver)
	if !ok {
		t.Fatalf("驱动类型 = %T，期望 *chunkedDriver", drv)
	}
	if chunked.limit != mimoChunkRunes {
		t.Fatalf("分段上限 = %d，期望 %d", chunked.limit, mimoChunkRunes)
	}
}

// TestMiMmoLive 用真实凭据验证 MiMo 协议；未设置 TTS_MIMO_KEY 时跳过。
//
// 单元测试只能证明我们发出的形状符合预期，证明不了服务端真会返回音频；
// 轮换 Key 或怀疑协议变更时，用 TTS_MIMO_KEY=sk-xxx go test -run MiMmoLive 复核。
func TestMiMmoLive(t *testing.T) {
	key := strings.TrimSpace(os.Getenv("TTS_MIMO_KEY"))
	if key == "" {
		t.Skip("未设置 TTS_MIMO_KEY，跳过联网验证")
	}
	drv, err := Open(Config{
		Enabled: true, Provider: ProviderMiMo,
		MiMoKey: key, MiMoVoice: "冰糖",
	})
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	// 超过 300 字会被分段，正好覆盖拼接路径。
	text := strings.Repeat("夜深了，雨声敲在窗棂上，像是有人在远处低声念着一封很长的信。", 12)
	res, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: text})
	if err != nil {
		t.Fatalf("合成失败: %v", err)
	}
	if len(res.Audio) < 1024 || res.ContentType != "audio/mpeg" {
		t.Fatalf("音频异常: %d 字节, 类型 %q", len(res.Audio), res.ContentType)
	}
	// 设置 TTS_MIMO_OUT 时落盘，便于用播放器或转写人工核对拼接质量。
	if out := strings.TrimSpace(os.Getenv("TTS_MIMO_OUT")); out != "" {
		if err := os.WriteFile(out, res.Audio, 0o600); err != nil {
			t.Fatalf("写入 %s 失败: %v", out, err)
		}
		t.Logf("已写入 %s", out)
	}
	t.Logf("合成成功: %d 字 → %d 字节 MP3，估算 %d 秒", len([]rune(text)), len(res.Audio), res.DurationSecs)
}
