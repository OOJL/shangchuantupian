package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testCurl(t *testing.T) *curlEngine {
	t.Helper()
	exe, e := systemCurl()
	if e != nil {
		t.Skip("system curl unavailable")
	}
	return &curlEngine{executable: exe, networkArgs: []string{"--proxy", "", "--noproxy", "*", "--http1.1"}}
}

func TestCurlMultipartAndSecret(t *testing.T) {
	c := testCurl(t)
	name := "\u5403\u996d (6),x;test.png"
	p := filepath.Join(t.TempDir(), name)
	payload := []byte("synthetic-image-data")
	if e := os.WriteFile(p, payload, 0600); e != nil {
		t.Fatal(e)
	}
	hash := `abc"\xyz@literal`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e := r.ParseMultipartForm(2 << 20); e != nil {
			t.Error(e)
			w.WriteHeader(400)
			return
		}
		if r.FormValue("reqtype") != "fileupload" || r.FormValue("userhash") != hash {
			t.Error("form fields mismatch")
			w.WriteHeader(400)
			return
		}
		f, h, e := r.FormFile("fileToUpload")
		if e != nil {
			t.Error(e)
			w.WriteHeader(400)
			return
		}
		defer f.Close()
		b, e := io.ReadAll(f)
		if e != nil || string(b) != string(payload) || h.Filename != name || h.Header.Get("Content-Type") != "image/png" {
			t.Errorf("multipart mismatch: %q %q %q %v", h.Filename, h.Header.Get("Content-Type"), b, e)
		}
		fmt.Fprint(w, "https://files.catbox.moe/abc123.png\n")
	}))
	defer s.Close()
	u, d, e := c.upload(s.URL, p, hash)
	if e != nil || d != 0 || u != "https://files.catbox.moe/abc123.png" {
		t.Fatal(u, d, e)
	}
}

func TestCurlEmptyResponseAnd429(t *testing.T) {
	c := testCurl(t)
	p := filepath.Join(t.TempDir(), "sample.png")
	if e := os.WriteFile(p, []byte("sample"), 0600); e != nil {
		t.Fatal(e)
	}
	for _, status := range []int{200, 429, 503, 403} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			if status == 429 || status == 503 {
				w.Header().Set("Retry-After", "17")
			}
			w.WriteHeader(status)
		}))
		u, d, e := c.upload(s.URL, p, "secret-test-hash")
		s.Close()
		var issue *uploadIssue
		if u != "" || !errors.As(e, &issue) {
			t.Fatal(status, u, d, e)
		}
		if !strings.Contains(issue.message, fmt.Sprintf("HTTP %d", status)) || !strings.Contains(issue.message, "响应 0 字节") || strings.Contains(issue.message, "secret-test-hash") {
			t.Fatal(issue)
		}
		switch status {
		case 200:
			if !issue.uncertain || !issue.stop || d != 0 {
				t.Fatal(issue, d)
			}
		case 429:
			if issue.uncertain || issue.stop || !issue.transient || d != 17*time.Second {
				t.Fatal(issue, d)
			}
		case 503:
			if !issue.stop || !issue.uncertain || issue.retryAfter != 17*time.Second {
				t.Fatal(issue)
			}
		case 403:
			if !issue.stop || issue.uncertain {
				t.Fatal(issue)
			}
		}
	}
}

func TestCurlStopsOnFirstAmbiguousProbe(t *testing.T) {
	testCurl(t)
	a, _ := fixtureN(t, 5)
	var n atomic.Int32
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(200)
	})
	e := a.startConfigured("hash", 3, nil, 0, false, nil, &NetworkOptions{Mode: "direct", Engine: "curl"})
	if e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if n.Load() != 1 {
		t.Fatal("more than one request issued", n.Load())
	}
	var uncertain, pending int
	for _, it := range a.p.Items {
		switch it.Status {
		case "uncertain":
			uncertain++
		case "pending":
			pending++
		}
	}
	if uncertain != 1 || pending != 4 {
		t.Fatal(uncertain, pending)
	}
	if a.gate.remaining() != 0 {
		t.Fatal("ambiguous response added local cooldown")
	}
}

func TestCurlProbeThenResumeAndExport(t *testing.T) {
	testCurl(t)
	a, root := fixtureN(t, 4)
	var n atomic.Int32
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		fmt.Fprintf(w, "https://files.catbox.moe/test%d.png", n.Add(1))
	})
	if e := a.startConfigured("hash", 3, nil, 0, false, nil, &NetworkOptions{Mode: "direct", Engine: "curl"}); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if n.Load() != 4 {
		t.Fatal(n.Load())
	}
	for _, it := range a.p.Items {
		if it.Status != "done" {
			t.Fatal(it)
		}
	}
	b, e := os.ReadFile(filepath.Join(root, "_catbox_exports", "category_names.txt"))
	if e != nil || len(strings.Fields(string(b))) != 2 {
		t.Fatal(string(b), e)
	}
}

func TestCurlHeadersAndInjection(t *testing.T) {
	raw := "HTTP/1.1 100 Continue\r\n\r\nHTTP/2 429\r\nRetry-After: 33\r\n\r\n" + curlMarker + "429 8 0 0.010000 2\n"
	r, e := parseCurlOutput([]byte(raw))
	if e != nil || r.status != 429 || r.header.Get("Retry-After") != "33" || r.body != "" {
		t.Fatal(r, e)
	}
	for _, bad := range []string{"x\nurl = https://example.com", "x\x00y", "x\rfoo", ""} {
		if _, e := curlHashConfig(bad); e == nil {
			t.Fatal("invalid hash accepted")
		}
	}
	if _, _, e := curlNetworkArgs(NetworkOptions{Mode: "manual", Proxy: "http://user:pass@localhost:80"}, endpoint); e == nil {
		t.Fatal("invalid proxy accepted")
	}
}

func TestCurlExplicitProxy(t *testing.T) {
	c := testCurl(t)
	p := filepath.Join(t.TempDir(), "image.png")
	if e := os.WriteFile(p, []byte("sample"), 0600); e != nil {
		t.Fatal(e)
	}
	var n atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if r.URL.Host != "example.invalid" {
			t.Error("unexpected target", r.URL.Host)
		}
		io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, "https://files.catbox.moe/abc123.png")
	}))
	defer proxy.Close()
	args, _, e := curlNetworkArgs(NetworkOptions{Mode: "manual", Proxy: proxy.URL}, "http://example.invalid/upload")
	if e != nil {
		t.Fatal(e)
	}
	c.networkArgs = args
	u, _, e := c.upload("http://example.invalid/upload", p, "hash")
	if e != nil || u == "" || n.Load() != 1 {
		t.Fatal(u, e, n.Load())
	}
}
