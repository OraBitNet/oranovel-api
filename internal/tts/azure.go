package tts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

// azureAPIBase 由区域拼接入点；提成变量便于测试替换。
var azureAPIBase = func(region string) string {
	return "https://" + region + ".tts.speech.microsoft.com"
}

const azureOutputFormat = "audio-24khz-48kbitrate-mono-mp3"

type azureDriver struct {
	cfg    Config
	client *http.Client
}

func (d *azureDriver) ID() string { return ProviderAzure }

// Synthesize 调 Azure 语音的 SSML 接口。
//
// Azure 只接受 SSML 而不是纯文本，语速也要写成 prosody rate 百分比；
// 文本必须转义，否则正文里的 < & 会把 SSML 结构打断。
func (d *azureDriver) Synthesize(ctx context.Context, in contract.TTSInput) (contract.TTSResult, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return contract.TTSResult{}, errors.New("合成文本为空")
	}
	voice := strings.TrimSpace(in.Voice)
	if voice == "" {
		voice = d.cfg.AzureVoice
	}
	speed := d.cfg.Speed
	if in.Speed > 0 {
		speed = clampSpeed(speed * float64(in.Speed) / 1000)
	}
	// prosody rate 用百分比：+10% 表示比原速快 10%。
	rate := int(math.Round((speed - 1) * 100))
	ssml := fmt.Sprintf(
		`<speak version="1.0" xmlns="http://www.w3.org/2001/10/synthesis" xml:lang="zh-CN">`+
			`<voice name="%s"><prosody rate="%+d%%">%s</prosody></voice></speak>`,
		html.EscapeString(voice), rate, html.EscapeString(text))

	endpoint := azureAPIBase(d.cfg.AzureRegion) + "/cognitiveservices/v1"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(ssml))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("构造合成请求失败: %w", err)
	}
	req.Header.Set("Ocp-Apim-Subscription-Key", d.cfg.AzureKey)
	req.Header.Set("Content-Type", "application/ssml+xml")
	req.Header.Set("X-Microsoft-OutputFormat", azureOutputFormat)
	req.Header.Set("User-Agent", "oranovel")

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

type azureVoiceJSON struct {
	ShortName   string   `json:"ShortName"`
	DisplayName string   `json:"DisplayName"`
	Gender      string   `json:"Gender"`
	Locale      string   `json:"Locale"`
	StyleList   []string `json:"StyleList"`
}

// fetchAzureVoices 读取 Azure 官方音色列表（ShortName 才是合成时填的 ID）。
func fetchAzureVoices(ctx context.Context, cfg Config) ([]VoiceDetail, error) {
	endpoint := azureAPIBase(cfg.AzureRegion) + "/cognitiveservices/voices/list"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("构造音色目录请求失败: %w", err)
	}
	req.Header.Set("Ocp-Apim-Subscription-Key", cfg.AzureKey)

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
	var items []azureVoiceJSON
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("解析音色目录失败: %w", err)
	}

	out := make([]VoiceDetail, 0, len(items))
	for _, item := range items {
		id := strings.TrimSpace(item.ShortName)
		if id == "" {
			continue
		}
		name := strings.TrimSpace(item.DisplayName)
		if name == "" {
			name = id
		}
		desc := strings.TrimSpace(item.Locale)
		if gender := azureGenderLabel(item.Gender); gender != "" {
			if desc != "" {
				desc += " · "
			}
			desc += gender
		}
		out = append(out, VoiceDetail{
			ID:          id,
			Name:        name,
			Description: desc,
			Scene:       strings.Join(item.StyleList, "、"),
		})
	}
	return out, nil
}

func azureGenderLabel(g string) string {
	switch strings.ToLower(strings.TrimSpace(g)) {
	case "female":
		return "女声"
	case "male":
		return "男声"
	}
	return ""
}
