package searchrelay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSongkeySearchRESTAndMCP(t *testing.T) {
	exa := provider{"exa-api", func(context.Context, Input) ([]Result, error) {
		return []Result{{Title: "Python documentation", URL: "https://example.com/docs#intro"}}, nil
	}}
	serper := provider{"searchix", func(context.Context, Input) ([]Result, error) {
		return []Result{{Title: "Documentation", URL: "https://example.com/docs"}}, nil
	}}
	hikari := provider{"hikari", func(context.Context, Input) ([]Result, error) {
		return nil, errExhausted
	}}
	s := &Service{
		providers: map[string][]provider{"exa": {exa}, "serper": {serper}, "tavily": {hikari}},
		windows:   make(map[int]rateWindow),
	}
	handler := s.Handler()
	httpCall := func(body string) (*httptest.ResponseRecorder, Output) {
		r := httptest.NewRequest(http.MethodPost, HTTPPath, strings.NewReader(body))
		r.Header.Set(UserHeader, "7")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var out Output
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return w, out
	}
	request := `{"query":"python","engine":"all","limit":2}`
	w, out := httpCall(request)
	require.Equal(t, http.StatusOK, w.Code)
	require.Len(t, out.Results, 1)
	assert.Equal(t, []string{"exa", "serper"}, out.Results[0].Engines)
	assert.True(t, out.Partial)
	assert.Contains(t, out.Attempts, Attempt{"tavily", "hikari", "quota_or_rate_limited"})

	w, recent := httpCall(`{"query":"python","intent":"recent"}`)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, []Attempt{{"serper", "searchix", "ok"}}, recent.Attempts)
	w, exhausted := httpCall(`{"query":"python","engine":"tavily"}`)
	require.Equal(t, http.StatusBadGateway, w.Code)
	assert.Equal(t, []Attempt{{"tavily", "hikari", "quota_or_rate_limited"}}, exhausted.Attempts)

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(UserHeader, "7")
		handler.ServeHTTP(w, r)
	}))
	defer gateway.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: gateway.URL + MCPPath}, nil)
	require.NoError(t, err)
	defer session.Close()
	tools, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, tools.Tools, 1)
	assert.Equal(t, "web_search", tools.Tools[0].Name)
	tool, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "web_search", Arguments: json.RawMessage(request)})
	require.NoError(t, err)
	require.False(t, tool.IsError, "%+v", tool.Content)
	data, err := json.Marshal(tool.StructuredContent)
	require.NoError(t, err)
	var mcpOut Output
	require.NoError(t, json.Unmarshal(data, &mcpOut))
	assert.Equal(t, out, mcpOut)
	w, _ = httpCall(request)
	require.Equal(t, http.StatusOK, w.Code)
	w, _ = httpCall(request)
	assert.Equal(t, http.StatusTooManyRequests, w.Code)
}

func TestSongkeySearchSearchixToolErrors(t *testing.T) {
	_, err := searchixPayload([]byte(`{"jsonrpc":"2.0","result":{"isError":true,"content":[{"text":"quota exhausted"}]},"id":1}`), false)
	assert.ErrorIs(t, err, errExhausted)
	response := `{"jsonrpc":"2.0","result":{"content":[{"type":"text","text":"{\"organic\":[{\"title\":\"example\",\"link\":\"https://example.com/\",\"snippet\":\"result\"}]}"}]},"id":1}`
	data, err := searchixPayload([]byte("event: message\ndata: "+response+"\n\n"), true)
	require.NoError(t, err)
	items, err := decodeResults(data, "searchix-serper")
	require.NoError(t, err)
	assert.Equal(t, []Result{{Title: "example", URL: "https://example.com/", Snippet: "result"}}, items)
}
