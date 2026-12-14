package tts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

// mimoRequestTimeout 比通用值更长：MiMo 的合成耗时与文本长度近似线性
// （实测 300 字约 17 秒、600 字约 38 秒），留足余量避免正常长段落被误判超时。
// 分段上限同时压到 300 字，两者配合才能保证单段不撞超时。
const mimoRequestTimeout = 180 * time.Second

// mimoDriver 调小米 MiMo TTS。
//
// 它不属于 OpenAI 的 /audio/speech 体系：待合成文本放在 assistant 消息里，
// 音频以 base64 塞在 choices[0].message.audio.data，因此单独成一个适配器。
// 官方只接受 wav / mp3 / pcm / pcm16，其余格式直接 400。
type mimoDriver struct {
	cfg    Config
	client *http.Client
}

func (d *mimoDriver) ID() string { return ProviderMiMo }

// mimoChatRequest 是 MiMo 的合成请求体。
type mimoChatRequest struct {
	Model    string            `json:"model"`
	Messages []mimoChatMessage `json:"messages"`
	Audio    mimoChatAudio     `json:"audio"`
}

type mimoChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type mimoChatAudio struct {
	Format string `json:"format"`
	Voice  string `json:"voice"`
}

// mimoChatResponse 只取用得到的字段：音频在 message.audio.data（base64）。
type mimoChatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
			Audio   struct {
				Data string `json:"data"`
			} `json:"audio"`
		} `json:"message"`
	} `json:"choices"`
}

// Synthesize 实现 contract.TTSDriver。
//
// 固定请求 MP3：章节合成由 chunkedDriver 按段拼接，而拼接只对 MP3 帧有效，
// WAV / PCM 拼出来是坏文件。噪音以外的格式收益不足以承担这个风险。
func (d *mimoDriver) Synthesize(ctx context.Context, in contract.TTSInput) (contract.TTSResult, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return contract.TTSResult{}, errors.New("合成文本为空")
	}
	voice := strings.TrimSpace(in.Voice)
	if voice == "" {
		voice = d.cfg.MiMoVoice
	}
	// 语速只用于估算时长。MiMo 接受 speed 参数但实测不生效
	// （同一文本 0.8 / 1.5 倍的音频时长几乎不变），写进请求只会误导运营。
	speed := d.cfg.Speed
	if in.Speed > 0 {
		speed = clampSpeed(speed * float64(in.Speed) / 1000)
	}

	payload, err := json.Marshal(mimoChatRequest{
		Model:    d.cfg.MiMoModel,
		Messages: []mimoChatMessage{{Role: "assistant", Content: text}},
		Audio:    mimoChatAudio{Format: "mp3", Voice: voice},
	})
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("构造合成请求失败: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.MiMoBaseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("构造合成请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+d.cfg.MiMoKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.client.Do(req)
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("请求语音服务失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return contract.TTSResult{}, providerStatusError(resp)
	}

	// 响应是 base64 包裹的 JSON，体积约为音频的 4/3，上限要同步放宽。
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAudioBytes*4/3+(1<<20)))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("读取合成响应失败: %w", err)
	}
	var out mimoChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return contract.TTSResult{}, fmt.Errorf("解析合成响应失败: %s", clipSnippet(raw))
	}
	if len(out.Choices) == 0 {
		return contract.TTSResult{}, fmt.Errorf("语音服务未返回音频: %s", clipSnippet(raw))
	}

	msg := out.Choices[0].Message
	data := strings.TrimSpace(msg.Audio.Data)
	if data == "" {
		// 有正文没音频，通常是模型改写失败或内容被拦截，把原因带出去。
		detail := clipSnippet(raw)
		if content := strings.TrimSpace(msg.Content); content != "" {
			detail = clipSnippet([]byte(content))
		}
		return contract.TTSResult{}, fmt.Errorf("语音服务未返回音频: %s", detail)
	}
	audio, err := decodeBase64Audio(data)
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("解码合成音频失败: %w", err)
	}
	if len(audio) == 0 {
		return contract.TTSResult{}, errors.New("语音服务返回空音频")
	}
	if len(audio) > maxAudioBytes {
		return contract.TTSResult{}, fmt.Errorf("合成音频超过 %d MB 上限", maxAudioBytes>>20)
	}
	return audioResult(audio, text, speed), nil
}

// decodeBase64Audio 解 base64 音频；兼容部分实现返回的 data URI 前缀。
func decodeBase64Audio(data string) ([]byte, error) {
	if idx := strings.Index(data, "base64,"); idx >= 0 {
		data = data[idx+len("base64,"):]
	}
	audio, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		// 少数实现的 padding 被裁掉，宽松模式再试一次。
		if loose, looseErr := base64.RawStdEncoding.DecodeString(strings.TrimRight(data, "=")); looseErr == nil {
			return loose, nil
		}
		return nil, err
	}
	return audio, nil
}
