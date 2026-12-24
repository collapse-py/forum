package httpapi

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func gzipTestHandler(body string, contentType string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		_, _ = io.WriteString(w, body)
	})
}

func TestGzipCompressesLargeJSON(t *testing.T) {
	body := `{"items":"` + strings.Repeat("abcdef", 400) + `"}`
	h := gzipMiddleware(gzipTestHandler(body, "application/json; charset=utf-8"))

	req := httptest.NewRequest(http.MethodGet, "/api/forum/posts", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary = %q, want Accept-Encoding", rec.Header().Get("Vary"))
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer zr.Close()
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	if string(got) != body {
		t.Fatalf("decompressed body mismatch: got %d bytes, want %d", len(got), len(body))
	}
}

func TestGzipSkipsSmallResponses(t *testing.T) {
	body := `{"error":"not found"}`
	h := gzipMiddleware(gzipTestHandler(body, "application/json"))

	req := httptest.NewRequest(http.MethodGet, "/api/forum/posts/1", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want empty", got)
	}
	if rec.Body.String() != body {
		t.Fatalf("body = %q, want %q", rec.Body.String(), body)
	}
}

func TestGzipSkipsIncompressibleContentType(t *testing.T) {
	body := strings.Repeat("binary-data", 200)
	h := gzipMiddleware(gzipTestHandler(body, "application/octet-stream"))

	req := httptest.NewRequest(http.MethodGet, "/api/forum/images/1", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want empty", got)
	}
	if rec.Body.String() != body {
		t.Fatalf("body mismatch: got %d bytes, want %d", rec.Body.Len(), len(body))
	}
}

func TestGzipRespectsZeroQualityAndUpgrade(t *testing.T) {
	body := strings.Repeat("abcdef", 400)
	h := gzipMiddleware(gzipTestHandler(body, "text/plain"))

	cases := []struct {
		name   string
		header string
	}{
		{name: "q=0", header: "gzip;q=0"},
		{name: "no header", header: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.header != "" {
				req.Header.Set("Accept-Encoding", tc.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("Content-Encoding = %q, want empty", got)
			}
		})
	}

	req := httptest.NewRequest(http.MethodGet, "/ws", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Upgrade", "websocket")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Upgrade response Content-Encoding = %q, want empty", got)
	}
}

func TestGzipKeepsExistingContentEncoding(t *testing.T) {
	body := strings.Repeat("abcdef", 400)
	h := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "br")
		_, _ = io.WriteString(w, body)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get("Content-Encoding"); got != "br" {
		t.Fatalf("Content-Encoding = %q, want br", got)
	}
	if rec.Body.String() != body {
		t.Fatalf("body mismatch")
	}
}
