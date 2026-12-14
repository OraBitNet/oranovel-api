package tts

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

// volcanoTTSURL 是火山引擎语音合成的 v1 接口；提成变量便于测试替换。
var volcanoTTSURL = "https://openspeech.bytedance.com/api/v1/tts"

// volcanoSuccessCode 是火山引擎语音合成的成功码（失败也会返回 HTTP 200）。
const volcanoSuccessCode = 3000

type volcanoDriver struct {
	cfg    Config
	client *http.Client
}

func (d *volcanoDriver) ID() string { return ProviderVolcano }

// Synthesize 调火山引擎（豆包）语音合成 v1 接口。
//
// 两个容易踩的点：Authorization 是 "Bearer; <token>"（分号是官方格式），
// 鉴权同时需要请求体里的 app.token；响应音频是 base64。
func (d *volcanoDriver) Synthesize(ctx context.Context, in contract.TTSInput) (contract.TTSResult, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return contract.TTSResult{}, errors.New("合成文本为空")
	}
	voice := strings.TrimSpace(in.Voice)
	if voice == "" {
		voice = d.cfg.VolcanoVoice
	}
	speed := d.cfg.Speed
	if in.Speed > 0 {
		speed = clampSpeed(speed * float64(in.Speed) / 1000)
	}
	speed = clampVolcanoSpeed(speed)

	payload, err := json.Marshal(map[string]any{
		"app": map[string]any{
			"appid":   d.cfg.VolcanoAppID,
			"token":   d.cfg.VolcanoToken,
			"cluster": d.cfg.VolcanoCluster,
		},
		"user": map[string]any{"uid": "oranovel"},
		"audio": map[string]any{
			"voice_type":  voice,
			"encoding":    "mp3",
			"speed_ratio": speed,
			"rate":        24000,
		},
		"request": map[string]any{
			"reqid":     newRequestID(),
			"text":      text,
			"operation": "query",
		},
	})
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("构造合成请求失败: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, volcanoTTSURL, bytes.NewReader(payload))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("构造合成请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer; "+d.cfg.VolcanoToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.client.Do(req)
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("请求语音服务失败: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAudioBytes*2))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("读取合成结果失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return contract.TTSResult{}, fmt.Errorf("语音服务返回 %d: %s",
			resp.StatusCode, clipSnippet(raw))
	}

	var result struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    string `json:"data"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return contract.TTSResult{}, fmt.Errorf("解析合成结果失败: %w", err)
	}
	if result.Code != volcanoSuccessCode {
		return contract.TTSResult{}, fmt.Errorf("火山引擎返回 %d: %s",
			result.Code, strings.TrimSpace(result.Message))
	}

	audio, err := base64.StdEncoding.DecodeString(strings.TrimSpace(result.Data))
	if err != nil {
		return contract.TTSResult{}, fmt.Errorf("解析火山引擎音频失败: %w", err)
	}
	if len(audio) == 0 {
		return contract.TTSResult{}, errors.New("语音服务返回空音频")
	}
	return audioResult(audio, text, speed), nil
}

func clampVolcanoSpeed(v float64) float64 {
	if v < 0.2 {
		return 0.2
	}
	if v > 3 {
		return 3
	}
	return v
}

// newRequestID 生成火山要求的唯一请求号。
//
// 失败时退回时间戳：reqid 只用于服务端幂等与排障，不值得因为它中断合成。
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}
