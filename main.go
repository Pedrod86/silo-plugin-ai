// Command plugin is the AI Assistant plugin for Silo: an http_routes.v1 chat
// page backed by the Claude API, with tools that read the viewer's library.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"google.golang.org/protobuf/types/known/structpb"

	"silo-plugin-ai/assistant"
)

// version is set at build time with -ldflags "-X main.version=...".
var version string

//go:embed manifest.json
var manifestJSON []byte

var settings atomic.Pointer[assistant.Settings]

func currentSettings() *assistant.Settings {
	if s := settings.Load(); s != nil {
		return s
	}
	return &assistant.Settings{}
}

// configure reads the admin settings. The host calls it once per start and
// restarts the plugin when settings change.
func configure(_ context.Context, entries []*pluginv1.ConfigEntry) error {
	s := &assistant.Settings{}
	for _, e := range entries {
		v := configString(e.GetValue())
		switch strings.TrimSpace(e.GetKey()) {
		case "anthropic_api_key":
			s.AnthropicKey = v
		case "model":
			s.Model = v
		case "custom_model":
			s.CustomModel = v
		case "web_search":
			s.WebSearch = strings.EqualFold(v, "on") || strings.EqualFold(v, "true")
		case "access":
			s.AdminsOnly = strings.EqualFold(v, "admins")
		case "instructions":
			s.Instructions = v
		case "silo_api_key":
			s.SiloKey = v
		case "silo_url":
			s.SiloURL = v
		}
	}
	settings.Store(s)
	return nil
}

func configString(s *structpb.Struct) string {
	if s == nil {
		return ""
	}
	if v, ok := s.GetFields()["value"]; ok {
		switch x := v.AsInterface().(type) {
		case string:
			return strings.TrimSpace(x)
		case bool:
			return strconv.FormatBool(x)
		case float64:
			return strconv.FormatFloat(x, 'f', -1, 64)
		}
	}
	return ""
}

type routesServer struct {
	pluginv1.UnimplementedHttpRoutesServer
	handler http.Handler
}

// Handle replays the host's request against the stdlib handler.
func (s routesServer) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	vals := url.Values{}
	for k, v := range req.GetQuery().GetFields() {
		switch x := v.AsInterface().(type) {
		case string:
			vals.Set(k, x)
		case bool:
			vals.Set(k, strconv.FormatBool(x))
		case float64:
			vals.Set(k, strconv.FormatFloat(x, 'f', -1, 64))
		case []any:
			for _, e := range x {
				if str, ok := e.(string); ok {
					vals.Add(k, str)
				}
			}
		}
	}
	path := req.GetPath()
	if p, q, ok := strings.Cut(path, "?"); ok {
		path = p
		if extra, err := url.ParseQuery(q); err == nil {
			for k, v := range extra {
				if !vals.Has(k) {
					vals[k] = v
				}
			}
		}
	}
	method := req.GetMethod()
	if method == "" {
		method = http.MethodGet
	}
	u := &url.URL{Path: path, RawQuery: vals.Encode()}
	hr := httptest.NewRequest(method, u.String(), bytes.NewReader(req.GetBody())).WithContext(ctx)
	for k, v := range req.GetHeaders() {
		hr.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, hr)
	res := rec.Result()
	body, _ := io.ReadAll(res.Body)
	headers := map[string]string{}
	for k, v := range res.Header {
		headers[k] = strings.Join(v, ", ")
	}
	return &pluginv1.HandleHTTPResponse{StatusCode: int32(res.StatusCode), Headers: headers, Body: body}, nil
}

func main() {
	runtime.ServeManifestWithOptions(manifestJSON, version,
		runtime.CapabilityServers{
			HttpRoutes: routesServer{handler: assistant.NewHandler(currentSettings)},
		},
		runtime.WithConfigure(configure),
	)
}
