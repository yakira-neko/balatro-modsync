// Package dav is a small WebDAV client built only on Go's standard library.
// It implements the subset needed by modsync: recursive PROPFIND, MKCOL, GET,
// conditional PUT, DELETE and Basic authentication.
package dav

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const propfindBody = `<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/><d:getcontentlength/><d:getetag/><d:getlastmodified/></d:prop></d:propfind>`

type Entry struct {
	Path         string
	Collection   bool
	Size         int64
	ETag         string
	LastModified time.Time
}

type HTTPError struct {
	Method string
	URL    string
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	msg := fmt.Sprintf("WebDAV %s %s 返回 HTTP %d %s", e.Method, e.URL, e.Status, http.StatusText(e.Status))
	if e.Body != "" {
		msg += "：" + e.Body
	}
	return msg
}

func StatusCode(err error) int {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status
	}
	return 0
}

func IsNotFound(err error) bool { return StatusCode(err) == http.StatusNotFound }
func IsAuth(err error) bool {
	return StatusCode(err) == http.StatusUnauthorized || StatusCode(err) == http.StatusForbidden
}
func IsPrecondition(err error) bool { return StatusCode(err) == http.StatusPreconditionFailed }

type Client struct {
	base     string
	basePath string
	username string
	password string
	http     *http.Client
	retries  int
	backoff  time.Duration
	mu       sync.Mutex
	dirs     map[string]bool
}

func New(baseURL, username, password string, timeout time.Duration, retries int) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("无效的 WebDAV URL: %q", baseURL)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, errors.New("WebDAV 只支持 http/https")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/"
	u.RawPath = ""
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if retries < 0 {
		retries = 0
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return &Client{
		base:     u.String(),
		basePath: u.Path,
		username: username,
		password: password,
		http:     &http.Client{Timeout: timeout, Transport: transport},
		retries:  retries,
		backoff:  300 * time.Millisecond,
		dirs:     map[string]bool{},
	}, nil
}

func (c *Client) BaseURL() string { return c.base }

func escapeRelative(rel string) string {
	parts := strings.Split(rel, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func (c *Client) objectURL(rel string, collection bool) string {
	rel = strings.Trim(rel, "/")
	out := c.base
	if rel != "" {
		out += escapeRelative(rel)
	}
	if collection && !strings.HasSuffix(out, "/") {
		out += "/"
	}
	return out
}

func retryable(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (c *Client) do(ctx context.Context, method, rel string, collection bool, body []byte, headers map[string]string) ([]byte, http.Header, int, error) {
	target := c.objectURL(rel, collection)
	for attempt := 0; ; attempt++ {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, reader)
		if err != nil {
			return nil, nil, 0, err
		}
		if body != nil {
			req.ContentLength = int64(len(body))
		}
		if c.username != "" {
			req.SetBasicAuth(c.username, c.password)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, 0, ctx.Err()
			}
			if attempt < c.retries {
				if err := sleepContext(ctx, c.backoff<<min(attempt, 4)); err != nil {
					return nil, nil, 0, err
				}
				continue
			}
			return nil, nil, 0, fmt.Errorf("%s %s: %w", method, target, err)
		}
		data, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			if attempt < c.retries && ctx.Err() == nil {
				if err := sleepContext(ctx, c.backoff<<min(attempt, 4)); err != nil {
					return nil, nil, 0, err
				}
				continue
			}
			return nil, nil, resp.StatusCode, fmt.Errorf("%s %s 读取响应: %w", method, target, readErr)
		}
		if retryable(resp.StatusCode) && attempt < c.retries {
			delay := c.backoff << min(attempt, 4)
			if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
				if seconds, err := strconv.Atoi(ra); err == nil && seconds >= 0 && seconds <= 5 {
					delay = time.Duration(seconds) * time.Second
				}
			}
			if err := sleepContext(ctx, delay); err != nil {
				return nil, nil, resp.StatusCode, err
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			excerpt := string(data)
			if len(excerpt) > 400 {
				excerpt = excerpt[:400]
			}
			excerpt = strings.TrimSpace(strings.ReplaceAll(excerpt, "\n", " "))
			return data, resp.Header, resp.StatusCode, &HTTPError{Method: method, URL: target, Status: resp.StatusCode, Body: excerpt}
		}
		return data, resp.Header, resp.StatusCode, nil
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type multistatus struct {
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href     string        `xml:"href"`
	Status   string        `xml:"status"`
	Propstat []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Prop   davProp `xml:"prop"`
	Status string  `xml:"status"`
}

type davCollection struct{}

type davProp struct {
	ResourceType struct {
		Collection *davCollection `xml:"collection"`
	} `xml:"resourcetype"`
	Length       string `xml:"getcontentlength"`
	ETag         string `xml:"getetag"`
	LastModified string `xml:"getlastmodified"`
}

func (c *Client) hrefToRel(href string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return "", fmt.Errorf("WebDAV 返回了无效的 href %q: %w", href, err)
	}
	p := u.Path
	if !strings.HasPrefix(p, c.basePath) {
		return "", fmt.Errorf("WebDAV href %q 不在配置的远端目录 %q 中", href, c.basePath)
	}
	rel := strings.TrimPrefix(p, c.basePath)
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return "", nil
	}
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || strings.Contains(clean, "\\") {
		return "", fmt.Errorf("WebDAV 返回了不安全的相对路径 %q", rel)
	}
	return clean, nil
}

func parseXMLProp(data []byte) (davProp, bool) {
	var ms multistatus
	if err := xml.Unmarshal(data, &ms); err != nil {
		return davProp{}, false
	}
	for i := range ms.Responses {
		for _, ps := range ms.Responses[i].Propstat {
			if ps.Status == "" || strings.Contains(ps.Status, " 200 ") {
				return ps.Prop, true
			}
		}
	}
	return davProp{}, false
}

func propToEntry(href string, prop davProp, rel string) Entry {
	e := Entry{Path: rel, Collection: prop.ResourceType.Collection != nil, ETag: prop.ETag}
	if prop.Length != "" {
		e.Size, _ = strconv.ParseInt(strings.TrimSpace(prop.Length), 10, 64)
	}
	if prop.LastModified != "" {
		e.LastModified, _ = http.ParseTime(strings.TrimSpace(prop.LastModified))
	}
	return e
}

func (c *Client) propfind(ctx context.Context, rel string, depth string, collection bool) ([]Entry, error) {
	headers := map[string]string{"Depth": depth, "Content-Type": "application/xml; charset=utf-8"}
	data, _, status, err := c.do(ctx, "PROPFIND", rel, collection, []byte(propfindBody), headers)
	if err != nil {
		var he *HTTPError
		if status == http.StatusMultiStatus && errors.As(err, &he) {
			// Some servers include non-fatal per-entry errors in a 207. The
			// status code makes do() treat it as an error only if parsing fails.
		} else {
			return nil, err
		}
	}
	if status != http.StatusMultiStatus && status != http.StatusOK {
		return nil, &HTTPError{Method: "PROPFIND", URL: c.objectURL(rel, collection), Status: status}
	}
	var ms multistatus
	if err := xml.Unmarshal(data, &ms); err != nil {
		return nil, fmt.Errorf("解析 PROPFIND XML: %w", err)
	}
	out := make([]Entry, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		var prop davProp
		ok := false
		for _, ps := range r.Propstat {
			if ps.Status == "" || strings.Contains(ps.Status, " 200 ") {
				prop = ps.Prop
				ok = true
				break
			}
		}
		if !ok {
			continue
		}
		entryRel, err := c.hrefToRel(r.Href)
		if err != nil {
			return nil, err
		}
		out = append(out, propToEntry(r.Href, prop, entryRel))
	}
	return out, nil
}

// Test performs a read-only PROPFIND Depth:0 on the configured collection.
func (c *Client) Test(ctx context.Context) (Entry, error) {
	entries, err := c.propfind(ctx, "", "0", true)
	if err != nil {
		return Entry{}, err
	}
	for _, e := range entries {
		if e.Path == "" {
			return e, nil
		}
	}
	return Entry{Path: "", Collection: true}, nil
}

// List recursively enumerates files and directories using Depth:1 requests.
// Depth:infinity is intentionally avoided because many servers disable it.
func (c *Client) List(ctx context.Context) ([]Entry, error) {
	queue := []string{""}
	seenDirs := map[string]bool{"": true}
	byPath := map[string]Entry{}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir := queue[0]
		queue = queue[1:]
		entries, err := c.propfind(ctx, dir, "1", true)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.Path == "" {
				continue
			}
			byPath[e.Path] = e
			if e.Collection && !seenDirs[e.Path] {
				seenDirs[e.Path] = true
				queue = append(queue, e.Path)
			}
		}
	}
	out := make([]Entry, 0, len(byPath))
	for _, e := range byPath {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// EnsureDir creates the configured root and any missing parents. MKCOL 405
// means the collection already exists on common WebDAV servers.
func (c *Client) EnsureDir(ctx context.Context, rel string) error {
	rel = strings.Trim(rel, "/")
	c.mu.Lock()
	defer c.mu.Unlock()
	parts := []string{}
	if rel != "" {
		parts = strings.Split(rel, "/")
	}
	prefix := ""
	if !c.dirs[""] {
		_, _, status, err := c.do(ctx, "MKCOL", "", true, nil, nil)
		if err != nil && status != http.StatusMethodNotAllowed {
			return fmt.Errorf("创建 WebDAV 根目录: %w", err)
		}
		c.dirs[""] = true
	}
	for _, part := range parts {
		if prefix == "" {
			prefix = part
		} else {
			prefix += "/" + part
		}
		if c.dirs[prefix] {
			continue
		}
		_, _, status, err := c.do(ctx, "MKCOL", prefix, true, nil, nil)
		if err != nil && status != http.StatusMethodNotAllowed {
			return fmt.Errorf("创建远端目录 %s: %w", prefix, err)
		}
		c.dirs[prefix] = true
	}
	return nil
}

func (c *Client) GetBytes(ctx context.Context, rel string) ([]byte, Entry, error) {
	data, header, _, err := c.do(ctx, "GET", rel, false, nil, nil)
	if err != nil {
		return nil, Entry{}, err
	}
	return data, Entry{Path: rel, Size: int64(len(data)), ETag: header.Get("ETag"), LastModified: time.Now()}, nil
}

// Put uploads data with a precondition when supplied: If-Match for an existing
// object or If-None-Match:* for a new object. It returns the response ETag.
func (c *Client) Put(ctx context.Context, rel string, data []byte, ifMatch string, createOnly bool) (string, error) {
	parent := path.Dir(rel)
	if parent == "." {
		parent = ""
	}
	if err := c.EnsureDir(ctx, parent); err != nil {
		return "", err
	}
	headers := map[string]string{"Content-Type": "application/octet-stream"}
	if createOnly {
		headers["If-None-Match"] = "*"
	} else if ifMatch != "" {
		headers["If-Match"] = ifMatch
	}
	_, h, _, err := c.do(ctx, "PUT", rel, false, data, headers)
	if err != nil {
		return "", err
	}
	return h.Get("ETag"), nil
}

func (c *Client) Stat(ctx context.Context, rel string) (Entry, error) {
	entries, err := c.propfind(ctx, rel, "0", false)
	if err != nil {
		return Entry{}, err
	}
	for _, e := range entries {
		if e.Path == rel {
			return e, nil
		}
	}
	if len(entries) > 0 {
		return entries[0], nil
	}
	return Entry{}, errors.New("PROPFIND 未返回文件属性")
}

func (c *Client) Delete(ctx context.Context, rel, ifMatch string) error {
	headers := map[string]string{}
	if ifMatch != "" {
		headers["If-Match"] = ifMatch
	}
	_, _, _, err := c.do(ctx, "DELETE", rel, false, nil, headers)
	return err
}
