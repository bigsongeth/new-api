package searchrelay

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	HTTPPath = "/v1/search"
	MCPPath  = "/mcp/search"
	// UserHeader is set by the New API gateway on the private Unix socket.
	UserHeader = "X-Songkey-Search-User"
	BodyLimit  = 16 << 10
)

var (
	engines      = []string{"exa", "tavily", "serper"}
	errLimit     = errors.New("search rate limit reached")
	errAllFailed = errors.New("search providers unavailable")
	errExhausted = errors.New("upstream quota exhausted")
	errUpstream  = errors.New("upstream request failed")
)

type Input struct {
	Query  string `json:"query" jsonschema:"Web search query"`
	Engine string `json:"engine,omitempty" jsonschema:"auto (default), exa, tavily, serper, or all for a parallel comparison"`
	Intent string `json:"intent,omitempty" jsonschema:"For auto: general (default), recent for current facts, or discovery for related projects or papers"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Maximum results per engine, 1 to 10 (default 5)"`
}

type Result struct {
	URL     string   `json:"url"`
	Title   string   `json:"title"`
	Snippet string   `json:"snippet,omitempty"`
	Engines []string `json:"engines"`
}

type Attempt struct {
	Engine   string `json:"engine"`
	Upstream string `json:"upstream"`
	Status   string `json:"status"`
}

type Output struct {
	Results  []Result  `json:"results"`
	Attempts []Attempt `json:"attempts"`
	Partial  bool      `json:"partial"`
}

type provider struct {
	name   string
	search func(context.Context, Input) ([]Result, error)
}

type Service struct {
	providers map[string][]provider
	mu        sync.Mutex
	windows   map[int]rateWindow
}

type rateWindow struct {
	start time.Time
	used  int
}

func (s *Service) admit(user, cost int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Only New API's allowlisted users can reach this socket. All tokens for a
	// user share a budget across HTTP and MCP.
	now := time.Now()
	window := s.windows[user]
	if now.Sub(window.start) >= time.Minute {
		window = rateWindow{start: now}
	}
	if window.used+cost > 12 {
		return false
	}
	window.used += cost
	s.windows[user] = window
	return true
}

func (in *Input) validate() error {
	in.Query = strings.TrimSpace(in.Query)
	if in.Query == "" || utf8.RuneCountInString(in.Query) > 500 {
		return errors.New("query must contain 1 to 500 characters")
	}
	if in.Engine == "" {
		in.Engine = "auto"
	}
	if in.Engine != "auto" && in.Engine != "all" && !slices.Contains(engines, in.Engine) {
		return errors.New("engine must be auto, exa, tavily, serper, or all")
	}
	switch in.Intent {
	case "", "general", "recent", "discovery":
	default:
		return errors.New("intent must be general, recent, or discovery")
	}
	if in.Limit == 0 {
		in.Limit = 5
	}
	if in.Limit < 1 || in.Limit > 10 {
		return errors.New("limit must be between 1 and 10")
	}
	return nil
}

func (s *Service) search(ctx context.Context, user int, in Input) (Output, error) {
	out := Output{Results: []Result{}, Attempts: []Attempt{}}
	order := []string{in.Engine}
	budget := 1
	switch in.Engine {
	case "auto":
		order = []string{"tavily", "exa", "serper"}
		switch in.Intent {
		case "recent":
			order = []string{"serper", "tavily", "exa"}
		case "discovery":
			order = []string{"exa", "tavily", "serper"}
		}
	case "all":
		order = engines
		budget = len(order)
	}
	if !s.admit(user, budget) {
		return out, errLimit
	}

	ctx, cancel := context.WithTimeout(ctx, 16*time.Second)
	defer cancel()
	type engineResult struct {
		items    []Result
		attempts []Attempt
		ok       bool
	}
	found := make([]engineResult, len(order))
	run := func(i int) {
		found[i].items, found[i].attempts, found[i].ok = s.runEngine(ctx, in, order[i])
	}
	if in.Engine == "all" {
		var group sync.WaitGroup
		for i := range order {
			group.Go(func() { run(i) })
		}
		group.Wait()
	} else {
		for i := range order {
			run(i)
			if found[i].ok || ctx.Err() != nil {
				break
			}
		}
	}

	successes := 0
	for _, result := range found {
		out.Attempts = append(out.Attempts, result.attempts...)
		if result.ok {
			successes++
		}
	}
	if successes == 0 {
		return out, errAllFailed
	}
	out.Partial = in.Engine == "all" && successes < len(order)

	// Interleave provider rankings before deduplication. Keep the first
	// original URL and record every engine that matched it.
	seen := make(map[string]int)
	for rank := range in.Limit {
		for _, result := range found {
			if rank >= len(result.items) {
				continue
			}
			item := result.items[rank]
			u, err := url.Parse(item.URL)
			if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
				continue
			}
			u.Fragment, u.RawFragment = "", ""
			u.Host = strings.ToLower(u.Host)
			key := u.String()
			if idx, ok := seen[key]; ok {
				if !slices.Contains(out.Results[idx].Engines, item.Engines[0]) {
					out.Results[idx].Engines = append(out.Results[idx].Engines, item.Engines[0])
				}
				continue
			}
			seen[key] = len(out.Results)
			out.Results = append(out.Results, item)
		}
	}
	return out, nil
}

func (s *Service) runEngine(ctx context.Context, in Input, engine string) ([]Result, []Attempt, bool) {
	providers := s.providers[engine]
	if len(providers) == 0 {
		return nil, []Attempt{{Engine: engine, Status: "not_configured"}}, false
	}
	var attempts []Attempt
	for _, source := range providers {
		if ctx.Err() != nil {
			break
		}
		attemptCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		started := time.Now()
		items, err := source.search(attemptCtx, in)
		expired := errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
		cancel()
		status := "unavailable"
		switch {
		case err == nil:
			status = "ok"
		case errors.Is(err, errExhausted):
			status = "quota_or_rate_limited"
		case expired:
			status = "timeout"
		}
		attempts = append(attempts, Attempt{engine, source.name, status})
		slog.Info("search upstream", "engine", engine, "upstream", source.name, "status", status, "elapsed_ms", time.Since(started).Milliseconds())
		if err == nil {
			for i := range items {
				items[i].Engines = []string{engine}
			}
			return items, attempts, true
		}
	}
	return nil, attempts, false
}
