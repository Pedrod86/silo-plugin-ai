// Package assistant serves the AI Assistant page: a chat with Claude that
// can read the viewer's Silo library through a few tools.
package assistant

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var indexHTML []byte

// Prefix is the path segment every route lives under.
const Prefix = "/ai-assistant"

// Settings are the admin's plugin settings.
type Settings struct {
	AnthropicKey string
	Model        string
	CustomModel  string
	WebSearch    bool
	AdminsOnly   bool
	Instructions string
	SiloKey      string
	SiloURL      string
}

// ModelName is the model to call.
func (s *Settings) ModelName() string {
	if m := strings.TrimSpace(s.CustomModel); m != "" {
		return m
	}
	if m := strings.TrimSpace(s.Model); m != "" {
		return m
	}
	return DefaultModel
}

const (
	headerUserID      = "X-Silo-User-Id"
	headerUserRole    = "X-Silo-User-Role"
	headerUserName    = "X-Silo-User-Name"
	headerProfileID   = "X-Silo-Profile-Id"
	headerProfileName = "X-Silo-Profile-Name"
)

// Handler serves the page, the chat API and the job store.
type Handler struct {
	Settings func() *Settings
	// ClaudeBaseURL and SiloHTTP are overridable for tests.
	ClaudeBaseURL string
	HTTP          *http.Client

	mu   sync.Mutex
	jobs map[string]*job
	busy map[string]string // viewer → running job ID
}

// NewHandler returns a handler reading settings on every request.
func NewHandler(settings func() *Settings) *Handler {
	return &Handler{Settings: settings}
}

type job struct {
	ID       string    `json:"id"`
	Status   string    `json:"status"` // running, done, error
	Progress string    `json:"progress,omitempty"`
	Reply    string    `json:"reply,omitempty"`
	Items    []Card    `json:"items,omitempty"`
	Error    string    `json:"error,omitempty"`
	Owner    string    `json:"-"`
	Created  time.Time `json:"-"`
}

func viewerKey(r *http.Request) string {
	return r.Header.Get(headerUserID) + "/" + r.Header.Get(headerProfileID)
}

func isAdmin(r *http.Request) bool { return strings.EqualFold(r.Header.Get(headerUserRole), "admin") }

func (h *Handler) settings() *Settings {
	if h.Settings == nil {
		return &Settings{}
	}
	if s := h.Settings(); s != nil {
		return s
	}
	return &Settings{}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if i := strings.Index(p, Prefix); i >= 0 {
		p = p[i+len(Prefix):]
	}
	p = "/" + strings.Trim(p, "/")
	s := h.settings()

	if p == "/" || p == "/index.html" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(indexHTML)
		return
	}
	if p == "/healthz" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	if s.AdminsOnly && !isAdmin(r) && strings.HasPrefix(p, "/api/") && p != "/api/me" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "your admin has limited the assistant to admins"})
		return
	}
	switch {
	case p == "/api/me" && r.Method == http.MethodGet:
		name := r.Header.Get(headerProfileName)
		if name == "" {
			name = r.Header.Get(headerUserName)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"admin":      isAdmin(r),
			"name":       name,
			"profile_id": r.Header.Get(headerProfileID),
			"ready":      strings.TrimSpace(s.AnthropicKey) != "",
			"library":    strings.TrimSpace(s.SiloKey) != "",
			"allowed":    !s.AdminsOnly || isAdmin(r),
			"model":      s.ModelName(),
			"web_search": s.WebSearch,
		})
	case p == "/api/chat" && r.Method == http.MethodPost:
		h.startChat(w, r, s)
	case p == "/api/job" && r.Method == http.MethodGet:
		h.getJob(w, r)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

type chatRequest struct {
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
}

const (
	maxHistory    = 20
	maxMessageLen = 8000
	jobTTL        = 15 * time.Minute
	jobTimeout    = 4 * time.Minute
)

// startChat validates the conversation and starts a background job. Plugin
// routes are cut off after ~10 seconds, so the page polls /api/job.
func (h *Handler) startChat(w http.ResponseWriter, r *http.Request, s *Settings) {
	if strings.TrimSpace(s.AnthropicKey) == "" {
		msg := "The assistant isn't set up yet: an admin needs to add a Claude API key in the plugin's settings."
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": msg})
		return
	}
	var req chatRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 512<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	history := cleanHistory(req)
	if len(history) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "say something first"})
		return
	}
	owner := viewerKey(r)
	h.mu.Lock()
	if h.jobs == nil {
		h.jobs, h.busy = map[string]*job{}, map[string]string{}
	}
	h.sweepLocked()
	if id, ok := h.busy[owner]; ok {
		if j := h.jobs[id]; j != nil && j.Status == "running" {
			h.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]string{"error": "still working on your last message", "job": id})
			return
		}
	}
	j := &job{ID: newID(), Status: "running", Progress: "Thinking…", Owner: owner, Created: time.Now()}
	h.jobs[j.ID] = j
	h.busy[owner] = j.ID
	h.mu.Unlock()

	v := viewer{
		ProfileID:   strings.TrimSpace(r.Header.Get(headerProfileID)),
		ProfileName: r.Header.Get(headerProfileName),
		UserName:    r.Header.Get(headerUserName),
		Admin:       isAdmin(r),
	}
	go h.run(j, s, v, history)
	writeJSON(w, http.StatusAccepted, map[string]string{"job": j.ID})
}

func cleanHistory(req chatRequest) []Message {
	var out []Message
	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		text := strings.TrimSpace(m.Content)
		if (role != "user" && role != "assistant") || text == "" {
			continue
		}
		if len(text) > maxMessageLen {
			text = text[:maxMessageLen]
		}
		// The API needs alternating turns: merge repeats.
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = out[n-1].Content.(string) + "\n\n" + text
			continue
		}
		out = append(out, Message{Role: role, Content: text})
	}
	if len(out) > maxHistory {
		out = out[len(out)-maxHistory:]
	}
	for len(out) > 0 && out[0].Role != "user" {
		out = out[1:]
	}
	if len(out) == 0 || out[len(out)-1].Role != "user" {
		return nil
	}
	return out
}

type viewer struct {
	ProfileID, ProfileName, UserName string
	Admin                            bool
}

func (h *Handler) update(j *job, f func(*job)) {
	h.mu.Lock()
	f(j)
	h.mu.Unlock()
}

func (h *Handler) run(j *job, s *Settings, v viewer, history []Message) {
	ctx, cancel := context.WithTimeout(context.Background(), jobTimeout)
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			slog.Error("assistant job panicked", "panic", p)
			h.update(j, func(j *job) { j.Status, j.Error = "error", "something went wrong" })
		}
	}()
	silo := &Silo{BaseURL: s.SiloURL, APIKey: s.SiloKey, HTTP: h.HTTP}
	seen := &cardSet{byID: map[string]Card{}}
	cv := &Conversation{
		Claude:    &Claude{APIKey: s.AnthropicKey, Model: s.ModelName(), BaseURL: h.ClaudeBaseURL, HTTP: h.HTTP},
		System:    systemPrompt(s, v, silo.Configured()),
		WebSearch: s.WebSearch,
		Progress: func(p string) {
			h.update(j, func(j *job) { j.Progress = p })
		},
	}
	if silo.Configured() {
		cv.Tools = libraryTools(silo, v.ProfileID, seen)
	}
	res, err := cv.Run(ctx, history)
	h.update(j, func(j *job) {
		if err != nil {
			j.Status, j.Error = "error", err.Error()
			return
		}
		j.Status, j.Reply, j.Progress = "done", res.Text, ""
		j.Items = seen.mentionedIn(res.Text, 12)
	})
}

func (h *Handler) getJob(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	h.mu.Lock()
	j := h.jobs[id]
	var snap job
	if j != nil {
		snap = *j
	}
	h.mu.Unlock()
	if j == nil || snap.Owner != viewerKey(r) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "that reply has expired, send your message again"})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (h *Handler) sweepLocked() {
	for id, j := range h.jobs {
		if time.Since(j.Created) > jobTTL {
			delete(h.jobs, id)
			if h.busy[j.Owner] == id {
				delete(h.busy, j.Owner)
			}
		}
	}
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---------- tools ----------

// cardSet remembers library items the tools returned, to show as cards
// under the answer.
type cardSet struct {
	mu    sync.Mutex
	order []string
	byID  map[string]Card
}

func (cs *cardSet) add(cards ...Card) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	for _, c := range cards {
		id := c.ID()
		if id == "" || c.Title() == "" {
			continue
		}
		if _, ok := cs.byID[id]; !ok {
			cs.order = append(cs.order, id)
		}
		cs.byID[id] = c
	}
}

// mentionedIn returns the remembered items whose titles the answer names,
// in the order the answer names them.
func (cs *cardSet) mentionedIn(text string, max int) []Card {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	lt := strings.ToLower(text)
	type hit struct {
		pos  int
		card Card
	}
	var hits []hit
	used := map[string]bool{}
	for _, id := range cs.order {
		c := cs.byID[id]
		orig := strings.TrimSpace(c.Title())
		title := strings.ToLower(orig)
		if len(title) < 2 {
			continue
		}
		// Short titles ("It", "Up") must match their capitalisation, or every
		// "it" in the answer would count.
		pos := indexWord(text, orig)
		if pos < 0 && len([]rune(title)) >= 5 {
			pos = indexWord(lt, title)
		}
		if pos < 0 {
			continue
		}
		key := title + "|" + fmt.Sprint(c["year"])
		if used[key] {
			continue
		}
		used[key] = true
		hits = append(hits, hit{pos, c})
	}
	// Order by first mention.
	for i := 1; i < len(hits); i++ {
		for k := i; k > 0 && hits[k].pos < hits[k-1].pos; k-- {
			hits[k], hits[k-1] = hits[k-1], hits[k]
		}
	}
	out := []Card{}
	for _, x := range hits {
		if len(out) == max {
			break
		}
		card := Card{}
		for _, k := range []string{"content_id", "title", "year", "type", "poster_url"} {
			if v, ok := x.card[k]; ok {
				card[k] = v
			}
		}
		out = append(out, card)
	}
	return out
}

// indexWord finds needle in s at word boundaries.
func indexWord(s, needle string) int {
	re, err := regexp.Compile(`(^|[^\pL\pN])` + regexp.QuoteMeta(needle) + `($|[^\pL\pN])`)
	if err != nil {
		return strings.Index(s, needle)
	}
	loc := re.FindStringIndex(s)
	if loc == nil {
		return -1
	}
	return loc[0]
}

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

var mediaTypeProp = map[string]any{
	"type":        "string",
	"description": "Media type to limit to: movie, series, episode, audiobook, ebook, podcast, video. Omit for everything.",
}

func libraryTools(silo *Silo, profileID string, seen *cardSet) []Tool {
	return []Tool{
		{
			Name: "search_library",
			Description: "Search and filter the user's Silo library. Use it for any question about what they have: " +
				"titles, genres, years, best rated, longest, random picks. Returns up to 40 items with content_id, title, year, type, genres, ratings and a short overview.",
			Schema: schema(map[string]any{
				"query":    map[string]any{"type": "string", "description": "Search text (title, person, keyword). Omit to browse by filters."},
				"type":     mediaTypeProp,
				"genre":    map[string]any{"type": "string", "description": "One genre, exactly as list_genres names it"},
				"year_min": map[string]any{"type": "integer"},
				"year_max": map[string]any{"type": "integer"},
				"sort":     map[string]any{"type": "string", "description": "One of title, year, release_date, added_at, rating, runtime, random; prefix - for descending (e.g. -rating)"},
				"limit":    map[string]any{"type": "integer", "description": "1-40, default 20"},
			}),
			Status: "Searching your library…",
			Run: func(ctx context.Context, in json.RawMessage) (any, error) {
				var q CatalogQuery
				if err := json.Unmarshal(in, &q); err != nil {
					return nil, err
				}
				cards, err := silo.Catalog(ctx, q, profileID)
				if err != nil {
					return nil, err
				}
				seen.add(cards...)
				return map[string]any{"count": len(cards), "items": stripPosters(cards)}, nil
			},
		},
		{
			Name:        "recently_added",
			Description: "The newest items added to the user's library, newest first.",
			Schema: schema(map[string]any{
				"type":  mediaTypeProp,
				"limit": map[string]any{"type": "integer", "description": "1-40, default 15"},
			}),
			Status: "Checking what's new…",
			Run: func(ctx context.Context, in json.RawMessage) (any, error) {
				var q CatalogQuery
				_ = json.Unmarshal(in, &q)
				if q.Limit <= 0 {
					q.Limit = 15
				}
				q.Query, q.Genre, q.Sort = "", "", "-added_at"
				cards, err := silo.Catalog(ctx, q, profileID)
				if err != nil {
					return nil, err
				}
				seen.add(cards...)
				return map[string]any{"count": len(cards), "items": stripPosters(cards)}, nil
			},
		},
		{
			Name:        "get_item",
			Description: "Full details of one library item by content_id: overview, cast, directors, ratings, seasons, the user's watch progress.",
			Schema: schema(map[string]any{
				"content_id": map[string]any{"type": "string"},
			}, "content_id"),
			Status: "Reading the details…",
			Run: func(ctx context.Context, in json.RawMessage) (any, error) {
				var q struct {
					ContentID string `json:"content_id"`
				}
				if err := json.Unmarshal(in, &q); err != nil {
					return nil, err
				}
				c, err := silo.Item(ctx, q.ContentID, profileID)
				if err != nil {
					return nil, err
				}
				if c.ID() == "" {
					c["content_id"] = q.ContentID
				}
				seen.add(c)
				return stripPosters([]Card{c})[0], nil
			},
		},
		{
			Name:        "list_genres",
			Description: "The genres present in the user's library, to pick a valid genre for search_library.",
			Schema:      schema(map[string]any{"type": mediaTypeProp}),
			Status:      "Looking at genres…",
			Run: func(ctx context.Context, in json.RawMessage) (any, error) {
				var q struct {
					Type string `json:"type"`
				}
				_ = json.Unmarshal(in, &q)
				g, err := silo.Genres(ctx, q.Type, profileID)
				if err != nil {
					return nil, err
				}
				return map[string]any{"genres": g}, nil
			},
		},
	}
}

// stripPosters drops presigned image URLs from what the model sees: they are
// long and useless to it.
func stripPosters(cards []Card) []Card {
	out := make([]Card, len(cards))
	for i, c := range cards {
		cc := Card{}
		for k, v := range c {
			if k != "poster_url" {
				cc[k] = v
			}
		}
		out[i] = cc
	}
	return out
}

func systemPrompt(s *Settings, v viewer, library bool) string {
	var b strings.Builder
	b.WriteString("You are the AI assistant built into Silo, a self-hosted media server for movies, TV, music, audiobooks, ebooks and live TV. ")
	b.WriteString("You help people find something to watch, read or listen to, answer questions about titles, and explain how to use Silo.\n\n")
	b.WriteString("Today's date is " + time.Now().UTC().Format("Monday 2 January 2006") + ".\n")
	name := strings.TrimSpace(v.ProfileName)
	if name == "" {
		name = strings.TrimSpace(v.UserName)
	}
	if name != "" {
		b.WriteString("You are talking to " + name + ".\n")
	}
	if library {
		b.WriteString("\nYou can read this person's library with your tools. Before recommending or saying whether they have something, check with search_library (or recently_added, get_item, list_genres). ")
		b.WriteString("Prefer things they already have, and say clearly when a suggestion isn't in their library. Never invent library contents. ")
		b.WriteString("When you mention a title from their library, write its exact title as the library gives it, so the page can show it as a card they can open.\n")
	} else {
		b.WriteString("\nYou can't see this person's library yet (the admin hasn't given the plugin a Silo API key), so answer from general knowledge and say so if they ask what they have.\n")
	}
	if s.WebSearch {
		b.WriteString("You can search the web for current information such as release dates, new seasons and news.\n")
	}
	b.WriteString("\nKeep answers short and easy to read on a TV or phone: a sentence or two, then a short list when listing titles (title, year, one line on why). Use plain Markdown, no tables. Don't mention tools or content IDs.\n")
	if extra := strings.TrimSpace(s.Instructions); extra != "" {
		b.WriteString("\nThe server admin's instructions:\n" + extra + "\n")
	}
	return b.String()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
