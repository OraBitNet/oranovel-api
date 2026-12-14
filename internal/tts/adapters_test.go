package tts

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

func TestAzureSynthesize(t *testing.T) {
	var (
		path, key, contentType, outputFormat, body string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		key = r.Header.Get("Ocp-Apim-Subscription-Key")
		contentType = r.Header.Get("Content-Type")
		outputFormat = r.Header.Get("X-Microsoft-OutputFormat")
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3fake"))
	}))
	defer srv.Close()
	old := azureAPIBase
	azureAPIBase = func(string) string { return srv.URL }
	t.Cleanup(func() { azureAPIBase = old })

	drv, err := Open(Config{
		Enabled: true, Provider: ProviderAzure,
		AzureRegion: "eastasia", AzureKey: "secret", AzureVoice: "zh-CN-XiaoxiaoNeural",
		Speed: 1.25,
	})
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	res, err := drv.Synthesize(context.Background(), contract.TTSInput{
		Text: "第一章 <测试> & 标题", Speed: 1000, Format: "mp3",
	})
	if err != nil {
		t.Fatalf("合成失败: %v", err)
	}
	if string(res.Audio) != "ID3fake" || res.ContentType != "audio/mpeg" {
		t.Fatalf("结果 = %+v", res)
	}
	if path != "/cognitiveservices/v1" {
		t.Fatalf("路径 = %q", path)
	}
	if key != "secret" || contentType != "application/ssml+xml" {
		t.Fatalf("鉴权或内容类型错误: key=%q type=%q", key, contentType)
	}
	if outputFormat != azureOutputFormat {
		t.Fatalf("输出格式 = %q", outputFormat)
	}
	if !strings.Contains(body, `<voice name="zh-CN-XiaoxiaoNeural">`) {
		t.Fatalf("SSML 缺少 voice: %s", body)
	}
	if !strings.Contains(body, `rate="+25%"`) {
		t.Fatalf("SSML 语速应为 +25%%: %s", body)
	}
	// 正文里的 < & 必须转义，否则 SSML 结构会被打断。
	if strings.Contains(body, "<测试>") || !strings.Contains(body, "&lt;测试&gt;") {
		t.Fatalf("正文未转义: %s", body)
	}
}

func TestAzureVoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cognitiveservices/voices/list" {
			t.Errorf("路径 = %q", r.URL.Path)
		}
		if r.Header.Get("Ocp-Apim-Subscription-Key") != "secret" {
			t.Errorf("缺少订阅密钥")
		}
		_, _ = w.Write([]byte(`[{"ShortName":"zh-CN-XiaoxiaoNeural","DisplayName":"晓晓","Gender":"Female","Locale":"zh-CN","StyleList":["general","news"]}]`))
	}))
	defer srv.Close()
	old := azureAPIBase
	azureAPIBase = func(string) string { return srv.URL }
	t.Cleanup(func() { azureAPIBase = old })

	catalog, err := ListSystemVoices(context.Background(), Config{
		Enabled: true, Provider: ProviderAzure, AzureRegion: "eastasia", AzureKey: "secret",
	})
	if err != nil {
		t.Fatalf("读取音色失败: %v", err)
	}
	if catalog.Source != "azure" || len(catalog.Items) != 1 {
		t.Fatalf("目录 = %+v", catalog)
	}
	item := catalog.Items[0]
	if item.ID != "zh-CN-XiaoxiaoNeural" || item.Name != "晓晓" || item.Description != "zh-CN · 女声" {
		t.Fatalf("音色 = %+v", item)
	}
}

func TestElevenLabsSynthesize(t *testing.T) {
	var path, query, key string
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query, key = r.URL.Path, r.URL.RawQuery, r.Header.Get("xi-api-key")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &payload)
		_, _ = w.Write([]byte("ID3fake"))
	}))
	defer srv.Close()
	old := elevenLabsAPIBase
	elevenLabsAPIBase = srv.URL
	t.Cleanup(func() { elevenLabsAPIBase = old })

	drv, err := Open(Config{
		Enabled: true, Provider: ProviderElevenLabs,
		ElevenLabsKey: "secret", ElevenLabsVoice: "voice123", ElevenLabsModel: "eleven_multilingual_v2",
		Speed: 1.5,
	})
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	if _, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: "正文", Speed: 1000}); err != nil {
		t.Fatalf("合成失败: %v", err)
	}
	if path != "/v1/text-to-speech/voice123" {
		t.Fatalf("路径 = %q", path)
	}
	if !strings.Contains(query, "output_format=mp3_44100_128") {
		t.Fatalf("query = %q", query)
	}
	if key != "secret" {
		t.Fatalf("xi-api-key = %q", key)
	}
	if payload["text"] != "正文" || payload["model_id"] != "eleven_multilingual_v2" {
		t.Fatalf("请求体 = %v", payload)
	}
	settings, _ := payload["voice_settings"].(map[string]any)
	// 1.5 超出 ElevenLabs 的 0.7–1.2，应夹到 1.2。
	if speed, _ := settings["speed"].(float64); speed != 1.2 {
		t.Fatalf("voice_settings.speed = %v，期望 1.2", settings["speed"])
	}
}

func TestElevenLabsVoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/voices" {
			t.Errorf("路径 = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"voices":[{"voice_id":"v1","name":"Rachel","category":"premade","labels":{"gender":"female","accent":"american"}}]}`))
	}))
	defer srv.Close()
	old := elevenLabsAPIBase
	elevenLabsAPIBase = srv.URL
	t.Cleanup(func() { elevenLabsAPIBase = old })

	catalog, err := ListSystemVoices(context.Background(), Config{
		Enabled: true, Provider: ProviderElevenLabs, ElevenLabsKey: "secret",
	})
	if err != nil {
		t.Fatalf("读取音色失败: %v", err)
	}
	if len(catalog.Items) != 1 || catalog.Items[0].ID != "v1" {
		t.Fatalf("目录 = %+v", catalog)
	}
	if !strings.Contains(catalog.Items[0].Description, "female") {
		t.Fatalf("描述应来自 labels: %+v", catalog.Items[0])
	}
}

func TestMiniMaxSynthesize(t *testing.T) {
	audio := []byte("ID3fake")
	var path, group, auth string
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, group, auth = r.URL.Path, r.URL.Query().Get("GroupId"), r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &payload)
		_, _ = w.Write([]byte(`{"data":{"audio":"` + hex.EncodeToString(audio) + `"},"extra_info":{"audio_length":2500},"base_resp":{"status_code":0,"status_msg":"success"}}`))
	}))
	defer srv.Close()

	drv, err := Open(Config{
		Enabled: true, Provider: ProviderMiniMax, MiniMaxBaseURL: srv.URL,
		MiniMaxGroupID: "g1", MiniMaxKey: "secret", MiniMaxVoice: "male-qn-qingse",
		MiniMaxModel: "speech-01-turbo",
	})
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	res, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: "正文", Speed: 1000})
	if err != nil {
		t.Fatalf("合成失败: %v", err)
	}
	if string(res.Audio) != string(audio) {
		t.Fatalf("音频 = %q", res.Audio)
	}
	if res.DurationSecs != 3 {
		t.Fatalf("时长 = %d，期望按 audio_length 取 3 秒", res.DurationSecs)
	}
	if path != "/v1/t2a_v2" || group != "g1" || auth != "Bearer secret" {
		t.Fatalf("请求形状错误: path=%q group=%q auth=%q", path, group, auth)
	}
	voice, _ := payload["voice_setting"].(map[string]any)
	if voice["voice_id"] != "male-qn-qingse" {
		t.Fatalf("voice_setting = %v", voice)
	}
}

// MiniMax 失败也返回 HTTP 200，必须读 base_resp 才能报出真正原因。
func TestMiniMaxErrorInBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"base_resp":{"status_code":1002,"status_msg":"rate limit"}}`))
	}))
	defer srv.Close()
	drv, _ := Open(Config{
		Enabled: true, Provider: ProviderMiniMax, MiniMaxBaseURL: srv.URL,
		MiniMaxGroupID: "g1", MiniMaxKey: "k",
	})
	_, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: "正文"})
	if err == nil || !strings.Contains(err.Error(), "1002") || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("错误 = %v", err)
	}
}

func TestVolcanoSynthesize(t *testing.T) {
	audio := []byte("ID3fake")
	var auth string
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &payload)
		_, _ = w.Write([]byte(`{"code":3000,"message":"Success","data":"` + base64.StdEncoding.EncodeToString(audio) + `"}`))
	}))
	defer srv.Close()
	old := volcanoTTSURL
	volcanoTTSURL = srv.URL
	t.Cleanup(func() { volcanoTTSURL = old })

	drv, err := Open(Config{
		Enabled: true, Provider: ProviderVolcano,
		VolcanoAppID: "app", VolcanoToken: "token", VolcanoCluster: "volcano_tts",
		VolcanoVoice: "zh_female_shuangkuaisisi_moon_bigtts",
	})
	if err != nil {
		t.Fatalf("构造驱动失败: %v", err)
	}
	res, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: "正文", Speed: 1000})
	if err != nil {
		t.Fatalf("合成失败: %v", err)
	}
	if string(res.Audio) != string(audio) {
		t.Fatalf("音频 = %q", res.Audio)
	}
	// 火山要求的分号格式，写成标准 Bearer 会被判鉴权失败。
	if auth != "Bearer; token" {
		t.Fatalf("Authorization = %q", auth)
	}
	app, _ := payload["app"].(map[string]any)
	if app["appid"] != "app" || app["token"] != "token" || app["cluster"] != "volcano_tts" {
		t.Fatalf("app = %v", app)
	}
	audioReq, _ := payload["audio"].(map[string]any)
	if audioReq["voice_type"] != "zh_female_shuangkuaisisi_moon_bigtts" || audioReq["encoding"] != "mp3" {
		t.Fatalf("audio = %v", audioReq)
	}
}

func TestMiniMaxVoices(t *testing.T) {
	catalog, err := ListSystemVoices(context.Background(), Config{
		Enabled: true, Provider: ProviderMiniMax,
	})
	if err != nil {
		t.Fatalf("读取音色失败: %v", err)
	}
	if catalog.Source != "minimax" || len(catalog.Items) == 0 {
		t.Fatalf("目录 = %+v", catalog)
	}
}

func TestVoiceCatalogUnsupported(t *testing.T) {
	_, err := ListSystemVoices(context.Background(), Config{
		Enabled: true, Provider: ProviderVolcano,
	})
	if err != ErrVoiceCatalogUnsupported {
		t.Fatalf("错误 = %v，期望 ErrVoiceCatalogUnsupported", err)
	}
	if hint := VoiceHint(Config{Provider: ProviderVolcano}); !strings.Contains(hint, "voice_type") {
		t.Fatalf("火山提示应给出 voice_type 示例: %s", hint)
	}
}
