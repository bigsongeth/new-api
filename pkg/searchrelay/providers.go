package searchrelay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// FromEnvironment configures upstreams with credentials supplied to the
// sidecar. Callers cannot specify upstream URLs or credentials.
func FromEnvironment() (*Service, error) {
	s := &Service{providers: make(map[string][]provider), windows: make(map[int]rateWindow)}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{
		Transport: transport,
		Timeout:   6 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	const hikari = "https://tavily.ivanli.cc/api/tavily/search"
	const searchix = "https://search.604020.xyz/mcp"
	const exa = "https://api.exa.ai/search"
	if token := os.Getenv("SONGKEY_SEARCH_HIKARI_KEY"); token != "" {
		s.providers["tavily"] = append(s.providers["tavily"], provider{"hikari", func(ctx context.Context, in Input) ([]Result, error) {
			return httpSearch(ctx, client, hikari, token, "tavily", in)
		}})
	}
	if token := os.Getenv("SONGKEY_SEARCH_SEARCHIX_KEY"); token != "" {
		s.providers["tavily"] = append(s.providers["tavily"], provider{"searchix", func(ctx context.Context, in Input) ([]Result, error) {
			return httpSearch(ctx, client, searchix, token, "searchix-tavily", in)
		}})
		s.providers["serper"] = []provider{{"searchix", func(ctx context.Context, in Input) ([]Result, error) {
			return httpSearch(ctx, client, searchix, token, "searchix-serper", in)
		}}}
	}
	exaKey := os.Getenv("SONGKEY_SEARCH_EXA_KEY")
	exaScript := os.Getenv("SONGKEY_SEARCH_EXA_MCP_SCRIPT")
	if exaKey != "" && exaScript != "" {
		return nil, errors.New("choose one Exa configuration: API key or local MCP script")
	}
	if exaKey != "" {
		s.providers["exa"] = []provider{{"exa-api", func(ctx context.Context, in Input) ([]Result, error) {
			return httpSearch(ctx, client, exa, exaKey, "exa", in)
		}}}
	}
	if exaScript != "" {
		node, err := exec.LookPath("node")
		if err != nil {
			return nil, errors.New("Node.js is required to use the local Exa pool")
		}
		gate := make(chan struct{}, 1)
		s.providers["exa"] = []provider{{"exa-pool", func(ctx context.Context, in Input) ([]Result, error) {
			select {
			case gate <- struct{}{}:
				defer func() { <-gate }()
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return localExa(ctx, node, exaScript, in)
		}}}
	}
	if len(s.providers) == 0 {
		return nil, errors.New("configure at least one search upstream")
	}
	return s, nil
}

func httpSearch(ctx context.Context, client *http.Client, endpoint, token, wire string, in Input) ([]Result, error) {
	var payload any
	searchix := strings.HasPrefix(wire, "searchix-")
	tavily := map[string]any{"query": in.Query, "max_results": in.Limit, "search_depth": "basic"}
	switch wire {
	case "exa":
		payload = map[string]any{"query": in.Query, "numResults": in.Limit, "contents": map[string]any{"highlights": true}}
	case "tavily":
		payload = tavily
	case "searchix-tavily", "searchix-serper":
		name := "search_proxy_tavily_search"
		var args any = tavily
		if wire == "searchix-serper" {
			name = "search_proxy_serper_search"
			args = map[string]any{"q": in.Query, "num": in.Limit}
		}
		payload = map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args},
		}
	default:
		return nil, errUpstream
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if searchix {
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	if wire == "exa" {
		req.Header.Set("x-api-key", token)
	} else {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPaymentRequired, http.StatusTooManyRequests:
		return nil, errExhausted
	case http.StatusOK:
	default:
		return nil, errUpstream
	}
	const maxUpstreamSize = 2 << 20
	data, err = io.ReadAll(io.LimitReader(resp.Body, maxUpstreamSize+1))
	if err != nil || len(data) > maxUpstreamSize {
		return nil, errUpstream
	}
	if searchix {
		data, err = searchixPayload(data, strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream"))
		if err != nil {
			return nil, err
		}
	}
	return decodeResults(data, wire)
}

func searchixPayload(data []byte, events bool) ([]byte, error) {
	// Searchix accepts a direct tools/call at its stateless endpoint.
	if events {
		var payload []byte
		for line := range bytes.SplitSeq(data, []byte{'\n'}) {
			if value, ok := bytes.CutPrefix(line, []byte("data:")); ok && json.Valid(bytes.TrimSpace(value)) {
				payload = bytes.TrimSpace(value)
				break
			}
		}
		data = payload
	}
	var body struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
		Result struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
			Content           []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if json.Unmarshal(data, &body) != nil {
		return nil, errUpstream
	}
	if body.Error != nil {
		if body.Error.Code == 429 || body.Error.Code == 402 {
			return nil, errExhausted
		}
		return nil, errUpstream
	}
	if body.Result.IsError {
		if len(body.Result.Content) > 0 {
			message := strings.ToLower(body.Result.Content[0].Text)
			for _, signal := range []string{"quota", "insufficient balance", "rate limit", "credits exhausted"} {
				if strings.Contains(message, signal) {
					return nil, errExhausted
				}
			}
		}
		return nil, errUpstream
	}
	if data := body.Result.StructuredContent; len(data) > 0 && string(data) != "null" {
		return data, nil
	}
	if len(body.Result.Content) == 0 {
		return nil, errUpstream
	}
	return []byte(body.Result.Content[0].Text), nil
}

func decodeResults(data []byte, wire string) ([]Result, error) {
	type link struct {
		Title      string   `json:"title"`
		URL        string   `json:"url"`
		Link       string   `json:"link"`
		Content    string   `json:"content"`
		Snippet    string   `json:"snippet"`
		Highlights []string `json:"highlights"`
	}
	var body struct {
		Code    string `json:"code"`
		Results []link `json:"results"`
		Organic []link `json:"organic"`
	}
	if json.Unmarshal(data, &body) != nil {
		return nil, errUpstream
	}
	if strings.Contains(body.Code, "cap_reached") || strings.Contains(body.Code, "rate_limit") {
		return nil, errExhausted
	}
	links := body.Results
	if wire == "searchix-serper" {
		links = body.Organic
	}
	if links == nil {
		return nil, errUpstream
	}
	results := make([]Result, 0, min(len(links), 10))
	for _, link := range links[:min(len(links), 10)] {
		switch wire {
		case "exa":
			link.Snippet = strings.Join(link.Highlights, " ")
		case "searchix-serper":
			link.URL = link.Link
		default:
			link.Snippet = link.Content
		}
		results = append(results, Result{URL: link.URL, Title: truncate(link.Title, 250), Snippet: truncate(link.Snippet, 800)})
	}
	return results, nil
}

func localExa(ctx context.Context, node, script string, in Input) ([]Result, error) {
	cmd := exec.CommandContext(ctx, node, script)
	// Reuse the Mac pool's key store and ledger. The child does not inherit
	// the sidecar's other upstream credentials.
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key == "HOME" || key == "PATH" || key == "NODE_EXTRA_CA_CERTS" || strings.HasPrefix(key, "EXA_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "songkey-search", Version: "0.1.0"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return nil, errUpstream
	}
	defer session.Close()
	reply, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "exa_search", Arguments: map[string]any{"query": in.Query, "numResults": in.Limit, "contentMode": "snippet"},
	})
	if err != nil || reply.IsError || len(reply.Content) == 0 {
		return nil, errUpstream
	}
	content, ok := reply.Content[0].(*mcp.TextContent)
	if !ok {
		return nil, errUpstream
	}
	// The existing pool's exa_search exposes ranked results as text.
	var items []Result
	var candidate Result
	for line := range strings.SplitSeq(content.Text, "\n") {
		if number, title, found := strings.Cut(line, "] "); found && strings.HasPrefix(number, "[") {
			if candidate.URL != "" {
				items = append(items, candidate)
			}
			candidate = Result{Title: truncate(title, 250)}
			continue
		}
		if candidate.Title == "" || !strings.HasPrefix(line, "    ") {
			continue
		}
		line = strings.TrimSpace(line)
		switch {
		case candidate.URL == "" && strings.HasPrefix(line, "http"):
			candidate.URL = line
		case strings.HasPrefix(line, "正文: "):
			candidate.Snippet = truncate(strings.TrimPrefix(line, "正文: "), 800)
		}
	}
	if candidate.URL != "" {
		items = append(items, candidate)
	}
	if len(items) == 0 && !strings.HasSuffix(strings.TrimSpace(content.Text), "（无结果）") {
		return nil, errUpstream
	}
	return items, nil
}

func truncate(s string, count int) string {
	runes := []rune(s)
	return string(runes[:min(len(runes), count)])
}
