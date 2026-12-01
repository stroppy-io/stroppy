// Command s3proxy records object-store request counters for local lakehouse
// tests. It is a transparent reverse proxy; credentials and signatures pass
// through unchanged because the original Host header is preserved.
package main

import (
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type methodStats struct {
	Requests     uint64  `json:"requests"`
	BytesIn      uint64  `json:"bytes_in"`
	BytesOut     uint64  `json:"bytes_out"`
	Errors       uint64  `json:"errors"`
	LatencySumMS float64 `json:"latency_ms_sum"`
}

type counters struct {
	mu      sync.Mutex
	stats   methodStats
	methods map[string]*methodStats
	status  map[string]uint64
}

func newCounters() *counters {
	return &counters{methods: map[string]*methodStats{}, status: map[string]uint64{}}
}

func (c *counters) record(method string, status int, bytesIn, bytesOut uint64, elapsed time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.apply(&c.stats, status, bytesIn, bytesOut, elapsed)
	if c.methods[method] == nil {
		c.methods[method] = &methodStats{}
	}

	c.apply(c.methods[method], status, bytesIn, bytesOut, elapsed)
	c.status[strconv.Itoa(status)]++
}

func (c *counters) apply(target *methodStats, status int, bytesIn, bytesOut uint64, elapsed time.Duration) {
	target.Requests++
	target.BytesIn += bytesIn
	target.BytesOut += bytesOut
	target.LatencySumMS += float64(elapsed) / float64(time.Millisecond)

	if status >= 500 {
		target.Errors++
	}
}

type snapshot struct {
	Requests     uint64                 `json:"requests"`
	BytesIn      uint64                 `json:"bytes_in"`
	BytesOut     uint64                 `json:"bytes_out"`
	Errors       uint64                 `json:"errors"`
	LatencySumMS float64                `json:"latency_ms_sum"`
	Methods      map[string]methodStats `json:"methods,omitempty"`
	StatusCounts map[string]uint64      `json:"status_counts,omitempty"`
}

func (c *counters) fullSnapshot() snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	value := snapshot{
		Requests: c.stats.Requests, BytesIn: c.stats.BytesIn, BytesOut: c.stats.BytesOut,
		Errors: c.stats.Errors, LatencySumMS: c.stats.LatencySumMS,
		Methods:      make(map[string]methodStats, len(c.methods)),
		StatusCounts: make(map[string]uint64, len(c.status)),
	}
	for name, stats := range c.methods {
		value.Methods[name] = *stats
	}

	for status, count := range c.status {
		value.StatusCounts[status] = count
	}

	return value
}

func (c *counters) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.stats = methodStats{}
	c.methods = map[string]*methodStats{}
	c.status = map[string]uint64{}
}

type countingReader struct {
	reader io.ReadCloser
	bytes  atomic.Uint64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	c.bytes.Add(uint64(n))

	return n, err
}

func (c *countingReader) Close() error { return c.reader.Close() }

type countingWriter struct {
	writer http.ResponseWriter
	status int
	bytes  uint64
}

func (c *countingWriter) Header() http.Header { return c.writer.Header() }

func (c *countingWriter) WriteHeader(status int) {
	// Informational responses are forwarded but must not become the recorded
	// final status; store only the first 2xx+ response.
	if status >= http.StatusOK && c.status == 0 {
		c.status = status
	}

	c.writer.WriteHeader(status)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}

	n, err := c.writer.Write(p)
	c.bytes += uint64(n)

	return n, err
}

func (c *countingWriter) Flush() {
	if flusher, ok := c.writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

func newProxy(target *url.URL, counters *counters) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(target)

	// Trino issues many concurrent range reads. The default transport keeps
	// only two idle upstream connections, so high request rates burn through
	// ephemeral ports and start failing with "cannot assign requested address".
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport := base.Clone()
		transport.MaxIdleConns = 1024
		transport.MaxIdleConnsPerHost = 512

		proxy.Transport = transport
	}

	proxy.ErrorHandler = func(writer http.ResponseWriter, _ *http.Request, err error) {
		log.Printf("s3proxy upstream error: %v", err)
		http.Error(writer, "s3proxy upstream error", http.StatusBadGateway)
	}

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		started := time.Now()
		recorder := &countingWriter{writer: writer}
		var body *countingReader

		if request.Body != nil {
			body = &countingReader{reader: request.Body}
			request.Body = body
		}

		proxy.ServeHTTP(recorder, request)

		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}

		var bytesIn uint64
		if body != nil {
			bytesIn = body.bytes.Load()
		}

		counters.record(request.Method, status, bytesIn, recorder.bytes, time.Since(started))
	})
}

func newStatsHandler(counters *counters) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/stats", func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet {
			http.Error(writer, "GET only", http.StatusMethodNotAllowed)

			return
		}

		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(counters.fullSnapshot())
	})
	mux.HandleFunc("/reset", func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost {
			http.Error(writer, "POST only", http.StatusMethodNotAllowed)

			return
		}

		counters.reset()
		writer.WriteHeader(http.StatusNoContent)
	})

	return mux
}

func main() {
	listen := flag.String("listen", ":9000", "S3 proxy listen address")
	admin := flag.String("admin", ":9100", "stats admin listen address")
	target := flag.String("upstream", "", "upstream S3 endpoint, for example http://warehouse:9000")
	flag.Parse()

	if *target == "" {
		log.Fatal("-upstream is required")
	}

	upstream, err := url.Parse(*target)
	if err != nil || (upstream.Scheme != "http" && upstream.Scheme != "https") {
		log.Fatalf("invalid upstream URL %q", *target)
	}

	counters := newCounters()

	go func() {
		log.Printf("s3proxy stats on %s", *admin)
		if err := http.ListenAndServe(*admin, newStatsHandler(counters)); err != nil {
			log.Printf("stats server: %v", err)
		}
	}()

	log.Printf("s3proxy %s -> %s", *listen, upstream)
	if err := http.ListenAndServe(*listen, newProxy(upstream, counters)); err != nil {
		log.Fatal(err)
	}
}
