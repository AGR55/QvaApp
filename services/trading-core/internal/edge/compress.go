package edge

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
)

const minCompressBytes = 512

// CompressJSON comprime respuestas JSON de la API con gzip. Los cuerpos
// pequeños y los archivos estáticos no se tocan. Se difiere el WriteHeader
// hasta decidir, porque Content-Encoding debe estar puesto antes de enviar la
// cabecera.
func CompressJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAPIJSONPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Add("Vary", "Accept-Encoding")
		if !acceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		compressor := &jsonCompressor{writer: w, request: r, status: http.StatusOK}
		defer compressor.Close()
		next.ServeHTTP(compressor, r)
	})
}

func isAPIJSONPath(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/") ||
		strings.HasPrefix(path, "/webhooks/")
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		fields := strings.Split(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(fields[0]), "gzip") {
			continue
		}
		for _, parameter := range fields[1:] {
			if strings.TrimSpace(strings.ToLower(parameter)) == "q=0" {
				return false
			}
		}
		return true
	}
	return false
}

type jsonCompressor struct {
	writer      http.ResponseWriter
	request     *http.Request
	status      int
	wroteHeader bool
	decided     bool
	compress    bool
	buffer      bytes.Buffer
	gzip        *gzip.Writer
}

func (compressor *jsonCompressor) Header() http.Header {
	return compressor.writer.Header()
}

func (compressor *jsonCompressor) WriteHeader(status int) {
	if compressor.wroteHeader {
		return
	}
	compressor.status = status
	compressor.wroteHeader = true
}

func (compressor *jsonCompressor) Write(data []byte) (int, error) {
	if !compressor.wroteHeader {
		compressor.WriteHeader(http.StatusOK)
	}
	if !compressor.decided {
		if compressor.status == http.StatusOK &&
			compressor.buffer.Len()+len(data) < minCompressBytes {
			compressor.buffer.Write(data)
			return len(data), nil
		}
		compressor.decide(compressor.buffer.Len() + len(data))
	}
	if compressor.compress {
		return compressor.gzip.Write(data)
	}
	return compressor.writer.Write(data)
}

func (compressor *jsonCompressor) decide(totalBytes int) {
	header := compressor.writer.Header()
	contentType := strings.ToLower(strings.TrimSpace(header.Get("Content-Type")))
	isJSON := strings.HasPrefix(contentType, "application/json")
	compressor.compress = totalBytes >= minCompressBytes && isJSON &&
		compressor.status >= http.StatusOK && compressor.status < http.StatusMultipleChoices &&
		compressor.status != http.StatusNoContent && compressor.status != http.StatusNotModified &&
		header.Get("Content-Encoding") == ""
	if compressor.compress {
		header.Del("Content-Length")
		header.Set("Content-Encoding", "gzip")
		compressor.writer.WriteHeader(compressor.status)
		writer, err := gzip.NewWriterLevel(compressor.writer, gzip.BestSpeed)
		if err != nil {
			writer = gzip.NewWriter(compressor.writer)
		}
		compressor.gzip = writer
		if compressor.buffer.Len() > 0 {
			_, _ = writer.Write(compressor.buffer.Bytes())
			compressor.buffer.Reset()
		}
	} else {
		compressor.writer.WriteHeader(compressor.status)
		if compressor.buffer.Len() > 0 {
			_, _ = compressor.writer.Write(compressor.buffer.Bytes())
			compressor.buffer.Reset()
		}
	}
	compressor.decided = true
}

func (compressor *jsonCompressor) Close() {
	if !compressor.decided {
		if compressor.buffer.Len() == 0 {
			if compressor.wroteHeader {
				compressor.writer.WriteHeader(compressor.status)
			}
			return
		}
		compressor.decide(compressor.buffer.Len())
	}
	if compressor.gzip != nil {
		_ = compressor.gzip.Close()
	}
}

var _ io.Writer = (*jsonCompressor)(nil)
