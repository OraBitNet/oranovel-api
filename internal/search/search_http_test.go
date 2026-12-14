package search

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeMeili 是最小化的 MeiliSearch HTTP 桩，用来验证真实客户端调用与 JSON 解析。
type fakeMeili struct {
	mu       sync.Mutex
	docs     map[string]map[string]any
	searches []string
	authed   bool
}

func newFakeMeili(t *testing.T) (*fakeMeili, *httptest.Server) {
	t.Helper()
	f := &fakeMeili{docs: map[string]map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"commitSha": "x", "commitDate": "x", "pkgVersion": "1.12.0"})
	})
	mux.HandleFunc("/tasks/", func(w http.ResponseWriter, r *http.Request) {
		uid := strings.TrimPrefix(r.URL.Path, "/tasks/")
		writeJSON(w, map[string]any{
			"uid": uid, "indexUid": "x", "status": "succeeded", "type": "documentAdditionOrUpdate",
			"enqueuedAt": "2024-01-01T00:00:00Z", "startedAt": "2024-01-01T00:00:00Z", "finishedAt": "2024-01-01T00:00:00Z",
		})
	})
	mux.HandleFunc("/indexes/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/documents") && r.Method == http.MethodPost:
			f.mu.Lock()
			defer f.mu.Unlock()
			var docs []map[string]any
			_ = json.NewDecoder(r.Body).Decode(&docs)
			for _, d := range docs {
				if id, ok := d["id"].(string); ok {
					f.docs[id] = d
				}
			}
			writeTask(w, map[string]any{
				"taskUid": 1, "indexUid": "x", "status": "enqueued", "type": "documentAdditionOrUpdate",
				"enqueuedAt": "2024-01-01T00:00:00Z",
			})
		case strings.HasSuffix(path, "/documents") && r.Method == http.MethodDelete:
			writeTask(w, map[string]any{
				"taskUid": 2, "indexUid": "x", "status": "enqueued", "type": "documentDeletion",
				"enqueuedAt": "2024-01-01T00:00:00Z",
			})
		case strings.HasSuffix(path, "/search"):
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			q, _ := req["q"].(string)
			f.mu.Lock()
			f.searches = append(f.searches, q)
			hits := make([]map[string]any, 0)
			for _, d := range f.docs {
				if q == "" || strings.Contains(strings.ToLower(toStr(d["title"])), strings.ToLower(q)) {
					hits = append(hits, d)
				}
			}
			f.mu.Unlock()
			writeJSON(w, map[string]any{
				"hits": hits, "query": q, "processingTimeMs": 0,
				"limit": 20, "offset": 0, "estimatedTotalHits": len(hits),
			})
		case strings.HasSuffix(path, "/settings") && r.Method == http.MethodPatch:
			writeTask(w, map[string]any{
				"taskUid": 3, "indexUid": "x", "status": "enqueued", "type": "settingsUpdate",
				"enqueuedAt": "2024-01-01T00:00:00Z",
			})
		default:
			// CreateIndex / GetIndex / GetIndexStats 等。
			if r.Method == http.MethodPost {
				writeTask(w, map[string]any{
					"taskUid": 0, "indexUid": "x", "status": "enqueued", "type": "indexCreation",
					"enqueuedAt": "2024-01-01T00:00:00Z",
				})
				return
			}
			writeJSON(w, map[string]any{"uid": "x", "primaryKey": "id", "createdAt": "2024-01-01T00:00:00Z", "updatedAt": "2024-01-01T00:00:00Z"})
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"message": "ok"})
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer testkey" {
			f.authed = true
		}
		// 消费 body 后重建，避免上游读取空 body。
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// writeTask 按 MeiliSearch 约定返回 202（异步任务受理）。
func writeTask(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(v)
}

func toStr(v any) string {
	s, _ := v.(string)
	return s
}

// TestSearchRoundTrip 用真实 meilisearch-go 客户端对桩服务执行写入与查询。
func TestSearchRoundTrip(t *testing.T) {
	_, srv := newFakeMeili(t)
	settings := Settings{Enabled: true, Host: srv.URL, APIKey: "testkey", IndexPrefix: "jio"}
	svc := New(nil, func(context.Context) Settings { return settings })
	ctx := context.Background()

	if !svc.Available(ctx) {
		t.Fatal("service should be available")
	}
	if err := svc.EnsureIndexes(ctx); err != nil {
		t.Fatalf("EnsureIndexes: %v", err)
	}
	if err := svc.Upsert(ctx, IndexForumTopics,
		Document{"id": "1", "title": "hello world", "status": "published"},
		Document{"id": "2", "title": "other topic", "status": "published"},
	); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	res, err := svc.Query(ctx, IndexForumTopics, "hello", "status = published",
		[]string{"created_at_ts:desc"}, 0, 10)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if !res.Available {
		t.Fatal("query should report Available")
	}
	if len(res.IDs) != 1 || res.IDs[0] != 1 {
		t.Fatalf("IDs = %v, want [1]", res.IDs)
	}
	if res.Total != 1 {
		t.Fatalf("Total = %d, want 1", res.Total)
	}
}

// TestSearchEmptyResult 查询未命中时返回空但 Available。
func TestSearchEmptyResult(t *testing.T) {
	_, srv := newFakeMeili(t)
	svc := New(nil, func(context.Context) Settings {
		return Settings{Enabled: true, Host: srv.URL, APIKey: "testkey"}
	})
	ctx := context.Background()
	if err := svc.Upsert(ctx, IndexForumTopics, Document{"id": "1", "title": "abc"}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	res, err := svc.Query(ctx, IndexForumTopics, "zzz", "", nil, 0, 10)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if !res.Available || len(res.IDs) != 0 {
		t.Fatalf("res = %+v", res)
	}
}

// TestIndexPrefixApplied 索引前缀会拼到索引名上。
func TestIndexPrefixApplied(t *testing.T) {
	svc := New(nil, func(context.Context) Settings {
		return Settings{Enabled: true, Host: "http://x", IndexPrefix: "site1"}
	})
	if got := svc.indexName(context.Background(), IndexForumTopics); got != "site1_forum_topics" {
		t.Fatalf("indexName = %q", got)
	}
	noPrefix := New(nil, func(context.Context) Settings { return Settings{Enabled: true, Host: "http://x"} })
	if got := noPrefix.indexName(context.Background(), IndexForumTopics); got != "forum_topics" {
		t.Fatalf("indexName = %q", got)
	}
}
