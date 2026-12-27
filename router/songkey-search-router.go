package router

import (
	"context"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/pkg/searchrelay"
	"github.com/gin-gonic/gin"
)

func setSongkeySearchRouter(router *gin.Engine) {
	socket := os.Getenv("SONGKEY_SEARCH_SOCKET")
	configuredUsers := strings.TrimSpace(os.Getenv("SONGKEY_SEARCH_USER_IDS"))
	if socket == "" || configuredUsers == "" {
		return
	}
	if !filepath.IsAbs(socket) {
		common.SysLog("Songkey search disabled: SONGKEY_SEARCH_SOCKET must be absolute")
		return
	}
	users := make(map[int]bool)
	for part := range strings.SplitSeq(configuredUsers, ",") {
		id, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || id <= 0 {
			common.SysLog("Songkey search disabled: invalid SONGKEY_SEARCH_USER_IDS")
			return
		}
		users[id] = true
	}

	dialer := &net.Dialer{Timeout: 2 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
		ResponseHeaderTimeout: 18 * time.Second,
		MaxIdleConns:          8,
		IdleConnTimeout:       30 * time.Second,
	}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL.Scheme, request.Out.URL.Host = "http", "songkey-search"
			request.Out.URL.RawQuery, request.Out.URL.ForceQuery = "", false
			// Preserve only protocol headers. Never forward the customer
			// credential, a caller-supplied identity, cookies or IP headers.
			headers := make(http.Header)
			for _, name := range []string{"Content-Type", "Accept", "Origin", "MCP-Protocol-Version", "Mcp-Session-Id", "Last-Event-ID", "Mcp-Method", "Mcp-Name", "Mcp-Param"} {
				for _, value := range request.In.Header.Values(name) {
					headers.Add(name, value)
				}
			}
			headers.Set(searchrelay.UserHeader, request.In.Header.Get(searchrelay.UserHeader))
			request.Out.Header = headers
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "Songkey search service unavailable", http.StatusBadGateway)
		},
	}
	useBearer := func(c *gin.Context) {
		scheme, token, ok := strings.Cut(c.GetHeader("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
			c.Header("WWW-Authenticate", "Bearer")
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Songkey API key required"})
			return
		}
		c.Request.Header.Del("Sec-WebSocket-Protocol")
		c.Request.Header.Del("mj-api-secret")
		c.Request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
		c.Next()
	}
	forward := func(c *gin.Context) {
		user := c.GetInt("id")
		if !users[user] {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "search preview is not enabled for this account"})
			return
		}
		if c.Request.ContentLength > searchrelay.BodyLimit {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": "search request body too large"})
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, searchrelay.BodyLimit)
		c.Request.Header.Set(searchrelay.UserHeader, strconv.Itoa(user))
		c.Header("Cache-Control", "no-store")
		proxy.ServeHTTP(c.Writer, c.Request)
	}
	group := router.Group("", middleware.RouteTag("search"), useBearer, middleware.TokenAuth())
	group.POST(searchrelay.HTTPPath, forward)
	group.Match([]string{http.MethodPost, http.MethodGet, http.MethodDelete}, searchrelay.MCPPath, forward)
}
