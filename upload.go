package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errPaused = errors.New("upload paused")

type uploadIssue struct {
	message    string
	uncertain  bool
	transient  bool
	stop       bool
	retryAfter time.Duration
}

func (e *uploadIssue) Error() string { return e.message }

type rateGate struct {
	mu    sync.Mutex
	until time.Time
	next  time.Time
}

func (g *rateGate) remaining() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := time.Until(g.until)
	if d <= 0 {
		return 0
	}
	return int((d + time.Second - 1) / time.Second)
}
func (g *rateGate) delay(d time.Duration) {
	if d <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	next := time.Now().Add(d)
	if next.After(g.until) {
		g.until = next
	}
}
func (g *rateGate) acquire(stop <-chan struct{}, interval time.Duration) error {
	for {
		select {
		case <-stop:
			return errPaused
		default:
		}
		g.mu.Lock()
		now := time.Now()
		deadline := g.until
		if g.next.After(deadline) {
			deadline = g.next
		}
		d := deadline.Sub(now)
		if d <= 0 {
			g.next = now.Add(interval)
			g.mu.Unlock()
			select {
			case <-stop:
				return errPaused
			default:
				return nil
			}
		}
		g.mu.Unlock()
		if d > 120*time.Second {
			return &uploadIssue{message: fmt.Sprintf("\u9650\u6d41\u51b7\u5374\u4e2d\uff0c\u8bf7\u81f3\u5c11\u7b49\u5f85 %s", d.Round(time.Second)), transient: true, stop: true}
		}
		timer := time.NewTimer(d)
		select {
		case <-stop:
			timer.Stop()
			return errPaused
		case <-timer.C:
		}
	}
}
func retryAfter(resp *http.Response, fallback time.Duration) time.Duration {
	d := fallback
	if raw := resp.Header.Get("Retry-After"); raw != "" {
		if n, e := strconv.ParseInt(raw, 10, 64); e == nil && n >= 0 {
			// Cap at one year to avoid integer overflow; long delays stop dispatch.
			if n > 31536000 {
				n = 31536000
			}
			d = time.Duration(n) * time.Second
		} else if t, e := http.ParseTime(raw); e == nil {
			d = time.Until(t)
		}
	}
	if d < 2*time.Second {
		d = 2 * time.Second
	}
	return d
}
func upgradeStatus(it *Item) {
	if it.Status == "uploading" {
		it.Status = "uncertain"
		it.Error = "\u4e0a\u6b21\u8fd0\u884c\u4e2d\u65ad\uff0c\u4e0a\u4f20\u7ed3\u679c\u5f85\u786e\u8ba4"
		return
	}
	if it.Status != "failed" {
		return
	}
	s := strings.TrimSpace(it.Error)
	if s == "Catbox \u8fd4\u56de\uff1a" || strings.HasPrefix(s, "\u7f51\u7edc\u8bf7\u6c42\u5931\u8d25") || strings.HasPrefix(s, "\u8bfb\u53d6\u54cd\u5e94\u5931\u8d25") || strings.HasPrefix(s, "HTTP 5") || strings.HasPrefix(s, "HTTP 408") {
		it.Status = "uncertain"
		it.Error = s + "; \u65e7\u7248\u4e0a\u4f20\u7ed3\u679c\u5f85\u786e\u8ba4"
	}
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
		return "", 0, fmt.Errorf("\u6587\u4ef6\u8d85\u8fc7 %d MB", limit/1_000_000)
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
	started := time.Now()
	resp, e := client.Do(req)
	if e != nil {
		return "", 0, &uploadIssue{message: fmt.Sprintf("\u7f51\u7edc\u8bf7\u6c42\u5931\u8d25; %s; \u7ed3\u679c\u5f85\u786e\u8ba4", time.Since(started).Round(time.Millisecond)), uncertain: true, transient: true}
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, 8193))
	elapsed := time.Since(started).Round(time.Millisecond)
	if e != nil {
		if resp.StatusCode == 429 {
			d := retryAfter(resp, 5*time.Second)
			return "", d, &uploadIssue{message: "HTTP 429; response read failed", transient: true, retryAfter: d}
		}
		d := time.Duration(0)
		if resp.Header.Get("Retry-After") != "" {
			d = retryAfter(resp, 0)
		}
		return "", 0, &uploadIssue{message: fmt.Sprintf("HTTP %d; \u8bfb\u53d6\u54cd\u5e94\u5931\u8d25; \u8017\u65f6 %s; \u7ed3\u679c\u5f85\u786e\u8ba4", resp.StatusCode, elapsed), uncertain: true, transient: true, retryAfter: d}
	}
	s := strings.TrimSpace(string(b))
	if resp.StatusCode == 200 && len(b) <= 8192 && linkRE.MatchString(s) {
		return s, 0, nil
	}
	s = strings.ReplaceAll(s, hash, "[\u5df2\u9690\u85cf]")
	if len([]rune(s)) > 250 {
		s = string([]rune(s)[:250]) + "..."
	}
	if s == "" {
		s = "\u7a7a\u54cd\u5e94"
	}
	details := fmt.Sprintf("HTTP %d; \u54cd\u5e94 %d \u5b57\u8282; \u8017\u65f6 %s; %s", resp.StatusCode, len(b), elapsed, s)
	if resp.StatusCode == 429 {
		d := retryAfter(resp, 5*time.Second)
		return "", d, &uploadIssue{message: details + "; \u8bf7\u6c42\u9891\u7387\u9650\u5236", transient: true, retryAfter: d}
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 407 {
		return "", 0, &uploadIssue{message: details + "; \u8bf7\u68c0\u67e5\u8d26\u6237\u6216\u7f51\u7edc", stop: true}
	}
	if (resp.StatusCode >= 200 && resp.StatusCode < 300) || resp.StatusCode == 408 || resp.StatusCode >= 500 || resp.StatusCode >= 300 && resp.StatusCode < 400 {
		d := time.Duration(0)
		if resp.Header.Get("Retry-After") != "" {
			d = retryAfter(resp, 0)
		}
		return "", 0, &uploadIssue{message: details + "; \u4e0a\u4f20\u7ed3\u679c\u5f85\u786e\u8ba4", uncertain: true, transient: true, retryAfter: d}
	}
	return "", 0, errors.New(details)
}

// Keep the original helper for existing tests and the bounded 429 retry policy.
func (a *App) upload(path, hash string) (string, error) {
	u, _, e := a.uploadWithOptions(path, hash, nil, 0)
	return u, e
}
func (a *App) uploadWithOptions(path, hash string, stop <-chan struct{}, interval time.Duration) (string, time.Time, error) {
	var started time.Time
	for i := 0; i < 3; i++ {
		if e := a.gate.acquire(stop, interval); e != nil {
			return "", started, e
		}
		started = time.Now()
		u, d, e := uploadOnce(a.client, a.api, path, hash)
		if d == 0 {
			return u, started, e
		}
		a.gate.delay(d)
		if d > 120*time.Second {
			return "", started, &uploadIssue{message: fmt.Sprintf("HTTP 429; \u9650\u6d41\uff0c\u8bf7\u81f3\u5c11\u7b49\u5f85 %s", d.Round(time.Second)), transient: true, stop: true, retryAfter: d}
		}
		if i == 2 {
			return "", started, &uploadIssue{message: "HTTP 429; \u8fde\u7eed\u9650\u6d41 3 \u6b21\uff0c\u5df2\u6682\u505c\u961f\u5217", transient: true, stop: true, retryAfter: d}
		}
	}
	return "", started, errors.New("unexpected upload state")
}
func (a *App) pauseLocked(reason string) {
	if !a.running {
		return
	}
	if reason != "" {
		a.pauseReason = reason
		a.message = reason
	}
	if !a.pause {
		a.pause = true
		if a.stop != nil {
			close(a.stop)
		}
	}
}
func (a *App) start(hash string, workers int, paths []string) error {
	return a.startWithOptions(hash, workers, paths, 0, false)
}
func (a *App) startWithOptions(hash string, workers int, paths []string, interval int, retryUncertain bool) error {
	return a.startConfigured(hash, workers, paths, interval, retryUncertain, nil)
}
func (a *App) startConfigured(hash string, workers int, paths []string, interval int, retryUncertain bool, cooldownBase *int) error {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return errors.New("\u5fc5\u987b\u586b\u5199\u8d26\u6237 Userhash\uff0c\u4e0d\u5141\u8bb8\u533f\u540d\u4e0a\u4f20")
	}
	if strings.ContainsAny(hash, "\r\n\t ") {
		return errors.New("Userhash \u4e0d\u80fd\u542b\u7a7a\u767d\u5b57\u7b26")
	}
	if workers < 1 || workers > 3 {
		return errors.New("\u5e76\u53d1\u6570\u987b\u4e3a 1-3")
	}
	if interval < 0 || interval > 10 {
		return errors.New("\u4e0a\u4f20\u95f4\u9694\u987b\u4e3a 0-10 \u79d2")
	}
	if cooldownBase != nil && (*cooldownBase < 5 || *cooldownBase > 30) {
		return errors.New("异常冷却基准须为 5-30 秒")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return errors.New("\u6b63\u5728\u4e0a\u4f20")
	}
	if a.p.Root == "" {
		return errors.New("\u8bf7\u5148\u626b\u63cf\u76ee\u5f55")
	}
	if a.p.Account != "" && a.p.Account != fingerprint(hash) {
		return errors.New("\u8be5\u76ee\u5f55\u5df2\u7ed1\u5b9a\u5176\u4ed6 Userhash\uff0c\u9632\u6b62\u4e0d\u540c\u8d26\u6237\u7684\u56fe\u94fe\u6df7\u5165\u540c\u4e00\u4efb\u52a1")
	}
	if seconds := a.gate.remaining(); seconds > 120 {
		return fmt.Errorf("\u670d\u52a1\u7aef\u51b7\u5374\u4e2d\uff0c\u8bf7\u7b49\u5f85 %d \u79d2", seconds)
	}
	sel := map[string]bool{}
	for _, p := range paths {
		sel[p] = true
	}
	jobs := []*Item{}
	uncertain := 0
	for _, it := range a.p.Items {
		if it.Status == "done" || (len(sel) > 0 && !sel[it.Path]) {
			continue
		}
		upgradeStatus(it)
		if it.Status == "uncertain" && !retryUncertain {
			uncertain++
			continue
		}
		jobs = append(jobs, it)
	}
	if len(jobs) == 0 {
		if uncertain > 0 {
			return errors.New("\u5269\u4f59\u4e0a\u4f20\u7ed3\u679c\u5f85\u786e\u8ba4\uff1b\u8bf7\u68c0\u67e5 Catbox \u8d26\u6237\u540e\u52fe\u9009\u91cd\u8bd5\u5f85\u786e\u8ba4\u56fe\u7247")
		}
		return errors.New("\u6ca1\u6709\u5f85\u4e0a\u4f20\u56fe\u7247")
	}
	prev := a.p.Account
	a.p.Account = fingerprint(hash)
	if e := a.saveLocked(); e != nil {
		a.p.Account = prev
		return e
	}
	if cooldownBase != nil {
		a.cooldownBase = time.Duration(*cooldownBase) * time.Second
	}
	a.running = true
	a.pause = false
	a.pauseReason = ""
	a.stop = make(chan struct{})
	a.consecutive = 0
	a.lastFailure = time.Time{}
	a.message = "\u4e0a\u4f20\u4e2d\uff1b\u6682\u505c\u4f1a\u7b49\u5f85\u5df2\u53d1\u51fa\u7684\u8bf7\u6c42\u5b8c\u6210"
	root := a.p.Root
	go a.run(root, jobs, hash, workers, time.Duration(interval)*time.Second, a.stop)
	return nil
}

// A failure wave includes requests already started before the first failure
// imposed a cooldown. Count that wave once, but honor every explicit server delay.
// Caller holds a.mu. A blocked, unsent request must not extend its own wait.
func (a *App) observeTransientLocked(started time.Time, issue *uploadIssue) {
	if started.IsZero() {
		return
	}
	if issue.retryAfter > 0 {
		a.gate.delay(issue.retryAfter)
	}
	if started.Before(a.lastFailure) {
		return
	}
	a.consecutive++
	level := a.consecutive - 1
	if level > 2 {
		level = 2
	}
	d := a.cooldownBase * time.Duration(1<<level)
	// An exhausted explicit server limit already stopped dispatch. Keep its
	// requested delay rather than layering another local cooldown on top.
	if issue.stop && issue.retryAfter > 0 {
		a.lastFailure = time.Now()
		return
	}
	if issue.retryAfter > d {
		d = issue.retryAfter
	}
	a.gate.delay(d)
	a.lastFailure = time.Now()
	a.message = fmt.Sprintf("检测到连续异常 %d 轮，共享冷却 %s，继续处理剩余图片", a.consecutive, d.Round(time.Second))
	if a.consecutive >= 4 {
		a.pauseLocked("连续异常，已自动暂停；请检查 Catbox 账户及网络")
	}
}

func (a *App) run(root string, jobs []*Item, hash string, workers int, interval time.Duration, stop <-chan struct{}) {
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
				oldStatus, oldError := it.Status, it.Error
				it.Status = "uploading"
				it.Error = ""
				if err := a.saveLocked(); err != nil {
					it.Status, it.Error = oldStatus, oldError
					a.pauseLocked("\u4fdd\u5b58\u4efb\u52a1\u5931\u8d25\uff0c\u5df2\u6682\u505c: " + err.Error())
					a.mu.Unlock()
					return
				}
				a.mu.Unlock()
				path := filepath.Join(root, filepath.FromSlash(it.Path))
				var u string
				var e error
				var started time.Time
				fi, stat := os.Stat(path)
				if stat != nil {
					e = stat
				} else if fi.Size() != it.Size || fi.ModTime().UnixNano() != it.Mod {
					e = errors.New("\u6587\u4ef6\u5df2\u4fee\u6539\uff0c\u8bf7\u91cd\u65b0\u626b\u63cf\u76ee\u5f55")
				} else {
					u, started, e = a.uploadWithOptions(path, hash, stop, interval)
				}
				a.mu.Lock()
				if errors.Is(e, errPaused) {
					it.Status, it.Error = oldStatus, oldError
				} else if e != nil {
					it.Status = "failed"
					it.Error = e.Error()
					var issue *uploadIssue
					if errors.As(e, &issue) {
						if issue.uncertain {
							it.Status = "uncertain"
						}
						if issue.stop && started.IsZero() {
							it.Status, it.Error = oldStatus, oldError
						}
						if issue.transient {
							a.observeTransientLocked(started, issue)
						}
						if issue.stop {
							a.pauseLocked(issue.message + "; \u961f\u5217\u5df2\u81ea\u52a8\u6682\u505c")
						}
					}
					if oldStatus == "uncertain" {
						it.Status = "uncertain"
						if it.Error == "" {
							it.Error = oldError
						}
					}
				} else {
					it.Status = "done"
					it.URL = u
					it.Error = ""
					if !started.Before(a.lastFailure) {
						a.consecutive = 0
						if !a.pause {
							a.message = "\u4e0a\u4f20\u5df2\u6062\u590d\uff0c\u7ee7\u7eed\u5904\u7406\u961f\u5217"
						}
					}
				}
				if err := a.saveLocked(); err != nil {
					a.pauseLocked("\u4fdd\u5b58\u4efb\u52a1\u5931\u8d25\uff0c\u5df2\u505c\u6b62\u5206\u53d1: " + err.Error())
				}
				a.mu.Unlock()
			}
		}()
	}
	wg.Wait()
	a.mu.Lock()
	defer a.mu.Unlock()
	paused := a.pause
	reason := a.pauseReason
	a.running = false
	a.pause = false
	a.stop = nil
	if e := a.saveLocked(); e != nil {
		a.message = "\u4efb\u52a1\u8bb0\u5f55\u4fdd\u5b58\u5931\u8d25: " + e.Error()
		return
	}
	if e := a.exportLocked(); e != nil {
		a.message = "\u4efb\u52a1\u5df2\u4fdd\u5b58\uff0c\u5bfc\u51fa\u5931\u8d25: " + e.Error()
		return
	}
	if paused {
		if reason == "" {
			reason = "\u5df2\u6682\u505c"
		}
		a.message = reason + "; \u6210\u529f\u8bb0\u5f55\u5df2\u4fdd\u5b58\u5e76\u5bfc\u51fa"
	} else {
		a.message = "\u672c\u8f6e\u4e0a\u4f20\u7ed3\u675f\uff0c\u7ed3\u679c\u5df2\u81ea\u52a8\u5bfc\u51fa"
	}
}
