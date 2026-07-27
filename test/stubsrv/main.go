// Command stubsrv provides the three network endpoints the archiver talks to,
// so the black-box test suite can drive the real binary without touching the
// internet.
//
// It listens on three ephemeral ports and writes them to -env-file as shell
// assignments for the suite to source:
//
//	GH_BASE=http://127.0.0.1:PORT
//	S3_BASE=http://127.0.0.1:PORT
//	PING_BASE=http://127.0.0.1:PORT
//
// GitHub endpoint:
//   - GET /user/starred?page=N  serves <api-dir>/pageN.json (empty.json if absent)
//   - GET /repos/<owner>/<name> returns 404 if the name is listed in
//     <api-dir>/_deleted, else 200
//
// S3 endpoint implements ONLY PutObject (plus GET/HEAD for convenience). Any
// DELETE, or a POST carrying a bulk-delete payload, is logged as
// VIOLATION-DELETE and answered 403 -- this tool must never delete from the
// bucket, and the suite asserts that. Signatures are not verified; this is a
// test fixture, never a real endpoint.
//
// Control files in <api-dir>, checked per request so the suite can change
// behavior between runs without restarting:
//
//	_status    force this HTTP status on the starred-list call
//	_hdrs      extra response header line, e.g. "retry-after: 1"
//	_pingfail  if present, health pings return 500
//	_deleted   newline-separated repos whose existence probe returns 404
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

var (
	apiDir  string
	s3Root  string
	callLog string
	pingLog string
	mu      sync.Mutex
)

func ctl(name string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(apiDir, name))
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

func record(file, format string, args ...any) {
	if file == "" {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, format+"\n", args...)
}

func githubHandler(w http.ResponseWriter, r *http.Request) {
	// --- single repo existence probe: how deletion is detected ---
	if name := strings.TrimPrefix(r.URL.Path, "/repos/"); name != r.URL.Path {
		if list, ok := ctl("_deleted"); ok {
			for _, l := range strings.Split(list, "\n") {
				if strings.TrimSpace(l) == name {
					w.WriteHeader(http.StatusNotFound)
					return
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"full_name":%q}`, name)
		return
	}

	// --- starred list ---
	if extra, ok := ctl("_hdrs"); ok && extra != "" {
		if k, v, found := strings.Cut(extra, ":"); found {
			w.Header().Set(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}
	if forced, ok := ctl("_status"); ok && forced != "" {
		code, err := strconv.Atoi(forced)
		if err == nil {
			w.WriteHeader(code)
			w.Write([]byte(`{"message":"forced by test"}`))
			return
		}
	}

	page := r.URL.Query().Get("page")
	if page == "" {
		page = "1"
	}
	body, err := os.ReadFile(filepath.Join(apiDir, "page"+page+".json"))
	if err != nil {
		body, err = os.ReadFile(filepath.Join(apiDir, "empty.json"))
		if err != nil {
			body = []byte("[]")
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-RateLimit-Remaining", "4999")
	w.Write(body)
}

// Multipart upload state. The archiver uses the SDK transfer manager, which
// splits large bundles into a multipart upload, so the stub must implement the
// three-call dance or large-object uploads go untested.
var (
	mpMu    sync.Mutex
	mpParts = map[string]map[int][]byte{} // uploadId -> partNumber -> bytes
	mpKey   = map[string]string{}         // uploadId -> key
	mpSeq   int
)

func s3Handler(w http.ResponseWriter, r *http.Request) {
	// Path-style addressing: /<bucket>/<key...>
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.SplitN(trimmed, "/", 2)
	key := ""
	if len(parts) == 2 {
		key = parts[1]
	}

	q := r.URL.Query()

	switch {
	case r.Method == http.MethodDelete,
		r.Method == http.MethodPost && q.Has("delete"):
		// Must never happen. Recorded so the suite fails loudly on it.
		record(callLog, "VIOLATION-DELETE %s", key)
		w.WriteHeader(http.StatusForbidden)

	// --- multipart: initiate ---
	case r.Method == http.MethodPost && q.Has("uploads"):
		mpMu.Lock()
		mpSeq++
		id := fmt.Sprintf("upload-%d", mpSeq)
		mpParts[id] = map[int][]byte{}
		mpKey[id] = key
		mpMu.Unlock()
		record(callLog, "mpu-init %s", key)
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>`+
			`<InitiateMultipartUploadResult><Bucket>b</Bucket><Key>%s</Key>`+
			`<UploadId>%s</UploadId></InitiateMultipartUploadResult>`, key, id)

	// --- multipart: one part ---
	case r.Method == http.MethodPut && q.Has("uploadId") && q.Has("partNumber"):
		id := q.Get("uploadId")
		n, _ := strconv.Atoi(q.Get("partNumber"))
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		mpMu.Lock()
		if mpParts[id] == nil {
			mpMu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mpParts[id][n] = body
		mpMu.Unlock()
		record(callLog, "mpu-part %s #%d %d bytes", key, n, len(body))
		w.Header().Set("ETag", fmt.Sprintf(`"part-%d"`, n))
		w.WriteHeader(http.StatusOK)

	// --- multipart: complete (assemble parts in order) ---
	case r.Method == http.MethodPost && q.Has("uploadId"):
		id := q.Get("uploadId")
		mpMu.Lock()
		parts := mpParts[id]
		delete(mpParts, id)
		delete(mpKey, id)
		mpMu.Unlock()
		if parts == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		nums := make([]int, 0, len(parts))
		for n := range parts {
			nums = append(nums, n)
		}
		sort.Ints(nums)
		dst := filepath.Join(s3Root, filepath.FromSlash(key))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		f, err := os.Create(dst)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		total := 0
		for _, n := range nums {
			f.Write(parts[n])
			total += len(parts[n])
		}
		f.Close()
		record(callLog, "put %s (multipart, %d parts, %d bytes)", key, len(nums), total)
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>`+
			`<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>%s</Key>`+
			`<ETag>"done"</ETag></CompleteMultipartUploadResult>`, key)

	case r.Method == http.MethodPut:
		if key == "" {
			w.WriteHeader(http.StatusOK)
			return
		}
		dst := filepath.Join(s3Root, filepath.FromSlash(key))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		f, err := os.Create(dst)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer f.Close()
		if _, err := io.Copy(f, r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		record(callLog, "put %s", key)
		w.Header().Set("ETag", `"stub"`)
		w.WriteHeader(http.StatusOK)

	case r.Method == http.MethodGet, r.Method == http.MethodHead:
		b, err := os.ReadFile(filepath.Join(s3Root, filepath.FromSlash(key)))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write(b)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func pingHandler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	record(pingLog, "PING %s body=[%s]", r.URL.Path, string(body))
	if _, fail := ctl("_pingfail"); fail {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

var (
	listenHost    = "127.0.0.1"
	advertiseHost = ""
)

// serve binds an ephemeral port and returns the URL clients should use.
//
// The advertised host is tracked separately from the bind address on purpose:
// binding "0.0.0.0" makes Addr() report "[::]", which is not a usable host in a
// URL. Callers that bind a wildcard must say what address to advertise.
func serve(h http.HandlerFunc) (net.Listener, string) {
	ln, err := net.Listen("tcp", net.JoinHostPort(listenHost, "0"))
	if err != nil {
		log.Fatal(err)
	}
	go http.Serve(ln, h)

	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		log.Fatal(err)
	}
	host := advertiseHost
	if host == "" {
		host = listenHost
		if host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
	}
	return ln, "http://" + net.JoinHostPort(host, port)
}

func main() {
	envFile := flag.String("env-file", "", "write GH_BASE/S3_BASE/PING_BASE here")
	flag.StringVar(&apiDir, "api-dir", "", "directory holding pageN.json and control files")
	flag.StringVar(&s3Root, "s3-root", "", "directory acting as the bucket")
	flag.StringVar(&callLog, "s3-log", "", "append one line per S3 request")
	flag.StringVar(&pingLog, "ping-log", "", "append one line per health ping")
	// Loopback by default; containers need 0.0.0.0 to reach it across the
	// docker bridge.
	flag.StringVar(&listenHost, "listen", "127.0.0.1", "interface to bind")
	flag.StringVar(&advertiseHost, "advertise", "",
		"host to put in the emitted URLs (defaults to the bind address)")
	flag.Parse()

	if apiDir == "" || s3Root == "" || *envFile == "" {
		log.Fatal("-api-dir, -s3-root and -env-file are required")
	}
	if err := os.MkdirAll(s3Root, 0o755); err != nil {
		log.Fatal(err)
	}

	_, gh := serve(githubHandler)
	_, s3 := serve(s3Handler)
	_, ping := serve(pingHandler)

	out := fmt.Sprintf("GH_BASE=%s\nS3_BASE=%s\nPING_BASE=%s\n", gh, s3, ping)
	if err := os.WriteFile(*envFile, []byte(out), 0o644); err != nil {
		log.Fatal(err)
	}
	select {} // serve until killed
}
