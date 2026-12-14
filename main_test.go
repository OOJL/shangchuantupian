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
	for _, name := range []string{"mapping.csv", "mapping.json", "mapping.txt", "links.txt", "ids.txt", "category_links.txt", "category_ids.txt", "category_names.txt", "grouped_links.txt", "sillytavern_macros.txt", "categories.json", "illustration_mapping.json"} {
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

func TestDropNestedAndSelection(t *testing.T) {
	root := t.TempDir()
	files := []string{"outer/a.png", "outer/inner/b.png", "other/c.png", "other/ignored.txt"}
	for _, rel := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(rel), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a := newApp(t.TempDir())
	// Multiple folders use the common root and recurse into nested categories.
	if err := a.importPaths([]string{filepath.Join(root, "outer"), filepath.Join(root, "other")}); err != nil {
		t.Fatal(err)
	}
	if len(a.p.Items) != 3 || a.p.Root != root {
		t.Fatalf("unexpected task: %+v", a.p)
	}
	got := map[string]string{}
	for _, it := range a.p.Items {
		got[it.Path] = it.Category
	}
	if got["outer/a.png"] != "outer" || got["outer/inner/b.png"] != "inner" || got["other/c.png"] != "other" {
		t.Fatal(got)
	}
	// Duplicate drops are not duplicate uploads.
	if err := a.importPaths([]string{filepath.Join(root, "outer", "a.png"), filepath.Join(root, "outer")}); err != nil {
		t.Fatal(err)
	}
	if len(a.p.Items) != 3 {
		t.Fatal("duplicate entries")
	}
	a.p.Account = fingerprint("test-hash")
	for _, it := range a.p.Items {
		it.URL = "https://files.catbox.moe/abc123.png"
		it.Status = "done"
	}
	if err := a.saveLocked(); err != nil {
		t.Fatal(err)
	}
	// Partial import must neither scan unselected siblings nor discard history.
	b := newApp(a.data)
	if err := b.importPaths([]string{filepath.Join(root, "outer", "a.png"), filepath.Join(root, "other", "c.png")}); err != nil {
		t.Fatal(err)
	}
	if len(b.p.Items) != 2 || b.p.Account != a.p.Account {
		t.Fatalf("unexpected subset: %+v", b.p)
	}
	for _, it := range b.p.Items {
		if it.Status != "done" {
			t.Fatal("resume lost", it)
		}
	}
	c := newApp(a.data)
	if err := c.scan(root); err != nil {
		t.Fatal(err)
	}
	if len(c.p.Items) != 3 {
		t.Fatal("history lost")
	}
	for _, it := range c.p.Items {
		if it.Status != "done" {
			t.Fatal("subset destroyed history", it)
		}
	}
	// New drops from another root replace the displayed task only.
	if err := c.importPaths([]string{filepath.Join(root, "outer", "a.png")}); err != nil {
		t.Fatal(err)
	}
	if len(c.p.Items) != 3 {
		t.Fatal("append lost old items")
	}
	if err := c.importPaths([]string{filepath.Join(root, "other", "ignored.txt")}); err == nil {
		t.Fatal("non-image accepted")
	}
	c.running = true
	if err := c.importPaths([]string{root}); err == nil {
		t.Fatal("import during upload accepted")
	}
}
func TestQuotedRootAndFileOnly(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"a.png", "b.png"} {
		if err := os.WriteFile(filepath.Join(root, n), []byte(n), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a := newApp(t.TempDir())
	if err := a.importPaths([]string{filepath.Join(root, "a.png")}); err != nil {
		t.Fatal(err)
	}
	if len(a.p.Items) != 1 || a.p.Items[0].Filename != "a.png" {
		t.Fatal("individual drop scanned unrelated files")
	}
	if err := a.importPaths([]string{filepath.Join(root, "b.png")}); err != nil {
		t.Fatal(err)
	}
	if len(a.p.Items) != 2 {
		t.Fatal("append did not add file")
	}
	if err := a.scan(`"` + root + `"`); err != nil {
		t.Fatal(err)
	}
	if len(a.p.Items) != 2 {
		t.Fatal("quoted root failed")
	}
}

func TestCategoryOnlyOutput(t *testing.T) {
	p := Project{Items: []*Item{
		{Category: "日常", URL: "https://files.catbox.moe/abc123.png", Status: "done"},
		{Category: "微笑", URL: "https://files.catbox.moe/def456.png", Status: "done"},
		{Category: "日常", URL: "https://files.catbox.moe/ghi789.png", Status: "done"},
		{Category: "日常", URL: "https://files.catbox.moe/abc123.png", Status: "done"},
		{Category: "失败", URL: "https://files.catbox.moe/jkl012.png", Status: "failed"},
		{Category: "待处理", Status: "pending"},
		{Category: "无效", URL: "https://example.com/foo.png", Status: "done"},
	}}
	_, _, texts := results(p)
	if got, want := texts["category_names.txt"], "日常\n微笑\n"; got != want {
		t.Fatalf("category_names.txt = %q, want %q", got, want)
	}
	if got := strings.Count(texts["category_ids.txt"], "\n"); got != 4 {
		t.Fatalf("existing output changed: %d", got)
	}
	_, _, empty := results(Project{})
	if got := empty["category_names.txt"]; got != "" {
		t.Fatal(got)
	}
}
