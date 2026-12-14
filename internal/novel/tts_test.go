package novel

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

// TTS 编排的纯逻辑部分：存储键、文本限长、驱动失败/成功时的状态流转。
//
// 这里用内存假驱动 + 假存储覆盖合成的两条分支，不需要数据库与 Docker。
// 真实的状态落库（tts_status 变化）由 integration 测试覆盖。

// fakeTTS 是内存语音驱动。
type fakeTTS struct {
	audio []byte
	err   error
	got   contract.TTSInput
}

func (f *fakeTTS) ID() string { return "fake" }

func (f *fakeTTS) Synthesize(_ context.Context, in contract.TTSInput) (contract.TTSResult, error) {
	f.got = in
	if f.err != nil {
		return contract.TTSResult{}, f.err
	}
	return contract.TTSResult{
		Audio: f.audio, DurationSecs: 42, ContentType: "audio/mpeg",
	}, nil
}

// fakeStore 是内存存储驱动。
type fakeStore struct {
	objects map[string][]byte
	putErr  error
}

func newFakeStore() *fakeStore { return &fakeStore{objects: map[string][]byte{}} }

func (f *fakeStore) ID() string { return "fake" }

func (f *fakeStore) Put(_ context.Context, key string, r io.Reader, _ int64, _ string) error {
	if f.putErr != nil {
		return f.putErr
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f.objects[key] = b
	return nil
}

func (f *fakeStore) Open(_ context.Context, key string) (io.ReadCloser, contract.ObjectInfo, error) {
	b, ok := f.objects[key]
	if !ok {
		return nil, contract.ObjectInfo{}, errors.New("not found")
	}
	return io.NopCloser(bytes.NewReader(b)), contract.ObjectInfo{Size: int64(len(b)), ContentType: "audio/mpeg"}, nil
}

func (f *fakeStore) Delete(_ context.Context, key string) error { delete(f.objects, key); return nil }
func (f *fakeStore) Exists(_ context.Context, key string) bool  { _, ok := f.objects[key]; return ok }
func (f *fakeStore) GetSignedURL(context.Context, string, time.Duration) (string, error) {
	return "", contract.ErrSignedURLUnsupported
}

func TestTTSStorageKeyNoPathTraversal(t *testing.T) {
	key := ttsStorageKey(12, 345)
	if key != "novel/tts/12/345.mp3" {
		t.Fatalf("存储键 = %q", key)
	}
	if strings.Contains(key, "..") || strings.Contains(key, "\\") {
		t.Fatalf("存储键不应包含路径穿越片段: %q", key)
	}
	if got := ttsStorageKey(-1, 0); strings.Contains(got, "..") {
		t.Fatalf("负数 id 也不应产生穿越片段: %q", got)
	}
}

func TestTTSSynthesizeTruncatesLongText(t *testing.T) {
	drv := &fakeTTS{audio: []byte("mp3")}
	store := newFakeStore()
	svc := &Service{tts: drv, stg: store, log: testLogger()}

	long := strings.Repeat("字", ttsMaxTextRunes+500)
	if _, err := svc.synthesize(context.Background(), 3, 7, long); err != nil {
		t.Fatalf("synthesize: %v", err)
	}
	if n := len([]rune(drv.got.Text)); n != ttsMaxTextRunes {
		t.Fatalf("送给驱动的正文应截断到 %d 字，实际 %d", ttsMaxTextRunes, n)
	}
	if !strings.Contains(drv.got.Text, "字") {
		t.Fatal("截断不应破坏正文内容")
	}
	if _, ok := store.objects[ttsStorageKey(3, 7)]; !ok {
		t.Fatal("音频未写入预期存储键")
	}
}

func TestTTSSynthesizeRejectsEmptyText(t *testing.T) {
	svc := &Service{tts: &fakeTTS{audio: []byte("x")}, stg: newFakeStore(), log: testLogger()}
	if _, err := svc.synthesize(context.Background(), 1, 1, "   "); err == nil {
		t.Fatal("空正文应返回错误")
	}
}

func TestTTSSynthesizeDriverError(t *testing.T) {
	drv := &fakeTTS{err: errors.New("upstream 500")}
	store := newFakeStore()
	svc := &Service{tts: drv, stg: store, log: testLogger()}
	_, err := svc.synthesize(context.Background(), 1, 1, "正文")
	if err == nil || !strings.Contains(err.Error(), "语音驱动失败") {
		t.Fatalf("驱动错误应被包装，实际 %v", err)
	}
	if len(store.objects) != 0 {
		t.Fatal("驱动失败时不应写入任何对象")
	}
}

func TestTTSSynthesizeEmptyAudio(t *testing.T) {
	svc := &Service{tts: &fakeTTS{audio: nil}, stg: newFakeStore(), log: testLogger()}
	if _, err := svc.synthesize(context.Background(), 1, 1, "正文"); err == nil {
		t.Fatal("空音频应返回错误")
	}
}

func TestTTSSynthesizeStorageError(t *testing.T) {
	store := newFakeStore()
	store.putErr = errors.New("disk full")
	svc := &Service{tts: &fakeTTS{audio: []byte("mp3")}, stg: store, log: testLogger()}
	_, err := svc.synthesize(context.Background(), 1, 1, "正文")
	if err == nil || !strings.Contains(err.Error(), "写入音频存储失败") {
		t.Fatalf("存储错误应被包装，实际 %v", err)
	}
}

func TestTTSAvailable(t *testing.T) {
	if (&Service{}).TTSAvailable() {
		t.Fatal("未装配驱动时不应可用")
	}
	if (&Service{tts: &fakeTTS{}}).TTSAvailable() {
		t.Fatal("只有驱动没有存储时不应可用")
	}
	if !(&Service{tts: &fakeTTS{}, stg: newFakeStore()}).TTSAvailable() {
		t.Fatal("驱动+存储齐备时应可用")
	}
}

func TestReadAudioRoundTrip(t *testing.T) {
	store := newFakeStore()
	_ = store.Put(context.Background(), "k.mp3", bytes.NewReader([]byte("audio")), 5, "audio/mpeg")
	svc := &Service{stg: store, log: testLogger()}
	data, ct, err := svc.ReadAudio(context.Background(), "k.mp3")
	if err != nil {
		t.Fatalf("ReadAudio: %v", err)
	}
	if string(data) != "audio" || ct != "audio/mpeg" {
		t.Fatalf("读取结果不符: %q %q", data, ct)
	}
}

func TestClampHeartbeatSeconds(t *testing.T) {
	cases := map[int]int{-100: 1, 0: 1, 1: 1, 30: 30, 60: 60, 61: 60, 1 << 20: 60}
	for in, want := range cases {
		if got := clampHeartbeatSeconds(in); got != want {
			t.Errorf("clampHeartbeatSeconds(%d)=%d，期望 %d", in, got, want)
		}
	}
}
