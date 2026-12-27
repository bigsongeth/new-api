package searchrelay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type verifiedUser struct{}

// Handler is served only over the protected Unix socket, never on a TCP
// listener. The gateway vouches for the user on every request.
func (s *Service) Handler() http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "songkey-search", Version: "0.1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name: "web_search",
		Description: "Search public web pages and return source links for current facts, documentation, or research. " +
			"Use recent intent for news or versions, discovery for related projects or papers. Set engine only to request a specific engine " +
			"or set all when the user asks to cross-check engines.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Output, error) {
		if err := in.validate(); err != nil {
			return nil, Output{}, err
		}
		user, _ := ctx.Value(verifiedUser{}).(int)
		if user <= 0 {
			return nil, Output{}, errors.New("verified user required")
		}
		out, err := s.search(ctx, user, in)
		return nil, out, err
	})
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+HTTPPath, s.handleSearch)
	mux.Handle(MCPPath, mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, err := strconv.Atoi(r.Header.Get(UserHeader))
		if err != nil || user <= 0 {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "verified user required"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, BodyLimit)
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), verifiedUser{}, user)))
	})
}

func (s *Service) handleSearch(w http.ResponseWriter, r *http.Request) {
	var in Input
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&in)
	if err == nil && decoder.Decode(new(any)) != io.EOF {
		err = errors.New("expected one JSON object")
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid search request body"})
		return
	}
	if err := in.validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	out, err := s.search(r.Context(), r.Context().Value(verifiedUser{}).(int), in)
	switch {
	case errors.Is(err, errLimit):
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error()})
	case err != nil:
		writeJSON(w, http.StatusBadGateway, struct {
			Error string `json:"error"`
			Output
		}{err.Error(), out})
	default:
		writeJSON(w, http.StatusOK, out)
	}
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
