package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed ui/index.html
var assets embed.FS

const endpoint = "https://catbox.moe/user/api.php"
const version = "3.5.0"
const maxFile = 200_000_000

var linkRE = regexp.MustCompile(`^https://files\.catbox\.moe/[A-Za-z0-9_-]+\.[A-Za-z0-9]+$`)
var extensions = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".webp": true, ".gif": true, ".avif": true, ".bmp": true, ".tif": true, ".tiff": true, ".apng": true, ".ico": true, ".heic": true, ".heif": true}

type Item struct {
	Path     string `json:"path"`
	Filename string `json:"filename"`
	Category string `json:"category"`
	Size     int64  `json:"size"`
	Mod      int64  `json:"mod"`
	URL      string `json:"url"`
	Status   string `json:"status"`
	Error    string `json:"error"`
}
type Project struct {
	Root    string  `json:"root"`
	Account string  `json:"account_fingerprint,omitempty"`
	Items   []*Item `json:"items"`
}
type App struct {
	mu           sync.Mutex
	data         string
	p            Project
	history      map[string]*Item
	running      bool
	pause        bool
	message      string
	api          string
	client       *http.Client
	uploadEngine uploadFunc
	networkLabel string
	gate         rateGate
	stop         chan struct{}
	pauseReason  string
	consecutive  int
	recovering   bool
	// Local transient-error cooldown; configurable before a run.
	cooldownBase time.Duration
}

func fingerprint(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func category(path string) string { return filepath.Base(filepath.Dir(path)) }
func newApp(data string) *App {
	return &App{data: data, api: endpoint, cooldownBase: 5 * time.Second, client: &http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (a *App) statePath(root string) string {
	return filepath.Join(a.data, "projects", fingerprint(root)+".json")
}
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".catbox-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func writeJSON(path string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return writeAtomic(path, b)
}
func (a *App) saveLocked() error {
	if a.p.Root == "" {
		return nil
	}
	p := a.p
	if len(a.history) != 0 {
		p.Items = append([]*Item(nil), p.Items...)
		seen := make(map[string]bool, len(p.Items))
		for _, it := range p.Items {
			seen[it.Path] = true
		}
		for path, it := range a.history {
			if !seen[path] {
				p.Items = append(p.Items, it)
			}
		}
		sort.Slice(p.Items, func(i, j int) bool { return p.Items[i].Path < p.Items[j].Path })
	}
	return writeJSON(a.statePath(p.Root), p)
}
func canonicalPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if len(path) >= 2 && path[0] == '"' && path[len(path)-1] == '"' {
		path = path[1 : len(path)-1]
	}
	if path == "" {
		return "", errors.New("\u8bf7\u9009\u62e9\u6587\u4ef6\u5939\u6216\u56fe\u7247")
	}
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
func (a *App) scan(root string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return errors.New("\u8bf7\u5148\u6682\u505c\u4e0a\u4f20")
	}
	root, err := canonicalPath(root)
	if err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("\u8bf7\u9009\u62e9\u6587\u4ef6\u5939")
	}
	return a.scanLocked(root, []string{root}, false, true)
}
func (a *App) importPaths(paths []string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return errors.New("\u8bf7\u5148\u6682\u505c\u4e0a\u4f20\uff0c\u518d\u62d6\u5165\u6587\u4ef6")
	}
	if len(paths) == 0 {
		return errors.New("\u6ca1\u6709\u6536\u5230\u6587\u4ef6")
	}
	var inputs []string
	var root string
	appendCurrent := a.p.Root != ""
	for _, raw := range paths {
		path, err := canonicalPath(raw)
		if err != nil {
			return err
		}
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !fi.IsDir() && (!fi.Mode().IsRegular() || !extensions[strings.ToLower(filepath.Ext(path))]) {
			continue
		}
		if fi.IsDir() && filepath.Base(path) == "_catbox_exports" {
			continue
		}
		inputs = append(inputs, path)
		if !within(a.p.Root, path) {
			appendCurrent = false
		}
		dir := path
		if !fi.IsDir() {
			dir = filepath.Dir(path)
		}
		if root == "" {
			root = dir
			continue
		}
		for !within(root, dir) {
			parent := filepath.Dir(root)
			if parent == root {
				return errors.New("\u8bf7\u5206\u6279\u62d6\u5165\u4e0d\u540c\u78c1\u76d8\u7684\u6587\u4ef6\u6216\u6587\u4ef6\u5939")
			}
			root = parent
		}
	}
	if len(inputs) == 0 {
		return errors.New("\u6ca1\u6709\u652f\u6301\u7684\u56fe\u7247\u6216\u6587\u4ef6\u5939")
	}
	if appendCurrent {
		root = a.p.Root
	}
	return a.scanLocked(root, inputs, appendCurrent, false)
}
func (a *App) scanLocked(root string, inputs []string, appendCurrent, full bool) error {
	p := Project{Root: root, Items: []*Item{}}
	prior := Project{}
	b, err := os.ReadFile(a.statePath(root))
	if err == nil {
		if err = json.Unmarshal(b, &prior); err != nil {
			return fmt.Errorf("\u8bfb\u53d6\u5386\u53f2\u4efb\u52a1\u5931\u8d25\uff1a%w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	old := map[string]*Item{}
	for _, it := range prior.Items {
		if it != nil {
			upgradeStatus(it)
			old[it.Path] = it
		}
	}
	p.Account = prior.Account
	seen := map[string]*Item{}
	if appendCurrent {
		for _, it := range a.p.Items {
			seen[it.Path] = it
		}
	}
	found := 0
	visit := func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() {
			if path != root && d.Name() == "_catbox_exports" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !extensions[strings.ToLower(filepath.Ext(path))] {
			return nil
		}
		fi, e := d.Info()
		if e != nil {
			return e
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		rel, e := filepath.Rel(root, path)
		if e != nil {
			return e
		}
		rel = filepath.ToSlash(rel)
		it := &Item{Path: rel, Filename: d.Name(), Category: category(path), Size: fi.Size(), Mod: fi.ModTime().UnixNano(), Status: "pending"}
		if prev := old[rel]; prev != nil {
			it.Category = prev.Category
			if prev.Size == it.Size && prev.Mod == it.Mod {
				if linkRE.MatchString(prev.URL) {
					it.URL = prev.URL
					it.Status = "done"
				} else if prev.Status == "failed" || prev.Status == "uncertain" {
					it.Status = prev.Status
					it.Error = prev.Error
				}
			}
		}
		seen[rel] = it
		found++
		return nil
	}
	for _, path := range inputs {
		if !within(root, path) {
			return errors.New("\u6587\u4ef6\u4e0d\u5728\u4efb\u52a1\u76ee\u5f55\u5185")
		}
		if err = filepath.WalkDir(path, visit); err != nil {
			return err
		}
	}
	if !full && found == 0 {
		return errors.New("\u62d6\u5165\u7684\u76ee\u5f55\u6ca1\u6709\u53ef\u8bc6\u522b\u7684\u56fe\u7247")
	}
	for _, it := range seen {
		p.Items = append(p.Items, it)
	}
	sort.Slice(p.Items, func(i, j int) bool { return p.Items[i].Path < p.Items[j].Path })
	oldP, oldHistory := a.p, a.history
	a.p = p
	if full {
		a.history = nil
	} else {
		a.history = old
	}
	if err = a.saveLocked(); err != nil {
		a.p, a.history = oldP, oldHistory
		return err
	}
	a.message = fmt.Sprintf("\u5df2\u5bfc\u5165 %d \u5f20\u56fe\u7247\uff08\u5f53\u524d\u4efb\u52a1 %d \u5f20\uff09\uff0c\u5386\u53f2\u6210\u529f\u8bb0\u5f55\u81ea\u52a8\u4fdd\u7559", found, len(p.Items))
	return nil
}
func (a *App) setCategory(paths []string, cat string) error {
	cat = strings.TrimSpace(cat)
	if cat == "" || strings.ContainsAny(cat, "\r\n{}:") {
		return errors.New("\u5206\u7c7b\u4e0d\u80fd\u4e3a\u7a7a\uff0c\u4e14\u4e0d\u80fd\u542b\u6709\u6362\u884c\u3001\u5192\u53f7\u6216\u82b1\u62ec\u53f7")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return errors.New("\u4e0a\u4f20\u671f\u95f4\u4e0d\u80fd\u4fee\u6539\u5206\u7c7b")
	}
	sel := map[string]bool{}
	for _, p := range paths {
		sel[p] = true
	}
	for _, it := range a.p.Items {
		if sel[it.Path] {
			it.Category = cat
		}
	}
	return a.saveLocked()
}

type Entry struct {
	ID       string `json:"id"`
	URL      string `json:"url"`
	Filename string `json:"filename"`
	Path     string `json:"path"`
}

func results(p Project) (map[string][]Entry, map[string]string, map[string]string) {
	groups := map[string][]Entry{}
	mapping := map[string]string{}
	seen := map[string]bool{}
	var links, files, grouped, macros, rawIDs, categoryLinks, categoryIDs, categoryNames strings.Builder
	for _, it := range p.Items {
		if it.Status != "done" || !linkRE.MatchString(it.URL) {
			continue
		}
		imageID := strings.TrimSuffix(filepath.Base(it.URL), filepath.Ext(it.URL))
		links.WriteString(it.URL + "\n")
		rawIDs.WriteString(imageID + "\n")
		categoryLinks.WriteString(it.Category + " " + it.URL + "\n")
		categoryIDs.WriteString(it.Category + imageID + "\n")
		files.WriteString(it.Filename + "\t" + it.URL + "\n")
		k := it.Category + "\x00" + it.URL
		if seen[k] {
			continue
		}
		seen[k] = true
		base := it.Category + imageID
		id := base
		for n := 2; mapping[id] != "" && mapping[id] != it.URL; n++ {
			id = fmt.Sprintf("%s_%d", base, n)
		}
		mapping[id] = it.URL
		if _, exists := groups[it.Category]; !exists {
			categoryNames.WriteString(it.Category + "\n")
		}
		groups[it.Category] = append(groups[it.Category], Entry{id, it.URL, it.Filename, it.Path})
	}
	cats := []string{}
	for k := range groups {
		cats = append(cats, k)
	}
	sort.Strings(cats)
	for _, cat := range cats {
		grouped.WriteString(cat + ":\n")
		ids := []string{}
		for _, r := range groups[cat] {
			grouped.WriteString(r.URL + "\n")
			ids = append(ids, r.ID)
		}
		grouped.WriteString("\n")
		macros.WriteString(cat + ":{{" + strings.Join(ids, "::") + "}}\n\n")
	}
	return groups, mapping, map[string]string{"links.txt": links.String(), "mapping.txt": files.String(), "grouped_links.txt": grouped.String(), "sillytavern_macros.txt": macros.String(), "ids.txt": rawIDs.String(), "category_links.txt": categoryLinks.String(), "category_ids.txt": categoryIDs.String(), "category_names.txt": categoryNames.String()}
}
func (a *App) exportLocked() error {
	if a.p.Root == "" {
		return errors.New("\u8bf7\u5148\u626b\u63cf\u76ee\u5f55")
	}
	out := filepath.Join(a.p.Root, "_catbox_exports")
	groups, ids, texts := results(a.p)
	for n, s := range texts {
		if e := writeAtomic(filepath.Join(out, n), []byte(s)); e != nil {
			return e
		}
	}
	for n, v := range map[string]any{"categories.json": groups, "illustration_mapping.json": ids, "mapping.json": a.p.Items} {
		if e := writeJSON(filepath.Join(out, n), v); e != nil {
			return e
		}
	}
	var b bytes.Buffer
	b.WriteString("\xef\xbb\xbf")
	w := csv.NewWriter(&b)
	w.Write([]string{"filename", "path", "category", "url", "status", "error"})
	for _, it := range a.p.Items {
		w.Write([]string{it.Filename, it.Path, it.Category, it.URL, it.Status, it.Error})
	}
	w.Flush()
	if e := w.Error(); e != nil {
		return e
	}
	return writeAtomic(filepath.Join(out, "mapping.csv"), b.Bytes())
}
func (a *App) snapshot() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	items := make([]Item, 0, len(a.p.Items))
	for _, it := range a.p.Items {
		items = append(items, *it)
	}
	return map[string]any{"root": a.p.Root, "items": items, "running": a.running, "pausing": a.pause, "message": a.message, "bound": a.p.Account != "", "version": version, "cooldown_seconds": a.gate.remaining(), "consecutive_errors": a.consecutive, "recovering": a.recovering, "server_cooldown_seconds": a.gate.serverRemaining(), "network_label": a.networkLabel}
}
func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, e error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(400)
	reply(w, map[string]string{"error": e.Error()})
}
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(v)
}
func makeHandler(a *App, host, token string, quit func(), last *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
		if r.Host != host {
			http.Error(w, "Forbidden", 403)
			return
		}
		if r.URL.Path == "/" && r.Method == "GET" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			b, _ := assets.ReadFile("ui/index.html")
			w.Write(b)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Catbox-Session")), []byte(token)) != 1 {
			http.Error(w, "Forbidden", 403)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && o != "http://"+host {
			http.Error(w, "Forbidden", 403)
			return
		}
		last.Store(time.Now().Unix())
		if r.URL.Path == "/api/state" && r.Method == "GET" {
			reply(w, a.snapshot())
			return
		}
		if r.Method != "POST" {
			http.Error(w, "Method not allowed", 405)
			return
		}
		var e error
		switch r.URL.Path {
		case "/api/pick":
			var p string
			p, e = pickFolder(a)
			if e == nil {
				reply(w, map[string]string{"path": p})
				return
			}
		case "/api/drop-window":
			e = showDropWindow(a)
		case "/api/scan":
			var q struct{ Root string }
			if e = decode(w, r, &q); e == nil {
				e = a.scan(q.Root)
			}
		case "/api/category":
			var q struct {
				Paths    []string
				Category string
			}
			if e = decode(w, r, &q); e == nil {
				e = a.setCategory(q.Paths, q.Category)
			}
		case "/api/start":
			var q struct {
				Hash           string
				Workers        int
				Paths          []string
				Interval       *int
				RetryUncertain bool
				CooldownBase   *int
				Network        *NetworkOptions
			}
			if e = decode(w, r, &q); e == nil {
				interval := 1
				if q.Interval != nil {
					interval = *q.Interval
				}
				e = a.startConfigured(q.Hash, q.Workers, q.Paths, interval, q.RetryUncertain, q.CooldownBase, q.Network)
			}
		case "/api/pause":
			a.mu.Lock()
			a.pauseLocked("")
			a.mu.Unlock()
		case "/api/export":
			a.mu.Lock()
			e = a.exportLocked()
			a.mu.Unlock()
		case "/api/text":
			var q struct{ Name string }
			if e = decode(w, r, &q); e == nil {
				a.mu.Lock()
				_, _, texts := results(a.p)
				a.mu.Unlock()
				if s, ok := texts[q.Name]; ok {
					reply(w, map[string]string{"text": s})
					return
				}
				e = errors.New("\u672a\u77e5\u5bfc\u51fa\u7c7b\u578b")
			}
		case "/api/open":
			a.mu.Lock()
			root := a.p.Root
			a.mu.Unlock()
			if root == "" {
				e = errors.New("\u8bf7\u5148\u626b\u63cf\u76ee\u5f55")
			} else {
				path := filepath.Join(root, "_catbox_exports")
				if e = os.MkdirAll(path, 0700); e == nil {
					e = openDirectory(path)
				}
			}
		case "/api/quit":
			a.mu.Lock()
			busy := a.running
			a.mu.Unlock()
			if busy {
				e = errors.New("\u8bf7\u5148\u6682\u505c\uff0c\u7b49\u5f85\u4e0a\u4f20\u7ed3\u675f")
			} else {
				reply(w, map[string]bool{"ok": true})
				go quit()
				return
			}
		default:
			http.NotFound(w, r)
			return
		}
		if e != nil {
			fail(w, e)
			return
		}
		reply(w, map[string]bool{"ok": true})
	})
}
func main() {
	data, e := os.UserConfigDir()
	if e != nil {
		log.Fatal(e)
	}
	a := newApp(filepath.Join(data, "CatboxBatchManager"))
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		log.Fatal(e)
	}
	defer l.Close()
	buf := make([]byte, 32)
	if _, e = rand.Read(buf); e != nil {
		log.Fatal(e)
	}
	token := hex.EncodeToString(buf)
	host := l.Addr().String()
	var last atomic.Int64
	last.Store(time.Now().Unix())
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 5 * time.Minute, WriteTimeout: 10 * time.Minute}
	quit := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		server.Shutdown(ctx)
	}
	server.Handler = makeHandler(a, host, token, quit, &last)
	url := "http://" + host + "/#" + token
	fmt.Println(url)
	if e = openBrowser(url); e != nil {
		log.Print(e)
	}
	go func() {
		if err := showDropWindow(a); err != nil {
			log.Print(err)
		}
	}()
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for range t.C {
			a.mu.Lock()
			busy := a.running
			a.mu.Unlock()
			if !busy && time.Now().Unix()-last.Load() > 900 {
				quit()
				return
			}
		}
	}()
	if e = server.Serve(l); e != nil && !errors.Is(e, http.ErrServerClosed) {
		log.Fatal(e)
	}
}
