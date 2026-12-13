package main

import (
	"encoding/json"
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

func fixture(t *testing.T) (*App, string) {
	t.Helper()
	root := t.TempDir()
	for _, cat := range []string{"平时", "娇羞"} {
		if e := os.Mkdir(filepath.Join(root, cat), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(filepath.Join(root, cat, "same.png"), []byte("image-data"), 0600); e != nil {
			t.Fatal(e)
		}
	}
	a := newApp(t.TempDir())
	if e := a.scan(root); e != nil {
		t.Fatal(e)
	}
	return a, root
}
func waitDone(t *testing.T, a *App) {
	t.Helper()
	for i := 0; i < 300; i++ {
		a.mu.Lock()
		busy := a.running
		a.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("upload not finished")
}
func TestAccountUploadResumeExports(t *testing.T) {
	a, root := fixture(t)
	if len(a.p.Items) != 2 || a.p.Items[0].Category == a.p.Items[1].Category {
		t.Fatal("category scan failed")
	}
	if e := a.start("", 2, nil); e == nil {
		t.Fatal("anonymous accepted")
	}
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e := r.ParseMultipartForm(2 << 20); e != nil {
			t.Error(e)
			w.WriteHeader(400)
			return
		}
		if r.FormValue("reqtype") != "fileupload" || r.FormValue("userhash") != "secret-hash" {
			t.Error("wrong fields")
		}
		f, _, e := r.FormFile("fileToUpload")
		if e != nil {
			t.Error(e)
			w.WriteHeader(400)
			return
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		if string(b) != "image-data" {
			t.Error("wrong file")
		}
		fmt.Fprintf(w, "https://files.catbox.moe/abc%d.png", count.Add(1))
	}))
	defer server.Close()
	a.api = server.URL
	a.client = server.Client()
	if e := a.start("secret-hash", 2, nil); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if count.Load() != 2 {
		t.Fatal("wrong upload count")
	}
	for _, it := range a.p.Items {
		if it.Status != "done" || !linkRE.MatchString(it.URL) {
			t.Fatal(it)
		}
	}
	for _, name := range []string{"mapping.csv", "mapping.json", "mapping.txt", "links.txt", "ids.txt", "category_links.txt", "category_ids.txt", "grouped_links.txt", "sillytavern_macros.txt", "categories.json", "illustration_mapping.json"} {
		b, e := os.ReadFile(filepath.Join(root, "_catbox_exports", name))
		if e != nil || len(b) == 0 || strings.Contains(string(b), "secret-hash") {
			t.Fatalf("bad export %s: %v", name, e)
		}
	}
	b, _ := os.ReadFile(a.statePath(root))
	if strings.Contains(string(b), "secret-hash") {
		t.Fatal("secret stored")
	}
	b, _ = os.ReadFile(filepath.Join(root, "_catbox_exports", "sillytavern_macros.txt"))
	if !strings.Contains(string(b), "平时:{{平时abc") || !strings.Contains(string(b), "娇羞:{{娇羞abc") {
		t.Fatal(string(b))
	}
	a2 := newApp(a.data)
	if e := a2.scan(root); e != nil {
		t.Fatal(e)
	}
	for _, it := range a2.p.Items {
		if it.Status != "done" {
			t.Fatal("resume failed")
		}
	}
	if e := a2.start("different", 1, nil); e == nil {
		t.Fatal("different account accepted")
	}
	if e := a2.start("secret-hash", 1, nil); e == nil {
		t.Fatal("successful uploads not skipped")
	}
	if e := a2.setCategory([]string{a2.p.Items[0].Path}, "新分类"); e != nil {
		t.Fatal(e)
	}
	if e := a2.exportLocked(); e != nil {
		t.Fatal(e)
	}
	if a2.p.Items[0].Category != "新分类" {
		t.Fatal("category change failed")
	}
}
func Test429ThenSuccess(t *testing.T) {
	a, root := fixture(t)
	p := filepath.Join(root, filepath.FromSlash(a.p.Items[0].Path))
	var n atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			return
		}
		fmt.Fprint(w, "https://files.catbox.moe/abcdef.png")
	}))
	defer s.Close()
	a.api = s.URL
	a.client = s.Client()
	u, e := a.upload(p, "account")
	if e != nil || u != "https://files.catbox.moe/abcdef.png" || n.Load() != 2 {
		t.Fatal(u, e, n.Load())
	}
}
func TestHTTPAuthAndState(t *testing.T) {
	a, _ := fixture(t)
	var last atomic.Int64
	h := makeHandler(a, "127.0.0.1:1234", "secret", func() {}, &last)
	r := httptest.NewRequest("GET", "http://127.0.0.1:1234/api/state", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
	r.Header.Set("X-Catbox-Session", "secret")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var data map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil || len(data["items"].([]any)) != 2 {
		t.Fatal(w.Code, w.Body.String())
	}
	r.Header.Set("Origin", "https://other.example")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("cross origin accepted")
	}
}

func TestFourOutputFormats(t *testing.T) {
	p := Project{Items: []*Item{
		{Category: "平时", URL: "https://files.catbox.moe/abc123.png", Status: "done"},
		{Category: "娇羞", URL: "https://files.catbox.moe/Xy9-01.webp", Status: "done"},
		{Category: "失败", URL: "https://files.catbox.moe/not123.png", Status: "failed"},
		{Category: "待上传", Status: "pending"},
		{Category: "非法", URL: "https://elsewhere.example/abc.png", Status: "done"},
	}}
	_, _, texts := results(p)
	want := map[string]string{
		"links.txt":          "https://files.catbox.moe/abc123.png\nhttps://files.catbox.moe/Xy9-01.webp\n",
		"ids.txt":            "abc123\nXy9-01\n",
		"category_links.txt": "平时 https://files.catbox.moe/abc123.png\n娇羞 https://files.catbox.moe/Xy9-01.webp\n",
		"category_ids.txt":   "平时abc123\n娇羞Xy9-01\n",
	}
	for name, expected := range want {
		if got := texts[name]; got != expected {
			t.Errorf("%s: got %q, want %q", name, got, expected)
		}
	}
}
