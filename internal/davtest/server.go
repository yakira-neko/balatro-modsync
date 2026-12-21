// Package davtest provides a concurrency-safe in-memory WebDAV server for
// tests. It is intentionally small and is not part of the modsync executable.
package davtest

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

type object struct {
	data    []byte
	etag    string
	modTime time.Time
}

type Server struct {
	mu       sync.Mutex
	files    map[string]object
	dirs     map[string]bool
	username string
	password string
}

func New() *Server {
	return &Server{files: map[string]object{}, dirs: map[string]bool{"/": true}}
}

func (s *Server) RequireBasicAuth(username, password string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.username, s.password = username, password
}

func etagFor(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func cleanURLPath(p string) string {
	if p == "" {
		return "/"
	}
	c := path.Clean(p)
	if !strings.HasPrefix(c, "/") {
		c = "/" + c
	}
	return c
}

func (s *Server) authorized(r *http.Request) bool {
	if s.username == "" {
		return true
	}
	u, p, ok := r.BasicAuth()
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(u), []byte(s.username)) == 1 &&
		subtle.ConstantTimeCompare([]byte(p), []byte(s.password)) == 1
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="davtest"`)
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	p := cleanURLPath(r.URL.Path)
	switch r.Method {
	case "OPTIONS":
		w.Header().Set("DAV", "1")
		w.Header().Set("Allow", "OPTIONS, PROPFIND, MKCOL, GET, PUT, DELETE")
		w.WriteHeader(http.StatusOK)
	case "PROPFIND":
		s.propfind(w, r, p)
	case "MKCOL":
		s.mkcol(w, p)
	case "GET":
		s.get(w, p)
	case "PUT":
		s.put(w, r, p)
	case "DELETE":
		s.delete(w, r, p)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) propfind(w http.ResponseWriter, r *http.Request, p string) {
	_, isFile := s.files[p]
	if !isFile && !s.dirs[p] {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	depth := r.Header.Get("Depth")
	if depth == "" {
		depth = "1"
	}
	paths := []string{p}
	isDir := s.dirs[p]
	if isDir && depth != "0" {
		children := []string{}
		for d := range s.dirs {
			if d != p && path.Dir(d) == p {
				children = append(children, d)
			}
		}
		for f := range s.files {
			if path.Dir(f) == p {
				children = append(children, f)
			}
		}
		sort.Strings(children)
		paths = append(paths, children...)
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>`+"\n<D:multistatus xmlns:D=\"DAV:\">\n")
	for _, item := range paths {
		if dir, ok := s.dirs[item]; ok && dir {
			href := escapedPath(item)
			if item != "/" && !strings.HasSuffix(href, "/") {
				href += "/"
			}
			fmt.Fprintf(w, `<D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`+"\n", xmlEscape(href))
			continue
		}
		o := s.files[item]
		href := escapedPath(item)
		fmt.Fprintf(w, `<D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype/><D:getcontentlength>%d</D:getcontentlength><D:getetag>%s</D:getetag><D:getlastmodified>%s</D:getlastmodified></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`+"\n",
			xmlEscape(href), len(o.data), xmlEscape(o.etag), o.modTime.UTC().Format(http.TimeFormat))
	}
	io.WriteString(w, "</D:multistatus>\n")
}

func escapedPath(p string) string {
	return (&url.URL{Path: p}).EscapedPath()
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (s *Server) mkcol(w http.ResponseWriter, p string) {
	if s.dirs[p] {
		http.Error(w, "already exists", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.files[p]; ok {
		http.Error(w, "file exists", http.StatusMethodNotAllowed)
		return
	}
	parent := path.Dir(p)
	if !s.dirs[parent] {
		http.Error(w, "parent missing", http.StatusConflict)
		return
	}
	s.dirs[p] = true
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) get(w http.ResponseWriter, p string) {
	o, ok := s.files[p]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("ETag", o.etag)
	w.Header().Set("Last-Modified", o.modTime.UTC().Format(http.TimeFormat))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	w.Write(o.data)
}

func (s *Server) put(w http.ResponseWriter, r *http.Request, p string) {
	parent := path.Dir(p)
	if !s.dirs[parent] {
		http.Error(w, "parent missing", http.StatusConflict)
		return
	}
	if s.dirs[p] {
		http.Error(w, "cannot overwrite collection", http.StatusMethodNotAllowed)
		return
	}
	old, exists := s.files[p]
	if r.Header.Get("If-None-Match") == "*" && exists {
		http.Error(w, "precondition failed", http.StatusPreconditionFailed)
		return
	}
	if ifMatch := r.Header.Get("If-Match"); ifMatch != "" && (!exists || ifMatch != old.etag) {
		http.Error(w, "precondition failed", http.StatusPreconditionFailed)
		return
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	now := time.Now().UTC().Truncate(time.Second)
	o := object{data: append([]byte(nil), data...), etag: etagFor(data), modTime: now}
	s.files[p] = o
	w.Header().Set("ETag", o.etag)
	if exists {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request, p string) {
	o, ok := s.files[p]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if ifMatch := r.Header.Get("If-Match"); ifMatch != "" && ifMatch != o.etag {
		http.Error(w, "precondition failed", http.StatusPreconditionFailed)
		return
	}
	delete(s.files, p)
	w.WriteHeader(http.StatusNoContent)
}

// PutAt bypasses HTTP to arrange a remote fixture. It is for tests only.
func (s *Server) PutAt(p string, data []byte, modTime time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	p = cleanURLPath(p)
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	cur := "/"
	for _, part := range parts[:len(parts)-1] {
		if part == "" {
			continue
		}
		if cur != "/" {
			cur += "/"
		}
		cur += part
		s.dirs[cur] = true
	}
	etag := etagFor(data)
	s.files[p] = object{data: append([]byte(nil), data...), etag: etag, modTime: modTime.UTC().Truncate(time.Second)}
	return etag
}

func (s *Server) DeleteAt(p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.files, cleanURLPath(p))
}

func (s *Server) Content(p string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.files[cleanURLPath(p)]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), o.data...), true
}

func (s *Server) FilePaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.files))
	for p := range s.files {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
