package tts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

func TestSplitTextRespectsLimitAndKeepsContent(t *testing.T) {
	text := strings.Repeat("这是一句测试正文。", 300) // 2700 个字符
	chunks := splitText(text, 900)
	if len(chunks) < 3 {
		t.Fatalf("段数 = %d，期望至少 3", len(chunks))
	}
	var joined strings.Builder
	for _, chunk := range chunks {
		if n := len([]rune(chunk)); n > 900 {
			t.Fatalf("片段长度 = %d，超过上限 900", n)
		}
		if !strings.HasSuffix(chunk, "。") {
			t.Fatalf("片段应在句末断开: %q", chunk)
		}
		joined.WriteString(chunk)
	}
	if joined.String() != text {
		t.Fatalf("拼接后的文本与原文不一致")
	}
}

func TestSplitTextShortAndEmpty(t *testing.T) {
	if got := splitText("   ", 900); got != nil {
		t.Fatalf("空文本应返回 nil，得到 %v", got)
	}
	if got := splitText("短句。", 900); len(got) != 1 || got[0] != "短句。" {
		t.Fatalf("短文本不应切分，得到 %v", got)
	}
}

func TestSplitTextHardCutWithoutPunctuation(t *testing.T) {
	text := strings.Repeat("字", 25)
	chunks := splitText(text, 10)
	if len(chunks) != 3 {
		t.Fatalf("段数 = %d，期望 3", len(chunks))
	}
	for i, want := range []int{10, 10, 5} {
		if got := len([]rune(chunks[i])); got != want {
			t.Fatalf("第 %d 段长度 = %d，期望 %d", i+1, got, want)
		}
	}
}

type fakeDriver struct {
	calls  []string
	failAt int
}

func (f *fakeDriver) ID() string { return "fake" }

func (f *fakeDriver) Synthesize(_ context.Context, in contract.TTSInput) (contract.TTSResult, error) {
	f.calls = append(f.calls, in.Text)
	if f.failAt > 0 && len(f.calls) == f.failAt {
		return contract.TTSResult{}, errors.New("boom")
	}
	return contract.TTSResult{
		Audio:        []byte(fmt.Sprintf("<%d>", len(f.calls))),
		DurationSecs: 2,
		ContentType:  "audio/mpeg",
	}, nil
}

func TestChunkedDriverJoinsAudioAndDurations(t *testing.T) {
	inner := &fakeDriver{}
	drv := &chunkedDriver{inner: inner, limit: 10}
	res, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: strings.Repeat("字", 25)})
	if err != nil {
		t.Fatalf("合成失败: %v", err)
	}
	if len(inner.calls) != 3 {
		t.Fatalf("调用次数 = %d，期望 3", len(inner.calls))
	}
	if string(res.Audio) != "<1><2><3>" {
		t.Fatalf("拼接音频 = %q", res.Audio)
	}
	if res.DurationSecs != 6 {
		t.Fatalf("时长 = %d，期望 6", res.DurationSecs)
	}
}

func TestChunkedDriverReportsFailingChunk(t *testing.T) {
	drv := &chunkedDriver{inner: &fakeDriver{failAt: 2}, limit: 10}
	_, err := drv.Synthesize(context.Background(), contract.TTSInput{Text: strings.Repeat("字", 25)})
	if err == nil || !strings.Contains(err.Error(), "第 2/3 段") {
		t.Fatalf("错误 = %v，应标明失败段号", err)
	}
}

func TestChunkLimitByProvider(t *testing.T) {
	if got := chunkLimit(Config{Provider: ProviderOpenAICompatible}); got != openAIChunkRunes {
		t.Fatalf("OpenAI 兼容上限 = %d", got)
	}
	if got := chunkLimit(Config{
		Provider: ProviderOpenAICompatible,
		BaseURL:  "https://api.stepfun.com/step_plan/v1",
	}); got != stepFunChunkRunes {
		t.Fatalf("StepFun 上限 = %d，期望 %d", got, stepFunChunkRunes)
	}
	if got := chunkLimit(Config{Provider: ProviderVolcano}); got != volcanoChunkRunes {
		t.Fatalf("火山上限 = %d", got)
	}
	// 后台配置优先于服务商默认值。
	if got := chunkLimit(Config{Provider: ProviderVolcano, ChunkChars: 800}); got != 800 {
		t.Fatalf("配置上限未生效 = %d", got)
	}
}

func TestConfigChunkCharsParseAndClamp(t *testing.T) {
	cfg := ConfigFromValues(func(key string) any {
		if key == "chunk_chars" {
			return "1200"
		}
		return nil
	})
	if cfg.ChunkChars != 1200 {
		t.Fatalf("chunk_chars 解析 = %d", cfg.ChunkChars)
	}
	if got := (Config{ChunkChars: 10}).normalize().ChunkChars; got != minChunkChars {
		t.Fatalf("过小上限应夹到 %d，得到 %d", minChunkChars, got)
	}
	if got := (Config{ChunkChars: 999999}).normalize().ChunkChars; got != maxChunkChars {
		t.Fatalf("过大上限应夹到 %d，得到 %d", maxChunkChars, got)
	}
}

func TestInputLimitFromError(t *testing.T) {
	err := errors.New(`Request param: input is invalid, recommended val is: characters less than 1000 and greater than 0`)
	if got := inputLimitFromError(err); got != 1000 {
		t.Fatalf("解析出的上限 = %d，期望 1000", got)
	}
	if got := inputLimitFromError(errors.New("语音服务返回 400: bad request")); got != 0 {
		t.Fatalf("无提示时应返回 0，得到 %d", got)
	}
}

// 服务商报错里带推荐上限时，直接按推荐值下调，比盲目减半更快收敛。
func TestChunkedDriverUsesHintFromError(t *testing.T) {
	drv := &scriptedDriver{fn: func(_ int, text string) (contract.TTSResult, error) {
		if len([]rune(text)) > 900 {
			return contract.TTSResult{}, errors.New(
				`Request param: input is invalid, recommended val is: characters less than 1000 and greater than 0`)
		}
		return contract.TTSResult{Audio: []byte("<ok>"), DurationSecs: 1, ContentType: "audio/mpeg"}, nil
	}}
	// 初始 4000：首段失败后应降到 900，而不是 2000。
	res, err := (&chunkedDriver{inner: drv, limit: 4000}).Synthesize(
		context.Background(), contract.TTSInput{Text: strings.Repeat("字", 4000)})
	if err != nil {
		t.Fatalf("降级后应成功: %v", err)
	}
	if string(res.Audio) != strings.Repeat("<ok>", 5) {
		t.Fatalf("拼接音频 = %q", res.Audio)
	}
	for _, call := range drv.calls[1:] {
		if len([]rune(call)) > 900 {
			t.Fatalf("降级后仍有超长请求: %d", len([]rune(call)))
		}
	}
}

type scriptedDriver struct {
	calls []string
	fn    func(call int, text string) (contract.TTSResult, error)
}

func (s *scriptedDriver) ID() string { return "scripted" }

func (s *scriptedDriver) Synthesize(_ context.Context, in contract.TTSInput) (contract.TTSResult, error) {
	s.calls = append(s.calls, in.Text)
	return s.fn(len(s.calls), in.Text)
}

// 网络抖动或 5xx 重试一次就成功，不该把整章判失败。
func TestChunkedDriverRetriesTransientError(t *testing.T) {
	drv := &scriptedDriver{fn: func(call int, _ string) (contract.TTSResult, error) {
		if call == 1 {
			return contract.TTSResult{}, errors.New("语音服务返回 503: busy")
		}
		return contract.TTSResult{Audio: []byte("ok"), DurationSecs: 1, ContentType: "audio/mpeg"}, nil
	}}
	res, err := (&chunkedDriver{inner: drv, limit: 100}).Synthesize(
		context.Background(), contract.TTSInput{Text: "短文本"})
	if err != nil {
		t.Fatalf("重试后应成功: %v", err)
	}
	if string(res.Audio) != "ok" || len(drv.calls) != 2 {
		t.Fatalf("audio=%q calls=%d", res.Audio, len(drv.calls))
	}
}

// 服务商实际限制比配置小时（例如按字节计数），应自动减半重切而不是整章失败。
func TestChunkedDriverShrinksLimitOnInputTooLong(t *testing.T) {
	drv := &scriptedDriver{fn: func(_ int, text string) (contract.TTSResult, error) {
		if len([]rune(text)) > 100 {
			return contract.TTSResult{}, errors.New(
				`Request param: input is invalid, recommended val is: characters less than 100`)
		}
		return contract.TTSResult{Audio: []byte("<ok>"), DurationSecs: 1, ContentType: "audio/mpeg"}, nil
	}}
	// 400 个字、无标点：初始上限 200，实际只能到 100，应降级成 4 段。
	res, err := (&chunkedDriver{inner: drv, limit: 200}).Synthesize(
		context.Background(), contract.TTSInput{Text: strings.Repeat("字", 400)})
	if err != nil {
		t.Fatalf("降级后应成功: %v", err)
	}
	if string(res.Audio) != "<ok><ok><ok><ok>" {
		t.Fatalf("拼接音频 = %q", res.Audio)
	}
	// 第一次探测会按初始上限发出超长请求，失败后降级；之后都应 ≤100。
	for _, call := range drv.calls[1:] {
		if len([]rune(call)) > 100 {
			t.Fatalf("降级后仍有超长请求: %d", len([]rune(call)))
		}
	}
}

func TestStripID3v2(t *testing.T) {
	payload := []byte("MP3DATA")
	tagBody := []byte("meta")
	header := []byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, byte(len(tagBody))}
	audio := append(header, tagBody...)
	audio = append(audio, payload...)
	if got := stripID3v2(audio); string(got) != "MP3DATA" {
		t.Fatalf("剥离结果 = %q", got)
	}
	if got := stripID3v2(payload); string(got) != "MP3DATA" {
		t.Fatalf("无标签时应原样返回，得到 %q", got)
	}
}

// 中间段的 ID3 标签会打断部分播放器，必须去掉；首段保留。
func TestChunkedDriverStripsTrailingID3(t *testing.T) {
	header := []byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 3}
	tagged := append(header, []byte("tagabc")...)
	drv := &scriptedDriver{fn: func(int, string) (contract.TTSResult, error) {
		return contract.TTSResult{Audio: tagged, DurationSecs: 1, ContentType: "audio/mpeg"}, nil
	}}
	res, err := (&chunkedDriver{inner: drv, limit: 10}).Synthesize(
		context.Background(), contract.TTSInput{Text: strings.Repeat("字", 25)})
	if err != nil {
		t.Fatalf("合成失败: %v", err)
	}
	want := string(tagged) + "abcabc"
	if string(res.Audio) != want {
		t.Fatalf("拼接结果 = %q，期望 %q", res.Audio, want)
	}
}
