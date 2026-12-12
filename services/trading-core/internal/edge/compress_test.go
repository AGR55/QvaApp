package edge

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func compressedHandler(body string, contentType string, status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
}

func decompress(t *testing.T, body []byte) string {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	defer reader.Close()
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("leer gzip: %v", err)
	}
	return string(decoded)
}

func TestCompressJSONLargeResponse(t *testing.T) {
	body := strings.Repeat(`{"market":"CLASICA","rate":1.05}`, 400)
	handler := CompressJSON(compressedHandler(body, "application/json; charset=utf-8", http.StatusOK))
	request := httptest.NewRequest(http.MethodGet, "/api/dashboard", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	if got := recorder.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q", got)
	}
	if got := recorder.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
		t.Fatalf("Vary = %q", got)
	}
	if got := recorder.Header().Get("Content-Length"); got != "" {
		t.Fatalf("Content-Length no debe sobrevivir: %q", got)
	}
	if decoded := decompress(t, recorder.Body.Bytes()); decoded != body {
		t.Fatalf("cuerpo descomprimido distinto: %d vs %d", len(decoded), len(body))
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
}

func TestCompressJSONSkipsSmallAndNonJSON(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		contentType string
	}{
		{"json pequeño", `{"ok":true}`, "application/json"},
		{"texto grande", strings.Repeat("x", 4096), "text/plain; charset=utf-8"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			handler := CompressJSON(compressedHandler(testCase.body, testCase.contentType, http.StatusOK))
			request := httptest.NewRequest(http.MethodGet, "/api/dashboard", nil)
			request.Header.Set("Accept-Encoding", "gzip")
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if got := recorder.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("no debía comprimir: %q", got)
			}
			if recorder.Body.String() != testCase.body {
				t.Fatalf("cuerpo alterado")
			}
		})
	}
}

func TestCompressJSONRespectsClientAndStatus(t *testing.T) {
	body := strings.Repeat("{}", 4096)
	for _, testCase := range []struct {
		name     string
		path     string
		encoding string
		status   int
	}{
		{"sin accept-encoding", "/api/dashboard", "", http.StatusOK},
		{"gzip q=0", "/api/dashboard", "gzip;q=0", http.StatusOK},
		{"ruta no api", "/dashboard/app.js", "gzip", http.StatusOK},
		{"sin contenido", "/api/dashboard", "gzip", http.StatusNoContent},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			handler := CompressJSON(compressedHandler(body, "application/json", testCase.status))
			request := httptest.NewRequest(http.MethodGet, testCase.path, nil)
			if testCase.encoding != "" {
				request.Header.Set("Accept-Encoding", testCase.encoding)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if got := recorder.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("no debía comprimir: %q", got)
			}
			if recorder.Code != testCase.status {
				t.Fatalf("status = %d, quiero %d", recorder.Code, testCase.status)
			}
		})
	}
}

func TestCompressJSONHandlesChunkedWrites(t *testing.T) {
	body := strings.Repeat("a", 300) + strings.Repeat("b", 300)
	handler := CompressJSON(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.Repeat("a", 300)))
		_, _ = w.Write([]byte(strings.Repeat("b", 300)))
	}))
	request := httptest.NewRequest(http.MethodGet, "/api/dashboard", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if got := recorder.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q", got)
	}
	if decoded := decompress(t, recorder.Body.Bytes()); decoded != body {
		t.Fatalf("cuerpo chunked distinto")
	}
}
