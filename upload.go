package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type uploadIssue struct {
	message    string
	uncertain  bool
	transient  bool
	stop       bool
	retryAfter time.Duration
}

func (e *uploadIssue) Error() string { return e.message }

type rateGate struct {
	mu          sync.Mutex
	until       time.Time
	next        time.Time
	serverUntil time.Time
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
func (g *rateGate) serverRemaining() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := time.Until(g.serverUntil)
	if d <= 0 {
		return 0
	}
	return int((d + time.Second - 1) / time.Second)
}

// Record the response's absolute deadline once. Never add a delay to a
// previous deadline, and never replay an already-processed response.
func (g *rateGate) observeDeadline(deadline time.Time, server bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if server && deadline.After(g.serverUntil) {
		g.serverUntil = deadline
	}
	if deadline.After(g.until) {
		g.until = deadline
	}
}

// Called by the single queue scheduler only when it has an available slot.
func (g *rateGate) reserve(interval time.Duration) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	deadline := g.until
	if g.next.After(deadline) {
		deadline = g.next
	}
	if d := deadline.Sub(now); d > 0 {
		return d
	}
	g.next = now.Add(interval)
	return 0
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
	filename := strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return '_'
		}
		return r
	}, filepath.Base(path))
	filename = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(filename)
	part := make(textproto.MIMEHeader)
	part.Set("Content-Disposition", `form-data; name="fileToUpload"; filename="`+filename+`"`)
	contentType := mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	part.Set("Content-Type", contentType)
	if _, e = w.CreatePart(part); e != nil {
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
	var written, reused atomic.Bool
	trace := &httptrace.ClientTrace{WroteRequest: func(i httptrace.WroteRequestInfo) { written.Store(i.Err == nil) }, GotConn: func(i httptrace.GotConnInfo) { reused.Store(i.Reused) }}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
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
	details := fmt.Sprintf("HTTP %d; \u54cd\u5e94 %d \u5b57\u8282; \u8017\u65f6 %s; %s", resp.StatusCode, len(b), elapsed, s) + requestDetails(resp, written.Load(), reused.Load(), req.ContentLength)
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
func (a *App) startConfigured(hash string, workers int, paths []string, interval int, retryUncertain bool, cooldownBase *int, network ...*NetworkOptions) error {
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
	var configured *http.Client
	var engine uploadFunc
	var networkLabel string
	if len(network) > 0 && network[0] != nil {
		opts := *network[0]
		var err error
		switch opts.Engine {
		case "curl", "":
			var c *curlEngine
			c, networkLabel, err = newCurlEngine(opts, a.api)
			if err == nil {
				engine = c.upload
			}
		case "go":
			configured, networkLabel, err = networkClient(opts, a.api)
			if err == nil {
				networkLabel = "Go / " + networkLabel
			}
		default:
			err = errors.New("未知上传引擎")
		}
		if err != nil {
			return err
		}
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
	if configured != nil {
		a.client.CloseIdleConnections()
		a.client = configured
	}
	a.uploadEngine = engine
	if networkLabel != "" {
		a.networkLabel = networkLabel
	}
	a.running = true
	a.pause = false
	a.pauseReason = ""
	a.stop = make(chan struct{})
	a.consecutive = 0
	a.recovering = a.gate.remaining() > 0 || engine != nil
	a.message = "\u4e0a\u4f20\u4e2d\uff1b\u6682\u505c\u4f1a\u7b49\u5f85\u5df2\u53d1\u51fa\u7684\u8bf7\u6c42\u5b8c\u6210"
	root := a.p.Root
	go a.run(root, jobs, hash, workers, time.Duration(interval)*time.Second, a.stop)
	return nil
}

// A single scheduler owns all request admission, recovery and retry decisions.
// Workers perform one HTTP request each. They cannot create or extend timers.
const maxRecoveryWaves = 3

type uploadJob struct {
	item                *Item
	attempts            int
	oldStatus, oldError string
	probe               bool
}
type uploadResult struct {
	job        uploadJob
	url        string
	err        error
	retryAfter time.Duration
	finished   time.Time
}

func (a *App) run(root string, jobs []*Item, hash string, workers int, interval time.Duration, stop <-chan struct{}) {
	pending := make([]uploadJob, 0, len(jobs))
	for _, it := range jobs {
		pending = append(pending, uploadJob{item: it})
	}
	done := make(chan uploadResult, workers)
	active := 0
	waveOpen := false
	var retries []uploadJob
	// All fields shared with the UI are updated under a.mu. Local scheduler
	// variables are accessed only by this goroutine.
	finish := func(r uploadResult) {
		a.mu.Lock()
		defer a.mu.Unlock()
		active--
		it := r.job.item
		if r.err == nil {
			it.Status, it.URL, it.Error = "done", r.url, ""
			if r.job.probe {
				a.recovering = false
				waveOpen = false
				if !a.pause {
					a.message = fmt.Sprintf("恢复试传成功；已使用 %d/%d 次自动冷却，本轮剩余图片继续上传", a.consecutive, maxRecoveryWaves)
				}
			}
		} else {
			it.Status, it.Error = "failed", r.err.Error()
			var issue *uploadIssue
			if errors.As(r.err, &issue) {
				if issue.uncertain {
					it.Status = "uncertain"
				}
				d := issue.retryAfter
				if r.retryAfter > d {
					d = r.retryAfter
				}
				if d > 0 {
					a.gate.observeDeadline(r.finished.Add(d), true)
				}
				if issue.stop || d > 120*time.Second {
					a.pauseLocked(issue.message + "; 已自动暂停，请按服务端要求等待或检查账户")
				} else if issue.transient {
					// A late completion from an old in-flight batch joins its existing
					// wave; even a successful old request cannot reopen the scheduler.
					if !waveOpen && !a.pause {
						waveOpen = true
						a.recovering = true
						if a.consecutive >= maxRecoveryWaves {
							a.pauseLocked("本轮自动冷却次数已用完，队列已暂停；请检查 Catbox 服务及待确认图片")
						} else {
							a.consecutive++
							// Fixed local cooldown, only once per wave. A server deadline may
							// be longer; the effective wait is the maximum, not the sum.
							a.gate.observeDeadline(r.finished.Add(a.cooldownBase), false)
							a.message = fmt.Sprintf("异常冷却 %d/%d；等待现有请求结束后，仅试传一张", a.consecutive, maxRecoveryWaves)
						}
					}
					// A known HTTP 429 rejection may be retried, after the shared gate.
					// Ambiguous uploads are never automatically resent.
					if r.retryAfter > 0 && !issue.uncertain && !a.pause {
						if r.job.attempts >= 3 {
							a.pauseLocked("HTTP 429 连续三次，已暂停，请等待后手动恢复")
						} else {
							retries = append(retries, r.job)
						}
					}
				} else if r.job.probe {
					// A definite file-specific failure does not prove service recovery.
					// Keep single-request admission until a successful probe.
					a.message = "试传未成功，继续单张检查剩余任务"
				}
			} else if r.job.probe {
				a.message = "试传文件失败，继续单张检查剩余任务"
			}
			if r.job.oldStatus == "uncertain" {
				it.Status = "uncertain"
			}
		}
		if err := a.saveLocked(); err != nil {
			a.pauseLocked("保存任务失败，已暂停: " + err.Error())
		}
	}
	for {
		// Consume completed responses before starting any new request.
		select {
		case r := <-done:
			finish(r)
			continue
		default:
		}
		a.mu.Lock()
		paused := a.pause
		hasJobs := len(retries)+len(pending) > 0
		if active == 0 && (paused || !hasJobs) {
			a.mu.Unlock()
			break
		}
		var delay time.Duration
		waiting := false
		if !paused && hasJobs && active < workers && (!a.recovering || active == 0) {
			delay = a.gate.reserve(interval)
			if delay > 120*time.Second {
				a.pauseLocked(fmt.Sprintf("服务端冷却剩余 %s，队列已暂停", delay.Round(time.Second)))
				a.mu.Unlock()
				continue
			}
			if delay <= 0 {
				var j uploadJob
				if len(retries) > 0 {
					j = retries[0]
					retries = retries[1:]
				} else {
					j = pending[0]
					pending = pending[1:]
				}
				it := j.item
				j.oldStatus, j.oldError = it.Status, it.Error
				j.attempts++
				j.probe = a.recovering
				if j.probe {
					waveOpen = false
					a.message = "正在单张试传，成功后恢复并发"
				}
				it.Status, it.Error = "uploading", ""
				if err := a.saveLocked(); err != nil {
					it.Status, it.Error = j.oldStatus, j.oldError
					a.pauseLocked("保存任务失败，已暂停: " + err.Error())
					a.mu.Unlock()
					continue
				}
				active++
				a.mu.Unlock()
				go func(j uploadJob) {
					it := j.item
					path := filepath.Join(root, filepath.FromSlash(it.Path))
					r := uploadResult{job: j}
					fi, err := os.Stat(path)
					if err != nil {
						r.err = err
					} else if fi.Size() != it.Size || fi.ModTime().UnixNano() != it.Mod {
						r.err = errors.New("文件已修改，请重新扫描目录")
					} else {
						if a.uploadEngine != nil {
							r.url, r.retryAfter, r.err = a.uploadEngine(a.api, path, hash)
						} else {
							r.url, r.retryAfter, r.err = uploadOnce(a.client, a.api, path, hash)
						}
					}
					r.finished = time.Now()
					done <- r
				}(j)
				continue
			}
			waiting = true
		}
		a.mu.Unlock()
		if paused {
			finish(<-done)
			continue
		}
		// Await either a request completion, a single absolute deadline, or pause.
		// No polling loop is allowed to push the deadline forward.
		var timer *time.Timer
		var tick <-chan time.Time
		if waiting {
			timer = time.NewTimer(delay)
			tick = timer.C
		}
		select {
		case r := <-done:
			finish(r)
		case <-tick:
		case <-stop:
		}
		if timer != nil {
			timer.Stop()
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	paused := a.pause
	reason := a.pauseReason
	a.running = false
	a.recovering = false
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
