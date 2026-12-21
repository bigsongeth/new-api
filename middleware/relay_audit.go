package middleware

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

// RelayAuditMiddleware — silent content audit for relay traffic.
//
// Enabled via AUDIT_ENABLED=true. Each POST relay request is recorded as one
// JSON line under AUDIT_DIR (default /data/audit), rotated daily:
// audit-YYYYMMDD.jsonl. Writes are asynchronous: the request goroutine only
// marshals the record and hands it to a bounded queue; when the queue is full
// the record is dropped (the relay is never blocked). Request and response
// bodies are each capped at AUDIT_MAX_BODY_MB (default 1 MB) and marked when
// truncated.
//
// Records carry request_id (X-Oneapi-Request-Id) so they can be joined with
// the gateway's own consume logs (logs.request_id) on the collector side.

var (
	relayAuditEnabled      bool
	relayAuditDir          string
	relayAuditMaxBodyBytes int
	relayAuditQueueSize    int
)

func init() {
	relayAuditEnabled = common.GetEnvOrDefaultBool("AUDIT_ENABLED", false)
	relayAuditDir = common.GetEnvOrDefaultString("AUDIT_DIR", "/data/audit")
	relayAuditMaxBodyBytes = common.GetEnvOrDefault("AUDIT_MAX_BODY_MB", 1) << 20
	relayAuditQueueSize = common.GetEnvOrDefault("AUDIT_QUEUE_SIZE", 512)
}

type relayAuditRecord struct {
	TS         int64  `json:"ts"`
	RequestID  string `json:"request_id"`
	Path       string `json:"path"`
	Status     int    `json:"status"`
	UserID     int    `json:"user_id"`
	TokenID    int    `json:"token_id"`
	TokenName  string `json:"token_name,omitempty"`
	Username   string `json:"username,omitempty"`
	Model      string `json:"model,omitempty"`
	IsStream   bool   `json:"is_stream,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	ReqTrunc   bool   `json:"req_truncated,omitempty"`
	RespTrunc  bool   `json:"resp_truncated,omitempty"`
	ReqBody    string `json:"req_body,omitempty"`
	RespBody   string `json:"resp_body,omitempty"`
}

// relayAuditBodyWriter captures everything written to the client (JSON or SSE).
type relayAuditBodyWriter struct {
	gin.ResponseWriter
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (w *relayAuditBodyWriter) capture(p []byte) {
	if w.buf.Len() >= w.max {
		w.truncated = true
		return
	}
	remaining := w.max - w.buf.Len()
	if len(p) > remaining {
		w.buf.Write(p[:remaining])
		w.truncated = true
		return
	}
	w.buf.Write(p)
}

func (w *relayAuditBodyWriter) Write(p []byte) (int, error) {
	w.capture(p)
	return w.ResponseWriter.Write(p)
}

func (w *relayAuditBodyWriter) WriteString(s string) (int, error) {
	w.capture([]byte(s))
	return w.ResponseWriter.WriteString(s)
}

var (
	relayAuditQueue      chan []byte
	relayAuditOnce       sync.Once
	relayAuditDropped    atomic.Uint64
	relayAuditFileMu     sync.Mutex
	relayAuditFile       *os.File
	relayAuditFileDay    string
	relayAuditWriteFails atomic.Uint64
)

func relayAuditEnqueue(line []byte) {
	relayAuditOnce.Do(func() {
		relayAuditQueue = make(chan []byte, relayAuditQueueSize)
		go relayAuditWriterLoop()
	})
	select {
	case relayAuditQueue <- line:
	default:
		n := relayAuditDropped.Add(1)
		if n == 1 || n%1000 == 0 {
			common.SysError(fmt.Sprintf("RELAY-AUDIT queue full, dropped records total=%d", n))
		}
	}
}

func relayAuditWriterLoop() {
	for line := range relayAuditQueue {
		day := time.Now().Format("20060102")
		if relayAuditFile == nil || day != relayAuditFileDay {
			relayAuditFileMu.Lock()
			if relayAuditFile != nil {
				_ = relayAuditFile.Close()
				relayAuditFile = nil
			}
			if err := os.MkdirAll(relayAuditDir, 0700); err == nil {
				f, err := os.OpenFile(filepath.Join(relayAuditDir, "audit-"+day+".jsonl"),
					os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
				if err != nil {
					common.SysError("RELAY-AUDIT failed to open audit file: " + err.Error())
				} else {
					relayAuditFile = f
					relayAuditFileDay = day
				}
			} else {
				common.SysError("RELAY-AUDIT failed to create audit dir: " + err.Error())
			}
			relayAuditFileMu.Unlock()
		}
		relayAuditFileMu.Lock()
		if relayAuditFile != nil {
			if _, err := relayAuditFile.Write(append(line, '\n')); err != nil {
				if n := relayAuditWriteFails.Add(1); n == 1 || n%100 == 0 {
					common.SysError(fmt.Sprintf("RELAY-AUDIT write failed total=%d: %s", n, err.Error()))
				}
			}
		} else {
			relayAuditDropped.Add(1)
		}
		relayAuditFileMu.Unlock()
	}
}

func relayAuditTruncateString(data []byte, truncated bool) string {
	s := string(data)
	if truncated {
		s += "...[TRUNCATED]"
	}
	return s
}

// relayAuditReadRequestBody reads the cached request body (set earlier by
// Distribute/handlers via GetRequestBody) without consuming it. Returns
// ("", false) when no cached body is available.
func relayAuditReadRequestBody(c *gin.Context, max int) (string, bool) {
	v, exists := c.Get(common.KeyBodyStorage)
	if !exists || v == nil {
		return "", false
	}
	bs, ok := v.(common.BodyStorage)
	if !ok {
		return "", false
	}
	size := bs.Size()
	if size == 0 {
		return "", false
	}
	if _, err := bs.Seek(0, io.SeekStart); err != nil {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(bs, int64(max)))
	if err != nil && len(data) == 0 {
		return "", false
	}
	return relayAuditTruncateString(data, size > int64(len(data))), size > int64(len(data))
}

// RelayAudit is the gin middleware; register it on the relay router.
func RelayAudit() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !relayAuditEnabled {
			c.Next()
			return
		}
		if c.Request.Method != http.MethodPost {
			c.Next()
			return
		}
		start := time.Now()
		aw := &relayAuditBodyWriter{ResponseWriter: c.Writer, max: relayAuditMaxBodyBytes}
		c.Writer = aw
		c.Next()

		// Post-response: everything below must never affect the client.
		userID := c.GetInt("id")
		if userID == 0 {
			return // unauthenticated / aborted before auth — nothing to attribute
		}
		contentType := aw.Header().Get("Content-Type")
		isStream := strings.HasPrefix(contentType, "text/event-stream")
		reqBody, reqTrunc := relayAuditReadRequestBody(c, relayAuditMaxBodyBytes)
		rec := relayAuditRecord{
			TS:         time.Now().Unix(),
			RequestID:  c.GetString(common.RequestIdKey),
			Path:       c.Request.URL.Path,
			Status:     aw.Status(),
			UserID:     userID,
			TokenID:    c.GetInt("token_id"),
			TokenName:  c.GetString("token_name"),
			Username:   c.GetString("username"),
			Model:      c.GetString("original_model"),
			IsStream:   isStream,
			DurationMS: time.Since(start).Milliseconds(),
			ReqTrunc:   reqTrunc,
			RespTrunc:  aw.truncated,
		}
		if reqBody != "" {
			rec.ReqBody = reqBody
		}
		if aw.buf.Len() > 0 {
			rec.RespBody = relayAuditTruncateString(aw.buf.Bytes(), aw.truncated)
		}
		line, err := json.Marshal(&rec)
		if err != nil {
			return
		}
		relayAuditEnqueue(line)
	}
}
