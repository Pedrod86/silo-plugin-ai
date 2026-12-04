package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Silo reads the Silo server's own API with an admin's API key, acting as the
// viewer's profile where it can. The page's browser credential only reaches
// plugin routes, so library reads go server-side.
type Silo struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
}

// ErrSiloNotConfigured means no Silo API key is set.
var ErrSiloNotConfigured = errors.New("the plugin has no Silo API key, so it can't read the library")

func (s *Silo) Configured() bool { return s != nil && strings.TrimSpace(s.APIKey) != "" }

func (s *Silo) base() string {
	b := strings.TrimRight(strings.TrimSpace(s.BaseURL), "/")
	if b == "" {
		b = "http://127.0.0.1:8080"
	}
	if !strings.Contains(b, "://") {
		b = "http://" + b
	}
	return b
}

func (s *Silo) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: 20 * time.Second}
}

type siloError struct {
	Status int
	Msg    string
}

func (e *siloError) Error() string {
	if e.Msg != "" {
		return fmt.Sprintf("Silo answered %d: %s", e.Status, e.Msg)
	}
	return fmt.Sprintf("Silo answered %d", e.Status)
}

func (s *Silo) getOnce(ctx context.Context, path string, q url.Values, profileID string, out any) error {
	u := s.base() + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(s.APIKey))
	req.Header.Set("Accept", "application/json")
	if profileID != "" {
		req.Header.Set("X-Profile-Id", profileID)
	}
	res, err := s.client().Do(req)
	if err != nil {
		return fmt.Errorf("couldn't reach Silo at %s: %w", s.base(), err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode >= 300 {
		var p struct {
			Detail  string `json:"detail"`
			Title   string `json:"title"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &p)
		msg := p.Detail
		if msg == "" {
			msg = p.Message
		}
		if msg == "" {
			msg = p.Title
		}
		return &siloError{Status: res.StatusCode, Msg: msg}
	}
	return json.Unmarshal(data, out)
}

// get reads as the viewer's profile, and as the key's account if the key
// can't act for that profile.
func (s *Silo) get(ctx context.Context, path string, q url.Values, profileID string, out any) error {
	if !s.Configured() {
		return ErrSiloNotConfigured
	}
	err := s.getOnce(ctx, path, q, profileID, out)
	var se *siloError
	if err != nil && profileID != "" && errors.As(err, &se) && (se.Status == http.StatusForbidden || se.Status == http.StatusUnprocessableEntity) {
		err = s.getOnce(ctx, path, q, "", out)
	}
	return err
}

// Card is a library item, trimmed to what the assistant and the page need.
type Card map[string]any

// cardFields are kept from catalog cards and item details; everything else
// (file versions, tracks, markers) is noise for a conversation.
var cardFields = []string{
	"content_id", "title", "original_title", "type", "year", "release_date", "first_air_date",
	"genres", "overview", "tagline", "content_rating", "community_rating", "rating", "runtime",
	"authors", "narrators", "series_name", "series_position", "studios", "networks",
	"season_count", "episode_count", "added_at", "user_data", "user_rating", "rating_sources",
	"status", "poster_url", "library_id", "rating_imdb", "rating_tmdb", "rating_rt_critic",
	"rating_rt_audience", "show_status", "last_air_date", "countries",
}

func trimCard(m map[string]any, overviewLen int) Card {
	c := Card{}
	for _, k := range cardFields {
		v, ok := m[k]
		if !ok || v == nil || v == "" {
			continue
		}
		if k == "overview" {
			if s, ok := v.(string); ok && overviewLen > 0 && len(s) > overviewLen {
				v = s[:overviewLen] + "…"
			}
		}
		c[k] = v
	}
	// People: names only, a handful.
	for _, k := range []string{"cast", "crew"} {
		list, _ := m[k].([]any)
		var names []string
		for _, p := range list {
			pm, _ := p.(map[string]any)
			name, _ := pm["name"].(string)
			if name == "" {
				continue
			}
			if role, _ := pm["job"].(string); role != "" && k == "crew" {
				if role != "Director" && role != "Writer" && role != "Creator" {
					continue
				}
				name += " (" + role + ")"
			}
			names = append(names, name)
			if len(names) == 10 {
				break
			}
		}
		if len(names) > 0 {
			c[k] = names
		}
	}
	return c
}

// ID returns the card's content ID.
func (c Card) ID() string { s, _ := c["content_id"].(string); return s }

// Title returns the card's title.
func (c Card) Title() string { s, _ := c["title"].(string); return s }

// CatalogQuery is a library search.
type CatalogQuery struct {
	Query   string `json:"query"`
	Type    string `json:"type"`
	Genre   string `json:"genre"`
	YearMin int    `json:"year_min"`
	YearMax int    `json:"year_max"`
	Sort    string `json:"sort"`
	Limit   int    `json:"limit"`
}

var allowedSorts = map[string]bool{
	"title": true, "year": true, "release_date": true, "added_at": true,
	"rating": true, "runtime": true, "random": true,
}

// Catalog pages the library.
func (s *Silo) Catalog(ctx context.Context, q CatalogQuery, profileID string) ([]Card, error) {
	v := url.Values{}
	if t := strings.TrimSpace(q.Query); t != "" {
		v.Set("q", limitLen(t, 200))
	}
	if t := strings.ToLower(strings.TrimSpace(q.Type)); t != "" && t != "all" && t != "any" {
		v.Set("type", t)
	}
	if g := strings.TrimSpace(q.Genre); g != "" {
		v.Set("genre", limitLen(g, 80))
	}
	if q.YearMin > 0 {
		v.Set("year_min", strconv.Itoa(q.YearMin))
	}
	if q.YearMax > 0 {
		v.Set("year_max", strconv.Itoa(q.YearMax))
	}
	if srt := strings.TrimSpace(q.Sort); srt != "" && allowedSorts[strings.TrimPrefix(srt, "-")] {
		v.Set("sort", srt)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 40 {
		limit = 40
	}
	v.Set("limit", strconv.Itoa(limit))
	v.Set("skip_total", "true")
	v.Set("image_size", "small")
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err := s.get(ctx, "/api/v2/catalog", v, profileID, &page); err != nil {
		return nil, err
	}
	out := make([]Card, 0, len(page.Items))
	for _, it := range page.Items {
		if c := trimCard(it, 300); c.ID() != "" {
			out = append(out, c)
		}
	}
	return out, nil
}

// Item reads one item's details.
func (s *Silo) Item(ctx context.Context, contentID, profileID string) (Card, error) {
	contentID = strings.TrimSpace(contentID)
	if contentID == "" {
		return nil, errors.New("content_id is required")
	}
	var m map[string]any
	v := url.Values{"image_size": {"small"}}
	if err := s.get(ctx, "/api/v2/catalog/items/"+url.PathEscape(limitLen(contentID, 512)), v, profileID, &m); err != nil {
		return nil, err
	}
	// Some responses wrap the item.
	if inner, ok := m["item"].(map[string]any); ok {
		m = inner
	}
	return trimCard(m, 2000), nil
}

// Genres lists the library's genres, optionally for one media type.
func (s *Silo) Genres(ctx context.Context, mediaType, profileID string) ([]string, error) {
	v := url.Values{"skip_technical": {"true"}}
	if t := strings.ToLower(strings.TrimSpace(mediaType)); t != "" && t != "all" {
		v.Set("type", t)
	}
	var f struct {
		Genres []string `json:"genres"`
	}
	if err := s.get(ctx, "/api/v2/catalog/filters", v, profileID, &f); err != nil {
		return nil, err
	}
	return f.Genres, nil
}

func limitLen(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}
