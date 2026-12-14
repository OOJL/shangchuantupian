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
	"io"
	"io/fs"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed ui/index.html
var assets embed.FS

const endpoint = "https://catbox.moe/user/api.php"
const version = "3.3.0"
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
	mu      sync.Mutex
	data    string
	p       Project
	history map[string]*Item // inactive records retained when importing a subset
	running bool
	pause   bool
	message string
	api     string
	client  *http.Client
	gate    rateGate
}
type rateGate struct {
	mu    sync.Mutex
	until time.Time
}

func (g *rateGate) wait() error {
	for {
		g.mu.Lock()
		d := time.Until(g.until)
		g.mu.Unlock()
		if d <= 0 {
			return nil
		}
		if d > 120*time.Second {
			return fmt.Errorf("限流，请至少等待 %s 后重试", d.Round(time.Second))
		}
		time.Sleep(d)
	}
}
func (g *rateGate) delay(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	next := time.Now().Add(d)
	if next.After(g.until) {
		g.until = next
	}
}
func fingerprint(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func category(path string) string { return filepath.Base(filepath.Dir(path)) }
func newApp(data string) *App {
	return &App{data: data, api: endpoint, client: &http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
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
	// Explorer's Copy as path may include surrounding quotes.
	if len(path) >= 2 && path[0] == '"' && path[len(path)-1] == '"' {
		path = path[1 : len(path)-1]
	}
	if path == "" {
		return "", errors.New("请选择文件夹或图片")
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
		return errors.New("请先暂停上传")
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
		return errors.New("请选择文件夹")
	}
	return a.scanLocked(root, []string{root}, false, true)
}

// importPaths imports only the dropped files and folders. Drops within the
// current task append to it; a different directory starts a new task.
func (a *App) importPaths(paths []string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return errors.New("请先暂停上传，再拖入文件")
	}
	if len(paths) == 0 {
		return errors.New("没有收到文件")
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
				return errors.New("请分批拖入不同磁盘的文件或文件夹")
			}
			root = parent
		}
	}
	if len(inputs) == 0 {
		return errors.New("没有支持的图片或文件夹")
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
			return fmt.Errorf("读取历史任务失败：%w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	old := map[string]*Item{}
	for _, it := range prior.Items {
		old[it.Path] = it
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
			if prev.Size == it.Size && prev.Mod == it.Mod && linkRE.MatchString(prev.URL) {
				it.URL = prev.URL
				it.Status = "done"
			} else if prev.Size == it.Size && prev.Mod == it.Mod && prev.Status == "failed" {
				it.Status = "failed"
				it.Error = prev.Error
			}
		}
		seen[rel] = it
		found++
		return nil
	}
	for _, path := range inputs {
		if !within(root, path) {
			return errors.New("文件不在任务目录内")
		}
		if err = filepath.WalkDir(path, visit); err != nil {
			return err
		}
	}
	if !full && found == 0 {
		return errors.New("拖入的目录没有可识别的图片")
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
	a.message = fmt.Sprintf("已导入 %d 张图片（当前任务 %d 张），历史成功记录自动保留", found, len(p.Items))
	return nil
}
func (a *App) setCategory(paths []string, cat string) error {
	cat = strings.TrimSpace(cat)
	if cat == "" || strings.ContainsAny(cat, "\r\n{}:") {
		return errors.New("分类不能为空，且不能含有换行、冒号或花括号")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return errors.New("上传期间不能修改分类")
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
func uploadOnce(client *http.Client, api, path, hash string) (string, time.Duration, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", 0, e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return "", 0, e
	}
	limit := int64(maxFile)
	if strings.EqualFold(filepath.Ext(path), ".gif") {
		limit = 20_000_000
	}
	if info.Size() > limit {
		return "", 0, fmt.Errorf("文件超过 %d MB", limit/1_000_000)
	}
	var prefix bytes.Buffer
	w := multipart.NewWriter(&prefix)
	if e = w.WriteField("reqtype", "fileupload"); e != nil {
		return "", 0, e
	}
	if e = w.WriteField("userhash", hash); e != nil {
		return "", 0, e
	}
	if _, e = w.CreateFormFile("fileToUpload", "image"+strings.ToLower(filepath.Ext(path))); e != nil {
		return "", 0, e
	}
	head := append([]byte(nil), prefix.Bytes()...)
	prefix.Reset()
	if e = w.Close(); e != nil {
		return "", 0, e
	}
	tail := prefix.Bytes()
	req, e := http.NewRequest(http.MethodPost, api, io.MultiReader(bytes.NewReader(head), f, bytes.NewReader(tail)))
	if e != nil {
		return "", 0, e
	}
	req.ContentLength = int64(len(head)+len(tail)) + info.Size()
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("User-Agent", "CatboxBatchManager/"+version)
	resp, e := client.Do(req)
	if e != nil {
		return "", 0, errors.New("网络请求失败；如已发送文件，请先检查账户记录再重试")
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if e != nil {
		return "", 0, errors.New("读取响应失败；请先检查账户记录")
	}
	s := strings.TrimSpace(string(b))
	if resp.StatusCode == 200 && linkRE.MatchString(s) {
		return s, 0, nil
	}
	s = strings.ReplaceAll(s, hash, "[已隐藏]")
	if len([]rune(s)) > 250 {
		s = string([]rune(s)[:250])
	}
	if resp.StatusCode == 429 {
		d := 5 * time.Second
		if raw := resp.Header.Get("Retry-After"); raw != "" {
			if n, e := strconv.Atoi(raw); e == nil && n >= 0 && n <= 86400 {
				d = time.Duration(n) * time.Second
			} else if t, e := http.ParseTime(raw); e == nil {
				d = time.Until(t)
			}
		}
		if d < 2*time.Second {
			d = 2 * time.Second
		}
		return "", d, errors.New("Catbox 请求频率限制 (429)")
	}
	if resp.StatusCode != 200 {
		return "", 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, s)
	}
	if !linkRE.MatchString(s) {
		return "", 0, fmt.Errorf("Catbox 返回：%s", s)
	}
	return s, 0, nil
}
func (a *App) upload(path, hash string) (string, error) {
	for i := 0; i < 3; i++ {
		if e := a.gate.wait(); e != nil {
			return "", e
		}
		u, d, e := uploadOnce(a.client, a.api, path, hash)
		if d == 0 {
			return u, e
		}
		a.gate.delay(d)
		if d > 120*time.Second {
			return "", fmt.Errorf("限流，请至少等待 %s 后手动重试", d.Round(time.Second))
		}
	}
	return "", errors.New("连续限流，请稍后重试")
}
func (a *App) start(hash string, workers int, paths []string) error {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return errors.New("必须填写账户 Userhash，不允许匿名上传")
	}
	if strings.ContainsAny(hash, "\r\n\t ") {
		return errors.New("Userhash 不能含空白字符")
	}
	if workers < 1 || workers > 3 {
		return errors.New("并发数须为 1–3")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return errors.New("正在上传")
	}
	if a.p.Root == "" {
		return errors.New("请先扫描目录")
	}
	if a.p.Account != "" && a.p.Account != fingerprint(hash) {
		return errors.New("该目录已绑定其他 Userhash，防止不同账户的图链混入同一任务")
	}
	sel := map[string]bool{}
	for _, p := range paths {
		sel[p] = true
	}
	jobs := []*Item{}
	for _, it := range a.p.Items {
		if it.Status != "done" && (len(sel) == 0 || sel[it.Path]) {
			jobs = append(jobs, it)
		}
	}
	if len(jobs) == 0 {
		return errors.New("没有待上传图片")
	}
	prev := a.p.Account
	a.p.Account = fingerprint(hash)
	if e := a.saveLocked(); e != nil {
		a.p.Account = prev
		return e
	}
	a.running = true
	a.pause = false
	a.message = "上传中；暂停会等待已发出的请求完成"
	root := a.p.Root
	go a.run(root, jobs, hash, workers)
	return nil
}
func (a *App) run(root string, jobs []*Item, hash string, workers int) {
	var wg sync.WaitGroup
	next := 0
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				a.mu.Lock()
				if a.pause || next >= len(jobs) {
					a.mu.Unlock()
					return
				}
				it := jobs[next]
				next++
				it.Status = "uploading"
				it.Error = ""
				a.mu.Unlock()
				path := filepath.Join(root, filepath.FromSlash(it.Path))
				var u string
				var e error
				fi, stat := os.Stat(path)
				if stat != nil {
					e = stat
				} else if fi.Size() != it.Size || fi.ModTime().UnixNano() != it.Mod {
					e = errors.New("文件已修改，请重新扫描目录")
				} else {
					u, e = a.upload(path, hash)
				}
				a.mu.Lock()
				if e != nil {
					it.Status = "failed"
					it.Error = e.Error()
				} else {
					it.Status = "done"
					it.URL = u
				}
				if err := a.saveLocked(); err != nil {
					a.pause = true
					a.message = "保存任务失败，已停止分发：" + err.Error()
				}
				a.mu.Unlock()
			}
		}()
	}
	wg.Wait()
	a.mu.Lock()
	defer a.mu.Unlock()
	paused := a.pause
	a.running = false
	a.pause = false
	if e := a.saveLocked(); e != nil {
		a.message = "任务记录保存失败：" + e.Error()
		return
	}
	if e := a.exportLocked(); e != nil {
		a.message = "任务已保存，导出失败：" + e.Error()
		return
	}
	if paused {
		a.message = "已暂停，成功记录已保存并导出"
	} else {
		a.message = "本轮上传结束，结果已自动导出"
	}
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
		return errors.New("请先扫描目录")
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
	return map[string]any{"root": a.p.Root, "items": items, "running": a.running, "pausing": a.pause, "message": a.message, "bound": a.p.Account != "", "version": version}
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
				Hash    string
				Workers int
				Paths   []string
			}
			if e = decode(w, r, &q); e == nil {
				e = a.start(q.Hash, q.Workers, q.Paths)
			}
		case "/api/pause":
			a.mu.Lock()
			a.pause = a.running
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
				e = errors.New("未知导出类型")
			}
		case "/api/open":
			a.mu.Lock()
			root := a.p.Root
			a.mu.Unlock()
			if root == "" {
				e = errors.New("请先扫描目录")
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
				e = errors.New("请先暂停，等待上传结束")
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
	// The native drop target accepts Explorer paths without copying the images.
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
