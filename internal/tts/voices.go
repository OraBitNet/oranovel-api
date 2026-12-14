package tts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ErrVoiceCatalogUnsupported 表示当前服务商没有已适配的官方音色目录。
var ErrVoiceCatalogUnsupported = errors.New("voice_catalog_unsupported")

// VoiceDetail 是官方音色的展示信息。
type VoiceDetail struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Scene       string `json:"scene"`
}

// VoiceCatalog 是一次官方音色目录查询的结果。
type VoiceCatalog struct {
	// Source 是适配器标识：openai / stepfun / azure / elevenlabs / minimax。
	Source string `json:"source"`
	// Label 是展示给运营的来源说明。
	Label string        `json:"label"`
	Items []VoiceDetail `json:"items"`
}

const maxVoiceCatalogBytes = 1 << 20

// openAIVoices 是 OpenAI 官方固定音色。
//
// OpenAI 没有音色列表接口，只能按文档枚举；这里不发任何网络请求。
var openAIVoices = []VoiceDetail{
	{ID: "alloy"},
	{ID: "ash"},
	{ID: "ballad"},
	{ID: "coral"},
	{ID: "echo"},
	{ID: "fable"},
	{ID: "nova"},
	{ID: "onyx"},
	{ID: "sage"},
	{ID: "shimmer"},
	{ID: "verse"},
}

// mimoVoices 是 MiMo TTS 的预置音色。
//
// 官方没有列表接口，但错填音色时 400 会回列合法清单，可据此核对。
// mimo_default 的实际音色随部署集群变化（中国集群为冰糖），故单列说明。
var mimoVoices = []VoiceDetail{
	{ID: "mimo_default", Name: "MiMo 默认", Description: "随部署集群而异，中国集群为冰糖", Scene: "通用"},
	{ID: "冰糖", Name: "冰糖", Description: "中文女声", Scene: "甜美活泼，轻松娱乐"},
	{ID: "茉莉", Name: "茉莉", Description: "中文女声", Scene: "温柔，情感与生活播客"},
	{ID: "苏打", Name: "苏打", Description: "中文男声", Scene: "清爽，科技与知识科普"},
	{ID: "白桦", Name: "白桦", Description: "中文男声", Scene: "沉稳，深度叙事与商业"},
	{ID: "Mia", Name: "Mia", Description: "英文女声", Scene: "自然流畅"},
	{ID: "Chloe", Name: "Chloe", Description: "英文女声", Scene: "温暖亲切"},
	{ID: "Milo", Name: "Milo", Description: "英文男声", Scene: "年轻活力"},
	{ID: "Dean", Name: "Dean", Description: "英文男声", Scene: "低沉磁性"},
}

// ListSystemVoices 按服务商读取官方音色目录。
//
// 各家的音色接口并不统一，因此这里只做「已适配」的服务商：
//   - OpenAI：固定枚举，无接口；
//   - StepFun：GET /v1/audio/system_voices?model=...；
//   - Azure：GET /cognitiveservices/voices/list；
//   - ElevenLabs：GET /v1/voices；
//   - MiniMax：官方没有公开列表接口，枚举常用系统音色。
//
// 火山引擎的音色由控制台分配，没有可枚举的公开目录，返回
// ErrVoiceCatalogUnsupported，由后台提示手动填写并试听。
func ListSystemVoices(ctx context.Context, cfg Config) (VoiceCatalog, error) {
	cfg = cfg.normalize()
	switch cfg.Provider {
	case ProviderAzure:
		items, err := fetchAzureVoices(ctx, cfg)
		if err != nil {
			return VoiceCatalog{}, err
		}
		return VoiceCatalog{Source: "azure", Label: "Azure 官方音色目录", Items: items}, nil
	case ProviderElevenLabs:
		items, err := fetchElevenLabsVoices(ctx, cfg)
		if err != nil {
			return VoiceCatalog{}, err
		}
		return VoiceCatalog{Source: "elevenlabs", Label: "ElevenLabs 账号音色", Items: items}, nil
	case ProviderMiniMax:
		return VoiceCatalog{
			Source: "minimax",
			Label:  "MiniMax 常用系统音色（自建音色请填控制台里的 ID）",
			Items:  miniMaxVoices,
		}, nil
	case ProviderVolcano:
		return VoiceCatalog{}, ErrVoiceCatalogUnsupported
	case ProviderMiMo:
		return VoiceCatalog{
			Source: "mimo",
			Label:  "MiMo 预置音色（固定枚举）",
			Items:  mimoVoices,
		}, nil
	}

	switch voiceCatalogProvider(cfg) {
	case "openai":
		return VoiceCatalog{
			Source: "openai",
			Label:  "OpenAI 官方固定音色（无列表接口）",
			Items:  openAIVoices,
		}, nil
	case "stepfun":
		items, err := fetchStepFunVoices(ctx, cfg)
		if err != nil {
			return VoiceCatalog{}, err
		}
		return VoiceCatalog{Source: "stepfun", Label: "StepFun 官方音色目录", Items: items}, nil
	default:
		return VoiceCatalog{}, ErrVoiceCatalogUnsupported
	}
}

// VoiceHint 给「没有已适配音色目录」的服务商一句可执行的提示。
//
// 只说「不支持下单填写」会让运营卡在原地；这里按服务商给出可填的示例或
// 获取位置，再把最终确认交给试听。
func VoiceHint(cfg Config) string {
	cfg = cfg.normalize()
	if cfg.Provider == ProviderVolcano {
		return "火山引擎的音色由控制台「音色管理」分配，接口不提供公开列表。" +
			"请填写 voice_type，例如 zh_female_shuangkuaisisi_moon_bigtts，再用下方试听确认。"
	}
	return "当前服务地址不是已适配的官方音色目录（已适配 OpenAI 官方、StepFun、Azure、ElevenLabs、MiniMax）。" +
		"OpenAI 官方音色为 alloy / ash / ballad / coral / echo / fable / nova / onyx / sage / shimmer / verse；" +
		"中转或本地服务请按其文档填写音色 ID，再用下方试听确认。"
}

// voiceCatalogProvider 按服务地址判断 OpenAI 兼容接口背后的官方服务商。
func voiceCatalogProvider(cfg Config) string {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "api.openai.com":
		return "openai"
	case host == "api.stepfun.com" || strings.Contains(strings.ToLower(u.Path), "/step_plan/"):
		return "stepfun"
	}
	return ""
}

type stepFunVoicesPayload struct {
	Voices  []string `json:"voices"`
	Details map[string]struct {
		Name        string `json:"voice-name"`
		Description string `json:"voice-description"`
		Scene       string `json:"recommended_scene"`
	} `json:"voices-details"`
}

func fetchStepFunVoices(ctx context.Context, cfg Config) ([]VoiceDetail, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("服务地址无效: %w", err)
	}
	// 合成基址可能是 /step_plan/v1，而音色目录只在标准 /v1 下。
	base := u.Scheme + "://" + u.Host + "/v1"
	reqURL := base + "/audio/system_voices?model=" + url.QueryEscape(cfg.Model)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("构造音色目录请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)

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
	var payload stepFunVoicesPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("解析音色目录失败: %w", err)
	}

	out := make([]VoiceDetail, 0, len(payload.Voices))
	for _, id := range payload.Voices {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		detail := payload.Details[id]
		name := strings.TrimSpace(detail.Name)
		if name == "" {
			name = id
		}
		out = append(out, VoiceDetail{
			ID:          id,
			Name:        name,
			Description: strings.TrimSpace(detail.Description),
			Scene:       strings.TrimSpace(detail.Scene),
		})
	}
	return out, nil
}
