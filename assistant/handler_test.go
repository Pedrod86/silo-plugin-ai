package assistant

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSilo serves a tiny catalog.
func fakeSilo(t *testing.T, gotProfile *atomic.Value) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sa_test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		gotProfile.Store(r.Header.Get("X-Profile-Id"))
		switch {
		case r.URL.Path == "/api/v2/catalog":
			if r.URL.Query().Get("type") == "movie" && r.URL.Query().Get("sort") == "-rating" {
				_, _ = io.WriteString(w, `{"items":[
					{"content_id":"m1","title":"Heat","year":1995,"type":"movie","genres":["Crime"],"poster_url":"https://img/heat.jpg","versions":[{"x":1}]},
					{"content_id":"m2","title":"Up","year":2009,"type":"movie","genres":["Animation"],"overview":"`+strings.Repeat("a", 500)+`"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"items":[]}`)
		case strings.HasPrefix(r.URL.Path, "/api/v2/catalog/items/"):
			_, _ = io.WriteString(w, `{"content_id":"m1","title":"Heat","cast":[{"name":"Al Pacino"}],"crew":[{"name":"Michael Mann","job":"Director"},{"name":"X","job":"Grip"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// fakeClaude asks for search_library once, then answers.
func fakeClaude(t *testing.T, calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "sk-test" || r.Header.Get("anthropic-version") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
			return
		}
		var req struct {
			Model    string `json:"model"`
			System   string `json:"system"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []map[string]any `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
		}
		n := calls.Add(1)
		if req.Model != "claude-haiku-5-5" {
			t.Errorf("model = %q", req.Model)
		}
		if !strings.Contains(req.System, "Sam") {
			t.Errorf("system prompt lacks the viewer's name")
		}
		if n == 1 {
			if len(req.Tools) != 4 {
				t.Errorf("tools = %d, want 4", len(req.Tools))
			}
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"Let me look."},{"type":"tool_use","id":"tu1","name":"search_library","input":{"type":"movie","sort":"-rating","limit":5}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`)
			return
		}
		last := req.Messages[len(req.Messages)-1]
		var blocks []map[string]any
		_ = json.Unmarshal(last.Content, &blocks)
		if len(blocks) != 1 || blocks[0]["type"] != "tool_result" || blocks[0]["tool_use_id"] != "tu1" {
			t.Errorf("tool result not sent back: %s", last.Content)
		}
		content, _ := blocks[0]["content"].(string)
		if !strings.Contains(content, "Heat") || strings.Contains(content, "poster_url") || strings.Contains(content, "versions") {
			t.Errorf("tool result content: %s", content)
		}
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"Try **Heat** (1995), a tense crime classic."}],"stop_reason":"end_turn","usage":{"input_tokens":20,"output_tokens":9}}`)
	}))
}

func do(h http.Handler, method, path, body string, admin bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set(headerUserID, "7")
	r.Header.Set(headerProfileID, "p1")
	r.Header.Set(headerProfileName, "Sam")
	if admin {
		r.Header.Set(headerUserRole, "admin")
	} else {
		r.Header.Set(headerUserRole, "user")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestChatEndToEnd(t *testing.T) {
	var profile atomic.Value
	silo := fakeSilo(t, &profile)
	defer silo.Close()
	var calls atomic.Int32
	claude := fakeClaude(t, &calls)
	defer claude.Close()

	s := &Settings{AnthropicKey: "sk-test", Model: "claude-haiku-5-5", SiloKey: "sa_test", SiloURL: silo.URL}
	h := NewHandler(func() *Settings { return s })
	h.ClaudeBaseURL = claude.URL

	me := do(h, http.MethodGet, "/plugins/x/ai-assistant/api/me", "", false)
	if me.Code != 200 || !strings.Contains(me.Body.String(), `"ready":true`) {
		t.Fatalf("me: %d %s", me.Code, me.Body)
	}

	w := do(h, http.MethodPost, "/ai-assistant/api/chat", `{"messages":[{"role":"assistant","content":"hello"},{"role":"user","content":"best movie?"}]}`, false)
	if w.Code != http.StatusAccepted {
		t.Fatalf("chat: %d %s", w.Code, w.Body)
	}
	var start struct{ Job string }
	_ = json.Unmarshal(w.Body.Bytes(), &start)

	var j job
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r := do(h, http.MethodGet, "/ai-assistant/api/job?id="+start.Job, "", false)
		_ = json.Unmarshal(r.Body.Bytes(), &j)
		if j.Status != "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if j.Status != "done" {
		t.Fatalf("job: %+v", j)
	}
	if !strings.Contains(j.Reply, "Heat") {
		t.Errorf("reply = %q", j.Reply)
	}
	if len(j.Items) != 1 || j.Items[0].ID() != "m1" || j.Items[0]["poster_url"] != "https://img/heat.jpg" {
		t.Errorf("items = %+v", j.Items)
	}
	if profile.Load() != "p1" {
		t.Errorf("profile = %v", profile.Load())
	}
	if calls.Load() != 2 {
		t.Errorf("claude calls = %d", calls.Load())
	}

	// Another viewer can't read the job.
	r := httptest.NewRequest(http.MethodGet, "/ai-assistant/api/job?id="+start.Job, nil)
	r.Header.Set(headerUserID, "8")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound {
		t.Errorf("other viewer got %d", rec.Code)
	}
}

func TestNotConfiguredAndAdminsOnly(t *testing.T) {
	s := &Settings{}
	h := NewHandler(func() *Settings { return s })
	if w := do(h, http.MethodPost, "/ai-assistant/api/chat", `{"messages":[{"role":"user","content":"hi"}]}`, true); w.Code != http.StatusServiceUnavailable {
		t.Errorf("no key: %d", w.Code)
	}
	s.AnthropicKey, s.AdminsOnly = "k", true
	if w := do(h, http.MethodPost, "/ai-assistant/api/chat", `{"messages":[{"role":"user","content":"hi"}]}`, false); w.Code != http.StatusForbidden {
		t.Errorf("admins only: %d", w.Code)
	}
	if w := do(h, http.MethodGet, "/ai-assistant", "", false); w.Code != 200 || !strings.Contains(w.Body.String(), "AI Assistant") {
		t.Errorf("page: %d", w.Code)
	}
}

func TestBadKeyIsFriendly(t *testing.T) {
	var calls atomic.Int32
	claude := fakeClaude(t, &calls)
	defer claude.Close()
	cv := &Conversation{Claude: &Claude{APIKey: "wrong", BaseURL: claude.URL}}
	_, err := cv.Run(t.Context(), []Message{{Role: "user", Content: "hi"}})
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("err = %v", err)
	}
}

func TestCleanHistory(t *testing.T) {
	var req chatRequest
	_ = json.Unmarshal([]byte(`{"messages":[{"role":"user","content":"a"},{"role":"user","content":"b"},{"role":"system","content":"x"},{"role":"assistant","content":"c"},{"role":"user","content":"d"}]}`), &req)
	h := cleanHistory(req)
	if len(h) != 3 || h[0].Content != "a\n\nb" || h[2].Content != "d" {
		t.Errorf("history = %+v", h)
	}
	_ = json.Unmarshal([]byte(`{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"c"}]}`), &req)
	if cleanHistory(req) != nil {
		t.Error("history ending with assistant should be rejected")
	}
}

func TestTrimCardAndMentions(t *testing.T) {
	c := trimCard(map[string]any{"content_id": "1", "title": "Up", "versions": []any{1},
		"crew": []any{map[string]any{"name": "Pete Docter", "job": "Director"}, map[string]any{"name": "Y", "job": "Grip"}}}, 10)
	if _, ok := c["versions"]; ok {
		t.Error("versions kept")
	}
	if crew, _ := c["crew"].([]string); len(crew) != 1 || crew[0] != "Pete Docter (Director)" {
		t.Errorf("crew = %v", c["crew"])
	}
	cs := &cardSet{byID: map[string]Card{}}
	cs.add(Card{"content_id": "1", "title": "Up"}, Card{"content_id": "2", "title": "Heat"}, Card{"content_id": "3", "title": "It"})
	got := cs.mentionedIn("Watch heat, then cheer up with Up. Pick it later.", 10)
	if len(got) != 1 || got[0].ID() != "1" {
		t.Errorf("mentions = %+v", got)
	}
	cs.add(Card{"content_id": "4", "title": "Inception"})
	got = cs.mentionedIn("Watch Heat, then Up, and INCEPTION.", 10)
	if len(got) != 3 || got[0].ID() != "2" || got[2].ID() != "4" {
		t.Errorf("mentions = %+v", got)
	}
	if got := cs.mentionedIn("Nothing here, upbeat", 10); len(got) != 0 {
		t.Errorf("false mentions = %+v", got)
	}
}
