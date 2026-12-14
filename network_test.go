package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSystemProxySelection(t *testing.T) {
	target, _ := url.Parse("https://catbox.moe/user/api.php")
	cases := []struct {
		config  systemProxy
		want    string
		applies bool
	}{
		{systemProxy{enabled: true, server: "127.0.0.1:7890"}, "http://127.0.0.1:7890", true},
		{systemProxy{enabled: true, server: "http=localhost:8080;https=localhost:7890"}, "http://localhost:7890", true},
		{systemProxy{enabled: true, server: "127.0.0.1:7890", bypass: "*.moe;<local>"}, "", true},
		{systemProxy{enabled: false, server: "127.0.0.1:7890"}, "", false},
		{systemProxy{enabled: true, server: "http=localhost:8080"}, "", true},
	}
	for _, c := range cases {
		p, applies, e := systemProxyFor(c.config, target)
		actual := ""
		if p != nil {
			actual = p.String()
		}
		if e != nil || applies != c.applies || actual != c.want {
			t.Fatal(actual, applies, e, c)
		}
	}
}
func TestNetworkValidation(t *testing.T) {
	for _, raw := range []string{"", "ftp://host:80", "http://user:password@host:80", "http://host", "http://host:80/path", "http://host:80?x=y"} {
		if _, e := checkedProxy(raw); e == nil {
			t.Fatal("accepted invalid proxy", raw)
		}
	}
	c, _, e := networkClient(NetworkOptions{Mode: "env", Compatibility: true}, endpoint)
	if e != nil {
		t.Fatal(e)
	}
	tr := c.Transport.(*http.Transport)
	if tr.ForceAttemptHTTP2 || !tr.DisableKeepAlives || tr.TLSNextProto == nil {
		t.Fatal("compatibility mode not enabled")
	}
}
func TestManualProxyRouting(t *testing.T) {
	var n atomic.Int32
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if r.URL.Host != "example.test" {
			t.Error("wrong target", r.URL)
		}
		w.Write([]byte("ok"))
	}))
	defer p.Close()
	c, _, e := networkClient(NetworkOptions{Mode: "manual", Proxy: p.URL, Compatibility: true}, "http://example.test")
	if e != nil {
		t.Fatal(e)
	}
	defer c.CloseIdleConnections()
	r, e := c.Get("http://example.test/check")
	if e != nil {
		t.Fatal(e)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	if string(b) != "ok" || n.Load() != 1 {
		t.Fatal(string(b), n.Load())
	}
}
func TestOriginalFilenameMimeAndEmptyDiagnostics(t *testing.T) {
	name := "\u5403\u996d (6).png"
	path := filepath.Join(t.TempDir(), name)
	payload := []byte("image-data")
	if e := os.WriteFile(path, payload, 0600); e != nil {
		t.Fatal(e)
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength <= int64(len(payload)) || r.FormValue("reqtype") != "fileupload" || r.FormValue("userhash") != "test-secret" {
			t.Error("bad request")
		}
		f, h, e := r.FormFile("fileToUpload")
		if e != nil {
			t.Error(e)
			return
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		if h.Filename != name || h.Header.Get("Content-Type") != "image/png" || string(b) != string(payload) {
			t.Errorf("invalid multipart: %q %q %q", h.Filename, h.Header.Get("Content-Type"), b)
		}
		w.WriteHeader(200)
	}))
	defer s.Close()
	_, _, err := uploadOnce(s.Client(), s.URL, path, "test-secret")
	if err == nil {
		t.Fatal("accepted empty result")
	}
	for _, v := range []string{"HTTP 200", "HTTP/1.1", "\u54cd\u5e94 0 \u5b57\u8282", "\u53d1\u9001\u5b8c\u6210=true"} {
		if !strings.Contains(err.Error(), v) {
			t.Fatalf("missing %q: %s", v, err)
		}
	}
	if strings.Contains(err.Error(), "test-secret") {
		t.Fatal("secret leak")
	}
}
