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
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fixtureN(t *testing.T, n int) (*App, string) {
	t.Helper()
	root := t.TempDir()
	for i := 0; i < n; i++ {
		cat := "daily"
		if i%2 == 1 {
			cat = "smile"
		}
		p := filepath.Join(root, cat, fmt.Sprintf("%03d.png", i))
		if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(p, []byte("image-data"), 0600); e != nil {
			t.Fatal(e)
		}
	}
	a := newApp(t.TempDir())
	a.cooldownBase = 25 * time.Millisecond
	if e := a.scan(root); e != nil {
		t.Fatal(e)
	}
	return a, root
}
func waitDone(t *testing.T, a *App) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		busy := a.running
		a.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("queue did not finish")
}
func mock(t *testing.T, a *App, fn http.HandlerFunc) {
	t.Helper()
	s := httptest.NewServer(fn)
	t.Cleanup(s.Close)
	a.api = s.URL
	a.client = s.Client()
}
func TestAccountUploadResumeExports(t *testing.T) {
	a, root := fixtureN(t, 2)
	if len(a.p.Items) != 2 || a.p.Items[0].Category == a.p.Items[1].Category {
		t.Fatal("category scan")
	}
	if e := a.start("", 2, nil); e == nil {
		t.Fatal("anonymous accepted")
	}
	var count atomic.Int32
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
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
			t.Error("wrong body")
		}
		fmt.Fprintf(w, "https://files.catbox.moe/abc%03d.png", count.Add(1))
	})
	if e := a.start("secret-hash", 2, nil); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if count.Load() != 2 {
		t.Fatal(count.Load())
	}
	for _, it := range a.p.Items {
		if it.Status != "done" || !linkRE.MatchString(it.URL) {
			t.Fatal(it)
		}
	}
	for _, name := range []string{"mapping.csv", "mapping.json", "mapping.txt", "links.txt", "ids.txt", "category_links.txt", "category_ids.txt", "category_names.txt", "grouped_links.txt", "sillytavern_macros.txt", "categories.json", "illustration_mapping.json"} {
		b, e := os.ReadFile(filepath.Join(root, "_catbox_exports", name))
		if e != nil || len(b) == 0 || strings.Contains(string(b), "secret-hash") {
			t.Fatalf("bad export %s %v", name, e)
		}
	}
	b, _ := os.ReadFile(a.statePath(root))
	if strings.Contains(string(b), "secret-hash") {
		t.Fatal("secret stored")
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
		t.Fatal("wrong account accepted")
	}
	if e := a2.start("secret-hash", 1, nil); e == nil {
		t.Fatal("success was not skipped")
	}
	if e := a2.setCategory([]string{a2.p.Items[0].Path}, "renamed"); e != nil {
		t.Fatal(e)
	}
	if e := a2.exportLocked(); e != nil {
		t.Fatal(e)
	}
	if a2.p.Items[0].Category != "renamed" {
		t.Fatal("rename")
	}
}
func TestOutputFormats(t *testing.T) {
	p := Project{Items: []*Item{{Category: "A", URL: "https://files.catbox.moe/abc123.png", Status: "done"}, {Category: "B", URL: "https://files.catbox.moe/Xy9-01.webp", Status: "done"}, {Category: "A", URL: "https://files.catbox.moe/def456.png", Status: "done"}, {Category: "ignored", URL: "https://files.catbox.moe/not123.png", Status: "uncertain"}, {Category: "failed", Status: "failed"}, {Category: "invalid", URL: "https://example.com/a.png", Status: "done"}}}
	_, _, texts := results(p)
	want := map[string]string{"links.txt": "https://files.catbox.moe/abc123.png\nhttps://files.catbox.moe/Xy9-01.webp\nhttps://files.catbox.moe/def456.png\n", "ids.txt": "abc123\nXy9-01\ndef456\n", "category_links.txt": "A https://files.catbox.moe/abc123.png\nB https://files.catbox.moe/Xy9-01.webp\nA https://files.catbox.moe/def456.png\n", "category_ids.txt": "Aabc123\nBXy9-01\nAdef456\n", "category_names.txt": "A\nB\n"}
	for k, v := range want {
		if texts[k] != v {
			t.Errorf("%s: %q != %q", k, texts[k], v)
		}
	}
}
func Test429ThenSuccess(t *testing.T) {
	a, _ := fixtureN(t, 1)
	var n atomic.Int32
	var mu sync.Mutex
	var first time.Time
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if n.Add(1) == 1 {
			first = time.Now()
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			return
		}
		if time.Since(first) < 1900*time.Millisecond {
			t.Error("retry too soon")
		}
		fmt.Fprint(w, "https://files.catbox.moe/abcdef.png")
	})
	if e := a.start("account", 1, nil); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if a.p.Items[0].URL != "https://files.catbox.moe/abcdef.png" || n.Load() != 2 || a.consecutive != 1 {
		t.Fatal(a.p.Items[0], n.Load(), a.consecutive)
	}
}
func TestHTTPAuthAndState(t *testing.T) {
	a, _ := fixtureN(t, 2)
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
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil || len(data["items"].([]any)) != 2 || data["version"] != version {
		t.Fatal(w.Code, w.Body.String())
	}
	r.Header.Set("Origin", "https://other.example")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("cross origin accepted")
	}
}
func TestDropNestedAndSelection(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"outer/a.png", "outer/inner/b.png", "other/c.png", "other/ignored.txt"} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(p, []byte(rel), 0600); e != nil {
			t.Fatal(e)
		}
	}
	a := newApp(t.TempDir())
	if e := a.importPaths([]string{filepath.Join(root, "outer"), filepath.Join(root, "other")}); e != nil {
		t.Fatal(e)
	}
	if len(a.p.Items) != 3 || a.p.Root != root {
		t.Fatal(a.p)
	}
	got := map[string]string{}
	for _, it := range a.p.Items {
		got[it.Path] = it.Category
	}
	if got["outer/a.png"] != "outer" || got["outer/inner/b.png"] != "inner" || got["other/c.png"] != "other" {
		t.Fatal(got)
	}
	if e := a.importPaths([]string{filepath.Join(root, "outer", "a.png"), filepath.Join(root, "outer")}); e != nil {
		t.Fatal(e)
	}
	if len(a.p.Items) != 3 {
		t.Fatal("duplicate drop")
	}
	a.p.Account = fingerprint("test-hash")
	for _, it := range a.p.Items {
		it.URL = "https://files.catbox.moe/abc123.png"
		it.Status = "done"
	}
	if e := a.saveLocked(); e != nil {
		t.Fatal(e)
	}
	b := newApp(a.data)
	if e := b.importPaths([]string{filepath.Join(root, "outer", "a.png"), filepath.Join(root, "other", "c.png")}); e != nil {
		t.Fatal(e)
	}
	if len(b.p.Items) != 2 || b.p.Account != a.p.Account {
		t.Fatal("subset history")
	}
	c := newApp(a.data)
	if e := c.scan(root); e != nil {
		t.Fatal(e)
	}
	if len(c.p.Items) != 3 {
		t.Fatal("history lost")
	}
	for _, it := range c.p.Items {
		if it.Status != "done" {
			t.Fatal("lost upload")
		}
	}
	if e := c.importPaths([]string{filepath.Join(root, "other", "ignored.txt")}); e == nil {
		t.Fatal("accepted nonimage")
	}
}
func TestQuotedRootAndFileOnly(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"a.png", "b.png"} {
		if e := os.WriteFile(filepath.Join(root, n), []byte(n), 0600); e != nil {
			t.Fatal(e)
		}
	}
	a := newApp(t.TempDir())
	if e := a.importPaths([]string{filepath.Join(root, "a.png")}); e != nil {
		t.Fatal(e)
	}
	if len(a.p.Items) != 1 {
		t.Fatal("selected file scanned siblings")
	}
	if e := a.importPaths([]string{filepath.Join(root, "b.png")}); e != nil {
		t.Fatal(e)
	}
	if len(a.p.Items) != 2 {
		t.Fatal("append")
	}
	if e := a.scan(`"` + root + `"`); e != nil || len(a.p.Items) != 2 {
		t.Fatal(e)
	}
}
func TestEmptyResponseCoolDownResume(t *testing.T) {
	a, root := fixtureN(t, 3)
	var n atomic.Int32
	var stamps []time.Time
	var mu sync.Mutex
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		stamps = append(stamps, time.Now())
		mu.Unlock()
		i := n.Add(1)
		if i == 1 {
			return
		}
		fmt.Fprintf(w, "https://files.catbox.moe/abc%03d.png", i)
	})
	if e := a.start("hash", 1, nil); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if n.Load() != 3 || a.p.Items[0].Status != "uncertain" || a.p.Items[1].Status != "done" || a.p.Items[2].Status != "done" {
		t.Fatal(n.Load(), a.p.Items)
	}
	if !strings.Contains(a.p.Items[0].Error, "HTTP 200") || !strings.Contains(a.p.Items[0].Error, "0 \u5b57\u8282") {
		t.Fatal(a.p.Items[0].Error)
	}
	mu.Lock()
	delta := stamps[1].Sub(stamps[0])
	mu.Unlock()
	if delta < 25*time.Millisecond {
		t.Fatal("cooldown not enforced", delta)
	}
	b := newApp(a.data)
	if e := b.scan(root); e != nil {
		t.Fatal(e)
	}
	if b.p.Items[0].Status != "uncertain" {
		t.Fatal("uncertain lost")
	}
	if e := a.start("hash", 1, nil); e == nil {
		t.Fatal("uncertain retried without consent")
	}
	if e := a.startWithOptions("hash", 1, []string{a.p.Items[0].Path}, 0, true); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if n.Load() != 4 || a.p.Items[0].Status != "done" {
		t.Fatal("explicit retry failed")
	}
}
func TestConsecutiveEmptyAutoPause(t *testing.T) {
	a, _ := fixtureN(t, 10)
	var n atomic.Int32
	var times []time.Time
	var mu sync.Mutex
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		mu.Unlock()
		n.Add(1)
	})
	if e := a.start("hash", 1, nil); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if n.Load() != 4 {
		t.Fatalf("sent %d requests, want 4", n.Load())
	}
	pending, uncertain := 0, 0
	for _, it := range a.p.Items {
		if it.Status == "pending" {
			pending++
		} else if it.Status == "uncertain" {
			uncertain++
		}
	}
	if pending != 6 || uncertain != 4 {
		t.Fatal(pending, uncertain)
	}
	mu.Lock()
	for i, d := range []time.Duration{25 * time.Millisecond, 25 * time.Millisecond, 25 * time.Millisecond} {
		if times[i+1].Sub(times[i]) < d {
			t.Errorf("backoff %d missing", i)
		}
	}
	mu.Unlock()
	if a.pauseReason == "" {
		t.Fatal("missing stop reason")
	}
}
func TestPauseDuringCooldownRestoresUnsent(t *testing.T) {
	a, _ := fixtureN(t, 4)
	a.cooldownBase = 5 * time.Second
	var n atomic.Int32
	mock(t, a, func(w http.ResponseWriter, r *http.Request) { n.Add(1) })
	if e := a.start("hash", 1, nil); e != nil {
		t.Fatal(e)
	}
	deadline := time.Now().Add(3 * time.Second)
	for a.gate.remaining() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if a.gate.remaining() == 0 {
		t.Fatal("no cooldown")
	}
	a.mu.Lock()
	a.pauseLocked("")
	a.mu.Unlock()
	waitDone(t, a)
	if n.Load() != 1 {
		t.Fatal(n.Load())
	}
	for i, it := range a.p.Items {
		if i == 0 && it.Status != "uncertain" || i > 0 && it.Status != "pending" {
			t.Fatal(it)
		}
	}
	if a.gate.remaining() == 0 {
		t.Fatal("pause cleared server cooldown")
	}
}
func TestLongRetryAfterStopsQueue(t *testing.T) {
	a, _ := fixtureN(t, 3)
	var n atomic.Int32
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "300")
		w.WriteHeader(429)
	})
	if e := a.start("hash", 1, nil); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if n.Load() != 1 || a.p.Items[1].Status != "pending" || a.gate.remaining() < 290 {
		t.Fatal(n.Load(), a.gate.remaining())
	}
	if e := a.start("hash", 1, nil); e == nil {
		t.Fatal("manual restart bypassed Retry-After")
	}
}
func TestAuthenticationErrorStops(t *testing.T) {
	a, _ := fixtureN(t, 4)
	var n atomic.Int32
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(403)
		fmt.Fprint(w, "secret-hash")
	})
	if e := a.start("secret-hash", 1, nil); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if n.Load() != 1 || a.p.Items[0].Status != "failed" || strings.Contains(a.p.Items[0].Error, "secret-hash") || a.p.Items[1].Status != "pending" {
		t.Fatal(n.Load(), a.p.Items[0])
	}
}
func TestGlobalIntervalReservation(t *testing.T) {
	var g rateGate
	if d := g.reserve(40 * time.Millisecond); d != 0 {
		t.Fatal(d)
	}
	initial := g.next
	for i := 0; i < 3; i++ {
		if d := g.reserve(40 * time.Millisecond); d <= 0 {
			t.Fatal("missing interval", d)
		}
		if !g.next.Equal(initial) {
			t.Fatal("reservation extended wait")
		}
	}
	time.Sleep(45 * time.Millisecond)
	if d := g.reserve(40 * time.Millisecond); d != 0 {
		t.Fatal(d)
	}
	g.observeDeadline(time.Now().Add(time.Minute), true)
	if d := g.reserve(40 * time.Millisecond); d < 59*time.Second {
		t.Fatal(d)
	}
}
func TestLegacyStatusMigration(t *testing.T) {
	a, root := fixtureN(t, 3)
	a.p.Items[0].Status = "failed"
	a.p.Items[0].Error = "Catbox \u8fd4\u56de\uff1a "
	a.p.Items[1].Status = "uploading"
	a.p.Items[2].Status = "done"
	a.p.Items[2].URL = "https://files.catbox.moe/abc123.png"
	if e := a.saveLocked(); e != nil {
		t.Fatal(e)
	}
	b := newApp(a.data)
	if e := b.scan(root); e != nil {
		t.Fatal(e)
	}
	if b.p.Items[0].Status != "uncertain" || b.p.Items[1].Status != "uncertain" || b.p.Items[2].Status != "done" {
		t.Fatal(b.p.Items)
	}
}
func TestUncertainRetryRejectionStaysUncertain(t *testing.T) {
	a, _ := fixtureN(t, 1)
	a.p.Items[0].Status = "uncertain"
	a.p.Items[0].Error = "old uncertainty"
	mock(t, a, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(400) })
	if e := a.startWithOptions("hash", 1, nil, 0, true); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if a.p.Items[0].Status != "uncertain" {
		t.Fatal(a.p.Items[0])
	}
}
func TestServerFailureRetryAfter(t *testing.T) {
	a, _ := fixtureN(t, 2)
	mock(t, a, func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Retry-After", "180"); w.WriteHeader(503) })
	if e := a.start("hash", 1, nil); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if a.p.Items[0].Status != "uncertain" || a.p.Items[1].Status != "pending" || a.gate.remaining() < 170 {
		t.Fatal(a.p.Items, a.gate.remaining())
	}
}
func TestInvalidInterval(t *testing.T) {
	a, _ := fixtureN(t, 1)
	for _, i := range []int{-1, 11} {
		if e := a.startWithOptions("hash", 1, nil, i, false); e == nil {
			t.Fatal("invalid interval accepted")
		}
	}
}

func TestCooldownConfiguration(t *testing.T) {
	if got := newApp(t.TempDir()).cooldownBase; got != 5*time.Second {
		t.Fatalf("default cooldown = %s", got)
	}
	a, _ := fixtureN(t, 1)
	for _, n := range []int{0, 4, 31} {
		if e := a.startConfigured("hash", 1, nil, 0, false, &n); e == nil {
			t.Fatal("accepted invalid cooldown base", n)
		}
	}
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "https://files.catbox.moe/abcdef.png")
	})
	n := 5
	if e := a.startConfigured("hash", 1, nil, 0, false, &n); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if a.cooldownBase != 5*time.Second || a.p.Items[0].Status != "done" {
		t.Fatal(a.cooldownBase, a.p.Items[0])
	}
}

func TestConcurrentFailureWave(t *testing.T) {
	a, _ := fixtureN(t, 3)
	a.cooldownBase = time.Second
	var n atomic.Int32
	ready := make(chan struct{})
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		i := n.Add(1)
		if i == 3 {
			close(ready)
		}
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
			t.Error("workers did not overlap")
		}
		// Empty response, except one worker requesting a longer cooldown.
		if i == 2 {
			w.Header().Set("Retry-After", "15")
			w.WriteHeader(503)
		}
	})
	if e := a.start("hash", 3, nil); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if n.Load() != 3 || a.consecutive != 1 || a.gate.remaining() < 14 || a.gate.remaining() > 15 {
		t.Fatalf("requests=%d waves=%d remaining=%d", n.Load(), a.consecutive, a.gate.remaining())
	}
	for _, it := range a.p.Items {
		if it.Status != "uncertain" {
			t.Fatal(it)
		}
	}
}

func TestAbsoluteCooldownDeadline(t *testing.T) {
	var g rateGate
	now := time.Now()
	g.observeDeadline(now.Add(5*time.Second), false)
	g.observeDeadline(now.Add(5*time.Second), false)
	if !g.until.Equal(now.Add(5 * time.Second)) {
		t.Fatal(g.until)
	}
	g.observeDeadline(now.Add(45*time.Second), true)
	g.observeDeadline(now.Add(5*time.Second), false)
	if !g.until.Equal(now.Add(45*time.Second)) || g.serverRemaining() != 45 {
		t.Fatal(g.until)
	}
}

func TestConfiguredCooldownHTTP(t *testing.T) {
	a, _ := fixtureN(t, 1)
	mock(t, a, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "https://files.catbox.moe/abcdef.png") })
	var last atomic.Int64
	h := makeHandler(a, "127.0.0.1:1234", "secret", func() {}, &last)
	for _, tc := range []struct{ base, code int }{{2, 400}, {8, 200}} {
		body := fmt.Sprintf(`{"hash":"hash","workers":1,"interval":0,"cooldownBase":%d}`, tc.base)
		r := httptest.NewRequest("POST", "http://127.0.0.1:1234/api/start", strings.NewReader(body))
		r.Header.Set("X-Catbox-Session", "secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	waitDone(t, a)
	if a.cooldownBase != 8*time.Second {
		t.Fatal(a.cooldownBase)
	}
}

func TestIntermittentFailuresHaveHardBudget(t *testing.T) {
	a, _ := fixtureN(t, 20)
	var n atomic.Int32
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		i := n.Add(1)
		if i%2 == 0 {
			fmt.Fprintf(w, "https://files.catbox.moe/abc%03d.png", i)
		}
	})
	if e := a.start("hash", 1, nil); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if n.Load() != 7 || a.consecutive != maxRecoveryWaves || a.pauseReason == "" {
		t.Fatal(n.Load(), a.consecutive, a.pauseReason)
	}
	if a.gate.remaining() != 0 {
		t.Fatal("fourth failure started an unnecessary cooldown")
	}
	for i, it := range a.p.Items {
		if i >= 7 && it.Status != "pending" {
			t.Fatal(it)
		}
	}
}

func TestRecoveryDrainsOldRequestsAndProbesOnce(t *testing.T) {
	a, _ := fixtureN(t, 8)
	a.cooldownBase = 30 * time.Millisecond
	var n atomic.Int32
	started := make(chan int, 10)
	firstBatch := make(chan struct{})
	releaseOld := make(chan struct{})
	releaseProbe := make(chan struct{})
	var oldOnce, probeOnce sync.Once
	defer oldOnce.Do(func() { close(releaseOld) })
	defer probeOnce.Do(func() { close(releaseProbe) })
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		i := int(n.Add(1))
		started <- i
		if i == 3 {
			close(firstBatch)
		}
		if i <= 3 {
			select {
			case <-firstBatch:
			case <-time.After(2 * time.Second):
				return
			}
		}
		if i == 1 {
			return
		}
		if i <= 3 {
			<-releaseOld
			fmt.Fprintf(w, "https://files.catbox.moe/abc%03d.png", i)
			return
		}
		if i == 4 {
			<-releaseProbe
		}
		fmt.Fprintf(w, "https://files.catbox.moe/abc%03d.png", i)
	})
	if e := a.start("hash", 3, nil); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 3; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("initial workers")
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		a.mu.Lock()
		recovering := a.recovering
		a.mu.Unlock()
		if recovering {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("did not enter recovery")
		}
		time.Sleep(time.Millisecond)
	}
	// Even after the local timer expires, wait for both old requests to finish.
	time.Sleep(60 * time.Millisecond)
	if n.Load() != 3 {
		t.Fatal("dispatched before old requests drained", n.Load())
	}
	oldOnce.Do(func() { close(releaseOld) })
	select {
	case i := <-started:
		if i != 4 {
			t.Fatal(i)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no probe")
	}
	time.Sleep(40 * time.Millisecond)
	if n.Load() != 4 {
		t.Fatal("dispatched multiple recovery probes", n.Load())
	}
	probeOnce.Do(func() { close(releaseProbe) })
	waitDone(t, a)
	if n.Load() != 8 || a.consecutive != 1 {
		t.Fatal(n.Load(), a.consecutive)
	}
}

func TestRepeated429StopsWithoutReapplyingDeadline(t *testing.T) {
	a, _ := fixtureN(t, 4)
	var n atomic.Int32
	mock(t, a, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(429)
	})
	if e := a.start("hash", 1, nil); e != nil {
		t.Fatal(e)
	}
	waitDone(t, a)
	if n.Load() != 3 || a.p.Items[0].Status != "failed" || a.p.Items[1].Status != "pending" || a.gate.remaining() > 2 || a.gate.serverRemaining() > 2 {
		t.Fatal(n.Load(), a.p.Items[0], a.gate.remaining(), a.gate.serverRemaining())
	}
}
