/*
HTTP 回應壓縮（backend/forum/httpapi/gzip.go）。

只在用戶端送 Accept-Encoding: gzip、且回應是可壓縮的 JSON／HTML／CSS／JS
且超過門檻（1 KB）時才壓縮。壓縮器以 sync.Pool 重用：compress/gzip 的
Writer 內部狀態約數百 KB，若每個請求都新建，在 1000 QPS 下會把 CPU 與 GC
都花在配置上。

刻意放在 API 加密中介層之外：加密後的 body 是隨機密文（Content-Type 為
application/octet-stream），不會被壓縮；明文回應（HTML、靜態資產、未加密
API）才會走這裡。
*/
package httpapi

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
)

const gzipMinBytes = 1024

var gzipWriterPool = sync.Pool{
	New: func() interface{} { return gzip.NewWriter(io.Discard) },
}

func gzipAcceptable(r *http.Request) bool {
	if r.Header.Get("Upgrade") != "" {
		return false
	}
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		encoding := part
		q := ""
		if idx := strings.IndexByte(part, ';'); idx >= 0 {
			encoding = strings.TrimSpace(part[:idx])
			params := strings.TrimSpace(part[idx+1:])
			for _, param := range strings.Split(params, ";") {
				param = strings.TrimSpace(param)
				if strings.HasPrefix(strings.ToLower(param), "q=") {
					q = strings.TrimSpace(param[2:])
				}
			}
		}
		if !strings.EqualFold(encoding, "gzip") && !strings.EqualFold(encoding, "x-gzip") {
			continue
		}
		if q == "0" || q == "0.0" || q == "0.00" || q == "0.000" {
			return false
		}
		return true
	}
	return false
}

func gzipCompressibleContentType(contentType string) bool {
	base := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch base {
	case "application/json", "text/html", "text/css", "text/plain",
		"application/javascript", "text/javascript", "image/svg+xml":
		return true
	default:
		return false
	}
}

type gzipResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	decided     bool
	compress    bool
	buf         bytes.Buffer
	gz          *gzip.Writer
}

func (w *gzipResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
}

func (w *gzipResponseWriter) decide(force bool) {
	if w.decided {
		return
	}
	if !force && w.buf.Len() < gzipMinBytes {
		return
	}
	w.decided = true
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	h := w.Header()
	if w.buf.Len() >= gzipMinBytes &&
		status >= 200 && status < 300 && status != http.StatusNoContent &&
		status != http.StatusNotModified && status != http.StatusSwitchingProtocols &&
		h.Get("Content-Encoding") == "" &&
		gzipCompressibleContentType(h.Get("Content-Type")) {
		w.compress = true
		h.Set("Content-Encoding", "gzip")
		h.Del("Content-Length")
		if vary := h.Get("Vary"); vary == "" {
			h.Set("Vary", "Accept-Encoding")
		} else if !strings.Contains(vary, "Accept-Encoding") {
			h.Set("Vary", vary+", Accept-Encoding")
		}
	}
	w.ResponseWriter.WriteHeader(status)
	if w.compress {
		w.gz = gzipWriterPool.Get().(*gzip.Writer)
		w.gz.Reset(w.ResponseWriter)
		if w.buf.Len() > 0 {
			_, _ = w.gz.Write(w.buf.Bytes())
			w.buf.Reset()
		}
		return
	}
	if w.buf.Len() > 0 {
		_, _ = w.ResponseWriter.Write(w.buf.Bytes())
		w.buf.Reset()
	}
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.decided {
		if w.compress {
			return w.gz.Write(p)
		}
		return w.ResponseWriter.Write(p)
	}
	// 先累積到門檻再決定；小回應（多數錯誤 JSON）直接明文送出，避免白白
	// 付出 gzip 的固定成本。
	if w.buf.Len()+len(p) < gzipMinBytes {
		return w.buf.Write(p)
	}
	w.buf.Write(p)
	w.decide(true)
	return len(p), nil
}

func (w *gzipResponseWriter) Flush() {
	w.decide(true)
	if w.gz != nil {
		_ = w.gz.Flush()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *gzipResponseWriter) Close() {
	if !w.decided {
		w.decide(true)
	}
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		gzipWriterPool.Put(w.gz)
		w.gz = nil
	}
}

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !gzipAcceptable(r) {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{ResponseWriter: w}
		defer gw.Close()
		next.ServeHTTP(gw, r)
	})
}
