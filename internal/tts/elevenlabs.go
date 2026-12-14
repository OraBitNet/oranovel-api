package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

// elevenLabsAPIBase 是 ElevenLabs 的固定入口；提成变量便于测试替换。
var elevenLabsAPIBase = "https://api.elevenlabs.io"

type elevenLabsDriver struct {
	cfg    Config
	client *http.Client
}

func (d *elevenLabsDriver) ID() string { return ProviderElevenLabs }

// Synthesize 调 ElevenLabs 的 text-to-speech 接口。
//
// 音色 ID 在路径里，输出格式用 query 指定；语速只能落在 0.7–1.2，
// 超出范围时夹住而不是让服务商 400（基础语速本身可能已被运营调过）。
func (d *elevenLabsDriver) Synthesize(ctx context.Context, in contract.TTSInput) (contract.TTSResult, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return contract.TTSResult{}, errors.New("合成文本为空")
	}
	voice := strings.TrimSpace(in.Voice)
	if voice == "" {
		voice = d.cfg.ElevenLabsVoice
	}
	speed := d.cfg.Speed
	if in.Speed > 0 {
		speed = clampSpeed(speed * float64(in.Speed) / 1000)
	}

	payload := map[string]any{
		"text":     text,
		"model_id": d.cfg.ElevenLabsModel,
	}
	if speed != 1 {
		payload["voice_settings"] = map[string]any{"speed": clampElevenLabsSpeed(speed)}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("构造合成请求失败: %w", err)
	}

	endpoint := elevenLabsAPIBase + "/v1/text-to-speech/" + url.PathEscape(voice) +
		"?output_format=mp3_44100_128"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("构造合成请求失败: %w", err)
	}
	req.Header.Set("xi-api-key", d.cfg.ElevenLabsKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "audio/mpeg")

	resp, err := d.client.Do(req)
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("请求语音服务失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return contract.TTSResult{}, providerStatusError(resp)
	}
	audio, err := readAudio(resp)
	if err != nil {
		return contract.TTSResult{}, err
	}
	return audioResult(audio, text, speed), nil
}

func clampElevenLabsSpeed(v float64) float64 {
	if v < 0.7 {
		return 0.7
	}
	if v > 1.2 {
		return 1.2
	}
	return v
}

type elevenLabsVoicesPayload struct {
	Voices []struct {
		VoiceID     string            `json:"voice_id"`
		Name        string            `json:"name"`
		Description string            `json:"description"`
		Category    string            `json:"category"`
		Labels      map[string]string `json:"labels"`
	} `json:"voices"`
}

// fetchElevenLabsVoices 读取账号下的音色列表。
func fetchElevenLabsVoices(ctx context.Context, cfg Config) ([]VoiceDetail, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, elevenLabsAPIBase+"/v1/voices", nil)
	if err != nil {
		return nil, fmt.Errorf("构造音色目录请求失败: %w", err)
	}
	req.Header.Set("xi-api-key", cfg.ElevenLabsKey)

	client := &http.Client{Timeout: voiceCatalogTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求音色目录失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, providerStatusError(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxVoiceCatalogBytes))
	if err != nil {
		return nil, fmt.Errorf("读取音色目录失败: %w", err)
	}
	var payload elevenLabsVoicesPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("解析音色目录失败: %w", err)
	}

	out := make([]VoiceDetail, 0, len(payload.Voices))
	for _, item := range payload.Voices {
		id := strings.TrimSpace(item.VoiceID)
		if id == "" {
			continue
		}
		name := strings.TrimSpace(item.Name)
		if name == "" {
			name = id
		}
		desc := strings.TrimSpace(item.Description)
		if desc == "" {
			desc = joinElevenLabsLabels(item.Labels)
		}
		out = append(out, VoiceDetail{
			ID:          id,
			Name:        name,
			Description: desc,
			Scene:       strings.TrimSpace(item.Category),
		})
	}
	return out, nil
}

// joinElevenLabsLabels 把 labels 里的性别/口音/年龄拼成一句可搜索的描述。
func joinElevenLabsLabels(labels map[string]string) string {
	order := []string{"gender", "accent", "age", "use_case", "description"}
	parts := make([]string, 0, len(order))
	for _, key := range order {
		if v := strings.TrimSpace(labels[key]); v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, " · ")
}
